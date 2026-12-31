/**
 * packaging/release-ci.mjs 的离线测试（Issue #151 U2）：发布流水线里“判断对不对”的逻辑——Tag 与触发上下文、发布集合与摘要校验、
 * 资产核对、Release Notes、发布后自检结果与跳转链白名单。工作流本身的结构约束在 scripts/packaging-release.test.mjs。
 * 全部在临时目录里用假制品运行，不联网；子进程只有 git（时间戳用例，操作临时目录里的本地仓库，环境经 isolatedEnv 隔离）。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { isolatedEnv } from './test-support.mjs';
import {
  CHANNEL_RELEASE_TAG,
  EXPECTED_REPOSITORY,
  RELEASE_MATRIX,
  assertAssetNames,
  assertChannelRelease,
  assertCheckResult,
  assertRedirectChain,
  assertReleaseEpoch,
  bundleFiles,
  builtinHosts,
  expectedArtifacts,
  main,
  renderNotes,
  resolveMeta,
  resolveSourceDateEpoch,
  verifyBundle,
} from '../packaging/release-ci.mjs';
import { RELEASE_TAG_RE, versionFromTag } from '../packaging/lib/validate.mjs';
import { buildRelease } from '../packaging/release-manifest.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const BUILTIN = fs.readFileSync(path.join(REPO, 'internal', 'updatecli', 'builtin', 'builtin.go'), 'utf8');
const NOW = new Date('2026-12-20T00:00:00.000Z');

function tmp(t) {
  const d = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-release-ci-'));
  t.after(() => fs.rmSync(d, { recursive: true, force: true }));
  return d;
}

/** 造一套完整的发布集合：制品目录（含 .sha256）与由真实生成器产出的清单目录。 */
function fixture(t, version, channel) {
  const root = tmp(t);
  const dist = path.join(root, 'dist');
  const bundle = path.join(root, 'bundle');
  fs.mkdirSync(dist);
  fs.mkdirSync(bundle);
  for (const n of expectedArtifacts(version)) {
    const data = Buffer.from(`bytes of ${n}`);
    fs.writeFileSync(path.join(dist, n), data);
    fs.writeFileSync(path.join(dist, `${n}.sha256`), `${crypto.createHash('sha256').update(data).digest('hex')}  ${n}\n`);
  }
  const r = buildRelease({ dir: dist, version, baseUrl: `https://github.com/${EXPECTED_REPOSITORY}/releases/download/v${version}`, now: NOW });
  fs.writeFileSync(path.join(bundle, 'manifest.json'), `${JSON.stringify(r.manifest, null, 2)}\n`);
  fs.writeFileSync(path.join(bundle, 'SHA256SUMS'), r.checksums);
  if (channel === 'prerelease') fs.writeFileSync(path.join(bundle, 'manifest.json.sig'), 'signature\n');
  return { root, dist, bundle, args: { distDir: dist, bundleDir: bundle, version, channel, repository: EXPECTED_REPOSITORY } };
}

// ---------------------------------------------------------------- Tag 与触发上下文

test('Tag 正则与 internal/update 的严格 SemVer 同口径：v 加 SemVer，其余一律拒绝', () => {
  for (const [tag, version] of [['v1.2.3', '1.2.3'], ['v0.1.0-alpha.1', '0.1.0-alpha.1'], ['v1.0.0-rc.1', '1.0.0-rc.1'], ['v10.20.30-a-b.0', '10.20.30-a-b.0']]) {
    assert.equal(versionFromTag(tag), version, tag);
  }
  for (const tag of ['1.2.3', 'V1.2.3', 'vv1.2.3', 'v1.2', 'v01.2.3', 'v1.2.3+build', 'v1.2.3-', 'v1.2.3-01', 'v1.2.3-alpha..1', 'v1.2.3\n', ' v1.2.3', 'v1.2.3 ', 'vdev', 'v', '', undefined, 'channel-prerelease']) {
    assert.throws(() => versionFromTag(tag), /Tag|版本号/, JSON.stringify(tag));
  }
  assert.ok(RELEASE_TAG_RE.test('v0.1.0-alpha.1'));
});

