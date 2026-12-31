/**
 * scripts/main-ci-scope.mjs 的离线测试，以及 main.yml 与被调用工作流的结构测试（触发器、检查名、矩阵、机器、缓存配置与
 * 填充命令）。结构测试读取真实工作流文件，表达式按不同上下文求值，不只比对字符串。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { evaluateExpression } from './check-repo-guards.mjs';
import {
  createApi,
  decideScope,
  KEPT_WHEN_VERIFIED,
  main,
  renderSummary,
  REQUIRED_CHECKS,
  SKIPPED_WHEN_VERIFIED,
} from './main-ci-scope.mjs';
import { isolatedEnv } from './test-support.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const readWorkflow = (name) => fs.readFileSync(path.join(REPO, '.github', 'workflows', name), 'utf8').replace(/\r\n/g, '\n');

// ---- 只覆盖本仓库工作流写法的 YAML 子集解析器；遇到认不出的结构直接抛出 ----

function stripComment(line) {
  let quote = null;
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (quote) {
      if (c === quote) quote = null;
    } else if (c === '"' || c === "'") quote = c;
    else if (c === '#' && (i === 0 || /\s/.test(line[i - 1]))) return line.slice(0, i);
  }
  return line;
}

function scalar(raw) {
  const v = raw.trim();
  if (v.startsWith('[')) return v.slice(1, -1).split(',').map(scalar).filter((x) => x !== '');
  if (v.length >= 2 && v.startsWith("'") && v.endsWith("'")) return v.slice(1, -1).replace(/''/g, "'");
  if (v.length >= 2 && v.startsWith('"') && v.endsWith('"')) return v.slice(1, -1);
  if (v === 'true' || v === 'false') return v === 'true';
  return v;
}

function parseYaml(text) {
  const lines = text.split('\n');
  let pos = 0;
  const indentOf = (l) => l.length - l.trimStart().length;
  const skipBlank = () => {
    while (pos < lines.length && stripComment(lines[pos]).trim() === '') pos++;
  };

  function blockScalar(parentIndent) {
    const out = [];
    let indent = null;
    for (; pos < lines.length; pos++) {
      const l = lines[pos];
      if (l.trim() !== '' && indentOf(l) <= parentIndent) break;
      if (indent === null && l.trim() !== '') indent = indentOf(l);
      out.push(l.slice(indent ?? 0));
    }
    return out.join('\n').replace(/\n+$/, '\n');
  }

  function node(minIndent) {
    skipBlank();
    if (pos >= lines.length || indentOf(lines[pos]) < minIndent) return null;
    const indent = indentOf(lines[pos]);
    const isSeq = lines[pos].trim().startsWith('- ');
    const result = isSeq ? [] : {};
    while (pos < lines.length && indentOf(lines[pos]) === indent) {
      const body = stripComment(lines[pos]).trim();
      if (isSeq) {
        assert.ok(body.startsWith('- '), `认不出的序列行：${lines[pos]}`);
        const item = body.slice(2);
        if (/^[\w-]+:( |$)/.test(item)) {
          lines[pos] = `${' '.repeat(indent + 2)}${lines[pos].slice(indent + 2)}`;
          result.push(node(indent + 2));
        } else {
          result.push(scalar(item));
          pos++;
        }
      } else {
        const m = /^([\w.-]+|"[^"]*"|'[^']*'):(?: (.*))?$/.exec(body);
        assert.ok(m, `认不出的映射行：${lines[pos]}`);
        const key = scalar(m[1]);
        const value = (m[2] ?? '').trim();
        assert.ok(!(key in result), `重复的键 ${key}`);
        pos++;
        if (value === '|') result[key] = blockScalar(indent);
        else if (value === '') result[key] = node(indent + 1);
        else result[key] = scalar(value);
      }
      skipBlank();
    }
    assert.ok(pos >= lines.length || indentOf(lines[pos]) < indent, `缩进认不出：${lines[pos]}`);
    return result;
  }

  return node(0);
}

// ---- 表达式与 job 展开 ----

/** evaluateExpression 不支持 always() / cancelled() / fromJSON()：前两者换成常量，后者取出参数求值再 JSON.parse。 */
function evaluate(expression, context) {
  const src = String(expression)
    .replace(/^\$\{\{([\s\S]*)\}\}$/, '$1')
    .trim();
  const from = /^fromJSON\(([\s\S]*)\)$/.exec(src);
  if (from) return JSON.parse(evaluate(from[1], context));
  const constant = src.replace(/\balways\(\)/g, 'true').replace(/\bcancelled\(\)/g, 'false');
  return evaluateExpression(constant, new Map(Object.entries(context)));
}

const interpolate = (value, context) =>
  typeof value === 'string' && value.includes('${{')
    ? /^\$\{\{(?:(?!\}\}).)*\}\}$/.test(value)
      ? evaluate(value, context)
      : value.replace(/\$\{\{.*?\}\}/g, (m) => String(evaluate(m, context)))
    : value;

const RUNNER_OS = { 'ubuntu-latest': 'Linux', 'windows-latest': 'Windows', 'macos-latest': 'macOS', 'macos-15-intel': 'macOS' };

