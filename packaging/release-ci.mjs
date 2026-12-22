#!/usr/bin/env node
/**
 * 发布流水线（.github/workflows/release-package.yml，Issue #151 U2）里需要离线测试的判定逻辑。
 * 工作流本身只有 Tag 或手动触发才会真正运行，常规 PR CI 跑不到它，所以凡是“判断对不对”的部分都放在这里，由
 * scripts/packaging-release-ci.test.mjs 覆盖；工作流只负责把环境变量与文件交给本脚本、按退出码决定成败。
 *
 *   meta          读环境变量 EVENT_NAME / REF_TYPE / REF_NAME / INPUT_VERSION / INPUT_DRY_RUN / REPOSITORY，向标准输出打印
 *                 version= / tag= / release_channel= / publish= 四行（追加到 $GITHUB_OUTPUT）
 *   epoch         在 git 工作区里读环境变量 REF_TYPE / REF_NAME / GITHUB_SHA，向标准输出打印 source_date_epoch= 一行（归档条目时间，Issue #174）；
 *                 ref 是 Tag 时会先从 origin 重新抓取该 Tag
 *   check-epoch   读环境变量 SOURCE_DATE_EPOCH：缺失、为空或不合法即失败（build job 在构建前调用）
 *   bundle        --dist <制品目录> --bundle <清单目录> --version <V> --channel <stable|prerelease> --repository <owner/repo>
 *                 校验“即将公开的发布集合”，打印要上传的文件路径（每行一个）
 *   assets        同 bundle 的参数，标准输入是 `gh release view --json assets` 的输出：核对 Release 上的资产名集合恰好等于应上传的集合
 *   channel-assets 标准输入是 channel-prerelease 的 `gh release view --json assets,isDraft,isPrerelease`：只能有 manifest.json 与 manifest.json.sig
 *   notes         --bundle <清单目录> --version <V> --channel <C> --repository <R> --sha <提交> --run-url <URL>，打印 Release Notes
 *   check-result  --version <V>，标准输入是 `duohelm --json update check` 的输出：必须验签通过且清单版本就是本次版本
 *   redirects     --builtin <builtin.go>，标准输入是 `curl -D -` 的响应头：每一跳的 Location 主机必须在内置更新源白名单内
 *
 * 一切无法确认的情形都按失败处理（Fail-Closed）：多一个文件、少一个文件、摘要不符、主机不在白名单，都不是“差不多”。
 */
import { spawnSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { parseArgs } from 'node:util';

import { entryTime } from './lib/archive.mjs';
import { isDirectRun } from './lib/direct-run.mjs';
import { releaseChannelOf, validateRequest, validateVersion, versionFromTag } from './lib/validate.mjs';

/** 发布仓库：内置清单地址（internal/updatecli/builtin）写死在这个仓库下，别的仓库（fork）只能 dry_run。 */
export const EXPECTED_REPOSITORY = 'xiaoapple0/DuoHelm';
/** 预发布渠道的固定 Tag：下面一个预发布 Release，只放 manifest.json 与 manifest.json.sig，每次发布覆盖。 */
export const CHANNEL_RELEASE_TAG = 'channel-prerelease';

/**
 * 一次发布应当产出的全部制品（五个平台：macOS 不做 Universal，AppImage 只有 amd64）。
 * 与 .github/workflows/release-package.yml 的构建步骤、packaging/linux/baseline-build.sh 的 specs 一致，由测试锁定。
 */
export const RELEASE_MATRIX = Object.freeze([
  { product: 'cli', format: 'archive', goos: 'linux', goarch: 'amd64' },
  { product: 'cli', format: 'deb', goos: 'linux', goarch: 'amd64' },
  { product: 'desktop', format: 'deb', goos: 'linux', goarch: 'amd64' },
  { product: 'desktop', format: 'appimage', goos: 'linux', goarch: 'amd64' },
  { product: 'cli', format: 'archive', goos: 'linux', goarch: 'arm64' },
  { product: 'cli', format: 'deb', goos: 'linux', goarch: 'arm64' },
  { product: 'desktop', format: 'deb', goos: 'linux', goarch: 'arm64' },
  { product: 'cli', format: 'archive', goos: 'windows', goarch: 'amd64' },
  { product: 'gateway', format: 'archive', goos: 'windows', goarch: 'amd64' },
  { product: 'gateway', format: 'nsis', goos: 'windows', goarch: 'amd64' },
  { product: 'desktop', format: 'archive', goos: 'windows', goarch: 'amd64' },
  { product: 'desktop', format: 'nsis', goos: 'windows', goarch: 'amd64' },
  { product: 'cli', format: 'archive', goos: 'darwin', goarch: 'arm64' },
  { product: 'desktop', format: 'dmg', goos: 'darwin', goarch: 'arm64' },
  { product: 'cli', format: 'archive', goos: 'darwin', goarch: 'amd64' },
  { product: 'desktop', format: 'dmg', goos: 'darwin', goarch: 'amd64' },
]);

/** 该版本下应当发布的制品文件名（已排序）。 */
export function expectedArtifacts(version) {
  return RELEASE_MATRIX.map((m) => validateRequest({ ...m, version }).artifactName).sort();
}

/** 清单目录里应当且只应有的文件：预发布由 CI 签名所以带 .sig；正式版只有未签名清单，由 Maintainer 离线签名后补传。 */
export function bundleFiles(channel) {
  if (channel === 'prerelease') return ['SHA256SUMS', 'manifest.json', 'manifest.json.sig'];
  if (channel === 'stable') return ['SHA256SUMS', 'manifest.json'];
  throw new Error(`未知发布渠道 ${JSON.stringify(channel)}`);
}

function boolString(name, value) {
  if (value !== 'true' && value !== 'false') throw new Error(`${name} 必须是 true 或 false，实际是 ${JSON.stringify(value)}`);
  return value === 'true';
}

/**
 * 解析触发上下文。publish 为 true 才会进入 Environment、创建 Release：
 *   - Tag 推送：Tag 必须是 v 加严格 SemVer；
 *   - 手动触发：dry_run=true 只做构建与临时密钥签名；dry_run=false 必须从 v<version> 这个 Tag 运行（不允许从分支发布）。
 * 发布还要求仓库是 EXPECTED_REPOSITORY。
 */
export function resolveMeta({ eventName, refType, refName, inputVersion, inputDryRun, repository }) {
  let version;
  let publish;
  if (eventName === 'push') {
    if (refType !== 'tag') throw new Error(`push 触发必须是 Tag，实际 ref 类型是 ${JSON.stringify(refType)}`);
    version = versionFromTag(refName);
    publish = true;
  } else if (eventName === 'workflow_dispatch') {
    version = validateVersion(inputVersion);
    publish = !boolString('dry_run', inputDryRun);
    if (publish && (refType !== 'tag' || refName !== `v${version}`)) {
      throw new Error(`dry_run=false 只能从 Tag v${version} 运行（当前 ${JSON.stringify(refType)} ${JSON.stringify(refName)}）；发布请推送 Tag`);
    }
  } else {
    throw new Error(`不支持的触发事件 ${JSON.stringify(eventName)}`);
  }
  if (publish && repository !== EXPECTED_REPOSITORY) {
    throw new Error(`只有 ${EXPECTED_REPOSITORY} 能发布（内置更新清单地址写死在该仓库下），当前仓库是 ${JSON.stringify(repository)}；其他仓库请用 dry_run=true`);
  }
  return { version, tag: `v${version}`, release_channel: releaseChannelOf(version), publish: String(publish) };
}

/**
 * 校验发布用的 SOURCE_DATE_EPOCH 并返回规范写法（十进制整数秒）。格式与范围沿用 archive.mjs 的 entryTime；
 * 区别是这里拒绝空值：entryTime 把空串当作未设置并回退到 2020-01-01，发布流水线里 output 丢失就会静默退回旧行为。
 */
export function assertReleaseEpoch(raw) {
  if (typeof raw !== 'string' || raw === '') throw new Error('SOURCE_DATE_EPOCH 缺失或为空：发布构建必须使用 meta job 算出的时间');
  return String(entryTime({ SOURCE_DATE_EPOCH: raw }));
}

/**
 * 发布归档的条目时间：ref 是 Tag 时取 Tag 的 creatordate（附注 Tag 是打 Tag 时间，轻量 Tag 是提交时间），是分支时取提交时间。
 * 必须先从 origin 重新抓取 Tag：actions/checkout 在 Tag 触发时会把附注 Tag 覆盖成直接指向提交的轻量引用（fetch-depth: 0 也一样），
 * 直接读本地 Tag 会不报错地得到提交时间。
 * @param {{refType:string, refName:string, sha:string, cwd?:string, env?:object}} o
 */
export function resolveSourceDateEpoch({ refType, refName, sha, cwd, env = process.env }) {
  const git = (...args) => {
    const r = spawnSync('git', args, { cwd, env, encoding: 'utf8', windowsHide: true });
    if (r.error) throw new Error(`无法运行 git ${args[0]}：${r.error.message}`);
    if (r.status !== 0) throw new Error(`git ${args[0]} 失败（退出码 ${r.status}）：${r.stderr.trim()}`);
    return r.stdout.trim();
  };
  if (typeof sha !== 'string' || !/^[0-9a-f]{40}$/.test(sha)) throw new Error(`GITHUB_SHA 不是 40 位提交哈希: ${JSON.stringify(sha)}`);
  if (refType === 'branch') return assertReleaseEpoch(git('log', '-1', '--no-show-signature', '--format=%ct', sha));
  if (refType !== 'tag') throw new Error(`不支持的 ref 类型 ${JSON.stringify(refType)}`);
  // 名字要拼进 refspec 与 for-each-ref 的模式：冒号、通配符、空白与控制字符会改变语义，由 git 自己判定是否合法。
  const ref = `refs/tags/${refName}`;
  if (typeof refName !== 'string' || refName === '' || spawnSync('git', ['check-ref-format', ref], { cwd, env, windowsHide: true }).status !== 0) {
    throw new Error(`Tag 名不合法: ${JSON.stringify(refName)}`);
  }
  git('fetch', '--force', '--no-tags', 'origin', `${ref}:${ref}`);
  const commit = git('rev-parse', '--verify', `${ref}^{commit}`);
  if (commit !== sha) throw new Error(`Tag ${refName} 现在指向 ${commit}，不是触发本次运行的提交 ${sha}：Tag 在触发后被移动`);
  return assertReleaseEpoch(git('for-each-ref', '--format=%(creatordate:unix)', ref));
}

function sha256File(file) {
  return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');
}

function listFiles(dir) {
  const names = [];
  for (const name of fs.readdirSync(dir).sort()) {
    if (!fs.lstatSync(path.join(dir, name)).isFile()) throw new Error(`${dir} 里有非普通文件: ${name}`);
    names.push(name);
  }
  return names;
}

function sameSet(label, got, want) {
  const g = [...got].sort();
  const w = [...want].sort();
  const missing = w.filter((x) => !g.includes(x));
  const extra = g.filter((x) => !w.includes(x));
  if (missing.length || extra.length || g.length !== w.length) {
    throw new Error(`${label}不符：缺少 [${missing.join(', ')}]，多出 [${extra.join(', ')}]`);
  }
}

/**
 * 校验即将公开的发布集合并返回要上传的文件：
 *   - 制品目录恰好是该版本的全部制品（及 .sha256 旁路文件），SHA256SUMS 与实际摘要逐项一致；
 *   - 清单目录恰好是 bundleFiles(channel)：多出私钥、公钥、签名工具或任何别的文件都拒绝；
 *   - manifest.json 的版本、制品 URL（必须在本次 Release 的下载地址下）、摘要与大小与制品一一对应。
 * @returns {{names: string[], paths: string[]}}
 */
export function verifyBundle({ distDir, bundleDir, version, channel, repository }) {
  validateVersion(version);
  if (releaseChannelOf(version) !== channel) throw new Error(`版本 ${version} 的渠道是 ${releaseChannelOf(version)}，不是 ${channel}`);
  const want = expectedArtifacts(version);
  const distFiles = listFiles(distDir);
  const sidecars = distFiles.filter((f) => f.endsWith('.sha256'));
  for (const s of sidecars) {
    if (!want.includes(s.slice(0, -'.sha256'.length))) throw new Error(`旁路文件 ${s} 没有对应的发布制品`);
  }
  sameSet('制品集合', distFiles.filter((f) => !f.endsWith('.sha256')), want);

  sameSet('清单目录', listFiles(bundleDir), bundleFiles(channel));
  const digests = new Map();
  const sums = fs.readFileSync(path.join(bundleDir, 'SHA256SUMS'), 'utf8').split('\n');
  if (sums.pop() !== '') throw new Error('SHA256SUMS 必须以换行结尾');
  for (const line of sums) {
    const m = /^([0-9a-f]{64}) {2}(\S+)$/.exec(line);
    if (!m || digests.has(m[2])) throw new Error(`SHA256SUMS 行不合法或重复: ${JSON.stringify(line)}`);
    digests.set(m[2], m[1]);
  }
  sameSet('SHA256SUMS 条目', [...digests.keys()], want);
  for (const name of want) {
    if (sha256File(path.join(distDir, name)) !== digests.get(name)) throw new Error(`制品 ${name} 的摘要与 SHA256SUMS 不符`);
  }

  let manifest;
  try {
    manifest = JSON.parse(fs.readFileSync(path.join(bundleDir, 'manifest.json'), 'utf8'));
  } catch (err) {
    throw new Error(`manifest.json 不是合法 JSON: ${err.message}`);
  }
  if (manifest.version !== version) throw new Error(`manifest.json 的版本 ${JSON.stringify(manifest.version)} 不是 ${version}`);
  if (!Array.isArray(manifest.artifacts) || manifest.artifacts.length === 0) throw new Error('manifest.json 没有任何制品');
  const prefix = `https://github.com/${repository}/releases/download/v${version}/`;
  for (const a of manifest.artifacts) {
    if (typeof a?.url !== 'string' || !a.url.startsWith(prefix)) throw new Error(`清单制品 URL 不在本次 Release 的下载地址下: ${JSON.stringify(a?.url)}`);
    const name = decodeURIComponent(a.url.slice(prefix.length));
    if (!want.includes(name)) throw new Error(`清单引用了不在发布集合里的文件: ${name}`);
    if (a.sha256 !== digests.get(name)) throw new Error(`清单里 ${name} 的摘要与 SHA256SUMS 不符`);
    if (a.size !== fs.statSync(path.join(distDir, name)).size) throw new Error(`清单里 ${name} 的大小与文件不符`);
  }
  if (channel === 'prerelease' && fs.statSync(path.join(bundleDir, 'manifest.json.sig')).size === 0) throw new Error('manifest.json.sig 是空文件');

  const names = [...want, ...bundleFiles(channel)];
  const paths = [...want.map((n) => path.join(distDir, n)), ...bundleFiles(channel).map((n) => path.join(bundleDir, n))];
  return { names, paths };
}

/** 核对 `gh release view --json assets` 的资产名集合恰好等于期望集合（数量也要一致，同名重复算多出）。 */
export function assertAssetNames(ghJsonText, expected) {
  let data;
  try {
    data = JSON.parse(ghJsonText);
  } catch (err) {
    throw new Error(`gh 输出不是合法 JSON: ${err.message}`);
  }
  if (!Array.isArray(data?.assets)) throw new Error('gh 输出里没有 assets 数组');
  sameSet('Release 资产', data.assets.map((a) => a?.name), expected);
}

/** channel-prerelease 必须是已公开的预发布 Release（否则它会抢走“最新正式版”或根本不可下载），且只放两个文件。 */
export function assertChannelRelease(ghJsonText) {
  const data = JSON.parse(ghJsonText);
  if (data.isDraft !== false || data.isPrerelease !== true) throw new Error(`${CHANNEL_RELEASE_TAG} 必须是已公开的预发布 Release（isDraft=${data.isDraft}, isPrerelease=${data.isPrerelease}）`);
  assertAssetNames(ghJsonText, ['manifest.json', 'manifest.json.sig']);
}

/** Release Notes：只用已校验过的值拼装，不引用任何外部输入。 */
export function renderNotes({ bundleDir, version, channel, repository, sha, runUrl }) {
  const sums = fs.readFileSync(path.join(bundleDir, 'SHA256SUMS'), 'utf8').trimEnd();
  const lines = [`# DuoHelm ${version}`, ''];
  if (channel === 'prerelease') {
    lines.push('**预发布版本**：平台自测版，不建议用于生产。已安装的预发布版可经 `duohelm update check` / `duohelm update apply` 自动更新。', '');
  } else {
    lines.push('**正式版本**：本 Release 在 Maintainer 离线签名并上传 `manifest.json.sig` 之前保持 Draft，客户端不会收到它。', '');
  }
  lines.push(
    `- 构建提交：\`${sha}\``,
    `- 构建流水线：${runUrl}`,
    `- 更新清单：\`manifest.json\`${channel === 'prerelease' ? '（CI 用测试密钥 prerelease-2026 签名，`manifest.json.sig`）' : '（未签名，等待离线签名）'}`,
    `- 仓库：https://github.com/${repository}`,
    '',
    '## 校验和（SHA256SUMS）',
    '',
    '```',
    sums,
    '```',
    '',
  );
  return lines.join('\n');
}

/** `duohelm --json update check` 的结果：新构建对本次清单必须验签通过、清单版本就是本次版本、没有更新可用。 */
export function assertCheckResult(jsonText, version) {
  let r;
  try {
    r = JSON.parse(jsonText);
  } catch (err) {
    throw new Error(`update check 输出不是合法 JSON: ${err.message}`);
  }
  if (r.latest_version !== version) throw new Error(`清单版本是 ${JSON.stringify(r.latest_version)}，本次发布是 ${version}`);
  if (r.current_version !== version) throw new Error(`被检查的二进制版本是 ${JSON.stringify(r.current_version)}，应为 ${version}`);
  if (r.update_available !== false) throw new Error('清单版本与二进制相同，却报告有可用更新');
}

/** 从 builtin.go 取更新源白名单（hostXxx = "host:port" 常量），不在工作流里另写一份。 */
export function builtinHosts(goSource) {
  const hosts = [...goSource.matchAll(/^\s*host\w+\s*=\s*"([^"]+:\d+)"\s*$/gm)].map((m) => m[1]);
  if (hosts.length < 2) throw new Error(`builtin.go 里找到的更新源常量只有 ${hosts.length} 个，无法核对跳转链`);
  return hosts;
}

/** 核对 `curl -D -` 打印的各跳响应头：每个 Location 的主机必须在白名单内，最终状态必须是 2xx。 */
export function assertRedirectChain(headerText, allowedHosts) {
  const statuses = [...headerText.matchAll(/^HTTP\/[\d.]+ (\d{3})/gim)].map((m) => Number(m[1]));
  if (statuses.length === 0) throw new Error('响应头里没有任何状态行');
  const last = statuses[statuses.length - 1];
  if (last < 200 || last > 299) throw new Error(`最终状态码是 ${last}，不是 2xx`);
  let hops = 0;
  for (const m of headerText.matchAll(/^location:\s*(\S+)\s*$/gim)) {
    let u;
    try {
      u = new URL(m[1]);
    } catch {
      throw new Error(`Location 不是绝对 URL: ${m[1]}`);
    }
    hops++;
    if (u.protocol !== 'https:') throw new Error(`跳转到了非 HTTPS 地址: ${m[1]}`);
    const hostPort = `${u.hostname}:${u.port || '443'}`;
    if (!allowedHosts.includes(hostPort)) throw new Error(`跳转目标 ${hostPort} 不在更新源白名单 [${allowedHosts.join(', ')}] 内`);
  }
  if (hops === 0) throw new Error('没有观察到任何跳转：无法确认跳转链（Release 资产下载应当经 github.com 跳转）');
  return hops;
}

function readStdin() {
  return fs.readFileSync(0, 'utf8');
}

function bundleArgs(argv, extra = {}) {
  const { values } = parseArgs({
    args: argv,
    strict: true,
    options: { dist: { type: 'string' }, bundle: { type: 'string' }, version: { type: 'string' }, channel: { type: 'string' }, repository: { type: 'string' }, ...extra },
  });
  for (const k of ['dist', 'bundle', 'version', 'channel', 'repository']) if (!values[k]) throw new Error(`缺少 --${k}`);
  return values;
}

export function main(argv, env = process.env) {
  const [cmd, ...rest] = argv;
  switch (cmd) {
    case 'meta': {
      const m = resolveMeta({
        eventName: env.EVENT_NAME,
        refType: env.REF_TYPE,
        refName: env.REF_NAME,
        inputVersion: env.INPUT_VERSION,
        inputDryRun: env.INPUT_DRY_RUN,
        repository: env.REPOSITORY,
      });
      return Object.entries(m).map(([k, v]) => `${k}=${v}`).join('\n') + '\n';
    }
    case 'epoch':
      return `source_date_epoch=${resolveSourceDateEpoch({ refType: env.REF_TYPE, refName: env.REF_NAME, sha: env.GITHUB_SHA, env })}\n`;
    case 'check-epoch': {
      const epoch = assertReleaseEpoch(env.SOURCE_DATE_EPOCH);
      return `SOURCE_DATE_EPOCH=${epoch}（${new Date(Number(epoch) * 1000).toISOString()}）\n`;
    }
    case 'bundle': {
      const v = bundleArgs(rest);
      return `${verifyBundle({ distDir: v.dist, bundleDir: v.bundle, version: v.version, channel: v.channel, repository: v.repository }).paths.join('\n')}\n`;
    }
    case 'assets': {
      const v = bundleArgs(rest);
      assertAssetNames(readStdin(), verifyBundle({ distDir: v.dist, bundleDir: v.bundle, version: v.version, channel: v.channel, repository: v.repository }).names);
      return '';
    }
    case 'channel-assets':
      assertChannelRelease(readStdin());
      return '';
    case 'notes': {
      const { values } = parseArgs({ args: rest, strict: true, options: { bundle: { type: 'string' }, version: { type: 'string' }, channel: { type: 'string' }, repository: { type: 'string' }, sha: { type: 'string' }, 'run-url': { type: 'string' } } });
      for (const k of ['bundle', 'version', 'channel', 'repository', 'sha', 'run-url']) if (!values[k]) throw new Error(`缺少 --${k}`);
      if (!/^[0-9a-f]{40}$/.test(values.sha)) throw new Error(`--sha 不是 40 位提交哈希: ${values.sha}`);
      return renderNotes({ bundleDir: values.bundle, version: validateVersion(values.version), channel: values.channel, repository: values.repository, sha: values.sha, runUrl: values['run-url'] });
    }
    case 'check-result': {
      const { values } = parseArgs({ args: rest, strict: true, options: { version: { type: 'string' } } });
      if (!values.version) throw new Error('缺少 --version');
      assertCheckResult(readStdin(), validateVersion(values.version));
      return '';
    }
    case 'redirects': {
      const { values } = parseArgs({ args: rest, strict: true, options: { builtin: { type: 'string' } } });
      if (!values.builtin) throw new Error('缺少 --builtin');
      const hops = assertRedirectChain(readStdin(), builtinHosts(fs.readFileSync(values.builtin, 'utf8')));
      return `跳转链 ${hops} 跳，全部在白名单内\n`;
    }
    default:
      throw new Error(`未知子命令 ${JSON.stringify(cmd)}（meta | epoch | check-epoch | bundle | assets | channel-assets | notes | check-result | redirects）`);
  }
}

if (isDirectRun(import.meta.url)) {
  try {
    process.stdout.write(main(process.argv.slice(2)));
  } catch (err) {
    console.error(`packaging/release-ci.mjs: ${err.message}`);
    process.exitCode = 1;
  }
}
