/**
 * 发布产物里的 Python 插件暂存（Issue #87 P8.3a-1，门禁 PKG_DEPS 选定方案 b）。
 *
 * 仓库开发态里 plugins/sim-echo 通过 editable 路径依赖 ../../sdk/python 与 ../../gen/python 引入 SDK 与契约；发布产物不携带这两个
 * 源码目录，而是随附预构建 wheel（wheels/），并为插件生成**脱离相对路径**的 pyproject.toml 与 uv.lock：
 *
 *  1. `uv build --wheel` 构建 duohelm-sdk 与 duohelm-proto 到 <根>/wheels；
 *  2. `uv export --frozen`（带哈希）导出开发态 uv.lock 里锁定的第三方运行期依赖，`uv tool run pip download --require-hashes`
 *     按这份哈希下载对应平台的 wheel 到同一目录（下载的字节必须与开发态 uv.lock 记录的哈希一致）；
 *  3. 在暂存好的插件目录里 `uv lock --offline --no-index --find-links ../../wheels`，让**全部**包都来自本地 wheel 目录。
 *
 * 第 3 步不能省：实测（P8.3a-1 实验）直接沿用开发态 uv.lock 时，锁文件把 grpcio 等记录为 PyPI 来源，
 * `uv sync --frozen --offline --no-index --find-links` 不会用本地 wheel 顶替它们，离线同步失败
 * （"Network connectivity is disabled, but the requested data wasn't found in the cache"）。
 * 全部来自本地目录的锁文件则离线同步成功。锁文件里的来源必须是相对路径 `../../wheels`，绝不能带构建机的绝对路径。
 *
 * 插件本身不作为包安装（`[tool.uv] package = false`）：supervisor 以 cwd=插件目录执行 `python -m <entrypoint>`，
 * 入口包直接从插件目录导入，因此不需要 hatchling 的构建 wheel，离线环境也不用它。
 */
import fs from 'node:fs';
import path from 'node:path';

import { assertNoForbidden } from './validate.mjs';

/**
 * 把 dir 的每个条目都复制到 dst（只复制普通文件与目录；符号链接与其他类型直接报错）。skip 返回 true 的名字被略过。
 *
 * 默认对符号链接 Fail-Closed。仅当调用方显式传入 `opts.dereferenceInside`（一个根目录）时，才对符号链接做受限解引用：
 * 链接经 realpath 解析后必须严格落在该根目录之内、且最终是普通文件（越界、悬空、指向目录或根目录自身一律抛错），
 * 然后把目标文件内容复制成 dst 里的普通文件并保留权限位（归档写入器与更新器的解压器都不允许归档内出现符号链接）。
 * `opts.skipPath(绝对源路径)` 返回 true 的条目整棵略过（按完整路径而非名字判定，用于排除某个特定子树；在读取该条目之前判定，因此不会触碰其内容）。
 * `opts.fs` 仅供测试注入（在没有符号链接权限的宿主上用桩构造链接）。
 * @param {{dereferenceInside?:string, skipPath?:(srcPath:string)=>boolean, fs?:object}} [opts]
 */
export function copyTree(src, dst, skip = () => false, opts = {}) {
  const f = opts.fs ?? fs;
  f.mkdirSync(dst, { recursive: true });
  for (const name of f.readdirSync(src).sort()) {
    if (skip(name)) continue;
    const s = path.join(src, name);
    if (opts.skipPath?.(s)) continue;
    const d = path.join(dst, name);
    const st = f.lstatSync(s);
    if (st.isSymbolicLink()) {
      if (opts.dereferenceInside === undefined) throw new Error(`拒绝复制符号链接: ${s}`);
      const target = resolveLinkInside(f, s, opts.dereferenceInside);
      f.copyFileSync(target.real, d, f.constants.COPYFILE_EXCL);
      f.chmodSync(d, target.mode & 0o777);
    } else if (st.isDirectory()) copyTree(s, d, skip, opts);
    else if (st.isFile()) f.copyFileSync(s, d, f.constants.COPYFILE_EXCL);
    else throw new Error(`拒绝复制非普通文件: ${s}`);
  }
}

/** 解析符号链接 link：目标必须严格位于 root 之内且是普通文件；返回 { real, mode }。否则抛错（含“符号链接”字样）。 */
function resolveLinkInside(f, link, root) {
  let real;
  let rootReal;
  try {
    real = f.realpathSync(link);
    rootReal = f.realpathSync(root);
  } catch (e) {
    throw new Error(`拒绝复制悬空或无法解析的符号链接: ${link}（${e.code ?? e.message}）`);
  }
  const rel = path.relative(rootReal, real);
  if (rel === '' || rel === '..' || rel.startsWith(`..${path.sep}`) || path.isAbsolute(rel)) throw new Error(`拒绝复制指向 ${root} 之外的符号链接: ${link} -> ${real}`);
  const st = f.statSync(real);
  if (!st.isFile()) throw new Error(`拒绝复制指向非普通文件（如目录）的符号链接: ${link} -> ${real}`);
  return { real, mode: st.mode };
}