test('resolveMeta：Tag 推送发布，渠道由版本号决定', () => {
  const base = { eventName: 'push', refType: 'tag', inputVersion: '', inputDryRun: '', repository: EXPECTED_REPOSITORY };
  assert.deepEqual(resolveMeta({ ...base, refName: 'v0.1.0-alpha.1' }), { version: '0.1.0-alpha.1', tag: 'v0.1.0-alpha.1', release_channel: 'prerelease', publish: 'true' });
  assert.deepEqual(resolveMeta({ ...base, refName: 'v1.0.0' }), { version: '1.0.0', tag: 'v1.0.0', release_channel: 'stable', publish: 'true' });
  assert.throws(() => resolveMeta({ ...base, refName: 'v1.0' }), /Tag/);
  assert.throws(() => resolveMeta({ ...base, refType: 'branch', refName: 'main' }), /必须是 Tag/);
  assert.throws(() => resolveMeta({ ...base, refName: 'v1.0.0', repository: 'someone/DuoHelm' }), /只有 xiaoapple0\/DuoHelm 能发布/);
});

test('resolveMeta：手动触发默认 dry_run 不发布，也不要求 Tag 或官方仓库；dry_run=false 只能从对应 Tag 运行', () => {
  const dispatch = { eventName: 'workflow_dispatch', refType: 'branch', refName: 'feature/x', inputVersion: '0.1.0-alpha.1', inputDryRun: 'true', repository: 'fork/DuoHelm' };
  assert.deepEqual(resolveMeta(dispatch), { version: '0.1.0-alpha.1', tag: 'v0.1.0-alpha.1', release_channel: 'prerelease', publish: 'false' });
  assert.throws(() => resolveMeta({ ...dispatch, inputDryRun: 'false' }), /只能从 Tag v0\.1\.0-alpha\.1 运行/);
  assert.throws(() => resolveMeta({ ...dispatch, inputDryRun: 'false', refType: 'tag', refName: 'v0.1.0-alpha.2', repository: EXPECTED_REPOSITORY }), /只能从 Tag/);
  assert.equal(resolveMeta({ ...dispatch, inputDryRun: 'false', refType: 'tag', refName: 'v0.1.0-alpha.1', repository: EXPECTED_REPOSITORY }).publish, 'true');
  // dry_run 缺失、空或写法不规范一律拒绝，不能退化成“发布”或“不发布”
  for (const bad of ['', undefined, 'TRUE', '1', 'yes']) assert.throws(() => resolveMeta({ ...dispatch, inputDryRun: bad }), /dry_run/, String(bad));
  assert.throws(() => resolveMeta({ ...dispatch, inputVersion: 'v0.1.0' }), /SemVer|版本号/);
  assert.throws(() => resolveMeta({ ...dispatch, eventName: 'pull_request' }), /不支持的触发事件/);
});

test('CLI meta：从环境变量读入，输出 key=value 行', () => {
  const out = main(['meta'], { EVENT_NAME: 'push', REF_TYPE: 'tag', REF_NAME: 'v0.1.0-alpha.1', INPUT_VERSION: '', INPUT_DRY_RUN: '', REPOSITORY: EXPECTED_REPOSITORY });
  assert.equal(out, 'version=0.1.0-alpha.1\ntag=v0.1.0-alpha.1\nrelease_channel=prerelease\npublish=true\n');
});

// ---------------------------------------------------------------- 归档时间戳（SOURCE_DATE_EPOCH，Issue #174）

const COMMIT_TIME = 1750000000;
const TAG_TIME = 1760000000;

/** 上游仓库（一个提交、一个附注 Tag、一个轻量 Tag）与它的克隆；提交时间与打 Tag 时间刻意不同。 */
function gitFixture(t) {
  const root = tmp(t);
  const origin = path.join(root, 'origin');
  const clone = path.join(root, 'clone');
  const env = isolatedEnv({ GIT_AUTHOR_DATE: `${COMMIT_TIME} +0800`, GIT_COMMITTER_DATE: `${COMMIT_TIME} +0800` });
  const git = (cwd, args, extra = {}) => {
    const r = spawnSync('git', args, { cwd, env: { ...env, ...extra }, encoding: 'utf8' });
    assert.equal(r.status, 0, `git ${args.join(' ')}: ${r.stderr}`);
    return r.stdout.trim();
  };
  fs.mkdirSync(origin);
  git(origin, ['init', '-q']);
  git(origin, ['commit', '-q', '--allow-empty', '-m', 'one']);
  git(origin, ['tag', '-a', 'v1.0.0', '-m', 'annotated'], { GIT_COMMITTER_DATE: `${TAG_TIME} +0800` });
  git(origin, ['tag', 'v1.0.1']);
  git(root, ['clone', '-q', origin, clone]);
  const sha = git(clone, ['rev-parse', 'HEAD']);
  return { origin, clone, sha, git, args: { refType: 'tag', refName: 'v1.0.0', sha, cwd: clone, env } };
}