/** 按上下文展开工作流，返回会运行的 job 腿（含步骤条件求值后会运行的步骤）。 */
function expand(doc, context) {
  const legs = [];
  for (const [id, job] of Object.entries(doc.jobs)) {
    if (job.if !== undefined && !evaluate(job.if, context)) continue;
    const matrix = job.strategy?.matrix?.os;
    const oses = matrix === undefined ? [null] : [interpolate(matrix, context)].flat();
    for (const osName of oses) {
      const ctx = { ...context, 'matrix.os': osName };
      const runsOn = job['runs-on'] === undefined ? undefined : interpolate(job['runs-on'], ctx);
      const stepCtx = { ...ctx, 'runner.os': RUNNER_OS[runsOn] };
      const steps = (job.steps ?? []).filter((s) => s.if === undefined || evaluate(s.if, stepCtx));
      const env = Object.fromEntries(Object.entries(job.env ?? {}).map(([k, v]) => [k, String(interpolate(v, ctx))]));
      legs.push({ id, job, os: osName, name: interpolate(job.name ?? id, ctx), runsOn, steps, env });
    }
  }
  return legs;
}

const WORKFLOWS = Object.fromEntries(
  ['main.yml', 'ci.yml', 'go.yml', 'desktop.yml', 'python.yml', 'pr-title.yml'].map((n) => [
    n,
    parseYaml(readWorkflow(n)),
  ])
);
const CALLED = ['ci.yml', 'go.yml', 'desktop.yml', 'python.yml'];

const prContext = (code = 'true') => ({
  'github.event_name': 'pull_request',
  'needs.changes.outputs.code': code,
  'inputs.macos_arm64_only': null,
});
const pushContext = (macosOnly) => ({
  'github.event_name': 'push',
  'needs.changes.outputs.code': 'true',
  'inputs.macos_arm64_only': macosOnly,
});

/** main.yml 在给定判定输出下：调用了哪些工作流（带传入的 macos_arm64_only），以及运行哪些缓存 job。 */
function mainPlan(verified, doc = WORKFLOWS['main.yml']) {
  const context = { 'needs.reuse.outputs.verified': verified, 'github.event_name': 'push' };
  const legs = expand(doc, { ...context, 'steps.go.outputs.cache-hit': '' });
  const calls = legs
    .filter((l) => l.job.uses)
    .map((l) => ({
      file: l.job.uses.replace('./.github/workflows/', ''),
      macosOnly: l.job.with ? interpolate(l.job.with.macos_arm64_only, context) : null,
    }));
  return { calls, caches: legs.filter((l) => String(l.name).startsWith('Cache only:')) };
}

/** main 运行里实际执行的检查腿（changes 不是检查）。 */
function mainChecks(verified) {
  return mainPlan(verified).calls.flatMap((call) =>
    expand(WORKFLOWS[call.file], pushContext(call.macosOnly)).filter((l) => l.id !== 'changes')
  );
}

// ---- 验收 1：PR 不变 ----

const PR_SNAPSHOT = {
  'ci.yml': {
    'Repository guards (ubuntu-latest)': 'ubuntu-latest',
    'Repository guards (windows-latest)': 'windows-latest',
    'Commit message ledger': 'ubuntu-latest',
  },
  'pr-title.yml': { 'PR title is Chinese': 'ubuntu-latest' },
  'go.yml': {
    'Detect code changes (Go CI)': 'ubuntu-latest',
    'Go test (ubuntu-latest)': 'ubuntu-latest',
    'Go test (windows-latest)': 'windows-latest',
    'Go test (macos-latest)': 'macos-15-intel',
    'Go race (ubuntu-latest)': 'ubuntu-latest',
    'Go race (macos-latest)': 'macos-15-intel',
    'Go build and test (ubuntu-latest)': 'ubuntu-latest',
    'Go build and test (windows-latest)': 'ubuntu-latest',
    'Go build and test (macos-latest)': 'ubuntu-latest',
    'Go lint and buf (ubuntu-latest)': 'ubuntu-latest',
  },
  'desktop.yml': {
    'Detect code changes (Desktop CI)': 'ubuntu-latest',
    'Desktop build and test (ubuntu-latest)': 'ubuntu-latest',
    'Desktop build and test (windows-latest)': 'windows-latest',
    'Desktop build and test (macos-latest)': 'macos-15-intel',
  },
  'python.yml': {
    'Detect code changes (Python CI)': 'ubuntu-latest',
    'Python lint, typecheck and test (ubuntu-latest)': 'ubuntu-latest',
    'Python lint, typecheck and test (windows-latest)': 'windows-latest',
    'Python lint, typecheck and test (macos-latest)': 'macos-15-intel',
  },
};

test('PR 上的检查名与机器和改动前一致，14 项必需检查都在其中', () => {
  for (const [file, snapshot] of Object.entries(PR_SNAPSHOT)) {
    const legs = expand(WORKFLOWS[file], prContext());
    assert.deepEqual(Object.fromEntries(legs.map((l) => [l.name, l.runsOn])), snapshot, file);
    assert.equal(legs.length, Object.keys(snapshot).length, `${file} 有重名的检查`);
    // 纯文档 PR：检查名不变
    assert.deepEqual(expand(WORKFLOWS[file], prContext('false')).map((l) => l.name), legs.map((l) => l.name), file);
    for (const check of REQUIRED_CHECKS[file]) assert.ok(check in snapshot, `${file} 没有必需检查 ${check}`);
  }
  assert.deepEqual(Object.keys(REQUIRED_CHECKS).sort(), Object.keys(PR_SNAPSHOT).sort());
  assert.equal(Object.values(REQUIRED_CHECKS).flat().length, 14);
});

