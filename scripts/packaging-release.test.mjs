/**
 * packaging/release-manifest.mjs 与 .github/workflows/release-package.yml 的离线测试（Issue #87 P8.3b）。
 *
 * 工作流只有 workflow_dispatch / v* tag 才会真正运行，常规 PR CI 跑不到它，所以它的结构性约束（触发器、权限、action 固定到 SHA、
 * 每个平台都调用验包与“不含 probes”校验、只有 sign job 的一个步骤读测试私钥 Secret、只有 publish job 有写权限、dry_run 不创建 Release 也不进入 Environment、
 * 不上传私钥与暂存目录）在这里以静态测试守住。Issue #151 U2 扩展了签名与发布 job，发布判定逻辑在 scripts/packaging-release-ci.test.mjs。
 */
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { buildRelease, knownArtifacts } from '../packaging/release-manifest.mjs';
import { validateRequest } from '../packaging/lib/validate.mjs';
import { RELEASE_MATRIX } from '../packaging/release-ci.mjs';
import { workflowRunsOnMainPush } from './check-repo-guards.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const WORKFLOW = fs.readFileSync(path.join(REPO, '.github', 'workflows', 'release-package.yml'), 'utf8').replace(/\r\n/g, '\n');

/** 取一个 job 的全文（从 "  name:" 到下一个同级 job 或文件末尾）。 */
function jobBlock(name) {
  const start = WORKFLOW.indexOf(`\n  ${name}:\n`);
  assert.ok(start >= 0, `找不到 job ${name}`);
  const rest = WORKFLOW.slice(start + 1);
  const next = rest.slice(1).search(/\n  [a-z][\w-]*:\n/);
  return next < 0 ? rest : rest.slice(0, next + 1);
}
const JOBS = ['meta', 'build', 'release', 'sign', 'publish', 'verify-published'];

// ---------------------------------------------------------------- 清单

function artifactDir(t, names, version = '1.2.3') {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-release-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  for (const n of names) {
    const data = Buffer.from(`bytes of ${n}`);
    fs.writeFileSync(path.join(dir, n), data);
    fs.writeFileSync(path.join(dir, `${n}.sha256`), `${crypto.createHash('sha256').update(data).digest('hex')}  ${n}\n`);
  }
  return { dir, version };
}
const NOW = new Date('2026-12-20T00:00:00.000Z');
const BASE = 'https://example.invalid/releases/v1.2.3';
const names = (v = '1.2.3') => [
  `duohelm-${v}-linux-amd64.tar.gz`,
  `duohelm-${v}-windows-amd64.zip`,
  `duohelm-gateway-${v}-windows-amd64-setup.exe`,
  `duohelm-desktop-${v}-windows-amd64-setup.exe`,
  `duohelm-desktop-${v}-windows-amd64.zip`,
  `duohelm-desktop-${v}-darwin-arm64.dmg`,
  `duohelm-${v}-linux-amd64.deb`,
  `duohelm-desktop-${v}-linux-amd64.deb`,
  `duohelm-desktop-${v}-linux-amd64.AppImage`,
];

