/**
 * 测试隔离的回归测试：父进程带着指向另一座仓库的 GIT_DIR / GIT_WORK_TREE 运行会调用 git 的测试，
 * 跑完后那座仓库必须没有任何变化（见 test-support.mjs）。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { isolatedEnv } from './test-support.mjs';

const SCRIPTS_DIR = path.dirname(fileURLToPath(import.meta.url));

function git(cwd, ...args) {
  const res = spawnSync('git', args, { cwd, env: isolatedEnv(), encoding: 'utf8' });
  assert.equal(res.status, 0, `git ${args.join(' ')}: ${res.stderr}`);
  return res.stdout;
}

/** 仓库的可观察状态：所有引用、对象数、worktree、配置与工作区文件。 */
function snapshot(repo) {
  const hash = (f) => crypto.createHash('sha256').update(fs.readFileSync(f)).digest('hex');
  const files = fs
    .readdirSync(repo, { recursive: true })
    .map(String)
    .filter((p) => !p.split(/[\\/]/).includes('.git'))
    .sort();
  return {
    refs: git(repo, 'for-each-ref', '--format=%(refname) %(objectname)'),
    head: git(repo, 'symbolic-ref', 'HEAD'),
    objects: git(repo, 'count-objects', '-v'),
    worktrees: git(repo, 'worktree', 'list', '--porcelain'),
    config: hash(path.join(repo, '.git', 'config')),
    files,
  };
}

test('git-using tests leave a repository named by the parent GIT_DIR / GIT_WORK_TREE untouched', (t) => {
  const victim = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-victim-'));
  t.after(() => fs.rmSync(victim, { recursive: true, force: true }));
  git(victim, 'init', '-q', '-b', 'main');
  fs.writeFileSync(path.join(victim, 'keep.txt'), 'victim\n');
  git(victim, 'add', 'keep.txt');
  git(victim, 'commit', '-q', '-m', 'victim');
  const before = snapshot(victim);

  const env = {
    ...process.env,
    GIT_DIR: path.join(victim, '.git'),
    GIT_WORK_TREE: victim,
    GIT_INDEX_FILE: path.join(victim, '.git', 'index'),
  };
  // 不让内层 node --test 以子测试身份向本进程汇报
  delete env.NODE_TEST_CONTEXT;
  const res = spawnSync(
    process.execPath,
    [
      '--test',
      '--test-name-pattern=non-merge|new-worktree|outside a git repository',
      path.join(SCRIPTS_DIR, 'check-commit-messages.test.mjs'),
      path.join(SCRIPTS_DIR, 'helper-scripts.test.mjs'),
    ],
    { cwd: os.tmpdir(), env, encoding: 'utf8', timeout: 300_000 }
  );
  assert.equal(res.status, 0, `inner test run failed:\n${res.stdout}\n${res.stderr}`);
  assert.match(res.stdout, /ℹ pass [1-9]/, 'the inner run must actually execute git-using tests');

  assert.deepEqual(snapshot(victim), before);
});
