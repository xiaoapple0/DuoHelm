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
  checkToolchainDocs,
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

// ---- 被 push 到 main 的入口调用的工作流 ----

const calledWorkflow = (cancel) => ['on:', '  workflow_call:', 'concurrency:', '  group: g', `  cancel-in-progress: ${cancel}`, ''].join('\n');
const caller = (on, ...uses) =>
  [`on: ${on}`, 'jobs:', ...uses.flatMap((u, i) => [`  j${i}:`, `    uses: ${u}`]), ''].join('\n');

/** 在沙箱里写入一组工作流（ci.yml 换成无关的安全内容），返回并发守卫的错误。 */
function callErrors(t, files) {
  const dir = makeValidSandboxRepo(t);
  writeFixtureFile(dir, '.github/workflows/ci.yml', 'on: pull_request\n');
  for (const [name, text] of Object.entries(files)) writeFixtureFile(dir, `.github/workflows/${name}`, text);
  return checkWorkflowMainConcurrency(dir);
}

test('workflow guard checks workflows called by a push-to-main entry', (t) => {
  for (const uses of [
    './.github/workflows/go.yml',
    "'./.github/workflows/go.yml'",
    '"./.github/workflows/go.yml" # 注释',
  ]) {
    const errors = callErrors(t, { 'main.yml': caller('push', uses), 'go.yml': calledWorkflow('true') });
    assert.equal(errors.length, 1, `${uses}: ${JSON.stringify(errors)}`);
    assert.match(errors[0], /workflows\/go\.yml \(called from push to main via \.github\/workflows\/main\.yml\)/);
  }
  for (const main of [
    'on: push\njobs:\n  go: { uses: ./.github/workflows/go.yml }\n',
    'on: push\njobs:\n  go:\n    "uses": ./.github/workflows/go.yml\n',
  ]) {
    assert.equal(callErrors(t, { 'main.yml': main, 'go.yml': calledWorkflow('true') }).length, 1, main);
  }
  // 被调用方写安全值时不报
  assert.deepEqual(
    callErrors(t, {
      'main.yml': caller('push', './.github/workflows/go.yml'),
      'go.yml': calledWorkflow("${{ github.ref != 'refs/heads/main' }}"),
    }),
    []
  );
});

test('workflow guard follows indirect calls and terminates on cycles', (t) => {
  const link = (uses, cancel) => calledWorkflow(cancel) + ['jobs:', '  next:', `    uses: ./.github/workflows/${uses}`, ''].join('\n');
  const errors = callErrors(t, {
    'main.yml': caller('push', './.github/workflows/a.yml'),
    'a.yml': link('b.yml', 'false'),
    'b.yml': link('a.yml', 'true'),
  });
  assert.equal(errors.length, 1, JSON.stringify(errors));
  assert.match(errors[0], /workflows\/b\.yml \(called from push to main via \.github\/workflows\/a\.yml\)/);
});

