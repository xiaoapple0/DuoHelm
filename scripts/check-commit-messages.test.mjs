import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';

import { checkCommitMessage, checkCommitRange } from './check-commit-messages.mjs';
import { isolateProcessEnv } from './test-support.mjs';

// checkCommitRange 在进程内直接 spawn git，继承 process.env：先换成隔离环境（见 test-support.mjs）
isolateProcessEnv();

const GOOD = [
  'guards: workflow guard now catches "on: push"',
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
    const msg = `tooling: x\r\n\r\nbody\r\n${line}\r\n`;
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
  const errors = checkCommitMessage('guards: x\n');
  assert.equal(errors.length, 1);
  assert.match(errors[0], /body is empty/);
});

test('rejects a body without a disclosure line, even if "not run" appears mid-sentence', () => {
  const errors = checkCommitMessage('guards: x\n\nThis was not run on Linux.\n');
  assert.equal(errors.length, 1);
  assert.match(errors[0], /Not run/);
});

test('ignores git comment lines from a commit-msg hook file', () => {
  const errors = checkCommitMessage('guards: x\n\nbody\n# Not run: this is a git comment\n');
  assert.equal(errors.length, 1);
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
  commit('side: good side commit\n\nbody\nNot run: none\n');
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
