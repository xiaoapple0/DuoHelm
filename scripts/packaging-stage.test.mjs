/**
 * packaging/ 的离线测试（Issue #87 P8.3a-1）：pyproject 改写、构建白名单与版本注入、暂存布局、签名钩子、NSIS 脚本静态约束、命令行校验。
 * 全部离线：外部命令（go / uv / makensis / 签名钩子）一律用注入的假执行器，不联网、不读宿主机配置。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import zlib from 'node:zlib';
import { fileURLToPath } from 'node:url';

import { isolatedEnv } from './test-support.mjs';
import { main, parseCli } from '../packaging/build.mjs';
import { assertLockRelocatable, copyTree, entryPackage, rewritePyproject, stagePluginSources } from '../packaging/lib/pyplugin.mjs';
import { resolveSignHook, signFiles } from '../packaging/lib/sign.mjs';
import {
  BUNDLED_PLUGINS, GO_PACKAGES, assertUvBin, copyPythonRuntime, goBuildCommand, isExecutablePath, ldflags, listTree, readUvVersion, renderMarker, renderReadme,
  renderSetupPluginCmd, stageProduct,
} from '../packaging/lib/stage.mjs';
import { validateRequest } from '../packaging/lib/validate.mjs';
import { buildNsis, makensisArgs, versionNum } from '../packaging/windows/build-nsis.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const UV_VERSION = readUvVersion(fs.readFileSync(path.join(REPO, 'Taskfile.yml'), 'utf8'));

function tmp(t) {
  const d = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-pkg-stage-'));
  t.after(() => fs.rmSync(d, { recursive: true, force: true }));
  return d;
}
const req = (o = {}) => validateRequest({ product: 'cli', format: 'archive', version: '1.2.3', goos: 'linux', goarch: 'amd64', ...o });

/** 假执行器：go build 写出 -o 指定的文件；uv --version 返回固定版本；其余命令记录后成功。 */
function fakeRun(calls, { uvVersion = UV_VERSION } = {}) {
  return (cmd, args, opts = {}) => {
    calls.push({ cmd, args, opts });
    if (cmd === 'go') fs.writeFileSync(args[args.indexOf('-o') + 1], `fake-binary ${args.join(' ')}`);
    if (args[0] === '--version') return { status: 0, stdout: `uv ${uvVersion} (fake)\n`, stderr: '' };
    return { status: 0, stdout: '', stderr: '' };
  };
}
function fakeUv(dir) {
  const p = path.join(dir, 'uv-fake');
  fs.writeFileSync(p, 'fake-uv');
  return p;
}

// ---------------------------------------------------------------------------------------------------------------- pyproject

