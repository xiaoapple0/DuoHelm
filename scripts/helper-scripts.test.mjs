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
// 选定 shell（会读 DUOHELM_BASH）之后，本进程及其全部子进程都使用隔离环境，见 test-support.mjs
isolateProcessEnv();

/** 每种 shell 的调用方式；hostName 取脚本自己会写入 owner.txt 的那个值。 */
const SHELLS = [
  {
    kind: 'bash',
    exe: BASH,
    ext: 'sh',
    argv: (script, args) => [script, ...args],
    hostName: () => spawnSync(BASH, ['-c', 'hostname'], { encoding: 'utf8' }).stdout.trim(),
  },
  {
    kind: 'powershell',
    exe: POWERSHELL,
    ext: 'ps1',
    argv: (script, args) => ['-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', script, ...args],
    hostName: () =>
      spawnSync(POWERSHELL, ['-NoProfile', '-Command', '[Environment]::MachineName'], {
        encoding: 'utf8',
      }).stdout.trim(),
  },
];

function makeTempDir(t, prefix) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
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

function writeOwner(lockDir, fields) {
  fs.mkdirSync(lockDir, { recursive: true });
  const text = Object.entries(fields)
    .map(([k, v]) => `${k}=${v}`)
    .join('\n');
  fs.writeFileSync(path.join(lockDir, 'owner.txt'), `${text}\n`);
}

async function waitFor(predicate, timeoutMs, what) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error(`timed out waiting for ${what}`);
}

// 一个永远不存在的 pid：Windows 的 pid 是 4 的倍数，999999 不是；Linux/MSYS 默认 pid_max 也远小于它。
const DEAD_PID = 999999;