test('触发器：四个检查工作流保留 pull_request、去掉 push；main.yml 只有 push main 与手动触发', () => {
  for (const file of CALLED) {
    assert.deepEqual(Object.keys(WORKFLOWS[file].on).sort(), ['pull_request', 'workflow_call', 'workflow_dispatch'], file);
  }
  for (const file of ['go.yml', 'desktop.yml', 'python.yml']) {
    assert.deepEqual(WORKFLOWS[file].on.workflow_call.inputs.macos_arm64_only, { type: 'boolean', default: false }, file);
  }
  const mainOn = WORKFLOWS['main.yml'].on;
  assert.deepEqual(Object.keys(mainOn).sort(), ['push', 'workflow_dispatch']);
  assert.deepEqual(mainOn.push, { branches: ['main'] });
});

test('main.yml 的并发组与被调用工作流都不同，且不取消运行；判定 job 只有只读权限', () => {
  const doc = WORKFLOWS['main.yml'];
  assert.equal(doc.concurrency.group, 'main-ci-${{ github.sha }}');
  assert.equal(doc.concurrency['cancel-in-progress'], false);
  for (const file of CALLED) assert.ok(!WORKFLOWS[file].concurrency.group.startsWith('main-ci-'), file);
  assert.deepEqual(doc.permissions, { contents: 'read' });
  assert.deepEqual(doc.jobs.reuse.permissions, { contents: 'read', actions: 'read', 'pull-requests': 'read' });
  assert.equal(doc.jobs.reuse.outputs.verified, '${{ steps.scope.outputs.verified }}');
  const scope = doc.jobs.reuse.steps.find((s) => s.id === 'scope');
  assert.equal(scope.run, 'node scripts/main-ci-scope.mjs decide');
  assert.equal(scope.env.BEFORE_SHA, '${{ github.event.before }}');
});

// ---- 验收 2、3：两种模式 ----

test('精简模式只在 macOS ARM 上跑 Go test、Go race、Desktop、Python；lint、汇总检查与仓库守卫不运行', () => {
  assert.deepEqual(
    mainPlan('true').calls.map((c) => [c.file, c.macosOnly]),
    [
      ['go.yml', true],
      ['desktop.yml', true],
      ['python.yml', true],
    ]
  );
  const checks = mainChecks('true');
  assert.deepEqual(checks.map((l) => l.name).sort(), [...KEPT_WHEN_VERIFIED].sort());
  assert.deepEqual([...new Set(checks.map((l) => l.runsOn))], ['macos-latest']);
});

test('verified 为空或不是 true 时运行全部检查，且不运行缓存 job', () => {
  for (const verified of ['', 'false', '1', 'yes', 'tru', 'true ']) {
    const plan = mainPlan(verified);
    assert.deepEqual(
      plan.calls.map((c) => [c.file, c.macosOnly]),
      [
        ['ci.yml', null],
        ['go.yml', false],
        ['desktop.yml', false],
        ['python.yml', false],
      ],
      JSON.stringify(verified)
    );
    assert.deepEqual(plan.caches, [], JSON.stringify(verified));
  }
  // 脚本里的“未运行 / 仍运行”清单与工作流实际展开结果一致
  const full = mainChecks('');
  assert.deepEqual(full.map((l) => l.name).sort(), [...SKIPPED_WHEN_VERIFIED, ...KEPT_WHEN_VERIFIED].sort());
  for (const leg of full.filter((l) => l.name.endsWith('(macos-latest)') && !l.name.startsWith('Go build'))) {
    assert.equal(leg.runsOn, 'macos-latest', leg.name);
  }
});

// ---- 验收 4：失败可见 ----

test('没有 continue-on-error，精简模式下保留的检查步骤与全部模式相同', () => {
  for (const file of ['main.yml', ...CALLED]) assert.doesNotMatch(readWorkflow(file), /continue-on-error/, file);
  const stepsByName = (verified) =>
    Object.fromEntries(mainChecks(verified).map((l) => [l.name, l.steps.map((s) => s.name ?? s.uses)]));
  const full = stepsByName('');
  for (const [name, steps] of Object.entries(stepsByName('true'))) {
    assert.deepEqual(steps, full[name], name);
    assert.ok(steps.length > 3, name);
  }
  for (const file of CALLED) {
    for (const job of Object.values(WORKFLOWS[file].jobs)) {
      for (const step of job.steps ?? []) assert.doesNotMatch(String(step.if ?? ''), /inputs\./, file);
    }
  }
});

// ---- 验收 5：缓存可用 ----

/** 缓存 job 的每条腿与它要覆盖的来源 job；e2e 是测试在运行时自行构建、工作流里看不到的程序。 */
const CACHE_LEGS = [
  { id: 'cache-go-test', os: 'ubuntu-latest', sources: [['go.yml', 'test'], ['go.yml', 'lint']] },
  { id: 'cache-go-test', os: 'windows-latest', sources: [['go.yml', 'test']] },
  { id: 'cache-go-race', os: null, sources: [['go.yml', 'race']], e2e: ['./kernel/... ./gateway/...'] },
  { id: 'cache-desktop', os: 'ubuntu-latest', sources: [['desktop.yml', 'desktop']], e2e: ['./kernel/cmd/duohelm'] },
  { id: 'cache-desktop', os: 'windows-latest', sources: [['desktop.yml', 'desktop']], e2e: ['./kernel/cmd/duohelm'] },
  { id: 'cache-python', os: 'ubuntu-latest', sources: [['python.yml', 'python']] },
  { id: 'cache-python', os: 'windows-latest', sources: [['python.yml', 'python']] },
];
/** lint job 里不需要填充的 task：只在 PR 上运行，用的是 buf:lint 已经编译的同一个 buf 程序，不调用生成插件。 */
const EXEMPT_TASKS = new Set(['buf:breaking']);

