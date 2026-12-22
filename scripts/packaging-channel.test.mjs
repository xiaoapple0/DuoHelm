/**
 * 发布渠道与内置更新配置注入的离线测试（Issue #151 U1）：渠道由版本号推导、--channel 校验、-ldflags 只注入链接了内置更新配置的二进制、
 * 渠道名与 Go 侧 internal/updatecli/builtin 一致、各产品的验包脚本逐个检查随包可执行文件的 --version。
 * 外部命令一律用假执行器，不联网。
 */
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { main, parseCli } from '../packaging/build.mjs';
import { CHANNEL_VAR, GO_PACKAGES, goBuildCommand, ldflags, readUvVersion } from '../packaging/lib/stage.mjs';
import { PRODUCTS, RELEASE_CHANNELS, releaseChannelOf, validateRequest } from '../packaging/lib/validate.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const HOST = { platform: 'linux', arch: 'x64' };
const CHANNEL_FLAG = '-X github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel';

function tmp(t) {
  const d = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-pkg-channel-'));
  t.after(() => fs.rmSync(d, { recursive: true, force: true }));
  return d;
}

test('渠道名与 Go 侧 internal/updatecli/builtin 的常量、注入变量一致', () => {
  const src = fs.readFileSync(path.join(REPO, 'internal', 'updatecli', 'builtin', 'builtin.go'), 'utf8');
  const stable = /ChannelStable\s*=\s*"([^"]+)"/.exec(src)?.[1];
  const pre = /ChannelPrerelease\s*=\s*"([^"]+)"/.exec(src)?.[1];
  assert.deepEqual([stable, pre], [...RELEASE_CHANNELS]);
  assert.match(src, /^var channel string$/m, '注入目标必须是未初始化的 string 变量 channel（-X 只能改字符串变量）');
  assert.equal(CHANNEL_VAR, 'github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel');
});

test('releaseChannelOf：带预发布标识为 prerelease，否则 stable；非严格 SemVer 拒绝', () => {
  for (const [v, want] of [['0.1.0-alpha.1', 'prerelease'], ['1.0.0-rc.1', 'prerelease'], ['1.0.0-0', 'prerelease'], ['1.0.0-a-b', 'prerelease'], ['0.1.0', 'stable'], ['1.2.3', 'stable']]) {
    assert.equal(releaseChannelOf(v), want, v);
  }
  for (const v of ['dev', '', 'v1.0.0', '1.0.0+build', '1.0.0-', '01.0.0', undefined]) assert.throws(() => releaseChannelOf(v), /SemVer|版本号/, String(v));
});

test('validateRequest：releaseChannel 可省；显式给出必须与版本号推导的一致', () => {
  const base = { product: 'cli', format: 'archive', goos: 'linux', goarch: 'amd64' };
  assert.equal(validateRequest({ ...base, version: '1.0.0' }).releaseChannel, 'stable');
  assert.equal(validateRequest({ ...base, version: '1.0.0-rc.1' }).releaseChannel, 'prerelease');
  assert.equal(validateRequest({ ...base, version: '1.0.0', releaseChannel: 'stable' }).releaseChannel, 'stable');
  for (const [version, releaseChannel] of [['1.0.0', 'prerelease'], ['1.0.0-rc.1', 'stable'], ['1.0.0', 'nightly'], ['1.0.0', ''], ['1.0.0', null], ['1.0.0', 'stable '], ['1.0.0', 'Stable']]) {
    assert.throws(() => validateRequest({ ...base, version, releaseChannel }), /发布渠道/, `${version} ${JSON.stringify(releaseChannel)}`);
  }
});

