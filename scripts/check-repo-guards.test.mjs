import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import {
  checkClaudeEntrypoint,
  checkLessonsWatermark,
  checkMarkdownLinks,
  checkRepo,
  checkRequiredFiles,
  checkSubsystemsIndex,
  checkWorkflowMainConcurrency,
  parseWatermark,
} from './check-repo-guards.mjs';

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

function writeFixtureFile(root, relPath, content) {
  const abs = path.join(root, relPath);
  fs.mkdirSync(path.dirname(abs), { recursive: true });
  fs.writeFileSync(abs, content, 'utf8');
}

function makeValidSandboxRepo(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-guard-test-'));
  t.after(() => {
    fs.rmSync(dir, { recursive: true, force: true });
  });

  writeFixtureFile(dir, 'README.md', '# Demo\n\nSee [AGENTS.md](AGENTS.md).\n');
  writeFixtureFile(dir, 'CLAUDE.md', '@AGENTS.md\n@LESSONS.md\n');
  writeFixtureFile(dir, 'AGENTS.md', '# Agents\n\nSee [standards](docs/code-standards.md).\n');
  writeFixtureFile(
    dir,
    'LESSONS.md',
    '<!-- reviewed-through: 054667b (initial baseline) -->\n# Lessons\n'
  );
  writeFixtureFile(dir, 'docs/code-standards.md', '# Standards\n');
  writeFixtureFile(
    dir,
    'docs/subsystems/README.md',
    '# Subsystems\n\n| Name | Ref |\n| --- | --- |\n| Demo | [Demo](demo.md) |\n'
  );
  writeFixtureFile(dir, 'docs/subsystems/demo.md', '# Demo Subsystem\n');
  writeFixtureFile(dir, 'docs/contributors.md', '# Contributors\n');
  writeFixtureFile(dir, 'docs/agent-operations.md', '# Ops\n');
  writeFixtureFile(dir, '.github/pull_request_template.md', '## Goal\n');
  writeFixtureFile(
    dir,
    '.github/workflows/ci.yml',
    [
      'name: CI',
      'on:',
      '  push:',
      '    branches: [main]',
      '  pull_request:',
      'concurrency:',
      '  group: ci-${{ github.ref }}',
      "  cancel-in-progress: ${{ github.ref != 'refs/heads/main' }}",
      '',
    ].join('\n')
  );

  return dir;
}

test('real repository satisfies all governance guards', () => {
  const errors = checkRepo(REPO_ROOT);
  assert.deepEqual(errors, []);
});

test('valid sandbox fixture passes all guards', (t) => {
  const dir = makeValidSandboxRepo(t);
  assert.deepEqual(checkRepo(dir), []);
});

test('fails when a required governance file is missing', (t) => {
  const dir = makeValidSandboxRepo(t);
  fs.rmSync(path.join(dir, 'docs/contributors.md'));

  const errors = checkRequiredFiles(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /docs\/contributors\.md/);
});

test('fails when CLAUDE.md omits @AGENTS.md or @LESSONS.md', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(dir, 'CLAUDE.md', '@AGENTS.md\n');

  const errors = checkClaudeEntrypoint(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /@LESSONS\.md/);
});

test('fails when LESSONS.md lacks a reviewed-through watermark on line 1', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(dir, 'LESSONS.md', '# Lessons without watermark\n');

  const errors = checkLessonsWatermark(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /reviewed-through/);
});

test('parseWatermark accepts only a hex commit id, which the nightly audit can resolve', () => {
  const ok = {
    '<!-- reviewed-through: 054667b (initial baseline) -->': '054667b',
    '<!-- reviewed-through: 054667b -->': '054667b',
    '<!--reviewed-through: 0123456789abcdef0123456789abcdef01234567 (2026-12-03 02:30 +0800)-->':
      '0123456789abcdef0123456789abcdef01234567',
    '  <!-- reviewed-through: abcdef1 (x) -->\r': 'abcdef1',
  };
  for (const [line, sha] of Object.entries(ok)) assert.equal(parseWatermark(line), sha, line);
  for (const line of [
    '<!-- reviewed-through: pending -->',
    '<!-- reviewed-through: 054667 (6 chars) -->',
    '<!-- reviewed-through: 054667B (uppercase) -->',
    '<!-- reviewed-through: 054667bx -->',
    '<!-- reviewed-through: -->',
    '# Lessons',
  ]) {
    assert.equal(parseWatermark(line), null, line);
  }
});