test('workflow guard fails when a called workflow is missing or cannot be read', (t) => {
  for (const uses of [
    './.github/workflows/missing.yml',
    './.github/workflows/Go.yml', // 大小写不同：GitHub 找不到
    './.github/workflows/go.yml@main',
  ]) {
    const errors = callErrors(t, { 'main.yml': caller('push', uses), 'go.yml': calledWorkflow('false') });
    assert.equal(errors.length, 1, `${uses}: ${JSON.stringify(errors)}`);
    assert.match(errors[0], /main\.yml: calls .* which does not exist/);
  }
  for (const uses of ['>-\n      ./.github/workflows/go.yml', '\n      ./.github/workflows/go.yml', '*anchor']) {
    const errors = callErrors(t, { 'main.yml': caller('push', uses), 'go.yml': calledWorkflow('false') });
    assert.equal(errors.length, 1, `${JSON.stringify(uses)}: ${JSON.stringify(errors)}`);
    assert.match(errors[0], /main\.yml: cannot read the value of "uses:/);
  }
});

test('workflow guard ignores workflows that only pull-request workflows call', (t) => {
  assert.deepEqual(
    callErrors(t, {
      'main.yml': caller('pull_request', './.github/workflows/go.yml', './.github/workflows/missing.yml'),
      'go.yml': calledWorkflow('true'),
    }),
    []
  );
});

// ---- README 工具链版本表与真源文件一致（checkToolchainDocs） ----

const PYPROJECT = [
  '[project]',
  'name = "duohelm-sdk"',
  'requires-python = ">=3.11"',
  'dependencies = [',
  '  "duohelm-proto",',
  '  "grpcio==1.86.0",',
  '  "protobuf==7.36.2",',
  ']',
  '',
  '[dependency-groups]',
  'dev = [',
  '  "grpcio-tools==1.86.0",',
  '  "pyright[nodejs]==1.1.414",',
  '  "pytest==9.2.0",',
  '  "ruff==0.17.6",',
  ']',
  '',
].join('\n');

const LOCKED = {
  grpcio: '1.86.0',
  'grpcio-tools': '1.86.0',
  protobuf: '7.36.2',
  pyright: '1.1.414',
  pytest: '9.2.0',
  ruff: '0.17.6',
};

/** 按 uv.lock 的真实写法生成夹具；某个包的取值为 null 表示锁文件里没有它。 */
function lockFile(overrides = {}) {
  const versions = { ...LOCKED, ...overrides };
  const blocks = Object.entries(versions)
    .filter(([, v]) => v !== null)
    .map(([name, v]) => `[[package]]\nname = "${name}"\nversion = "${v}"\nsource = { registry = "https://pypi.org/simple" }\n`);
  return ['version = 1', 'requires-python = ">=3.11"', '', ...blocks].join('\n');
}

const TOOLCHAIN_FILES = {
  'go.mod': [
    'module example.com/demo',
    '',
    'go 1.26.0',
    '',
    'require (',
    '\tgoogle.golang.org/grpc v1.85.0',
    '\tconnectrpc.com/connect v1.21.1',
    ')',
    '',
  ].join('\n'),
  'Taskfile.yml': [
    "version: '3'",
    '',
    'vars:',
    '  BUF_VERSION: v1.76.0',
    '  GOLANGCI_LINT_VERSION: v2.15.0',
    '  UV_VERSION: 0.13.9',
    '',
  ].join('\n'),
  'sdk/python/pyproject.toml': PYPROJECT,
  'sdk/python/uv.lock': lockFile(),
  'proto/buf.gen.yaml': [
    '# 插件用 go run <模块>@<固定版本> 调用',
    'version: v2',
    'plugins:',
    '  - local: [go, run, google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12]',
    '    out: gen/go',
    '  - local: [go, run, google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2]',
    '    out: gen/go',
    '  - local: [go, run, connectrpc.com/connect/cmd/protoc-gen-connect-go@v1.21.1]',
    '    out: gen/go',
    '',
  ].join('\n'),
  '.github/workflows/go.yml': [
    'name: Go',
    'on:',
    '  push:',
    '    branches: [main]',
    'concurrency:',
    '  group: g',
    "  cancel-in-progress: ${{ github.ref != 'refs/heads/main' }}",
    'env:',
    '  TASK: go run github.com/go-task/task/v3/cmd/task@v3.55.0',
    'jobs:',
    '  lint:',
    '    steps:',
    '      - uses: actions/setup-node@v4',
    '        with:',
    '          node-version: 22',
    '      - name: Read uv version from Taskfile.yml',
    '        run: |',
    "          v=$(sed -n 's/^  UV_VERSION: *//p' Taskfile.yml | tr -d '\\r')",
    '          echo "UV_VERSION=$v" >> "$GITHUB_ENV"',
    '      - uses: astral-sh/setup-uv@v5',
    '        with:',
    '          version: ${{ env.UV_VERSION }}',
    '',
  ].join('\n'),
  'README.md': [
    '# Demo',
    '',
    '| 工具 | 版本 | 真源文件 |',
    '| --- | --- | --- |',
    '| Go | 1.26.0 | `go.mod` |',
    '| Node.js | ≥ 22 | workflows |',
    '| Buf CLI | v1.76.0 | `Taskfile.yml` |',
    '| golangci-lint | v2.15.0 | `Taskfile.yml` |',
    '| go-task | v3.55.0 | `go.yml` |',
    '| protoc-gen-go | v1.36.12 | `proto/buf.gen.yaml` |',
    '| protoc-gen-go-grpc | v1.6.2 | `proto/buf.gen.yaml` |',
    '| protoc-gen-connect-go | v1.21.1 | `proto/buf.gen.yaml` |',
    '| connectrpc.com/connect | v1.21.1 | `go.mod`（须与 protoc-gen-connect-go 同版本） |',
    '| uv | 0.13.9 | `Taskfile.yml` |',
    '| Python | ≥ 3.11 | `sdk/python/pyproject.toml` |',
    '| ruff | 0.17.6 | pyproject |',
    '| pyright | 1.1.414 | pyproject |',
    '| pytest | 9.2.0 | pyproject |',
    '| grpcio | 1.86.0 | pyproject |',
    '| grpcio-tools | 1.86.0 | pyproject |',
    '| protobuf | 7.36.2 | pyproject |',
    '',
  ].join('\n'),
};

function makeToolchainRepo(t, overrides = {}) {
  const dir = makeValidSandboxRepo(t);
  const files = { ...TOOLCHAIN_FILES, ...overrides };
  for (const [rel, content] of Object.entries(files)) {
    if (content === null) {
      fs.rmSync(path.join(dir, rel), { force: true });
    } else {
      writeFixtureFile(dir, rel, content);
    }
  }
  return dir;
}

test('toolchain guard accepts a README table that matches every source', (t) => {
  const dir = makeToolchainRepo(t);
  assert.deepEqual(checkToolchainDocs(dir), []);
  assert.deepEqual(checkRepo(dir), []);
});

test('toolchain guard does not apply to a repository without any Go toolchain file', (t) => {
  const dir = makeValidSandboxRepo(t);
  assert.deepEqual(checkToolchainDocs(dir), []);
});

test('toolchain guard tolerates CRLF line endings in the sources and README', (t) => {
  const crlf = Object.fromEntries(Object.entries(TOOLCHAIN_FILES).map(([k, v]) => [k, v.replace(/\n/g, '\r\n')]));
  const dir = makeToolchainRepo(t, crlf);
  assert.deepEqual(checkToolchainDocs(dir), []);
});

const SOURCE_DRIFT_CASES = [
  ['Go', 'go.mod', '1.26.0', '1.26.1'],
  ['Buf CLI', 'Taskfile.yml', 'v1.76.0', 'v1.77.0'],
  ['golangci-lint', 'Taskfile.yml', 'v2.15.0', 'v2.16.0'],
  ['go-task', '.github/workflows/go.yml', 'v3.55.0', 'v3.56.0'],
  ['protoc-gen-go', 'proto/buf.gen.yaml', 'protoc-gen-go@v1.36.12', 'protoc-gen-go@v1.37.0'],
  ['protoc-gen-go-grpc', 'proto/buf.gen.yaml', 'protoc-gen-go-grpc@v1.6.2', 'protoc-gen-go-grpc@v1.7.0'],
  ['Node.js', '.github/workflows/go.yml', 'node-version: 22', 'node-version: 24'],
];

for (const [tool, file, from, to] of SOURCE_DRIFT_CASES) {
  test(`toolchain guard fails when ${file} moves ${tool} away from the README table`, (t) => {
    const changed = TOOLCHAIN_FILES[file].replace(from, to);
    assert.notEqual(changed, TOOLCHAIN_FILES[file], 'fixture replacement must change the source');
    const errors = checkToolchainDocs(makeToolchainRepo(t, { [file]: changed }));
    assert.equal(errors.length, 1, errors.join('\n'));
    assert.match(errors[0], new RegExp(`README\\.md toolchain table lists ${tool.replace('.', '\\.')} `));
  });
}

// Connect 生成器与运行库必须同版本。两个工具各占 README 一行，单边漂移会同时触发“与 README 不符”和“两者不等”两条错误。
for (const [tool, file, from, to] of [
  ['protoc-gen-connect-go', 'proto/buf.gen.yaml', 'protoc-gen-connect-go@v1.21.1', 'protoc-gen-connect-go@v1.22.0'],
  ['connectrpc.com/connect', 'go.mod', 'connectrpc.com/connect v1.21.1', 'connectrpc.com/connect v1.22.0'],
]) {
  test('toolchain guard fails when ' + file + ' moves ' + tool + ' away from the README table and from its counterpart', (t) => {
    const changed = TOOLCHAIN_FILES[file].replace(from, to);
    assert.notEqual(changed, TOOLCHAIN_FILES[file], 'fixture replacement must change the source');
    const errors = checkToolchainDocs(makeToolchainRepo(t, { [file]: changed }));
    assert.equal(errors.length, 2, errors.join('\n'));
    assert.ok(errors.some((e) => e.includes('README.md toolchain table lists ' + tool + ' ')), errors.join('\n'));
    assert.ok(errors.some((e) => /protoc-gen-connect-go .* but .*connectrpc\.com\/connect /.test(e)), errors.join('\n'));
  });
}

test('toolchain guard fails when protoc-gen-connect-go and connectrpc.com/connect differ even though each matches its own README row', (t) => {
  // 对抗性绕过：把生成器与 README 对应行一起升级，运行库与它的 README 行保持不动。逐行与 README 核对时两边都“一致”。
  const buf = TOOLCHAIN_FILES['proto/buf.gen.yaml'].replace('protoc-gen-connect-go@v1.21.1', 'protoc-gen-connect-go@v1.22.0');
  const readme = TOOLCHAIN_FILES['README.md'].replace('| protoc-gen-connect-go | v1.21.1 |', '| protoc-gen-connect-go | v1.22.0 |');
  assert.notEqual(buf, TOOLCHAIN_FILES['proto/buf.gen.yaml']);
  assert.notEqual(readme, TOOLCHAIN_FILES['README.md']);
  const errors = checkToolchainDocs(makeToolchainRepo(t, { 'proto/buf.gen.yaml': buf, 'README.md': readme }));
  assert.equal(errors.length, 1, errors.join('\n'));
  assert.match(errors[0], /proto\/buf\.gen\.yaml pins protoc-gen-connect-go v1\.22\.0 but go\.mod requires connectrpc\.com\/connect v1\.21\.1/);

  // 反向：运行库与 README 行一起升级。
  const goMod = TOOLCHAIN_FILES['go.mod'].replace('connectrpc.com/connect v1.21.1', 'connectrpc.com/connect v1.22.0');
  const readme2 = TOOLCHAIN_FILES['README.md'].replace('| connectrpc.com/connect | v1.21.1 |', '| connectrpc.com/connect | v1.22.0 |');
  const errors2 = checkToolchainDocs(makeToolchainRepo(t, { 'go.mod': goMod, 'README.md': readme2 }));
  assert.equal(errors2.length, 1, errors2.join('\n'));
  assert.match(errors2[0], /pins protoc-gen-connect-go v1\.21\.1 but go\.mod requires connectrpc\.com\/connect v1\.22\.0/);

  // 两边都升级并同步 README：通过。
  const buf3 = buf;
  const goMod3 = goMod;
  const readme3 = readme.replace('| connectrpc.com/connect | v1.21.1 |', '| connectrpc.com/connect | v1.22.0 |');
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { 'proto/buf.gen.yaml': buf3, 'go.mod': goMod3, 'README.md': readme3 })), []);
});

