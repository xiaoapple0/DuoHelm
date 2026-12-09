/**
 * scripts/with-suite-lock.* 与 scripts/new-worktree.* 的行为测试。
 *
 * 每个用例都在系统临时目录的沙箱中运行（自定义锁路径 / 临时 git 仓库），不触碰本仓库的
 * .git 或真实锁。bash 在 Windows 上取 Git for Windows 自带的 bash.exe（避开 System32 下的
 * WSL bash），可用 DUOHELM_BASH 覆盖；PowerShell 在 Windows 用 powershell.exe，其他平台用 pwsh。
 * 找不到对应 shell 或它无法运行（试跑 exit 0 失败）时该组用例标记为 skip，而不是静默通过或成片报错。
 */
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { isolatedEnv, isolateProcessEnv } from './test-support.mjs';

const SCRIPTS_DIR = path.dirname(fileURLToPath(import.meta.url));
const NODE = process.execPath;

/** 与 findPowerShell 对称：文件存在不够，必须真的能跑起来，否则整组用例 skip。 */
function runsBash(exe) {
  return spawnSync(exe, ['-c', 'exit 0'], { encoding: 'utf8' }).status === 0;
}

function findGitBash() {
  if (process.env.DUOHELM_BASH) return runsBash(process.env.DUOHELM_BASH) ? process.env.DUOHELM_BASH : null;
  if (process.platform !== 'win32') return runsBash('bash') ? 'bash' : null;
  const res = spawnSync('git', ['--exec-path'], { encoding: 'utf8' });
  if (res.status !== 0) return null;
  let dir = path.resolve(res.stdout.trim());
  for (let i = 0; i < 5; i++) {
    const candidate = path.join(dir, 'bin', 'bash.exe');
    if (fs.existsSync(candidate)) return runsBash(candidate) ? candidate : null;
    dir = path.dirname(dir);
  }
  return null;
}

function findPowerShell() {
  const exe = process.platform === 'win32' ? 'powershell.exe' : 'pwsh';
  const res = spawnSync(exe, ['-NoProfile', '-Command', 'exit 0'], { encoding: 'utf8' });
  return res.status === 0 ? exe : null;
}

const BASH = findGitBash();
const POWERSHELL = findPowerShell();
// CI 设置 DUOHELM_REQUIRE_SHELLS=bash,powershell：承诺覆盖的 shell 缺失时报错，而不是整组 skip
const REQUIRED_SHELLS = (process.env.DUOHELM_REQUIRE_SHELLS ?? '').split(',').map((s) => s.trim()).filter(Boolean);
// 选定 shell（会读 DUOHELM_BASH）之后，本进程及其全部子进程都使用隔离环境，见 test-support.mjs
isolateProcessEnv();

/** 每种 shell 的调用方式。 */
const SHELLS = [
  {
    kind: 'bash',
    exe: BASH,
    ext: 'sh',
    argv: (script, args) => [script, ...args],
  },
  {
    kind: 'powershell',
    exe: POWERSHELL,
    ext: 'ps1',
    argv: (script, args) => ['-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', script, ...args],
  },
];

function makeTempDir(t, prefix) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  defer(t, () => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

/**
 * 每个测试一个清理栈，后注册的先执行，单步出错不影响其余步骤。
 * 直接用多个 t.after 不行：断言失败时，先注册的“删临时目录”会因锁文件仍被套件独占而抛错，
 * 后面“放行套件”的清理就不再执行，持锁进程一直不退出，整个测试进程挂到 CI 超时。
 */
const cleanupStacks = new WeakMap();
function defer(t, fn) {
  let stack = cleanupStacks.get(t);
  if (!stack) {
    stack = [];
    cleanupStacks.set(t, stack);
    t.after(async () => {
      const errors = [];
      while (stack.length) {
        try {
          await stack.pop()();
        } catch (err) {
          errors.push(err);
        }
      }
      if (errors.length) throw errors[0];
    });
  }
  stack.push(fn);
}

function scriptEnv(extra) {
  return isolatedEnv(extra);
}

function runScript(shell, name, args, { cwd, env } = {}) {
  const script = path.join(SCRIPTS_DIR, `${name}.${shell.ext}`);
  return spawnSync(shell.exe, shell.argv(script, args), {
    cwd: cwd ?? SCRIPTS_DIR,
    env: scriptEnv(env),
    encoding: 'utf8',
    timeout: 60_000,
  });
}

async function waitFor(predicate, timeoutMs, what) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error(`timed out waiting for ${what}`);
}

const IS_WINDOWS = process.platform === 'win32';

/**
 * 在锁内运行的“套件”：把自己的 pid 写进 pidFile，然后一直运行到 releaseFile 出现。
 * 用文件而不是 -e 代码传路径：Git Bash 会改写 -e 字符串里的反斜杠。
 */