test('assertReleaseEpoch：只接受 1980–2107 的非负整数秒；空值不得回退到 2020-01-01', () => {
  assert.equal(assertReleaseEpoch('1760000000'), '1760000000');
  assert.equal(assertReleaseEpoch('315532800'), '315532800');
  assert.equal(assertReleaseEpoch('4354819199'), '4354819199');
  for (const bad of [undefined, null, '', ' ', 'abc', '-1', '1.5', '1e9', '1760000000\n', ' 1760000000', '0', '315532799', '4354819200', '99999999999999999999']) {
    assert.throws(() => assertReleaseEpoch(bad), /SOURCE_DATE_EPOCH/, JSON.stringify(bad));
  }
});

test('resolveSourceDateEpoch：附注 Tag 被 actions/checkout 覆盖成轻量引用后，仍取到打 Tag 时间而不是提交时间', (t) => {
  const f = gitFixture(t);
  f.git(f.clone, ['update-ref', 'refs/tags/v1.0.0', f.sha]);
  // 前提：覆盖后直接读本地 Tag 只能得到提交时间
  assert.equal(f.git(f.clone, ['for-each-ref', '--format=%(creatordate:unix)', 'refs/tags/v1.0.0']), String(COMMIT_TIME));
  assert.equal(resolveSourceDateEpoch(f.args), String(TAG_TIME));
});

test('resolveSourceDateEpoch：轻量 Tag 与分支取提交时间', (t) => {
  const f = gitFixture(t);
  assert.equal(resolveSourceDateEpoch({ ...f.args, refName: 'v1.0.1' }), String(COMMIT_TIME));
  assert.equal(resolveSourceDateEpoch({ ...f.args, refType: 'branch', refName: 'feature/x' }), String(COMMIT_TIME));
});

test('resolveSourceDateEpoch：Tag 已移动、已删除、上游不可达或输入不合法一律失败', (t) => {
  const f = gitFixture(t);
  for (const refName of ['', undefined, 'v1.0.0:refs/heads/x', 'v1.0.*', 'v1 0', 'v1.0.0\nx']) {
    assert.throws(() => resolveSourceDateEpoch({ ...f.args, refName }), /Tag 名不合法/, JSON.stringify(refName));
  }
  for (const sha of ['', undefined, 'HEAD', f.sha.slice(0, 12)]) assert.throws(() => resolveSourceDateEpoch({ ...f.args, sha }), /提交哈希/, String(sha));
  for (const refType of ['', undefined, 'TAG']) assert.throws(() => resolveSourceDateEpoch({ ...f.args, refType }), /ref 类型/, String(refType));
  f.git(f.origin, ['commit', '-q', '--allow-empty', '-m', 'two']);
  f.git(f.origin, ['tag', '-f', '-a', 'v1.0.0', '-m', 'moved']);
  assert.throws(() => resolveSourceDateEpoch(f.args), /不是触发本次运行的提交/);
  f.git(f.origin, ['tag', '-d', 'v1.0.1']);
  assert.throws(() => resolveSourceDateEpoch({ ...f.args, refName: 'v1.0.1' }), /git fetch/, '本地还有同名 Tag 也不能沿用');
  f.git(f.clone, ['remote', 'set-url', 'origin', path.join(f.origin, 'gone')]);
  assert.throws(() => resolveSourceDateEpoch(f.args), /git fetch/);
});

