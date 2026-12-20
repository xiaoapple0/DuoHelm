/**
 * packaging/macos/ 的离线测试（Issue #87 P8.3a-2）：Info.plist、Mach-O 扫描、签名 / 公证的环境变量门控与调用顺序、
 * assemble-app.sh 与 launcher.sh 的真实运行、bash 3.2 约束的静态守卫、verify-dmg.sh 的参数校验。
 * 全部离线：codesign / xcrun / ditto / hdiutil 一律用注入的假执行器，不碰宿主机的钥匙串与签名身份；
 * 真实签名与公证没有在本仓库实跑过（无苹果证书）。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { isolatedEnv } from './test-support.mjs';
import { APP_EXECUTABLE, BUNDLE_ID, findMachO, isMachOHeader, renderInfoPlist } from '../packaging/macos/app.mjs';
import { buildDmg } from '../packaging/macos/build-dmg.mjs';
import { codesignArgs, notarize, parseNotaryResult, REQUIRED_SIGNED, resolveMacSigning, signApp } from '../packaging/macos/sign.mjs';
import { MACOS_MIN_VERSION, goBuildCommand } from '../packaging/lib/stage.mjs';
import { validateRequest } from '../packaging/lib/validate.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const MAC = path.join(REPO, 'packaging', 'macos');

function tmp(t) {
  // 展开 Windows 8.3 短路径（如 CI 的 RUNNER~1）与 macOS /var -> /private/var，与 shell 的 pwd -P 物理路径一致。
  const d = fs.realpathSync.native(fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-pkg-mac-')));
  t.after(() => fs.rmSync(d, { recursive: true, force: true }));
  return d;
}

/** 对可能尚未创建的子路径，把已存在的最长前缀展开为真实物理路径（消除 8.3 短路径与符号链接差异）。 */
function realpathPrefix(p) {
  const tail = [];
  let cur = path.resolve(p);
  while (!fs.existsSync(cur)) {
    const parent = path.dirname(cur);
    if (parent === cur) break;
    tail.unshift(path.basename(cur));
    cur = parent;
  }
  return path.join(fs.existsSync(cur) ? fs.realpathSync.native(cur) : cur, ...tail);
}
const req = (o = {}) => validateRequest({ product: 'desktop', format: 'dmg', version: '1.2.3', goos: 'darwin', goarch: 'arm64', ...o });

const MACHO_64 = Buffer.from('cffaedfe0c000001000000000200000000000000', 'hex');
const MACHO_FAT = Buffer.from('cafebabe00000002', 'hex');
const JAVA_CLASS = Buffer.from('cafebabe00000034', 'hex');

/** bash 与 cygpath：没有就让调用者 skip。Windows 上 Git Bash 需要 POSIX 路径（$0 与 case /*) 判断都依赖它）。 */
function shellTools() {
  const probe = spawnSync('bash', ['-c', 'echo ok'], { encoding: 'utf8' });
  if (probe.error || probe.status !== 0) return null;
  if (process.platform !== 'win32') return { posix: (p) => p, native: (p) => p };
  const cyg = spawnSync('cygpath', ['-u', os.tmpdir()], { encoding: 'utf8' });
  if (cyg.error || cyg.status !== 0) return null;
  return {
    posix: (p) => spawnSync('cygpath', ['-u', p], { encoding: 'utf8' }).stdout.trim(),
    // 同一目录在 Git Bash 里有多种写法（/tmp/x、8.3 短路径 RUNNER~1 与 pwd -P 解出的完整长路径），比较前统一还原成真实长路径。
    native: (p) => path.normalize(realpathPrefix(spawnSync('cygpath', ['-w', p], { encoding: 'utf8' }).stdout.trim())).toLowerCase(),
  };
}
function runBash(tools, script, args, opts = {}) {
  return spawnSync('bash', [tools.posix(script), ...args.map((a) => tools.posix(a))], { encoding: 'utf8', env: isolatedEnv(opts.env), cwd: opts.cwd });
}

/** 一个最小的“暂存目录”夹具（assemble-app.sh 的输入）。 */
function makeStage(dir) {
  fs.mkdirSync(dir, { recursive: true });
  for (const f of ['duohelm-desktop', 'duohelm', 'uv']) fs.writeFileSync(path.join(dir, f), `#!/bin/sh\necho ${f}\n`, { mode: 0o755 });
  fs.writeFileSync(path.join(dir, '.duohelm-install-channel'), 'macos-app\n');
  fs.writeFileSync(path.join(dir, 'LICENSE'), 'lic');
  fs.writeFileSync(path.join(dir, 'README.txt'), 'readme');
  fs.mkdirSync(path.join(dir, 'plugins', 'sim-echo'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'plugins', 'sim-echo', 'uv.lock'), 'lock');
  fs.mkdirSync(path.join(dir, 'wheels'));
  fs.writeFileSync(path.join(dir, 'wheels', 'a.whl'), 'whl');
  fs.mkdirSync(path.join(dir, 'python', 'cpython-3.12.16-x', 'bin'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'python', 'cpython-3.12.16-x', 'bin', 'python3'), MACHO_64, { mode: 0o755 });
  return dir;
}

// ---------------------------------------------------------------------------------------------------------------- Info.plist 与构建参数

