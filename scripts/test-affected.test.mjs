import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

import { HIDDEN_GO, SCRIPT_READS, changedFiles, isDirectRun, parseGoList, planCommands, planTests, readScriptTests } from './test-affected.mjs';
import { isolatedEnv, isolateProcessEnv } from './test-support.mjs';

// 被测模块在进程内直接 spawn git（继承 process.env），所以先把本进程环境换成隔离环境。
isolateProcessEnv();

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const SCRIPT = path.join(REPO, 'scripts', 'test-affected.mjs');
const M = 'example.com/m';
const pkg = (dir, ...imports) => ({ dir, path: `${M}/${dir}`, imports: imports.map((i) => `${M}/${i}`) });
// store <- api <- cmd；web 是带嵌入资源的包
const PACKAGES = [
  pkg('kernel/store'),
  pkg('kernel/api', 'kernel/store'),
  pkg('kernel/cmd/duohelm', 'kernel/api', 'web', 'kernel/internal/supervisor'),
  pkg('kernel/other'),
  pkg('kernel/internal/supervisor'),
  pkg('kernel/archtest'),
  pkg('internal/netguard'),
  pkg('internal/pyenv'),
  pkg('web'),
  pkg('gen/go/v1'),
  pkg('gateway/internal/host'),
  pkg('gateway/cmd/duohelm-gateway', 'gateway/internal/host'),
];
const SCRIPT_TESTS = {
  'scripts/check-repo-guards.test.mjs': ['scripts/check-repo-guards.mjs'],
  'scripts/helper-scripts.test.mjs': ['scripts/test-support.mjs'],
  'scripts/nightly.test.mjs': ['scripts/nightly.mjs', 'scripts/check-repo-guards.mjs'],
  'scripts/packaging-linux.test.mjs': ['packaging/lib/stage.mjs'],
  'scripts/packaging-stage.test.mjs': ['packaging/lib/stage.mjs'],
};
const SIM_ECHO = ['gateway/cmd/duohelm-gateway', 'gateway/internal/host', 'internal/pyenv', 'kernel/cmd/duohelm', 'kernel/internal/supervisor'];
const ALL = ['scripts/*.test.mjs'];
const ARCHTEST = { cmd: 'go', args: ['test', '-count=1', './kernel/archtest'], parallel: true };
const DESKTOP = { cmd: 'go', args: ['test', '-count=1', './internal/...'], cwd: 'desktop' };
const plan = (...files) => planTests(files, PACKAGES, SCRIPT_TESTS, [`${M}/web`, 'fmt']);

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
  assert.ok(web.go.includes('web') && web.go.includes('kernel/cmd/duohelm'));
  assert.deepEqual(web.tasks, ['web:test']);
});

test('docs/ 与根目录的 Markdown 没有测试要跑，其余 Markdown 按所在目录选取', () => {
  assert.deepEqual(planCommands(plan('README.md', 'docs/a.md', 'docs/subsystems/b.md')), []);
  // 迁移登记（store/migrations/README.md）由直接导入 store 的包读取并断言
  assert.deepEqual(plan('kernel/store/migrations/README.md').go, plan('kernel/store/store.go').go);
  for (const f of ['probes/README.md', 'probes/p1/README.md']) assert.deepEqual(plan(f).go, ['internal/netguard', 'kernel/archtest'], f);
  assert.deepEqual(plan('packaging/README.md').scripts, ['scripts/packaging-linux.test.mjs', 'scripts/packaging-stage.test.mjs']);
});

test('go.mod / go.sum 改动运行根模块全部 Go 测试与 desktop 测试', () => {
  for (const f of ['go.mod', 'go.sum']) {
    const [rest, arch, ...more] = planCommands(plan(f));
    assert.deepEqual(rest.args, ['test', ...PACKAGES.map((p) => `./${p.dir}`).filter((d) => d !== './kernel/archtest').sort()]);
    assert.deepEqual(arch, ARCHTEST);
    assert.deepEqual(more, [DESKTOP]);
  }
});