function writeSuiteJs(dir) {
  const js = path.join(dir, 'suite.js');
  fs.writeFileSync(
    js,
    "const fs = require('fs');\n" +
      'const [pidFile, release] = process.argv.slice(2);\n' +
      'fs.writeFileSync(pidFile, String(process.pid));\n' +
      'const t = setInterval(() => { if (fs.existsSync(release)) { clearInterval(t); } }, 50);\n'
  );
  return js;
}

function isAlive(pid) {
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return err.code === 'EPERM';
  }
}

/** 强制结束整棵进程树（模拟崩溃 / 被外部杀掉），不给任何清理机会。 */
function killTree(child) {
  if (IS_WINDOWS) spawnSync('taskkill', ['/F', '/T', '/PID', String(child.pid)], { stdio: 'ignore' });
  else process.kill(-child.pid, 'SIGKILL');
}

/**
 * 启动一个持锁的包装脚本，等到锁内的套件进程真正开始运行。
 * 返回 { wrapper, suitePid, release() }；release 会放行套件并等它与包装脚本退出。
 */
async function startHolder(t, shell, lockFile, extraEnv = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-holder-'));
  const pidFile = path.join(dir, 'suite.pid');
  const releaseFile = path.join(dir, 'release');
  const script = path.join(SCRIPTS_DIR, `with-suite-lock.${shell.ext}`);
  const wrapper = spawn(shell.exe, shell.argv(script, ['--', NODE, writeSuiteJs(dir), pidFile, releaseFile]), {
    env: scriptEnv({ DUOHELM_SUITE_LOCK: lockFile, ...extraEnv }),
    stdio: 'ignore',
    // Linux：独立进程组，killTree 才能一次杀掉整组
    detached: !IS_WINDOWS,
  });
  const wrapperExit = new Promise((resolve) => wrapper.on('exit', (code) => resolve(code)));
  let suitePid = null;
  const release = async () => {
    fs.writeFileSync(releaseFile, '');
    if (suitePid === null) return;
    await waitFor(() => !isAlive(suitePid), 15_000, 'the suite to exit').catch(() => {
      try {
        process.kill(suitePid, 'SIGKILL');
      } catch {
        // 已退出
      }
    });
  };
  // 先登记清理再等待：套件没能启动时也要结束包装脚本，否则它会一直挂着
  defer(t, () => fs.rmSync(dir, { recursive: true, force: true }));
  defer(t, async () => {
    await release();
    if (wrapper.exitCode === null && wrapper.signalCode === null) killTree(wrapper);
  });
  await waitFor(() => fs.existsSync(pidFile) && fs.readFileSync(pidFile, 'utf8').length > 0, 30_000, 'the suite to start inside the lock');
  suitePid = Number(fs.readFileSync(pidFile, 'utf8'));
  return { wrapper, wrapperExit, suitePid, release };
}

function runWaiter(shell, lockFile, wait) {
  return runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(0)'], {
    env: { DUOHELM_SUITE_LOCK: lockFile, DUOHELM_SUITE_LOCK_WAIT: String(wait) },
  });
}

const TOKEN_RE = /^[0-9a-f]{32}$/;
// 合法格式的令牌（32 位小写十六进制）；T_FORGED 与锁文件里的令牌不同
const T1 = 'a1b2c3d4e5f60718293a4b5c6d7e8f90';
const T_FORGED = 'f0e1d2c3b4a5968778695a4b3c2d1e0f';

function readLockText(lockFile) {
  return fs.readFileSync(lockFile, 'utf8').replace(/\r/g, '');
}

function readToken(lockFile) {
  const m = /^token=(.*)$/m.exec(readLockText(lockFile));
  return m ? m[1] : null;
}

/** 嵌套测试用的小脚本：写成文件而不是 -e，Git Bash 会改写 -e 字符串里的反斜杠。 */
function writeNestHelpers(t) {
  const dir = makeTempDir(t, 'duohelm-nest-');
  const leaf = path.join(dir, 'leaf.js');
  fs.writeFileSync(
    leaf,
    [
      "const fs = require('fs');",
      "const cp = require('child_process');",
      'const [mode, arg] = process.argv.slice(2);',
      "if (mode === 'exit') process.exit(Number(arg));",
      "if (mode === 'print') {",
      "  process.stdout.write('HELD=' + (process.env.DUOHELM_SUITE_LOCK_HELD || '') + '\\n');",
      '  process.exit(0);',
      '}',
      "if (mode === 'blocked') {",
      "  // 第三方：不带 DUOHELM_SUITE_LOCK_*，只指向同一把锁、wait=0，必须被挡住",
      "  const plan = JSON.parse(fs.readFileSync(arg, 'utf8'));",
      '  const env = {};',
      "  for (const [k, v] of Object.entries(process.env)) if (!k.startsWith('DUOHELM_SUITE_LOCK')) env[k] = v;",
      "  env.DUOHELM_SUITE_LOCK = plan.lock;",
      "  env.DUOHELM_SUITE_LOCK_WAIT = '0';",
      "  const r = cp.spawnSync(plan.exe, plan.argv, { env, encoding: 'utf8' });",
      '  if (r.status === 1 && /Timed out/.test(r.stderr)) process.exit(0);',
      "  console.error('third party was not blocked: status=' + r.status + ' stderr=' + r.stderr);",
      '  process.exit(9);',
      '}',
      'process.exit(98);',
      '',
    ].join('\n')
  );
  const relay = path.join(dir, 'relay.js');
  fs.writeFileSync(
    relay,
    [
      "const cp = require('child_process');",
      'const [lock, exe, ...argv] = process.argv.slice(2);',
      "const r = cp.spawnSync(exe, argv, { stdio: 'inherit', env: { ...process.env, DUOHELM_SUITE_LOCK: lock } });",
      'process.exit(r.status === null ? 99 : r.status);',
      '',
    ].join('\n')
  );
  return { dir, leaf, relay };
}

