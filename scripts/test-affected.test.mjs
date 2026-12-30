import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

import { changedFiles, isDirectRun, parseGoList, planCommands, planTests, runCommands } from './test-affected.mjs';
import { isolatedEnv, isolateProcessEnv } from './test-support.mjs';

// 被测模块在进程内直接 spawn git（继承 process.env），所以先把本进程环境换成隔离环境。
isolateProcessEnv();

const SCRIPT = path.join(path.dirname(fileURLToPath(import.meta.url)), 'test-affected.mjs');
const M = 'example.com/m';
const pkg = (dir, ...imports) => ({ dir, path: `${M}/${dir}`, imports: imports.map((i) => `${M}/${i}`) });
// store <- api <- cmd；web 是带嵌入资源的包
const PACKAGES = [
  pkg('kernel/store'),
  pkg('kernel/api', 'kernel/store'),
  pkg('kernel/cmd', 'kernel/api', 'web'),
  pkg('kernel/other'),
  pkg('kernel/internal/supervisor'),
  pkg('kernel/archtest'),
  pkg('internal/netguard'),
  pkg('web'),
  pkg('gen/go/v1'),
];
const SCRIPT_TESTS = [
  'scripts/check-repo-guards.test.mjs',
  'scripts/helper-scripts.test.mjs',
  'scripts/packaging-linux.test.mjs',
  'scripts/packaging-stage.test.mjs',
];
const ALL = ['scripts/*.test.mjs'];
const ARCHTEST = { cmd: 'go', args: ['test', '-count=1', './kernel/archtest'], parallel: true };
const plan = (...files) => planTests(files, PACKAGES, SCRIPT_TESTS);

test('Go 改动选中所在包、直接导入方与全仓扫描守卫，不含间接导入方', () => {
  const p = plan('kernel/store/store.go');
  assert.deepEqual(p.go, ['internal/netguard', 'kernel/api', 'kernel/archtest', 'kernel/store']);
  assert.equal(p.goAll, false);
  assert.deepEqual([p.scripts, p.tasks, p.desktop, p.unknown], [[], [], false, []]);
});

test('testdata（含其中的 Markdown）与嵌入资源算进所属的包', () => {
  assert.ok(plan('kernel/other/testdata/a/b.json').go.includes('kernel/other'));
  assert.ok(plan('kernel/other/testdata/a.md').go.includes('kernel/other'));
  const web = plan('web/lib/ui.js');
  assert.ok(web.go.includes('web') && web.go.includes('kernel/cmd'));
  assert.deepEqual(web.tasks, ['web:test']);
});

test('只改 Markdown 时没有测试要跑', () => {
  assert.deepEqual(planCommands(plan('README.md', 'docs/a.md', 'kernel/store/README.md')), []);
});

test('go.mod / go.sum 改动运行根模块全部 Go 测试', () => {
  for (const f of ['go.mod', 'go.sum']) {
    const [rest, arch, ...more] = planCommands(plan(f));
    assert.deepEqual(rest.args, ['test', ...PACKAGES.map((p) => `./${p.dir}`).filter((d) => d !== './kernel/archtest').sort()]);
    assert.deepEqual(arch, ARCHTEST);
    assert.deepEqual(more, []);
  }
  // 拿不到包清单时仍跑全部，不能当作没有测试
  assert.deepEqual(planCommands(planTests(['go.mod'], [], [])), [{ cmd: 'go', args: ['test', './...'] }]);
});

test('archtest 不查缓存、与其余 Go 包同时运行，选中的包一个不少', () => {
  const [rest, arch, ...more] = planCommands(plan('kernel/store/store.go'));
  assert.deepEqual(rest, { cmd: 'go', args: ['test', './internal/netguard', './kernel/api', './kernel/store'] });
  assert.deepEqual([arch, more], [ARCHTEST, []]);
});

test('没有选中 archtest 时只有一条普通命令；只选中 archtest 时单独运行', () => {
  const goPlan = (...go) => ({ go, goAll: false, scripts: [], tasks: [], desktop: false, unknown: [] });
  assert.deepEqual(planCommands(goPlan('kernel/store')), [{ cmd: 'go', args: ['test', './kernel/store'] }]);
  assert.deepEqual(planCommands(goPlan('kernel/archtest')), [{ cmd: 'go', args: ARCHTEST.args }]);
});

