#!/usr/bin/env node
/**
 * 只运行受本次改动影响的测试（本地提交前用；全量测试由 PR CI 在三个平台上运行）。
 *
 * 改动范围：当前工作区（含未提交与未跟踪文件）相对 `<base>` 与 HEAD 的合并基点（merge-base）的全部差异。
 * 选取规则（planTests）：
 * - Go（根模块）：改动所在的包 + 直接导入它们的包（含只在测试里导入的），再固定加上 ALWAYS_GO：
 *   archtest（依赖方向）与 netguard（拨号静态扫描）会扫描全仓，只跑改动的包发现不了它们守的问题；
 * - scripts/、packaging/、web/、proto/、gen/、Python、desktop/：各自对应的那组检查；
 * - 只改 Markdown：没有测试要跑（断链等由 check-repo-guards.mjs 负责）；
 * - go.mod / go.sum：根模块全部 Go 测试；
 * - 认不出归属的文件：按失败闭环处理，运行根模块全部 Go 测试与全部脚本测试，不会静默跳过。
 * 间接受影响的包、其他平台与 desktop/ 的主程序不在本地范围内，由 PR CI 覆盖。
 *
 * archtest 单独用 -count=1 运行，与其余 Go 包同时进行：它反复扫描全仓，一次运行留下约 128 万条文件访问记录，
 * Go 要逐条核对才能判断缓存能不能用，核对（约 350 秒）远比直接跑（约 50 秒）慢。
 *
 * git 或 go list 失败时直接报错退出：读取失败是 unknown，不是“没有改动”。
 *
 * 用法：node scripts/test-affected.mjs [--base <ref>] [--task <task 可执行文件>] [--dry-run]
 * 退出码：0 通过，1 测试未通过或读取失败，2 用法错误。
 */

import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const ALWAYS_GO = ['kernel/archtest', 'internal/netguard'];
/** 不查测试缓存、单独运行的包（原因见文件头）。 */
const UNCACHED_GO = 'kernel/archtest';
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

/** scripts/ 与 packaging/ 下的一个改动文件对应哪些脚本测试。 */
function scriptTestsFor(file, scriptTests) {
  const all = [ALL_SCRIPT_TESTS];
  if (file.startsWith('packaging/')) {
    const hits = scriptTests.filter((f) => f.startsWith('scripts/packaging-'));
    return hits.length > 0 ? hits : all;
  }
  if (scriptTests.includes(file)) return [file];
  if (/\.(sh|ps1)$/.test(file) && scriptTests.includes('scripts/helper-scripts.test.mjs')) {
    return ['scripts/helper-scripts.test.mjs'];
  }
  const twin = file.replace(/\.mjs$/, '.test.mjs');
  // 没有同名测试的脚本（如 test-support.mjs 是共用夹具）影响面未知，跑全部
  return twin !== file && scriptTests.includes(twin) ? [twin] : all;
}

/**
 * 由改动文件算出要跑的检查（纯函数）。
 * @param {string[]} files 相对仓库根、用 / 分隔的改动文件（含已删除的）
 * @param {{dir: string, path: string, imports: string[]}[]} packages 根模块的包，imports 含测试导入
 * @param {string[]} scriptTests 现有的 scripts/*.test.mjs
 * @returns {{go: string[], goAll: boolean, scripts: string[], tasks: string[], desktop: boolean, unknown: string[]}}
 */
