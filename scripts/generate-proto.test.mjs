import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import {
  checkGitattributes,
  defaultRun,
  declaresService,
  discoverProtos,
  connectPackageName,
  expectedOutputs,
  generateProto,
  isDirectRun,
  parseUvVersion,
  readExactPin,
  renderGenPyproject,
  scaffoldPython,
} from './generate-proto.mjs';
import { isolatedEnv } from './test-support.mjs';

// 全部用例离线运行：buf 与 uv 由注入的运行器替代，只有 git check-attr 与 git init 真实执行（在隔离环境里）。
const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const SCRIPT = path.join(ROOT, 'scripts', 'generate-proto.mjs');
const PROTOS = ['duohelm/echo/v1/echo.proto', 'duohelm/plugin/v1/lifecycle.proto'];
const PYPROJECT = ['[project]', 'dependencies = [', '  "grpcio==1.86.0",', '  "protobuf==7.36.2",', ']', ''].join('\n');

/** 真实的 git，但环境隔离；其余命令返回 undefined 交给调用者处理。 */
function realGit(command, args, options) {
  if (command !== 'git') return undefined;
  return defaultRun(command, args, { ...options, env: isolatedEnv() });
}

const WITH_SERVICE = 'syntax = "proto3";\nservice Demo {\n}\n';

function makeRepo(t, { gitattributes = fs.readFileSync(path.join(ROOT, '.gitattributes'), 'utf8'), protos = PROTOS, pyproject = PYPROJECT, content = {} } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-genproto-test-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const init = spawnSync('git', ['init', '-q'], { cwd: dir, encoding: 'utf8', env: isolatedEnv() });
  assert.equal(init.status, 0, init.stderr);
  if (gitattributes !== null) fs.writeFileSync(path.join(dir, '.gitattributes'), gitattributes);
  for (const proto of protos) {
    const abs = path.join(dir, 'proto', proto);
    fs.mkdirSync(path.dirname(abs), { recursive: true });
    fs.writeFileSync(abs, content[proto] ?? WITH_SERVICE);
  }
  if (pyproject !== null) {
    fs.mkdirSync(path.join(dir, 'sdk', 'python'), { recursive: true });
    fs.writeFileSync(path.join(dir, 'sdk', 'python', 'pyproject.toml'), pyproject);
  }
  return dir;
}

/**
 * 假的 buf / uv：记录调用顺序，并按真实工具的产出写文件。
 * overrides 里的函数返回 undefined 表示按默认行为处理。
 */
function makeRunner(dir, overrides = {}) {
  const calls = [];
  const ok = (stdout = '') => ({ status: 0, stdout, stderr: '', error: undefined });
  const run = (command, args, options) => {
    calls.push({ command, args, cwd: options?.cwd });
    const git = realGit(command, args, options);
    if (git) return git;
    const key = command === 'uv' ? (args[0] === '--version' ? 'uv-version' : 'protoc') : 'buf';
    const custom = overrides[key]?.(args);
    if (custom) return custom;
    if (key === 'uv-version') return ok('uv 0.13.9 (abcdef 2026-12-01)\n');
    const outputs = expectedOutputs(discoverProtos(dir), (p) => declaresService(fs.readFileSync(path.join(dir, 'proto', p), 'utf8')));
    const wanted = key === 'buf' ? outputs.filter((f) => f.startsWith('gen/go/')) : outputs.filter((f) => /_pb2(_grpc)?\.pyi?$/.test(f));
    for (const rel of wanted) {
      fs.mkdirSync(path.dirname(path.join(dir, rel)), { recursive: true });
      fs.writeFileSync(path.join(dir, rel), `// ${key}\n`);
    }
    return ok();
  };
  return { run, calls };
}

const fail = (stderr = 'boom', status = 1) => ({ status, stdout: '', stderr, error: undefined });

// ---- 纯函数 ----