/** 在子进程里运行 runCommands，返回未通过的命令与完整输出。 */
function runInChild(commands) {
  const code = `import { runCommands } from ${JSON.stringify(pathToFileURL(SCRIPT).href)};
const failed = await runCommands(${JSON.stringify(commands)}, process.cwd());
console.log('FAILED=' + failed.length);`;
  const r = spawnSync(process.execPath, ['--input-type=module', '-e', code], { encoding: 'utf8', env: isolatedEnv() });
  assert.equal(r.status, 0, r.stderr);
  return r.stdout + r.stderr;
}
const js = (code, parallel) => ({ cmd: process.execPath, args: ['-e', code], ...(parallel ? { parallel } : {}) });

test('同时运行的两组任一失败即整体失败，两组的输出都完整显示，后面的命令照常运行', () => {
  // 输出内容运行时才拼出来，避免把回显的命令行当成输出
  const say = (word, status) => `console.log('out-' + '${word}'.toUpperCase()); console.error('err-' + '${word}'.toUpperCase()); process.exitCode = ${status}`;
  for (const [a, b] of [[1, 0], [0, 1], [1, 1], [0, 0]]) {
    const out = runInChild([js(say('first', a)), js(say('second', b), true), js(say('later', 0))]);
    for (const w of ['out-FIRST', 'err-FIRST', 'out-SECOND', 'err-SECOND', 'out-LATER']) assert.ok(out.includes(w), `${a}${b} 缺少 ${w}：${out}`);
    assert.match(out, new RegExp(`FAILED=${a + b}\\b`));
  }
});

test('标了 parallel 的两组确实同时运行；启动不了的命令算失败', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-affected-par-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  // 各自写一个文件再等对方的文件，依次运行时会等到超时
  const meet = (mine, other) => `const fs=require('fs');fs.writeFileSync(${JSON.stringify(path.join(dir, mine))},'');const end=Date.now()+20000;(function w(){if(fs.existsSync(${JSON.stringify(path.join(dir, other))}))return;if(Date.now()>end)process.exit(1);setTimeout(w,20)})()`;
  assert.match(runInChild([js(meet('a', 'b')), js(meet('b', 'a'), true)]), /FAILED=0\b/);
  const out = runInChild([js('0'), { cmd: 'no-such-command-for-test', args: [], parallel: true }]);
  assert.match(out, /无法启动 no-such-command-for-test/);
  assert.match(out, /FAILED=1\b/);
});

test('认不出归属的文件按失败闭环运行全部 Go 与脚本测试', () => {
  for (const f of ['.golangci.yml', 'newdir/data.bin']) {
    const p = plan(f, 'kernel/store/store.go');
    assert.deepEqual(p.unknown, [f]);
    assert.equal(p.goAll, true);
    assert.deepEqual(p.scripts, ALL);
  }
});

test('删除整个包时仍运行全仓扫描守卫', () => {
  assert.deepEqual(plan('kernel/gone/gone.go').go, ['internal/netguard', 'kernel/archtest']);
});

test('脚本与打包改动只选对应的脚本测试，影响面未知时选全部', () => {
  assert.deepEqual(plan('scripts/check-repo-guards.mjs').scripts, ['scripts/check-repo-guards.test.mjs']);
  assert.deepEqual(plan('scripts/packaging-linux.test.mjs').scripts, ['scripts/packaging-linux.test.mjs']);
  assert.deepEqual(plan('scripts/with-suite-lock.ps1').scripts, ['scripts/helper-scripts.test.mjs']);
  assert.deepEqual(plan('packaging/lib/stage.mjs').scripts, SCRIPT_TESTS.slice(2));
  for (const f of ['scripts/test-support.mjs', '.github/workflows/go.yml', 'Taskfile.yml']) {
    assert.deepEqual(plan(f, 'scripts/check-repo-guards.mjs').scripts, ALL, f);
  }
});