test('包清单为空或缺少写死的包时报错，不当作没有测试', () => {
  assert.throws(() => planTests(['go.mod'], [], {}), /包清单里没有 .*kernel\/archtest/);
  for (const dir of ['kernel/archtest', 'internal/netguard', ...SIM_ECHO]) {
    assert.throws(() => planTests(['kernel/store/a.go'], PACKAGES.filter((p) => p.dir !== dir), {}), new RegExp(`没有 ${dir}`));
  }
});

test('archtest 不查缓存、与其余 Go 包同时运行，选中的包一个不少', () => {
  const [rest, arch, ...more] = planCommands(plan('kernel/store/store.go'));
  assert.deepEqual(rest, { cmd: 'go', args: ['test', './internal/netguard', './kernel/api', './kernel/store'] });
  assert.deepEqual([arch, more], [ARCHTEST, []]);
});

test('没有选中 archtest 时只有一条普通命令；只选中 archtest 时单独运行', () => {
  const goPlan = (...go) => ({ go, uncached: go.filter((d) => d === 'kernel/archtest'), scripts: [], tasks: [], desktop: false });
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

test('直接抛出的启动失败只算这一条，后面的命令照常运行', () => {
  const out = runInChild([js('a\0b'), js("console.log('out-' + 'later'.toUpperCase())")]);
  assert.match(out, /无法启动/);
  assert.match(out, /out-LATER/);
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
  assert.deepEqual(plan('scripts/nightly.mjs').scripts, ['scripts/nightly.test.mjs']);
  // 被其他脚本导入的，连同导入方的测试一起选
  assert.deepEqual(plan('scripts/check-repo-guards.mjs').scripts, ['scripts/check-repo-guards.test.mjs', 'scripts/nightly.test.mjs']);
  assert.deepEqual(plan('scripts/packaging-linux.test.mjs').scripts, ['scripts/packaging-linux.test.mjs']);
  assert.deepEqual(plan('scripts/with-suite-lock.ps1').scripts, ['scripts/helper-scripts.test.mjs']);
  assert.deepEqual(plan('packaging/lib/stage.mjs').scripts, ['scripts/packaging-linux.test.mjs', 'scripts/packaging-stage.test.mjs']);
  for (const f of ['scripts/test-support.mjs', '.github/workflows/go.yml', 'Taskfile.yml']) {
    assert.deepEqual(plan(f, 'scripts/check-repo-guards.mjs').scripts, ALL, f);
  }
});

test('契约、Python、插件与桌面改动选中各自的检查', () => {
  assert.deepEqual(plan('proto/a.proto').tasks, ['buf:lint', 'buf:breaking', 'generate:check']);
  assert.ok(plan('gen/go/v1/a.pb.go').go.includes('gen/go/v1'));
  for (const f of ['sdk/python/a.py', 'plugins/sim-echo/a.py']) assert.deepEqual(plan(f).tasks, ['py:lint', 'py:typecheck', 'py:test'], f);
  const desktop = plan('desktop/internal/proxy/a.go');
  assert.deepEqual(desktop.go, ['internal/netguard', 'kernel/archtest']);
  assert.deepEqual(planCommands(desktop).at(-1), DESKTOP);
  assert.deepEqual(desktop.notes, []);
  assert.match(plan('desktop/cmd/duohelm-desktop/main.go').notes.join(), /只由 PR CI 测试/);
  assert.match(plan('probes/p1/main.go').notes.join(), /手动运行/);
  assert.deepEqual(plan('probes/p1/main.go').go, ['internal/netguard', 'kernel/archtest']);
});

test('插件与 Python 改动选中全部 sim-echo 端到端包，网关改动选中构建它的包，都不用测试缓存', () => {
  for (const f of ['plugins/sim-echo/a.py', 'sdk/python/a.py', 'gen/python/a.py']) {
    const p = plan(f);
    for (const d of SIM_ECHO) assert.ok(p.go.includes(d), `${f} 漏选 ${d}`);
    const go = planCommands(p).filter((c) => c.cmd === 'go' && !c.cwd);
    assert.deepEqual(go.at(-1).args, ['test', '-count=1', ...[...SIM_ECHO, 'kernel/archtest'].sort().map((d) => `./${d}`)], f);
    assert.deepEqual(go[0].args, ['test', './internal/netguard'], f);
  }
  const gw = plan('gateway/internal/host/host.go');
  assert.deepEqual(gw.uncached, ['kernel/archtest', 'kernel/cmd/duohelm']);
  assert.ok(gw.go.includes('gateway/cmd/duohelm-gateway'));
});

test('desktop 直接导入或在子进程里构建的根模块包改动时也跑 desktop 测试', () => {
  for (const f of ['web/lib/ui.js', 'kernel/cmd/duohelm/main.go']) assert.deepEqual(planCommands(plan(f)).at(-1), DESKTOP, f);
  assert.equal(plan('kernel/other/a.go').desktop, false);
});

/** 真实仓库里 dirs 下匹配 re 的文件。 */
function repoFiles(re, ...dirs) {
  const skip = new Set(['node_modules', '.venv', 'testdata']);
  const walk = (d) => fs.readdirSync(path.join(REPO, d), { withFileTypes: true }).flatMap((e) => {
    if (e.isDirectory()) return skip.has(e.name) ? [] : walk(`${d}/${e.name}`);
    return re.test(e.name) ? [`${d}/${e.name}`] : [];
  });
  return dirs.flatMap(walk);
}
const read = (f) => fs.readFileSync(path.join(REPO, f), 'utf8');

test('改动 Go 测试或脚本测试时加选本文件，它负责发现漏登记', () => {
  const self = 'scripts/test-affected.test.mjs';
  const select = (f) => planTests([f], PACKAGES, { ...SCRIPT_TESTS, [self]: ['scripts/test-affected.mjs'] }).scripts;
  for (const f of ['kernel/other/a_test.go', 'gateway/internal/host/a_test.go', 'internal/netguard/a_test.go', 'desktop/internal/proxy/a_test.go']) {
    assert.deepEqual(select(f), [self], f);
  }
  assert.deepEqual(select('scripts/packaging-linux.test.mjs'), ['scripts/packaging-linux.test.mjs', self]);
  assert.deepEqual(select('kernel/other/a.go'), []);
});

// 下面两个用例按固定写法查找，换一种写法拼路径就发现不了：Go 只认 "../plugins…"、"..", "plugins" 与 "go", "build"；
// 脚本测试只认 path.join(REPO | ROOT | REPO_ROOT, '字面量'…) 与 repoRoot: REPO。
test('真实仓库：启动 plugins/ 或在子进程里构建别的包的 Go 测试都已登记', () => {
  const hiddenFor = (file) => HIDDEN_GO.filter((h) => h.re.test(file)).flatMap((h) => h.dirs);
  const plugins = new Set();
  const builders = new Set();
  for (const f of repoFiles(/_test\.go$/, 'kernel', 'gateway', 'internal', 'desktop')) {
    const src = read(f);
    const dir = path.posix.dirname(f);
    if (/"(\.\.\/)+plugins\b|"\.\.", "plugins"/.test(src)) plugins.add(dir);
    if (!/"go", "build"/.test(src)) continue;
    for (const [, target] of src.matchAll(/"\.\/([\w/-]+)"/g)) {
      builders.add(dir);
      if (dir.startsWith('desktop/')) assert.equal(plan(`${target}/main.go`).desktop, true, `${f} 构建 ${target}，改动它时没有选中 desktop 测试`);
      else if (target !== dir) assert.ok(hiddenFor(`${target}/main.go`).includes(dir), `${f} 构建 ${target}，没有登记到 HIDDEN_GO`);
    }
  }
  assert.deepEqual([...plugins].sort(), SIM_ECHO);
  assert.deepEqual([...builders].sort(), ['desktop/internal/proxy', 'kernel/cmd/duohelm']);
  for (const f of ['plugins/sim-echo/a.py', 'sdk/python/a.py', 'gen/python/a.py']) assert.deepEqual(hiddenFor(f), SIM_ECHO, f);
});

test('真实仓库：改动脚本会选中导入方的测试，脚本测试读取的其他目录都已登记', () => {
  const real = readScriptTests(REPO);
  // 用真实的包目录，否则属于某个包的路径会被当成认不出归属而选中全部，掩盖漏登记
  const dirs = new Set(repoFiles(/\.go$/, 'kernel', 'gateway', 'internal', 'web', 'gen').map((f) => path.posix.dirname(f)));
  const packages = [...dirs].map((d) => pkg(d));
  const select = (f) => planTests([f], packages, real).scripts;
  const t = (...names) => names.map((n) => `scripts/${n}.test.mjs`);
  for (const [script, want] of [
    ['scripts/check-repo-guards.mjs', t('check-repo-guards', 'generate-proto', 'nightly-audit', 'packaging-release')],
    ['scripts/check-commit-messages.mjs', t('check-commit-messages', 'nightly-audit', 'test-isolation')],
    ['internal/updatecli/builtin/builtin.go', t('packaging-channel', 'packaging-release', 'packaging-release-ci')],
    ['desktop/cmd/duohelm-desktop/config.go', t('packaging-macos')],
    ['plugins/sim-echo/pyproject.toml', t('packaging-stage', 'packaging-channel')],
    ['internal/update/cmd/new/main.go', t('packaging-verify')],
    ['probes/p99/main.go', t('packaging-verify')],
  ]) {
    const got = select(script);
    for (const w of want) assert.ok(got.includes(w), `${script} 漏选 ${w}`);
    assert.notDeepEqual(got, ALL, script);
  }

  let checked = 0;
  for (const [file, reads] of Object.entries(SCRIPT_READS)) {
    assert.ok(real[file], `${file} 不存在`);
    for (const p of reads) assert.ok(fs.existsSync(path.join(REPO, p)), `${p} 不存在`);
  }
  for (const file of Object.keys(real)) {
    if (file.startsWith('scripts/packaging-') && /repoRoot: REPO\b/.test(read(file))) assert.ok(select('plugins/sim-echo/a.py').includes(file), `${file} 会暂存插件源码，没有登记 plugins/`);
    for (const [, args] of read(file).matchAll(/path\.join\((?:REPO|ROOT|REPO_ROOT), ((?:'[^']+'(?:, )?)+)\)/g)) {
      const target = [...args.matchAll(/'([^']+)'/g)].map((m) => m[1]).join('/');
      const changed = fs.statSync(path.join(REPO, target)).isDirectory() ? `${target}/x` : target;
      const got = select(changed);
      checked += 1;
      assert.ok(got.includes(file) || got.includes(ALL[0]), `${file} 读取 ${target}，改动它时没有被选中`);
    }
  }
  assert.ok(checked >= 10, `只核对了 ${checked} 处，提取写法可能已经失效`);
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

test('有测试未通过或 go list 失败时进程退出码为 1，全部通过为 0', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-affected-exit-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  fs.mkdirSync(path.join(dir, 'scripts'));
  const write = (body) => fs.writeFileSync(path.join(dir, 'scripts', 'a.test.mjs'), body);
  write('');
  git(dir, 'init', '-q', '-b', 'main');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-q', '-m', 'init');
  const run = (load) => {
    const code = `import { main } from ${JSON.stringify(pathToFileURL(SCRIPT).href)};
process.exitCode = await main(['--base', 'main'], { repoRoot: ${JSON.stringify(dir)}, load: () => { ${load} } });`;
    // 去掉 NODE_TEST_CONTEXT，否则里层的 node --test 会当成嵌套运行而直接跳过
    return spawnSync(process.execPath, ['--input-type=module', '-e', code], { encoding: 'utf8', env: isolatedEnv({ NODE_TEST_CONTEXT: undefined }) });
  };
  const ok = `return { packages: ${JSON.stringify(PACKAGES)}, desktopImports: [] };`;
  write("import test from 'node:test';\ntest('x', () => {});\n");
  let r = run(ok);
  assert.equal(r.status, 0, r.stderr);
  assert.match(r.stdout, /全部通过/);
  write("import test from 'node:test';\ntest('x', () => { throw new Error('x'); });\n");
  r = run(ok);
  assert.equal(r.status, 1, r.stdout);
  assert.match(r.stderr, /1 组未通过/);
  r = run("throw new Error('go list 失败');");
  assert.equal(r.status, 1, r.stdout);
  assert.match(r.stderr, /go list 失败/);
});

test('isDirectRun 在 Windows 上忽略路径大小写', () => {
  const url = pathToFileURL(SCRIPT).href;
  assert.equal(isDirectRun(SCRIPT, url), true);
  assert.equal(isDirectRun(SCRIPT.toUpperCase(), url, 'win32'), true);
  assert.equal(isDirectRun(undefined, url), false);
});