test('toolchain guard reads the connect-go runtime version from go.mod in every require form, and only for the v1 module path', (t) => {
  const withGoMod = (text) => checkToolchainDocs(makeToolchainRepo(t, { 'go.mod': text }));
  const head = 'module example.com/demo\n\ngo 1.26.0\n\n';
  // 单行 require、require 块、带 // indirect 的写法都读得到
  assert.deepEqual(withGoMod(head + 'require connectrpc.com/connect v1.21.1\n'), []);
  assert.deepEqual(withGoMod(head + 'require (\n\tconnectrpc.com/connect v1.21.1 // indirect\n)\n'), []);
  // 另一个主版本的模块路径（/v2）、被注释掉的行都不算：按“读不到”报错，而不是当成匹配
  for (const text of [
    head + 'require connectrpc.com/connect/v2 v2.0.2\n',
    head + '// require connectrpc.com/connect v1.21.1\n',
    head + 'require google.golang.org/grpc v1.85.0\n',
  ]) {
    const errors = withGoMod(text);
    assert.equal(errors.length, 1, errors.join('\n'));
    assert.match(errors[0], /cannot read the connectrpc\.com\/connect version from go\.mod/);
  }
  // 同一文件里出现两个不同版本：冲突，不取其一
  const conflict = withGoMod(head + 'require (\n\tconnectrpc.com/connect v1.21.1\n\tconnectrpc.com/connect v1.20.0\n)\n');
  assert.equal(conflict.length, 1, conflict.join('\n'));
  assert.match(conflict[0], /conflicting versions/);
});

