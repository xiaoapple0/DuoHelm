import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { checkCommitMessage, checkCommitRange, checkPrTitle } from './check-commit-messages.mjs';
import { isolateProcessEnv } from './test-support.mjs';

// checkCommitRange 在进程内直接 spawn git，继承 process.env：先换成隔离环境（见 test-support.mjs）
isolateProcessEnv();

const GOOD = [
  'guards: 工作流守卫现在能识别 "on: push"',
  '',
  'Why and what changed.',
  '',
  'Red-before-Green: reverted the fix, test X failed, restored -> green.',
  '',
  'Not run:',
  '- Linux runs (CI covers).',
].join('\n');

test('accepts a subject with an area and a body with a Not run disclosure', () => {
  assert.deepEqual(checkCommitMessage(GOOD), []);
});

test('accepts "Not run: none", "Not tried" and "Not covered" disclosures, CRLF and list bullets', () => {
  for (const line of ['Not run: none', '- Not tried: fuzzing', '* Not covered: macOS']) {
    const msg = `tooling: 示例\r\n\r\nbody\r\n${line}\r\n`;
    assert.deepEqual(checkCommitMessage(msg), [], line);
  }
});

test('rejects subjects without a lowercase "<area>: " prefix', () => {
  for (const subject of ['Fix the guard', 'Guards: capitalised area', 'guards:no space', 'guards : spaced colon']) {
    const errors = checkCommitMessage(`${subject}\n\nbody\nNot run: none\n`);
    assert.equal(errors.length, 1, subject);
    assert.match(errors[0], /subject/);
  }
});

test('rejects an empty body', () => {
  const errors = checkCommitMessage('guards: 示例\n');
  assert.equal(errors.length, 1);
  assert.match(errors[0], /body is empty/);
});

test('rejects a body without a disclosure line, even if "not run" appears mid-sentence', () => {
  const errors = checkCommitMessage('guards: 示例\n\nThis was not run on Linux.\n');
  assert.equal(errors.length, 1);
  assert.match(errors[0], /Not run/);
});

test('ignores git comment lines from a commit-msg hook file', () => {
  const errors = checkCommitMessage('guards: 示例\n\nbody\n# Not run: this is a git comment\n');
  assert.equal(errors.length, 1);
});

test('rejects a subject whose description has no Chinese, even when the area prefix is valid', () => {
  for (const subject of [
    'guards: workflow guard now catches "on: push"',
    'docs: README (v2) update',
    'ci: revert nightly audit title',
  ]) {
    const errors = checkCommitMessage(`${subject}\n\nbody\nNot run: none\n`);
    assert.equal(errors.length, 1, subject);
    assert.match(errors[0], /Chinese/);
  }
});

test('a Chinese character in the area prefix does not count as a Chinese description', () => {
  // 全角冒号让整行不满足 "<area>: " 前缀；正文里的中文也不能替 subject 凑数
  const noPrefix = checkCommitMessage('docs：说明已更新\n\n中文 body\nNot run: none\n');
  assert.equal(noPrefix.length, 1);
  assert.match(noPrefix[0], /subject/);
  const bodyOnly = checkCommitMessage('docs: update readme\n\n这里是中文正文\nNot run: none\n');
  assert.equal(bodyOnly.length, 1);
  assert.match(bodyOnly[0], /Chinese/);
});

test('accepts Chinese descriptions mixed with identifiers, issue numbers and revert wording', () => {
  for (const subject of [
    'docs: README 说明当前交付内容 (#12)',
    'ci: PR 标题必须包含中文',
    'tooling: 回滚 suite lock 的超时改动',
  ]) {
    assert.deepEqual(checkCommitMessage(`${subject}\n\nbody\nNot run: none\n`), [], subject);
  }
});

test('checkPrTitle applies the same area and Chinese rules to a pull request title', () => {
  assert.deepEqual(checkPrTitle('docs: 夜间审计复核了 2 个提交并记录教训'), []);
  assert.deepEqual(checkPrTitle('docs: 夜间审计 reviewed fd2f290..6ce526b'), []);
  for (const title of [
    'docs: nightly audit reviewed 2 commits',
    'Fix the guard',
    'docs：夜间审计',
    'Docs: 夜间审计',
    '',
  ]) {
    const errors = checkPrTitle(title);
    assert.equal(errors.length, 1, JSON.stringify(title));
  }
  assert.match(checkPrTitle('docs: nightly audit')[0], /Chinese/);
  assert.match(checkPrTitle('Fix the guard')[0], /title/);
});

test('--pr-title exits 0 for a Chinese title, 1 for an English one and 2 when the title argument is missing', () => {
  const script = fileURLToPath(new URL('./check-commit-messages.mjs', import.meta.url));
  const run = (...args) => spawnSync(process.execPath, [script, ...args], { encoding: 'utf8' });
  assert.equal(run('--pr-title', 'docs: 说明已更新').status, 0);
  const english = run('--pr-title', 'docs: readme updated');
  assert.equal(english.status, 1);
  assert.match(english.stderr, /Chinese/);
  assert.equal(run('--pr-title').status, 2, 'a missing title is a caller error, not "nothing to check"');
});

test('checks every non-merge commit in a range and skips merge commits', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-commitmsg-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const git = (...args) => {
    const res = spawnSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', ...args], {
      cwd: dir,
      encoding: 'utf8',
    });
    assert.equal(res.status, 0, res.stderr);
    return res.stdout.trim();
  };
  const commit = (msg) => {
    const file = path.join(dir, '.msg');
    fs.writeFileSync(file, msg);
    git('commit', '-q', '--allow-empty', '-F', file);
    fs.rmSync(file);
    return git('rev-parse', 'HEAD');
  };

  git('init', '-q', '-b', 'main');
  const base = commit('Initial commit without the format');
  git('checkout', '-q', '-b', 'side');
  commit('side: 侧分支的合规提交\n\nbody\nNot run: none\n');
  git('checkout', '-q', 'main');
  commit(GOOD);
  const bad = commit('wip');
  git('merge', '-q', '--no-ff', '--no-edit', 'side');

  const failures = checkCommitRange([`${base}..HEAD`], dir);
  assert.deepEqual(
    failures.map((f) => f.sha),
    [bad],
    'only the bad commit fails; the merge commit and the out-of-range base are skipped'
  );
});