const runLines = (step) => String(step.run ?? '').split('\n').map((l) => l.trim());
const isFill = (step) => runLines(step).some((l) => /^(go (build|vet|test)\b|\$TASK\b)/.test(l));
const usesAction = (step, action) => String(step.uses ?? '').startsWith(`${action}@`);

/** 一条腿里实际会运行的 go build / vet / test。 */
function goCommands(leg) {
  return leg.steps.flatMap((step) =>
    runLines(step)
      .map((line) => /^go (build|vet|test)\s+(.*)$/.exec(line))
      .filter(Boolean)
      .map(([, verb, rest]) => ({
        verb,
        race: / -race /.test(` ${rest} `),
        runNone: rest.includes("-run '^$'"),
        args: rest.replace(/-race\s+|-run '\^\$'\s+|-o "[^"]*"\s+/g, '').trim(),
        dir: step['working-directory'] ?? leg.job.defaults?.run?.['working-directory'] ?? '.',
        cgo: step.env?.CGO_ENABLED ?? leg.env.CGO_ENABLED ?? '(unset)',
        goflags: leg.env.GOFLAGS ?? '(unset)',
      }))
  );
}

/** `go build ./...` 覆盖同一模块里任意包的构建；其他命令要求包范围相同。 */
const covers = (have, want) =>
  have.verb === want.verb &&
  (have.args === want.args || (want.verb === 'build' && have.args === './...' && !want.args.includes('/...'))) &&
  ['race', 'dir', 'cgo', 'goflags'].every((k) => have[k] === want[k]);