test('toolchain guard fails when a README row is missing or duplicated, or README.md is gone', (t) => {
  const withoutRow = TOOLCHAIN_FILES['README.md'].replace(/^\| golangci-lint .*\n/m, '');
  const missing = checkToolchainDocs(makeToolchainRepo(t, { 'README.md': withoutRow }));
  assert.equal(missing.length, 1);
  assert.match(missing[0], /exactly one "\| golangci-lint \| \.\.\. \|" row \(found 0\)/);

  const duplicated = TOOLCHAIN_FILES['README.md'] + '| Go | 1.26.0 | 另一处 |\n';
  const dup = checkToolchainDocs(makeToolchainRepo(t, { 'README.md': duplicated }));
  assert.equal(dup.length, 1);
  assert.match(dup[0], /"\| Go \| \.\.\. \|" row \(found 2\)/);

  const gone = checkToolchainDocs(makeToolchainRepo(t, { 'README.md': null }));
  assert.equal(gone.length, 1);
  assert.match(gone[0], /README\.md is missing/);
});

test('toolchain guard treats an unreadable or missing source as unknown, not as matching', (t) => {
  const noVersion = TOOLCHAIN_FILES['Taskfile.yml'].replace('  BUF_VERSION: v1.76.0\n', '');
  const unreadable = checkToolchainDocs(makeToolchainRepo(t, { 'Taskfile.yml': noVersion }));
  assert.equal(unreadable.length, 1);
  assert.match(unreadable[0], /cannot read the Buf CLI version from Taskfile\.yml: no version found/);

  const conflicting = TOOLCHAIN_FILES['Taskfile.yml'] + '  BUF_VERSION: v1.99.0\n';
  const conflict = checkToolchainDocs(makeToolchainRepo(t, { 'Taskfile.yml': conflicting }));
  assert.equal(conflict.length, 1);
  assert.match(conflict[0], /conflicting versions v1\.76\.0, v1\.99\.0/);

  // 只剩 go.mod 时，其余真源缺失必须报错，不能因为“没有触发文件”而放过
  const onlyGoMod = makeToolchainRepo(t, { 'Taskfile.yml': null, 'proto/buf.gen.yaml': null });
  const errors = checkToolchainDocs(onlyGoMod);
  assert.ok(errors.some((e) => /Taskfile\.yml \(for Buf CLI\) is missing/.test(e)), errors.join('\n'));
  assert.ok(errors.some((e) => /proto\/buf\.gen\.yaml \(for protoc-gen-go\) is missing/.test(e)), errors.join('\n'));
});