test('ldflags：只接受已知渠道名，其余抛错且不拼进命令行', () => {
  assert.equal(ldflags('1.0.0', { gui: true, goos: 'linux' }), '-s -w -X main.version=1.0.0');
  assert.equal(ldflags('1.0.0-rc.1', { releaseChannel: 'prerelease' }), `-s -w -X main.version=1.0.0-rc.1 ${CHANNEL_FLAG}=prerelease`);
  assert.equal(ldflags('1.0.0', { gui: true, goos: 'windows', releaseChannel: 'stable' }), `-s -w -X main.version=1.0.0 ${CHANNEL_FLAG}=stable -H windowsgui`);
  for (const bad of ['', 'nightly', 'Stable', 'stable -X main.version=9.9.9', 'stable\n', null]) {
    assert.throws(() => ldflags('1.0.0', { releaseChannel: bad }), /发布渠道/, JSON.stringify(bad));
  }
});

test('go build：只有 duohelm 与 duohelm-gateway 注入渠道，桌面外壳不注入；渠道随版本号推导', () => {
  const combos = [
    ['cli', 'archive', 'linux', ['duohelm']],
    ['gateway', 'nsis', 'windows', ['duohelm-gateway.exe']],
    ['desktop', 'nsis', 'windows', ['duohelm-desktop.exe', 'duohelm.exe']],
    ['desktop', 'archive', 'windows', ['duohelm-desktop.exe', 'duohelm.exe']],
  ];
  for (const [version, want] of [['0.1.0-alpha.1', 'prerelease'], ['1.0.0-rc.1', 'prerelease'], ['0.1.0', 'stable'], ['1.2.3', 'stable']]) {
    for (const [product, format, goos, exes] of combos) {
      const req = validateRequest({ product, format, version, goos, goarch: 'amd64' });
      for (const exe of exes) {
        const c = goBuildCommand(req, exe, '/repo', `/o/${exe}`);
        const flags = c.args[c.args.indexOf('-ldflags') + 1];
        if (exe.startsWith('duohelm-desktop')) {
          assert.ok(!flags.includes('channel') && !flags.includes('updatecli'), `桌面外壳不链接内置更新配置: ${flags}`);
        } else {
          assert.ok(flags.startsWith(`-s -w -X main.version=${version} ${CHANNEL_FLAG}=${want}`), `${exe} ${version}: ${flags}`);
          assert.equal(flags.split('-X ').length - 1, 2, '只有版本与渠道两处 -X 注入');
        }
      }
    }
  }
  // 注入点与 GO_PACKAGES 同源：恰好是这两个二进制，不会悄悄多出第三个。
  assert.deepEqual(Object.entries(GO_PACKAGES).filter(([, v]) => v.update).map(([k]) => k).sort(), ['duohelm', 'duohelm-gateway']);
});

test('parseCli --channel：可省略；显式给出必须是已知渠道且与版本号一致', () => {
  const base = ['--product', 'cli', '--format', 'archive', '--out', 'out', '--uv-bin', 'uv', '--goos', 'linux', '--goarch', 'amd64'];
  assert.equal(parseCli([...base, '--version', '0.1.0-alpha.1'], HOST).req.releaseChannel, 'prerelease');
  assert.equal(parseCli([...base, '--version', '1.0.0'], HOST).req.releaseChannel, 'stable');
  assert.equal(parseCli([...base, '--version', '0.1.0-alpha.1', '--channel', 'prerelease'], HOST).req.releaseChannel, 'prerelease');
  assert.equal(parseCli([...base, '--version', '1.0.0', '--channel', 'stable'], HOST).req.releaseChannel, 'stable');
  for (const [version, channel] of [['1.0.0', 'prerelease'], ['1.0.0-rc.1', 'stable'], ['1.0.0', 'nightly'], ['1.0.0', 'Stable'], ['1.0.0', ''], ['1.0.0', 'stable '], ['1.0.0', 'stable -X main.version=9']]) {
    assert.throws(() => parseCli([...base, '--version', version, '--channel', channel], HOST), /发布渠道/, `${version} --channel ${JSON.stringify(channel)}`);
  }
});