test('discoverProtos lists nested .proto files sorted, and expectedOutputs names every generated file', (t) => {
  const dir = makeRepo(t);
  assert.deepEqual(discoverProtos(dir), PROTOS);
  assert.deepEqual(expectedOutputs(PROTOS), [
    'gen/go/duohelm/echo/v1/echo.pb.go',
    'gen/go/duohelm/echo/v1/echo_grpc.pb.go',
    'gen/go/duohelm/echo/v1/echov1connect/echo.connect.go',
    'gen/go/duohelm/plugin/v1/lifecycle.pb.go',
    'gen/go/duohelm/plugin/v1/lifecycle_grpc.pb.go',
    'gen/go/duohelm/plugin/v1/pluginv1connect/lifecycle.connect.go',
    'gen/python/duohelm/__init__.py',
    'gen/python/duohelm/echo/__init__.py',
    'gen/python/duohelm/echo/v1/__init__.py',
    'gen/python/duohelm/echo/v1/echo_pb2.py',
    'gen/python/duohelm/echo/v1/echo_pb2.pyi',
    'gen/python/duohelm/echo/v1/echo_pb2_grpc.py',
    'gen/python/duohelm/plugin/__init__.py',
    'gen/python/duohelm/plugin/v1/__init__.py',
    'gen/python/duohelm/plugin/v1/lifecycle_pb2.py',
    'gen/python/duohelm/plugin/v1/lifecycle_pb2.pyi',
    'gen/python/duohelm/plugin/v1/lifecycle_pb2_grpc.py',
    'gen/python/duohelm/py.typed',
    'gen/python/pyproject.toml',
  ]);
});

test('readExactPin reads only exact pins and fails closed on anything else', () => {
  assert.equal(readExactPin('x = ["grpcio==1.86.0"]', 'grpcio'), '1.86.0');
  assert.equal(readExactPin("x = ['grpcio[extra]==1.86.0']\r\n", 'grpcio'), '1.86.0');
  // grpcio-tools 不是 grpcio
  assert.throws(() => readExactPin('x = ["grpcio-tools==1.86.0"]', 'grpcio'), /找不到 grpcio==/);
  assert.equal(readExactPin('x = ["grpcio-tools==1.86.0"]', 'grpcio-tools'), '1.86.0');
  // 范围、缺失、整行注释里的固定版本都不算
  assert.throws(() => readExactPin('x = ["grpcio>=1.86.0"]', 'grpcio'), /找不到/);
  assert.throws(() => readExactPin('x = []', 'grpcio'), /找不到/);
  assert.throws(() => readExactPin('x = [\n  # "grpcio==1.86.0",\n]', 'grpcio'), /找不到/);
  assert.throws(() => readExactPin('x = ["grpcio==1.86.0", "grpcio==1.85.0"]', 'grpcio'), /多个不同的固定版本：1\.86\.0, 1\.85\.0/);
  assert.equal(readExactPin('x = ["grpcio==1.86.0", "grpcio==1.86.0"]', 'grpcio'), '1.86.0');
});

test('renderGenPyproject names the package duohelm-proto and takes lower bounds from the SDK pins', () => {
  const text = renderGenPyproject({ grpcio: '1.86.0', protobuf: '7.36.2' });
  assert.match(text, /^name = "duohelm-proto"$/m);
  assert.match(text, /^dependencies = \["grpcio>=1\.86\.0", "protobuf>=7\.36\.2"\]$/m);
  assert.match(text, /^requires = \["hatchling==\d+\.\d+\.\d+"\]$/m);
  assert.match(text, /^packages = \["duohelm"\]$/m);
  assert.ok(!text.includes('\r'));
});

test('scaffoldPython writes pyproject, py.typed and an __init__.py per package level, all LF', (t) => {
  const dir = makeRepo(t);
  scaffoldPython(dir, PROTOS, { grpcio: '1.86.0', protobuf: '7.36.2' });
  const base = path.join(dir, 'gen', 'python');
  for (const rel of ['pyproject.toml', 'duohelm/__init__.py', 'duohelm/echo/__init__.py', 'duohelm/echo/v1/__init__.py', 'duohelm/plugin/v1/__init__.py', 'duohelm/py.typed']) {
    assert.ok(fs.existsSync(path.join(base, rel)), `${rel} 缺失`);
  }
  assert.equal(fs.readFileSync(path.join(base, 'duohelm/py.typed'), 'utf8'), '');
  for (const rel of ['pyproject.toml', 'duohelm/__init__.py']) {
    assert.ok(!fs.readFileSync(path.join(base, rel), 'utf8').includes('\r'), `${rel} 含 CR`);
  }
});

