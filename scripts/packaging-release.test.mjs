/**
 * packaging/release-manifest.mjs 与 .github/workflows/release-package.yml 的离线测试（Issue #87 P8.3b）。
 *
 * 工作流只有 workflow_dispatch / v* tag 才会真正运行，常规 PR CI 跑不到它，所以它的结构性约束（触发器、权限、action 固定到 SHA、
 * 每个平台都调用验包与“不含 probes”校验、不接触凭证、不上传私钥与暂存目录）在这里以静态测试守住。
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
import { workflowRunsOnMainPush } from './check-repo-guards.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const WORKFLOW = fs.readFileSync(path.join(REPO, '.github', 'workflows', 'release-package.yml'), 'utf8').replace(/\r\n/g, '\n');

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
  assert.equal(m.artifacts.length, 7);
  const find = (o, a, c, ch) => m.artifacts.find((e) => e.os === o && e.arch === a && e.component === c && e.channel === ch);
  assert.equal(find('linux', 'amd64', 'duohelm', 'archive').format, 'tar.gz');
  assert.equal(find('windows', 'amd64', 'duohelm', 'archive').format, 'zip');
  assert.equal(find('windows', 'amd64', 'duohelm-gateway', 'nsis').format, 'exe');
  assert.equal(find('windows', 'amd64', 'duohelm-desktop', 'nsis').format, 'exe');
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
  assert.equal(r.checksums.trim().split('\n').length, 8, 'AppImage 也在 SHA256SUMS 里');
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

test('release-package.yml：权限只读、action 全部固定到 40 位 SHA、不使用任何 secrets', () => {
  assert.match(WORKFLOW, /\npermissions:\n {2}contents: read\n/);
  assert.ok(!/^\s+[\w-]+: *(write|admin)\s*$/m.test(WORKFLOW), '不得申请 write 权限');
  const uses = [...WORKFLOW.matchAll(/^\s*(?:-\s+)?uses:\s*(\S+)/gm)].map((m) => m[1]);
  assert.ok(uses.length >= 10);
  for (const u of uses) assert.match(u, /^[\w.-]+\/[\w.-]+@[0-9a-f]{40}$/, `action 必须固定到完整 SHA: ${u}`);
  assert.ok(!/\$\{\{\s*secrets\./.test(WORKFLOW), '本工作流不接触任何 secrets（签名与公证由环境变量门控，这里不设置）');
  assert.ok(!/DUOHELM_(SIGN_HOOK|MACOS_)/.test(WORKFLOW.replace(/^\s*#.*$/gm, '')), '不得在这里设置签名 / 公证环境变量');
});

test('release-package.yml：不可信输入只经 env 传入脚本，不拼进 run 文本', () => {
  for (const line of WORKFLOW.split('\n')) {
    if (/\$\{\{\s*(inputs\.|github\.(ref_name|head_ref|event\.))/.test(line)) {
      assert.match(line, /^\s+[A-Z_]+:\s*\$\{\{/, `只能出现在 env 赋值里: ${line.trim()}`);
    }
  }
  assert.match(WORKFLOW, /VERSION: \$\{\{ needs\.meta\.outputs\.version \}\}/);
});

test('release-package.yml：三个平台都构建并调用验包与 verify-no-probes，Linux 在三个发行版容器里验装', () => {
  for (const s of ['packaging/linux/baseline-build.sh', 'verify-linux.sh deb', 'verify-linux.sh appimage', 'ubuntu:22.04 ubuntu:24.04 debian:12', 'packaging/windows/verify-nsis.sh', 'packaging/macos/verify-dmg.sh', 'node packaging/build.mjs']) {
    assert.ok(WORKFLOW.includes(s), `缺少 ${s}`);
  }
  const scans = WORKFLOW.match(/packaging\/verify-no-probes\.mjs/g) ?? [];
  assert.ok(scans.length >= 5, `verify-no-probes 调用次数 ${scans.length}`);
  // 汇总 job 在生成清单之前扫描最终发布集合
  const release = WORKFLOW.slice(WORKFLOW.indexOf('\n  release:\n'));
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
  assert.equal(seen, 6, 'Windows 4 个 + macOS 2 个构建组合');
});

test('release-package.yml：uv 版本读自 Taskfile.yml；制品上传不含暂存 / 工作目录、私钥与签名工具；清单用临时测试密钥签名并做负向自检', () => {
  assert.match(WORKFLOW, /sed -n 's\/\^  UV_VERSION: \*\/\/p' Taskfile\.yml/);
  assert.match(WORKFLOW, /version: \$\{\{ env\.UV_VERSION \}\}/);
  const paths = [...WORKFLOW.matchAll(/^\s+path: (.+)$/gm)].map((m) => m[1].trim());
  assert.deepEqual(paths.filter((p) => p !== 'dist'), ['${{ runner.temp }}/out/duohelm-*', 'signed/*']);
  for (const p of paths) assert.ok(!/stage|work|\.key|duohelm-sign/.test(p), p);
  assert.match(WORKFLOW, /genkey -id test-release/);
  assert.match(WORKFLOW, /go build -o "\$RUNNER_TEMP\/duohelm-sign"/);
  assert.match(WORKFLOW, /printf ' ' >> "\$RUNNER_TEMP\/tampered\.json"/);
  assert.match(WORKFLOW, /--manifest signed\/manifest\.json --checksums signed\/SHA256SUMS/);
});