function wrapperInvocation(shell, command) {
  const script = path.join(SCRIPTS_DIR, `with-suite-lock.${shell.ext}`);
  return { exe: shell.exe, argv: shell.argv(script, ['--', ...command]) };
}

/**
 * 从外到内依次嵌套 levels（{ shell, lock }）里的包装脚本，最内层执行 node leaf.js <leafArgs>。
 * 每一层经 relay.js 设置自己的 DUOHELM_SUITE_LOCK，其余环境（含 DUOHELM_SUITE_LOCK_HELD）原样继承。
 * 默认 wait=3：旧代码必定在内层超时失败；修复后断言“从未进入等待循环”，不做墙钟断言。
 */
function nestedRun(helpers, levels, leafArgs, env = {}) {
  let command = [NODE, helpers.leaf, ...leafArgs];
  for (let i = levels.length - 1; i >= 1; i--) {
    const inv = wrapperInvocation(levels[i].shell, command);
    command = [NODE, helpers.relay, levels[i].lock, inv.exe, ...inv.argv];
  }
  return runScript(levels[0].shell, 'with-suite-lock', ['--', ...command], {
    env: { DUOHELM_SUITE_LOCK: levels[0].lock, DUOHELM_SUITE_LOCK_WAIT: '3', ...env },
  });
}

function heldOf(res) {
  const m = /^HELD=(.*)$/m.exec(res.stdout.replace(/\r/g, ''));
  assert.ok(m, `no HELD= line in stdout=${res.stdout} stderr=${res.stderr}`);
  return m[1];
}

function assertDirect(res, what) {
  assert.equal(res.status, 0, `${what}: ${res.stderr}`);
  assert.doesNotMatch(res.stderr, /Waiting for suite lock/, `${what} must pass straight through, not wait`);
}

function runNestedWaiter(shell, helpers, lockFile, held, wait = 1) {
  return runScript(shell, 'with-suite-lock', ['--', NODE, helpers.leaf, 'exit', '0'], {
    env: { DUOHELM_SUITE_LOCK: lockFile, DUOHELM_SUITE_LOCK_WAIT: String(wait), DUOHELM_SUITE_LOCK_HELD: held },
  });
}

const HAS_FLOCK = !IS_WINDOWS && Boolean(BASH) && spawnSync(BASH, ['-c', 'command -v flock'], { encoding: 'utf8' }).status === 0;
const FAKE_HOLDER_SKIP = IS_WINDOWS || HAS_FLOCK ? false : 'needs flock to hold the lock';

/**
 * “裸持有者”：不经包装脚本占住锁，锁文件内容完全由测试决定（用来伪造令牌行、旧格式、非法格式）。
 * Windows：测试进程自己以写方式打开并保持，包装脚本的“只共享读”打开因此得到 sharing violation。
 * 其他系统：一个 bash 子进程对锁文件 flock 后写入内容并等待。
 */
async function startFakeHolder(t, lockFile, content) {
  if (IS_WINDOWS) {
    const fd = fs.openSync(lockFile, 'w');
    defer(t, () => fs.closeSync(fd));
    fs.writeSync(fd, content);
    return;
  }
  const dir = makeTempDir(t, 'duohelm-fakeholder-');
  const contentFile = path.join(dir, 'content');
  const readyFile = path.join(dir, 'ready');
  const releaseFile = path.join(dir, 'release');
  const holdSh = path.join(dir, 'hold.sh');
  fs.writeFileSync(contentFile, content);
  fs.writeFileSync(
    holdSh,
    [
      'exec 9<>"$1"',
      'flock -n 9 || exit 1',
      'cat "$2" >"$1"',
      ': >"$3"',
      'while [ ! -e "$4" ]; do sleep 0.1; done',
      '',
    ].join('\n')
  );
  const child = spawn(BASH, [holdSh, lockFile, contentFile, readyFile, releaseFile], { stdio: 'ignore' });
  const exited = new Promise((resolve) => child.on('exit', resolve));
  defer(t, async () => {
    fs.writeFileSync(releaseFile, '');
    const timer = setTimeout(() => child.kill('SIGKILL'), 5_000);
    await exited;
    clearTimeout(timer);
  });
  await waitFor(() => fs.existsSync(readyFile), 15_000, 'the fake holder to take the lock');
}