test('rewritePyproject：真实 sim-echo 的路径依赖改写成固定版本，去掉 sources 与 ruff，追加 package = false', () => {
  const text = fs.readFileSync(path.join(REPO, 'plugins', 'sim-echo', 'pyproject.toml'), 'utf8');
  const out = rewritePyproject(text, (name) => ({ 'duohelm-sdk': '9.9.1', 'duohelm-proto': '9.9.2' })[name]);
  assert.match(out, /dependencies = \["duohelm-sdk==9\.9\.1", "duohelm-proto==9\.9\.2"\]/);
  assert.doesNotMatch(out, /^\[tool\.(uv\.sources|ruff)/m);
  assert.doesNotMatch(out, /\.\.\/\.\.\//);
  assert.doesNotMatch(out, /editable 路径依赖装进/, '紧邻被删表的说明注释也要一并删除');
  assert.match(out, /\n\[tool\.uv\]\npackage = false\n$/);
  assert.match(out, /\[build-system\]/);
  assert.match(out, /\[tool\.hatch\.build\.targets\.wheel\]/);
});

test('rewritePyproject：无法识别的写法一律抛错而不是猜测', () => {
  const v = () => '1.0.0';
  const base = '[project]\nname = "x"\nversion = "1"\ndependencies = ["a"]\n';
  assert.throws(() => rewritePyproject('[project]\nname = "x"\n', v), /dependencies/);
  assert.throws(() => rewritePyproject(`${base}[tool.uv]\nfoo = 1\n`, v), /\[tool\.uv\]/);
  assert.throws(() => rewritePyproject(`${base}[tool.uv.sources]\na = { git = "https://x" }\n`, v), /无法识别的来源/);
  assert.throws(() => rewritePyproject(`${base}[tool.uv.sources]\nb = { path = "../b" }\n`, v), /不在 dependencies/);
  assert.throws(() => rewritePyproject('[project]\ndependencies = ["a>=1"]\n[tool.uv.sources]\na = { path = "../a" }\n', v), /版本约束/);
  assert.throws(() => rewritePyproject('[project]\ndependencies = ["a[x]"]\n', v), /无法识别|extras/);
  assert.throws(() => rewritePyproject('[project]\ndependencies = [\n  "a", # 注释\n]\n', v), /无法识别/);
  assert.throws(() => rewritePyproject('[project]\ndependencies = ["a"]\n[other]\ndependencies = ["b"]\n', v), /多个 dependencies/);
  // 没有任何路径来源时原样保留依赖
  assert.match(rewritePyproject(base, v), /dependencies = \["a"\]/);
});

test('entryPackage 与 stagePluginSources：只暂存清单、入口包与改写后的 pyproject，排除 __pycache__ / .venv', (t) => {
  assert.equal(entryPackage('[plugin]\nentrypoint = "duohelm_sim_echo.main"\n'), 'duohelm_sim_echo');
  assert.throws(() => entryPackage('[plugin]\n'), /entrypoint/);
  assert.throws(() => entryPackage('[plugin]\nentrypoint = "1bad.x"\n'), /不合法/);
  const dest = path.join(tmp(t), 'sim-echo');
  const { sources, version } = stagePluginSources({ repoRoot: REPO, pluginName: 'sim-echo', destDir: dest });
  assert.equal(version, '0.1.0');
  assert.deepEqual(sources.map((s) => s.name).sort(), ['duohelm-proto', 'duohelm-sdk']);
  const files = listTree(dest);
  assert.ok(files.includes('duohelm.toml') && files.includes('pyproject.toml'));
  assert.ok(files.some((f) => f.startsWith('duohelm_sim_echo/') && f.endsWith('.py')));
  assert.ok(!files.some((f) => /__pycache__|\.pyc$|\.venv|uv\.lock/.test(f)), `不应含缓存 / venv / 开发态锁文件: ${files}`);
  assert.throws(() => stagePluginSources({ repoRoot: REPO, pluginName: '../x', destDir: dest + '2' }), /不合法/);
});

test('随包插件与它们的依赖都不含 eltdx，暂存 eltdx 插件会直接失败（只许个人使用，不得随包分发）', (t) => {
  assert.ok(!BUNDLED_PLUGINS.includes('eltdx'), 'eltdx 不得加入 BUNDLED_PLUGINS');
  for (const name of BUNDLED_PLUGINS) {
    for (const file of ['pyproject.toml', 'uv.lock']) {
      const text = fs.readFileSync(path.join(REPO, 'plugins', name, file), 'utf8');
      assert.doesNotMatch(text, /eltdx/i, `plugins/${name}/${file} 依赖了 eltdx`);
    }
  }
  assert.throws(() => stagePluginSources({ repoRoot: REPO, pluginName: 'eltdx', destDir: path.join(tmp(t), 'eltdx') }), /eltdx 只许个人使用/);
});

test('assertLockRelocatable：只允许相对 wheels 来源；PyPI、绝对路径、file:// 一律拒绝', () => {
  const good = 'version = 1\n[[package]]\nname = "x"\nsource = { virtual = "." }\n[[package]]\nname = "grpcio"\nsource = { registry = "../../wheels" }\n';
  assert.doesNotThrow(() => assertLockRelocatable(good, '../../wheels'));
  for (const bad of [
    good + '[[package]]\nsource = { registry = "https://pypi.org/simple" }\n',
    good + '[[package]]\nsource = { registry = "../../other" }\n',
    good.replace('../../wheels', 'D:/build/wheels'),
    good + '# file:///x\n',
    good + '[[package]]\nsource = { editable = "../../sdk/python" }\n',
  ]) assert.throws(() => assertLockRelocatable(bad, '../../wheels'), /不可迁移|绝对路径/);
  // 空锁文件、没有任何 registry 来源（或格式变化导致一条都没匹配到）不得静默放行。
  for (const empty of ['', 'version = 1\n', 'version = 1\n[[package]]\nname = "x"\nsource = { virtual = "." }\n']) {
    assert.throws(() => assertLockRelocatable(empty, '../../wheels'), /没有任何/, JSON.stringify(empty));
  }
  assert.doesNotThrow(() => assertLockRelocatable('[[package]]\nsource={registry="../../wheels"}\n', '../../wheels'));
});

test('rewritePyproject：依赖条目里的 $& 等替换串特殊字符原样保留（不被 String.replace 展开）', () => {
  const text = '[project]\nname = "x"\nversion = "1"\ndependencies = ["a>=1; sys_platform != \'$&$`$\'\'\'\'\'"]\n';
  const out = rewritePyproject(text, () => '1.0.0');
  // 必须整行精确相等：被展开的 $& 会把原匹配文本再插入一份，includes 判断不出来。
  assert.equal(out.split('\n').find((l) => l.startsWith('dependencies')), 'dependencies = ["a>=1; sys_platform != \'$&$`$\'\'\'\'\'"]', out);
});

test('copyTree 拒绝符号链接', (t) => {
  const d = tmp(t);
  fs.mkdirSync(path.join(d, 'a'));
  fs.writeFileSync(path.join(d, 'a', 'f'), 'x');
  try { fs.symlinkSync(path.join(d, 'a', 'f'), path.join(d, 'a', 'l')); } catch { t.diagnostic('无法创建符号链接，跳过'); return; }
  assert.throws(() => copyTree(path.join(d, 'a'), path.join(d, 'b')), /符号链接/);
});

// ---------------------------------------------------------------------------------------------------------------- 构建白名单

test('go build 命令：只构建白名单包，注入版本，清空 GOFLAGS，永不使用 ./...', () => {
  const r = req({ goos: 'windows', product: 'desktop', format: 'nsis' });
  const c = goBuildCommand(r, 'duohelm-desktop.exe', '/repo', '/out/duohelm-desktop.exe');
  assert.equal(c.cmd, 'go');
  assert.deepEqual(c.args, ['build', '-trimpath', '-ldflags', '-s -w -X main.version=1.2.3 -H windowsgui', '-o', '/out/duohelm-desktop.exe', './cmd/duohelm-desktop']);
  assert.equal(c.cwd, path.join('/repo', 'desktop'));
  assert.deepEqual([c.env.GOOS, c.env.GOARCH, c.env.CGO_ENABLED, c.env.GOFLAGS], ['windows', 'amd64', '0', '']);
  const k = goBuildCommand(req(), 'duohelm', '/repo', '/out/duohelm');
  assert.equal(k.args[3], '-s -w -X main.version=1.2.3 -X github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel=stable');
  assert.equal(k.args.at(-1), './kernel/cmd/duohelm');
  assert.equal(k.env.GOOS, 'linux');
  assert.equal(ldflags('1.0.0', { gui: true, goos: 'linux' }), '-s -w -X main.version=1.0.0');
  for (const bad of ['probe', 'probes', 'duohelm-probe.exe', '..', 'constructor', '__proto__', 'duohelm-desktop.exe.exe']) {
    assert.throws(() => goBuildCommand(req(), bad, '/repo', '/o'), /白名单/, bad);
  }
  for (const spec of Object.values(GO_PACKAGES)) {
    assert.doesNotMatch(spec.pkg, /\.\.\.|probes/i);
    assert.doesNotMatch(spec.dir, /probes/i);
  }
});

test('readUvVersion 取 Taskfile 的唯一真源', () => {
  assert.match(UV_VERSION, /^\d+\.\d+\.\d+$/);
  assert.throws(() => readUvVersion('vars:\n  X: 1\n'), /UV_VERSION/);
});

// ---------------------------------------------------------------------------------------------------------------- 暂存布局

test('stageProduct（cli 压缩包，--skip-runtime）：统一布局、渠道标记、版本注入、不含 probes/', (t) => {
  const d = tmp(t);
  const calls = [];
  const r = req();
  const stage = path.join(d, 'stage');
  stageProduct({ req: r, repoRoot: REPO, stageDir: stage, workDir: path.join(d, 'work'), uvBin: fakeUv(d), run: fakeRun(calls), skipRuntime: true, native: true });
  const files = listTree(stage);
  for (const want of ['duohelm', 'uv', '.duohelm-install-channel', 'LICENSE', 'README.txt', 'plugins/sim-echo/duohelm.toml', 'plugins/sim-echo/pyproject.toml']) assert.ok(files.includes(want), `缺 ${want}: ${files}`);
  assert.ok(!files.includes('setup-plugin.cmd'), 'setup-plugin.cmd 只属于网关');
  assert.equal(fs.readFileSync(path.join(stage, '.duohelm-install-channel'), 'utf8'), 'archive\n');
  assert.ok(files.every((f) => !f.split('/').includes('probes')));
  const builds = calls.filter((c) => c.cmd === 'go');
  assert.equal(builds.length, 1);
  assert.ok(builds[0].args.includes('-s -w -X main.version=1.2.3 -X github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel=stable'));
  assert.throws(() => stageProduct({ req: r, repoRoot: REPO, stageDir: stage, workDir: d, uvBin: fakeUv(d), run: fakeRun([]), skipRuntime: true, native: true }), /已存在/);
});

test('stageProduct：desktop 与 gateway 的 NSIS 布局，网关带 setup-plugin.cmd；完整构建要求原生 runner', (t) => {
  const d = tmp(t);
  const desk = req({ product: 'desktop', format: 'nsis', goos: 'windows' });
  const s1 = path.join(d, 's1');
  stageProduct({ req: desk, repoRoot: REPO, stageDir: s1, workDir: path.join(d, 'w1'), uvBin: fakeUv(d), run: fakeRun([]), skipRuntime: true, native: false });
  assert.deepEqual(listTree(s1).filter((f) => !f.includes('/')).sort(), ['.duohelm-install-channel', 'LICENSE', 'README.txt', 'duohelm-desktop.exe', 'duohelm.exe', 'plugins', 'python', 'uv.exe', 'wheels']);
  assert.equal(fs.readFileSync(path.join(s1, '.duohelm-install-channel'), 'utf8'), 'nsis\n');
  const green = req({ product: 'desktop', format: 'archive', goos: 'windows' });
  const sg = path.join(d, 'sg');
  stageProduct({ req: green, repoRoot: REPO, stageDir: sg, workDir: path.join(d, 'wg'), uvBin: fakeUv(d), run: fakeRun([]), skipRuntime: true, native: false });
  assert.deepEqual(listTree(sg), listTree(s1), '绿色版与安装包的内容相同');
  assert.equal(fs.readFileSync(path.join(sg, '.duohelm-install-channel'), 'utf8'), 'archive\n');
  const readme = fs.readFileSync(path.join(sg, 'README.txt'), 'utf8');
  for (const s of ['双击 duohelm-desktop.exe', 'WebView2', 'duohelm.exe shutdown', '%APPDATA%\\duohelm', 'update apply 不会替换', '解压到任意位置', '插件环境会自动重建', '文件夹可以改名或移动', '%APPDATA%\\duohelm\\venvs']) assert.ok(readme.includes(s), `README 缺少 ${s}`);
  assert.ok(!readme.includes('原来的名字'), '插件环境能自动重建，不再要求保持文件夹名（#167）');
  assert.ok(!readme.includes('选择替换策略'), '绿色版不自动替换，不能沿用通用的更新说明');
  const gw = req({ product: 'gateway', format: 'nsis', goos: 'windows' });
  const s2 = path.join(d, 's2');
  stageProduct({ req: gw, repoRoot: REPO, stageDir: s2, workDir: path.join(d, 'w2'), uvBin: fakeUv(d), run: fakeRun([]), skipRuntime: true, native: false });
  assert.ok(listTree(s2).includes('setup-plugin.cmd'));
  assert.throws(() => stageProduct({ req: gw, repoRoot: REPO, stageDir: path.join(d, 's3'), workDir: path.join(d, 'w3'), uvBin: fakeUv(d), run: fakeRun([]), skipRuntime: false, native: false }), /原生 runner/);
  assert.throws(() => stageProduct({ req: gw, repoRoot: REPO, stageDir: path.join(d, 's4'), workDir: path.join(d, 'w4'), uvBin: path.join(d, 'nope'), run: fakeRun([]), skipRuntime: true, native: false }), /uv-bin/);
});

test('stageProduct：go build 失败或没有产出文件时报错', (t) => {
  const d = tmp(t);
  assert.throws(() => stageProduct({ req: req(), repoRoot: REPO, stageDir: path.join(d, 's'), workDir: d, uvBin: fakeUv(d), run: () => ({ status: 2, stdout: '', stderr: 'boom' }), skipRuntime: true, native: true }), /编译 duohelm失败.*boom/s);
  assert.throws(() => stageProduct({ req: req(), repoRoot: REPO, stageDir: path.join(d, 's2'), workDir: d, uvBin: fakeUv(d), run: () => ({ status: 0, stdout: '', stderr: '' }), skipRuntime: true, native: true }), /没有产出/);
});

test('copyPythonRuntime：只取唯一的真实 cpython 目录，跳过小版本别名，数量不符报错', (t) => {
  const d = tmp(t);
  const inst = path.join(d, 'inst');
  const real = 'cpython-3.12.16-linux-x86_64-gnu';
  fs.mkdirSync(path.join(inst, real, 'bin'), { recursive: true });
  fs.writeFileSync(path.join(inst, real, 'bin', 'python3'), 'py');
  fs.mkdirSync(path.join(inst, 'cpython-3.12.15-linux-x86_64-gnu'));
  fs.writeFileSync(path.join(inst, '.lock'), '');
  assert.equal(copyPythonRuntime(inst, path.join(d, 'dest')), real);
  assert.ok(fs.existsSync(path.join(d, 'dest', real, 'bin', 'python3')));
  assert.throws(() => copyPythonRuntime(inst, path.join(d, 'dest2'), '3.11.0'), /恰好有一个/);
  fs.mkdirSync(path.join(inst, 'cpython-3.12.16-macos-aarch64-none'));
  assert.throws(() => copyPythonRuntime(inst, path.join(d, 'dest3')), /恰好有一个/);
});

test('copyPythonRuntime：不随包 share/terminfo（Linux 上有仅大小写不同的条目，归档与更新器解压器按大小写折叠拒绝），其余 share 与同名的非根目录原样保留', (t) => {
  const d = tmp(t);
  const inst = path.join(d, 'inst');
  const real = 'cpython-3.12.16-linux-x86_64-gnu';
  const root = path.join(inst, real);
  const files = {
    'bin/python3': 'py',
    'share/terminfo/2/2621a': 'terminfo',
    'share/terminfo/x/xterm': 'terminfo',
    'share/doc/README': 'doc',
    'lib/python3.12/share/terminfo/keep': 'not-the-root-share-terminfo',
  };
  for (const [rel, content] of Object.entries(files)) {
    fs.mkdirSync(path.dirname(path.join(root, rel)), { recursive: true });
    fs.writeFileSync(path.join(root, rel), content);
  }
  assert.equal(copyPythonRuntime(inst, path.join(d, 'dest')), real);
  const copied = listTree(path.join(d, 'dest', real));
  assert.ok(!copied.some((p) => p === 'share/terminfo' || p.startsWith('share/terminfo/')), `share/terminfo 不应随包: ${JSON.stringify(copied)}`);
  for (const rel of ['bin/python3', 'share/doc/README', 'lib/python3.12/share/terminfo/keep']) assert.ok(copied.includes(rel), `${rel} 应保留`);
});

test('copyTree skipPath：按完整路径整棵略过且不读取该子树；未给出时行为不变', (t) => {
  const d = tmp(t);
  const src = path.join(d, 'src');
  fs.mkdirSync(path.join(src, 'a', 'x'), { recursive: true });
  fs.mkdirSync(path.join(src, 'b', 'x'), { recursive: true });
  fs.writeFileSync(path.join(src, 'a', 'x', 'f'), '1');
  fs.writeFileSync(path.join(src, 'b', 'x', 'f'), '2');
  copyTree(src, path.join(d, 'all'));
  assert.deepEqual(listTree(path.join(d, 'all')).filter((p) => p.endsWith('/f')), ['a/x/f', 'b/x/f']);
  copyTree(src, path.join(d, 'cut'), () => false, { skipPath: (p) => p === path.join(src, 'a', 'x') });
  assert.deepEqual(listTree(path.join(d, 'cut')).filter((p) => p.endsWith('/f')), ['b/x/f']);
});

/**
 * 符号链接夹具。mode='real' 用真实符号链接（Windows 无权限时返回 undefined，调用方带原因跳过，由 POSIX CI 覆盖）；
 * mode='stub' 在任何平台都能跑：链接位置放一个占位普通文件，再用可注入的 fs 把它“伪装”成符号链接（lstat 报符号链接，realpath / stat 跟随到目标）。
 */
function linkFixture(t, d, mode) {
  const inst = path.join(d, 'inst');
  const real = 'cpython-3.12.16-linux-x86_64-gnu';
  const root = path.join(inst, real);
  fs.mkdirSync(path.join(root, 'bin'), { recursive: true });
  fs.mkdirSync(path.join(root, 'lib'));
  fs.writeFileSync(path.join(root, 'bin', 'python3.12'), 'py-binary');
  fs.chmodSync(path.join(root, 'bin', 'python3.12'), 0o755);
  fs.writeFileSync(path.join(root, 'lib', 'libpython3.12.so.1.0'), 'so-binary');
  const links = new Map();
  const follow = (p) => { let cur = path.resolve(p); for (let i = 0; i < 40 && links.has(cur); i++) cur = links.get(cur); return cur; };
  const fsApi = {
    constants: fs.constants,
    readdirSync: (...a) => fs.readdirSync(...a),
    mkdirSync: (...a) => fs.mkdirSync(...a),
    copyFileSync: (s, ...a) => fs.copyFileSync(follow(s), ...a),
    chmodSync: (...a) => fs.chmodSync(...a),
    lstatSync: (p) => (links.has(path.resolve(p)) ? { isSymbolicLink: () => true, isFile: () => false, isDirectory: () => false } : fs.lstatSync(p)),
    statSync: (p) => fs.statSync(follow(p)),
    realpathSync: (p) => fs.realpathSync(follow(p)),
  };
  const addLink = (linkPath, target) => {
    if (mode === 'real') { fs.symlinkSync(target, linkPath); return; }
    fs.writeFileSync(linkPath, 'PLACEHOLDER-not-the-target');
    links.set(path.resolve(linkPath), path.resolve(path.dirname(linkPath), target));
  };
  const rmLink = (linkPath) => { links.delete(path.resolve(linkPath)); fs.unlinkSync(linkPath); };
  try {
    addLink(path.join(root, 'bin', 'python3'), 'python3.12');
    addLink(path.join(root, 'bin', 'python'), 'python3'); // 链的链
    addLink(path.join(root, 'lib', 'libpython3.12.so'), 'libpython3.12.so.1.0');
  } catch (e) {
    t.diagnostic(`无法创建符号链接（${e.code}），跳过`);
    return undefined;
  }
  return { inst, real, root, addLink, rmLink, fsApi: mode === 'real' ? fs : fsApi };
}

for (const mode of ['real', 'stub']) {
  test(`copyPythonRuntime（${mode} 符号链接）：把目录内部的文件符号链接解引用为普通文件（Linux / macOS 的 python-build-standalone 必有这类链接）`, (t) => {
    const d = tmp(t);
    const rt = linkFixture(t, d, mode);
    if (!rt) return;
    assert.equal(copyPythonRuntime(rt.inst, path.join(d, 'dest'), undefined, rt.fsApi), rt.real);
    for (const [rel, content] of [['bin/python3.12', 'py-binary'], ['bin/python3', 'py-binary'], ['bin/python', 'py-binary'], ['lib/libpython3.12.so', 'so-binary']]) {
      const p = path.join(d, 'dest', rt.real, rel);
      assert.ok(fs.lstatSync(p).isFile() && !fs.lstatSync(p).isSymbolicLink(), `${rel} 应是普通文件`);
      assert.equal(fs.readFileSync(p, 'utf8'), content, rel);
    }
    if (process.platform !== 'win32') assert.equal(fs.statSync(path.join(d, 'dest', rt.real, 'bin', 'python3')).mode & 0o111, 0o111, '可执行位应保留');
  });

  test(`copyPythonRuntime（${mode} 符号链接）：越界、悬空、指向目录的符号链接一律拒绝（Fail-Closed）`, (t) => {
    const d = tmp(t);
    const rt = linkFixture(t, d, mode);
    if (!rt) return;
    fs.writeFileSync(path.join(d, 'outside'), 'secret');
    const evil = path.join(rt.root, 'bin', 'evil');
    const cases = {
      越界: path.join(d, 'outside'),
      相对越界: '../../../outside',
      悬空: 'no-such-file',
      指向目录: '../lib',
      指向根目录自身: '..',
    };
    for (const [name, target] of Object.entries(cases)) {
      rt.addLink(evil, target);
      assert.throws(() => copyPythonRuntime(rt.inst, path.join(d, `dest-${name}`), undefined, rt.fsApi), /符号链接/, name);
      rt.rmLink(evil);
    }
  });

  test(`copyTree（${mode} 符号链接）：不带 dereferenceInside 时仍拒绝全部符号链接，即使目标就在树内`, (t) => {
    const d = tmp(t);
    const rt = linkFixture(t, d, mode);
    if (!rt) return;
    assert.throws(() => copyTree(rt.root, path.join(d, 'plain'), () => false, { fs: rt.fsApi }), /拒绝复制符号链接/);
  });

  test(`assertUvBin（${mode} 符号链接）：指向真实文件的符号链接（Homebrew 式安装）被接受，悬空或指向目录的仍拒绝`, (t) => {
    const d = tmp(t);
    const rt = linkFixture(t, d, mode);
    if (!rt) return;
    const real = fakeUv(d);
    const link = path.join(d, 'uv-link');
    rt.addLink(link, real);
    assert.doesNotThrow(() => assertUvBin(link, rt.fsApi));
    rt.addLink(path.join(d, 'dir-link'), path.join(rt.root, 'lib'));
    assert.throws(() => assertUvBin(path.join(d, 'dir-link'), rt.fsApi), /uv-bin/);
    rt.addLink(path.join(d, 'dangling'), path.join(d, 'gone'));
    assert.throws(() => assertUvBin(path.join(d, 'dangling'), rt.fsApi), /uv-bin/);
    assert.throws(() => assertUvBin(path.join(d, 'nope'), rt.fsApi), /uv-bin/);
  });
}

test('stageProduct：--uv-bin 是符号链接时暂存为普通文件而不是链接（真实符号链接，Windows 无权限时跳过）', (t) => {
  const d = tmp(t);
  const real = fakeUv(d);
  const link = path.join(d, 'uv-link');
  try { fs.symlinkSync(real, link); } catch (e) { t.diagnostic(`无法创建符号链接（${e.code}），跳过`); return; }
  const stage = path.join(d, 'stage');
  stageProduct({ req: req(), repoRoot: REPO, stageDir: stage, workDir: path.join(d, 'work'), uvBin: link, run: fakeRun([]), skipRuntime: true, native: true });
  const staged = path.join(stage, 'uv');
  assert.ok(fs.lstatSync(staged).isFile() && !fs.lstatSync(staged).isSymbolicLink());
  assert.equal(fs.readFileSync(staged, 'utf8'), fs.readFileSync(real, 'utf8'));
});

test('文本产物：渠道标记、网关建环境脚本（离线 / 仅受管 Python）、README', () => {
  assert.equal(renderMarker('archive'), 'archive\n');
  const cmd = renderSetupPluginCmd();
  for (const want of ['UV_PYTHON_DOWNLOADS=never', 'UV_PYTHON_PREFERENCE=only-managed', 'UV_NO_CONFIG=1', '--frozen', '--offline', '--no-index', '--find-links']) assert.ok(cmd.includes(want), want);
  assert.match(cmd, /UV_PYTHON_INSTALL_DIR=%ROOT%python/);
  assert.ok(cmd.includes('\r\n') && !/[^\r]\n/.test(cmd), 'CRLF 行尾');
  const readme = renderReadme(req());
  assert.match(readme, /--auto-setup-venv --offline-venv --wheel-dir wheels --python-dir python/);
  assert.match(readme, /\.duohelm-install-channel/);
  assert.match(renderReadme(req({ product: 'gateway', format: 'nsis', goos: 'windows' })), /setup-plugin\.cmd/);
});

test('isExecutablePath：Windows 宿主打包压缩包时用路径规则决定可执行位', () => {
  const w = req({ goos: 'windows' });
  assert.ok(isExecutablePath('duohelm.exe', w) && isExecutablePath('uv.exe', w) && isExecutablePath('python/x/python.exe', w));
  assert.ok(!isExecutablePath('README.txt', w) && !isExecutablePath('wheels/a.whl', w));
  const l = req();
  assert.ok(isExecutablePath('duohelm', l) && isExecutablePath('uv', l) && !isExecutablePath('LICENSE', l));
});

// ---------------------------------------------------------------------------------------------------------------- 签名钩子

test('resolveSignHook：未设置为 null，设置了却不可用（空、相对、.cmd、不存在）一律抛错', (t) => {
  const d = tmp(t);
  const hook = path.join(d, 'sign.mjs');
  fs.writeFileSync(hook, '');
  assert.equal(resolveSignHook({}), null);
  assert.equal(resolveSignHook({ DUOHELM_SIGN_HOOK: hook }), hook);
  for (const bad of ['', '  ', 'sign.mjs', path.join(d, 'missing.exe'), d, path.join(d, 'x.CMD'), path.join(d, 'x.bat')]) {
    assert.throws(() => resolveSignHook({ DUOHELM_SIGN_HOOK: bad }), Error, JSON.stringify(bad));
  }
});

test('signFiles：逐个调用钩子；钩子失败即整体失败；未配置时返回 false 且不执行任何命令', () => {
  const calls = [];
  assert.equal(signFiles({ hook: null, files: ['a'], run: (...a) => calls.push(a) }), false);
  assert.equal(calls.length, 0);
  assert.equal(signFiles({ hook: '/h/sign.exe', files: ['a', 'b'], run: (c, a) => { calls.push([c, a]); return { status: 0 }; } }), true);
  assert.deepEqual(calls, [['/h/sign.exe', ['a']], ['/h/sign.exe', ['b']]]);
  const js = [];
  signFiles({ hook: '/h/sign.mjs', files: ['a'], run: (c, a) => { js.push([c, a]); return { status: 0 }; } });
  assert.deepEqual(js, [[process.execPath, ['/h/sign.mjs', 'a']]]);
  assert.throws(() => signFiles({ hook: '/h/sign.exe', files: ['a', 'b'], run: () => ({ status: 1, stderr: 'no cert' }) }), /签名钩子.*no cert/s);
});

// ---------------------------------------------------------------------------------------------------------------- NSIS

test('versionNum 与 makensis 参数', () => {
  assert.equal(versionNum('1.2.3'), '1.2.3.0');
  assert.equal(versionNum('1.2.3-rc.1'), '1.2.3.0');
  assert.throws(() => versionNum('1.70000.3'), /65535/);
  const r = req({ product: 'gateway', format: 'nsis', goos: 'windows' });
  const args = makensisArgs({ req: r, stageDir: 'D:/s', outFile: 'D:/o/x.exe', nsiFile: 'D:/i.nsi' });
  assert.deepEqual(args.filter((a) => a.startsWith('/D')), ['/DPRODUCT=gateway', '/DVERSION=1.2.3', '/DVERSION_NUM=1.2.3.0', '/DSTAGE=D:/s', '/DOUTFILE=D:/o/x.exe']);
  assert.equal(args.at(-1), 'D:/i.nsi');
  assert.throws(() => makensisArgs({ req: r, stageDir: 'D:/a"b', outFile: 'x', nsiFile: 'y' }), /引号/);
});

test('buildNsis：先签暂存的自有可执行文件，再 makensis，再签安装包；失败路径 Fail-Closed', (t) => {
  const d = tmp(t);
  const r = req({ product: 'desktop', format: 'nsis', goos: 'windows' });
  const order = [];
  const run = (cmd, args) => {
    order.push(cmd === 'makensis' ? 'makensis' : `sign:${path.basename(args.at(-1))}`);
    if (cmd === 'makensis') fs.writeFileSync(args.find((a) => a.startsWith('/DOUTFILE=')).slice(10), 'installer');
    return { status: 0, stdout: '', stderr: '' };
  };
  const out = buildNsis({ req: r, stageDir: path.join(d, 'stage'), outDir: d, makensis: 'makensis', run, signHook: '/h/sign.exe' });
  assert.equal(path.basename(out), r.artifactName);
  assert.deepEqual(order, ['sign:duohelm-desktop.exe', 'sign:duohelm.exe', 'makensis', `sign:${r.artifactName}`]);
  assert.throws(() => buildNsis({ req: r, stageDir: d, outDir: d, makensis: 'makensis', run, signHook: null }), /已存在/);
  const d2 = tmp(t);
  assert.throws(() => buildNsis({ req: r, stageDir: d, outDir: d2, makensis: 'makensis', run: () => ({ status: 1, stderr: 'bad nsi' }), signHook: null }), /makensis 失败.*bad nsi/s);
  assert.throws(() => buildNsis({ req: r, stageDir: d, outDir: d2, makensis: 'makensis', run: () => ({ status: 0 }), signHook: null }), /没有产出/);
  assert.throws(() => buildNsis({ req: req(), stageDir: d, outDir: d2, makensis: 'makensis', run, signHook: null }), /nsis/);
});

/** 极简预处理：按 PRODUCT 求值 !if "${PRODUCT}" == "x" / !else if / !else / !endif，返回该产品生效的脚本行。 */
function nsiLines(product, text) {
  const out = [];
  const stack = []; // { active, taken, parent }
  const live = () => stack.every((s) => s.active);
  for (const raw of text.split(/\r?\n/)) {
    const line = raw.trim();
    let m;
    if ((m = /^!if\s+"\$\{PRODUCT\}"\s*==\s*"(\w+)"$/.exec(line))) { stack.push({ active: m[1] === product, taken: m[1] === product }); continue; }
    if ((m = /^!else\s+if\s+"\$\{PRODUCT\}"\s*==\s*"(\w+)"$/.exec(line))) { const s = stack.at(-1); s.active = !s.taken && m[1] === product; s.taken ||= s.active; continue; }
    if (line === '!else') { const s = stack.at(-1); s.active = !s.taken; s.taken = true; continue; }
    if (line === '!endif') { stack.pop(); continue; }
    if (/^!(if|ifndef|ifdef)\b/.test(line)) { stack.push({ active: true, taken: true }); continue; }
    if (live() && line && !line.startsWith(';')) out.push(line);
  }
  assert.equal(stack.length, 0, '!if / !endif 不配对');
  return out;
}
const NSI = fs.readFileSync(path.join(REPO, 'packaging', 'windows', 'installer.nsi'), 'utf8');

function funcBody(lines, startRe) {
  const i = lines.findIndex((l) => startRe.test(l));
  assert.ok(i >= 0, `找不到 ${startRe}`);
  const end = lines.findIndex((l, j) => j > i && /^(FunctionEnd|SectionEnd)$/.test(l));
  return lines.slice(i, end + 1);
}

test('installer.nsi：安装、卸载两侧都用 64 位注册表视图（P7c 实测坑点）', () => {
  for (const product of ['desktop', 'gateway']) {
    const L = nsiLines(product, NSI);
    for (const re of [/^Function \.onInit$/, /^Function un\.onInit$/, /^Section "Install"$/, /^Section "Uninstall"$/]) {
      const body = funcBody(L, re);
      assert.ok(body.includes('SetRegView 64'), `${product}: ${re} 里缺 SetRegView 64`);
      // 必须出现在任何注册表读写之前
      const first = body.findIndex((l) => /^(ReadReg|WriteReg|DeleteReg)/.test(l));
      assert.ok(first < 0 || body.indexOf('SetRegView 64') < first, `${product}: ${re} 里 SetRegView 在注册表访问之后`);
    }
  }
  assert.doesNotMatch(NSI, /SetRegView 32/);
});

test('installer.nsi：卸载绝不整体删除安装目录，只递归删自有子目录', () => {
  for (const product of ['desktop', 'gateway']) {
    const L = nsiLines(product, NSI);
    const rec = L.filter((l) => /^RMDir\s+\/r\b/i.test(l));
    assert.ok(rec.length >= 3, '至少 plugins / wheels / python 三个自有子目录');
    for (const l of rec) assert.match(l, /^RMDir \/r "\$INSTDIR\\(plugins|wheels|python)"$/, `${product}: 危险的递归删除: ${l}`);
  }
});

test('installer.nsi：File 清单与暂存布局一致，卸载 Delete 覆盖全部根目录文件，注册表写入与删除成对', (t) => {
  for (const [product, extra] of [['desktop', {}], ['gateway', {}]]) {
    const d = tmp(t);
    const r = req({ product, format: 'nsis', goos: 'windows' });
    const stage = path.join(d, 'stage');
    stageProduct({ req: r, repoRoot: REPO, stageDir: stage, workDir: path.join(d, 'w'), uvBin: fakeUv(d), run: fakeRun([]), skipRuntime: true, native: false, ...extra });
    const L = nsiLines(product, NSI);
    const files = L.filter((l) => /^File\b/.test(l)).map((l) => /^File(?:\s+\/r)?\s+"\$\{STAGE\}\\([^"]+)"$/.exec(l)?.[1]);
    assert.ok(files.every(Boolean), `${product}: File 行格式无法识别`);
    for (const f of files) assert.ok(fs.existsSync(path.join(stage, f)), `${product}: File 引用了暂存目录里不存在的 ${f}`);
    // 暂存根目录的每个条目都必须被安装（否则 NSIS 与压缩包布局分叉）。
    const rootEntries = fs.readdirSync(stage).sort();
    assert.deepEqual([...files].sort(), rootEntries, `${product}: 暂存根目录与 File 清单不一致`);
    assert.ok(files.includes('.duohelm-install-channel'), '必须安装渠道标记');
    // 卸载删除全部根目录文件（目录由 RMDir /r 负责）。
    const un = funcBody(L, /^Section "Uninstall"$/);
    for (const f of files.filter((f) => fs.lstatSync(path.join(stage, f)).isFile())) assert.ok(un.includes(`Delete "$INSTDIR\\${f}"`), `${product}: 卸载没有删除 ${f}`);
    // 注册表：写入的键必须在卸载里删除。
    const keys = [...new Set(L.filter((l) => /^WriteReg(Str|DWORD) HKLM "\$\{(UNINST|REGKEY)\}"/.test(l)).map((l) => /\$\{(\w+)\}/.exec(l)[1]))];
    for (const k of keys) assert.ok(un.includes(`DeleteRegKey HKLM "\${${k}}"`), `${product}: 卸载没有删除注册表键 ${k}`);
  }
});

test('installer.nsi：渠道标记内容、静默卸载与 WebView2 提示、网关建环境', () => {
  const desk = nsiLines('desktop', NSI), gw = nsiLines('gateway', NSI);
  assert.ok(desk.some((l) => /WebView2/.test(l) && /^MessageBox/.test(l)), '桌面版必须有 WebView2 检测提示');
  assert.ok(!gw.some((l) => /WebView2/.test(l)), '网关版不依赖 WebView2');
  assert.ok(desk.every((l) => !/setup-plugin\.cmd/.test(l)) && gw.some((l) => /setup-plugin\.cmd/.test(l)));
  assert.ok(desk.some((l) => l.includes('--daemon-arg=--auto-setup-venv') && l.includes('--daemon-arg=--offline-venv') && l.includes('--python-dir=$INSTDIR\\python')), '桌面快捷方式必须带离线建环境参数');
  // 静默模式下的消息框必须带 /SD，否则 /S 安装会卡住等待点击。
  for (const l of [...desk, ...gw].filter((l) => /^MessageBox/.test(l))) assert.match(l, /\/SD\s+\w+$/, `静默模式会阻塞: ${l}`);
  assert.match(NSI, /RequestExecutionLevel admin/);
  assert.match(NSI, /InstallDir "\$PROGRAMFILES64\\/);
  assert.match(NSI, /QuietUninstallString/);
});

// ---------------------------------------------------------------------------------------------------------------- 命令行与端到端（假执行器）

test('parseCli：缺参数、非法版本、非法组合、位置参数与未知选项都被拒绝', () => {
  const ok = ['--product', 'cli', '--format', 'archive', '--version', '1.2.3', '--out', 'out', '--uv-bin', 'uv', '--goos', 'linux', '--goarch', 'amd64'];
  const p = parseCli(ok, { platform: 'win32', arch: 'x64' });
  assert.equal(p.req.artifactName, 'duohelm-1.2.3-linux-amd64.tar.gz');
  assert.equal(p.native, false);
  assert.ok(path.isAbsolute(p.out) && path.isAbsolute(p.uvBin));
  assert.equal(parseCli(ok.slice(0, -4), { platform: 'linux', arch: 'x64' }).native, true, '缺省取宿主平台');
  const without = (flag) => { const i = ok.indexOf(flag); return ok.filter((_, j) => j !== i && j !== i + 1); };
  for (const f of ['--product', '--format', '--version', '--out', '--uv-bin']) assert.throws(() => parseCli(without(f), { platform: 'linux', arch: 'x64' }), /缺少/, f);
  assert.throws(() => parseCli([...without('--version'), '--version', 'dev'], { platform: 'linux', arch: 'x64' }), /SemVer|版本/);
  assert.throws(() => parseCli([...ok, 'extra'], { platform: 'linux', arch: 'x64' }), /位置参数/);
  assert.throws(() => parseCli([...ok, '--nope'], { platform: 'linux', arch: 'x64' }), Error);
  assert.throws(() => parseCli(ok.slice(0, -4), { platform: 'freebsd', arch: 'x64' }), /目标平台/, '宿主不在支持范围且未显式指定目标');
  assert.throws(() => parseCli([...without('--format'), '--format', 'nsis'], { platform: 'linux', arch: 'x64' }), /nsis/);
});

test('main（假执行器）：产出压缩包与 SHA-256，包内有渠道标记且没有 probes；uv 版本不符拒绝', async (t) => {
  const d = tmp(t);
  const calls = [];
  const out = path.join(d, 'out');
  const args = ['--product', 'cli', '--format', 'archive', '--version', '1.2.3', '--out', out, '--uv-bin', fakeUv(d), '--goos', 'linux', '--goarch', 'amd64', '--skip-runtime'];
  const r = await main(args, { run: fakeRun(calls), log: () => {}, repoRoot: REPO });
  const buf = fs.readFileSync(r.artifact);
  assert.equal(r.sha256, crypto.createHash('sha256').update(buf).digest('hex'));
  assert.equal(fs.readFileSync(`${r.artifact}.sha256`, 'utf8'), `${r.sha256}  duohelm-1.2.3-linux-amd64.tar.gz\n`);
  const tar = zlib.gunzipSync(buf).toString('latin1');
  assert.ok(tar.includes('duohelm-1.2.3-linux-amd64/.duohelm-install-channel') && tar.includes('duohelm-1.2.3-linux-amd64/duohelm'));
  assert.ok(!/probes/i.test(tar));
  const build = calls.find((c) => c.cmd === 'go');
  assert.equal(build.opts.env.GOOS, 'linux');
  assert.equal(build.opts.cwd, REPO);
  await assert.rejects(() => main(args, { run: fakeRun([]), log: () => {}, repoRoot: REPO }), /已存在/);

  // 目标平台就是宿主时必须核对随附 uv 的版本。
  const host = { win32: 'windows', linux: 'linux', darwin: 'darwin' }[process.platform];
  const arch = { x64: 'amd64', arm64: 'arm64' }[process.arch];
  if (host && arch && (host !== 'windows' || arch === 'amd64')) {
    const native = ['--product', 'cli', '--format', 'archive', '--version', '1.2.4', '--out', path.join(d, 'out2'), '--uv-bin', fakeUv(d), '--skip-runtime'];
    await assert.rejects(() => main(native, { run: fakeRun([], { uvVersion: '0.0.1' }), log: () => {}, repoRoot: REPO }), /UV_VERSION/);
    await main(native, { run: fakeRun([]), log: () => {}, repoRoot: REPO });
  }
});

// ---------------------------------------------------------------------------------------------------------------- verify-nsis.sh

test('verify-nsis.sh：语法正确，参数不合法时以 2 退出（不会因为缺参数而“空跑通过”），且覆盖安装脚本里的全部根文件', (t) => {
  const script = path.join(REPO, 'packaging', 'windows', 'verify-nsis.sh');
  const probe = spawnSync('bash', ['-n', script], { encoding: 'utf8' });
  if (probe.error) { t.skip(`没有 bash: ${probe.error.code}`); return; }
  assert.equal(probe.status, 0, probe.stderr);
  const d = tmp(t);
  const setup = path.join(d, 'setup.exe');
  fs.writeFileSync(setup, '');
  for (const args of [[], ['bad', setup, path.join(d, 'i'), '1.0.0'], ['desktop', path.join(d, 'none.exe'), path.join(d, 'i'), '1.0.0'], ['desktop', setup, path.join(d, 'i'), 'dev'], ['desktop', setup, path.join(d, 'i'), '1.0.0 '], ['desktop', setup, path.join(d, 'i'), '1.0.0+x'],
    // Windows 上 MSYS 的 argv 传递会吞掉结尾换行，构造不出这个用例（脚本对换行的显式拒绝由 POSIX 上的该用例覆盖）。
    ...(process.platform === 'win32' ? [] : [['desktop', setup, path.join(d, 'i'), '1.0.0\n']])]) {
    const r = spawnSync('bash', [script, ...args], { encoding: 'utf8', env: isolatedEnv() });
    assert.equal(r.status, 2, `参数 ${JSON.stringify(args)} 应以 2 退出: ${r.stdout}${r.stderr}`);
  }
  // 非空安装目录拒绝（避免在别人的目录上做卸载验证）。
  fs.mkdirSync(path.join(d, 'busy'));
  fs.writeFileSync(path.join(d, 'busy', 'x'), 'x');
  assert.equal(spawnSync('bash', [script, 'desktop', setup, path.join(d, 'busy'), '1.0.0'], { encoding: 'utf8', env: isolatedEnv() }).status, 2);
  // 安装目录含空白或引号一律拒绝：Git Bash 会给这类参数自动补引号，NSIS 的 /D= 与 _?= 遇到引号会静默忽略，
  // 安装包就会装进宿主机默认的 Program Files 目录。
  for (const bad of ['with space', 'tab\there', 'quo"te']) {
    if (process.platform === 'win32' && bad.includes('"')) continue; // Windows 文件名不能含双引号，脚本里仍显式拒绝
    const r = spawnSync('bash', [script, 'desktop', setup, path.join(d, bad), '1.0.0'], { encoding: 'utf8', env: isolatedEnv() });
    assert.equal(r.status, 2, `安装目录 ${JSON.stringify(bad)} 应以 2 退出: ${r.stdout}${r.stderr}`);
    assert.match(r.stderr, /空白或引号/);
  }
  // 脚本检查的文件名必须覆盖安装脚本里每个 File 的根文件（防止两处清单漂移）。
  const sh = fs.readFileSync(script, 'utf8');
  for (const product of ['desktop', 'gateway']) {
    const roots = nsiLines(product, NSI).filter((l) => /^File\s+"/.test(l)).map((l) => /\\([^\\"]+)"$/.exec(l)[1]);
    for (const f of roots) assert.ok(sh.includes(f), `verify-nsis.sh 没有检查 ${f}`);
  }
});

test('verify-zip.sh：语法正确，参数不合法或解压工具缺失时以 2 退出，坏压缩包以 1 退出，且检查桌面绿色版的两个可执行文件', (t) => {
  const script = path.join(REPO, 'packaging', 'windows', 'verify-zip.sh');
  const probe = spawnSync('bash', ['-n', script], { encoding: 'utf8' });
  if (probe.error) { t.skip(`没有 bash: ${probe.error.code}`); return; }
  assert.equal(probe.status, 0, probe.stderr);
  const d = tmp(t);
  const zip = path.join(d, 'bad.zip');
  fs.writeFileSync(zip, 'not a zip');
  fs.mkdirSync(path.join(d, 'busy'));
  const run = (args, { SYSTEMROOT } = {}) => {
    const env = isolatedEnv();
    if (SYSTEMROOT) {
      for (const k of Object.keys(env)) if (k.toUpperCase() === 'SYSTEMROOT') delete env[k];
      env.SYSTEMROOT = SYSTEMROOT;
    }
    return spawnSync('bash', [script, ...args], { encoding: 'utf8', env });
  };
  for (const args of [[], [zip, path.join(d, 'i')], [path.join(d, 'none.zip'), path.join(d, 'i'), '1.0.0'], [zip, path.join(d, 'i'), 'dev'], [zip, path.join(d, 'i'), '1.0.0+x'], [zip, path.join(d, 'busy'), '1.0.0']]) {
    const r = run(args);
    assert.equal(r.status, 2, `参数 ${JSON.stringify(args)} 应以 2 退出: ${r.stdout}${r.stderr}`);
  }
  // 解压用 Windows 自带的 System32/tar.exe：SYSTEMROOT 指向空目录即“工具缺失”，不能与“压缩包损坏”混为一谈（#169）。
  const missing = run([zip, path.join(d, 'm'), '1.0.0'], { SYSTEMROOT: path.join(d, 'busy') });
  assert.equal(missing.status, 2, missing.stdout + missing.stderr);
  assert.match(missing.stderr, /解压工具缺失/);
  if (process.platform === 'win32') {
    const bad = run([zip, path.join(d, 'i'), '1.0.0']);
    assert.equal(bad.status, 1, bad.stdout + bad.stderr);
    assert.match(bad.stderr, /解压失败/);
    assert.ok(!bad.stdout.includes('PASS'));
  }
  const sh = fs.readFileSync(script, 'utf8');
  for (const exe of req({ product: 'desktop', format: 'archive', goos: 'windows' }).binaries) assert.ok(/for exe in ([^;]+);/.exec(sh)[1].split(' ').includes(exe), `没有检查 ${exe} 的 --version`);
});
