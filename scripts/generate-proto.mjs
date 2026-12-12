#!/usr/bin/env node
/**
 * 统一的 Protobuf 生成入口（Go 与 Python）。
 *
 * `task generate` 与 `node scripts/check-generated.mjs --dir gen -- node scripts/generate-proto.mjs ...`
 * 共用本脚本，保证“本地重新生成”与“CI 校验”走同一条路径：
 * 1. 校验 .gitattributes 把全部生成文件标成 linguist-generated 且行尾固定为 LF（经 `git check-attr`，不自己解析）；
 * 2. 校验 uv 版本等于 Taskfile.yml 固定的 UV_VERSION；
 * 3. 清空 gen/，再用 buf 生成 gen/go/；
 * 4. 写出 gen/python/ 的 pyproject.toml（包名 duohelm-proto）与各层 __init__.py。必须先于第 5 步：
 *    sdk/python 经 [tool.uv.sources] 把 gen/python 装进自己的 .venv，而 check-generated 会先把 gen/ 整体删掉，
 *    不先写出构建元数据，第 5 步里 uv 解析本地路径依赖就会失败；
 * 5. 经 `uv run --frozen --directory sdk/python python -m grpc_tools.protoc` 生成 *_pb2.py、*_pb2_grpc.py 与 .pyi。
 *    不依赖 PATH 中独立的 protoc-gen-grpc_python 可执行文件，也不依赖远程 BSR 插件。
 *
 * buf 命令由调用方（Taskfile.yml 的 BUF 变量）经 `--` 之后的参数传入，版本只在 Taskfile.yml 写一处。
 *
 * 用法：node scripts/generate-proto.mjs --uv-version <X.Y.Z> [--repo-root <dir>] -- <buf 命令...>
 * 退出码：0 成功，1 生成失败，2 用法错误。
 */

import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { stripTomlComment } from './check-repo-guards.mjs';

export const GEN_DIR = 'gen';
export const PROTO_DIR = 'proto';
export const SDK_DIR = 'sdk/python';
const BUF_TEMPLATE = 'proto/buf.gen.yaml';
const PYTHON_BUILD_BACKEND = 'hatchling==1.33.0';

const GENERATED_HEADER = '# 由 scripts/generate-proto.mjs 生成，请勿手工修改；重新生成：task generate\n';

/** 默认运行器：返回 { status, stdout, stderr, error }。 */
export function defaultRun(command, args, options = {}) {
  const r = spawnSync(command, args, { encoding: 'utf8', ...options });
  return { status: r.status, stdout: r.stdout ?? '', stderr: r.stderr ?? '', error: r.error };
}

function describeFailure(label, r) {
  const reason = r.error ? r.error.message : `退出码 ${r.status}\n${(r.stderr || '').trim()}`;
  return `${label}失败：${reason}`;
}

function toPosix(p) {
  return p.split(path.sep).join('/');
}

/** 递归列出 proto/ 下的 .proto 文件（相对 proto/ 的 POSIX 路径，排序后返回）。 */
export function discoverProtos(repoRoot) {
  const root = path.join(repoRoot, PROTO_DIR);
  const out = [];
  const walk = (dir) => {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const full = path.join(dir, entry.name);
      if (entry.isDirectory()) walk(full);
      else if (entry.isFile() && entry.name.endsWith('.proto')) out.push(toPosix(path.relative(root, full)));
    }
  };
  walk(root);
  return out.sort();
}