test('main：--channel 与版本号经假执行器真正进入 go build 的 -ldflags（端到端）', async (t) => {
  const d = tmp(t);
  const uv = path.join(d, 'uv-fake');
  fs.writeFileSync(uv, 'fake-uv');
  // 目标平台等于宿主（如 Linux x64 CI）时 main 会运行 uv --version 核对 Taskfile 的 UV_VERSION，假执行器必须应答，
  // 否则测试只在“目标与宿主不同”的开发机上为绿。
  const uvVersion = readUvVersion(fs.readFileSync(path.join(REPO, 'Taskfile.yml'), 'utf8'));
  const run = (calls) => (cmd, args, opts = {}) => {
    calls.push({ cmd, args, opts });
    if (cmd === uv && args[0] === '--version') return { status: 0, stdout: `uv ${uvVersion} (fake)\n`, stderr: '' };
    if (cmd === 'go') fs.writeFileSync(args[args.indexOf('-o') + 1], 'fake-binary');
    return { status: 0, stdout: '', stderr: '' };
  };
  const argv = (version, extra = []) => ['--product', 'cli', '--format', 'archive', '--version', version, ...extra, '--out', path.join(d, `out-${version}`), '--uv-bin', uv, '--goos', 'linux', '--goarch', 'amd64', '--skip-runtime'];
  const calls = [];
  await main(argv('0.1.0-alpha.1', ['--channel', 'prerelease']), { run: run(calls), log: () => {}, repoRoot: REPO });
  const build = calls.find((c) => c.cmd === 'go');
  assert.ok(build.args.includes(`-s -w -X main.version=0.1.0-alpha.1 ${CHANNEL_FLAG}=prerelease`), JSON.stringify(build.args));
  const noGo = [];
  await assert.rejects(() => main(argv('0.1.0-alpha.2', ['--channel', 'stable']), { run: run(noGo), log: () => {}, repoRoot: REPO }), /发布渠道/);
  assert.equal(noGo.filter((c) => c.cmd === 'go').length, 0, '渠道不一致必须在编译之前被拒绝');
});

// 验包脚本逐个检查随包可执行文件的 --version（Issue #151 U1：duohelm-desktop 与 duohelm-gateway 与 duohelm 一致）。
test('verify-nsis.sh：每个产品的 version_exes 恰好是 PRODUCTS 里的随包可执行文件，并逐个检查 --version', () => {
  const sh = fs.readFileSync(path.join(REPO, 'packaging', 'windows', 'verify-nsis.sh'), 'utf8');
  for (const product of ['desktop', 'gateway']) {
    const branch = sh.split(';;').find((seg) => new RegExp(String.raw`^\s*${product}\)`, 'm').test(seg)) ?? '';
    const m = /version_exes=\(([^)]*)\)/.exec(branch);
    assert.ok(m, `${product} 分支没有 version_exes`);
    assert.deepEqual(m[1].trim().split(/\s+/).sort(), PRODUCTS[product].binaries.map((b) => `${b}.exe`).sort(), `${product} 的 version_exes 与 PRODUCTS.${product}.binaries 不一致`);
  }
  assert.ok(sh.includes('for exe in "${version_exes[@]}"; do\n  got="$("$inst/$exe" --version'), '没有逐个检查 version_exes 的 --version');
});

test('verify-dmg.sh：duohelm、duohelm-desktop 与 launcher 都检查 --version', () => {
  const sh = fs.readFileSync(path.join(REPO, 'packaging', 'macos', 'verify-dmg.sh'), 'utf8');
  for (const bin of PRODUCTS.desktop.binaries) {
    assert.ok(sh.includes(`"\${macos}/${bin}" --version`), `${bin} 没有被检查 --version`);
  }
  assert.ok(sh.includes('"${macos}/DuoHelmLauncher" --version'));
});

test('verify-linux.sh：deb 里的 duohelm 与 duohelm-desktop 都检查 --version', () => {
  const sh = fs.readFileSync(path.join(REPO, 'packaging', 'linux', 'verify-linux.sh'), 'utf8');
  assert.ok(sh.includes('/usr/bin/duohelm --version'));
  assert.ok(sh.includes('/usr/bin/duohelm-desktop --version'));
});
