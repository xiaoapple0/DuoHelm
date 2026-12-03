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