test('toolchain guard ignores commented-out plugin lines', (t) => {
  const commented = TOOLCHAIN_FILES['proto/buf.gen.yaml'] + '#  - local: [go, run, x/cmd/protoc-gen-go@v0.0.1]\n';
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { 'proto/buf.gen.yaml': commented })), []);
});

test('toolchain guard requires every workflow to agree on a plain Node major version', (t) => {
  const quoted = TOOLCHAIN_FILES['.github/workflows/go.yml'].replace('node-version: 22', "node-version: '22.x'");
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/go.yml': quoted })), []);

  const second = ['on: pull_request', 'jobs:', '  a:', '    steps:', '      - with:', '          node-version: 20', ''].join(
    '\n'
  );
  const disagree = checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/extra.yml': second }));
  assert.equal(disagree.length, 1);
  assert.match(disagree[0], /different node-version majors \(20, 22\)/);

  const lts = TOOLCHAIN_FILES['.github/workflows/go.yml'].replace('node-version: 22', 'node-version: lts/*');
  const notPlain = checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/go.yml': lts }));
  assert.equal(notPlain.length, 1);
  assert.match(notPlain[0], /not a plain major version/);

  const none = TOOLCHAIN_FILES['.github/workflows/go.yml'].replace(/\s+- uses: actions\/setup-node@v4\n\s+with:\n\s+node-version: 22\n/, '\n');
  const missing = checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/go.yml': none }));
  assert.equal(missing.length, 1, missing.join('\n'));
  assert.match(missing[0], /no node-version found/);
});

test('toolchain guard also checks task invocations and Node requirements repeated in prose docs', (t) => {
  const readme = TOOLCHAIN_FILES['README.md'];
  const goodProse =
    '\n运行 `go run github.com/go-task/task/v3/cmd/task@v3.55.0 test`，需要 **Node.js ≥ 22**。\n';
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { 'README.md': readme + goodProse })), []);

  for (const [rel, base] of [
    ['README.md', readme],
    ['AGENTS.md', '# agents\n'],
    ['docs/code-standards.md', '# standards\n'],
  ]) {
    const staleTask = checkToolchainDocs(
      makeToolchainRepo(t, {
        [rel]: base + '\ngo run github.com/go-task/task/v3/cmd/task@v3.54.0 test\n',
      })
    );
    assert.equal(staleTask.length, 1, `${rel}: ${staleTask.join('\n')}`);
    assert.match(staleTask[0], new RegExp(`^${rel.replace('.', '\.')} invokes task@v3\.54\.0 but `));

    const staleNode = checkToolchainDocs(makeToolchainRepo(t, { [rel]: base + '\n需要 Node.js ≥ 20 与 Git。\n' }));
    assert.equal(staleNode.length, 1, `${rel}: ${staleNode.join('\n')}`);
    assert.match(staleNode[0], new RegExp(`^${rel.replace('.', '\.')} requires "Node\.js ≥ 20" but `));
  }
});

// ---- Python 工具链：uv 版本、pyproject 固定包与 uv.lock（checkToolchainDocs） ----

function expectOneError(errors, pattern) {
  assert.equal(errors.length, 1, errors.join('\n'));
  assert.match(errors[0], pattern);
}

test('toolchain guard fails when Taskfile.yml moves uv or pyproject moves Python away from the README table', (t) => {
  const uv = TOOLCHAIN_FILES['Taskfile.yml'].replace('UV_VERSION: 0.13.9', 'UV_VERSION: 0.14.0');
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, { 'Taskfile.yml': uv })), /README\.md toolchain table lists uv as "0\.13\.9" but Taskfile\.yml says "0\.14\.0"/);

  const py = TOOLCHAIN_FILES['sdk/python/pyproject.toml'].replace('>=3.11', '>=3.12');
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': py })), /lists Python as "≥ 3\.11" but sdk\/python\/pyproject\.toml says "≥ 3\.12"/);
});

