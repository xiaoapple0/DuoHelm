#!/usr/bin/env node
/**
 * 只运行受本次改动影响的测试（本地提交前用；全量测试由 PR CI 在三个平台上运行）。
 *
 * 改动范围：当前工作区（含未提交与未跟踪文件）相对 `<base>` 与 HEAD 的合并基点（merge-base）的全部差异。
 * 选取规则（planTests）：
 * - Go（根模块）：改动所在的包 + 直接导入它们的包（含只在测试里导入的），再固定加上 ALWAYS_GO：
 *   archtest（依赖方向）与 netguard（拨号静态扫描）会扫描全仓，只跑改动的包发现不了它们守的问题；
 * - 经子进程用到、go list 看不出来的依赖：按 HIDDEN_GO 补上，并且不用测试缓存；
 * - scripts/、packaging/：（传递）用到改动脚本的测试；读取其他目录文件的脚本测试登记在 SCRIPT_READS；
 * - web/、proto/、gen/、Python、desktop/：各自对应的那组检查；desktop/ 直接导入的根模块包改动时也跑 desktop/；
 * - docs/ 下与仓库根目录的 Markdown：没有测试要跑（断链等由 check-repo-guards.mjs 负责），口径与 go.yml 的 changes 相同。
 *   其余 Markdown 按所在目录处理：有测试会读迁移登记与探针的 README；
 * - go.mod / go.sum：根模块全部 Go 测试；
 * - 认不出归属的文件：按失败闭环处理，运行根模块全部 Go 测试与全部脚本测试，不会静默跳过。
 * 间接受影响的包、其他平台与 desktop/ 的主程序不在本地范围内，由 PR CI 覆盖。
 * 探针（probes/）自身的测试既不在这里，也不在 PR CI 里，要手动运行；根模块只检查它们的目录约定。
 *
 * archtest 单独用 -count=1 运行，与其余 Go 包同时进行：它反复扫描全仓，一次运行留下约 128 万条文件访问记录，
 * Go 要逐条核对才能判断缓存能不能用，核对（约 350 秒）远比直接跑（约 50 秒）慢。
 *
 * git 或 go list 失败、包清单里缺少本文件写死的包时，直接报错退出：读取失败是 unknown，不是“没有改动”。
 *
 * 用法：node scripts/test-affected.mjs [--base <ref>] [--task <task 可执行文件>] [--dry-run]
 * 退出码：0 通过，1 测试未通过或读取失败，2 用法错误。
 */

import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
export const ALWAYS_GO = ['kernel/archtest', 'internal/netguard'];
/** 总是不查测试缓存的包（原因见文件头）。 */
const UNCACHED_GO = 'kernel/archtest';
/**
 * 测试经子进程用到的文件：go list 看不出这层依赖，Go 的测试缓存也不记录子进程读过的文件。
 * 改动命中 re 时加入 dirs，并用 -count=1 运行，否则会拿到改动前的“通过”。
 */