export function planTests(files, packages, scriptTests) {
  const dirs = new Set(packages.map((p) => p.dir));
  const changed = new Set();
  const scripts = new Set();
  const tasks = new Set();
  const unknown = [];
  let guards = false;
  let goAll = false;
  let desktop = false;
  const add = (set, items) => items.forEach((i) => set.add(i));

  for (const file of files) {
    if (file.endsWith('.md') && !file.includes('/testdata/')) continue;
    if (file === 'go.mod' || file === 'go.sum') {
      goAll = true;
      continue;
    }
    if (file.startsWith('desktop/')) {
      desktop = true;
      guards = true;
      continue;
    }
    if (file.startsWith('probes/')) {
      guards = true; // 独立模块，根模块里只有 archtest 检查它们的目录约定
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
    if (file.startsWith('plugins/') && dirs.has('kernel/internal/supervisor')) {
      changed.add('kernel/internal/supervisor'); // 离线端到端测试直接启动 plugins/sim-echo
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

  const go = new Set(changed);
  const changedPaths = new Set(packages.filter((p) => changed.has(p.dir)).map((p) => p.path));
  for (const p of packages) {
    if (p.imports.some((i) => changedPaths.has(i))) go.add(p.dir);
  }
  if (go.size > 0 || guards) add(go, ALWAYS_GO.filter((d) => dirs.has(d)));

  return {
    go: goAll ? packages.map((p) => p.dir).sort() : [...go].sort(),
    goAll,
    scripts: scripts.has(ALL_SCRIPT_TESTS) ? [ALL_SCRIPT_TESTS] : [...scripts].sort(),
    tasks: [...tasks],
    desktop,
    unknown,
  };
}

/** 把计划展开成要执行的命令：按数组顺序依次执行，parallel 为真的与前一条同时执行。 */
export function planCommands(plan, { task = 'task', base = 'origin/main' } = {}) {
  const cmds = [];
  if (plan.scripts.length > 0) cmds.push({ cmd: process.execPath, args: ['--test', ...plan.scripts] });
  for (const t of plan.tasks) {
    cmds.push({ cmd: task, args: t === 'buf:breaking' ? [t, `BUF_BREAKING_BASE=${base}`] : [t] });
  }
  if (plan.goAll && plan.go.length === 0) cmds.push({ cmd: 'go', args: ['test', './...'] }); // 没有包清单时不能当作没有测试
  const cached = plan.go.filter((d) => d !== UNCACHED_GO).map((d) => (d === '.' ? '.' : `./${d}`));
  if (cached.length > 0) cmds.push({ cmd: 'go', args: ['test', ...cached] });
  if (cached.length < plan.go.length) {
    cmds.push({ cmd: 'go', args: ['test', '-count=1', `./${UNCACHED_GO}`], ...(cached.length > 0 ? { parallel: true } : {}) });
  }
  // 主程序 desktop/cmd 在 Linux 上需要系统 WebKit / GTK，交给 desktop.yml
  if (plan.desktop) cmds.push({ cmd: 'go', args: ['test', './internal/...'], cwd: 'desktop' });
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
    const child = spawn(cmd, args, {
      cwd: path.join(repoRoot, cwd ?? '.'),
      stdio: capture ? ['ignore', 'pipe', 'pipe'] : 'inherit',
    });
    let error = null;
    child.stdout?.on('data', (d) => chunks.push(d));
    child.stderr?.on('data', (d) => chunks.push(d));
    child.on('error', (err) => { error = err; });
    child.on('close', (status) => {
      if (capture) {
        console.log(`\n==> ${describe(command)}`);
        process.stdout.write(Buffer.concat(chunks));
      }
      if (error) console.error(`test-affected: 无法启动 ${cmd}：${error.message}`);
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

function goPackages(repoRoot) {
  // -e：某个包暂时编译不过时仍列出其余的包，错误留给随后的 go test 报出
  const fields = 'ImportPath,Module,Imports,TestImports,XTestImports';
  return parseGoList(capture('go', ['list', '-e', `-json=${fields}`, './...'], repoRoot));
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

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  if (!opts) {
    console.error('用法：node scripts/test-affected.mjs [--base <ref>] [--task <task 可执行文件>] [--dry-run]');
    return 2;
  }
  const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
  let commands;
  try {
    const files = changedFiles(repoRoot, opts.base);
    const scriptTests = fs
      .readdirSync(path.join(repoRoot, 'scripts'))
      .filter((f) => f.endsWith('.test.mjs'))
      .map((f) => `scripts/${f}`);
    const plan = planTests(files, goPackages(repoRoot), scriptTests);
    console.log(`test-affected: 相对 ${opts.base} 改动 ${files.length} 个文件`);
    if (plan.unknown.length > 0) {
      console.log(`test-affected: 认不出归属、改跑全部 Go 与脚本测试：${plan.unknown.join('、')}`);
    }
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

if (isDirectRun()) process.exitCode = await main();