test('shells required by DUOHELM_REQUIRE_SHELLS are available', () => {
  const missing = REQUIRED_SHELLS.filter((kind) => !SHELLS.find((s) => s.kind === kind)?.exe);
  assert.deepEqual(missing, [], `required shells not runnable: ${missing.join(', ')}`);
});

for (const shell of SHELLS) {
  const skip = shell.exe ? false : `${shell.kind} not available`;
  // Windows 上 with-suite-lock.sh 只是转交 with-suite-lock.ps1，令牌判定的互斥用例由 [powershell] 那组覆盖；
  // 跳过重复的一份，控制 CI（15 分钟上限）里整组脚本测试的耗时。嵌套直通仍对四种 shell 组合各跑一遍。
  const skipViaPs = skip || (shell.kind === 'bash' && IS_WINDOWS ? 'on Windows the bash entry only forwards to with-suite-lock.ps1, covered by the [powershell] case' : false);

  test(`[${shell.kind}] with-suite-lock passes through the wrapped command's exit code and releases the lock`, { skip }, (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const res = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(3)'], {
      env: { DUOHELM_SUITE_LOCK: lockFile },
    });
    assert.equal(res.status, 3, res.stderr);
    const again = runWaiter(shell, lockFile, 0);
    assert.equal(again.status, 0, `the lock must be free after the command exits: ${again.stderr}`);
  });

  test(`[${shell.kind}] with-suite-lock exits 2 with usage when no command is given`, { skip }, (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    for (const args of [[], ['--']]) {
      const res = runScript(shell, 'with-suite-lock', args, { env: { DUOHELM_SUITE_LOCK: lockFile } });
      assert.equal(res.status, 2, `args=${JSON.stringify(args)} stderr=${res.stderr}`);
      assert.match(res.stderr, /Usage:/);
    }
    assert.equal(fs.existsSync(lockFile), false);
  });

  test(`[${shell.kind}] with-suite-lock falls back to a lock in the current directory outside a git repository`, { skip }, (t) => {
    const outside = makeTempDir(t, 'duohelm-nogit-');
    const expected = path.join(outside, 'duohelm-suite.lock');
    // 用相对路径探测：被包装命令继承 cwd；Git Bash 会改写参数中的反斜杠
    const probe = "process.exit(require('fs').existsSync('duohelm-suite.lock') ? 0 : 9)";
    const res = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', probe], {
      cwd: outside,
      env: { DUOHELM_SUITE_LOCK: undefined, GIT_CEILING_DIRECTORIES: path.dirname(outside) },
    });
    assert.equal(res.status, 0, `expected the lock at ${expected}; stderr=${res.stderr}`);
  });

  test(`[${shell.kind}] with-suite-lock fails fast when the lock file cannot be created`, { skip }, (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'missing-dir', 'suite.lock');
    const started = Date.now();
    const res = runWaiter(shell, lockFile, 30);
    assert.equal(res.status, 1, res.stderr);
    assert.match(res.stderr, /Cannot open suite lock file/);
    assert.ok(Date.now() - started < 20_000, 'must not wait for the timeout');
  });

  test(`[${shell.kind}] with-suite-lock runs a command that takes no arguments`, { skip }, (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    // PowerShell 走 cmdlet 分支（不会设置 $LASTEXITCODE），bash 走内建命令
    const command = shell.kind === 'powershell' ? 'Get-Date' : 'true';
    const res = runScript(shell, 'with-suite-lock', ['--', command], { env: { DUOHELM_SUITE_LOCK: lockFile } });
    assert.equal(res.status, 0, res.stderr);
  });

  test(`[${shell.kind}] with-suite-lock passes arguments intact and does not leak git's exit code`, { skip }, (t) => {
    // 仓库外运行：查找 git 公共目录会失败（git 退出 128），被包装的命令本身成功
    const outside = makeTempDir(t, 'duohelm-nogit-');
    const command = shell.kind === 'powershell' ? 'Write-Output' : 'echo';
    for (const args of [['hello'], ['two words', 'a"b']]) {
      const res = runScript(shell, 'with-suite-lock', ['--', command, ...args], {
        cwd: outside,
        env: { DUOHELM_SUITE_LOCK: undefined, GIT_CEILING_DIRECTORIES: path.dirname(outside) },
      });
      assert.equal(res.status, 0, res.stderr);
      const expected = shell.kind === 'powershell' ? args.join('\n') : args.join(' ');
      assert.equal(res.stdout.replace(/\r\n/g, '\n').trim(), expected);
    }
  });

  test(`[${shell.kind}] with-suite-lock serializes runs and a waiter times out with the owner printed`, { skip }, async (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const holder = await startHolder(t, shell, lockFile);

    const waiter = runWaiter(shell, lockFile, 1);
    assert.equal(waiter.status, 1, waiter.stderr);
    assert.match(waiter.stderr, /Timed out/);
    assert.match(waiter.stderr, /Current lock owner:/);
    assert.match(waiter.stderr, new RegExp(`kind=${shell.kind}`));
    assert.match(waiter.stderr, /exe=node(\.exe)?\b/);
    assert.doesNotMatch(waiter.stderr, /suite\.js|release/, 'command arguments must not be recorded');
    assert.doesNotMatch(waiter.stderr, /token=/, 'the bypass token must never be printed');
    assert.match(waiter.stderr, /DUOHELM_SUITE_LOCK_HELD/, 'the timeout must hint at nested invocation');

    await holder.release();
    assert.equal(await holder.wrapperExit, 0);
    assert.equal(runWaiter(shell, lockFile, 0).status, 0);
  });

  test(`[${shell.kind}] with-suite-lock records only the executable name and an optional label, never the arguments`, { skip }, (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const res = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(0)', 'token=s3cr3t-value'], {
      env: { DUOHELM_SUITE_LOCK: lockFile, DUOHELM_SUITE_LOCK_LABEL: 'unit suite' },
    });
    assert.equal(res.status, 0, res.stderr);
    const text = fs.readFileSync(lockFile, 'utf8');
    assert.doesNotMatch(text, /s3cr3t|process\.exit/, text);
    assert.match(text, /^exe=node(\.exe)?$/m, text);
    assert.match(text, /^label=unit suite$/m, text);
    assert.match(text, new RegExp(`^kind=${shell.kind}$`, 'm'), text);
    assert.match(text, /^token=[0-9a-f]{32}$/m, text);
  });

  test(`[${shell.kind}] with-suite-lock keeps a multi-line label from forging a token line`, { skip }, (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const res = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(0)'], {
      env: { DUOHELM_SUITE_LOCK: lockFile, DUOHELM_SUITE_LOCK_LABEL: `unit\ntoken=${T_FORGED}\r\ntoken=${T_FORGED}` },
    });
    assert.equal(res.status, 0, res.stderr);
    const text = readLockText(lockFile);
    const tokenLines = text.split('\n').filter((l) => l.startsWith('token='));
    assert.equal(tokenLines.length, 1, text);
    assert.match(tokenLines[0], /^token=[0-9a-f]{32}$/);
    assert.notEqual(tokenLines[0], `token=${T_FORGED}`, text);
    assert.match(text, /^label=unit token=/m, 'the label stays on one line');
  });

  test(`[${shell.kind}] with-suite-lock ignores what a crashed run left in the lock file`, { skip }, (t) => {
    const dir = makeTempDir(t, 'duohelm-lock-');
    // 崩溃可能发生在写诊断信息之前（空文件）或之后（另一种 shell、仍“存在”的 pid、另一台主机）
    for (const content of ['', `kind=other\npid=${process.pid}\nhost=elsewhere\nstarted=2000-01-01T00:00:00Z\n`]) {
      const lockFile = path.join(dir, `suite-${content.length}.lock`);
      fs.writeFileSync(lockFile, content);
      const res = runWaiter(shell, lockFile, 0);
      assert.equal(res.status, 0, `content=${JSON.stringify(content)} stderr=${res.stderr}`);
    }
  });

  test(`[${shell.kind}] with-suite-lock is free again after the holder's whole process tree is killed`, { skip }, async (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const holder = await startHolder(t, shell, lockFile);
    assert.equal(runWaiter(shell, lockFile, 0).status, 1, 'held while the suite runs');

    killTree(holder.wrapper);
    await waitFor(() => !isAlive(holder.suitePid), 15_000, 'the suite to be killed');
    const res = runWaiter(shell, lockFile, 10);
    assert.equal(res.status, 0, `no manual cleanup may be needed after a crash: ${res.stderr}`);
  });

  test(`[${shell.kind}] killing only the wrapper keeps the lock held until the suite itself exits`, { skip }, async (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const holder = await startHolder(t, shell, lockFile);

    process.kill(holder.wrapper.pid, 'SIGKILL');
    await holder.wrapperExit;
    assert.ok(isAlive(holder.suitePid), 'the suite keeps running after its wrapper is killed');

    const blocked = runWaiter(shell, lockFile, 1);
    assert.equal(blocked.status, 1, `a second suite must not start while the first still runs: ${blocked.stderr}`);
    assert.match(blocked.stderr, /Timed out/);

    await holder.release();
    const res = runWaiter(shell, lockFile, 10);
    assert.equal(res.status, 0, res.stderr);
  });

  test(`[${shell.kind}] a nested with-suite-lock passes straight through even with DUOHELM_SUITE_LOCK_WAIT=0`, { skip }, (t) => {
    const helpers = writeNestHelpers(t);
    const lock = path.join(helpers.dir, 'suite.lock');
    const res = nestedRun(helpers, [{ shell, lock }, { shell, lock }], ['exit', '0'], { DUOHELM_SUITE_LOCK_WAIT: '0' });
    assertDirect(res, 'wait=0 nested call');
  });

  test(`[${shell.kind}] with-suite-lock fails fast with "Cannot open suite lock file" when the lock path is a directory, with or without DUOHELM_SUITE_LOCK_HELD`, { skip }, (t) => {
    const helpers = writeNestHelpers(t);
    const lockDir = path.join(helpers.dir, 'lock-is-a-dir');
    fs.mkdirSync(lockDir);
    // 合法 HELD 走嵌套探针（fd 8）分支，未设置走主流程（fd 9）分支
    for (const held of [T1, undefined]) {
      const started = Date.now();
      const res = runNestedWaiter(shell, helpers, lockDir, held, 30);
      assert.equal(res.status, 1, `HELD=${held}: ${res.stderr}`);
      assert.match(res.stderr, /Cannot open suite lock file/);
      assert.ok(Date.now() - started < 20_000, 'must not wait for the timeout');
    }
  });

  test(`[${shell.kind}] a token that does not match the holder's does not bypass the lock`, { skip: skipViaPs }, async (t) => {
    const helpers = writeNestHelpers(t);
    const lockFile = path.join(helpers.dir, 'suite.lock');
    const holder = await startHolder(t, shell, lockFile);
    const real = readToken(lockFile);
    assert.match(real, TOKEN_RE);
    assert.notEqual(real, T_FORGED);
    for (const held of [T_FORGED, `${T_FORGED},${T1}`]) {
      const res = runNestedWaiter(shell, helpers, lockFile, held);
      assert.equal(res.status, 1, `HELD=${held}: ${res.stderr}`);
      assert.match(res.stderr, /Timed out/);
    }
    await holder.release();
  });

  test(`[${shell.kind}] an empty DUOHELM_SUITE_LOCK_HELD does not bypass the lock`, { skip: skipViaPs }, async (t) => {
    const helpers = writeNestHelpers(t);
    const lockFile = path.join(helpers.dir, 'suite.lock');
    const holder = await startHolder(t, shell, lockFile);
    const res = runNestedWaiter(shell, helpers, lockFile, '');
    assert.equal(res.status, 1, res.stderr);
    assert.match(res.stderr, /Timed out/);
    await holder.release();
  });

  // 文件里的令牌与 HELD 的某一项“看起来相同”，但格式不合法（或文件本身不可信）：仍要排队，并且超时输出不含 token=
  const MALFORMED = [
    ['a lock file without a token= line (old format)', `kind=old\npid=1\nhost=h\nstarted=2000-01-01T00:00:00Z\nexe=node\n`, T1],
    ['an empty lock file', '', T1],
    ['a wildcard token', 'kind=x\ntoken=*\n', '*'],
    ['an upper-case token', `kind=x\ntoken=${T1.toUpperCase()}\n`, T1.toUpperCase()],
    ['a 31-character token', `kind=x\ntoken=${T1.slice(1)}\n`, T1.slice(1)],
    ['a 33-character token', `kind=x\ntoken=${T1}0\n`, `${T1}0`],
    ['a non-hex token', `kind=x\ntoken=${T1.slice(1)}g\n`, `${T1.slice(1)}g`],
    ['two token= lines (ambiguous)', `kind=x\ntoken=${T1}\ntoken=${T1}\n`, T1],
    ['an empty token', 'kind=x\ntoken=\n', ''],
  ];
  for (const [name, content, held] of MALFORMED) {
    test(`[${shell.kind}] ${name} does not bypass the lock`, { skip: skipViaPs || FAKE_HOLDER_SKIP }, async (t) => {
      const helpers = writeNestHelpers(t);
      const lockFile = path.join(helpers.dir, 'suite.lock');
      await startFakeHolder(t, lockFile, content);
      const res = runNestedWaiter(shell, helpers, lockFile, held);
      assert.equal(res.status, 1, `HELD=${JSON.stringify(held)}: ${res.stderr}`);
      assert.match(res.stderr, /Timed out/);
      assert.doesNotMatch(res.stderr, /token=/, 'the bypass token must never be printed');
    });
  }

  test(`[${shell.kind}] the token in the lock file and in DUOHELM_SUITE_LOCK_HELD is trimmed of CR and surrounding spaces`, { skip: skipViaPs || FAKE_HOLDER_SKIP }, async (t) => {
    const helpers = writeNestHelpers(t);
    const lockFile = path.join(helpers.dir, 'suite.lock');
    await startFakeHolder(t, lockFile, `kind=x\r\ntoken=${T1} \r\nexe=node\r\n`);
    const res = runNestedWaiter(shell, helpers, lockFile, `${T_FORGED}, ${T1} ,`, 3);
    assertDirect(res, 'CRLF lock file with a padded HELD list');
  });

  test(`[${shell.kind}] a stale token does not bypass: a new holder writes a fresh token and a leftover token stays blocked`, { skip: skipViaPs }, async (t) => {
    const helpers = writeNestHelpers(t);
    const lockFile = path.join(helpers.dir, 'suite.lock');
    fs.writeFileSync(lockFile, `kind=old\ntoken=${T1}\n`);
    // 锁空闲、文件里残留 T1、环境也携带 T1：照常拿锁，并写入新令牌 T2
    const holder = await startHolder(t, shell, lockFile, { DUOHELM_SUITE_LOCK_HELD: T1 });
    const t2 = readToken(lockFile);
    assert.match(t2, TOKEN_RE);
    assert.notEqual(t2, T1, 'a stale token must be replaced, not reused');
    // 另一个携带过期 T1 的并发进程仍被阻塞
    const stale = runNestedWaiter(shell, helpers, lockFile, T1);
    assert.equal(stale.status, 1, stale.stderr);
    assert.match(stale.stderr, /Timed out/);
    // 携带当前令牌的才算嵌套
    assertDirect(runNestedWaiter(shell, helpers, lockFile, `${T1},${t2}`, 3), 'nested call with the current token');
    await holder.release();
  });

  test(`[${shell.kind}] new-worktree names the worktree after the main repo even when run from a linked worktree`, { skip }, (t) => {
    const root = makeTempDir(t, 'duohelm-wt-');
    const main = path.join(root, 'Proj');
    const git = (cwd, ...args) => {
      const res = spawnSync('git', args, { cwd, encoding: 'utf8' });
      assert.equal(res.status, 0, `git ${args.join(' ')}: ${res.stderr}`);
      return res.stdout.trim();
    };
    fs.mkdirSync(main);
    git(main, 'init', '-q', '-b', 'main');
    git(main, '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', 'commit', '-q', '--allow-empty', '-m', 'init');
    git(main, 'worktree', 'add', '-q', '-b', 'feature', path.join(root, 'Proj-feature'));

    const slug = `task-${shell.kind}`;
    const args = shell.kind === 'bash' ? [slug, 'HEAD'] : ['-Name', slug, '-BaseRef', 'HEAD'];
    const res = runScript(shell, 'new-worktree', args, { cwd: path.join(root, 'Proj-feature') });
    assert.equal(res.status, 0, res.stderr);
    assert.ok(fs.existsSync(path.join(root, `Proj-${slug}`)), `expected ${root}/Proj-${slug}`);
    assert.equal(fs.existsSync(path.join(root, `Proj-feature-${slug}`)), false);
    assert.equal(git(path.join(root, `Proj-${slug}`), 'branch', '--show-current'), slug);
  });

  test(`[${shell.kind}] new-worktree rejects an invalid slug`, { skip }, () => {
    const args = shell.kind === 'bash' ? ['bad/slug'] : ['-Name', 'bad/slug'];
    const res = runScript(shell, 'new-worktree', args);
    // 只断言"非 0"会假绿：shell 起不来（status 为 null）或脚本语法错误也算通过。必须认出是 slug 校验拒绝的。
    assert.equal(res.error, undefined, String(res.error));
    if (shell.kind === 'bash') {
      assert.equal(res.status, 2, res.stderr);
      assert.match(res.stderr, /Invalid task slug 'bad\/slug'/);
    } else {
      assert.equal(typeof res.status, 'number');
      assert.notEqual(res.status, 0);
      // ValidatePattern 报错文案随系统语言变化，且 5.1 会按控制台宽度折行；被拒的值与正则本身原样出现在报错中
      const stderr = res.stderr.replace(/\r?\n/g, '');
      assert.ok(stderr.includes('bad/slug') && stderr.includes('^[A-Za-z0-9._-]+$'), res.stderr);
    }
  });
}