test('Info.plist：版本取 X.Y.Z、完整版本进自定义键、最低系统版本与 Go 构建一致、包标识与外壳的 Wails UniqueID 同一个', () => {
  const p = renderInfoPlist('1.2.3-rc.1');
  assert.match(p, /<key>CFBundleVersion<\/key><string>1\.2\.3<\/string>/);
  assert.match(p, /<key>CFBundleShortVersionString<\/key><string>1\.2\.3<\/string>/);
  assert.match(p, /<key>DuoHelmFullVersion<\/key><string>1\.2\.3-rc\.1<\/string>/);
  assert.match(p, new RegExp(`<key>LSMinimumSystemVersion</key><string>${MACOS_MIN_VERSION.replace('.', '\\.')}</string>`));
  assert.match(p, new RegExp(`<key>CFBundleExecutable</key><string>${APP_EXECUTABLE}</string>`));
  assert.match(p, /<key>NSHighResolutionCapable<\/key><true\/>/);
  const uniqueID = /uniqueID\s*=\s*"([^"]+)"/.exec(fs.readFileSync(path.join(REPO, 'desktop', 'cmd', 'duohelm-desktop', 'config.go'), 'utf8'))[1];
  assert.equal(BUNDLE_ID, uniqueID, 'CFBundleIdentifier 必须与桌面外壳的 Wails UniqueID 一致');
  for (const bad of ['dev', '1.2', 'v1.2.3', '1.2.3+x', '']) assert.throws(() => renderInfoPlist(bad), /SemVer|版本号/);
  // launcher 必须存在且与 CFBundleExecutable 同名安装（assemble-app.sh 里写死 DuoHelmLauncher）。
  assert.match(fs.readFileSync(path.join(MAC, 'assemble-app.sh'), 'utf8'), new RegExp(`Contents/MacOS/${APP_EXECUTABLE}"`));
});

test('Contents/MacOS 里的文件名在大小写不敏感的卷（APFS / HFS+ 默认）上互不冲突', () => {
  const names = [APP_EXECUTABLE, 'duohelm-desktop', 'duohelm', 'uv'];
  assert.equal(new Set(names.map((n) => n.toLowerCase())).size, names.length, `${names.join(', ')} 有仅大小写不同的名字`);
});

test('darwin 构建带 MACOSX_DEPLOYMENT_TARGET 且桌面版在 darwin 启用 CGO；其他平台不带', () => {
  const mac = goBuildCommand(req(), 'duohelm-desktop', REPO, '/o/duohelm-desktop');
  assert.equal(mac.env.MACOSX_DEPLOYMENT_TARGET, MACOS_MIN_VERSION);
  assert.equal(mac.env.CGO_ENABLED, '1');
  assert.equal(mac.env.GOFLAGS, '');
  assert.ok(!mac.args.includes('-tags'), 'macOS 不需要 gtk3 标签');
  const cli = goBuildCommand(req({ product: 'cli', format: 'archive' }), 'duohelm', REPO, '/o/duohelm');
  assert.equal(cli.env.CGO_ENABLED, '0');
  const win = goBuildCommand(validateRequest({ product: 'desktop', format: 'nsis', version: '1.2.3', goos: 'windows', goarch: 'amd64' }), 'duohelm-desktop.exe', REPO, '/o/x.exe');
  assert.equal(win.env.MACOSX_DEPLOYMENT_TARGET, process.env.MACOSX_DEPLOYMENT_TARGET);
});

// ---------------------------------------------------------------------------------------------------------------- Mach-O 扫描

test('Mach-O 判定：64 位、fat 命中，Java class（同为 CAFEBABE）、脚本与过短文件不命中', () => {
  assert.equal(isMachOHeader(MACHO_64), true);
  assert.equal(isMachOHeader(Buffer.from('feedfacf00000000', 'hex')), true);
  assert.equal(isMachOHeader(MACHO_FAT), true);
  assert.equal(isMachOHeader(JAVA_CLASS), false);
  assert.equal(isMachOHeader(Buffer.from('#!/bin/sh\n')), false);
  assert.equal(isMachOHeader(Buffer.from('cffaed', 'hex')), false);
});

test('findMachO：只收 Mach-O，最深路径在前；符号链接拒绝', (t) => {
  const d = tmp(t);
  fs.mkdirSync(path.join(d, 'a', 'b', 'c'), { recursive: true });
  fs.writeFileSync(path.join(d, 'top'), MACHO_64);
  fs.writeFileSync(path.join(d, 'a', 'mid.dylib'), MACHO_FAT);
  fs.writeFileSync(path.join(d, 'a', 'b', 'c', 'deep.so'), MACHO_64);
  fs.writeFileSync(path.join(d, 'a', 'script.sh'), '#!/bin/sh\n');
  fs.writeFileSync(path.join(d, 'a', 'Foo.class'), JAVA_CLASS);
  fs.writeFileSync(path.join(d, 'a', 'tiny'), 'x');
  assert.deepEqual(findMachO(d).map((p) => path.relative(d, p).split(path.sep).join('/')), ['a/b/c/deep.so', 'a/mid.dylib', 'top']);
  try {
    fs.symlinkSync('top', path.join(d, 'link'));
  } catch (e) {
    if (e.code === 'EPERM' || e.code === 'EACCES') return; // 宿主不允许建符号链接：下面的断言无法构造
    throw e;
  }
  assert.throws(() => findMachO(d), /符号链接/);
});

// ---------------------------------------------------------------------------------------------------------------- 环境变量门控