test('fails when the LESSONS.md watermark is not a commit id', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(dir, 'LESSONS.md', '<!-- reviewed-through: pending (first audit) -->\n# Lessons\n');
  const errors = checkLessonsWatermark(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /hex commit id/);
});

test('detects broken relative markdown links and ignores fenced/inline code examples', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(
    dir,
    'docs/code-standards.md',
    [
      '# Standards',
      '',
      'Valid link: [Ops](agent-operations.md#section)',
      'Inline code ignored: `[fake](does-not-exist.md)`',
      '```markdown',
      '[fenced-fake](also-does-not-exist.md)',
      '```',
      'Broken link: [Missing](no-such-file.md)',
      '',
    ].join('\n')
  );

  const errors = checkMarkdownLinks(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /docs\/code-standards\.md:8: broken relative link "no-such-file\.md"/);
});

test('detects subsystem doc missing from docs/subsystems/README.md', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(dir, 'docs/subsystems/orphan.md', '# Orphan\n');

  const errors = checkSubsystemsIndex(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /docs\/subsystems\/orphan\.md/);
});

test('detects subsystem doc in a nested directory missing from docs/subsystems/README.md', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(dir, 'docs/subsystems/nested/deeper/orphan.md', '# Nested Orphan\n');
  // 嵌套目录里的 README.md 也是一份需要登记的文档，只有索引页自己的 README.md 被豁免
  writeFixtureFile(dir, 'docs/subsystems/nested/README.md', '# Nested Readme\n');

  const errors = checkSubsystemsIndex(dir);
  assert.equal(errors.length, 2);
  assert.match(errors.join('\n'), /docs\/subsystems\/nested\/deeper\/orphan\.md is not indexed/);
  assert.match(errors.join('\n'), /docs\/subsystems\/nested\/README\.md is not indexed/);
});

test('accepts nested subsystem docs registered by relative path (with or without ./ prefix)', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(
    dir,
    'docs/subsystems/README.md',
    [
      '# Subsystems',
      '',
      '| Name | Ref |',
      '| --- | --- |',
      '| Demo | [Demo](demo.md) |',
      '| A | [A](nested/a.md) |',
      '| B | [B](./nested/deeper/b.md#section) |',
      '',
    ].join('\n')
  );
  writeFixtureFile(dir, 'docs/subsystems/nested/a.md', '# A\n');
  writeFixtureFile(dir, 'docs/subsystems/nested/deeper/b.md', '# B\n');

  assert.deepEqual(checkSubsystemsIndex(dir), []);
});

test('a same-named doc in another directory does not count as the nested doc being indexed', (t) => {
  const dir = makeValidSandboxRepo(t);
  // 索引页只登记了顶层 demo.md；嵌套目录里的同名文件是另一份文档，必须单独登记
  writeFixtureFile(dir, 'docs/subsystems/nested/demo.md', '# Other Demo\n');

  const errors = checkSubsystemsIndex(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /docs\/subsystems\/nested\/demo\.md is not indexed/);
});

test('rejects unconditional cancel-in-progress: true on workflows triggered by push to main', (t) => {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(
    dir,
    '.github/workflows/ci.yml',
    [
      'name: CI',
      'on:',
      '  push:',
      '    branches: [main]',
      'concurrency:',
      '  group: ci-${{ github.ref }}',
      '  cancel-in-progress: true',
      '',
    ].join('\n')
  );

  const errors = checkWorkflowMainConcurrency(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /\.github\/workflows\/ci\.yml/);
});

function workflowErrors(t, lines) {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(dir, '.github/workflows/ci.yml', [...lines, ''].join('\n'));
  return checkWorkflowMainConcurrency(dir);
}

