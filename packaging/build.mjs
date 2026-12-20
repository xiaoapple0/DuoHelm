#!/usr/bin/env node
/**
 * DuoHelm 打包的共用构建入口（Issue #87 P8.3a-1，P8.3a-2 增加 dmg / deb / appimage）。
 *
 *   node packaging/build.mjs --product <cli|gateway|desktop> --format <archive|nsis|dmg|deb|appimage> --version <SemVer> \
 *        --out <输出目录> --uv-bin <目标平台的 uv 可执行文件> [--goos .. --goarch ..] [--makensis <路径>] [--appimagetool <路径>] [--skip-runtime]
 *
 * 做的事（顺序固定）：校验请求 → 只编译白名单里的包（-ldflags "-X main.version=<版本>"，duohelm 与 duohelm-gateway 另注入发布渠道；不用 ./...，probes/ 不可能进入）
 * → 组装统一布局的暂存目录（随附 uv、内置 Python、wheels、脱离相对路径的 uv.lock、安装渠道标记）→ 断言整棵树不含 probes/
 * → 写 .tar.gz / .zip（archive 渠道）、调用 makensis（nsis）、把暂存树重排成 .app 封进 DMG（dmg，仅 macOS）、dpkg-deb（deb，仅 Linux）、
 *   appimagetool（appimage，仅 Linux）生成安装包，并写 SHA-256 旁路文件。
 * macOS 签名 / 公证由环境变量门控（packaging/macos/sign.mjs），Windows 签名见 lib/sign.mjs；都不设置则产出未签名产物。
 *
 * 发布渠道（--channel，Issue #151 U1）：版本号带预发布标识为 prerelease，否则为 stable；可省略（按版本号推导），显式给出时必须与版本号推导的一致，否则拒绝。
 * 渠道决定编进 duohelm / duohelm-gateway 的内置更新源、默认清单地址与信任公钥集合（internal/updatecli/builtin），不写进清单。
 *
 * 版本号必须是严格 SemVer：`dev` 等未注入的版本无法被更新器自动更新，所以拒绝打包。
 * 完整构建（含内置 Python 与 wheels）要运行目标平台的 uv 与 pip，必须在目标平台的原生 runner 上进行；
 * --skip-runtime 只用于开发与测试，产物不能离线建环境。
 * 代码签名：设置 DUOHELM_SIGN_HOOK（见 lib/sign.mjs），不设则产出未签名产物。
 */
import crypto from 'node:crypto';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';

import { collectEntries, writeTarGz, writeZip } from './lib/archive.mjs';
import { isDirectRun } from './lib/direct-run.mjs';
import { resolveSignHook, signFiles } from './lib/sign.mjs';
import { isExecutablePath, isNativeTarget, readUvVersion, stageProduct } from './lib/stage.mjs';
import { validateRequest } from './lib/validate.mjs';
import { buildAppImage } from './linux/build-appimage.mjs';
import { buildDeb } from './linux/build-deb.mjs';
import { buildDmg } from './macos/build-dmg.mjs';
import { buildNsis } from './windows/build-nsis.mjs';

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

const HOST_GOOS = { win32: 'windows', linux: 'linux', darwin: 'darwin' };
const HOST_GOARCH = { x64: 'amd64', arm64: 'arm64' };

/** 默认的外部命令执行器：不经 shell，捕获输出。 */
export function defaultRun(cmd, args, opts = {}) {
  const res = spawnSync(cmd, args, { cwd: opts.cwd, env: opts.env ?? process.env, encoding: 'utf8', maxBuffer: 256 << 20, windowsHide: true });
  if (res.error) return { status: 127, stdout: '', stderr: String(res.error.message) };
  return { status: res.status ?? 1, stdout: res.stdout ?? '', stderr: res.stderr ?? '' };
}

/** 解析命令行为请求与选项；不合法的组合在这里抛错。 */
export function parseCli(argv, host = { platform: process.platform, arch: process.arch }) {
  const { values, positionals } = parseArgs({
    args: argv,
    allowPositionals: true,
    strict: true,
    options: {
      product: { type: 'string' },
      format: { type: 'string' },
      version: { type: 'string' },
      channel: { type: 'string' },
      goos: { type: 'string' },
      goarch: { type: 'string' },
      out: { type: 'string' },
      'uv-bin': { type: 'string' },
      makensis: { type: 'string' },
      appimagetool: { type: 'string' },
      'skip-runtime': { type: 'boolean', default: false },
    },
  });
  if (positionals.length) throw new Error(`不接受位置参数: ${JSON.stringify(positionals)}`);
  for (const k of ['product', 'format', 'version', 'out', 'uv-bin']) {
    if (values[k] === undefined || values[k].trim() === '') throw new Error(`缺少 --${k}`);
  }
  const req = validateRequest({
    product: values.product,
    format: values.format,
    version: values.version,
    goos: values.goos ?? HOST_GOOS[host.platform],
    goarch: values.goarch ?? HOST_GOARCH[host.arch],
    releaseChannel: values.channel,
  });
  return {
    req,
    out: path.resolve(values.out),
    uvBin: path.resolve(values['uv-bin']),
    makensis: values.makensis ?? 'makensis',
    appimagetool: values.appimagetool === undefined ? undefined : path.resolve(values.appimagetool),
    skipRuntime: values['skip-runtime'],
    native: isNativeTarget(req, host),
  };
}