/** 返回缓存 job 与来源 job 的所有不一致处。 */
function checkCacheJobs(mainText, exemptTasks = EXEMPT_TASKS) {
  const errors = [];
  const doc = parseYaml(mainText);
  const need = (ok, message) => ok || errors.push(message);
  const context = (hit) => ({
    'needs.reuse.outputs.verified': 'true',
    'needs.changes.outputs.code': 'true',
    'github.event_name': 'push',
    'inputs.macos_arm64_only': false,
    'steps.go.outputs.cache-hit': hit,
  });
  const cacheLegs = (hit) => expand(doc, context(hit)).filter((l) => String(l.name).startsWith('Cache only:'));
  const miss = cacheLegs('');
  const hit = cacheLegs('true');
  need(miss.length === CACHE_LEGS.length, `缓存 job 应有 ${CACHE_LEGS.length} 个，实际 ${miss.length} 个`);

  for (const spec of CACHE_LEGS) {
    const label = `${spec.id}/${spec.os ?? 'ubuntu-latest'}`;
    const find = (legs) => legs.find((l) => l.id === spec.id && l.os === spec.os);
    const cache = find(miss);
    const cached = find(hit);
    if (!cache || !cached) {
      errors.push(`${label}: 缺少缓存 job`);
      continue;
    }
    const osName = spec.os ?? 'ubuntu-latest';
    need(cache.runsOn === osName, `${label}: runs-on 是 ${cache.runsOn}`);

    const fills = cache.steps.filter(isFill);
    need(fills.length > 0, `${label}: 没有填充命令`);
    need(!cached.steps.some(isFill), `${label}: 缓存命中时仍在执行填充命令`);
    for (const step of cache.job.steps) {
      const task = runLines(step).some((l) => l.startsWith('$TASK'));
      if (task) need(step.env?.GOTOOLCHAIN === 'auto', `${label}: ${step.name} 缺少步骤级 GOTOOLCHAIN=auto`);
      else need(step.env?.GOTOOLCHAIN === undefined && !/GOTOOLCHAIN=/.test(step.run ?? ''), `${label}: ${step.name} 不该改 GOTOOLCHAIN`);
    }
    const commands = goCommands(cache);
    for (const c of commands) need(c.verb !== 'test' || c.runNone, `${label}: 缓存 job 不得运行测试用例（go test ${c.args}）`);

    for (const [file, jobId] of spec.sources) {
      // 缓存是给 PR 用的，按 PR 上下文展开：只在 PR 上运行的步骤也要参与比对
      const source = expand(WORKFLOWS[file], prContext()).find(
        (l) => l.id === jobId && (l.os === null || l.os === osName)
      );
      const from = `${label} ← ${file}/${jobId}`;
      for (const key of ['CGO_ENABLED', 'GOFLAGS']) {
        need(cache.env[key] === source.env[key], `${from}: ${key} 不同（${cache.env[key]} / ${source.env[key]}）`);
      }
      const setup = (leg) => leg.steps.find((s) => usesAction(s, 'actions/setup-go'));
      for (const s of [setup(cache), setup(cached)]) {
        need(s?.id === 'go' && s.uses === setup(source).uses, `${from}: setup-go 的版本或 id 不同`);
        need(JSON.stringify(s?.with) === JSON.stringify(setup(source).with), `${from}: setup-go 的缓存配置不同`);
      }
      for (const want of goCommands(source)) {
        need(
          commands.some((have) => covers(have, want)),
          `${from}: 缺少 go ${want.verb}${want.race ? ' -race' : ''} ${want.args}（dir ${want.dir}，CGO ${want.cgo}）`
        );
      }

      const lintStep = (leg) => leg.steps.find((s) => usesAction(s, 'golangci/golangci-lint-action'));
      const versionStep = (leg) => leg.steps.find((s) => s.name === 'Read golangci-lint version from Taskfile.yml');
      if (lintStep(source)) {
        for (const leg of [cache, cached]) {
          const have = lintStep(leg);
          const want = lintStep(source);
          need(have?.uses === want.uses, `${from}: golangci-lint-action 缺失或版本不同`);
          need(have?.with?.version === want.with.version, `${from}: golangci-lint 版本来源不同`);
          need(have?.with?.['working-directory'] === want.with['working-directory'], `${from}: golangci-lint 目录不同`);
          need(have?.with?.args === '--issues-exit-code=0', `${from}: golangci-lint 没有忽略问题退出码`);
          need(versionStep(leg)?.run === versionStep(source).run, `${from}: 缺少读取 golangci-lint 版本的步骤`);
        }
      }

      const install = source.steps.find((s) => s.name?.startsWith('Install Linux'));
      if (install) {
        for (const leg of [cache, cached]) {
          need(leg.steps.some((s) => s.run === install.run), `${from}: 系统依赖必须每次安装（不受 cache-hit 限制）`);
        }
      }

      const tasks = (leg) =>
        leg.steps.flatMap((s) => [...String(s.run ?? '').matchAll(/\$TASK\s+(\S+)/g)].map((m) => m[1]));
      for (const task of tasks(source).filter((t) => jobId === 'lint' && !exemptTasks.has(t))) {
        need(tasks(cache).includes(task), `${from}: 缺少 $TASK ${task}`);
      }
      if (jobId === 'python') need(tasks(cache).includes('--version'), `${from}: 缺少 $TASK --version`);

      if (jobId === 'lint') {
        const at = (leg, match) => leg.steps.findIndex(match);
        const generate = at(cache, (s) => runLines(s).includes('$TASK generate:check'));
        need(generate >= 0 && fills.at(-1) === cache.steps[generate], `${label}: generate:check 必须是最后一条填充命令`);
        const node = (s) => usesAction(s, 'actions/setup-node');
        const uv = (s) => usesAction(s, 'astral-sh/setup-uv');
        const read = (s) => s.name === 'Read uv version from Taskfile.yml';
        const sync = (s) => s.run === 'uv sync --frozen --directory sdk/python';
        for (const match of [node, read, uv, sync]) {
          const have = cache.steps[at(cache, match)];
          const want = source.steps[at(source, match)];
          need(
            have && at(cache, match) < generate && have.uses === want.uses && have.run === want.run &&
              JSON.stringify(have.with) === JSON.stringify(want.with),
            `${label}: generate:check 之前缺少与 lint 相同的步骤 ${want.name ?? want.uses}`
          );
        }
      }
    }
    for (const args of spec.e2e ?? []) {
      need(
        commands.some((c) => c.verb === 'build' && !c.race && c.cgo === '0' && c.args === args && c.dir === '.'),
        `${label}: 缺少端到端测试用的 CGO_ENABLED=0 构建 ${args}`
      );
    }
  }
  return errors;
}

test('七个缓存 job 的配置与填充命令和来源 job 一致', () => {
  assert.deepEqual(checkCacheJobs(readWorkflow('main.yml')), []);
  // 被调用时拿到的 lint 子命令确实包含这两条，避免上面的比对在空集合上通过
  const lint = WORKFLOWS['go.yml'].jobs.lint.steps.map((s) => s.run ?? '').join('\n');
  assert.match(lint, /\$TASK buf:lint/);
  assert.match(lint, /\$TASK generate:check/);
});

/** 只改指定 job 里的文本；改动没有生效时报错，避免反向破坏空转。 */
function mutateJob(text, jobId, from, to) {
  const start = text.indexOf(`\n  ${jobId}:\n`);
  assert.ok(start >= 0, jobId);
  const next = text.slice(start + 1).search(/\n {2}[\w-]+:\n/);
  const end = next < 0 ? text.length : start + 1 + next;
  const block = text.slice(start, end);
  assert.ok(block.includes(from), `${jobId} 里没有 ${from}`);
  return text.slice(0, start) + block.replace(from, () => to) + text.slice(end);
}