test('parseUvVersion accepts only the "uv X.Y.Z" form', () => {
  assert.equal(parseUvVersion('uv 0.13.9 (abc 2026-12-01)\n'), '0.13.9');
  assert.equal(parseUvVersion('uv 0.13.9\r\n'), '0.13.9');
  for (const bad of ['', 'uv', 'uv 0.13', 'uv 0.13.9rc1', 'pip 0.13.9', 'xuv 0.13.9', 'uv 0.13.9.1']) {
    assert.equal(parseUvVersion(bad), null, bad);
  }
});

test('isDirectRun ignores case only on Windows', () => {
  const url = 'file:///C:/Repo/scripts/generate-proto.mjs';
  assert.equal(isDirectRun('c:\\repo\\scripts\\generate-proto.mjs', url, 'win32'), process.platform === 'win32');
  assert.equal(isDirectRun(undefined, url, 'win32'), false);
  const here = fileURLToPath(import.meta.url);
  assert.equal(isDirectRun(here, import.meta.url, 'linux'), true);
  assert.equal(isDirectRun(here.toUpperCase(), import.meta.url, 'linux'), here.toUpperCase() === here);
});

// ---- .gitattributes 经真实 git check-attr 核对 ----

test('checkGitattributes accepts the repository .gitattributes and reports every uncovered file otherwise', (t) => {
  const ok = makeRepo(t);
  assert.deepEqual(checkGitattributes(ok, PROTOS, realGit), []);

  const noRules = makeRepo(t, { gitattributes: '* text=auto\n' });
  const errors = checkGitattributes(noRules, PROTOS, realGit);
  const files = expectedOutputs(PROTOS);
  assert.equal(errors.length, files.length * 2, errors.join('\n'));
  assert.ok(errors.some((e) => e.includes('gen/python/duohelm/echo/v1/echo_pb2.pyi') && e.includes('linguist-generated')));

  const noGitattributes = makeRepo(t, { gitattributes: null });
  assert.ok(checkGitattributes(noGitattributes, PROTOS, realGit).length > 0);
});

test('checkGitattributes follows real git semantics for unset, negated and comment-only rules', (t) => {
  // 只覆盖 gen/go：Python 生成物未标记
  const goOnly = makeRepo(t, { gitattributes: 'gen/go/** text eol=lf linguist-generated=true\n' });
  const errors = checkGitattributes(goOnly, PROTOS, realGit);
  assert.ok(errors.length > 0);
  assert.ok(errors.every((e) => e.includes('gen/python/')), errors.join('\n'));

  // 取消属性（-linguist-generated）不是“已标记”；eol=crlf 也不是 lf；行尾注释不是规则
  for (const rules of [
    'gen/** text eol=lf -linguist-generated\n',
    'gen/** text eol=crlf linguist-generated=true\n',
    'gen/** text eol=lf linguist-generated=false\n',
    '# gen/** text eol=lf linguist-generated=true\n',
    'gen/** text eol=lf linguist-generated=true\ngen/python/** -linguist-generated\n',
  ]) {
    const dir = makeRepo(t, { gitattributes: rules });
    assert.ok(checkGitattributes(dir, PROTOS, realGit).length > 0, rules);
  }

  // 同一文件上后面的规则覆盖前面的：最终 eol=lf 才算数
  const overridden = makeRepo(t, { gitattributes: 'gen/** text eol=lf linguist-generated=true\ngen/go/** eol=crlf\n' });
  assert.ok(checkGitattributes(overridden, PROTOS, realGit).some((e) => e.includes('gen/go/') && e.includes('eol=lf')));
});

test('checkGitattributes treats a failing or silent git as failure, not as covered', () => {
  assert.match(checkGitattributes('.', PROTOS, () => fail('fatal: not a git repository', 128))[0], /git check-attr失败/);
  assert.match(checkGitattributes('.', PROTOS, () => ({ status: null, stdout: '', stderr: '', error: new Error('spawn git ENOENT') }))[0], /spawn git ENOENT/);
  // 退出 0 但没有任何输出：每个文件都按“未读到”报错
  const silent = checkGitattributes('.', PROTOS, () => ({ status: 0, stdout: '', stderr: '', error: undefined }));
  assert.equal(silent.length, expectedOutputs(PROTOS).length * 2);
  assert.ok(silent.every((e) => e.includes('未读到')));
});