test('resolveMacSigning：全部未设置是未签名构建；半配置、空值、ad-hoc、相对钥匙串一律失败', () => {
  assert.equal(resolveMacSigning({}), null);
  assert.deepEqual(resolveMacSigning({ DUOHELM_MACOS_SIGN_IDENTITY: 'Developer ID Application: X (ABCDE12345)' }), { identity: 'Developer ID Application: X (ABCDE12345)', profile: null, keychain: null });
  const full = resolveMacSigning({ DUOHELM_MACOS_SIGN_IDENTITY: 'ID', DUOHELM_MACOS_NOTARY_PROFILE: 'prof', DUOHELM_MACOS_KEYCHAIN: path.resolve('/k.keychain-db') });
  assert.equal(full.profile, 'prof');
  for (const env of [
    { DUOHELM_MACOS_NOTARY_PROFILE: 'prof' }, // 只有公证没有签名
    { DUOHELM_MACOS_KEYCHAIN: path.resolve('/k') },
    { DUOHELM_MACOS_SIGN_IDENTITY: '' }, // 已设置却为空（CI 里 secrets 缺失展开成空串）不能悄悄产出未签名的发布物
    { DUOHELM_MACOS_SIGN_IDENTITY: '   ' },
    { DUOHELM_MACOS_SIGN_IDENTITY: ' ID' },
    { DUOHELM_MACOS_SIGN_IDENTITY: 'ID\nx' },
    { DUOHELM_MACOS_SIGN_IDENTITY: '-' },
    { DUOHELM_MACOS_SIGN_IDENTITY: 'ID', DUOHELM_MACOS_NOTARY_PROFILE: '' },
    { DUOHELM_MACOS_SIGN_IDENTITY: 'ID', DUOHELM_MACOS_KEYCHAIN: 'relative.keychain' },
  ]) assert.throws(() => resolveMacSigning(env), Error, `应拒绝 ${JSON.stringify(env)}`);
});

test('codesign 参数：强制重签、hardened runtime、安全时间戳、entitlements 与可选钥匙串；目标永远最后', () => {
  const a = codesignArgs({ identity: 'ID', keychain: '/k' }, '/x/y', '/e.plist');
  assert.deepEqual(a, ['--force', '--sign', 'ID', '--timestamp', '--options', 'runtime', '--keychain', '/k', '--entitlements', '/e.plist', '/x/y']);
  assert.deepEqual(codesignArgs({ identity: 'ID', keychain: null }, '/d.dmg', null), ['--force', '--sign', 'ID', '--timestamp', '--options', 'runtime', '/d.dmg']);
});

// ---------------------------------------------------------------------------------------------------------------- 签名与公证的调用顺序

function makeApp(dir, { omit } = {}) {
  const files = {
    'Contents/MacOS/duohelm-desktop': MACHO_64,
    'Contents/MacOS/duohelm': MACHO_64,
    'Contents/MacOS/uv': MACHO_64,
    'Contents/MacOS/DuoHelmLauncher': Buffer.from('#!/bin/sh\n'),
    'Contents/Resources/python/cpython-3.12.16-x/bin/python3.12': MACHO_64,
    'Contents/Resources/python/cpython-3.12.16-x/lib/python3.12/lib-dynload/_ssl.so': MACHO_FAT,
    'Contents/Resources/python/cpython-3.12.16-x/lib/python3.12/os.py': Buffer.from('# py\n'),
  };
  for (const [rel, data] of Object.entries(files)) {
    if (rel === omit) continue;
    const p = path.join(dir, ...rel.split('/'));
    fs.mkdirSync(path.dirname(p), { recursive: true });
    fs.writeFileSync(p, data);
  }
  return dir;
}
const recorder = (calls, handler = () => ({ status: 0, stdout: '', stderr: '' })) => (cmd, args, opts = {}) => {
  calls.push({ cmd, args });
  return handler(cmd, args, opts);
};

test('signApp：每个 Mach-O 先于 .app 本身签名、深层先于浅层，验签最后；缺主二进制或 codesign 失败即中止', (t) => {
  const app = makeApp(path.join(tmp(t), 'DuoHelm.app'));
  const calls = [];
  const n = signApp({ app, cfg: { identity: 'ID', keychain: null }, entitlements: '/e.plist', run: recorder(calls) });
  assert.equal(n, 5);
  const signed = calls.filter((c) => c.args.includes('--sign')).map((c) => c.args.at(-1));
  assert.equal(signed.at(-1), app, '.app 必须最后签');
  const inner = signed.slice(0, -1);
  const rel = inner.map((p) => path.relative(app, p).split(path.sep).join('/'));
  for (const need of REQUIRED_SIGNED) assert.ok(rel.includes(need), `没有签 ${need}`);
  assert.ok(rel.indexOf('Contents/Resources/python/cpython-3.12.16-x/lib/python3.12/lib-dynload/_ssl.so') < rel.indexOf('Contents/MacOS/uv'), '深层文件先于浅层');
  assert.ok(!rel.includes('Contents/MacOS/DuoHelmLauncher'), '脚本 launcher 不是 Mach-O，由 .app 的封印覆盖');
  assert.ok(calls.every((c) => c.cmd === 'codesign'));
  assert.deepEqual(calls.at(-1).args.slice(0, 3), ['--verify', '--deep', '--strict']);
  assert.ok(calls.filter((c) => c.args.includes('--sign')).every((c) => c.args.includes('--entitlements')));

  const missing = makeApp(path.join(tmp(t), 'M.app'), { omit: 'Contents/MacOS/uv' });
  assert.throws(() => signApp({ app: missing, cfg: { identity: 'ID' }, entitlements: '/e', run: recorder([]) }), /Contents\/MacOS\/uv/);

  const failCalls = [];
  const failing = recorder(failCalls, () => ({ status: 1, stdout: '', stderr: 'no identity' }));
  assert.throws(() => signApp({ app, cfg: { identity: 'ID' }, entitlements: '/e', run: failing }), /codesign.*失败.*no identity/s);
  assert.equal(failCalls.length, 1, '第一次失败后不得继续签其余文件');
});