test('清单：口径与 internal/update 契约一致（索引四元组、format、小写 sha256、size、https URL），AppImage 只进校验和', (t) => {
  const { dir, version } = artifactDir(t, names());
  const r = buildRelease({ dir, version, baseUrl: BASE, now: NOW });
  const m = r.manifest;
  assert.deepEqual(Object.keys(m), ['schema_version', 'version', 'published_at', 'expires_at', 'min_from_version', 'artifacts']);
  assert.equal(m.schema_version, 1);
  assert.equal(m.published_at, '2026-12-20T00:00:00Z');
  assert.equal(m.expires_at, '2027-01-19T00:00:00Z');
  assert.equal(m.min_from_version, '0.0.0');
  assert.equal(m.artifacts.length, 8);
  const find = (o, a, c, ch) => m.artifacts.find((e) => e.os === o && e.arch === a && e.component === c && e.channel === ch);
  assert.equal(find('linux', 'amd64', 'duohelm', 'archive').format, 'tar.gz');
  assert.equal(find('windows', 'amd64', 'duohelm', 'archive').format, 'zip');
  assert.equal(find('windows', 'amd64', 'duohelm-gateway', 'nsis').format, 'exe');
  assert.equal(find('windows', 'amd64', 'duohelm-desktop', 'nsis').format, 'exe');
  assert.equal(find('windows', 'amd64', 'duohelm-desktop', 'archive').format, 'zip');
  assert.equal(find('darwin', 'arm64', 'duohelm-desktop', 'macos-app').format, 'dmg');
  assert.equal(find('linux', 'amd64', 'duohelm', 'deb').format, 'deb');
  assert.equal(find('linux', 'amd64', 'duohelm-desktop', 'deb').format, 'deb');
  assert.ok(!m.artifacts.some((e) => e.url.includes('AppImage')));
  const keys = new Set(m.artifacts.map((e) => [e.os, e.arch, e.component, e.channel].join('/')));
  assert.equal(keys.size, m.artifacts.length);
  for (const e of m.artifacts) {
    assert.match(e.sha256, /^[0-9a-f]{64}$/);
    assert.ok(e.size > 0);
    assert.ok(e.url.startsWith(`${BASE}/`));
  }
  assert.equal(r.checksums.trim().split('\n').length, 9, 'AppImage 也在 SHA256SUMS 里');
  assert.match(r.checksums, /^[0-9a-f]{64} {2}duohelm-1\.2\.3-linux-amd64\.deb$/m);
});

test('清单：不认识的文件、版本不符的制品、缺旁路文件、摘要不符、非 https 与非法有效期一律拒绝', (t) => {
  const mk = (list, mutate) => {
    const a = artifactDir(t, list);
    mutate?.(a.dir);
    return a;
  };
  const build = (a, o = {}) => buildRelease({ dir: a.dir, version: a.version, baseUrl: BASE, now: NOW, ...o });
  assert.throws(() => build(mk(names(), (d) => fs.writeFileSync(path.join(d, 'notes.txt'), 'x'))), /不认识的文件/);
  assert.throws(() => build(mk([...names(), 'duohelm-9.9.9-linux-amd64.tar.gz'])), /不认识的文件/);
  assert.throws(() => build(mk(names(), (d) => fs.rmSync(path.join(d, 'duohelm-1.2.3-linux-amd64.deb.sha256'))), {}), /旁路文件/);
  assert.throws(() => build(mk(names(), (d) => fs.writeFileSync(path.join(d, 'duohelm-1.2.3-linux-amd64.deb'), 'tampered'))), /摘要不符/);
  assert.throws(() => build(mk(names(), (d) => fs.writeFileSync(path.join(d, 'orphan.tar.gz.sha256'), 'x'))), /没有对应的制品/);
  assert.throws(() => build(mk([])), /没有任何制品/);
  const ok = mk(names());
  assert.throws(() => build(ok, { baseUrl: 'http://example.invalid/x' }), /https/);
  assert.throws(() => build(ok, { baseUrl: 'https://user:pw@example.invalid/x' }), /https/);
  assert.throws(() => build(ok, { validDays: 0 }), /valid-days/);
  assert.throws(() => build(ok, { version: 'dev' }), /SemVer|版本号/);
  // 只有 AppImage 时没有任何制品能进清单
  assert.throws(() => build(mk([`duohelm-desktop-1.2.3-linux-amd64.AppImage`])), /没有任何制品可以进入清单/);
});

test('knownArtifacts 与 validateRequest 同源：每个文件名都能被矩阵解释', () => {
  const k = knownArtifacts('2.0.0-rc.1');
  assert.ok(k.size >= 12);
  for (const [name, req] of k) {
    assert.equal(name, validateRequest({ product: req.product, format: req.format, version: '2.0.0-rc.1', goos: req.goos, goarch: req.goarch }).artifactName);
  }
});

// ---------------------------------------------------------------- 工作流结构守卫