const UNSAFE_CANCEL_CASES = [
  ['scalar "on: push"', ['on: push', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['flow list "on: [push, pull_request]"', ['on: [push, pull_request]', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['block list "on: - push"', ['on:', '  - push', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['bare "push:" mapping', ['on:', '  push:', '  pull_request:', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['quoted \'true\'', ['on: push', 'concurrency:', '  group: g', "  cancel-in-progress: 'true'"]],
  ['double-quoted "true"', ['on: push', 'concurrency:', '  group: g', '  cancel-in-progress: "true"']],
  ['constant expression ${{ true }}', ['on: push', 'concurrency:', '  group: g', '  cancel-in-progress: ${{ true }}']],
  ['trailing comment', ['on: push', 'concurrency:', '  group: g', '  cancel-in-progress: true # fast']],
  ['job-level concurrency', ['on: push', 'jobs:', '  a:', '    concurrency:', '      group: g', '      cancel-in-progress: true', '    runs-on: ubuntu-latest']],
  ['branches glob matching main', ['on:', '  push:', "    branches: ['**']", 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['block branch list containing main', ['on:', '  push:', '    branches:', '      - release/*', '      - main', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['branches-ignore without main', ['on:', '  push:', '    branches-ignore: [develop]', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['inverted ref check', cancelExpr("github.ref == 'refs/heads/main'")],
  ['inverted ref check, different case', cancelExpr("github.ref == 'REFS/HEADS/MAIN'")],
  ['ref is merely non-empty', cancelExpr("github.ref != ''")],
  ['inverted event check', cancelExpr("github.event_name != 'pull_request'")],
  ['startsWith that matches main', cancelExpr("startsWith(github.ref, 'refs/heads/')")],
  ['ref_name equals main', cancelExpr("github.ref_name == 'main' || github.event_name == 'pull_request'")],
  ['unknown context value', cancelExpr('inputs.cancel')],
  ['unsupported operator', cancelExpr("github.ref > 'a'")],
  ['malformed expression', cancelExpr("github.ref != 'refs/heads/main")],
];

function cancelExpr(expr) {
  return ['on: push', 'concurrency:', '  group: g', `  cancel-in-progress: \${{ ${expr} }}`];
}

for (const [name, lines] of UNSAFE_CANCEL_CASES) {
  test(`workflow guard rejects unsafe cancel-in-progress: ${name}`, (t) => {
    const errors = workflowErrors(t, lines);
    assert.equal(errors.length, 1, `expected 1 error, got ${JSON.stringify(errors)}`);
  });
}

const SAFE_CANCEL_CASES = [
  ['pull_request only', ['on: pull_request', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['push to other branches only', ['on:', '  push:', '    branches: [develop]', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['branches-ignore main', ['on:', '  push:', '    branches-ignore:', '      - main', 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['negated main pattern', ['on:', '  push:', "    branches: ['**', '!main']", 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['tags-only push', ['on:', '  push:', "    tags: ['v*']", 'concurrency:', '  group: g', '  cancel-in-progress: true']],
  ['explicit false', ['on: push', 'concurrency:', '  group: g', '  cancel-in-progress: false']],
  ['ref-aware expression', ['on: push', 'concurrency:', '  group: g', "  cancel-in-progress: ${{ github.ref != 'refs/heads/main' }}"]],
  ['event-aware expression', ['on: [push, pull_request]', 'concurrency:', '  group: g', "  cancel-in-progress: ${{ github.event_name == 'pull_request' }}"]],
  ['commented-out true', ['on: push', 'concurrency:', '  group: g', '  # cancel-in-progress: true', '  cancel-in-progress: false']],
  ['negated startsWith', cancelExpr("!startsWith(github.ref, 'refs/heads/main')")],
  ['head_ref only set on pull requests', cancelExpr("github.head_ref != ''")],
  ['event or ref combination', cancelExpr("github.event_name == 'pull_request' || github.ref != 'refs/heads/main'")],
  ['parenthesised conjunction', cancelExpr("(github.ref_name != 'main') && github.event_name == 'push'")],
  ['quoted expression', ['on: push', 'concurrency:', '  group: g', `  cancel-in-progress: "\${{ github.ref != 'refs/heads/main' }}"`]],
];

for (const [name, lines] of SAFE_CANCEL_CASES) {
  test(`workflow guard accepts safe concurrency: ${name}`, (t) => {
    assert.deepEqual(workflowErrors(t, lines), []);
  });
}