const BREAKS = [
  ['删掉 Desktop 的 -race', 'cache-desktop', "go test -race -run '^$' ./...", "go test -run '^$' ./...", /缺少 go test -race/],
  ['给 Desktop Windows 加 -race', 'cache-desktop', "go test -run '^$' ./...", "go test -race -run '^$' ./...", /windows-latest ← .*缺少 go test \.\/\.\.\./],
  ['删掉 Go race 的无 CGO 构建', 'cache-go-race', 'run: go build ./kernel/... ./gateway/...', 'run: echo skip', /cache-go-race.*CGO_ENABLED=0 构建/],
  ['删掉 generate:check', 'cache-go-test', 'run: $TASK generate:check', 'run: echo skip', /缺少 \$TASK generate:check/],
  ['给 Go test 的缓存 job 加 -race', 'cache-go-test', "go test -run '^$' ./...", "go test -race -run '^$' ./...", /缺少 go test \.\/\.\.\./],
  ['系统依赖改成只在未命中时安装', 'cache-desktop', "if: runner.os == 'Linux'\n", "if: runner.os == 'Linux' && steps.go.outputs.cache-hit != 'true'\n", /系统依赖必须每次安装/],
  ['填充命令不看 cache-hit', 'cache-go-race', "        if: steps.go.outputs.cache-hit != 'true'\n", '', /缓存命中时仍在执行/],
  ['缓存 job 运行测试用例', 'cache-go-race', "go test -race -run '^$' ./...", 'go test -race ./...', /不得运行测试用例/],
];

test('缓存 job 的比对能发现漏编译、多编译与条件错误', () => {
  const text = readWorkflow('main.yml');
  for (const [name, job, from, to, expected] of BREAKS) {
    assert.match(checkCacheJobs(mutateJob(text, job, from, to)).join('\n'), expected, name);
  }
});

test('lint 里只在 PR 上运行的 task 也参与比对，只靠显式豁免放过', () => {
  assert.match(checkCacheJobs(readWorkflow('main.yml'), new Set()).join('\n'), /缺少 \$TASK buf:breaking/);
});

// ---- 验收 6 ----

test('夜间复盘只由定时与手动触发', () => {
  // 这个文件用到解析器不支持的多行写法，只取顶层 on: 块
  const [block] = /^on:\n(?:(?:[ \t].*)?\n)*/m.exec(readWorkflow('nightly-audit.yml'));
  assert.deepEqual(Object.keys(parseYaml(block).on).sort(), ['schedule', 'workflow_dispatch']);
});

// ---- 验收 3：判定逻辑 ----

const sha = (c) => c.repeat(40);
const [MERGE, BEFORE, HEAD] = [sha('a'), sha('b'), sha('c')];
const EVENT = { name: 'push', ref: 'refs/heads/main', sha: MERGE, before: BEFORE, repo: 'o/r' };

/** 一个“已验证”的 GitHub 接口快照；各用例在此基础上改坏一处。 */
function world() {
  const runs = Object.keys(REQUIRED_CHECKS).map((file, i) => ({
    id: 100 + i,
    run_number: 10,
    path: `.github/workflows/${file}`,
    head_sha: HEAD,
    event: 'pull_request',
    status: 'completed',
    conclusion: 'success',
  }));
  const jobs = Object.fromEntries(
    Object.values(REQUIRED_CHECKS).map((checks, i) => [
      100 + i,
      checks.map((name) => ({ name, status: 'completed', conclusion: 'success' })),
    ])
  );
  const pr = { number: 7, merged_at: '2026-01-01T00:00:00Z', merge_commit_sha: MERGE, head: { sha: HEAD }, base: { ref: 'main', repo: { full_name: 'o/r' } } };
  return {
    pulls: [pr],
    trees: { [MERGE]: sha('d'), [HEAD]: sha('d') },
    compare: { behind_by: 0, merge_base_commit: { sha: BEFORE } },
    runs,
    jobs,
    total: {},
  };
}

function apiFor(w, calls = []) {
  return async (p) => {
    calls.push(p);
    const u = p.replace('/repos/o/r', '');
    let m;
    if ((m = /^\/commits\/(\w+)\/pulls\?/.exec(u))) return w.pulls;
    if ((m = /^\/git\/commits\/(\w+)$/.exec(u))) return { tree: { sha: w.trees[m[1]] } };
    if (u.startsWith(`/compare/${BEFORE}...${HEAD}`)) return w.compare;
    if (u.startsWith(`/actions/runs?head_sha=${HEAD}&event=pull_request`)) {
      return { total_count: w.total.runs ?? w.runs.length, workflow_runs: w.runs };
    }
    if ((m = /^\/actions\/runs\/(\d+)\/jobs\?filter=latest/.exec(u))) {
      return { total_count: w.total.jobs ?? w.jobs[m[1]].length, jobs: w.jobs[m[1]] };
    }
    throw new Error(`HTTP 404：${p}`);
  };
}

async function decide(mutate = () => {}, event = EVENT) {
  const w = world();
  mutate(w);
  const sleeps = [];
  const calls = [];
  const result = await decideScope({ event, api: apiFor(w, calls), sleep: async (ms) => sleeps.push(ms) });
  return { result, sleeps, calls };
}

const runOf = (w, file) => w.runs.find((r) => r.path.endsWith(`/${file}`));
const jobOf = (w, name) => Object.values(w.jobs).flat().find((j) => j.name === name);

test('经 merge 或 rebase 合并、代码相同且必需检查全部成功时 verified', async () => {
  const merged = await decide();
  assert.equal(merged.result.verified, true, merged.result.reason);
  assert.deepEqual(merged.result.pr, { number: 7, head: HEAD });
  assert.equal(merged.result.runs.length, 5);
  assert.deepEqual(merged.sleeps, []);
  // rebase 合并：main 上是改写后的提交（与 head 不同的 SHA、同一棵树），merge_commit_sha 指向它
  const rebased = await decide((w) => {
    w.pulls[0].merge_commit_sha = sha('e');
    w.trees[sha('e')] = w.trees[HEAD];
  }, { ...EVENT, sha: sha('e') });
  assert.equal(rebased.result.verified, true, rebased.result.reason);
});