// ---- generateProto 流程 ----

const BUF = ['go', 'run', 'example.com/buf@v1'];

test('generateProto runs git check-attr, uv --version, buf generate, then grpc_tools.protoc, and leaves every expected file', (t) => {
  const dir = makeRepo(t);
  fs.mkdirSync(path.join(dir, 'gen', 'go', 'stale'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'gen', 'go', 'stale', 'old.pb.go'), 'stale\n');
  const { run, calls } = makeRunner(dir);

  assert.deepEqual(generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13.9', run }), []);

  assert.deepEqual(
    calls.map((c) => [c.command, c.args[0]]),
    [['git', 'check-attr'], ['uv', '--version'], ['go', 'run'], ['uv', 'run']]
  );
  const buf = calls[2];
  assert.deepEqual(buf.args, ['run', 'example.com/buf@v1', 'generate', 'proto', '--template', 'proto/buf.gen.yaml']);
  assert.equal(buf.cwd, dir);
  const protoc = calls[3];
  assert.deepEqual(protoc.args.slice(0, 8), ['run', '--frozen', '--directory', 'sdk/python', 'python', '-m', 'grpc_tools.protoc', `-I${path.join(dir, 'proto')}`]);
  assert.ok(protoc.args.includes(`--python_out=${path.join(dir, 'gen', 'python')}`));
  assert.ok(protoc.args.includes(`--pyi_out=${path.join(dir, 'gen', 'python')}`));
  assert.ok(protoc.args.includes(`--grpc_python_out=${path.join(dir, 'gen', 'python')}`));
  assert.deepEqual(protoc.args.slice(-2), PROTOS);

  for (const rel of expectedOutputs(PROTOS)) assert.ok(fs.existsSync(path.join(dir, rel)), `${rel} 缺失`);
  assert.ok(!fs.existsSync(path.join(dir, 'gen', 'go', 'stale')), 'gen/ 必须先整体清空，陈旧文件不得残留');
  // gen/python 的构建元数据必须在 protoc 之前就绪：此时调用 uv 才能解析本地路径依赖
  const scaffoldedBeforeProtoc = makeRunner(dir, {
    protoc: () => {
      assert.ok(fs.existsSync(path.join(dir, 'gen', 'python', 'pyproject.toml')), 'protoc 运行时 gen/python/pyproject.toml 必须已存在');
      return undefined;
    },
  });
  assert.deepEqual(generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13.9', run: scaffoldedBeforeProtoc.run }), []);
});

test('generateProto fails before touching gen/ when uv is missing, broken or the wrong version', (t) => {
  for (const [name, result, pattern] of [
    ['wrong version', { status: 0, stdout: 'uv 0.13.8 (x)\n', stderr: '', error: undefined }, /uv 版本不符：Taskfile\.yml 固定 0\.13\.9，本机为 0\.13\.8/],
    ['unparsable output', { status: 0, stdout: 'hello\n', stderr: '', error: undefined }, /本机为 hello/],
    ['non-zero exit', fail('bad'), /uv --version失败：退出码 1/],
    ['not installed', { status: null, stdout: '', stderr: '', error: new Error('spawn uv ENOENT') }, /spawn uv ENOENT/],
  ]) {
    const dir = makeRepo(t);
    fs.mkdirSync(path.join(dir, 'gen'), { recursive: true });
    fs.writeFileSync(path.join(dir, 'gen', 'keep.txt'), 'keep\n');
    const { run, calls } = makeRunner(dir, { 'uv-version': () => result });
    const errors = generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13.9', run });
    assert.equal(errors.length, 1, `${name}: ${errors.join('\n')}`);
    assert.match(errors[0], pattern, name);
    assert.deepEqual(calls.map((c) => c.command), ['git', 'uv'], `${name}: 不得继续调用 buf / protoc`);
    assert.ok(fs.existsSync(path.join(dir, 'gen', 'keep.txt')), `${name}: 失败时不得清空 gen/`);
  }
});

test('generateProto stops at the first failing step and reports it', (t) => {
  const bufDir = makeRepo(t);
  const bufRunner = makeRunner(bufDir, { buf: () => fail('buf: bad proto') });
  const bufErrors = generateProto({ repoRoot: bufDir, bufCommand: BUF, uvVersion: '0.13.9', run: bufRunner.run });
  assert.equal(bufErrors.length, 1);
  assert.match(bufErrors[0], /buf generate失败：退出码 1\nbuf: bad proto/);
  assert.ok(!bufRunner.calls.some((c) => c.args[0] === 'run' && c.command === 'uv'), 'buf 失败后不得运行 protoc');

  const protocDir = makeRepo(t);
  const protocRunner = makeRunner(protocDir, { protoc: () => fail('protoc: syntax error', 2) });
  const protocErrors = generateProto({ repoRoot: protocDir, bufCommand: BUF, uvVersion: '0.13.9', run: protocRunner.run });
  assert.equal(protocErrors.length, 1);
  assert.match(protocErrors[0], /grpc_tools\.protoc失败：退出码 2\nprotoc: syntax error/);

  const spawnDir = makeRepo(t);
  const spawnRunner = makeRunner(spawnDir, { buf: () => ({ status: null, stdout: '', stderr: '', error: new Error('spawn go ENOENT') }) });
  assert.match(generateProto({ repoRoot: spawnDir, bufCommand: BUF, uvVersion: '0.13.9', run: spawnRunner.run })[0], /spawn go ENOENT/);
});

test('generateProto fails when a generator silently produces fewer files than expected', (t) => {
  const dir = makeRepo(t);
  const base = makeRunner(dir);
  const run = (command, args, options) => {
    const result = base.run(command, args, options);
    if (command === 'uv' && args[0] === 'run') fs.rmSync(path.join(dir, 'gen', 'python', 'duohelm', 'echo', 'v1', 'echo_pb2.pyi'));
    return result;
  };
  const errors = generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13.9', run });
  assert.equal(errors.length, 1);
  assert.match(errors[0], /生成后缺少预期文件：gen\/python\/duohelm\/echo\/v1\/echo_pb2\.pyi$/);
});

test('generateProto rejects bad inputs before running anything', (t) => {
  const never = () => assert.fail('不应调用任何外部命令');
  const dir = makeRepo(t);
  assert.deepEqual(generateProto({ repoRoot: dir, bufCommand: [], uvVersion: '0.13.9', run: never }), ['缺少 buf 命令']);
  assert.match(generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: undefined, run: never })[0], /--uv-version 必须形如 0\.13\.9/);
  assert.match(generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: 'v0.13.9', run: never })[0], /--uv-version 必须形如/);
  assert.match(generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13', run: never })[0], /--uv-version 必须形如/);

  const noProtos = makeRepo(t, { protos: [] });
  fs.mkdirSync(path.join(noProtos, 'proto'), { recursive: true });
  assert.match(generateProto({ repoRoot: noProtos, bufCommand: BUF, uvVersion: '0.13.9', run: never })[0], /proto\/ 下没有 \.proto 文件/);

  const noPyproject = makeRepo(t, { pyproject: null });
  assert.match(generateProto({ repoRoot: noPyproject, bufCommand: BUF, uvVersion: '0.13.9', run: never })[0], /读取生成输入失败/);

  const ranged = makeRepo(t, { pyproject: PYPROJECT.replace('grpcio==1.86.0', 'grpcio>=1.86.0') });
  assert.match(generateProto({ repoRoot: ranged, bufCommand: BUF, uvVersion: '0.13.9', run: never })[0], /找不到 grpcio==<版本> 的精确固定/);
});