test('bash and PowerShell entry points share one lock', { skip: BASH && POWERSHELL ? false : 'needs both shells' }, async (t) => {
  const [bash, powershell] = SHELLS;
  for (const [holderShell, waiterShell] of [[bash, powershell], [powershell, bash]]) {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const holder = await startHolder(t, holderShell, lockFile);
    const waiter = runWaiter(waiterShell, lockFile, 1);
    assert.equal(waiter.status, 1, `${waiterShell.kind} must wait while ${holderShell.kind} holds the lock: ${waiter.stderr}`);
    assert.match(waiter.stderr, new RegExp(`kind=${holderShell.kind}`));
    await holder.release();
    assert.equal(runWaiter(waiterShell, lockFile, 10).status, 0);

    // 一种入口崩溃留下的锁，另一种入口无需人工清理即可接手
    const crashed = await startHolder(t, holderShell, lockFile);
    killTree(crashed.wrapper);
    await waitFor(() => !isAlive(crashed.suitePid), 15_000, 'the crashed suite to be gone');
    const res = runWaiter(waiterShell, lockFile, 10);
    assert.equal(res.status, 0, `${waiterShell.kind} must take over after ${holderShell.kind} crashed: ${res.stderr}`);
  }
});

const BASH_SHELL = SHELLS[0];
const PS_SHELL = SHELLS[1];
const SHELL_PAIRS = SHELLS.flatMap((outer) => SHELLS.map((inner) => [outer, inner]));
const SHELL_CHAINS = [
  [PS_SHELL, PS_SHELL, PS_SHELL],
  [BASH_SHELL, BASH_SHELL, BASH_SHELL],
  [BASH_SHELL, PS_SHELL, BASH_SHELL],
  [PS_SHELL, BASH_SHELL, PS_SHELL],
];
const skipUnless = (shells) => {
  const missing = shells.filter((s) => !s.exe).map((s) => s.kind);
  return missing.length ? `needs ${[...new Set(missing)].join(' and ')}` : false;
};