for (const name of Object.keys(LOCKED)) {
  test(`toolchain guard requires pyproject, uv.lock and the README to agree on ${name}`, (t) => {
    const pinned = (v) => TOOLCHAIN_FILES['sdk/python/pyproject.toml'].replace(new RegExp(`"(${name}(?:\\[nodejs\\])?)==${LOCKED[name].replace(/\./g, '\\.')}"`), `"$1==${v}"`);
    assert.notEqual(pinned('9.9.9'), TOOLCHAIN_FILES['sdk/python/pyproject.toml']);

    // 只改 pyproject：README 与 uv.lock 都落后
    const onlyPyproject = checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': pinned('9.9.9') }));
    assert.ok(onlyPyproject.some((e) => new RegExp(`uv\\.lock locks ${name} to ${LOCKED[name].replace(/\./g, '\\.')} but .*pins 9\\.9\\.9`).test(e)), onlyPyproject.join('\n'));
    assert.ok(onlyPyproject.some((e) => new RegExp(`README\\.md toolchain table lists ${name} as`).test(e)), onlyPyproject.join('\n'));

    // 只改 uv.lock：pyproject 与 README 一致，锁文件分叉
    const onlyLock = checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/uv.lock': lockFile({ [name]: '9.9.9' }) }));
    expectOneError(onlyLock, new RegExp(`uv\\.lock locks ${name} to 9\\.9\\.9 but sdk/python/pyproject\\.toml pins `));

    // 锁文件里没有这个包
    expectOneError(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/uv.lock': lockFile({ [name]: null }) })), new RegExp(`uv\\.lock has no locked ${name} `));
  });
}

test('toolchain guard treats a missing or conflicting uv.lock and an unpinned package as unknown', (t) => {
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/uv.lock': null })), /uv\.lock is missing/);

  const twice = TOOLCHAIN_FILES['sdk/python/uv.lock'] + '\n[[package]]\nname = "ruff"\nversion = "0.0.1"\n';
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/uv.lock': twice })), /locks ruff to several different versions/);

  // CRLF 的锁文件与 pyproject 与 LF 等价
  const crlfLock = TOOLCHAIN_FILES['sdk/python/uv.lock'].replace(/\n/g, '\r\n');
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/uv.lock': crlfLock })), []);

  // 范围写法不是精确固定：读不到就是 unknown，而不是“匹配”
  const ranged = TOOLCHAIN_FILES['sdk/python/pyproject.toml'].replace('"ruff==0.17.6"', '"ruff>=0.17.6"');
  const errors = checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': ranged }));
  expectOneError(errors, /cannot read the ruff version from sdk\/python\/pyproject\.toml: no version found/);

  // 同一个包固定两次且版本不同
  const dup = TOOLCHAIN_FILES['sdk/python/pyproject.toml'].replace('  "ruff==0.17.6",', '  "ruff==0.17.6",\n  "ruff==0.18.0",');
  const dupErrors = checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': dup }));
  assert.ok(dupErrors.some((e) => /cannot read the ruff version .*conflicting versions 0\.17\.6, 0\.18\.0/.test(e)), dupErrors.join('\n'));

});

test('toolchain guard reports every Python source as missing when sdk/python/pyproject.toml is gone', (t) => {
  const errors = checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': null }));
  assert.ok(errors.some((e) => /sdk\/python\/pyproject\.toml \(for Python\) is missing/.test(e)), errors.join('\n'));
  assert.ok(errors.some((e) => /sdk\/python\/pyproject\.toml \(for grpcio-tools\) is missing/.test(e)), errors.join('\n'));
});

test('toolchain guard reads TOML with comments and quotes like TOML does', (t) => {
  // 被注释掉的固定版本不算数，行尾注释不影响读取，字符串里的 # 不是注释
  const commented = TOOLCHAIN_FILES['sdk/python/pyproject.toml']
    .replace('  "ruff==0.17.6",', '  "ruff==0.17.6", # 固定版本\n  # "ruff==0.18.0",')
    .replace('name = "duohelm-sdk"', 'name = "duohelm-sdk#1"');
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': commented })), []);

  const onlyCommented = TOOLCHAIN_FILES['sdk/python/pyproject.toml'].replace('  "ruff==0.17.6",', '  # "ruff==0.17.6",');
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': onlyCommented })), /cannot read the ruff version from sdk\/python\/pyproject\.toml: no version found/);

  const crlf = TOOLCHAIN_FILES['sdk/python/pyproject.toml'].replace(/\n/g, '\r\n');
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { 'sdk/python/pyproject.toml': crlf })), []);
});

test('toolchain guard requires grpcio and grpcio-tools to be the same version', (t) => {
  const pyproject = TOOLCHAIN_FILES['sdk/python/pyproject.toml'].replace('"grpcio-tools==1.86.0"', '"grpcio-tools==1.85.0"');
  const readme = TOOLCHAIN_FILES['README.md'].replace('| grpcio-tools | 1.86.0 |', '| grpcio-tools | 1.85.0 |');
  const errors = checkToolchainDocs(
    makeToolchainRepo(t, { 'sdk/python/pyproject.toml': pyproject, 'sdk/python/uv.lock': lockFile({ 'grpcio-tools': '1.85.0' }), 'README.md': readme })
  );
  expectOneError(errors, /pins grpcio 1\.86\.0 but grpcio-tools 1\.85\.0/);
});

// ---- 工作流里的 uv 安装方式 ----