/** .proto 是否声明了 service（去掉注释后按行首 `service Name {` 判断，`{` 可以另起一行；不处理字符串字面量里的 `/*`）；只有声明了 service 的文件才有 gRPC 产物。 */
export function declaresService(text) {
  const code = text.replace(/\/\*[\s\S]*?\*\//g, '').replace(/\/\/[^\n]*/g, '');
  return /^[ \t]*service\s+[A-Za-z_]\w*\s*\{/m.test(code);
}

/** 读取失败按“声明了 service”处理：多期望产物只会让缺失更容易被发现（unknown 不等于 none）。 */
function readDeclaresService(repoRoot) {
  return (proto) => {
    try {
      return declaresService(fs.readFileSync(path.join(repoRoot, PROTO_DIR, proto), 'utf8').replace(/\r/g, ''));
    } catch {
      return true;
    }
  };
}

/**
 * protoc-gen-connect-go 生成的 Go 子包名：managed 模式下 .proto 所在目录的 Go 包名（版本目录前一级目录名 + 版本目录名，
 * 例如 duohelm/kernel/v1 → kernelv1）加上默认的 "connect" 后缀。最后一段不是版本目录时只用最后一段。
 * 非标识符字符（如 '-'）折成下划线，与 buf managed 模式的 Go 包名规则一致。
 */
export function connectPackageName(dir) {
  const parts = dir.split('/');
  const last = parts[parts.length - 1];
  const base = /^v\d+(?:(?:alpha|beta|test)\d*)?$/.test(last) && parts.length > 1 ? parts[parts.length - 2] + last : last;
  return `${base.replace(/[^A-Za-z0-9_]/g, '_')}connect`;
}

/**
 * 每个 .proto 对应的全部生成文件（相对仓库根的 POSIX 路径）。
 * hasService(proto) 为 false 的文件（只含 message / enum）没有 *_grpc.pb.go、*_pb2_grpc.py 与 Connect 的 *.connect.go；
 * 默认按“都声明了 service”。Connect 生成物只有 Go 侧：<包名>connect/<文件名>.connect.go，Python 侧没有对应产物。
 */
export function expectedOutputs(protos, hasService = () => true) {
  const files = new Set([`${GEN_DIR}/python/pyproject.toml`]);
  for (const top of new Set(protos.map((p) => p.split('/')[0]))) files.add(`${GEN_DIR}/python/${top}/py.typed`);
  for (const proto of protos) {
    const dir = path.posix.dirname(proto);
    const base = path.posix.basename(proto, '.proto');
    files.add(`${GEN_DIR}/go/${dir}/${base}.pb.go`);
    const suffixes = ['_pb2.py', '_pb2.pyi'];
    if (hasService(proto)) {
      files.add(`${GEN_DIR}/go/${dir}/${base}_grpc.pb.go`);
      files.add(`${GEN_DIR}/go/${dir}/${connectPackageName(dir)}/${base}.connect.go`);
      suffixes.push('_pb2_grpc.py');
    }
    for (const suffix of suffixes) files.add(`${GEN_DIR}/python/${dir}/${base}${suffix}`);
    const parts = dir.split('/');
    for (let i = 1; i <= parts.length; i++) files.add(`${GEN_DIR}/python/${parts.slice(0, i).join('/')}/__init__.py`);
  }
  return [...files].sort();
}

/**
 * 用真实 git 语义核对 .gitattributes：每个生成文件都必须 linguist-generated 为 set 且 eol 为 lf。
 * 读取失败、输出缺项都按失败处理（unknown 不等于“已覆盖”）。
 */
export function checkGitattributes(repoRoot, protos, run = defaultRun) {
  const files = expectedOutputs(protos, readDeclaresService(repoRoot));
  const r = run('git', ['check-attr', 'linguist-generated', 'eol', '--', ...files], { cwd: repoRoot });
  if (r.error || r.status !== 0) return [describeFailure('git check-attr', r)];
  const got = new Map();
  for (const line of r.stdout.split(/\r?\n/)) {
    const m = /^(.*): (linguist-generated|eol): (.*)$/.exec(line);
    if (m) got.set(`${m[1]}\0${m[2]}`, m[3]);
  }
  const errors = [];
  for (const file of files) {
    const generated = got.get(`${file}\0linguist-generated`);
    const eol = got.get(`${file}\0eol`);
    if (generated !== 'set' && generated !== 'true') {
      errors.push(`.gitattributes 未把 ${file} 标成 linguist-generated=true（当前为 ${generated ?? '未读到'}）`);
    }
    if (eol !== 'lf') {
      errors.push(`.gitattributes 未把 ${file} 的行尾固定为 eol=lf（当前为 ${eol ?? '未读到'}）`);
    }
  }
  return errors;
}

/** 从 sdk/python/pyproject.toml 读取 `<name>==X.Y.Z` 的精确固定版本；缺失或冲突即报错（fail closed）。 */
export function readExactPin(pyprojectText, name) {
  const escaped = name.replace(/[.*+?^${}()|[\]\\-]/g, '\\$&');
  const re = new RegExp(`["']${escaped}(?:\\[[\\w,-]+\\])?==([0-9][\\w.!+-]*)["']`, 'g');
  // 注释（整行或行尾）里的固定版本不算数；与 check-repo-guards.mjs 共用同一个只认字符串之外 # 的 TOML 注释剥离，
  // 否则 `"grpcio>=1.86.0", # 旧版 "grpcio==1.85.0"` 这类行尾注释会被当成第二个固定版本。
  const live = pyprojectText.split(/\r?\n/).map(stripTomlComment).join('\n');
  const values = [...new Set([...live.matchAll(re)].map((m) => m[1]))];
  if (values.length !== 1) {
    throw new Error(
      values.length === 0
        ? `${SDK_DIR}/pyproject.toml 中找不到 ${name}==<版本> 的精确固定`
        : `${SDK_DIR}/pyproject.toml 中 ${name} 有多个不同的固定版本：${values.join(', ')}`
    );
  }
  return values[0];
}

/** gen/python/pyproject.toml 的内容：包名 duohelm-proto，运行期依赖下限取 sdk 固定的版本。 */
export function renderGenPyproject({ grpcio, protobuf }) {
  return [
    GENERATED_HEADER.trimEnd(),
    '[build-system]',
    `requires = ["${PYTHON_BUILD_BACKEND}"]`,
    'build-backend = "hatchling.build"',
    '',
    '[project]',
    'name = "duohelm-proto"',
    'version = "0.1.0"',
    'description = "DuoHelm Protobuf 契约的 Python 生成代码（纯生成产物）"',
    'requires-python = ">=3.11"',
    `dependencies = ["grpcio>=${grpcio}", "protobuf>=${protobuf}"]`,
    '',
    '[tool.hatch.build.targets.wheel]',
    'packages = ["duohelm"]',
    '',
  ].join('\n');
}

/** 写出 gen/python/pyproject.toml 与各层 __init__.py（LF 行尾）。 */
export function scaffoldPython(repoRoot, protos, pins) {
  const base = path.join(repoRoot, GEN_DIR, 'python');
  fs.mkdirSync(base, { recursive: true });
  fs.writeFileSync(path.join(base, 'pyproject.toml'), renderGenPyproject(pins));
  const dirs = new Set();
  for (const proto of protos) {
    const parts = path.posix.dirname(proto).split('/');
    for (let i = 1; i <= parts.length; i++) dirs.add(parts.slice(0, i).join('/'));
  }
  for (const dir of [...dirs].sort()) {
    fs.mkdirSync(path.join(base, dir), { recursive: true });
    fs.writeFileSync(path.join(base, dir, '__init__.py'), GENERATED_HEADER);
  }
  // PEP 561：声明顶层包带类型信息（pyright 据此使用同目录的 .pyi 存根，而不报缺少存根）。
  for (const top of new Set(protos.map((p) => p.split('/')[0]))) fs.writeFileSync(path.join(base, top, 'py.typed'), '');
}

/** 解析 `uv --version` 的输出（形如 "uv 0.13.9 (hash date)"）。 */
export function parseUvVersion(output) {
  const m = /^uv (\d+\.\d+\.\d+)(?:\s|$)/.exec(output.trim());
  return m ? m[1] : null;
}

/**
 * 执行完整生成流程，返回错误列表（空表示成功）。
 * `run` 可注入，便于测试离线验证命令序列。
 */
export function generateProto({ repoRoot: givenRoot, bufCommand, uvVersion, run = defaultRun }) {
  // 传给 `uv run --directory sdk/python` 的 -I 与 --python_out 会按 sdk/python 解析，相对路径必须先转成绝对路径。
  const repoRoot = path.resolve(givenRoot ?? '');
  if (!Array.isArray(bufCommand) || bufCommand.length === 0) return ['缺少 buf 命令'];
  if (!/^\d+\.\d+\.\d+$/.test(uvVersion ?? '')) return [`--uv-version 必须形如 0.13.9，实际为 ${uvVersion}`];

  let protos;
  let pins;
  try {
    protos = discoverProtos(repoRoot);
    if (protos.length === 0) return [`${PROTO_DIR}/ 下没有 .proto 文件`];
    const pyproject = fs.readFileSync(path.join(repoRoot, SDK_DIR, 'pyproject.toml'), 'utf8').replace(/\r/g, '');
    pins = { grpcio: readExactPin(pyproject, 'grpcio'), protobuf: readExactPin(pyproject, 'protobuf') };
  } catch (err) {
    return [`读取生成输入失败：${err.message}`];
  }

  const attrErrors = checkGitattributes(repoRoot, protos, run);
  if (attrErrors.length > 0) return attrErrors;

  const uv = run('uv', ['--version'], { cwd: repoRoot });
  if (uv.error || uv.status !== 0) return [describeFailure('uv --version', uv)];
  const installed = parseUvVersion(uv.stdout);
  if (installed !== uvVersion) {
    return [`uv 版本不符：Taskfile.yml 固定 ${uvVersion}，本机为 ${installed ?? uv.stdout.trim()}`];
  }

  // gen/ 是纯生成目录：整体清空后重建，陈旧文件不会残留。
  fs.rmSync(path.join(repoRoot, GEN_DIR), { recursive: true, force: true });

  const buf = run(bufCommand[0], [...bufCommand.slice(1), 'generate', PROTO_DIR, '--template', BUF_TEMPLATE], {
    cwd: repoRoot,
  });
  if (buf.error || buf.status !== 0) return [describeFailure('buf generate', buf)];

  try {
    scaffoldPython(repoRoot, protos, pins);
  } catch (err) {
    return [`写出 gen/python 构建元数据失败：${err.message}`];
  }

  const pyOut = path.join(repoRoot, GEN_DIR, 'python');
  const protoc = run(
    'uv',
    [
      'run',
      '--frozen',
      '--directory',
      SDK_DIR,
      'python',
      '-m',
      'grpc_tools.protoc',
      `-I${path.join(repoRoot, PROTO_DIR)}`,
      `--python_out=${pyOut}`,
      `--pyi_out=${pyOut}`,
      `--grpc_python_out=${pyOut}`,
      ...protos,
    ],
    { cwd: repoRoot }
  );
  if (protoc.error || protoc.status !== 0) return [describeFailure('grpc_tools.protoc', protoc)];

  // 生成器静默少产出也是失败：期望的每个文件都必须存在。
  const missing = expectedOutputs(protos, readDeclaresService(repoRoot)).filter((rel) => !fs.existsSync(path.join(repoRoot, rel)));
  if (missing.length > 0) return [`生成后缺少预期文件：${missing.join(', ')}`];
  return [];
}

function parseArgs(argv) {
  const opts = { repoRoot: path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..'), uvVersion: null, bufCommand: [] };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--') {
      opts.bufCommand = argv.slice(i + 1);
      break;
    } else if (a === '--repo-root') {
      opts.repoRoot = path.resolve(argv[++i] ?? '');
    } else if (a === '--uv-version') {
      opts.uvVersion = argv[++i];
    } else {
      return null;
    }
  }
  if (!opts.uvVersion || opts.bufCommand.length === 0) return null;
  return opts;
}

// 与 check-generated.mjs 的 isDirectRun() 同写法：Windows 路径不区分大小写。
export function isDirectRun(argv1 = process.argv[1], metaUrl = import.meta.url, platform = process.platform) {
  if (!argv1) return false;
  const a = path.resolve(argv1);
  const b = path.resolve(fileURLToPath(metaUrl));
  return platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
}

if (isDirectRun()) {
  const opts = parseArgs(process.argv.slice(2));
  if (!opts) {
    console.error('用法：node scripts/generate-proto.mjs --uv-version <X.Y.Z> [--repo-root <dir>] -- <buf 命令...>');
    process.exit(2);
  }
  const errors = generateProto(opts);
  if (errors.length > 0) {
    for (const e of errors) console.error(`generate-proto: ${e}`);
    process.exit(1);
  }
  console.log('generate-proto: 已生成 gen/go 与 gen/python');
}