test('notarize：未配置 profile 跳过且不调用任何命令；Accepted 才 staple；Invalid / 非 JSON / 非零退出都抛错且不 staple', () => {
  const calls = [];
  assert.equal(notarize({ target: '/a.zip', stapleTarget: '/A.app', cfg: { profile: null }, run: recorder(calls) }), false);
  assert.equal(calls.length, 0);

  const ok = [];
  const accepted = recorder(ok, (cmd, args) => (args[0] === 'notarytool' ? { status: 0, stdout: 'Conducting pre-submission checks…\n{"id":"abc","status":"Accepted"}\n', stderr: '' } : { status: 0, stdout: '', stderr: '' }));
  assert.equal(notarize({ target: '/a.zip', stapleTarget: '/A.app', cfg: { profile: 'prof', keychain: '/k' }, run: accepted }), true);
  assert.deepEqual(ok.map((c) => c.args.slice(0, 2).join(' ')), ['notarytool submit', 'stapler staple', 'stapler validate']);
  assert.deepEqual(ok[0].args, ['notarytool', 'submit', '/a.zip', '--keychain-profile', 'prof', '--keychain', '/k', '--wait', '--output-format', 'json']);
  assert.ok(!ok[0].args.some((a) => /password/i.test(a)), '凭证不经命令行参数');

  for (const [stdout, status, re] of [['{"id":"abc","status":"Invalid"}', 0, /Invalid.*abc/s], ['not json', 0, /无法解析/], ['', 1, /退出码 1/], ['{"id":"x"}', 0, /status/]]) {
    const c = [];
    assert.throws(() => notarize({ target: '/a.zip', stapleTarget: '/A.app', cfg: { profile: 'p' }, run: recorder(c, () => ({ status, stdout, stderr: '' })) }), re);
    assert.equal(c.filter((x) => x.args[0] === 'stapler').length, 0, '未通过公证不得 staple');
  }
  assert.throws(() => parseNotaryResult('{broken}'), /JSON/);
});

/** buildDmg 的假执行器：assemble-app.sh 写出 .app 夹具，make-dmg.sh 写出 .dmg。 */
function dmgRun(calls) {
  return recorder(calls, (cmd, args) => {
    if (cmd === '/bin/bash' && args[0].endsWith('assemble-app.sh')) makeApp(args[2]);
    if (cmd === '/bin/bash' && args[0].endsWith('make-dmg.sh')) fs.writeFileSync(args[2], 'dmg');
    if (cmd === 'xcrun' && args[0] === 'notarytool') return { status: 0, stdout: '{"id":"i","status":"Accepted"}', stderr: '' };
    return { status: 0, stdout: '', stderr: '' };
  });
}

test('buildDmg 未配置证书：只组装并封装，不调用 codesign / xcrun；非 macOS 宿主与已存在的输出被拒绝', (t) => {
  const d = tmp(t);
  const out = path.join(d, 'out');
  fs.mkdirSync(out);
  const calls = [];
  const logs = [];
  const dmg = buildDmg({ req: req(), stageDir: makeStage(path.join(d, 'stage')), outDir: out, workDir: path.join(d, 'work'), run: dmgRun(calls), env: {}, hostPlatform: 'darwin', log: (m) => logs.push(m) });
  assert.equal(path.basename(dmg), 'duohelm-desktop-1.2.3-darwin-arm64.dmg');
  assert.deepEqual(calls.map((c) => path.basename(c.args[0])), ['assemble-app.sh', 'make-dmg.sh']);
  assert.ok(calls.every((c) => c.cmd === '/bin/bash'));
  assert.ok(logs.some((m) => /未设置 DUOHELM_MACOS_SIGN_IDENTITY.*未签名/.test(m)));
  assert.match(fs.readFileSync(path.join(d, 'work', 'Info.plist'), 'utf8'), /DuoHelmFullVersion/);
  assert.throws(() => buildDmg({ req: req(), stageDir: d, outDir: out, workDir: path.join(d, 'w2'), run: dmgRun([]), env: {}, hostPlatform: 'darwin' }), /拒绝覆盖/);
  assert.throws(() => buildDmg({ req: req(), stageDir: d, outDir: out, workDir: path.join(d, 'w3'), run: dmgRun([]), env: {}, hostPlatform: 'linux' }), /只能在 macOS/);
  assert.throws(() => buildDmg({ req: req({ product: 'cli', format: 'archive' }), stageDir: d, outDir: out, workDir: d, run: dmgRun([]), env: {}, hostPlatform: 'darwin' }), /dmg 格式/);
});

