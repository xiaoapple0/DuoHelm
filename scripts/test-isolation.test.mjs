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
      // 显式指定 reporter：默认 reporter 随 Node 版本与是否 TTY 变化（CI 上的 Node 22 输出 TAP）
      '--test-reporter=tap',
      '--test-name-pattern=non-merge|new-worktree|outside a git repository',
      path.join(SCRIPTS_DIR, 'check-commit-messages.test.mjs'),
      path.join(SCRIPTS_DIR, 'helper-scripts.test.mjs'),
    ],
    { cwd: os.tmpdir(), env, encoding: 'utf8', timeout: 300_000 }
  );
  assert.equal(res.status, 0, `inner test run failed:\n${res.stdout}\n${res.stderr}`);

  // 先确认内层真的跑了会调用 git 的用例（而不是全被过滤或跳过），快照比较才有意义
  const results = parseTap(res.stdout);
  const passed = results.filter((r) => r.ok && !r.skip).map((r) => r.name);
  const skipped = results.filter((r) => r.skip).map((r) => r.name);
  assert.deepEqual(results.filter((r) => !r.ok).map((r) => r.name), [], res.stdout);
  assert.ok(
    passed.includes('checks every non-merge commit in a range and skips merge commits'),
    `the commit-range test must run and pass; passed=${JSON.stringify(passed)}`
  );
  assert.ok(passed.some((n) => n.includes('new-worktree')) || !process.env.DUOHELM_REQUIRE_SHELLS, `passed=${JSON.stringify(passed)}`);
  if (process.env.DUOHELM_REQUIRE_SHELLS) assert.deepEqual(skipped, [], 'CI requires both shells, so nothing may be skipped');

  assert.deepEqual(snapshot(victim), before);
});

/** 解析 TAP 测试点（含缩进的子测试），只保留真正的用例行。 */
function parseTap(text) {
  const out = [];
  for (const line of text.split(/\r?\n/)) {
    const m = /^\s*(not ok|ok) \d+ - (.*?)(?: # (SKIP|TODO)\b.*)?$/.exec(line);
    if (!m) continue;
    if (/\.test\.mjs$/.test(m[2])) continue; // 文件级汇总行
    out.push({ ok: m[1] === 'ok', name: m[2].replace(/\\#/g, '#'), skip: m[3] === 'SKIP' });
  }
  return out;
}