/** 从 TOML 文本里取 [section] 下的一个简单字符串键；找不到返回 undefined。只做发布暂存需要的最小解析。 */
export function tomlString(text, section, key) {
  const lines = text.split(/\r?\n/);
  let cur = '';
  for (const line of lines) {
    const h = /^\s*\[([^\]]+)\]\s*(#.*)?$/.exec(line);
    if (h) {
      cur = h[1].trim();
      continue;
    }
    if (cur !== section) continue;
    const m = new RegExp(`^\\s*${key}\\s*=\\s*"([^"\\n]*)"\\s*(#.*)?$`).exec(line);
    if (m) return m[1];
  }
  return undefined;
}

/** 解析 [tool.uv.sources] 里形如 `name = { path = "...", editable = true }` 的行，返回 name → 相对路径。 */
export function localSources(text) {
  const out = new Map();
  let cur = '';
  for (const line of text.split(/\r?\n/)) {
    const h = /^\s*\[([^\]]+)\]\s*(#.*)?$/.exec(line);
    if (h) {
      cur = h[1].trim();
      continue;
    }
    if (cur !== 'tool.uv.sources') continue;
    const m = /^\s*([A-Za-z0-9_.-]+)\s*=\s*\{\s*path\s*=\s*"([^"\n]+)"[^}\n]*\}\s*(#.*)?$/.exec(line);
    if (m) out.set(m[1], m[2]);
    else if (/^\s*[A-Za-z0-9_.-]+\s*=/.test(line)) throw new Error(`[tool.uv.sources] 里有无法识别的来源（只支持 path 依赖）: ${line.trim()}`);
  }
  return out;
}

/**
 * 生成脱离相对路径的 pyproject.toml：
 *  - 删掉 [tool.uv.sources] 与全部 [tool.ruff*] 表（后者用 extend 指向仓库里的相对路径）；
 *  - 把 [project] dependencies 里被路径来源覆盖的包改写成 `名==版本`（版本取自该路径的 pyproject.toml，由 versionOf 提供）；
 *  - 追加 `[tool.uv]\npackage = false`。
 * 任何无法识别的写法（多个 dependencies 表、已有 [tool.uv]、缺 dependencies）一律抛错，不猜测。
 */