test('运行路径带 @ref 后缀、改标题留下的旧运行被取消时仍可 verified', async () => {
  const { result } = await decide((w) => {
    runOf(w, 'go.yml').path += '@refs/pull/7/merge';
    w.runs.push({ ...runOf(w, 'pr-title.yml'), id: 200, run_number: 9, conclusion: 'cancelled' });
    w.runs.push({ ...runOf(w, 'pr-title.yml'), id: 201, run_number: 8, conclusion: 'failure' });
  });
  assert.equal(result.verified, true, result.reason);
});

const UNVERIFIED = [
  ['代码不同', (w) => (w.trees[MERGE] = sha('f')), /代码不同/],
  ['before 落后', (w) => (w.compare.behind_by = 1), /不是 PR head 的祖先/],
  ['merge base 不是 before', (w) => (w.compare.merge_base_commit.sha = sha('f')), /不是 PR head 的祖先/],
  ['compare 缺 behind_by', (w) => delete w.compare.behind_by, /不是 PR head 的祖先/],
  ['读不到 tree', (w) => (w.trees = {}), /读不到提交/],
  ['PR 未合并', (w) => (w.pulls[0].merged_at = null), /没有已合并/],
  ['PR 目标不是 main', (w) => (w.pulls[0].base.ref = 'release'), /没有已合并/],
  ['PR 属于别的仓库', (w) => (w.pulls[0].base.repo.full_name = 'x/r'), /没有已合并/],
  ['merge_commit_sha 不符', (w) => (w.pulls[0].merge_commit_sha = sha('f')), /没有已合并/],
  ['两个匹配的 PR', (w) => w.pulls.push({ ...w.pulls[0], number: 8 }), /有 2 个/],
  ['PR 缺 head', (w) => delete w.pulls[0].head, /缺少编号或 head/],
  ['PR 列表可能不全', (w) => (w.pulls = Array(100).fill(w.pulls[0])), /可能不全/],
  ['运行列表缺字段', (w) => (w.total.runs = 'x'), /缺少 total_count/],
  ['运行列表分页不全', (w) => (w.total.runs = 101), /只返回了/],
  ['job 列表分页不全', (w) => (w.total.jobs = 101), /只返回了/],
  ['运行缺 path', (w) => delete w.runs[0].path, /缺少 path/],
  ['缺某个工作流的运行', (w) => (w.runs = w.runs.filter((r) => !r.path.endsWith('python.yml'))), /没有 python\.yml/],
  ['运行属于 push 事件', (w) => (runOf(w, 'go.yml').event = 'push'), /没有 go\.yml/],
  ['同一工作流有一次旧的失败运行', (w) => w.runs.push({ ...runOf(w, 'go.yml'), id: 300, run_number: 9, conclusion: 'failure' }), /300 是 completed \/ failure/],
  ['运行未完成', (w) => Object.assign(runOf(w, 'ci.yml'), { status: 'in_progress', conclusion: null }), /in_progress/],
  ['最新的标题运行失败', (w) => w.runs.push({ ...runOf(w, 'pr-title.yml'), id: 301, run_number: 11, conclusion: 'failure' }), /301/],
  ['必需检查失败', (w) => (jobOf(w, 'Go lint and buf (ubuntu-latest)').conclusion = 'failure'), /Go lint and buf.*failure/],
  ['必需检查跳过', (w) => (jobOf(w, 'Commit message ledger').conclusion = 'skipped'), /skipped/],
  ['必需检查 neutral', (w) => (jobOf(w, 'PR title is Chinese').conclusion = 'neutral'), /neutral/],
  ['必需检查未完成', (w) => (jobOf(w, 'PR title is Chinese').status = 'queued'), /PR title/],
  ['必需检查缺失', (w) => (jobOf(w, 'Desktop build and test (macos-latest)').name = 'other'), /缺少必需检查 Desktop/],
];

test('任一条件不满足或数据不全时 verified=false 并给出原因', async (t) => {
  for (const [name, mutate, reason] of UNVERIFIED) {
    await t.test(name, async () => {
      const { result } = await decide(mutate);
      assert.equal(result.verified, false);
      assert.match(result.reason, reason);
    });
  }
});

test('不是 push 到 main 时不发任何请求', async () => {
  for (const change of [
    { name: 'workflow_dispatch' },
    { ref: 'refs/heads/other' },
    { before: '0'.repeat(40) },
    { before: undefined },
    { sha: 'HEAD' },
    { repo: undefined },
  ]) {
    const { result, calls } = await decide(undefined, { ...EVENT, ...change });
    assert.equal(result.verified, false, JSON.stringify(change));
    assert.deepEqual(calls, [], JSON.stringify(change));
  }
});

test('直接推送查不到 PR：共 4 次、间隔 15 秒后按未验证处理', async () => {
  const { result, sleeps, calls } = await decide((w) => (w.pulls = []));
  assert.equal(result.verified, false);
  assert.match(result.reason, /直接推送/);
  assert.equal(calls.length, 4);
  assert.deepEqual(sleeps, [15000, 15000, 15000]);
});