export const HIDDEN_GO = [
  {
    // 端到端测试直接启动 plugins/sim-echo（internal/pyenv 只在设置了 PYENV_TEST_UV_CACHE 时用到），它以 editable 方式安装 sdk/python 与 gen/python
    re: /^(plugins|sdk\/python|gen\/python)\//,
    dirs: ['gateway/cmd/duohelm-gateway', 'gateway/internal/host', 'internal/pyenv', 'kernel/cmd/duohelm', 'kernel/internal/supervisor'],
  },
  { re: /^gateway\//, dirs: ['kernel/cmd/duohelm'] }, // e2e_gateway_test.go 在子进程里构建 duohelm-gateway
];
/** desktop/internal/proxy 的端到端测试在子进程里构建它。 */
const DESKTOP_BUILDS = 'kernel/cmd/duohelm';
/** 脚本测试读取的 scripts/、packaging/ 以外的文件或目录（前缀）。 */
export const SCRIPT_READS = {
  'scripts/packaging-channel.test.mjs': ['internal/updatecli/builtin/', 'plugins/', 'sdk/python/', 'gen/python/'],
  'scripts/packaging-macos.test.mjs': ['desktop/cmd/duohelm-desktop/config.go'],
  'scripts/packaging-release-ci.test.mjs': ['internal/updatecli/builtin/'],
  'scripts/packaging-release.test.mjs': ['internal/updatecli/builtin/'],
  'scripts/packaging-stage.test.mjs': ['plugins/', 'sdk/python/', 'gen/python/'],
  'scripts/packaging-verify.test.mjs': ['probes/', 'internal/update/cmd/'],
};
/** 本脚本的自测扫描全部 Go 测试与脚本测试，检查上面两张表有没有漏登记，所以这些文件一改就要跑它。 */
const SELF_TEST = 'scripts/test-affected.test.mjs';
const SCANNED_BY_SELF_TEST = /^((kernel|gateway|internal|desktop)\/.+_test\.go|scripts\/[^/]+\.test\.mjs)$/;
const PY_TASKS = ['py:lint', 'py:typecheck', 'py:test'];
const PROTO_TASKS = ['buf:lint', 'buf:breaking', 'generate:check'];
const ALL_SCRIPT_TESTS = 'scripts/*.test.mjs';

/** 文件所在的 Go 包目录：从文件目录向上找最近的包（testdata、嵌入资源都算进所属的包）；没有则为 null。 */
function owningPackage(file, dirs) {
  let dir = path.posix.dirname(file);
  while (dir !== '.' && dir !== '/') {
    if (dirs.has(dir)) return dir;
    dir = path.posix.dirname(dir);
  }
  return null;
}

/** scripts/ 与 packaging/ 下的一个改动文件对应哪些脚本测试。scriptTests 见 readScriptTests。 */
function scriptTestsFor(file, scriptTests) {
  const all = [ALL_SCRIPT_TESTS];
  const names = Object.keys(scriptTests);
  const users = names.filter((t) => scriptTests[t].includes(file));
  if (file.startsWith('packaging/')) {
    const hits = names.filter((t) => t.startsWith('scripts/packaging-') || users.includes(t));
    return hits.length > 0 ? hits : all;
  }
  if (names.includes(file)) return [file, ...users];
  if (/\.(sh|ps1)$/.test(file) && names.includes('scripts/helper-scripts.test.mjs')) {
    return ['scripts/helper-scripts.test.mjs', ...users];
  }
  const twin = file.replace(/\.mjs$/, '.test.mjs');
  // 没有同名测试的脚本（如 test-support.mjs 是共用夹具）影响面未知，跑全部
  return twin !== file && names.includes(twin) ? [twin, ...users] : all;
}

/**
 * 由改动文件算出要跑的检查（纯函数）。
 * @param {string[]} files 相对仓库根、用 / 分隔的改动文件（含已删除的）
 * @param {{dir: string, path: string, imports: string[]}[]} packages 根模块的包，imports 含测试导入
 * @param {Record<string, string[]>} scriptTests 现有的 scripts/*.test.mjs 与各自（传递）用到的脚本
 * @param {string[]} desktopImports desktop/internal 直接导入的包路径
 * @returns {{go: string[], uncached: string[], goAll: boolean, scripts: string[], tasks: string[], desktop: boolean, unknown: string[], notes: string[]}}
 */
export function planTests(files, packages, scriptTests, desktopImports = []) {
  const dirs = new Set(packages.map((p) => p.dir));
  const missing = [...new Set([...ALWAYS_GO, DESKTOP_BUILDS, ...HIDDEN_GO.flatMap((h) => h.dirs)])].filter((d) => !dirs.has(d));
  if (missing.length > 0) throw new Error(`根模块的包清单里没有 ${missing.join('、')}；目录改名或移除后要同步更新 test-affected.mjs`);
  const changed = new Set();
  const scripts = new Set();
  const tasks = new Set();
  const unknown = [];
  const notes = new Set();
  const uncached = new Set([UNCACHED_GO]);
  const hidden = new Set();
  let guards = false;
  let goAll = false;
  let desktop = false;
  const add = (set, items) => items.forEach((i) => set.add(i));

  for (const file of files) {
    if (/^(docs\/.+|[^/]+)\.md$/.test(file)) continue;
    add(scripts, Object.keys(scriptTests).filter((t) => SCRIPT_READS[t]?.some((p) => file.startsWith(p))));
    if (SCANNED_BY_SELF_TEST.test(file) && scriptTests[SELF_TEST]) scripts.add(SELF_TEST);
    for (const h of HIDDEN_GO) {
      if (h.re.test(file)) [hidden, uncached].forEach((set) => add(set, h.dirs));
    }
    if (file === 'go.mod' || file === 'go.sum') {
      goAll = true;
      continue;
    }
    if (file.startsWith('desktop/')) {
      desktop = true;
      guards = true;
      if (file.startsWith('desktop/cmd/')) notes.add('desktop/ 的主程序（desktop/cmd）只由 PR CI 测试，本地没有运行');
      continue;
    }
    if (file.startsWith('probes/')) {
      guards = true; // 独立模块，根模块里只有 archtest 检查它们的目录约定
      notes.add('探针自身的测试不在本地范围，也不在 PR CI 里，要在探针目录手动运行');
      continue;
    }

    let known = false;
    if (file.startsWith('scripts/') || file.startsWith('packaging/')) {
      add(scripts, scriptTestsFor(file, scriptTests));
      known = true;
    }
    if (file.startsWith('.github/') || file === 'Taskfile.yml') {
      scripts.add(ALL_SCRIPT_TESTS);
      known = true;
    }
    if (file.startsWith('web/')) {
      tasks.add('web:test');
      known = true;
    }
    if (file.startsWith('proto/') || file.startsWith('gen/')) {
      add(tasks, PROTO_TASKS);
      known = true;
    }
    if (/^(sdk\/python|gen\/python|plugins)\//.test(file)) {
      add(tasks, PY_TASKS);
      known = true;
    }
    const owner = owningPackage(file, dirs);
    if (owner) {
      changed.add(owner);
      known = true;
    } else if (file.endsWith('.go')) {
      guards = true; // 整个包被删除：导入方必然也有改动，这里只需全仓扫描类守卫
      known = true;
    }
    if (!known) unknown.push(file);
  }

  if (unknown.length > 0) {
    goAll = true;
    scripts.add(ALL_SCRIPT_TESTS);
  }

  const go = new Set([...changed, ...hidden]);
  const changedPaths = new Set(packages.filter((p) => changed.has(p.dir)).map((p) => p.path));
  for (const p of packages) {
    if (p.imports.some((i) => changedPaths.has(i))) go.add(p.dir);
  }
  if (go.size > 0 || guards) add(go, ALWAYS_GO);
  if (goAll || changed.has(DESKTOP_BUILDS) || desktopImports.some((i) => changedPaths.has(i))) desktop = true;

  const selected = goAll ? packages.map((p) => p.dir).sort() : [...go].sort();
  return {
    go: selected,
    uncached: selected.filter((d) => uncached.has(d)),
    goAll,
    scripts: scripts.has(ALL_SCRIPT_TESTS) ? [ALL_SCRIPT_TESTS] : [...scripts].sort(),
    tasks: [...tasks],
    desktop,
    unknown,
    notes: [...notes],
  };
}

/** 把计划展开成要执行的命令：按数组顺序依次执行，parallel 为真的与前一条同时执行。 */
export function planCommands(plan, { task = 'task', base = 'origin/main' } = {}) {
  const cmds = [];
  if (plan.scripts.length > 0) cmds.push({ cmd: process.execPath, args: ['--test', ...plan.scripts] });
  for (const t of plan.tasks) {
    cmds.push({ cmd: task, args: t === 'buf:breaking' ? [t, `BUF_BREAKING_BASE=${base}`] : [t] });
  }
  const paths = (list) => list.map((d) => (d === '.' ? '.' : `./${d}`));
  const cached = plan.go.filter((d) => !plan.uncached.includes(d));
  if (cached.length > 0) cmds.push({ cmd: 'go', args: ['test', ...paths(cached)] });
  if (plan.uncached.length > 0) {
    cmds.push({ cmd: 'go', args: ['test', '-count=1', ...paths(plan.uncached)], ...(cached.length > 0 ? { parallel: true } : {}) });
  }
  // 主程序 desktop/cmd 在 Linux 上需要系统 WebKit / GTK，交给 desktop.yml；-count=1 的原因见 DESKTOP_BUILDS
  if (plan.desktop) cmds.push({ cmd: 'go', args: ['test', '-count=1', './internal/...'], cwd: 'desktop' });
  return cmds;
}

const describe = ({ cmd, args, cwd }) =>
  `${cwd ? `(${cwd}) ` : ''}${[cmd === process.execPath ? 'node' : cmd, ...args].join(' ')}`;

/** 运行一条命令。capture 为真时先收集输出、结束后一次打印，避免同时运行的命令输出交错。返回是否通过。 */
function runOne(command, repoRoot, capture) {
  return new Promise((resolve) => {
    const { cmd, args, cwd } = command;
    if (!capture) console.log(`\n==> ${describe(command)}`);
    const chunks = [];
    const cannotStart = (err) => console.error(`test-affected: 无法启动 ${cmd}：${err.message}`);
    let child;
    try {
      child = spawn(cmd, args, {
        cwd: path.join(repoRoot, cwd ?? '.'),
        stdio: capture ? ['ignore', 'pipe', 'pipe'] : 'inherit',
      });
    } catch (err) { // 有些启动失败是直接抛出的，同样只算这一条失败
      cannotStart(err);
      resolve(false);
      return;
    }
    let error = null;
    child.stdout?.on('data', (d) => chunks.push(d));
    child.stderr?.on('data', (d) => chunks.push(d));
    child.on('error', (err) => { error = err; });
    child.on('close', (status, signal) => {
      if (capture) {
        console.log(`\n==> ${describe(command)}`);
        process.stdout.write(Buffer.concat(chunks));
      }
      if (error) cannotStart(error);
      else if (signal) console.error(`test-affected: ${describe(command)} 被信号 ${signal} 终止`);
      resolve(!error && status === 0);
    });
  });
}

/** 依次执行命令（parallel 的与前一条同时执行）；一条失败不影响其余的继续运行。返回未通过的命令。 */
export async function runCommands(commands, repoRoot) {
  const failed = [];
  for (let i = 0; i < commands.length; ) {
    let end = i + 1;
    while (end < commands.length && commands[end].parallel) end += 1;
    const group = commands.slice(i, end);
    if (group.length > 1) console.log(`\n同时运行 ${group.length} 组，各组结束后显示输出：\n${group.map((c) => `  ${describe(c)}`).join('\n')}`);
    const passed = await Promise.all(group.map((c) => runOne(c, repoRoot, group.length > 1)));
    group.forEach((c, n) => { if (!passed[n]) failed.push(describe(c)); });
    i = end;
  }
  return failed;
}

function capture(cmd, args, cwd) {
  const r = spawnSync(cmd, args, { cwd, encoding: 'utf8', maxBuffer: 256 * 1024 * 1024 });
  if (r.error || r.status !== 0) {
    const reason = r.error ? r.error.message : (r.stderr || '').trim() || `退出码 ${r.status}`;
    throw new Error(`${cmd} ${args.join(' ')} 失败：${reason}`);
  }
  return r.stdout;
}

/** 工作区相对 merge-base(base, HEAD) 的全部改动文件；重命名按删除 + 新增两个路径计算。 */
export function changedFiles(repoRoot, base) {
  const mergeBase = capture('git', ['merge-base', base, 'HEAD'], repoRoot).trim();
  const diff = capture('git', ['diff', '--name-only', '--no-renames', '-z', mergeBase, '--'], repoRoot);
  const untracked = capture('git', ['ls-files', '--others', '--exclude-standard', '-z'], repoRoot);
  return [...new Set(`${diff}${untracked}`.split('\0').filter(Boolean))].sort();
}

/** 解析 `go list -json` 的输出（多个 JSON 对象首尾相接，每个对象的结束花括号独占一行）。 */
export function parseGoList(text) {
  return text
    .split(/^\}\r?$/m)
    .filter((s) => s.trim() !== '')
    .map((s) => {
      const p = JSON.parse(`${s}}`);
      const module = p.Module?.Path;
      if (!module) throw new Error(`go list 没有返回 ${p.ImportPath} 所属的模块`);
      return {
        path: p.ImportPath,
        dir: p.ImportPath === module ? '.' : p.ImportPath.slice(module.length + 1),
        imports: [...(p.Imports ?? []), ...(p.TestImports ?? []), ...(p.XTestImports ?? [])],
      };
    });
}