test('release-package.yml 只由 workflow_dispatch 与 v* tag 触发，不会在 PR 或分支 push 上运行', () => {
  const on = WORKFLOW.slice(WORKFLOW.indexOf('\non:\n'), WORKFLOW.indexOf('\npermissions:'));
  assert.match(on, /\n {2}workflow_dispatch:/);
  assert.match(on, /\n {2}push:\n {4}tags:\n {6}- "v\*"/);
  for (const bad of ['pull_request', 'pull_request_target', 'schedule', 'branches', 'workflow_run']) {
    assert.ok(!on.includes(bad), `不得触发于 ${bad}`);
  }
  assert.equal(workflowRunsOnMainPush(WORKFLOW), false, '不得在 push 到 main 时运行');
  assert.match(WORKFLOW, /cancel-in-progress: false/);
});

test('release-package.yml：默认只读，只有 publish job 有 contents: write；action 全部固定到 40 位 SHA', () => {
  assert.match(WORKFLOW, /\npermissions:\n {2}contents: read\n/);
  assert.deepEqual([...WORKFLOW.matchAll(/^\s+[\w-]+: *(?:write|admin)\s*$/gm)].map((m) => m[0].trim()), ['contents: write'], '整个工作流只能有一处写权限');
  assert.match(jobBlock('publish'), /\n {4}permissions:\n {6}contents: write\n/);
  for (const j of JOBS.filter((n) => n !== 'publish')) assert.ok(!/: *write\s*$/m.test(jobBlock(j)), `${j} 不得有写权限`);
  for (const j of ['sign', 'verify-published']) assert.match(jobBlock(j), /\n {4}permissions:\n {6}contents: read\n/, `${j} 显式只读`);
  const uses = [...WORKFLOW.matchAll(/^\s*(?:-\s+)?uses:\s*(\S+)/gm)].map((m) => m[1]);
  assert.ok(uses.length >= 20);
  for (const u of uses) assert.match(u, /^[\w.-]+\/[\w.-]+@[0-9a-f]{40}$/, `action 必须固定到完整 SHA: ${u}`);
  assert.ok(!/DUOHELM_(SIGN_HOOK|MACOS_)/.test(WORKFLOW.replace(/^\s*#.*$/gm, '')), '不得在这里设置签名 / 公证环境变量');
});

test('release-package.yml：Secret 只有测试私钥一个，只出现在 sign job 的签名步骤里；Environment 只绑定 sign job', () => {
  const refs = [...WORKFLOW.matchAll(/\$\{\{\s*secrets\.([\w]+)\s*\}\}/g)].map((m) => m[1]);
  assert.deepEqual(refs, ['UPDATE_SIGNING_KEY_PRERELEASE']);
  const sign = jobBlock('sign');
  const step = sign.slice(sign.indexOf('- name: Sign the manifest with the prerelease test key'), sign.indexOf('# 反向自检'));
  assert.match(step, /\n {10}UPDATE_SIGNING_KEY_PRERELEASE: \$\{\{ secrets\.UPDATE_SIGNING_KEY_PRERELEASE \}\}\n/);
  assert.ok(sign.split('secrets.').length === 2 && step.includes('secrets.'), 'Secret 只能在签名步骤的 env 里');
  assert.ok(!/GITHUB_ENV|GITHUB_OUTPUT/.test(step), '签名步骤不得把私钥写进环境文件');
  assert.match(step, /trap 'rm -f "\$key"' EXIT/);
  assert.match(step, /umask 077/);
  assert.deepEqual([...WORKFLOW.matchAll(/^\s+environment:\s*(\S+)/gm)].map((m) => m[1]), ['release-prerelease']);
  assert.match(sign, /\n {4}environment: release-prerelease\n/);
  assert.ok(!/\n {4}environment:/.test(WORKFLOW.replace(sign, '')), '只有 sign job 进入 Environment');
});

test('release-package.yml：dry_run 默认 true；meta 校验 Tag / origin/main 祖先链 / 同名 Release；发布类 job 只在 publish=true 时运行', () => {
  const inputs = WORKFLOW.slice(WORKFLOW.indexOf('\n  workflow_dispatch:'), WORKFLOW.indexOf('\n  push:'));
  assert.match(inputs, /\n {6}dry_run:\n(?: {8}.*\n)*? {8}default: true\n(?: {8}.*\n)*? {8}type: boolean(?:\n|$)/);
  const meta = jobBlock('meta');
  assert.match(meta, /fetch-depth: 0/);
  assert.match(meta, /node packaging\/release-ci\.mjs meta/);
  assert.match(meta, /git merge-base --is-ancestor "\$GITHUB_SHA" refs\/remotes\/origin\/main/);
  assert.match(meta, /gh release view "\$TAG"/);
  assert.match(meta, /release_channel: \$\{\{ steps\.v\.outputs\.release_channel \}\}/);
  assert.match(meta, /publish: \$\{\{ steps\.v\.outputs\.publish \}\}/);
  assert.equal((meta.match(/if: steps\.v\.outputs\.publish == 'true'/g) ?? []).length, 2, '祖先链与同名 Release 检查只在发布时运行');
  // dry_run 不创建 Release、不进入 Environment：sign / publish / verify-published 都要求 publish == 'true'（verify-published 经 publish 成功传递）
  assert.match(jobBlock('sign'), /\n {4}if: \$\{\{ needs\.meta\.outputs\.publish == 'true' && needs\.meta\.outputs\.release_channel == 'prerelease' \}\}\n/);
  assert.match(jobBlock('publish'), /\n {4}if: \$\{\{ !cancelled\(\) && needs\.meta\.outputs\.publish == 'true' && needs\.release\.result == 'success' && \(needs\.sign\.result == 'success' \|\| \(needs\.meta\.outputs\.release_channel == 'stable' && needs\.sign\.result == 'skipped'\)\) \}\}\n/);
  assert.match(jobBlock('verify-published'), /needs\.publish\.result == 'success' && needs\.meta\.outputs\.release_channel == 'prerelease'/);
  for (const j of ['meta', 'build', 'release']) {
    const b = jobBlock(j);
    assert.ok(!/gh release (create|edit|upload)|environment:|secrets\./.test(b), `${j} 不得创建 Release、进入 Environment 或读 Secret`);
  }
});

test('release-package.yml：sign job 的反向自检（公钥验签、篡改 1 字节必须失败、新构建 duohelm 接受清单、上传目录无私钥与签名工具）', () => {
  const sign = jobBlock('sign');
  assert.match(sign, /-id "\$SIGN_KEY_ID" -manifest signed\/manifest\.json -out signed\/manifest\.json\.sig/);
  assert.match(sign, /verify -pub "\$PUBKEY_FILE" -manifest signed\/manifest\.json -sig signed\/manifest\.json\.sig/);
  assert.match(sign, /printf ' ' >> "\$tampered\/manifest\.json"/);
  assert.match(sign, /被篡改的清单居然通过了验签/);
  assert.match(sign, /update check --json --offline-dir signed --pubkey-file "\$PUBKEY_FILE"/);
  assert.match(sign, /update check --json --offline-dir "\$tampered" --pubkey-file "\$PUBKEY_FILE"; then/);
  assert.match(sign, /grep -E '\\\.key\$\|\\\.pub\$\|duohelm-sign'/);
  assert.match(sign, /release-ci\.mjs bundle --dist dist --bundle signed .*--channel prerelease/);
  assert.match(sign, /name: manifest-signed\n {10}path: signed\/\*/);
  // 公钥与 key_id 取自内置源码，且就是门禁决议的那一对
  const key = /keyIDPrerelease\s*=\s*"([^"]+)"/.exec(fs.readFileSync(path.join(REPO, 'internal/updatecli/builtin/builtin.go'), 'utf8'))?.[1];
  assert.equal(key, 'prerelease-2026');
  assert.match(sign, /s\/\^\[\[:space:\]\]\*keyIDPrerelease/);
  assert.match(sign, /s\/\^\[\[:space:\]\]\*pubKeyPrerelease/);
});

test('release-package.yml：publish job 创建 Draft、核对资产数、预发布才公开并覆盖 channel-prerelease，正式版停在 Draft 且不上传 .sig', () => {
  const publish = jobBlock('publish');
  assert.match(publish, /release-ci\.mjs bundle --dist dist --bundle bundle/);
  assert.match(publish, /name: \$\{\{ needs\.meta\.outputs\.release_channel == 'prerelease' && 'manifest-signed' \|\| 'manifest-unsigned' \}\}/);
  assert.match(publish, /gh release create "\$TAG" "\$\{flags\[@\]\}" "\$\{files\[@\]\}"/);
  assert.match(publish, /flags=\(--verify-tag --draft /);
  assert.match(publish, /gh release list --limit 1000 --json tagName/);
  assert.match(publish, /release-ci\.mjs assets --dist dist --bundle bundle/);
  // 公开只发生在预发布分支；正式版步骤只写 Summary
  const pub = publish.slice(publish.indexOf('- name: Publish the prerelease'));
  assert.match(pub, /if: env\.CHANNEL == 'prerelease'\n {8}run: \|\n(?: {10}.*\n)*? {10}gh release edit "\$TAG" --draft=false --prerelease --latest=false/);
  assert.equal((publish.match(/--draft=false/g) ?? []).length, 1);
  assert.match(publish, /if: env\.CHANNEL == 'stable'/);
  assert.match(publish, /gh release upload "\$CHANNEL_TAG" bundle\/manifest\.json bundle\/manifest\.json\.sig --clobber/);
  assert.match(publish, /CHANNEL_TAG: channel-prerelease/);
  assert.match(publish, /release-ci\.mjs channel-assets/);
  assert.equal((publish.match(/--clobber/g) ?? []).length, 1, '只有 channel-prerelease 的清单覆盖用 --clobber');
  // 版本 Release 先公开，再覆盖固定 Tag 的清单
  assert.ok(publish.indexOf('--draft=false') < publish.indexOf('--clobber'));
  // 创建 Release 绝不 --generate-notes / 新建 Tag
  assert.ok(!/--generate-notes|--target "\$TAG"/.test(publish.slice(0, publish.indexOf('Point channel-prerelease'))));
});

test('release-package.yml：发布后真实下载自检用新构建的 duohelm --manifest-url 拉本次清单，并核对跳转链', () => {
  const v = jobBlock('verify-published');
  assert.match(v, /name: release-linux-amd64/);
  assert.match(v, /update check --json --manifest-url "\$url"/);
  assert.match(v, /releases\/download\/channel-prerelease\/manifest\.json/);
  assert.match(v, /release-ci\.mjs check-result --version "\$VERSION"/);
  assert.match(v, /release-ci\.mjs redirects --builtin internal\/updatecli\/builtin\/builtin\.go/);
  assert.match(v, /curl -sS -L --proto '=https' --max-redirs 5 -r 0-0 -D/);
});

test('release-package.yml：构建矩阵与 RELEASE_MATRIX 一致（16 个制品）', () => {
  const fromWorkflow = new Set();
  const perKind = { windows: [['windows', 'amd64']], macos: [['darwin', 'arm64'], ['darwin', 'amd64']] };
  const stepRe = /name: Build (Windows|macOS) artifacts[^\n]*\n[^\n]*if: matrix\.kind == '(\w+)'\n[\s\S]*?for spec in ([^;]+); do/g;
  for (const m of WORKFLOW.matchAll(stepRe)) {
    for (const spec of m[3].trim().split(/\s+/)) {
      for (const [goos, goarch] of perKind[m[2]]) fromWorkflow.add(`${spec}:${goos}:${goarch}`);
    }
  }
  const linux = fs.readFileSync(path.join(REPO, 'packaging/linux/baseline-build.sh'), 'utf8');
  const specs = /specs="([^"]+)"/.exec(linux)[1].trim().split(/\s+/);
  for (const spec of specs) for (const arch of ['amd64', 'arm64']) fromWorkflow.add(`${spec}:linux:${arch}`);
  const appimage = /if \[ "\$\(uname -m\)" = x86_64 \]; then specs="\$\{specs\} (\S+)"; fi/.exec(linux)?.[1];
  assert.equal(appimage, 'desktop:appimage');
  fromWorkflow.add('desktop:appimage:linux:amd64');
  const want = new Set(RELEASE_MATRIX.map((m) => `${m.product}:${m.format}:${m.goos}:${m.goarch}`));
  assert.deepEqual([...fromWorkflow].sort(), [...want].sort());
  assert.equal(want.size, 16);
});