const SETUP_UV_STEPS = (version) => [
  '      - uses: astral-sh/setup-uv@v5',
  '        with:',
  `          version: ${version}`,
];

function withGoWorkflow(replaceFn) {
  return { '.github/workflows/go.yml': replaceFn(TOOLCHAIN_FILES['.github/workflows/go.yml']) };
}

function replaceSetupUv(version) {
  return (text) => {
    const next = text.replace(/ {6}- uses: astral-sh\/setup-uv@v5\n {8}with:\n {10}version: .*\n/, SETUP_UV_STEPS(version).join('\n') + '\n');
    assert.notEqual(next, text, 'fixture replacement must change the workflow');
    return next;
  };
}

test('uv workflow guard accepts a literal version equal to Taskfile.yml and a quoted one', (t) => {
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withGoWorkflow(replaceSetupUv('0.13.9')))), []);
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withGoWorkflow(replaceSetupUv('"0.13.9"')))), []);
  const crlf = replaceSetupUv('0.13.9')(TOOLCHAIN_FILES['.github/workflows/go.yml']).replace(/\n/g, '\r\n');
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/go.yml': crlf })), []);
});

for (const [name, version, pattern] of [
  ['a different literal version', '0.13.8', /setup-uv installs uv "0\.13\.8" but Taskfile\.yml says "0\.13\.9"/],
  ['latest', 'latest', /installs uv "latest" but Taskfile\.yml says/],
  ['a version range', '">=0.13"', /installs uv ">=0\.13" but Taskfile\.yml says/],
  ['another expression', '${{ env.OTHER }}', /installs uv "\$\{\{ env\.OTHER \}\}" but Taskfile\.yml says/],
]) {
  test(`uv workflow guard fails when setup-uv installs ${name}`, (t) => {
    expectOneError(checkToolchainDocs(makeToolchainRepo(t, withGoWorkflow(replaceSetupUv(version)))), pattern);
  });
}

test('uv workflow guard fails when setup-uv has no version, two versions, or env.UV_VERSION has no reader', (t) => {
  const noVersion = withGoWorkflow((text) => text.replace(/ {8}with:\n {10}version: \$\{\{ env\.UV_VERSION \}\}\n/, ''));
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, noVersion)), /setup-uv must set exactly one "version:" \(found 0\)/);

  const two = withGoWorkflow((text) => text.replace('          version: ${{ env.UV_VERSION }}\n', '          version: ${{ env.UV_VERSION }}\n          version: 0.13.9\n'));
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, two)), /setup-uv must set exactly one "version:" \(found 2\)/);

  // 注释里的 version 不算
  const commentedOnly = withGoWorkflow((text) => text.replace('          version: ${{ env.UV_VERSION }}\n', '          # version: 0.13.9\n'));
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, commentedOnly)), /setup-uv must set exactly one "version:" \(found 0\)/);

  // env.UV_VERSION 必须有从 Taskfile.yml 读值并写入 GITHUB_ENV 的步骤
  const noReader = withGoWorkflow((text) => text.replace(/ {6}- name: Read uv version from Taskfile\.yml\n {8}run: \|\n.*\n.*\n/, ''));
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, noReader)), /version uses env\.UV_VERSION but this job has no step that reads UV_VERSION from Taskfile\.yml/);

  // 下一个步骤里的 version 不属于 setup-uv
  const nextStep = withGoWorkflow((text) =>
    text.replace(/ {8}with:\n {10}version: \$\{\{ env\.UV_VERSION \}\}\n/, '') + '      - uses: other/action@v1\n        with:\n          version: 0.13.9\n'
  );
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, nextStep)), /setup-uv must set exactly one "version:" \(found 0\)/);
});

test('uv workflow guard only allows pip with an exact pin and never the install script', (t) => {
  const withRun = (line) => ({ '.github/workflows/extra.yml': ['on: pull_request', 'jobs:', '  a:', '    steps:', `      - run: ${line}`, ''].join('\n') });

  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withRun('python -m pip install uv==0.13.9'))), []);
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install ruff==0.17.6'))), []);

  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install uv'))), /extra\.yml:5: pip installs uv "unpinned"/);
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('python -m pip install --upgrade uv'))), /pip installs uv "unpinned"/);
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('pipx install uv==0.13.8'))), /pip installs uv "0\.13\.8" but Taskfile\.yml says "0\.13\.9"/);
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('curl -LsSf https://astral.sh/uv/install.sh | sh'))), /installs uv with the upstream install script/);
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('curl -LsSf https://astral.sh/uv/0.13.9/install.sh | sh'))), /installs uv with the upstream install script/);

  // 注释里的安装命令不算
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withRun('echo ok # pip install uv'))), []);
});