test('generateProto refuses to generate when .gitattributes does not cover the outputs, without wiping gen/', (t) => {
  const dir = makeRepo(t, { gitattributes: '* text=auto\n' });
  fs.mkdirSync(path.join(dir, 'gen'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'gen', 'keep.txt'), 'keep\n');
  const { run, calls } = makeRunner(dir);
  const errors = generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13.9', run });
  assert.ok(errors.length > 0);
  assert.ok(errors.every((e) => e.startsWith('.gitattributes 未把')));
  assert.deepEqual(calls.map((c) => c.command), ['git']);
  assert.ok(fs.existsSync(path.join(dir, 'gen', 'keep.txt')));
});

// ---- 命令行入口 ----

function cli(args) {
  return spawnSync(process.execPath, [SCRIPT, ...args], { encoding: 'utf8', env: isolatedEnv(), timeout: 60_000 });
}

test('CLI exits 2 on usage errors and 1 on generation errors, without spawning buf or uv', (t) => {
  for (const args of [[], ['--uv-version', '0.13.9'], ['--', 'buf'], ['--bogus', '--', 'buf'], ['--uv-version', '--', 'buf']]) {
    const r = cli(args);
    assert.equal(r.status, 2, `${args.join(' ')}: ${r.stderr}`);
    assert.match(r.stderr, /用法：node scripts\/generate-proto\.mjs/);
  }
  const empty = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-genproto-cli-'));
  t.after(() => fs.rmSync(empty, { recursive: true, force: true }));
  fs.mkdirSync(path.join(empty, 'proto'));
  const r = cli(['--uv-version', '0.13.9', '--repo-root', empty, '--', process.execPath, '-e', '0']);
  assert.equal(r.status, 1, r.stderr);
  assert.match(r.stderr, /generate-proto: proto\/ 下没有 \.proto 文件/);
});