test('PR 关联延迟、请求偶发失败时重试后成功；一直失败时按未验证处理', async () => {
  const w = world();
  const inner = apiFor(w);
  let attempts = 0;
  const flaky = async (p) => {
    if (p.includes('/pulls?')) {
      attempts += 1;
      if (attempts === 1) throw new Error('socket hang up');
      if (attempts === 2) return [];
    }
    return inner(p);
  };
  const sleeps = [];
  const sleep = async (ms) => sleeps.push(ms);
  const ok = await decideScope({ event: EVENT, api: flaky, sleep });
  assert.equal(ok.verified, true, ok.reason);
  assert.deepEqual(sleeps, [15000, 15000]);

  for (const broken of ['/pulls?', '/git/commits/', '/compare/', '/actions/runs?', '/jobs?']) {
    const api = async (p) => {
      if (p.includes(broken)) throw new Error('HTTP 502');
      return inner(p);
    };
    const result = await decideScope({ event: EVENT, api, sleep });
    assert.equal(result.verified, false, broken);
    assert.match(result.reason, /判定过程出错：HTTP 502/, broken);
  }
});

test('createApi：带只读凭据与超时发请求；非 2xx、缺凭据时抛出', async () => {
  const seen = [];
  const respond = (ok, status) => async (url, init) => {
    seen.push({ url, init });
    return { ok, status, json: async () => ({ fine: true }) };
  };
  const api = createApi({ apiUrl: 'https://api.invalid', token: 't', fetchImpl: respond(true, 200) });
  assert.deepEqual(await api('/repos/o/r/x'), { fine: true });
  assert.equal(seen[0].url, 'https://api.invalid/repos/o/r/x');
  assert.equal(seen[0].init.headers.Authorization, 'Bearer t');
  assert.ok(seen[0].init.signal instanceof AbortSignal);
  const failing = createApi({ apiUrl: 'https://api.invalid', token: 't', fetchImpl: respond(false, 403) });
  await assert.rejects(failing('/x'), /HTTP 403/);
  await assert.rejects(createApi({ apiUrl: 'https://api.invalid', fetchImpl: respond(true, 200) })('/x'), /GITHUB_TOKEN/);
  assert.equal(seen.length, 2);
});

// ---- 验收 8：Summary 与 CLI ----

function tempFiles(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-main-ci-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return { dir, output: path.join(dir, 'output'), summary: path.join(dir, 'summary') };
}

const cliEnv = (files) => ({
  GITHUB_EVENT_NAME: EVENT.name,
  GITHUB_REF: EVENT.ref,
  GITHUB_SHA: EVENT.sha,
  GITHUB_REPOSITORY: EVENT.repo,
  BEFORE_SHA: EVENT.before,
  GITHUB_OUTPUT: files.output,
  GITHUB_STEP_SUMMARY: files.summary,
});

test('精简模式的 Summary 逐项列出未运行的检查；全部模式写明原因', async (t) => {
  const files = tempFiles(t);
  const code = await main(['decide'], cliEnv(files), { api: apiFor(world()), log: () => {} });
  assert.equal(code, 0);
  assert.equal(fs.readFileSync(files.output, 'utf8'), 'verified=true\n');
  const summary = fs.readFileSync(files.summary, 'utf8');
  for (const name of SKIPPED_WHEN_VERIFIED) assert.ok(summary.includes(`| ${name} | 未运行 |\n`), name);
  for (const name of KEPT_WHEN_VERIFIED) assert.ok(summary.includes(`| ${name} | 在 macOS ARM 上运行 |\n`), name);
  assert.ok(summary.includes('https://github.com/o/r/pull/7'));
  assert.ok(summary.includes('https://github.com/o/r/actions/runs/101'));

  const full = renderSummary({ verified: false, reason: '代码不同' }, { repo: 'o/r' });
  assert.match(full, /运行全部检查/);
  assert.match(full, /原因：代码不同/);
  assert.doesNotMatch(full, /未运行/);
});

test('CLI：未验证时写 verified=false 并以 0 退出；写不出 GITHUB_OUTPUT 时退出 1；参数错误退出 2', async (t) => {
  const files = tempFiles(t);
  const quiet = { api: apiFor({ ...world(), trees: {} }), sleep: async () => {}, log: () => {} };
  assert.equal(await main(['decide'], cliEnv(files), quiet), 0);
  assert.equal(fs.readFileSync(files.output, 'utf8'), 'verified=false\n');
  t.mock.method(console, 'error', () => {});
  for (const output of [undefined, path.join(files.dir, 'no-such-dir', 'output')]) {
    assert.equal(await main(['decide'], { ...cliEnv(files), GITHUB_OUTPUT: output }, quiet), 1, String(output));
  }
  for (const argv of [[], ['other'], ['decide', 'x']]) assert.equal(await main(argv, cliEnv(files), quiet), 2);
});

test('经命令行运行：手动触发直接得出 verified=false', (t) => {
  const files = tempFiles(t);
  const env = { ...isolatedEnv(), ...cliEnv(files), GITHUB_EVENT_NAME: 'workflow_dispatch' };
  const result = spawnSync(process.execPath, [path.join(REPO, 'scripts', 'main-ci-scope.mjs'), 'decide'], {
    cwd: files.dir,
    env,
    encoding: 'utf8',
  });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(fs.readFileSync(files.output, 'utf8'), 'verified=false\n');
  assert.match(fs.readFileSync(files.summary, 'utf8'), /事件是 workflow_dispatch/);
});