for (const [outer, inner] of SHELL_PAIRS) {
  const skip = skipUnless([outer, inner]);
  const name = `[${outer.kind} -> ${inner.kind}]`;

  test(`${name} a nested with-suite-lock runs the command directly and does not touch DUOHELM_SUITE_LOCK_HELD`, { skip }, (t) => {
    const helpers = writeNestHelpers(t);
    const lock = path.join(helpers.dir, 'suite.lock');
    const res = nestedRun(helpers, [{ shell: outer, lock }, { shell: inner, lock }], ['print']);
    assertDirect(res, 'nested call');
    // 外层把自己的令牌放进 HELD；嵌套分支不追加，所以仍只有这一项，且就是锁文件里的令牌
    const held = heldOf(res);
    assert.match(held, TOKEN_RE, `HELD must hold exactly the outer token: ${held}`);
    assert.equal(held, readToken(lock));
  });

  test(`${name} a nested with-suite-lock passes through the exit code and the outer lock is released afterwards`, { skip }, (t) => {
    const helpers = writeNestHelpers(t);
    const lock = path.join(helpers.dir, 'suite.lock');
    const res = nestedRun(helpers, [{ shell: outer, lock }, { shell: inner, lock }], ['exit', '7']);
    assert.equal(res.status, 7, res.stderr);
    assert.doesNotMatch(res.stderr, /Waiting for suite lock/);
    const again = runWaiter(outer, lock, 0);
    assert.equal(again.status, 0, `the lock must be free after the outer wrapper exits: ${again.stderr}`);
  });

  test(`${name} the lock still excludes a third party while a nested call is running`, { skip }, (t) => {
    const helpers = writeNestHelpers(t);
    const lock = path.join(helpers.dir, 'suite.lock');
    const plan = path.join(helpers.dir, 'plan.json');
    const waiter = wrapperInvocation(outer, [NODE, helpers.leaf, 'exit', '0']);
    fs.writeFileSync(plan, JSON.stringify({ lock, exe: waiter.exe, argv: waiter.argv }));
    // 最内层（嵌套直通之后）运行的 leaf 去充当第三方等锁者：wait=0 必须被挡住并以 1 退出
    const res = nestedRun(helpers, [{ shell: outer, lock }, { shell: inner, lock }], ['blocked', plan]);
    assertDirect(res, 'nested call with a third-party probe');
  });
}