test('uv workflow guard rejects every non-exact pip spelling of uv and checks every occurrence on a line', (t) => {
  const withRun = (line) => ({ '.github/workflows/extra.yml': ['on: pull_request', 'jobs:', '  a:', '    steps:', `      - run: ${line}`, ''].join('\n') });

  // `uv===x`、`uv=x`、范围等写法都不是 `==<UV_VERSION>`；以前的正则把 `=` 排除在外而整行漏检。
  for (const [spelling, shown] of [
    ['uv===0.13.9', '===0.13.9'],
    ['uv=0.13.9', '=0.13.9'],
    ['uv>=0.13.9', '>=0.13.9'],
    ['uv~=0.13.9', '~=0.13.9'],
    ['"uv>=0.13"', '>=0.13'],
    ['uv == 0.13.8', '0.13.8'],
  ]) {
    const errors = checkToolchainDocs(makeToolchainRepo(t, withRun(`pip install ${spelling}`)));
    expectOneError(errors, new RegExp(`pip installs uv "${shown.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}" but Taskfile\\.yml says "0\\.13\\.9"`));
  }

  // 同一行里第一个 uv 合规、第二个不合规，不能只看第一个。
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install uv==0.13.9 uv'))), /pip installs uv "unpinned"/);
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install uv==0.13.9 uv==0.13.8'))), /pip installs uv "0\.13\.8"/);
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install uv==0.13.9 ruff==0.17.6'))), []);

  // `&&` 之后的 uv 是命令不是 pip 的参数；但 `&&` 之后再来一条 pip install uv 仍要检查。
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install uv==0.13.9 && uv --version'))), []);
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install ruff==0.17.6 && uv sync'))), []);
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, withRun('pip install ruff==0.17.6 && pip install uv'))), /pip installs uv "unpinned"/);
});

test('uv workflow guard also checks setup-uv written with quotes or different case', (t) => {
  for (const uses of ["'astral-sh/setup-uv@v5'", '"astral-sh/setup-uv@v5"', 'Astral-SH/Setup-UV@v5']) {
    const rewrite = (version) =>
      withGoWorkflow((text) => text.replace('- uses: astral-sh/setup-uv@v5', `- uses: ${uses}`).replace('version: ${{ env.UV_VERSION }}', `version: ${version}`));
    assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, rewrite('0.13.9'))), [], `accepts a correct step written as ${uses}`);
    expectOneError(checkToolchainDocs(makeToolchainRepo(t, rewrite('0.13.8'))), /setup-uv installs uv "0.13.8" but Taskfile.yml says "0.13.9"/);
  }
});

test('uv workflow guard requires the Taskfile.yml reader in the same job as the env.UV_VERSION setup-uv', (t) => {
  const reader = [
    '      - name: Read uv version from Taskfile.yml',
    '        run: |',
    "          v=$(sed -n 's/^  UV_VERSION: *//p' Taskfile.yml | tr -d '\\r')",
    '          echo "UV_VERSION=$v" >> "$GITHUB_ENV"',
  ];
  const setup = ['      - uses: astral-sh/setup-uv@v5', '        with:', '          version: ${{ env.UV_VERSION }}'];
  const workflow = (jobA, jobB) => ({ '.github/workflows/multi.yml': ['on: pull_request', 'jobs:', '  a:', '    steps:', ...jobA, '  b:', '    steps:', ...jobB, ''].join('\n') });

  // 各 job 自己读取：通过。
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, workflow([...reader, ...setup], [...reader, ...setup]))), []);
  // 读取步骤只在 job a，job b 引用 env.UV_VERSION 却没有读取：job b 必须报错（旧实现按整文件判定会放过）。
  const errors = checkToolchainDocs(makeToolchainRepo(t, workflow([...reader, ...setup], setup)));
  expectOneError(errors, /multi\.yml:\d+: version uses env\.UV_VERSION but this job has no step that reads UV_VERSION/);
  assert.match(errors[0], /multi\.yml:14:/, 'the error must point at the setup-uv step of job b');
  // 读取步骤写在后一个 job 里也不能给前一个 job 兜底。
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, workflow(setup, [...reader, ...setup]))), /multi\.yml:\d+: version uses env\.UV_VERSION/);
});

test('toolchain guard requires every workflow to invoke the same task version as go.yml', (t) => {
  const python = ['on: pull_request', 'env:', '  TASK: go run github.com/go-task/task/v3/cmd/task@v3.55.0', 'jobs: {}', ''].join('\n');
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/python.yml': python })), []);

  const stale = python.replace('v3.55.0', 'v3.54.0');
  expectOneError(checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/python.yml': stale })), /python\.yml invokes task@v3\.54\.0 but \.github\/workflows\/go\.yml says "v3\.55\.0"/);

  const commented = python.replace('  TASK:', '  # TASK:').replace('v3.55.0', 'v3.54.0') + '  TASK: go run github.com/go-task/task/v3/cmd/task@v3.55.0\n';
  assert.deepEqual(checkToolchainDocs(makeToolchainRepo(t, { '.github/workflows/python.yml': commented })), []);
});