/** 列出 cwd（根模块或 desktop/）里 pattern 匹配的包。 */
function goPackages(cwd, pattern) {
  // -e：某个包暂时编译不过时仍列出其余的包，错误留给随后的 go test 报出
  const fields = 'ImportPath,Module,Imports,TestImports,XTestImports';
  return parseGoList(capture('go', ['list', '-e', `-json=${fields}`, pattern], cwd));
}

/** 根模块的包，以及 desktop/internal 直接导入的包路径（desktop/ 是独立模块，根模块的 go list 看不到它）。 */
function loadGo(repoRoot) {
  return {
    packages: goPackages(repoRoot, './...'),
    desktopImports: goPackages(path.join(repoRoot, 'desktop'), './internal/...').flatMap((p) => p.imports),
  };
}

/**
 * 每个 scripts/*.test.mjs 与它（传递）用到的脚本：相对路径（导入），以及只写文件名的字符串（拼路径后经子进程运行）。
 * 按字面量找，可能多选，不会因为换了导入写法而漏选。
 */
export function readScriptTests(repoRoot) {
  const refs = new Map();
  const visit = (file) => {
    if (refs.has(file)) return;
    refs.set(file, new Set());
    const src = fs.readFileSync(path.join(repoRoot, file), 'utf8');
    for (const [, lit] of src.matchAll(/['"`]([^'"`\s]+\.(?:mjs|sh|ps1))['"`]/g)) {
      if (lit.includes('/') && !lit.startsWith('.')) continue;
      const target = path.posix.join(path.posix.dirname(file), lit);
      if (target.startsWith('../') || !fs.existsSync(path.join(repoRoot, target))) continue;
      refs.get(file).add(target);
      visit(target);
    }
  };
  const tests = fs.readdirSync(path.join(repoRoot, 'scripts')).filter((f) => f.endsWith('.test.mjs')).map((f) => `scripts/${f}`);
  return Object.fromEntries(tests.map((t) => {
    visit(t);
    const seen = new Set(refs.get(t));
    for (const f of seen) for (const next of refs.get(f)) seen.add(next); // Set 遍历时会走到新加入的元素
    seen.delete(t);
    return [t, [...seen]];
  }));
}

function parseArgs(argv) {
  const opts = { base: 'origin/main', task: 'task', dryRun: false };
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === '--dry-run') opts.dryRun = true;
    else if (argv[i] === '--base') opts.base = argv[++i];
    else if (argv[i] === '--task') opts.task = argv[++i];
    else return null;
  }
  return opts.base && opts.task ? opts : null;
}

// 与 check-generated.mjs 的 isDirectRun() 同写法：Windows 文件系统不区分大小写。
export function isDirectRun(argv1 = process.argv[1], metaUrl = import.meta.url, platform = process.platform) {
  if (!argv1) return false;
  const a = path.resolve(argv1);
  const b = path.resolve(fileURLToPath(metaUrl));
  return platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
}

/** repoRoot 与 load 只供测试替换。返回退出码。 */
export async function main(argv, { repoRoot = REPO_ROOT, load = loadGo } = {}) {
  const opts = parseArgs(argv);
  if (!opts) {
    console.error('用法：node scripts/test-affected.mjs [--base <ref>] [--task <task 可执行文件>] [--dry-run]');
    return 2;
  }
  let commands;
  try {
    const files = changedFiles(repoRoot, opts.base);
    const { packages, desktopImports } = load(repoRoot);
    const plan = planTests(files, packages, readScriptTests(repoRoot), desktopImports);
    console.log(`test-affected: 相对 ${opts.base} 改动 ${files.length} 个文件`);
    if (plan.unknown.length > 0) {
      console.log(`test-affected: 认不出归属、改跑全部 Go 与脚本测试：${plan.unknown.join('、')}`);
    }
    for (const n of plan.notes) console.log(`test-affected: 注意：${n}`);
    commands = planCommands(plan, opts);
  } catch (err) {
    console.error(`test-affected: ${err.message}`);
    return 1;
  }
  if (commands.length === 0) {
    console.log('test-affected: 没有受影响的测试');
    return 0;
  }

  if (opts.dryRun) {
    for (const c of commands) console.log(`\n==> ${describe(c)}${c.parallel ? '（与上一条同时运行）' : ''}`);
    console.log('\ntest-affected: 仅列出，未运行');
    return 0;
  }
  const failed = await runCommands(commands, repoRoot);
  if (failed.length > 0) {
    console.error(`\ntest-affected: ${failed.length} 组未通过：\n${failed.map((l) => `  ${l}`).join('\n')}`);
    return 1;
  }
  console.log('\ntest-affected: 全部通过');
  return 0;
}

if (isDirectRun()) process.exitCode = await main(process.argv.slice(2));