test('buildDmg 配置签名与公证：组装 → 签 .app → 公证并 staple .app → 封 DMG → 签 DMG → 公证并 staple DMG，顺序固定', (t) => {
  const d = tmp(t);
  const out = path.join(d, 'out');
  fs.mkdirSync(out);
  const calls = [];
  buildDmg({
    req: req(), stageDir: makeStage(path.join(d, 'stage')), outDir: out, workDir: path.join(d, 'work'), run: dmgRun(calls),
    env: { DUOHELM_MACOS_SIGN_IDENTITY: 'ID', DUOHELM_MACOS_NOTARY_PROFILE: 'prof' }, hostPlatform: 'darwin',
  });
  const phase = (c) => {
    if (c.cmd === '/bin/bash') return path.basename(c.args[0]);
    if (c.cmd === 'codesign') return c.args[0] === '--verify' ? 'verify' : c.args.at(-1).endsWith('.dmg') ? 'sign-dmg' : c.args.at(-1).endsWith('.app') ? 'sign-app' : 'sign-file';
    if (c.cmd === 'ditto') return 'zip';
    return `${c.args[0]}-${c.args[1]}`.replace('notarytool-submit', c.args[2].endsWith('.zip') ? 'notarize-app' : 'notarize-dmg');
  };
  const seq = calls.map(phase);
  const collapsed = seq.filter((p, i) => !(p === 'sign-file' && seq[i - 1] === 'sign-file'));
  assert.deepEqual(collapsed, [
    'assemble-app.sh', 'sign-file', 'sign-app', 'verify', 'zip', 'notarize-app', 'stapler-staple', 'stapler-validate',
    'make-dmg.sh', 'sign-dmg', 'verify', 'notarize-dmg', 'stapler-staple', 'stapler-validate',
  ]);
  assert.ok(!fs.existsSync(path.join(d, 'work', 'DuoHelm-notary.zip')), '公证用的临时 zip 必须清理');
  const stapleTargets = calls.filter((c) => c.args[1] === 'staple').map((c) => path.extname(c.args[2]));
  assert.deepEqual(stapleTargets, ['.app', '.dmg']);

  // 只签不公证：不出现 ditto 与 xcrun。
  const d2 = tmp(t);
  fs.mkdirSync(path.join(d2, 'out'));
  const calls2 = [];
  buildDmg({ req: req(), stageDir: makeStage(path.join(d2, 'stage')), outDir: path.join(d2, 'out'), workDir: path.join(d2, 'work'), run: dmgRun(calls2), env: { DUOHELM_MACOS_SIGN_IDENTITY: 'ID' }, hostPlatform: 'darwin' });
  assert.ok(!calls2.some((c) => c.cmd === 'xcrun' || c.cmd === 'ditto'));
  assert.ok(calls2.some((c) => c.cmd === 'codesign'));

  // 公证被拒：不得产出（已写出的 dmg 由上层构建失败处理），且错误指出提交 ID。
  const d3 = tmp(t);
  fs.mkdirSync(path.join(d3, 'out'));
  const bad = recorder([], (cmd, args) => (cmd === 'xcrun' && args[0] === 'notarytool' ? { status: 0, stdout: '{"id":"zzz","status":"Invalid"}', stderr: '' } : dmgRun([])(cmd, args)));
  assert.throws(() => buildDmg({ req: req(), stageDir: makeStage(path.join(d3, 'stage')), outDir: path.join(d3, 'out'), workDir: path.join(d3, 'work'), run: bad, env: { DUOHELM_MACOS_SIGN_IDENTITY: 'ID', DUOHELM_MACOS_NOTARY_PROFILE: 'p' }, hostPlatform: 'darwin' }), /zzz/);
});

// ---------------------------------------------------------------------------------------------------------------- assemble-app.sh 真实运行