test('CLI epoch / check-epoch：输出 source_date_epoch 行；空值以失败告终', (t) => {
  const f = gitFixture(t);
  const env = { ...f.args.env, REF_TYPE: 'tag', REF_NAME: 'v1.0.0', GITHUB_SHA: f.sha };
  const r = spawnSync(process.execPath, [path.join(REPO, 'packaging', 'release-ci.mjs'), 'epoch'], { cwd: f.clone, env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.equal(r.stdout, `source_date_epoch=${TAG_TIME}\n`);
  assert.match(main(['check-epoch'], { SOURCE_DATE_EPOCH: String(TAG_TIME) }), /2025-10-09T08:53:20/);
  assert.throws(() => main(['check-epoch'], { SOURCE_DATE_EPOCH: '' }), /SOURCE_DATE_EPOCH/);
  assert.throws(() => main(['check-epoch'], {}), /SOURCE_DATE_EPOCH/);
});

// ---------------------------------------------------------------- 发布集合

test('RELEASE_MATRIX：五个平台共 16 个制品，macOS 不做 Universal，AppImage 只有 amd64', () => {
  assert.equal(RELEASE_MATRIX.length, 16);
  assert.equal(expectedArtifacts('0.1.0-alpha.1').length, 16);
  const platforms = new Set(RELEASE_MATRIX.map((m) => `${m.goos}/${m.goarch}`));
  assert.deepEqual([...platforms].sort(), ['darwin/amd64', 'darwin/arm64', 'linux/amd64', 'linux/arm64', 'windows/amd64']);
  assert.deepEqual(RELEASE_MATRIX.filter((m) => m.format === 'appimage').map((m) => m.goarch), ['amd64']);
  assert.ok(!expectedArtifacts('0.1.0-alpha.1').some((n) => /universal/i.test(n)));
});

test('bundleFiles：预发布带 .sig，正式版只有未签名清单', () => {
  assert.deepEqual(bundleFiles('prerelease'), ['SHA256SUMS', 'manifest.json', 'manifest.json.sig']);
  assert.deepEqual(bundleFiles('stable'), ['SHA256SUMS', 'manifest.json']);
  assert.throws(() => bundleFiles('beta'), /未知发布渠道/);
});

test('verifyBundle：完整集合通过，返回 16 个制品加清单文件', (t) => {
  for (const [version, channel, count] of [['0.1.0-alpha.1', 'prerelease', 19], ['1.0.0', 'stable', 18]]) {
    const f = fixture(t, version, channel);
    const r = verifyBundle(f.args);
    assert.equal(r.names.length, count, channel);
    assert.equal(r.paths.length, count);
    assert.ok(r.names.includes('manifest.json'));
    assert.equal(r.names.includes('manifest.json.sig'), channel === 'prerelease');
    assert.ok(!r.names.some((n) => n.endsWith('.sha256')), '旁路文件不上传');
  }
});

test('verifyBundle：少一个、多一个、摘要不符的制品都拒绝', (t) => {
  const f = fixture(t, '0.1.0-alpha.1', 'prerelease');
  const victim = expectedArtifacts('0.1.0-alpha.1')[0];
  const body = fs.readFileSync(path.join(f.dist, victim));
  fs.rmSync(path.join(f.dist, victim));
  assert.throws(() => verifyBundle(f.args), /制品集合不符.*缺少/);
  fs.writeFileSync(path.join(f.dist, victim), 'tampered');
  assert.throws(() => verifyBundle(f.args), /摘要与 SHA256SUMS 不符/);
  fs.writeFileSync(path.join(f.dist, victim), body);
  verifyBundle(f.args);
  fs.writeFileSync(path.join(f.dist, 'duohelm-0.1.0-alpha.1-linux-amd64.zip'), 'x');
  assert.throws(() => verifyBundle(f.args), /制品集合不符.*多出/);
});

test('verifyBundle：清单目录里出现私钥、公钥、签名工具或缺少 .sig 都拒绝；正式版带 .sig 也拒绝', (t) => {
  for (const extra of ['test-release.key', 'prerelease-2026.key', 'prerelease-2026.pub', 'duohelm-sign', 'duohelm-sign.exe']) {
    const f = fixture(t, '0.1.0-alpha.1', 'prerelease');
    fs.writeFileSync(path.join(f.bundle, extra), 'secret');
    assert.throws(() => verifyBundle(f.args), /清单目录不符.*多出/, extra);
  }
  const noSig = fixture(t, '0.1.0-alpha.1', 'prerelease');
  fs.rmSync(path.join(noSig.bundle, 'manifest.json.sig'));
  assert.throws(() => verifyBundle(noSig.args), /清单目录不符.*缺少/);
  const stableSig = fixture(t, '1.0.0', 'stable');
  fs.writeFileSync(path.join(stableSig.bundle, 'manifest.json.sig'), 'sig');
  assert.throws(() => verifyBundle(stableSig.args), /清单目录不符.*多出/);
  const emptySig = fixture(t, '0.1.0-alpha.1', 'prerelease');
  fs.writeFileSync(path.join(emptySig.bundle, 'manifest.json.sig'), '');
  assert.throws(() => verifyBundle(emptySig.args), /空文件/);
});

test('verifyBundle：渠道与版本号不符、SHA256SUMS 或清单被改动都拒绝', (t) => {
  const f = fixture(t, '0.1.0-alpha.1', 'prerelease');
  assert.throws(() => verifyBundle({ ...f.args, channel: 'stable' }), /渠道/);
  const sums = path.join(f.bundle, 'SHA256SUMS');
  const good = fs.readFileSync(sums, 'utf8');
  fs.writeFileSync(sums, good.replace(/^[0-9a-f]/, (c) => (c === '0' ? '1' : '0')));
  assert.throws(() => verifyBundle(f.args), /摘要与 SHA256SUMS 不符/);
  fs.writeFileSync(sums, good.trimEnd());
  assert.throws(() => verifyBundle(f.args), /以换行结尾/);
  fs.writeFileSync(sums, `${good}${good.split('\n')[0]}\n`);
  assert.throws(() => verifyBundle(f.args), /重复/);
  fs.writeFileSync(sums, good);

  const mf = path.join(f.bundle, 'manifest.json');
  const manifest = JSON.parse(fs.readFileSync(mf, 'utf8'));
  const write = (m) => fs.writeFileSync(mf, JSON.stringify(m));
  write({ ...manifest, version: '0.1.0-alpha.2' });
  assert.throws(() => verifyBundle(f.args), /manifest\.json 的版本/);
  write({ ...manifest, artifacts: manifest.artifacts.map((a, i) => (i ? a : { ...a, url: a.url.replace('/xiaoapple0/', '/evil/') })) });
  assert.throws(() => verifyBundle(f.args), /不在本次 Release 的下载地址下/);
  write({ ...manifest, artifacts: manifest.artifacts.map((a, i) => (i ? a : { ...a, sha256: '0'.repeat(64) })) });
  assert.throws(() => verifyBundle(f.args), /摘要与 SHA256SUMS 不符/);
  write({ ...manifest, artifacts: manifest.artifacts.map((a, i) => (i ? a : { ...a, size: a.size + 1 })) });
  assert.throws(() => verifyBundle(f.args), /大小与文件不符/);
  write({ ...manifest, artifacts: [] });
  assert.throws(() => verifyBundle(f.args), /没有任何制品/);
  fs.writeFileSync(mf, '{');
  assert.throws(() => verifyBundle(f.args), /不是合法 JSON/);
});

// ---------------------------------------------------------------- 资产核对与 Release Notes

test('assertAssetNames：集合必须恰好相等（缺、多、重复都失败）', () => {
  const j = (names) => JSON.stringify({ assets: names.map((name) => ({ name })) });
  assertAssetNames(j(['a', 'b']), ['b', 'a']);
  assert.throws(() => assertAssetNames(j(['a']), ['a', 'b']), /缺少 \[b\]/);
  assert.throws(() => assertAssetNames(j(['a', 'b', 'c']), ['a', 'b']), /多出 \[c\]/);
  assert.throws(() => assertAssetNames(j(['a', 'a']), ['a']), /Release 资产不符/);
  assert.throws(() => assertAssetNames('{}', ['a']), /没有 assets/);
  assert.throws(() => assertAssetNames('not json', ['a']), /不是合法 JSON/);
});

test('assertChannelRelease：必须是已公开的预发布 Release，且只有 manifest.json 与 manifest.json.sig', () => {
  const j = (o) => JSON.stringify({ isDraft: false, isPrerelease: true, assets: [{ name: 'manifest.json' }, { name: 'manifest.json.sig' }], ...o });
  assertChannelRelease(j({}));
  assert.throws(() => assertChannelRelease(j({ isPrerelease: false })), /预发布 Release/);
  assert.throws(() => assertChannelRelease(j({ isDraft: true })), /预发布 Release/);
  assert.throws(() => assertChannelRelease(j({ assets: [{ name: 'manifest.json' }] })), /缺少/);
  assert.throws(() => assertChannelRelease(j({ assets: [{ name: 'manifest.json' }, { name: 'manifest.json.sig' }, { name: 'duohelm.zip' }] })), /多出/);
  assert.equal(CHANNEL_RELEASE_TAG, 'channel-prerelease');
});

test('renderNotes：带版本、提交、校验和；预发布与正式版措辞不同', (t) => {
  const pre = fixture(t, '0.1.0-alpha.1', 'prerelease');
  const sha = 'a'.repeat(40);
  const notes = renderNotes({ bundleDir: pre.bundle, version: '0.1.0-alpha.1', channel: 'prerelease', repository: EXPECTED_REPOSITORY, sha, runUrl: 'https://example.invalid/run/1' });
  assert.match(notes, /^# DuoHelm 0\.1\.0-alpha\.1/);
  assert.match(notes, /预发布版本/);
  assert.ok(notes.includes(sha));
  assert.ok(notes.includes(fs.readFileSync(path.join(pre.bundle, 'SHA256SUMS'), 'utf8').trimEnd()));
  const stable = fixture(t, '1.0.0', 'stable');
  const sn = renderNotes({ bundleDir: stable.bundle, version: '1.0.0', channel: 'stable', repository: EXPECTED_REPOSITORY, sha, runUrl: 'https://example.invalid/run/1' });
  assert.match(sn, /保持 Draft/);
  assert.match(sn, /未签名/);
});

// ---------------------------------------------------------------- 发布后自检

test('assertCheckResult：清单版本必须是本次版本、二进制版本相同、没有可用更新', () => {
  const ok = { component: 'duohelm', current_version: '0.1.0-alpha.1', latest_version: '0.1.0-alpha.1', update_available: false };
  assertCheckResult(JSON.stringify(ok), '0.1.0-alpha.1');
  assert.throws(() => assertCheckResult(JSON.stringify({ ...ok, latest_version: '0.1.0-alpha.0' }), '0.1.0-alpha.1'), /清单版本/);
  assert.throws(() => assertCheckResult(JSON.stringify({ ...ok, current_version: 'dev' }), '0.1.0-alpha.1'), /二进制版本/);
  assert.throws(() => assertCheckResult(JSON.stringify({ ...ok, update_available: true }), '0.1.0-alpha.1'), /报告有可用更新/);
  const { update_available: _drop, ...missing } = ok;
  assert.throws(() => assertCheckResult(JSON.stringify(missing), '0.1.0-alpha.1'), /报告有可用更新/, '缺字段不等于 false');
  assert.throws(() => assertCheckResult('', '0.1.0-alpha.1'), /不是合法 JSON/);
});

test('builtinHosts：从 builtin.go 取更新源白名单，且与决议一致', () => {
  assert.deepEqual(builtinHosts(BUILTIN).sort(), ['github.com:443', 'release-assets.githubusercontent.com:443']);
  assert.throws(() => builtinHosts('package x'), /无法核对跳转链/);
});

test('assertRedirectChain：每一跳都必须在白名单内，必须有跳转，最终必须 2xx', () => {
  const allowed = builtinHosts(BUILTIN);
  const chain = (...locations) => `${locations.map((l) => `HTTP/2 302\r\nlocation: ${l}\r\n\r\n`).join('')}HTTP/2 206\r\ncontent-length: 1\r\n\r\n`;
  assert.equal(assertRedirectChain(chain('https://release-assets.githubusercontent.com/github-production-release-asset/x?sig=1'), allowed), 1);
  assert.equal(assertRedirectChain(chain('https://github.com/x/y', 'https://release-assets.githubusercontent.com/z'), allowed), 2);
  assert.throws(() => assertRedirectChain(chain('https://objects.githubusercontent.com/x'), allowed), /不在更新源白名单/);
  assert.throws(() => assertRedirectChain(chain('https://github.com:8443/x'), allowed), /不在更新源白名单/);
  assert.throws(() => assertRedirectChain(chain('https://release-assets.githubusercontent.com.evil.example/x'), allowed), /不在更新源白名单/);
  assert.throws(() => assertRedirectChain(chain('http://github.com/x'), allowed), /非 HTTPS/);
  assert.throws(() => assertRedirectChain(chain('/relative'), allowed), /不是绝对 URL/);
  assert.throws(() => assertRedirectChain('HTTP/2 200\r\n\r\n', allowed), /没有观察到任何跳转/);
  assert.throws(() => assertRedirectChain('HTTP/2 302\r\nlocation: https://github.com/x\r\n\r\nHTTP/2 404\r\n\r\n', allowed), /不是 2xx/);
  assert.throws(() => assertRedirectChain('', allowed), /没有任何状态行/);
});

test('CLI 子命令：未知子命令与缺少参数都报错', () => {
  assert.throws(() => main(['nope']), /未知子命令/);
  assert.throws(() => main(['bundle']), /缺少 --dist/);
  assert.throws(() => main(['notes', '--bundle', 'x', '--version', '1.0.0', '--channel', 'stable', '--repository', 'a/b', '--sha', 'abc', '--run-url', 'u']), /40 位提交哈希/);
});