test('release-package.yml：不可信输入只经 env 传入脚本，不拼进 run 文本', () => {
  for (const line of WORKFLOW.split('\n')) {
    if (/\$\{\{\s*(inputs\.|github\.(ref_name|head_ref|event\.))/.test(line)) {
      assert.match(line, /^\s+[A-Z_]+:\s*\$\{\{/, `只能出现在 env 赋值里: ${line.trim()}`);
    }
  }
  assert.match(WORKFLOW, /VERSION: \$\{\{ needs\.meta\.outputs\.version \}\}/);
});

/** 一个 job 的步骤全文列表：去掉整行注释与空行，每项从 "      - " 开始，便于逐字比对（多一个 if / continue-on-error 都会不同）。 */
function jobSteps(name) {
  const code = jobBlock(name).split('\n').filter((l) => l.trim() !== '' && !/^\s*#/.test(l)).join('\n');
  return code.slice(code.indexOf('\n    steps:\n')).split(/\n(?= {6}- )/).slice(1);
}

test('release-package.yml：归档时间戳由 meta 统一计算并下发，build 在构建前拒绝空值', () => {
  assert.match(jobBlock('meta'), /\n {6}source_date_epoch: \$\{\{ steps\.epoch\.outputs\.source_date_epoch \}\}\n/);
  assert.match(jobBlock('meta'), /fetch-depth: 0/);
  // 逐字比对整个步骤：REF_TYPE 写死成 branch 会让 Tag 发布不报错地退回提交时间，加 if: false 或 continue-on-error 会让检查失效。
  const epoch = [
    '      - id: epoch',
    '        env:',
    '          REF_TYPE: ${{ github.ref_type }}',
    '          REF_NAME: ${{ github.ref_name }}',
    '        run: |',
    '          set -euo pipefail',
    '          node packaging/release-ci.mjs epoch | tee -a "$GITHUB_OUTPUT"',
  ].join('\n');
  assert.deepEqual(jobSteps('meta').filter((s) => /release-ci\.mjs epoch|id: epoch/.test(s)), [epoch]);

  const build = jobBlock('build');
  const head = build.slice(0, build.indexOf('\n    steps:\n'));
  assert.match(head, /\n {6}SOURCE_DATE_EPOCH: \$\{\{ needs\.meta\.outputs\.source_date_epoch \}\}\n/, '必须在 job 级 env，五个平台共用');
  const steps = jobSteps('build');
  const check = steps.indexOf('      - name: Require a valid SOURCE_DATE_EPOCH\n        run: node packaging/release-ci.mjs check-epoch');
  assert.ok(check > 0, '缺少 check-epoch 步骤，或它带了 if / continue-on-error 等改变行为的写法');
  const firstBuild = steps.findIndex((s) => /packaging\/linux\/baseline-build\.sh|node packaging\/build\.mjs/.test(s));
  assert.ok(firstBuild > check, 'check-epoch 必须早于所有构建步骤');

  // 除 job 级 env 与检查步骤的名字外不得再出现：步骤级 env、GITHUB_ENV、命令前缀、unset 都能绕开上面的检查。
  const code = WORKFLOW.split('\n').filter((l) => !/^\s*#/.test(l)).join('\n');
  assert.equal((code.match(/SOURCE_DATE_EPOCH/g) ?? []).length, 2, '不得在其他位置覆盖或清除 SOURCE_DATE_EPOCH');
  assert.ok(!/continue-on-error/.test(code), '发布流水线的任何 job 与步骤都不得忽略失败');
});

test('release-package.yml：三个平台都构建并调用验包与 verify-no-probes，Linux 在三个发行版容器里验装', () => {
  for (const s of ['packaging/linux/baseline-build.sh', 'verify-linux.sh deb', 'verify-linux.sh appimage', 'ubuntu:22.04 ubuntu:24.04 debian:12', 'packaging/windows/verify-nsis.sh', 'packaging/windows/verify-zip.sh', 'packaging/macos/verify-dmg.sh', 'node packaging/build.mjs']) {
    assert.ok(WORKFLOW.includes(s), `缺少 ${s}`);
  }
  const scans = WORKFLOW.match(/packaging\/verify-no-probes\.mjs/g) ?? [];
  assert.ok(scans.length >= 5, `verify-no-probes 调用次数 ${scans.length}`);
  // 汇总 job 在生成清单之前扫描最终发布集合
  const release = jobBlock('release');
  assert.ok(release.indexOf('verify-no-probes.mjs dist') > 0);
  assert.ok(release.indexOf('verify-no-probes.mjs dist') < release.indexOf('release-manifest.mjs'));
  // build.mjs 的产品 / 格式组合必须是矩阵里合法的（Windows 与 macOS 腿；Linux 腿的组合由 baseline-build.sh 决定）
  const perKind = { windows: 'windows', macos: 'darwin' };
  const stepRe = /name: Build (Windows|macOS) artifacts[^\n]*\n[^\n]*if: matrix\.kind == '(\w+)'\n[\s\S]*?for spec in ([^;]+); do/g;
  let seen = 0;
  for (const m of WORKFLOW.matchAll(stepRe)) {
    for (const spec of m[3].trim().split(/\s+/)) {
      const [product, format] = spec.split(':');
      assert.doesNotThrow(() => validateRequest({ product, format, version: '1.2.3', goos: perKind[m[2]], goarch: 'amd64' }), `${m[2]} 腿的 ${spec} 不在打包矩阵里`);
      seen++;
    }
  }
  assert.equal(seen, 7, 'Windows 5 个 + macOS 2 个构建组合');
});

test('release-package.yml：uv 版本读自 Taskfile.yml；制品上传不含暂存 / 工作目录、私钥与签名工具；清单先落未签名目录再用临时测试密钥签名并做负向自检', () => {
  assert.match(WORKFLOW, /sed -n 's\/\^  UV_VERSION: \*\/\/p' Taskfile\.yml/);
  assert.match(WORKFLOW, /version: \$\{\{ env\.UV_VERSION \}\}/);
  const paths = [...WORKFLOW.matchAll(/^\s+path: (.+)$/gm)].map((m) => m[1].trim());
  const downloads = ['dist', 'unsigned', 'bundle'];
  assert.deepEqual(paths.filter((p) => !downloads.includes(p)), ['${{ runner.temp }}/out/duohelm-*', 'unsigned/*', 'signed/*', 'signed/*']);
  for (const p of paths) assert.ok(!/stage|work|\.key|duohelm-sign/.test(p), p);
  // 制品名互不重叠：下载 release-* 只会拿到各平台的构建产物
  const names = new Set([...WORKFLOW.matchAll(/^\s+name: ((?:release|manifest)-.+)$/gm)].map((m) => m[1].trim()));
  assert.deepEqual([...names].sort(), ['manifest-signed', 'manifest-test-signed', 'manifest-unsigned', 'release-${{ matrix.name }}', 'release-linux-amd64'].sort());
  assert.match(WORKFLOW, /genkey -id test-release/);
  assert.match(WORKFLOW, /go build -o "\$RUNNER_TEMP\/duohelm-sign"/);
  assert.match(WORKFLOW, /printf ' ' >> "\$RUNNER_TEMP\/tampered\.json"/);
  assert.match(WORKFLOW, /--manifest unsigned\/manifest\.json --checksums unsigned\/SHA256SUMS/);
});