test('assemble-app.sh：产出约定布局（外壳 / duohelm / uv 同在 Contents/MacOS，标记在 Contents/Resources），输入不合法时以 2 退出且不产出', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const d = tmp(t);
  const stage = makeStage(path.join(d, 'stage'));
  const plist = path.join(d, 'Info.plist');
  fs.writeFileSync(plist, renderInfoPlist('1.2.3'));
  const script = path.join(MAC, 'assemble-app.sh');
  const launcher = path.join(MAC, 'launcher.sh');
  const app = path.join(d, 'out', 'DuoHelm.app');
  const r = runBash(tools, script, [stage, app, plist, launcher]);
  assert.equal(r.status, 0, r.stderr);
  const rel = (p) => path.join(app, ...p.split('/'));
  for (const f of ['Contents/MacOS/DuoHelmLauncher', 'Contents/MacOS/duohelm-desktop', 'Contents/MacOS/duohelm', 'Contents/MacOS/uv', 'Contents/Info.plist', 'Contents/PkgInfo',
    'Contents/Resources/.duohelm-install-channel', 'Contents/Resources/LICENSE', 'Contents/Resources/README.txt', 'Contents/Resources/plugins/sim-echo/uv.lock',
    'Contents/Resources/wheels/a.whl', 'Contents/Resources/python/cpython-3.12.16-x/bin/python3']) {
    assert.ok(fs.existsSync(rel(f)), `缺少 ${f}`);
  }
  assert.equal(fs.readFileSync(rel('Contents/Resources/.duohelm-install-channel'), 'utf8').trim(), 'macos-app');
  assert.ok(!fs.existsSync(rel('Contents/MacOS/.duohelm-install-channel')), '标记不能放进 Contents/MacOS');
  assert.equal(fs.readFileSync(rel('Contents/MacOS/DuoHelmLauncher'), 'utf8'), fs.readFileSync(launcher, 'utf8'));
  if (process.platform !== 'win32') {
    const mode = (f) => fs.statSync(rel(f)).mode & 0o777;
    assert.equal(mode('Contents/MacOS/uv'), 0o755);
    assert.equal(mode('Contents/MacOS/DuoHelmLauncher'), 0o755);
    assert.equal(mode('Contents/Info.plist'), 0o644);
    assert.equal(mode('Contents/Resources/python/cpython-3.12.16-x/bin/python3'), 0o755);
    assert.equal(mode('Contents/Resources/wheels/a.whl'), 0o644);
  }

  // 失败路径：全部以 2 退出，且不留下半成品。
  const again = runBash(tools, script, [stage, app, plist, launcher]);
  assert.equal(again.status, 2, '输出已存在必须拒绝覆盖');
  const badCases = {
    '输出名不是 .app': [stage, path.join(d, 'out2', 'DuoHelm'), plist, launcher],
    '少一个参数': [stage, path.join(d, 'out3', 'X.app'), plist],
    'plist 不存在': [stage, path.join(d, 'out4', 'X.app'), path.join(d, 'none.plist'), launcher],
  };
  for (const [name, args] of Object.entries(badCases)) assert.equal(runBash(tools, script, args).status, 2, name);
  for (const mutate of [
    ['渠道标记不是 macos-app', (s) => fs.writeFileSync(path.join(s, '.duohelm-install-channel'), 'archive\n')],
    ['缺少 uv', (s) => fs.rmSync(path.join(s, 'uv'))],
    ['缺少 python 目录', (s) => fs.rmSync(path.join(s, 'python'), { recursive: true })],
  ]) {
    const s2 = makeStage(path.join(tmp(t), 'stage'));
    mutate[1](s2);
    const out = path.join(tmp(t), 'o', 'DuoHelm.app');
    const res = runBash(tools, script, [s2, out, plist, launcher]);
    assert.equal(res.status, 2, mutate[0]);
    assert.ok(!fs.existsSync(out), `${mutate[0]}：不得产出半成品`);
  }
  try {
    const s3 = makeStage(path.join(tmp(t), 'stage'));
    fs.symlinkSync('uv', path.join(s3, 'link'));
    const out = path.join(tmp(t), 'o', 'DuoHelm.app');
    const res = runBash(tools, script, [s3, out, plist, launcher]);
    assert.equal(res.status, 2, '暂存目录里有符号链接必须拒绝');
    assert.match(res.stderr, /符号链接/);
  } catch (e) {
    if (e.code !== 'EPERM' && e.code !== 'EACCES') throw e;
  }
});

// ---------------------------------------------------------------------------------------------------------------- launcher.sh

test('launcher.sh：补齐插件目录与 daemon 参数后 exec 外壳，路径取自自身位置（含空格也成立），用户参数追加在后', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const d = path.join(tmp(t), 'with space', 'DuoHelm.app', 'Contents');
  fs.mkdirSync(path.join(d, 'MacOS'), { recursive: true });
  fs.mkdirSync(path.join(d, 'Resources'));
  fs.copyFileSync(path.join(MAC, 'launcher.sh'), path.join(d, 'MacOS', 'DuoHelmLauncher'));
  fs.writeFileSync(path.join(d, 'MacOS', 'duohelm-desktop'), '#!/bin/sh\nfor a in "$@"; do printf "%s\\n" "$a"; done\n', { mode: 0o755 });
  const launcher = path.join(d, 'MacOS', 'DuoHelmLauncher');
  for (const [name, cwd, invoke] of [['绝对路径', os.tmpdir(), launcher], ['相对路径', path.join(d, 'MacOS'), './DuoHelmLauncher']]) {
    const posixCwd = tools.posix(cwd);
    const r = spawnSync('bash', ['-c', `cd "$1" && sh "$2" --extra "x y"`, '_', posixCwd, name === '绝对路径' ? tools.posix(invoke) : invoke], { encoding: 'utf8', env: isolatedEnv() });
    assert.equal(r.status, 0, `${name}: ${r.stderr}`);
    const args = r.stdout.split('\n').filter((l, i, a) => l !== '' || i < a.length - 1);
    const res = tools.posix(path.join(d, 'Resources'));
    const macos = tools.posix(path.join(d, 'MacOS'));
    // launcher 用 pwd -P 取物理路径：Windows 的 Git Bash 里 /tmp 与 8.3 短路径会被解成长路径，所以带路径的参数按“还原后的真实路径”比较，而不是比字面写法。
    const canon = (a) => a.replace(/\/.*$/, (p) => tools.native(p));
    assert.deepEqual(args.map(canon), [
      '--daemon-bin', `${macos}/duohelm`,
      '--plugins-dir', `${res}/plugins`,
      '--daemon-arg=--auto-setup-venv', '--daemon-arg=--offline-venv',
      `--daemon-arg=--wheel-dir=${res}/wheels`, `--daemon-arg=--python-dir=${res}/python`,
      '--extra', 'x y',
    ].map(canon), name);
  }
});

// ---------------------------------------------------------------------------------------------------------------- bash 3.2 与 BSD install 约束

const MAC_SCRIPTS = ['assemble-app.sh', 'make-dmg.sh', 'verify-dmg.sh', 'launcher.sh'];