export function rewritePyproject(text, versionOf) {
  if (/^\s*\[tool\.uv\]\s*(#.*)?$/m.test(text)) throw new Error('pyproject.toml 已有 [tool.uv] 表，无法安全追加 package = false');
  const sources = localSources(text);
  // 先剔除要删除的表，再改写依赖。表头单独成行；表体到下一个表头或文件末尾。
  const kept = [];
  let drop = false;
  for (const line of text.split(/\r?\n/)) {
    const h = /^\s*\[([^\]]+)\]\s*(#.*)?$/.exec(line);
    if (h) {
      const name = h[1].trim();
      drop = name === 'tool.uv.sources' || name === 'tool.ruff' || name.startsWith('tool.ruff.');
      // 紧邻被删表头的说明注释一并删除（否则发布件里留着描述已不存在的配置的孤儿注释）。
      if (drop) while (kept.length && /^\s*#/.test(kept.at(-1))) kept.pop();
    }
    if (!drop) kept.push(line);
  }
  let body = kept.join('\n').replace(/\n{3,}/g, '\n\n').trimEnd();
  const dep = /^(\s*dependencies\s*=\s*\[)([^\]]*)(\])/m.exec(body);
  if (!dep) throw new Error('pyproject.toml 里找不到 dependencies = [...]');
  if ((body.match(/^\s*dependencies\s*=/gm) ?? []).length !== 1) throw new Error('pyproject.toml 里有多个 dependencies 键');
  // 数组体只允许带引号的字符串、逗号、空白（extras 里的 ']' 会让上面的匹配提前截断，注释会被丢掉：都按无法识别处理）。
  if (!/^[\s,]*$/.test(dep[2].replace(/"[^"\n]*"/g, ''))) throw new Error('dependencies 数组里有无法识别的内容（只支持带引号的字符串，不支持注释与含 ] 的写法）');
  const items = [...dep[2].matchAll(/"([^"\n]*)"/g)].map((m) => m[1]);
  if (items.some((s) => s.includes(']'))) throw new Error('dependencies 里的条目含 ]（extras），暂不支持');
  const rewritten = items.map((spec) => {
    const name = /^[A-Za-z0-9][A-Za-z0-9._-]*/.exec(spec)?.[0];
    if (!name || !sources.has(name)) return spec;
    if (spec !== name) throw new Error(`本地路径依赖 ${name} 不能再带版本约束: ${JSON.stringify(spec)}`);
    return `${name}==${versionOf(name, sources.get(name))}`;
  });
  for (const name of sources.keys()) {
    if (!items.includes(name)) throw new Error(`[tool.uv.sources] 声明了 ${name}，但它不在 dependencies 里`);
  }
  // 函数式替换：依赖条目里若含 $& / $` / $' 等字符，字符串替换串会把它们展开成别的文本。
  body = body.replace(dep[0], () => `${dep[1]}${rewritten.map((s) => JSON.stringify(s)).join(', ')}${dep[3]}`);
  return `${body}\n\n[tool.uv]\npackage = false\n`;
}

/** 插件入口的顶层包名：duohelm.toml 的 [plugin] entrypoint 取第一段。 */
export function entryPackage(manifestText) {
  const ep = tomlString(manifestText, 'plugin', 'entrypoint');
  if (!ep) throw new Error('duohelm.toml 的 [plugin] 里没有 entrypoint');
  const top = ep.split('.')[0];
  if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(top)) throw new Error(`entrypoint ${JSON.stringify(ep)} 的顶层包名不合法`);
  return top;
}

/**
 * 把仓库里的插件目录暂存到 destDir（<根>/plugins/<名>）：duohelm.toml、入口包（排除 __pycache__ 与 *.pyc）与脱离相对路径的 pyproject.toml。
 * uv.lock 由 [lockPlugin] 在 wheels 就绪后生成。返回 { name, version, requirements }。
 * @param {{repoRoot:string, pluginName:string, destDir:string}} o
 */
export function stagePluginSources({ repoRoot, pluginName, destDir }) {
  if (!/^[a-z0-9][a-z0-9-]*$/.test(pluginName)) throw new Error(`插件目录名不合法: ${JSON.stringify(pluginName)}`);
  const src = path.join(repoRoot, 'plugins', pluginName);
  const manifest = fs.readFileSync(path.join(src, 'duohelm.toml'), 'utf8');
  const pkg = entryPackage(manifest);
  const pkgDir = path.join(src, pkg);
  if (!fs.lstatSync(pkgDir).isDirectory()) throw new Error(`${pkgDir} 不是目录`);
  fs.mkdirSync(destDir, { recursive: true });
  fs.copyFileSync(path.join(src, 'duohelm.toml'), path.join(destDir, 'duohelm.toml'), fs.constants.COPYFILE_EXCL);
  copyTree(pkgDir, path.join(destDir, pkg), (n) => n === '__pycache__' || n.endsWith('.pyc') || n === '.venv');

  const pyproject = fs.readFileSync(path.join(src, 'pyproject.toml'), 'utf8');
  const versionOf = (name, rel) => {
    const dir = path.resolve(src, rel);
    const v = tomlString(fs.readFileSync(path.join(dir, 'pyproject.toml'), 'utf8'), 'project', 'version');
    if (!v) throw new Error(`${dir}/pyproject.toml 没有 [project] version`);
    return v;
  };
  fs.writeFileSync(path.join(destDir, 'pyproject.toml'), rewritePyproject(pyproject, versionOf));
  const sources = [...localSources(pyproject)].map(([name, rel]) => ({ name, dir: path.resolve(src, rel) }));
  for (const s of sources) {
    const rel = path.relative(repoRoot, s.dir);
    if (rel.startsWith('..') || path.isAbsolute(rel)) throw new Error(`本地依赖 ${s.name} 指向仓库之外: ${s.dir}`);
  }
  assertNoForbidden(fs.readdirSync(destDir, { recursive: true }).map(String));
  return { sources, version: tomlString(pyproject, 'project', 'version') };
}

/** 运行外部命令的接口（测试注入假实现）：{ status, stdout, stderr }。 */
export function runOrThrow(run, cmd, args, opts, what) {
  const res = run(cmd, args, opts);
  if (res.status !== 0) {
    throw new Error(`${what}失败（退出码 ${res.status}）: ${cmd} ${args.join(' ')}\n${String(res.stderr || res.stdout || '').slice(-2000)}`);
  }
  return res;
}

/** uv 的受控环境：不读宿主机配置，缓存与 Python 都落在 workDir/调用方指定的目录，Python 只用随包的受管版本。 */
export function uvEnv({ cacheDir, pythonDir, extra = {} }) {
  const env = {};
  for (const [k, v] of Object.entries(process.env)) {
    const u = k.toUpperCase();
    if (u.startsWith('UV_') || u.startsWith('PIP_') || u.startsWith('PYTHON') || u === 'VIRTUAL_ENV') continue;
    env[k] = v;
  }
  return {
    ...env,
    UV_NO_CONFIG: '1',
    UV_NO_PROGRESS: '1',
    UV_CACHE_DIR: cacheDir,
    UV_PYTHON_INSTALL_DIR: pythonDir,
    UV_PYTHON_PREFERENCE: 'only-managed',
    UV_PYTHON_DOWNLOADS: 'never',
    ...extra,
  };
}

/**
 * 构建 SDK 与契约 wheel、下载哈希固定的第三方 wheel，并在暂存的插件目录里生成全部来自本地 wheels 的 uv.lock。
 * 需要联网（下载第三方 wheel），因此只在发布构建时运行，不在单元测试里真实执行。
 * @param {{run:Function, uvBin:string, repoRoot:string, pluginName:string, pluginDir:string, wheelsDir:string, pythonDir:string, pythonVersion:string, cacheDir:string, sources:{name:string,dir:string}[]}} o
 */
export function buildWheelsAndLock(o) {
  const env = uvEnv({ cacheDir: o.cacheDir, pythonDir: o.pythonDir });
  fs.mkdirSync(o.cacheDir, { recursive: true }); // 导出的依赖清单写在这里；不依赖前一步 uv 顺带创建它
  fs.mkdirSync(o.wheelsDir, { recursive: true });
  for (const s of o.sources) {
    runOrThrow(o.run, o.uvBin, ['build', '--wheel', '--out-dir', o.wheelsDir, '--python', o.pythonVersion, s.dir], { env, cwd: o.repoRoot }, `构建 ${s.name} wheel`);
  }
  // 第三方运行期依赖：取自开发态 uv.lock（--frozen 不改它），带哈希导出，下载时强制校验。
  const reqFile = path.join(o.cacheDir, `${o.pluginName}-requirements.txt`);
  const exportArgs = ['export', '--frozen', '--no-dev', '--no-emit-project', '--format', 'requirements-txt', '--output-file', reqFile, '--directory', path.join(o.repoRoot, 'plugins', o.pluginName)];
  for (const s of o.sources) exportArgs.push('--no-emit-package', s.name);
  runOrThrow(o.run, o.uvBin, exportArgs, { env, cwd: o.repoRoot }, '导出第三方依赖清单');
  runOrThrow(
    o.run,
    o.uvBin,
    ['tool', 'run', '--python', o.pythonVersion, 'pip', 'download', '--require-hashes', '--only-binary=:all:', '--no-deps', '-r', reqFile, '-d', o.wheelsDir],
    { env: { ...env, UV_PYTHON_DOWNLOADS: 'never' }, cwd: o.repoRoot },
    '下载第三方 wheel',
  );
  // 相对路径 find-links：锁文件里的来源写成 ../../wheels（相对插件目录），不带构建机路径。
  const rel = path.relative(o.pluginDir, o.wheelsDir).split(path.sep).join('/');
  runOrThrow(
    o.run,
    o.uvBin,
    ['lock', '--offline', '--no-index', '--python', o.pythonVersion, '--find-links', rel],
    { env, cwd: o.pluginDir },
    '生成脱离相对路径的 uv.lock',
  );
  const lock = fs.readFileSync(path.join(o.pluginDir, 'uv.lock'), 'utf8');
  assertLockRelocatable(lock, rel);
}

/** 锁文件必须只引用相对 wheels 目录，不得含 PyPI 来源、绝对路径或 file:// URL，否则离线同步或换机安装会失败。 */
export function assertLockRelocatable(lock, relWheels) {
  let registryHits = 0;
  for (const m of lock.matchAll(/source\s*=\s*\{\s*([^}]*?)\s*\}/g)) {
    const body = m[1].replace(/\s*=\s*/g, ' = ');
    if (/^virtual = "\."$/.test(body)) continue; // 项目自身
    if (body !== `registry = ${JSON.stringify(relWheels)}`) {
      throw new Error(`uv.lock 含不可迁移的来源 { ${body} }（只允许 registry = ${JSON.stringify(relWheels)}）`);
    }
    registryHits++;
  }
  // 空锁文件或格式变化导致一条来源都没匹配到时不能静默放行（读取 / 解析失败是 unknown，不是 ok）。
  if (registryHits === 0) throw new Error(`uv.lock 里没有任何指向 ${JSON.stringify(relWheels)} 的 registry 来源，无法确认锁文件可迁移`);
  if (/file:\/\/|[A-Za-z]:[\\/]|\\\\/.test(lock)) throw new Error('uv.lock 含绝对路径或 file:// URL，不可迁移');
}