for (const chain of SHELL_CHAINS) {
  const skip = skipUnless(chain);
  const name = `[${chain.map((s) => s.kind).join(' -> ')}]`;

  test(`${name} three nested levels pass straight through`, { skip }, (t) => {
    const helpers = writeNestHelpers(t);
    const lock = path.join(helpers.dir, 'suite.lock');
    const res = nestedRun(helpers, chain.map((shell) => ({ shell, lock })), ['print']);
    assertDirect(res, 'three-level nesting');
    assert.equal(heldOf(res), readToken(lock));
  });

  test(`${name} cross-lock nesting lock1 -> lock2 -> lock1 passes straight through`, { skip }, (t) => {
    const helpers = writeNestHelpers(t);
    const lock1 = path.join(helpers.dir, 'suite1.lock');
    const lock2 = path.join(helpers.dir, 'suite2.lock');
    const res = nestedRun(helpers, chain.map((shell, i) => ({ shell, lock: i === 1 ? lock2 : lock1 })), ['print']);
    assertDirect(res, 'cross-lock nesting');
    const token1 = readToken(lock1);
    const token2 = readToken(lock2);
    assert.match(token1, TOKEN_RE);
    assert.match(token2, TOKEN_RE);
    assert.notEqual(token1, token2);
    // 每拿到一把锁追加一项；lock1 的内层调用靠列表里较早的那一项判定
    assert.deepEqual(heldOf(res).split(','), [token1, token2]);
  });
}