for (const shell of SHELLS) {
  const skip = shell.exe ? false : `${shell.kind} not available`;

  test(`[${shell.kind}] with-suite-lock passes through the wrapped command's exit code and removes the lock`, { skip }, (t) => {
    const lockDir = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    const res = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(3)'], {
      env: { DUOHELM_SUITE_LOCK: lockDir },
    });
    assert.equal(res.status, 3, res.stderr);
    assert.equal(fs.existsSync(lockDir), false, 'lock directory must be removed after the command exits');
  });

  test(`[${shell.kind}] with-suite-lock exits 2 with usage when no command is given`, { skip }, (t) => {
    const lockDir = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    for (const args of [[], ['--']]) {
      const res = runScript(shell, 'with-suite-lock', args, { env: { DUOHELM_SUITE_LOCK: lockDir } });
      assert.equal(res.status, 2, `args=${JSON.stringify(args)} stderr=${res.stderr}`);
      assert.match(res.stderr, /Usage:/);
    }
    assert.equal(fs.existsSync(lockDir), false);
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
    assert.equal(fs.existsSync(expected), false, 'lock directory must be removed after the command exits');
  });

  test(`[${shell.kind}] with-suite-lock runs a command that takes no arguments`, { skip }, (t) => {
    const lockDir = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    // PowerShell 走 cmdlet 分支（不会设置 $LASTEXITCODE），bash 走内建命令
    const command = shell.kind === 'powershell' ? 'Get-Date' : 'true';
    const res = runScript(shell, 'with-suite-lock', ['--', command], { env: { DUOHELM_SUITE_LOCK: lockDir } });
    assert.equal(res.status, 0, res.stderr);
    assert.equal(fs.existsSync(lockDir), false);
  });

  test(`[${shell.kind}] with-suite-lock passes a single argument intact and does not leak git's exit code`, { skip }, (t) => {
    // 仓库外运行：查找 git 公共目录会失败（git 退出 128），被包装的命令本身成功
    const outside = makeTempDir(t, 'duohelm-nogit-');
    const command = shell.kind === 'powershell' ? 'Write-Output' : 'echo';
    const res = runScript(shell, 'with-suite-lock', ['--', command, 'hello'], {
      cwd: outside,
      env: { DUOHELM_SUITE_LOCK: undefined, GIT_CEILING_DIRECTORIES: path.dirname(outside) },
    });
    assert.equal(res.status, 0, res.stderr);
    assert.equal(res.stdout.trim(), 'hello');
  });

  test(`[${shell.kind}] with-suite-lock serializes runs and a waiter times out with the owner printed`, { skip }, async (t) => {
    // 不用 makeTempDir：清理必须在放行并等待持锁进程退出之后再删目录
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-lock-'));
    const lockDir = path.join(tmp, 'suite.lock');
    const release = path.join(tmp, 'release');
    const holderJs = path.join(tmp, 'holder.js');
    fs.writeFileSync(
      holderJs,
      "const fs = require('fs');\n" +
        'const f = process.argv[2];\n' +
        'const t = setInterval(() => { if (fs.existsSync(f)) { clearInterval(t); } }, 50);\n'
    );

    const script = path.join(SCRIPTS_DIR, `with-suite-lock.${shell.ext}`);
    const holder = spawn(shell.exe, shell.argv(script, ['--', NODE, holderJs, release]), {
      env: scriptEnv({ DUOHELM_SUITE_LOCK: lockDir }),
      stdio: 'ignore',
    });
    const holderExit = new Promise((resolve) => holder.on('exit', (code) => resolve(code)));
    t.after(async () => {
      fs.writeFileSync(release, '');
      const timer = setTimeout(() => holder.kill(), 10_000);
      await holderExit;
      clearTimeout(timer);
      fs.rmSync(tmp, { recursive: true, force: true });
    });

    await waitFor(() => fs.existsSync(path.join(lockDir, 'owner.txt')), 30_000, 'holder to acquire the lock');

    const waiter = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(0)'], {
      env: { DUOHELM_SUITE_LOCK: lockDir, DUOHELM_SUITE_LOCK_WAIT: '1' },
    });
    assert.equal(waiter.status, 1, waiter.stderr);
    assert.match(waiter.stderr, /Timed out/);
    assert.match(waiter.stderr, /Current lock owner:/);
    assert.match(waiter.stderr, new RegExp(`kind=${shell.kind}`));
    assert.ok(fs.existsSync(lockDir), 'a timed-out waiter must not remove the holder lock');

    fs.writeFileSync(release, '');
    assert.equal(await holderExit, 0);
    assert.equal(fs.existsSync(lockDir), false);
  });

  test(`[${shell.kind}] with-suite-lock reclaims a stale lock left by a dead ${shell.kind} process on this host`, { skip }, (t) => {
    const lockDir = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
    writeOwner(lockDir, {
      kind: shell.kind,
      pid: DEAD_PID,
      host: shell.hostName().toUpperCase(),
      started: '2000-01-01T00:00:00Z',
      cmd: 'crashed run',
    });
    const res = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(0)'], {
      env: { DUOHELM_SUITE_LOCK: lockDir, DUOHELM_SUITE_LOCK_WAIT: '5' },
    });
    assert.equal(res.status, 0, res.stderr);
    assert.match(res.stderr, /Reclaimed stale suite lock/);
    assert.equal(fs.existsSync(lockDir), false);
    const leftovers = fs.readdirSync(path.dirname(lockDir)).filter((n) => n.includes('.stale.'));
    assert.deepEqual(leftovers, []);
  });

  const NOT_RECLAIMED = [
    ['another host', { kind: shell.kind, pid: DEAD_PID, host: 'some-other-host', started: '2000-01-01T00:00:00Z' }],
    ['the other shell kind', { kind: shell.kind === 'bash' ? 'powershell' : 'bash', pid: DEAD_PID, host: '<self>', started: '2000-01-01T00:00:00Z' }],
    ['an owner file without kind', { pid: DEAD_PID, host: '<self>', started: '2000-01-01T00:00:00Z' }],
    ['no owner file', null],
  ];

  for (const [label, owner] of NOT_RECLAIMED) {
    test(`[${shell.kind}] with-suite-lock does not reclaim a lock held by ${label}`, { skip }, (t) => {
      const lockDir = path.join(makeTempDir(t, 'duohelm-lock-'), 'suite.lock');
      if (owner) {
        writeOwner(lockDir, { ...owner, host: owner.host === '<self>' ? shell.hostName() : owner.host });
      } else {
        fs.mkdirSync(lockDir, { recursive: true });
      }
      const before = owner ? fs.readFileSync(path.join(lockDir, 'owner.txt'), 'utf8') : null;

      const res = runScript(shell, 'with-suite-lock', ['--', NODE, '-e', 'process.exit(0)'], {
        env: { DUOHELM_SUITE_LOCK: lockDir, DUOHELM_SUITE_LOCK_WAIT: '1' },
      });
      assert.equal(res.status, 1, res.stderr);
      assert.doesNotMatch(res.stderr, /Reclaimed/);
      assert.ok(fs.existsSync(lockDir));
      if (owner) {
        assert.equal(fs.readFileSync(path.join(lockDir, 'owner.txt'), 'utf8'), before);
      } else {
        assert.match(res.stderr, /no owner\.txt/);
      }
    });
  }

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