test('macos/*.sh：语法正确；不用 install -D 与 bash 4+ 特性；变量引用都加花括号；shebang 用系统自带的 /bin/bash（launcher 用 /bin/sh）', (t) => {
  for (const name of MAC_SCRIPTS) {
    const text = fs.readFileSync(path.join(MAC, name), 'utf8');
    assert.ok(!text.includes('\r'), `${name} 必须是 LF`);
    assert.equal(text.split('\n')[0], name === 'launcher.sh' ? '#!/bin/sh' : '#!/bin/bash', `${name} 的 shebang`);
    const code = text.split('\n').filter((l) => !/^\s*#/.test(l)).join('\n');
    assert.doesNotMatch(code, /\binstall\s+(-[A-Za-z]*D|--directory-create|-D)/, `${name}: BSD install 没有 -D`);
    assert.doesNotMatch(code, /\binstall\s+-[A-Za-z]*D/, `${name}: BSD install 没有 -D`);
    for (const [re, what] of [[/declare\s+-A/, '关联数组'], [/\bmapfile\b|\breadarray\b/, 'mapfile'], [/\$\{[A-Za-z_]+(,,|\^\^)/, '大小写转换'], [/&>>/, '&>>'], [/\|&/, '|&'], [/\bcoproc\b/, 'coproc'], [/\[\[\s+-v\b/, '[[ -v'], [/;;&|;&/, 'case 贯穿']]) {
      assert.doesNotMatch(code, re, `${name}: bash 3.2 不支持${what}`);
    }
    // 不带花括号的 $名字（$1 $@ $# $? $$ $( $' 与 $0 不算）：bash 3.2 会把其后的非 ASCII 字符并进变量名。
    const bare = [...code.matchAll(/\$([A-Za-z_][A-Za-z0-9_]*)/g)].map((m) => m[0]);
    assert.deepEqual(bare, [], `${name} 有未加花括号的变量引用`);
    const probe = spawnSync(name === 'launcher.sh' ? 'sh' : 'bash', ['-n', path.join(MAC, name)], { encoding: 'utf8' });
    if (probe.error) { t.diagnostic(`没有 ${name === 'launcher.sh' ? 'sh' : 'bash'}，跳过 ${name} 的语法检查`); continue; }
    assert.equal(probe.status, 0, `${name}: ${probe.stderr}`);
  }
});

test('entitlements.plist 模板：是合法的 plist 结构，只含有注释说明理由的三项，不含 JIT 类权限', () => {
  const text = fs.readFileSync(path.join(MAC, 'entitlements.plist'), 'utf8');
  const keys = [...text.matchAll(/<key>([^<]+)<\/key>\s*<true\/>/g)].map((m) => m[1]).sort();
  assert.deepEqual(keys, ['com.apple.security.cs.disable-library-validation', 'com.apple.security.network.client', 'com.apple.security.network.server']);
  assert.doesNotMatch(text.replace(/<!--[\s\S]*?-->/g, ''), /allow-jit|allow-unsigned-executable-memory/);
  for (const k of keys) assert.ok(text.includes(`<key>${k}</key>`), `缺少 ${k}`);
  assert.match(text, /^<\?xml/);
  assert.match(text, /<plist version="1\.0">[\s\S]*<dict>[\s\S]*<\/dict>[\s\S]*<\/plist>/);
});

// ---------------------------------------------------------------------------------------------------------------- verify-dmg.sh / make-dmg.sh 参数校验

test('verify-dmg.sh 与 make-dmg.sh：参数不合法时以 2 退出（不会因为缺参数而“空跑通过”）', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const d = tmp(t);
  const dmg = path.join(d, 'x.dmg');
  fs.writeFileSync(dmg, '');
  const verify = path.join(MAC, 'verify-dmg.sh');
  for (const args of [[], [dmg, path.join(d, 'i'), '1.0.0'], [path.join(d, 'none.dmg'), path.join(d, 'i'), '1.0.0', 'signed'], [dmg, path.join(d, 'i'), '1.0.0', 'maybe'],
    [dmg, path.join(d, 'i'), 'dev', 'unsigned'], [dmg, path.join(d, 'i'), '1.0.0+x', 'unsigned'], [dmg, path.join(d, 'i'), '1.0.0 ', 'unsigned']]) {
    const r = runBash(tools, verify, args);
    assert.equal(r.status, 2, `参数 ${JSON.stringify(args)} 应以 2 退出: ${r.stdout}${r.stderr}`);
  }
  fs.mkdirSync(path.join(d, 'busy'));
  fs.writeFileSync(path.join(d, 'busy', 'x'), 'x');
  assert.equal(runBash(tools, verify, [dmg, path.join(d, 'busy'), '1.0.0', 'unsigned']).status, 2, '非空安装目录必须拒绝');

  const make = path.join(MAC, 'make-dmg.sh');
  fs.mkdirSync(path.join(d, 'DuoHelm.app'));
  for (const args of [[], [path.join(d, 'DuoHelm.app'), path.join(d, 'o.dmg')], [path.join(d, 'DuoHelm'), path.join(d, 'o.dmg'), 'V'], [path.join(d, 'DuoHelm.app'), path.join(d, 'o.img'), 'V'],
    [path.join(d, 'DuoHelm.app'), dmg, 'V'], [path.join(d, 'DuoHelm.app'), path.join(d, 'o.dmg'), '-bad'], [path.join(d, 'DuoHelm.app'), path.join(d, 'o.dmg'), 'a;b'], [path.join(d, 'DuoHelm.app'), path.join(d, 'o.dmg'), '']]) {
    const r = runBash(tools, make, args);
    assert.equal(r.status, 2, `make-dmg 参数 ${JSON.stringify(args)} 应以 2 退出: ${r.stdout}${r.stderr}`);
  }
});

// ---------------------------------------------------------------------------------------------------------------- make-dmg.sh 的 hdiutil 重试与错误可见性

/**
 * 在同一个 bash 里定义假的 hdiutil / ditto / sleep 函数后 source make-dmg.sh（函数优先于 PATH，不碰真实 hdiutil 与宿主机磁盘镜像）。
 * 假 hdiutil 前 failFirst 次以 1 退出并向 stderr 打 “Resource busy”（先留下半成品，像真实失败那样；已存在输出时按真实行为拒绝，因为没有 -ov）。
 */
function runMakeDmg(t, tools, failFirst) {
  const d = tmp(t);
  const app = path.join(d, 'DuoHelm.app');
  fs.mkdirSync(path.join(app, 'Contents'), { recursive: true });
  const dmg = path.join(d, 'out', 'o.dmg');
  const state = path.join(d, 'state');
  fs.mkdirSync(state);
  const prelude = [
    'hdiutil() {',
    '  echo "$*" >> "${STATE}/hdiutil.log"',
    '  n="$(wc -l < "${STATE}/hdiutil.log" | tr -d " ")"',
    '  eval "out=\\"\\${$#}\\""',
    '  if [ -e "${out}" ]; then echo "hdiutil: create failed - File exists" >&2; return 1; fi',
    '  if [ "${n}" -le "${FAIL_FIRST}" ]; then : > "${out}"; echo "hdiutil: create failed - Resource busy" >&2; return 1; fi',
    '  echo "created: ${out}"; : > "${out}"',
    '}',
    'ditto() { mkdir -p "$2" && cp -R "$1/." "$2/"; }',
    // Windows 的 Git Bash 默认不能建符号链接；链接只影响镜像内容，不影响这里要测的重试逻辑。
    'ln() { :; }',
    'sleep() { echo "$*" >> "${STATE}/sleep.log"; }',
    '. "$0" "$@"',
  ].join('\n');
  const r = spawnSync('bash', ['-c', prelude, tools.posix(path.join(MAC, 'make-dmg.sh')), tools.posix(app), tools.posix(dmg), 'DuoHelm 1.2.3'],
    { encoding: 'utf8', env: isolatedEnv({ STATE: tools.posix(state), FAIL_FIRST: String(failFirst) }), timeout: 60000 });
  const lines = (name) => (fs.existsSync(path.join(state, name)) ? fs.readFileSync(path.join(state, name), 'utf8').split('\n').filter(Boolean) : []);
  return { r, dmg, hdiutil: lines('hdiutil.log'), sleeps: lines('sleep.log') };
}

test('make-dmg.sh：hdiutil create 偶发失败时先清掉半成品再有限重试，最终成功；真实报错不被吞（不加 -quiet）', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const x = runMakeDmg(t, tools, 2);
  assert.equal(x.r.status, 0, `${x.r.stdout}${x.r.stderr}`);
  assert.equal(x.hdiutil.length, 3, '前两次失败、第三次成功');
  assert.ok(fs.existsSync(x.dmg), '成功后必须有 DMG');
  assert.equal(x.sleeps.length, 2, '每次失败后退避一次');
  assert.match(x.r.stderr, /Resource busy/, 'hdiutil 的真实报错必须出现在 stderr');
  for (const call of x.hdiutil) {
    assert.match(call, /^create /);
    assert.ok(!/(^|\s)-quiet(\s|$)/.test(call), `hdiutil create 不得带 -quiet（它会关掉 stderr，失败原因丢失）: ${call}`);
    assert.match(call, /-format UDZO/);
  }
  assert.match(x.r.stdout, /已生成/);
});

test('make-dmg.sh：hdiutil create 持续失败时重试次数有上限，以非零（且不是参数错误的 2）退出、stderr 带着真实报错、不留下半成品', (t) => {
  const tools = shellTools();
  if (!tools) { t.skip('没有 bash（或 Windows 上没有 cygpath）'); return; }
  const x = runMakeDmg(t, tools, 1000);
  assert.equal(x.r.status, 1, `${x.r.stdout}${x.r.stderr}`);
  assert.equal(x.hdiutil.length, 4, '最多尝试 4 次');
  assert.equal(x.sleeps.length, 3, '最后一次失败后不再退避');
  assert.match(x.r.stderr, /Resource busy/);
  assert.match(x.r.stderr, /make-dmg\.sh.*4/, '报错要说明已尝试的次数');
  assert.ok(!fs.existsSync(x.dmg), '失败后不得留下半成品 DMG（build-dmg 会把存在的文件当成产物）');
  assert.ok(!/已生成/.test(x.r.stdout));
});

test('verify-dmg.sh：挂载与卸载镜像的 hdiutil 不加 -quiet（失败原因要能在 CI 日志里看到）；只有清理里尽力而为的 detach 可以静默', () => {
  const text = fs.readFileSync(path.join(MAC, 'verify-dmg.sh'), 'utf8');
  const code = text.split('\n').filter((l) => !/^\s*#/.test(l));
  const checked = code.filter((l) => /\bhdiutil\s+(attach|detach)\b/.test(l) && !/^cleanup\(\)/.test(l));
  assert.equal(checked.length, 2, '应有一次挂载和一次受检的卸载');
  for (const l of checked) assert.ok(!/-quiet/.test(l), `不得静默: ${l}`);
});
