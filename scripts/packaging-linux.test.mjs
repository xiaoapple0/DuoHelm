/**
 * packaging/linux/ 的离线测试（Issue #87 P8.3a-2）：deb 的 control / Depends / 版本号转换 / 文件树 / postrm、systemd 单元与 .desktop 渲染、
 * AppImage 的 AppDir 与工具下载校验、AppRun 在沙箱里的真实运行、baseline-build.sh 与 verify-linux.sh 的参数校验。
 * 全部离线：dpkg-deb / appimagetool / docker / curl 一律用注入的假执行器或 --print-only，不碰宿主机的 apt、docker 与真实用户目录；
 * 真实的 dpkg-deb 构建、apt 安装、AppImage 打包与 22.04 容器构建没有在本机实跑（见提交说明的 Not run）。
 */
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { isolatedEnv } from './test-support.mjs';
import { goBuildCommand } from '../packaging/lib/stage.mjs';
import { debVersion, validateRequest } from '../packaging/lib/validate.mjs';
import { APPIMAGETOOL, buildAppImage, ensureAppImageTool, layoutAppDir } from '../packaging/linux/build-appimage.mjs';
import { POSTRM, buildDeb, debDepends, layoutDebTree, renderControl, renderMd5sums } from '../packaging/linux/build-deb.mjs';
import { LIB_DIR, assertSafeDir, debDesktopExec, iconPng, normalizeModes, renderDesktopEntry, renderUnit } from '../packaging/linux/lib.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const LINUX = path.join(REPO, 'packaging', 'linux');