test('readExactPin ignores pins inside trailing comments but keeps # inside strings', () => {
  // 行尾注释里带引号的旧版本不能算第二个固定版本，也不能让“只剩注释里的固定版本”的文件被当成有固定版本。
  assert.equal(readExactPin('x = [\n  "grpcio==1.86.0", # 旧版 "grpcio==1.85.0"\n]', 'grpcio'), '1.86.0');
  assert.throws(() => readExactPin('x = [\n  "grpcio>=1.86.0", # 旧版 "grpcio==1.85.0"\n]', 'grpcio'), /找不到 grpcio==/);
  assert.throws(() => readExactPin("x = [\n  'grpcio>=1.86.0', # 'grpcio==1.85.0'\n]", 'grpcio'), /找不到 grpcio==/);
  // 字符串内的 # 不是注释
  assert.equal(readExactPin('x = ["grpcio==1.86.0", "a#b"] # tail', 'grpcio'), '1.86.0');
});

test('connectPackageName follows the managed-mode Go package name (parent directory + version directory)', () => {
  assert.equal(connectPackageName('duohelm/echo/v1'), 'echov1connect');
  assert.equal(connectPackageName('duohelm/kernel/v1'), 'kernelv1connect');
  assert.equal(connectPackageName('duohelm/plugin/v1beta1'), 'pluginv1beta1connect');
  assert.equal(connectPackageName('duohelm/plugin/v2alpha1'), 'pluginv2alpha1connect');
  // 最后一段不是版本目录：只用最后一段；顶层目录没有父目录也不报错
  assert.equal(connectPackageName('duohelm/tools'), 'toolsconnect');
  assert.equal(connectPackageName('v1'), 'v1connect');
  // 目录名里的非标识符字符与 buf managed 模式一样折成下划线
  assert.equal(connectPackageName('duohelm/my-svc/v1'), 'my_svcv1connect');
});

test('expectedOutputs expects one *.connect.go per proto that declares a service, and none otherwise', () => {
  const outputs = expectedOutputs(['duohelm/kernel/v1/kernel.proto', 'duohelm/m/v1/m.proto'], (p) => p.includes('kernel'));
  assert.ok(outputs.includes('gen/go/duohelm/kernel/v1/kernelv1connect/kernel.connect.go'));
  assert.ok(!outputs.some((f) => f.includes('/mv1connect/')));
  // Connect 生成物只有 Go 侧：Python 没有对应产物
  assert.ok(!outputs.some((f) => f.startsWith('gen/python/') && f.includes('connect')));
});