test('契约、Python、插件与桌面改动选中各自的检查', () => {
  assert.deepEqual(plan('proto/a.proto').tasks, ['buf:lint', 'buf:breaking', 'generate:check']);
  assert.ok(plan('gen/go/v1/a.pb.go').go.includes('gen/go/v1'));
  assert.deepEqual(plan('sdk/python/a.py').tasks, ['py:lint', 'py:typecheck', 'py:test']);
  const plugin = plan('plugins/sim-echo/a.py');
  assert.deepEqual(plugin.tasks, ['py:lint', 'py:typecheck', 'py:test']);
  assert.ok(plugin.go.includes('kernel/internal/supervisor'));
  const desktop = plan('desktop/internal/proxy/a.go');
  assert.deepEqual(desktop.go, ['internal/netguard', 'kernel/archtest']);
  assert.deepEqual(planCommands(desktop).at(-1), { cmd: 'go', args: ['test', './internal/...'], cwd: 'desktop' });
  assert.deepEqual(plan('probes/p1/main.go').go, ['internal/netguard', 'kernel/archtest']);
});

test('buf:breaking 使用与改动范围相同的基线', () => {
  const cmds = planCommands(plan('proto/a.proto'), { task: '/x/task', base: 'origin/dev' });
  assert.deepEqual(cmds[1], { cmd: '/x/task', args: ['buf:breaking', 'BUF_BREAKING_BASE=origin/dev'] });
});

test('parseGoList 合并三类导入并换算包目录，兼容 CRLF', () => {
  const objs = [
    { ImportPath: M, Module: { Path: M } },
    { ImportPath: `${M}/a`, Module: { Path: M }, Imports: ['x'], TestImports: ['y'], XTestImports: ['z'] },
  ];
  const text = objs.map((o) => `${JSON.stringify(o, null, '\t')}\n`).join('');
  const want = [
    { path: M, dir: '.', imports: [] },
    { path: `${M}/a`, dir: 'a', imports: ['x', 'y', 'z'] },
  ];
  assert.deepEqual(parseGoList(text), want);
  assert.deepEqual(parseGoList(text.replaceAll('\n', '\r\n')), want);
  assert.throws(() => parseGoList(`${JSON.stringify({ ImportPath: 'a' }, null, '\t')}\n`), /所属的模块/);
});

function git(cwd, ...args) {
  const r = spawnSync('git', args, { cwd, encoding: 'utf8', env: isolatedEnv() });
  assert.equal(r.status, 0, `git ${args.join(' ')} 失败: ${r.stderr}`);
}

test('changedFiles 从合并基点算起，含已提交、未提交、未跟踪、删除与重命名两端', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-affected-test-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const write = (f, s) => fs.writeFileSync(path.join(dir, f), s);
  git(dir, 'init', '-q', '-b', 'main');
  for (const f of ['edit.txt', 'gone.txt', 'old.txt', 'same.txt']) write(f, `${f}\n`);
  write('.gitignore', 'ignored.txt\n');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-q', '-m', 'init');
  git(dir, 'checkout', '-q', '-b', 'topic');
  write('committed.txt', 'c\n');
  git(dir, 'rm', '-q', 'gone.txt');
  git(dir, 'mv', 'old.txt', '新 名.txt');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-q', '-m', 'topic');
  // main 之后的新提交不属于本分支的改动
  git(dir, 'checkout', '-q', 'main');
  write('upstream.txt', 'u\n');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-q', '-m', 'upstream');
  git(dir, 'checkout', '-q', 'topic');
  write('edit.txt', 'changed\n');
  write('untracked.txt', 'n\n');
  write('ignored.txt', 'i\n');

  assert.deepEqual(
    changedFiles(dir, 'main'),
    ['committed.txt', 'edit.txt', 'gone.txt', 'old.txt', 'untracked.txt', '新 名.txt'].sort()
  );
  assert.throws(() => changedFiles(dir, 'no-such-ref'), /git merge-base .*失败/);
});

test('用法错误退出码为 2；读取失败退出码为 1，不当作没有改动', () => {
  const run = (...args) => spawnSync(process.execPath, [SCRIPT, ...args], { encoding: 'utf8', env: isolatedEnv() });
  assert.equal(run('--bogus').status, 2);
  assert.equal(run('--base').status, 2);
  const r = run('--base', 'refs/heads/no-such-ref-for-test', '--dry-run');
  assert.equal(r.status, 1, r.stdout);
  assert.match(r.stderr, /merge-base/);
});

test('isDirectRun 在 Windows 上忽略路径大小写', () => {
  const url = pathToFileURL(SCRIPT).href;
  assert.equal(isDirectRun(SCRIPT, url), true);
  assert.equal(isDirectRun(SCRIPT.toUpperCase(), url, 'win32'), true);
  assert.equal(isDirectRun(undefined, url), false);
});
