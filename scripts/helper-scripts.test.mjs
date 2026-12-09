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
async function startHolder(t, shell, lockFile) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-holder-'));
  const pidFile = path.join(dir, 'suite.pid');
  const releaseFile = path.join(dir, 'release');
  const script = path.join(SCRIPTS_DIR, `with-suite-lock.${shell.ext}`);
  const wrapper = spawn(shell.exe, shell.argv(script, ['--', NODE, writeSuiteJs(dir), pidFile, releaseFile]), {
    env: scriptEnv({ DUOHELM_SUITE_LOCK: lockFile }),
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

test('shells required by DUOHELM_REQUIRE_SHELLS are available', () => {
  const missing = REQUIRED_SHELLS.filter((kind) => !SHELLS.find((s) => s.kind === kind)?.exe);
  assert.deepEqual(missing, [], `required shells not runnable: ${missing.join(', ')}`);
});

for (const shell of SHELLS) {
  const skip = shell.exe ? false : `${shell.kind} not available`;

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

    await holder.release();
    assert.equal(await holder.wrapperExit, 0);
    assert.equal(runWaiter(shell, lockFile, 0).status, 0);
  });

  test(`[${shell.kind}] with-suite-lock prints the nested-locking hint with the first wait notice and again on timeout`, { skip }, async (t) => {
    const lockFile = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const holder = await startHolder(t, shell, lockFile);

    // 外部进程持锁，等待者只等 3 秒：不做墙钟断言，只看输出里的提示。
    const waiter = runWaiter(shell, lockFile, 3);
    assert.equal(waiter.status, 1, waiter.stderr);
    const stderr = waiter.stderr.replace(/\r\n/g, '\n');
    const hint = /nested locking[^\n]*inner with-suite-lock\.\*[^\n]*outermost/i;

    const timeoutAt = stderr.indexOf('Timed out');
    assert.ok(timeoutAt >= 0, stderr);
    const whileWaiting = stderr.slice(0, timeoutAt);
    const onTimeout = stderr.slice(timeoutAt);
    assert.match(whileWaiting, /Waiting for suite lock/, stderr);
    assert.match(whileWaiting, hint, `the hint must be printed with the first wait notice, not only at timeout: ${stderr}`);
    assert.match(onTimeout, hint, `the timeout message must repeat the hint: ${stderr}`);
    assert.match(onTimeout, /Current lock owner:/, 'the owner diagnostics must stay');

    // 提示只随第一行等锁输出出现一次，不会刷屏
    assert.equal(whileWaiting.match(/nested locking/gi)?.length, 1, stderr);

    await holder.release();
    assert.equal(await holder.wrapperExit, 0);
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

test('Taskfile test task runs go test directly without taking the suite lock, and test:unlocked is gone', () => {
  const taskfile = fs.readFileSync(path.join(SCRIPTS_DIR, '..', 'Taskfile.yml'), 'utf8').replace(/\r\n/g, '\n');
  const lines = taskfile.split('\n');
  const tasksAt = lines.indexOf('tasks:');
  assert.ok(tasksAt >= 0, 'Taskfile.yml must have a tasks: section');
  // 顶层任务名是 tasks: 下缩进两格的 key；任务名本身可含冒号
  const names = lines.slice(tasksAt + 1).flatMap((line) => line.match(/^ {2}([A-Za-z0-9:_-]+):\s*$/)?.[1] ?? []);
  assert.ok(names.includes('test'), `tasks: ${names.join(', ')}`);
  assert.ok(!names.includes('test:unlocked'), 'test:unlocked was removed: the build/test tasks take no lock');

  const start = lines.indexOf('  test:');
  assert.ok(start >= 0);
  let end = lines.length;
  for (let i = start + 1; i < lines.length; i++) {
    if (/^ {2}\S/.test(lines[i])) {
      end = i;
      break;
    }
  }
  const body = lines.slice(start + 1, end);
  const cmdsAt = body.findIndex((line) => /^ {4}cmds:\s*$/.test(line));
  assert.ok(cmdsAt >= 0, 'the test task must have cmds:');
  const cmds = body.slice(cmdsAt + 1).filter((line) => !/^\s*(#.*)?$/.test(line));
  assert.deepEqual(cmds, ['      - go test ./...']);
});