test('declaresService and expectedOutputs only expect gRPC files for protos that declare a service', (t) => {
  assert.equal(declaresService(WITH_SERVICE), true);
  assert.equal(declaresService('syntax = "proto3";\nmessage M {}\n'), false);
  assert.equal(declaresService('// service Foo {\nmessage M {}\n'), false);
  assert.equal(declaresService('/* service Foo {\n} */\nmessage M {}\n'), false);
  assert.equal(declaresService('  service   Foo   {'), true);
  // `{` 另起一行同样是 service 声明；漏判会让缺失的 *_grpc 产物不再被发现（fail-open）。
  assert.equal(declaresService('service Foo\n{\n}\n'), true);
  assert.equal(declaresService('service Foo // 说明\n  {\n}\n'), true);
  assert.equal(declaresService('message M {}\nservice\n  Foo\n{\n}\n'), true);
  assert.equal(declaresService('message M { string service = 1; }\n'), false);

  const outputs = expectedOutputs(['duohelm/m/v1/m.proto'], () => false);
  assert.ok(outputs.includes('gen/go/duohelm/m/v1/m.pb.go'));
  assert.ok(outputs.includes('gen/python/duohelm/m/v1/m_pb2.py'));
  assert.ok(outputs.includes('gen/python/duohelm/m/v1/m_pb2.pyi'));
  assert.ok(!outputs.some((f) => f.includes('_grpc')), 'no gRPC output for a message-only proto');
  assert.ok(!outputs.some((f) => f.includes('connect')), 'no Connect output for a message-only proto');

  // 整条流程：message-only 的 proto 不会因为缺 *_grpc 产物而失败；声明了 service 的仍然要有。
  const protos = ['duohelm/echo/v1/echo.proto', 'duohelm/m/v1/m.proto'];
  const dir = makeRepo(t, { protos, content: { 'duohelm/m/v1/m.proto': 'syntax = "proto3";\nmessage M {}\n' } });
  assert.deepEqual(generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13.9', run: makeRunner(dir).run }), []);
  assert.ok(fs.existsSync(path.join(dir, 'gen/python/duohelm/echo/v1/echo_pb2_grpc.py')));
  assert.ok(!fs.existsSync(path.join(dir, 'gen/python/duohelm/m/v1/m_pb2_grpc.py')));

  const base = makeRunner(dir);
  const run = (command, args, options) => {
    const result = base.run(command, args, options);
    if (command === 'uv' && args[0] === 'run') fs.rmSync(path.join(dir, 'gen', 'python', 'duohelm', 'echo', 'v1', 'echo_pb2_grpc.py'));
    return result;
  };
  const errors = generateProto({ repoRoot: dir, bufCommand: BUF, uvVersion: '0.13.9', run });
  assert.equal(errors.length, 1);
  assert.match(errors[0], /生成后缺少预期文件：gen\/python\/duohelm\/echo\/v1\/echo_pb2_grpc\.py$/);
});

test('generateProto hands absolute paths to uv even when repoRoot is relative', (t) => {
  const dir = makeRepo(t);
  const cwd = process.cwd();
  t.after(() => process.chdir(cwd));
  process.chdir(path.dirname(dir));
  const relative = path.basename(dir);
  const runner = makeRunner(dir);
  assert.deepEqual(generateProto({ repoRoot: relative, bufCommand: BUF, uvVersion: '0.13.9', run: runner.run }), []);

  const protoc = runner.calls.find((c) => c.command === 'uv' && c.args[0] === 'run');
  const include = protoc.args.find((a) => a.startsWith('-I')).slice(2);
  const pyOut = protoc.args.find((a) => a.startsWith('--python_out=')).slice('--python_out='.length);
  assert.ok(path.isAbsolute(include) && path.isAbsolute(pyOut), `uv 按 sdk/python 解析路径，实际 -I=${include} --python_out=${pyOut}`);
  assert.equal(fs.realpathSync(include), path.join(fs.realpathSync(dir), 'proto'));
  assert.equal(fs.realpathSync(pyOut), path.join(fs.realpathSync(dir), 'gen', 'python'));
  for (const call of runner.calls) assert.ok(path.isAbsolute(call.cwd), `${call.command} 的 cwd 应为绝对路径：${call.cwd}`);
});