function tmp(t) {
  const d = fs.realpathSync.native(fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-pkg-linux-')));
  t.after(() => fs.rmSync(d, { recursive: true, force: true }));
  return d;
}
const req = (o = {}) => validateRequest({ product: 'desktop', format: 'deb', version: '1.2.3', goos: 'linux', goarch: 'amd64', ...o });
const cliDeb = (o = {}) => req({ product: 'cli', ...o });

function shellTools() {
  const probe = spawnSync('bash', ['-c', 'echo ok'], { encoding: 'utf8' });
  if (probe.error || probe.status !== 0) return null;
  if (process.platform !== 'win32') return { posix: (p) => p };
  const cyg = spawnSync('cygpath', ['-u', os.tmpdir()], { encoding: 'utf8' });
  if (cyg.error || cyg.status !== 0) return null;
  return { posix: (p) => spawnSync('cygpath', ['-u', p], { encoding: 'utf8' }).stdout.trim() };
}

/** 一个最小的暂存目录夹具（与 packaging/lib/stage.mjs 的统一布局一致）。 */
function makeStage(dir, { product = 'desktop', channel = 'deb' } = {}) {
  fs.mkdirSync(dir, { recursive: true });
  const bins = product === 'desktop' ? ['duohelm-desktop', 'duohelm', 'uv'] : ['duohelm', 'uv'];
  for (const f of bins) fs.writeFileSync(path.join(dir, f), `#!/bin/sh\necho ${f}\n`, { mode: 0o755 });
  fs.writeFileSync(path.join(dir, '.duohelm-install-channel'), `${channel}\n`);
  fs.writeFileSync(path.join(dir, 'LICENSE'), 'lic');
  fs.writeFileSync(path.join(dir, 'README.txt'), 'readme');
  fs.mkdirSync(path.join(dir, 'plugins', 'sim-echo'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'plugins', 'sim-echo', 'uv.lock'), 'lock');
  fs.mkdirSync(path.join(dir, 'wheels'));
  fs.writeFileSync(path.join(dir, 'wheels', 'a.whl'), 'whl');
  fs.mkdirSync(path.join(dir, 'python', 'cpython-3.12.16-x', 'bin'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'python', 'cpython-3.12.16-x', 'bin', 'python3'), 'py', { mode: 0o755 });
  return dir;
}

const recorder = (calls, handler = () => ({ status: 0, stdout: '', stderr: '' })) => (cmd, args, opts = {}) => {
  calls.push({ cmd, args, opts });
  return handler(cmd, args, opts);
};
/** 不依赖宿主的符号链接权限：把链接记成一个文本文件（内容是目标）。 */
const fakeSymlink = (target, linkPath) => fs.writeFileSync(linkPath, `-> ${target}\n`);

// ---------------------------------------------------------------------------------------------------------------- 版本号与矩阵

test('debVersion：预发布号用 ~ 连接（排在正式版之前），预发布标识符里的 - 也换成 ~；非 SemVer 拒绝', () => {
  assert.equal(debVersion('1.2.3'), '1.2.3');
  assert.equal(debVersion('1.2.3-rc.1'), '1.2.3~rc.1');
  assert.equal(debVersion('1.2.3-rc-1.x-y'), '1.2.3~rc~1.x~y');
  assert.equal(debVersion('0.0.0-0'), '0.0.0~0');
  for (const bad of ['dev', 'v1.2.3', '1.2', '1.2.3+b', '01.2.3', '']) assert.throws(() => debVersion(bad));
});

test('产品 × 平台 × 格式矩阵：deb 与 AppImage 只在 Linux、AppImage 只有 amd64 桌面版、DMG 只有 macOS 桌面版、包名与渠道固定', () => {
  const ok = (o) => validateRequest({ version: '1.2.3', ...o });
  const deb = ok({ product: 'desktop', format: 'deb', goos: 'linux', goarch: 'arm64' });
  assert.equal(deb.debPackage, 'duohelm-desktop');
  assert.equal(deb.channel, 'deb');
  assert.equal(deb.artifactName, 'duohelm-desktop-1.2.3-linux-arm64.deb');
  assert.equal(ok({ product: 'cli', format: 'deb', goos: 'linux', goarch: 'amd64' }).debPackage, 'duohelm');
  assert.equal(ok({ product: 'cli', format: 'deb', goos: 'linux', goarch: 'amd64' }).artifactName, 'duohelm-1.2.3-linux-amd64.deb');
  const ai = ok({ product: 'desktop', format: 'appimage', goos: 'linux', goarch: 'amd64' });
  assert.equal(ai.channel, 'archive', 'AppImage 落地后是用户可写的压缩包式安装');
  assert.equal(ai.artifactName, 'duohelm-desktop-1.2.3-linux-amd64.AppImage');
  const dmg = ok({ product: 'desktop', format: 'dmg', goos: 'darwin', goarch: 'arm64' });
  assert.equal(dmg.channel, 'macos-app');
  assert.equal(dmg.artifactName, 'duohelm-desktop-1.2.3-darwin-arm64.dmg');
  assert.equal(dmg.debPackage, null);
  for (const bad of [
    { product: 'desktop', format: 'appimage', goos: 'linux', goarch: 'arm64' },
    { product: 'cli', format: 'appimage', goos: 'linux', goarch: 'amd64' },
    { product: 'cli', format: 'dmg', goos: 'darwin', goarch: 'arm64' },
    { product: 'desktop', format: 'dmg', goos: 'linux', goarch: 'amd64' },
    { product: 'desktop', format: 'deb', goos: 'darwin', goarch: 'arm64' },
    { product: 'desktop', format: 'deb', goos: 'windows', goarch: 'amd64' },
    { product: 'gateway', format: 'deb', goos: 'linux', goarch: 'amd64' },
    { product: 'desktop', format: 'archive', goos: 'linux', goarch: 'amd64' },
    { product: 'desktop', format: 'nsis', goos: 'linux', goarch: 'amd64' },
  ]) assert.throws(() => ok(bad), Error, JSON.stringify(bad));
});

test('Linux 桌面版构建带 gtk3 标签并启用 CGO；服务端版不带', () => {
  const d = goBuildCommand(req(), 'duohelm-desktop', REPO, '/o/x');
  const i = d.args.indexOf('-tags');
  assert.ok(i >= 0 && d.args[i + 1] === 'gtk3', `缺少 -tags gtk3: ${d.args.join(' ')}`);
  assert.equal(d.env.CGO_ENABLED, '1');
  const c = goBuildCommand(cliDeb(), 'duohelm', REPO, '/o/x');
  assert.ok(!c.args.includes('-tags'));
  assert.equal(c.env.CGO_ENABLED, '0');
});

// ---------------------------------------------------------------------------------------------------------------- deb 元数据

test('deb Depends：桌面版带 WebKitGTK 4.1、GTK3（兼容 t64 改名）、AppIndicator 与 glibc 基线；服务端版只依赖 libc6', () => {
  const d = debDepends('desktop');
  for (const need of ['libwebkit2gtk-4.1-0', 'libgtk-3-0 | libgtk-3-0t64', 'libayatana-appindicator3-1', 'libc6 (>= 2.35)']) assert.ok(d.includes(need), `桌面版缺少 ${need}: ${d}`);
  assert.equal(debDepends('cli'), 'libc6 (>= 2.17)');
  assert.throws(() => debDepends('gateway'), /Depends/);
});

test('control：字段齐全、版本号转换、桌面版与服务端版互相 Conflicts / Replaces，Installed-Size 非法即拒绝', () => {
  const desktop = renderControl({ req: req({ version: '1.2.3-rc.1', goarch: 'arm64' }), installedSizeKb: 10 });
  const fields = Object.fromEntries(desktop.split('\n').filter((l) => /^[A-Za-z-]+: /.test(l)).map((l) => [l.slice(0, l.indexOf(':')), l.slice(l.indexOf(': ') + 2)]));
  assert.equal(fields.Package, 'duohelm-desktop');
  assert.equal(fields.Version, '1.2.3~rc.1');
  assert.equal(fields.Architecture, 'arm64');
  assert.equal(fields['Installed-Size'], '10');
  assert.equal(fields.Depends, debDepends('desktop'));
  assert.equal(fields.Conflicts, 'duohelm');
  assert.equal(fields.Replaces, 'duohelm');
  assert.ok(desktop.endsWith('\n') && !desktop.includes('\r'));
  const cli = renderControl({ req: cliDeb(), installedSizeKb: 1 });
  assert.match(cli, /^Package: duohelm$/m);
  assert.match(cli, /^Conflicts: duohelm-desktop$/m);
  assert.match(cli, /^Depends: libc6 \(>= 2\.17\)$/m);
  for (const bad of [0, -1, 1.5, '3', NaN, undefined]) assert.throws(() => renderControl({ req: req(), installedSizeKb: bad }), /Installed-Size/);
  assert.throws(() => renderControl({ req: req({ format: 'appimage' }), installedSizeKb: 1 }), /deb/);
});

// ---------------------------------------------------------------------------------------------------------------- systemd 单元与 .desktop

test('renderUnit：替换安装目录；只在异常退出时重启；KillMode=mixed；不接受含空白 / % / .. / 相对的目录；残留占位符报错', () => {
  const u = renderUnit();
  assert.match(u, /^ExecStart=\/usr\/lib\/duohelm\/duohelm daemon --plugins-dir \/usr\/lib\/duohelm\/plugins --auto-setup-venv --offline-venv --wheel-dir \/usr\/lib\/duohelm\/wheels --python-dir \/usr\/lib\/duohelm\/python$/m);
  assert.doesNotMatch(u, /@LIBDIR@/);
  assert.match(u, /^Restart=on-failure$/m, '有序停机（退出码 0）不能被 systemd 拉回来');
  assert.match(u, /^KillMode=mixed$/m);
  assert.match(u, /^WantedBy=default\.target$/m, 'systemd --user 没有 multi-user.target');
  assert.match(u, /^StartLimitBurst=5$/m);
  assert.match(u, /^\[Unit\][\s\S]*StartLimitIntervalSec=300[\s\S]*\[Service\]/m, 'StartLimit* 必须在 [Unit] 段');
  const exec = (text) => /^ExecStart=.*$/m.exec(text)[0];
  assert.equal(exec(renderUnit('/opt/x-1.0')), exec(u).replaceAll('/usr/lib/duohelm', '/opt/x-1.0'));
  for (const bad of ['', 'usr/lib/duohelm', '/usr/lib/duo helm', '/usr/lib/duohelm/', '/usr/%h', '/usr/../etc', '/usr//lib', '/usr/lib/duo"helm', '/usr/lib/duo\nhelm', '/usr/lib/duo\\helm', '/usr/lib/$x', 5]) {
    assert.throws(() => renderUnit(bad), /安装目录不合法/, JSON.stringify(bad));
    assert.throws(() => assertSafeDir(bad), /安装目录不合法/);
  }
  assert.throws(() => assertSafeDir(undefined), /安装目录不合法/);
  assert.throws(() => renderUnit('/usr/lib/duohelm', '[Service]\nExecStart=@LIBDIR@/x @OTHER@\n'), /@OTHER@/);
  assert.throws(() => renderUnit('/usr/lib/duohelm', '[Service]\nType=simple\n'), /ExecStart/);
});

test('.desktop 条目与 deb 的 Exec：参数与 macOS launcher 同口径，换行注入被拒绝', () => {
  const exec = debDesktopExec();
  assert.equal(exec, '/usr/lib/duohelm/duohelm-desktop --plugins-dir /usr/lib/duohelm/plugins --daemon-arg=--auto-setup-venv --daemon-arg=--offline-venv --daemon-arg=--wheel-dir=/usr/lib/duohelm/wheels --daemon-arg=--python-dir=/usr/lib/duohelm/python');
  const e = renderDesktopEntry({ exec });
  assert.match(e, /^\[Desktop Entry\]\nType=Application\n/);
  assert.match(e, new RegExp(`^Exec=${exec.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}$`, 'm'));
  assert.match(e, /^Terminal=false$/m);
  assert.throws(() => renderDesktopEntry({ exec: 'a\nExec=evil' }), /换行/);
  assert.throws(() => renderDesktopEntry({ exec: 'a', icon: 'x\ny' }), /换行/);
  assert.throws(() => debDesktopExec('/usr/lib/duo helm'), /安装目录不合法/);
});

test('图标是合法的 PNG', () => {
  const png = iconPng();
  assert.deepEqual([...png.subarray(0, 8)], [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
});

// ---------------------------------------------------------------------------------------------------------------- deb 文件树

test('layoutDebTree 桌面版：暂存树放进 /usr/lib/duohelm，LICENSE 改放 doc/copyright，/usr/bin 只有指向安装目录的链接，附 .desktop 与图标，没有 systemd 单元', (t) => {
  const d = tmp(t);
  const root = path.join(d, 'root');
  const links = [];
  layoutDebTree({ req: req(), stageDir: makeStage(path.join(d, 'stage')), rootDir: root, symlink: (target, p) => { links.push([target, path.relative(root, p).split(path.sep).join('/')]); fakeSymlink(target, p); } });
  const at = (...p) => path.join(root, ...p);
  for (const f of ['usr/lib/duohelm/duohelm-desktop', 'usr/lib/duohelm/duohelm', 'usr/lib/duohelm/uv', 'usr/lib/duohelm/.duohelm-install-channel', 'usr/lib/duohelm/plugins/sim-echo/uv.lock',
    'usr/lib/duohelm/wheels/a.whl', 'usr/lib/duohelm/python/cpython-3.12.16-x/bin/python3', 'usr/share/doc/duohelm-desktop/copyright', 'usr/share/applications/duohelm-desktop.desktop',
    'usr/share/icons/hicolor/64x64/apps/duohelm-desktop.png']) assert.ok(fs.existsSync(at(...f.split('/'))), `缺少 ${f}`);
  assert.ok(!fs.existsSync(at('usr', 'lib', 'duohelm', 'LICENSE')), 'LICENSE 不在安装目录里重复');
  assert.equal(fs.readFileSync(at('usr', 'lib', 'duohelm', '.duohelm-install-channel'), 'utf8').trim(), 'deb');
  assert.ok(!fs.existsSync(at('usr', 'lib', 'systemd')), '桌面版没有 systemd 单元');
  assert.deepEqual(links, [['/usr/lib/duohelm/duohelm-desktop', 'usr/bin/duohelm-desktop'], ['/usr/lib/duohelm/duohelm', 'usr/bin/duohelm']]);
});

test('layoutDebTree 服务端版：附 systemd --user 单元，没有 .desktop 与图标，/usr/bin 只有 duohelm', (t) => {
  const d = tmp(t);
  const root = path.join(d, 'root');
  const links = [];
  layoutDebTree({ req: cliDeb(), stageDir: makeStage(path.join(d, 'stage'), { product: 'cli' }), rootDir: root, symlink: (target, p) => { links.push(target); fakeSymlink(target, p); } });
  assert.equal(fs.readFileSync(path.join(root, 'usr', 'lib', 'systemd', 'user', 'duohelm.service'), 'utf8'), renderUnit(LIB_DIR));
  assert.ok(!fs.existsSync(path.join(root, 'usr', 'share', 'applications')));
  assert.ok(fs.existsSync(path.join(root, 'usr', 'share', 'doc', 'duohelm', 'copyright')));
  assert.deepEqual(links, ['/usr/lib/duohelm/duohelm']);
});

test('md5sums 覆盖全部普通文件且不含 DEBIAN；normalizeModes 把权限归一为 0755 / 0644（POSIX 宿主）', (t) => {
  const d = tmp(t);
  const root = path.join(d, 'r');
  fs.mkdirSync(path.join(root, 'a', 'b'), { recursive: true });
  fs.mkdirSync(path.join(root, 'DEBIAN'));
  fs.writeFileSync(path.join(root, 'a', 'x'), 'hello');
  fs.writeFileSync(path.join(root, 'a', 'b', 'y'), 'world');
  fs.writeFileSync(path.join(root, 'DEBIAN', 'control'), 'c');
  const sums = renderMd5sums(root).trim().split('\n');
  assert.deepEqual(sums, [`${crypto.createHash('md5').update('world').digest('hex')}  a/b/y`, `${crypto.createHash('md5').update('hello').digest('hex')}  a/x`]);
  if (process.platform === 'win32') return; // Windows 没有可断言的 POSIX 权限位
  fs.chmodSync(path.join(root, 'a', 'x'), 0o700);
  fs.chmodSync(path.join(root, 'a', 'b', 'y'), 0o664);
  fs.chmodSync(path.join(root, 'a'), 0o700);
  normalizeModes(root);
  const mode = (...p) => fs.statSync(path.join(root, ...p)).mode & 0o777;
  assert.equal(mode('a', 'x'), 0o755);
  assert.equal(mode('a', 'b', 'y'), 0o644);
  assert.equal(mode('a'), 0o755);
});

test('postrm：只在 remove / purge 清理；只删 __pycache__ 与空目录，不对安装目录做递归删除；语法正确', (t) => {
  assert.match(POSTRM, /^#!\/bin\/sh\nset -e\n/);
  assert.match(POSTRM, /remove \| purge\)/);
  assert.match(POSTRM, /-name __pycache__ -prune -exec rm -rf \{\} \+/);
  assert.match(POSTRM, /-type d -empty -delete/);
  assert.doesNotMatch(POSTRM, /rm\s+-[a-z]*r[a-z]*\s+\/usr\/lib\/duohelm\b/, '不得对安装目录整体递归删除');
  assert.match(POSTRM, /exit 0\n$/);
  const probe = spawnSync('sh', ['-n'], { input: POSTRM, encoding: 'utf8' });
  if (probe.error) { t.diagnostic('没有 sh，跳过 postrm 语法检查'); return; }
  assert.equal(probe.status, 0, probe.stderr);
});

// ---------------------------------------------------------------------------------------------------------------- buildDeb

test('buildDeb：产出 DEBIAN/{control,md5sums,postrm}，调用 dpkg-deb（root 属主、xz）；非 Linux 宿主、已存在的输出、不产出文件都被拒绝', (t) => {
  const d = tmp(t);
  const out = path.join(d, 'out');
  fs.mkdirSync(out);
  const calls = [];
  const run = recorder(calls, (cmd, args) => { fs.writeFileSync(args.at(-1), 'deb'); return { status: 0, stdout: '', stderr: '' }; });
  const o = (extra = {}) => ({ req: req(), stageDir: makeStage(path.join(d, `stage${Math.random()}`)), outDir: out, workDir: path.join(d, `w${Math.random()}`), run, hostPlatform: 'linux', symlink: fakeSymlink, ...extra });
  const base = o();
  assert.equal(buildDeb(base), path.join(out, 'duohelm-desktop-1.2.3-linux-amd64.deb'));
  assert.equal(calls.length, 1);
  assert.equal(calls[0].cmd, 'dpkg-deb');
  assert.deepEqual(calls[0].args.slice(0, 3), ['--root-owner-group', '-Zxz', '--build']);
  assert.equal(calls[0].args[3], path.join(base.workDir, 'deb-root'));
  const debian = path.join(base.workDir, 'deb-root', 'DEBIAN');
  assert.deepEqual(fs.readdirSync(debian).sort(), ['control', 'md5sums', 'postrm']);
  assert.equal(fs.readFileSync(path.join(debian, 'postrm'), 'utf8'), POSTRM);
  assert.match(fs.readFileSync(path.join(debian, 'control'), 'utf8'), /^Installed-Size: [1-9][0-9]*$/m);
  assert.ok(!fs.readFileSync(path.join(debian, 'md5sums'), 'utf8').includes('DEBIAN'));
  assert.throws(() => buildDeb(o()), /拒绝覆盖/);
  assert.throws(() => buildDeb(o({ hostPlatform: 'win32' })), /只能在 Linux/);
  assert.throws(() => buildDeb(o({ req: req({ format: 'appimage' }) })), /deb 格式/);
  fs.rmSync(path.join(out, 'duohelm-desktop-1.2.3-linux-amd64.deb'));
  assert.throws(() => buildDeb(o({ run: recorder([], () => ({ status: 2, stdout: '', stderr: 'boom' })) })), /dpkg-deb 失败.*boom/s);
  assert.throws(() => buildDeb(o({ run: recorder([], () => ({ status: 0, stdout: '', stderr: '' })) })), /没有产出/);
  // 暂存树里混入 probes/ 必须在调用 dpkg-deb 之前被拦下。
  const bad = makeStage(path.join(d, 'stage-bad'));
  fs.mkdirSync(path.join(bad, 'plugins', 'probes'));
  fs.writeFileSync(path.join(bad, 'plugins', 'probes', 'x'), 'x');
  const c2 = [];
  assert.throws(() => buildDeb(o({ stageDir: bad, run: recorder(c2) })), /probes/);
  assert.equal(c2.length, 0);
});

// ---------------------------------------------------------------------------------------------------------------- AppImage 构建

test('ensureAppImageTool：显式路径必须是普通文件；下载后 SHA-256 不符则删除并失败；相符则可执行；固定版本的 URL 与摘要格式', (t) => {
  assert.match(APPIMAGETOOL.url, /^https:\/\/github\.com\/AppImage\/appimagetool\/releases\/download\/1\.9\.1\//);
  assert.match(APPIMAGETOOL.sha256, /^[0-9a-f]{64}$/);
  const d = tmp(t);
  const file = path.join(d, 'tool');
  fs.writeFileSync(file, 'x');
  assert.equal(ensureAppImageTool({ explicit: file, dir: d, run: recorder([]) }), file);
  assert.throws(() => ensureAppImageTool({ explicit: d, dir: d, run: recorder([]) }), /普通文件/);
  assert.throws(() => ensureAppImageTool({ explicit: path.join(d, 'none'), dir: d, run: recorder([]) }), /普通文件/);

  const content = 'fake appimagetool';
  const tool = { url: 'https://example.invalid/t', sha256: crypto.createHash('sha256').update(content).digest('hex') };
  const calls = [];
  const dl = (body) => recorder(calls, (cmd, args) => { fs.writeFileSync(args[args.indexOf('-o') + 1], body); return { status: 0, stdout: '', stderr: '' }; });
  const got = ensureAppImageTool({ dir: path.join(d, 'ok'), run: dl(content), tool });
  assert.equal(path.basename(got), 'appimagetool');
  assert.deepEqual(calls[0].args, ['-fsSL', '--retry', '3', '-o', got, tool.url]);
  assert.throws(() => ensureAppImageTool({ dir: path.join(d, 'bad'), run: dl('tampered'), tool }), /SHA-256 不符/);
  assert.ok(!fs.existsSync(path.join(d, 'bad', 'appimagetool')), '摘要不符的文件必须删除');
  assert.throws(() => ensureAppImageTool({ dir: path.join(d, 'f'), run: recorder([], () => ({ status: 22, stdout: '', stderr: 'HTTP 404' })), tool }), /下载 appimagetool 失败.*404/s);
});

test('layoutAppDir：AppRun、.desktop（Exec=AppRun）、图标与带版本戳的 usr/lib/duohelm', (t) => {
  const d = tmp(t);
  const app = path.join(d, 'AppDir');
  const r = req({ format: 'appimage', version: '3.4.5-rc.1' });
  layoutAppDir({ req: r, stageDir: makeStage(path.join(d, 'stage'), { channel: 'archive' }), appDir: app });
  assert.equal(fs.readFileSync(path.join(app, 'usr', 'lib', 'duohelm', '.duohelm-bundle-version'), 'utf8'), '3.4.5-rc.1\n');
  assert.equal(fs.readFileSync(path.join(app, 'AppRun'), 'utf8'), fs.readFileSync(path.join(LINUX, 'AppRun'), 'utf8'));
  assert.match(fs.readFileSync(path.join(app, 'duohelm-desktop.desktop'), 'utf8'), /^Exec=AppRun$/m);
  assert.ok(fs.existsSync(path.join(app, 'duohelm-desktop.png')));
  assert.equal(fs.readFileSync(path.join(app, 'usr', 'lib', 'duohelm', '.duohelm-install-channel'), 'utf8').trim(), 'archive');
});

test('buildAppImage：以 --appimage-extract-and-run 调用 appimagetool 且 ARCH=x86_64；非 Linux 宿主、已存在输出、不产出文件、工具失败都被拒绝', (t) => {
  const d = tmp(t);
  const out = path.join(d, 'out');
  fs.mkdirSync(out);
  const tool = path.join(d, 'appimagetool');
  fs.writeFileSync(tool, 'x');
  const calls = [];
  const run = recorder(calls, (cmd, args) => { fs.writeFileSync(args.at(-1), 'img'); return { status: 0, stdout: '', stderr: '' }; });
  const o = (extra = {}) => ({ req: req({ format: 'appimage' }), stageDir: makeStage(path.join(d, `s${Math.random()}`), { channel: 'archive' }), outDir: out, workDir: path.join(d, `w${Math.random()}`), run, appimagetool: tool, hostPlatform: 'linux', ...extra });
  const first = o();
  const artifact = buildAppImage(first);
  assert.equal(path.basename(artifact), 'duohelm-desktop-1.2.3-linux-amd64.AppImage');
  assert.equal(calls[0].cmd, tool);
  assert.deepEqual(calls[0].args, ['--appimage-extract-and-run', path.join(first.workDir, 'DuoHelm.AppDir'), artifact]);
  assert.equal(calls[0].opts.env.ARCH, 'x86_64');
  assert.throws(() => buildAppImage(o()), /拒绝覆盖/);
  assert.throws(() => buildAppImage(o({ hostPlatform: 'darwin' })), /只能在 Linux/);
  assert.throws(() => buildAppImage(o({ req: req() })), /appimage 格式/);
  fs.rmSync(artifact);
  assert.throws(() => buildAppImage(o({ run: recorder([], () => ({ status: 1, stdout: '', stderr: 'bad' })) })), /appimagetool 失败.*bad/s);
  assert.throws(() => buildAppImage(o({ run: recorder([], () => ({ status: 0, stdout: '', stderr: '' })) })), /没有产出/);
});

// ---------------------------------------------------------------------------------------------------------------- AppRun 真实运行

/**
 * 在沙箱里构造一个“已挂载”的 AppDir：duohelm-desktop 把收到的参数写进 $OUT_ARGS；落地目录里的 duohelm 把调用记进 $OUT_CALLS。
 * 返回运行函数 run(env, version?)。
 */
function appRunSandbox(t, tools) {
  const d = tmp(t);
  const appDir = path.join(d, 'mnt', 'AppDir');
  const lib = path.join(appDir, 'usr', 'lib', 'duohelm');
  makeStage(lib, { channel: 'archive' });
  fs.writeFileSync(path.join(lib, 'duohelm-desktop'), '#!/bin/sh\nfor a in "$@"; do printf "%s\\n" "$a"; done > "${OUT_ARGS}"\n', { mode: 0o755 });
  fs.writeFileSync(path.join(lib, 'duohelm'), '#!/bin/sh\necho "bundle $*" >> "${OUT_CALLS}"\n', { mode: 0o755 });
  const setVersion = (v) => fs.writeFileSync(path.join(lib, '.duohelm-bundle-version'), `${v}\n`);
  setVersion('1.0.0');
  fs.copyFileSync(path.join(LINUX, 'AppRun'), path.join(appDir, 'AppRun'));
  const data = path.join(d, 'data');
  fs.mkdirSync(data);
  const outArgs = path.join(d, 'args.txt');
  const outCalls = path.join(d, 'calls.txt');
  const dest = path.join(data, 'duohelm', 'appimage-runtime');
  const run = (env = {}) => {
    const r = spawnSync('sh', [tools.posix(path.join(appDir, 'AppRun')), '--user-arg'], {
      encoding: 'utf8',
      env: isolatedEnv({ XDG_DATA_HOME: tools.posix(data), OUT_ARGS: tools.posix(outArgs), OUT_CALLS: tools.posix(outCalls), HOME: tools.posix(path.join(d, 'home')), ...env }),
      timeout: 60000,
    });
    return r;
  };
  const read = (f) => (fs.existsSync(f) ? fs.readFileSync(f, 'utf8') : '');
  return { d, lib, dest, data, appRun: path.join(appDir, 'AppRun'), setVersion, run, args: () => read(outArgs), calls: () => read(outCalls), resetCalls: () => fs.rmSync(outCalls, { force: true }) };
}

test('AppRun：首次运行把常驻部分落地到固定数据目录并从那里启动内核；再次运行不重装、保留更新器替换过的内核', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const s = appRunSandbox(t, tools);
  const r1 = s.run();
  assert.equal(r1.status, 0, r1.stderr);
  for (const f of ['duohelm', 'uv', '.duohelm-install-channel', 'LICENSE', 'README.txt', 'plugins/sim-echo/uv.lock', 'wheels/a.whl', 'python/cpython-3.12.16-x/bin/python3']) {
    assert.ok(fs.existsSync(path.join(s.dest, ...f.split('/'))), `落地目录缺少 ${f}`);
  }
  assert.ok(!fs.existsSync(path.join(s.dest, 'duohelm-desktop')), '外壳留在挂载点，不落地');
  assert.equal(fs.readFileSync(path.join(s.dest, '.duohelm-install-channel'), 'utf8').trim(), 'archive');
  assert.equal(fs.readFileSync(path.join(s.dest, '.duohelm-installed-from'), 'utf8').trim(), '1.0.0');
  const dest = tools.posix(s.dest);
  assert.deepEqual(s.args().trim().split('\n'), [
    '--daemon-bin', `${dest}/duohelm`, '--plugins-dir', `${dest}/plugins`,
    '--daemon-arg=--auto-setup-venv', '--daemon-arg=--offline-venv', `--daemon-arg=--wheel-dir=${dest}/wheels`, `--daemon-arg=--python-dir=${dest}/python`,
    '--user-arg',
  ]);
  assert.equal(s.calls(), '', '首次安装没有旧内核可停');
  assert.ok(!fs.existsSync(`${s.dest}.lock`) && !fs.existsSync(`${s.dest}.new`) && !fs.existsSync(`${s.dest}.old`), '不留锁与临时目录');

  // 更新器原地替换了落地目录里的 duohelm；同一版本 AppImage 再次运行不得把它还原。
  fs.writeFileSync(path.join(s.dest, 'duohelm'), '#!/bin/sh\necho updated\n', { mode: 0o755 });
  fs.writeFileSync(path.join(s.dest, 'sentinel'), 's');
  const r2 = s.run();
  assert.equal(r2.status, 0, r2.stderr);
  assert.ok(fs.existsSync(path.join(s.dest, 'sentinel')), '版本戳相同不得重装');
  assert.match(fs.readFileSync(path.join(s.dest, 'duohelm'), 'utf8'), /updated/);
  assert.equal(s.calls(), '');
});

test('AppRun：AppImage 换了版本才重装，重装前先请旧内核有序停机，旧文件被清掉', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const s = appRunSandbox(t, tools);
  assert.equal(s.run().status, 0);
  // 落地目录里的旧内核记录自己被调用的参数。
  fs.writeFileSync(path.join(s.dest, 'duohelm'), '#!/bin/sh\necho "old $*" >> "${OUT_CALLS}"\n', { mode: 0o755 });
  fs.writeFileSync(path.join(s.dest, 'sentinel'), 's');
  s.setVersion('1.1.0');
  const r = s.run();
  assert.equal(r.status, 0, r.stderr);
  assert.equal(s.calls().trim(), 'old shutdown --wait 30s');
  assert.ok(!fs.existsSync(path.join(s.dest, 'sentinel')), '换版本后必须整体替换');
  assert.equal(fs.readFileSync(path.join(s.dest, '.duohelm-installed-from'), 'utf8').trim(), '1.1.0');
  assert.match(fs.readFileSync(path.join(s.dest, 'duohelm'), 'utf8'), /bundle/);
  assert.ok(!fs.existsSync(`${s.dest}.old`) && !fs.existsSync(`${s.dest}.new`) && !fs.existsSync(`${s.dest}.lock`));
  // 旧内核停机失败也要继续安装。
  fs.writeFileSync(path.join(s.dest, 'duohelm'), '#!/bin/sh\nexit 9\n', { mode: 0o755 });
  s.setVersion('1.2.0');
  assert.equal(s.run().status, 0);
  assert.equal(fs.readFileSync(path.join(s.dest, '.duohelm-installed-from'), 'utf8').trim(), '1.2.0');
});

test('AppRun：安装锁残留时在限定秒数后失败且不动落地目录；XDG_DATA_HOME 相对路径、缺少 HOME、版本标记缺失 / 非法、复制失败都明确失败', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const s = appRunSandbox(t, tools);
  fs.mkdirSync(path.dirname(s.dest), { recursive: true });
  fs.mkdirSync(`${s.dest}.lock`);
  const locked = s.run({ DUOHELM_APPIMAGE_LOCK_WAIT: '1' });
  assert.equal(locked.status, 1, 'locked: ' + locked.stdout + locked.stderr);
  assert.match(locked.stderr, /安装锁.*超过 1 秒/);
  assert.ok(!fs.existsSync(s.dest), '拿不到锁时不得安装');
  assert.equal(s.args(), '', '拿不到锁时不得启动外壳');
  fs.rmdirSync(`${s.dest}.lock`);

  const rel = s.run({ XDG_DATA_HOME: 'relative/data' });
  assert.equal(rel.status, 1, 'rel: ' + rel.stdout + rel.stderr);
  assert.match(rel.stderr, /必须是绝对路径/);
  // Git Bash 会在 HOME 缺失时自己补上，所以在 sh 里显式 unset，不依赖宿主传环境变量的行为。
  const noHome = spawnSync('sh', ['-c', 'unset HOME; unset XDG_DATA_HOME; exec sh "$1"', '_', tools.posix(s.appRun)], { encoding: 'utf8', env: isolatedEnv(), timeout: 60000 });
  assert.equal(noHome.status, 1, 'noHome: ' + noHome.stdout + noHome.stderr);
  assert.match(noHome.stderr, /无法确定落地目录/);

  s.setVersion('1.0.0 && echo pwned');
  const bad = s.run();
  assert.equal(bad.status, 1, 'bad: ' + bad.stdout + bad.stderr);
  assert.match(bad.stderr, /版本标记不合法/);
  fs.rmSync(path.join(s.lib, '.duohelm-bundle-version'));
  const missing = s.run();
  assert.equal(missing.status, 1, 'missing: ' + missing.stdout + missing.stderr);
  assert.match(missing.stderr, /缺少 \.duohelm-bundle-version/);
  s.setVersion('1.0.0');
  fs.rmSync(path.join(s.lib, 'uv'));
  const copyFail = s.run();
  assert.equal(copyFail.status, 1, 'copyFail: ' + copyFail.stdout + copyFail.stderr);
  assert.match(copyFail.stderr, /复制内核与运行时.*失败/);
  assert.ok(!fs.existsSync(s.dest) && !fs.existsSync(`${s.dest}.new`) && !fs.existsSync(`${s.dest}.lock`), '复制失败不得留下半成品与锁');
});

// ---------------------------------------------------------------------------------------------------------------- 脚本静态守卫与参数校验

const LINUX_SH = ['baseline-build.sh', 'verify-linux.sh', 'AppRun'];

test('linux/*.sh 与 AppRun：LF、语法正确、AppRun 只用 POSIX sh 且变量都加花括号', (t) => {
  for (const name of LINUX_SH) {
    const text = fs.readFileSync(path.join(LINUX, name), 'utf8');
    assert.ok(!text.includes('\r'), `${name} 必须是 LF`);
    const posix = name === 'AppRun';
    assert.equal(text.split('\n')[0], posix ? '#!/bin/sh' : '#!/usr/bin/env bash');
    const code = text.split('\n').filter((l) => !/^\s*#/.test(l)).join('\n');
    if (posix) {
      assert.doesNotMatch(code, /\[\[|\bdeclare\b|\blocal\b.*=\(|<<<|\bsource\b|\$\{[A-Za-z_]+\/\/|\$\{[A-Za-z_]+,,/, `${name} 不得用 bash 扩展`);
      assert.deepEqual([...code.matchAll(/\$([A-Za-z_][A-Za-z0-9_]*)/g)].map((m) => m[0]), [], `${name} 有未加花括号的变量引用`);
    }
    const probe = spawnSync(posix ? 'sh' : 'bash', ['-n', path.join(LINUX, name)], { encoding: 'utf8' });
    if (probe.error) { t.diagnostic(`没有 ${posix ? 'sh' : 'bash'}，跳过 ${name} 的语法检查`); continue; }
    assert.equal(probe.status, 0, `${name}: ${probe.stderr}`);
  }
});

function baselineFixture(t, tools) {
  const d = tmp(t);
  const repo = path.join(d, 'repo');
  fs.mkdirSync(path.join(repo, 'packaging'), { recursive: true });
  fs.writeFileSync(path.join(repo, 'packaging', 'build.mjs'), '');
  const goroot = path.join(d, 'go');
  fs.mkdirSync(path.join(goroot, 'bin'), { recursive: true });
  fs.writeFileSync(path.join(goroot, 'bin', 'go'), '#!/bin/sh\n', { mode: 0o755 });
  const node = path.join(d, 'node');
  fs.mkdirSync(path.join(node, 'bin'), { recursive: true });
  fs.writeFileSync(path.join(node, 'bin', 'node'), '#!/bin/sh\n', { mode: 0o755 });
  const uv = path.join(d, 'uvdir', 'uv');
  fs.mkdirSync(path.dirname(uv));
  fs.writeFileSync(uv, '');
  const out = path.join(d, 'out');
  const args = (o = {}) => {
    const m = { '--repo': repo, '--out': out, '--version': '1.2.3', '--goroot': goroot, '--node': node, '--uv-bin': uv, ...o };
    return Object.entries(m).flatMap(([k, v]) => (v === undefined ? [] : [k, k === '--version' ? v : tools.posix(v)]));
  };
  return { d, args, repo, out };
}
const runScript = (tools, name, args, env = {}) => spawnSync('bash', [tools.posix(path.join(LINUX, name)), ...args], { encoding: 'utf8', env: isolatedEnv({ SOURCE_DATE_EPOCH: undefined, ...env }), timeout: 60000 });

test('baseline-build.sh --print-only：22.04 基线镜像、只读挂载、版本与 uid 经 -e 传入、不运行 docker；参数不合法以 2 退出', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const f = baselineFixture(t, tools);
  const r = runScript(tools, 'baseline-build.sh', [...f.args(), '--print-only']);
  assert.equal(r.status, 0, r.stderr);
  const lines = r.stdout.split('\n');
  assert.deepEqual(lines.slice(0, 3), ['docker', 'run', '--rm']);
  for (const need of [':/src:ro', ':/goroot:ro', ':/node:ro', ':/uvbin:ro']) assert.ok(lines.some((l) => l.endsWith(need)), `缺少 ${need} 挂载`);
  assert.ok(lines.some((l) => l.endsWith(':/out') && !l.endsWith(':ro')));
  assert.ok(lines.includes('DUOHELM_VERSION=1.2.3'));
  assert.ok(lines.includes('DUOHELM_UV_NAME=uv'));
  const i = lines.indexOf('ubuntu:22.04');
  assert.ok(i > 0, '必须用 ubuntu:22.04 作为构建基线');
  assert.deepEqual(lines.slice(i + 1, i + 3), ['bash', '-c']);
  const inner = lines.slice(i + 3).join('\n');
  for (const pkg of ['libwebkit2gtk-4.1-dev', 'libgtk-3-dev', 'libayatana-appindicator3-dev', 'dpkg-dev']) assert.ok(inner.includes(pkg), `容器里没有安装 ${pkg}`);
  for (const spec of ['cli:archive', 'cli:deb', 'desktop:deb', 'desktop:appimage']) assert.ok(inner.includes(spec), `缺少构建 ${spec}`);
  assert.ok(!inner.includes('1.2.3'), '版本号不得拼进容器脚本文本');
  assert.ok(!inner.includes(f.repo) && !inner.includes(tools.posix(f.repo)), '路径不得拼进容器脚本文本');
  assert.ok(fs.existsSync(f.out), '--out 目录被创建');

  const bad = (o, re, name) => {
    const x = runScript(tools, 'baseline-build.sh', [...f.args(o), '--print-only']);
    assert.equal(x.status, 2, `${name}: ${x.stdout}${x.stderr}`);
    assert.match(x.stderr, re, name);
  };
  bad({ '--version': 'dev' }, /SemVer/, 'dev 版本');
  bad({ '--version': '1.2.3+meta' }, /SemVer/, '构建元数据');
  // Windows 把参数交给 Git Bash 时会在换行处拆开，这个用例的前提在那里不成立；POSIX 宿主上断言。
  if (process.platform !== 'win32') bad({ '--version': '1.2.3\n$(id)' }, /换行|SemVer/, '换行注入');
  bad({ '--version': undefined }, /缺少 --version/, '缺 version');
  bad({ '--repo': path.join(f.d, 'nope') }, /不是 DuoHelm 仓库根/, '仓库不对');
  bad({ '--goroot': f.d }, /bin\/go/, '没有 go');
  bad({ '--node': f.d }, /bin\/node/, '没有 node');
  bad({ '--uv-bin': f.d }, /普通文件/, 'uv 不是文件');
  bad({ '--out': `${f.out},ro` }, /不得含/, '逗号会改变 docker 挂载语义');
  bad({ '--out': `${f.out}:/etc` }, /不得含/, '冒号会改变 docker 挂载语义');
  const unknown = runScript(tools, 'baseline-build.sh', [...f.args(), '--bogus']);
  assert.equal(unknown.status, 2);
  const missingValue = runScript(tools, 'baseline-build.sh', ['--repo']);
  assert.equal(missingValue.status, 2);
});

test('baseline-build.sh：SOURCE_DATE_EPOCH 合法时经 -e 传进容器，未设置或为空不传，非法以 2 退出', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const f = baselineFixture(t, tools);
  const run = (v) => runScript(tools, 'baseline-build.sh', [...f.args(), '--print-only'], { SOURCE_DATE_EPOCH: v });
  for (const v of ['1760000000', '315532800', '4354819199']) {
    const r = run(v);
    assert.equal(r.status, 0, r.stderr);
    const lines = r.stdout.split('\n');
    const i = lines.indexOf(`SOURCE_DATE_EPOCH=${v}`);
    assert.ok(i > 0, r.stdout);
    assert.equal(lines[i - 1], '-e');
    assert.ok(i < lines.indexOf('ubuntu:22.04'), '必须是 docker run 的选项，不能落到镜像名之后');
  }
  for (const v of [undefined, '']) {
    const r = run(v);
    assert.equal(r.status, 0, r.stderr);
    assert.ok(!r.stdout.includes('SOURCE_DATE_EPOCH'), r.stdout);
  }
  for (const v of ['abc', '-1', '1.5', ' 1760000000', '1760000000\n', '01760000000', '0', '315532799', '4354819200', '99999999999999999999', '$(id)']) {
    const r = run(v);
    assert.equal(r.status, 2, `${JSON.stringify(v)}: ${r.stdout}${r.stderr}`);
    assert.match(r.stderr, /SOURCE_DATE_EPOCH/);
  }
});

test('verify-linux.sh：参数不合法时以 2 退出（不会因为缺参数而“空跑通过”）', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const d = tmp(t);
  const f = path.join(d, 'x.deb');
  fs.writeFileSync(f, '');
  for (const args of [[], [f], ['rpm', f, 'cli', '1.0.0'], ['deb', f, 'gateway', '1.0.0'], ['appimage', f, 'cli', '1.0.0'], ['deb', path.join(d, 'none.deb'), 'cli', '1.0.0'],
    ['deb', f, 'cli', 'dev'], ['deb', f, 'cli', '1.0'], ['deb', f, 'cli', '1.0.0\n'], ['deb', f, 'cli', 'v1.0.0'], ['deb', f, 'cli', '1.0.0', 'extra'],
    // 与 validateVersion / baseline-build.sh 同一严格 SemVer 口径：前导零与空预发布段都拒绝（appimage 路径不要求 root，旧的宽松正则会放行并走到后面）。
    ['appimage', f, 'desktop', '01.0.0'], ['appimage', f, 'desktop', '1.0.0-'], ['appimage', f, 'desktop', '1.0.0-rc..1']]) {
    const r = runScript(tools, 'verify-linux.sh', args.map((a) => (a.includes(path.sep) || a.includes('/') ? tools.posix(a) : a)));
    assert.equal(r.status, 2, `参数 ${JSON.stringify(args)} 应以 2 退出: ${r.stdout}${r.stderr}`);
  }
});

test('verify-linux.sh：预发布版本号的 deb 版本转换与 build-deb 的 debVersion 一致（不残留字面反斜杠）', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const text = fs.readFileSync(path.join(LINUX, 'verify-linux.sh'), 'utf8');
  const line = text.split('\n').find((l) => /^\s*tilde=.*\bdeb_version=/.test(l));
  assert.ok(line, 'verify-linux.sh 里找不到 deb_version 赋值');
  // 替换串里的 \~ 与裸 ~ 的结果随 bash 版本而异（5.3 把 \~ 化成 ~、把裸 ~ 展开成 $HOME；较老版本会保留字面反斜杠），所以必须经变量传入波浪号。
  assert.doesNotMatch(line.replace("tilde='~';", ''), /\\~|\/~/,'deb_version 的替换串不得直接写 \\~ 或 ~，应通过变量传入');
  for (const version of ['1.2.3', '1.2.3-rc.1', '1.2.3-alpha-2.x']) {
    const r = spawnSync('bash', ['-c', `version="$1"\n${line}\nprintf '%s' "\${deb_version}"`, 'bash', version], { encoding: 'utf8', env: isolatedEnv(), timeout: 30000 });
    assert.equal(r.status, 0, r.stderr);
    assert.equal(r.stdout, debVersion(version), `版本 ${version} 的转换结果与 debVersion 不一致`);
  }
});

test('baseline-build.sh：容器装了 appimagetool 依赖的 file 命令（缺它则 x86_64 的 AppImage 步骤必现失败）', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const f = baselineFixture(t, tools);
  const r = runScript(tools, 'baseline-build.sh', [...f.args(), '--print-only']);
  assert.equal(r.status, 0, r.stderr);
  const lines = r.stdout.split('\n');
  const inner = lines.slice(lines.indexOf('ubuntu:22.04') + 3).join('\n');
  const install = inner.split('\n').filter((l) => /^apt-get install\b/.test(l));
  assert.equal(install.length, 1, '容器脚本里应恰有一条 apt-get install');
  // 按空白拆成包名逐个比对：不能让 profile、file-roller 之类含 file 的子串蒙混过关。
  assert.ok(install[0].split(/\s+/).includes('file'), 'appimagetool 运行时要用 file 命令检测 ELF 架构，容器必须安装 file 包');
});

test('baseline-build.sh：AppImage 只在 x86_64 容器里构建，产物按实际存在的文件复制（arm64 不因缺 AppImage 失败）', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const f = baselineFixture(t, tools);
  const r = runScript(tools, 'baseline-build.sh', [...f.args(), '--print-only']);
  assert.equal(r.status, 0, r.stderr);
  const lines = r.stdout.split('\n');
  const inner = lines.slice(lines.indexOf('ubuntu:22.04') + 3).join('\n');
  const m = /^specs="[^\n]*\n[^\n]*\bfi$/m.exec(inner);
  assert.ok(m, '容器脚本里找不到 specs 构建清单');
  const specsOf = (arch) => {
    const x = spawnSync('bash', ['-c', `uname() { echo ${arch}; }\n${m[0]}\nprintf '%s' "\${specs}"`], { encoding: 'utf8', env: isolatedEnv(), timeout: 30000 });
    assert.equal(x.status, 0, x.stderr);
    return x.stdout.split(/\s+/).filter(Boolean);
  };
  assert.deepEqual(specsOf('x86_64'), ['cli:archive', 'cli:deb', 'desktop:deb', 'desktop:appimage']);
  assert.deepEqual(specsOf('aarch64'), ['cli:archive', 'cli:deb', 'desktop:deb']);
  assert.ok(!/\/out\/\*\.AppImage/.test(inner), '不得对 /out/*.AppImage 通配符硬编码 chown（arm64 没有该产物）');
  assert.ok(!/^cp .*\*\.AppImage.* \/out\/$/m.test(inner), '不得把 *.AppImage 通配符直接交给一次性 cp（arm64 没有该产物）');
  assert.ok(inner.includes('nullglob'), '复制产物前必须开启 nullglob');
});