async function sha256File(file) {
  const h = crypto.createHash('sha256');
  for await (const chunk of fs.createReadStream(file)) h.update(chunk);
  return h.digest('hex');
}

export async function main(argv, { run = defaultRun, log = (m) => console.error(`[packaging] ${m}`), repoRoot = REPO_ROOT } = {}) {
  const opts = parseCli(argv);
  const { req } = opts;
  const signHook = resolveSignHook();
  if (opts.native) {
    // 随附 uv 的版本必须与全仓唯一真相源一致；目标平台不是宿主时无法运行它，只能由发布流水线保证。
    const want = readUvVersion(fs.readFileSync(path.join(repoRoot, 'Taskfile.yml'), 'utf8'));
    const res = run(opts.uvBin, ['--version'], {});
    const got = /^uv (\S+)/.exec(res.stdout.trim())?.[1];
    if (res.status !== 0 || got !== want) throw new Error(`--uv-bin 的版本是 ${got ?? '未知'}，Taskfile.yml 的 UV_VERSION 是 ${want}`);
  } else {
    log('目标平台不是当前宿主：无法核对 uv 版本（发布流水线须保证它等于 Taskfile.yml 的 UV_VERSION）');
  }

  fs.mkdirSync(opts.out, { recursive: true });
  const artifact = path.join(opts.out, req.artifactName);
  if (fs.existsSync(artifact)) throw new Error(`产物已存在，拒绝覆盖: ${artifact}`);
  const stageDir = path.join(opts.out, 'stage', `${req.format}-${req.baseName}`);
  const workDir = path.join(opts.out, 'work', `${req.format}-${req.baseName}`);
  fs.rmSync(workDir, { recursive: true, force: true });
  fs.mkdirSync(workDir, { recursive: true });

  stageProduct({ req, repoRoot, stageDir, workDir, uvBin: opts.uvBin, run, skipRuntime: opts.skipRuntime, native: opts.native, log });

  if (req.format === 'archive') {
    // Windows 宿主读不到权限位：用路径规则确定可执行文件；POSIX 宿主直接读磁盘权限位（含内置 Python 里的解释器）。
    const exec = process.platform === 'win32' ? (rel) => isExecutablePath(rel, req) : undefined;
    // 签名只对 Windows 的自编译可执行文件有意义；压缩包同样要签（用户解压后直接运行）。必须先签再收集条目：签名会改变文件大小。
    if (req.goos === 'windows') signFiles({ hook: signHook, files: req.binaries.map((b) => path.join(stageDir, b)), run });
    const entries = collectEntries(stageDir, req.baseName, { exec });
    if (req.archiveFormat === 'zip') writeZip(artifact, entries);
    else await writeTarGz(artifact, entries);
  } else if (req.format === 'nsis') {
    buildNsis({ req, stageDir, outDir: opts.out, makensis: opts.makensis, run, signHook, log });
  } else if (req.format === 'dmg') {
    buildDmg({ req, stageDir, outDir: opts.out, workDir, run, log });
  } else if (req.format === 'deb') {
    buildDeb({ req, stageDir, outDir: opts.out, workDir, run, log });
  } else if (req.format === 'appimage') {
    buildAppImage({ req, stageDir, outDir: opts.out, workDir, run, appimagetool: opts.appimagetool, log });
  } else {
    throw new Error(`未实现的格式 ${req.format}`);
  }
  const digest = await sha256File(artifact);
  fs.writeFileSync(`${artifact}.sha256`, `${digest}  ${req.artifactName}\n`);
  log(`完成: ${artifact}`);
  log(`SHA-256: ${digest}`);
  return { artifact, sha256: digest, req };
}

if (isDirectRun(import.meta.url)) {
  main(process.argv.slice(2)).catch((err) => {
    console.error(`packaging/build.mjs: ${err.message}`);
    process.exitCode = 1;
  });
}
