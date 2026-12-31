/**
 * scripts/nightly-audit.mjs 的离线回归测试：本仓库文件复制成夹具仓库，裸仓库充当 origin，
 * gh 由按 origin 实际状态回答的假实现代替。覆盖 gate / package / publish 与“推送成功但开 PR 失败”的重试。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { checkCommitMessage, checkPrTitle } from './check-commit-messages.mjs';
import { branchFor, gate, packageResult, publish } from './nightly-audit.mjs';
import { isolateProcessEnv } from './test-support.mjs';

// nightly-audit.mjs 在进程内 spawn git：先换成隔离环境（见 test-support.mjs）
isolateProcessEnv();

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const REPO = 'owner/repo';
const NOW = new Date('2026-12-02T18:30:00Z'); // 2026-12-03 02:30 +0800

function git(cwd, ...args) {
  const res = spawnSync('git', args, { cwd, encoding: 'utf8' });
  assert.equal(res.status, 0, `git ${args.join(' ')}: ${res.stderr}`);
  return res.stdout.trim();
}

function makeTempDir(t, prefix) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function setLine1(file, line) {
  const text = fs.readFileSync(file, 'utf8');
  fs.writeFileSync(file, `${line}\n${text.slice(text.indexOf('\n') + 1)}`);
}

/**
 * 只复制受版本控制的文件（取工作区内容，未提交的修改也能被测到）。未跟踪的文件——可能是 .env、
 * 调试输出或大文件——与测试无关，不读取也不进入夹具。新文件需先 git add 才会进入夹具。
 */
function copyTrackedFiles(src, dest) {
  const files = git(src, 'ls-files', '-z', '--cached').split('\0').filter(Boolean);
  for (const f of files) {
    if (!fs.existsSync(path.join(src, f))) continue;
    fs.mkdirSync(path.dirname(path.join(dest, f)), { recursive: true });
    fs.copyFileSync(path.join(src, f), path.join(dest, f));
  }
  return files;
}

/**
 * 夹具模板：origin 上的 main 有三个提交——全部仓库文件（mark）、只改 LESSONS.md 的水位线提交、
 * 一个普通提交（head）。水位线指向 mark，所以待审提交数为 1。
 *
 * 模板每个测试进程只建一次：逐个用例重新复制、暂存全部仓库文件，在 Windows CI 上占了整个脚本测试的大部分时间。
 * --no-local 让 origin 只含一个 pack，而不是上千个松散对象，后续复制与克隆都只搬几个文件。
 */
let originTemplate = null;
function makeOriginTemplate() {
  if (originTemplate) return originTemplate;
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-audit-template-'));
  process.on('exit', () => fs.rmSync(root, { recursive: true, force: true }));
  const seed = path.join(root, 'seed');
  fs.mkdirSync(seed);
  copyTrackedFiles(REPO_ROOT, seed);
  git(seed, 'init', '-q', '-b', 'main');
  git(seed, 'add', '-A');
  git(seed, 'commit', '-q', '-m', 'base');
  const mark = git(seed, 'rev-parse', 'HEAD');
  setLine1(path.join(seed, 'LESSONS.md'), `<!-- reviewed-through: ${mark.slice(0, 7)} (seed) -->`);
  git(seed, 'commit', '-q', '-am', 'lessons: seed watermark');
  fs.appendFileSync(path.join(seed, 'README.md'), '\nmore\n');
  git(seed, 'commit', '-q', '-am', 'docs: some work');
  const head = git(seed, 'rev-parse', 'HEAD');
  const origin = path.join(root, 'origin.git');
  git(root, 'clone', '-q', '--bare', '--no-local', seed, origin);
  originTemplate = { origin, mark, head };
  return originTemplate;
}

/** 每个用例独占一份 origin（从模板复制），推送与改写分支互不影响。 */
function makeOrigin(t) {
  const { origin: template, mark, head } = makeOriginTemplate();
  const root = makeTempDir(t, 'duohelm-audit-');
  const origin = path.join(root, 'origin.git');
  fs.cpSync(template, origin, { recursive: true });
  return { root, origin, mark, head };
}

function cloneAt(fx, name, ref = 'main') {
  const dir = path.join(fx.root, name);
  git(fx.root, 'clone', '-q', fx.origin, dir);
  git(dir, 'checkout', '-q', ref);
  return dir;
}

/** 假 gh：PR 状态存在内存里，分支列表直接读 origin。 */
function fakeGh(fx, { failCreate = false } = {}) {
  const state = { prs: [], calls: [] };
  const ok = (value) => ({ status: 0, stdout: JSON.stringify(value), stderr: '' });
  state.gh = (args) => {
    state.calls.push(args);
    const opt = (name) => args[args.indexOf(name) + 1];
    if (args[0] === 'pr' && args[1] === 'list') {
      let prs = state.prs;
      if (opt('--state') === 'open') prs = prs.filter((p) => p.state === 'OPEN');
      if (args.includes('--head')) prs = prs.filter((p) => p.headRefName === opt('--head'));
      return ok(
        prs.map(({ number, headRefName, baseRefName = 'main', isCrossRepository = false }) => ({ number, headRefName, baseRefName, isCrossRepository }))
      );
    }
    if (args[0] === 'api') {
      const prefix = args[1].replace(/^repos\/[^/]+\/[^/]+\/git\/matching-refs\//, 'refs/');
      const refs = git(fx.origin, 'for-each-ref', '--format=%(refname) %(objectname)', 'refs/heads/')
        .split('\n')
        .filter((l) => l.startsWith(prefix))
        .map((l) => ({ ref: l.split(' ')[0], object: { sha: l.split(' ')[1] } }));
      return ok(refs);
    }
    if (args[0] === 'pr' && args[1] === 'create') {
      if (failCreate) return { status: 1, stdout: '', stderr: 'HTTP 502' };
      const number = state.prs.length + 1;
      state.prs.push({
        number,
        headRefName: opt('--head'),
        baseRefName: opt('--base'),
        isCrossRepository: false,
        state: 'OPEN',
        title: opt('--title'),
        body: fs.readFileSync(opt('--body-file'), 'utf8'),
      });
      return { status: 0, stdout: `https://github.com/${REPO}/pull/${number}\n`, stderr: '' };
    }
    throw new Error(`unexpected gh call: ${args.join(' ')}`);
  };
  return state;
}

function originBranches(fx) {
  return git(fx.origin, 'for-each-ref', '--format=%(refname:short)', 'refs/heads/nightly-audit/').split('\n').filter(Boolean);
}

/** 模拟 Claude：追加一条教训与一行规范，写摘要。 */
function simulateAudit(dir, summaryFile, { summary = 'Reviewed 1 commit; added one lesson.\n' } = {}) {
  fs.appendFileSync(path.join(dir, 'LESSONS.md'), '\n- simulated lesson (Seen 1x, abc1234)\n');
  fs.appendFileSync(path.join(dir, 'docs/code-standards.md'), '\n<!-- simulated standard edit -->\n');
  if (summary !== null) fs.writeFileSync(summaryFile, summary);
}

function auditAndPackage(fx, opts) {
  const audit = cloneAt(fx, 'audit');
  const summaryFile = path.join(fx.root, 'audit-summary.md');
  const resultDir = path.join(fx.root, 'result');
  simulateAudit(audit, summaryFile, opts);
  packageResult({ cwd: audit, summaryFile, resultDir });
  return resultDir;
}

function publishArgs(fx, g, extra = {}) {
  return { cwd: cloneAt(fx, `publish-${Math.random().toString(36).slice(2)}`, g.head), ...g, resultDir: path.join(fx.root, 'result'), repo: REPO, now: NOW, log: () => {}, ...extra };
}

// ---------- gate ----------

test('gate refuses a run that is not on refs/heads/main before Claude runs', (t) => {
  const fx = makeOrigin(t);
  const dir = cloneAt(fx, 'gate');
  const { gh } = fakeGh(fx);
  assert.throws(() => gate({ cwd: dir, ref: 'refs/heads/feature', hasKey: true, repo: REPO, gh }), /only runs on refs\/heads\/main/);
});

test('gate skips quietly when ANTHROPIC_API_KEY is not configured', (t) => {
  const fx = makeOrigin(t);
  const out = gate({ cwd: cloneAt(fx, 'gate'), ref: 'refs/heads/feature', hasKey: false, repo: REPO, gh: () => assert.fail('gh must not be called') });
  assert.equal(out.run, false);
});

test('gate rejects a watermark that is not a commit id, not a commit, or not an ancestor of main', (t) => {
  const fx = makeOrigin(t);
  const dir = cloneAt(fx, 'gate');
  const { gh } = fakeGh(fx);
  const lessons = path.join(dir, 'LESSONS.md');
  const cases = [
    ['<!-- reviewed-through: pending -->', /not a reviewed-through watermark/],
    ['<!-- reviewed-through: deadbee (x) -->', /not a commit in this repository/],
  ];
  git(dir, 'switch', '-q', '-c', 'side', fx.mark);
  git(dir, 'commit', '-q', '--allow-empty', '-m', 'side work');
  const side = git(dir, 'rev-parse', 'HEAD');
  git(dir, 'switch', '-q', 'main');
  cases.push([`<!-- reviewed-through: ${side.slice(0, 7)} (x) -->`, /not an ancestor of main/]);
  for (const [line, re] of cases) {
    setLine1(lessons, line);
    assert.throws(() => gate({ cwd: dir, ref: 'refs/heads/main', hasKey: true, repo: REPO, gh }), re, line);
  }
});

test('gate skips while a nightly-audit pull request is open, and when there is nothing new', (t) => {
  const fx = makeOrigin(t);
  const dir = cloneAt(fx, 'gate');
  const state = fakeGh(fx);
  state.prs.push({ number: 7, headRefName: `nightly-audit/${'a'.repeat(12)}-${'b'.repeat(12)}`, state: 'OPEN' });
  let out = gate({ cwd: dir, ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  assert.equal(out.run, false);
  assert.match(out.notice, /#7/);

  state.prs[0].state = 'MERGED';
  setLine1(path.join(dir, 'LESSONS.md'), `<!-- reviewed-through: ${fx.head.slice(0, 7)} (x) -->`);
  out = gate({ cwd: dir, ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  assert.equal(out.run, false);
  assert.match(out.notice, /No new commits/);
});

test('gate is not blocked by look-alike pull requests from forks, to other branches or with other names', (t) => {
  const fx = makeOrigin(t);
  const state = fakeGh(fx);
  const name = `nightly-audit/${'a'.repeat(12)}-${'b'.repeat(12)}`;
  state.prs.push(
    { number: 1, headRefName: name, state: 'OPEN', isCrossRepository: true },
    { number: 2, headRefName: name, state: 'OPEN', baseRefName: 'release' },
    { number: 3, headRefName: 'nightly-audit/please-merge', state: 'OPEN' }
  );
  const out = gate({ cwd: cloneAt(fx, 'gate'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  assert.equal(out.run, true, out.notice);
  assert.equal(out.mode, 'audit');
});

test('gate audits new main commits into a branch named after the reviewed range', (t) => {
  const fx = makeOrigin(t);
  const { gh } = fakeGh(fx);
  const out = gate({ cwd: cloneAt(fx, 'gate'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh });
  assert.deepEqual(out, {
    run: true,
    mode: 'audit',
    mark: fx.mark,
    head: fx.head,
    short: fx.head.slice(0, 12),
    count: 1,
    branch: branchFor(fx.mark, fx.head),
  });
});

// ---------- package ----------

test('package refuses to treat an audit without a summary as complete', (t) => {
  const fx = makeOrigin(t);
  const dir = cloneAt(fx, 'audit');
  const summaryFile = path.join(fx.root, 'audit-summary.md');
  const resultDir = path.join(fx.root, 'result');
  simulateAudit(dir, summaryFile, { summary: null });
  assert.throws(() => packageResult({ cwd: dir, summaryFile, resultDir }), /did not write the audit summary/);
  fs.writeFileSync(summaryFile, '  \n\n');
  assert.throws(() => packageResult({ cwd: dir, summaryFile, resultDir }), /did not write the audit summary/);
  assert.equal(fs.existsSync(path.join(resultDir, 'changes.patch')), false);
});

test('package rejects edits outside the two audit files, including new files', (t) => {
  const fx = makeOrigin(t);
  for (const stray of ['README.md', 'scripts/new-file.mjs']) {
    const dir = cloneAt(fx, `audit-${path.basename(stray)}`);
    const summaryFile = path.join(fx.root, 'audit-summary.md');
    simulateAudit(dir, summaryFile);
    fs.appendFileSync(path.join(dir, stray), 'x\n');
    assert.throws(() => packageResult({ cwd: dir, summaryFile, resultDir: path.join(fx.root, 'r') }), new RegExp(stray.replace('.', '\\.')));
  }
});

test('package accepts "reviewed, no findings": an empty patch with a summary', (t) => {
  const fx = makeOrigin(t);
  const dir = cloneAt(fx, 'audit');
  const summaryFile = path.join(fx.root, 'audit-summary.md');
  fs.writeFileSync(summaryFile, 'Reviewed 1 commit; no findings.\n');
  const out = packageResult({ cwd: dir, summaryFile, resultDir: path.join(fx.root, 'result') });
  assert.equal(out.patchBytes, 0);
});

// ---------- publish ----------

test('publish applies the audit, advances the watermark to the audited head and opens one PR', (t) => {
  const fx = makeOrigin(t);
  auditAndPackage(fx);
  const state = fakeGh(fx);
  const g = gate({ cwd: cloneAt(fx, 'gate'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  const args = publishArgs(fx, g, { gh: state.gh, token: 'dummy-token' });
  const out = publish(args);

  assert.equal(out.branch, branchFor(fx.mark, fx.head));
  assert.deepEqual(originBranches(fx), [out.branch]);
  const tip = `refs/heads/${out.branch}`;
  assert.equal(git(fx.origin, 'rev-parse', `${tip}~1`), fx.head);
  assert.deepEqual(git(fx.origin, 'diff', '--name-only', `${tip}~1`, tip).split('\n'), ['LESSONS.md', 'docs/code-standards.md']);
  const lessons = git(fx.origin, 'show', `${tip}:LESSONS.md`).split('\n');
  assert.equal(lessons[0], `<!-- reviewed-through: ${fx.head.slice(0, 12)} (2026-12-03 02:30 +0800) -->`);
  assert.equal(lessons[1], '# 合并工作教训库（Lessons from Merged Work）');
  assert.match(git(fx.origin, 'log', '-1', '--format=%B', tip), /^lessons: 夜间复盘审计了 1 个提交，水位线推进到 /);
  assert.deepEqual(checkCommitMessage(git(fx.origin, 'log', '-1', '--format=%B', tip)), [], 'the generated commit passes the commit guard');
  assert.deepEqual(checkPrTitle(state.prs[0].title), [], 'the opened PR title passes the PR title guard');
  assert.match(state.prs[0].title, /^lessons: 夜间复盘审计至 /);
  assert.equal(state.prs.length, 1);
  assert.equal(state.prs[0].headRefName, out.branch);
  assert.doesNotMatch(fs.readFileSync(path.join(args.cwd, '.git', 'config'), 'utf8'), /extraheader|dummy/);
});

test('publish re-checks the patch, the summary and LESSONS.md line 1 and pushes nothing when they fail', (t) => {
  const fx = makeOrigin(t);
  const state = fakeGh(fx);
  const g = gate({ cwd: cloneAt(fx, 'gate'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  const resultDir = path.join(fx.root, 'result');
  const craft = (name, edit) => {
    const dir = cloneAt(fx, name);
    simulateAudit(dir, path.join(fx.root, 'unused.md'));
    edit(dir);
    fs.mkdirSync(resultDir, { recursive: true });
    fs.writeFileSync(path.join(resultDir, 'changes.patch'), git(dir, 'diff', '--binary') + '\n');
    fs.writeFileSync(path.join(resultDir, 'summary.md'), 'summary\n');
  };

  craft('stray', (dir) => fs.appendFileSync(path.join(dir, 'README.md'), 'x\n'));
  assert.throws(() => publish(publishArgs(fx, g, { gh: state.gh })), /outside LESSONS\.md and docs\/code-standards\.md: README\.md/);

  craft('insert', (dir) => {
    const f = path.join(dir, 'LESSONS.md');
    fs.writeFileSync(f, `# inserted above the watermark\n${fs.readFileSync(f, 'utf8')}`);
  });
  assert.throws(() => publish(publishArgs(fx, g, { gh: state.gh })), /changed line 1 of LESSONS\.md/);

  craft('nosummary', () => {});
  fs.writeFileSync(path.join(resultDir, 'summary.md'), '');
  assert.throws(() => publish(publishArgs(fx, g, { gh: state.gh })), /did not write the audit summary/);

  assert.deepEqual(originBranches(fx), []);
  assert.equal(state.prs.length, 0);
});

test('a run whose PR creation failed is resumed by the next run without auditing again', (t) => {
  const fx = makeOrigin(t);
  auditAndPackage(fx);
  const failing = fakeGh(fx, { failCreate: true });
  const g1 = gate({ cwd: cloneAt(fx, 'gate1'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: failing.gh });
  assert.throws(() => publish(publishArgs(fx, g1, { gh: failing.gh })), /is pushed; the next run opens the pull request/);
  const [branch] = originBranches(fx);
  const pushed = git(fx.origin, 'rev-parse', `refs/heads/${branch}`);

  const working = fakeGh(fx);
  // fork 里同名分支开过（并关闭）的 PR 与本仓库的结果分支无关
  working.prs.push({ number: 99, headRefName: branch, state: 'CLOSED', isCrossRepository: true });
  const g2 = gate({ cwd: cloneAt(fx, 'gate2'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: working.gh });
  assert.equal(g2.mode, 'resume', 'Claude must not run again for the same range');
  assert.equal(g2.branch, branch);

  // resume 不需要审计产物
  fs.rmSync(path.join(fx.root, 'result'), { recursive: true, force: true });
  publish(publishArgs(fx, g2, { gh: working.gh }));
  assert.deepEqual(originBranches(fx), [branch]);
  assert.equal(git(fx.origin, 'rev-parse', `refs/heads/${branch}`), pushed);
  const opened = working.prs.filter((p) => !p.isCrossRepository);
  assert.equal(opened.length, 1);
  assert.equal(opened[0].headRefName, branch);
  assert.match(opened[0].title, /^lessons: 夜间复盘审计了 1 个提交/);
  assert.deepEqual(checkPrTitle(opened[0].title), []);
  assert.match(opened[0].body, /Reviewed 1 commit; added one lesson\./);
});

test('a range whose audit PR was closed by the Maintainer is audited again, not resumed', (t) => {
  const fx = makeOrigin(t);
  auditAndPackage(fx);
  const state = fakeGh(fx);
  const g1 = gate({ cwd: cloneAt(fx, 'gate1'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  publish(publishArgs(fx, g1, { gh: state.gh }));
  state.prs[0].state = 'CLOSED';

  const g2 = gate({ cwd: cloneAt(fx, 'gate2'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  assert.equal(g2.mode, 'audit');
  assert.equal(g2.branch, g1.branch);
  publish(publishArgs(fx, g2, { gh: state.gh, now: new Date('2026-12-03T18:30:00Z') }));
  assert.equal(state.prs.length, 2);
  assert.match(git(fx.origin, 'show', `refs/heads/${g2.branch}:LESSONS.md`).split('\n')[0], /2026-12-04 02:30/);
});

/** 在 origin 的结果分支上做手脚（模拟首次推送后有人追加或改写提交）。 */
function rewriteBranch(fx, branch, edit) {
  const dir = cloneAt(fx, `tamper-${Math.random().toString(36).slice(2)}`, branch);
  edit(dir);
  git(dir, 'push', '-q', '--force', 'origin', `HEAD:refs/heads/${branch}`);
}

function pushedButNoPr(fx) {
  auditAndPackage(fx);
  const failing = fakeGh(fx, { failCreate: true });
  const g = gate({ cwd: cloneAt(fx, 'gate1'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: failing.gh });
  assert.throws(() => publish(publishArgs(fx, g, { gh: failing.gh })), /is pushed/);
  return g.branch;
}

test('resume refuses a result branch that is no longer exactly one result commit on the audited head', (t) => {
  const fx = makeOrigin(t);
  const branch = pushedButNoPr(fx);
  // 追加两个提交：先改 README，最后一个只改 LESSONS.md——只看最后一个提交会放行
  rewriteBranch(fx, branch, (dir) => {
    fs.appendFileSync(path.join(dir, 'README.md'), 'appended\n');
    git(dir, 'commit', '-q', '-am', 'docs: appended');
    fs.appendFileSync(path.join(dir, 'LESSONS.md'), 'appended\n');
    git(dir, 'commit', '-q', '-am', 'lessons: appended');
  });
  const state = fakeGh(fx);
  const g = gate({ cwd: cloneAt(fx, 'gate2'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  assert.equal(g.mode, 'resume');
  assert.throws(() => publish(publishArgs(fx, g, { gh: state.gh })), /is not exactly one commit on the audited main commit/);
  assert.equal(state.prs.length, 0);
});

test('resume refuses a result commit that touches other files or does not advance the watermark to the audited head', (t) => {
  const cases = [
    [(dir) => fs.appendFileSync(path.join(dir, 'README.md'), 'x\n'), /touches README\.md/],
    [(dir, fx) => setLine1(path.join(dir, 'LESSONS.md'), `<!-- reviewed-through: ${fx.mark.slice(0, 12)} (x) -->`), /sets the watermark to/],
  ];
  for (const [edit, re] of cases) {
    // 每种篡改各用一份新夹具，互不叠加
    const fx = makeOrigin(t);
    const branch = pushedButNoPr(fx);
    rewriteBranch(fx, branch, (dir) => {
      edit(dir, fx);
      git(dir, 'commit', '-q', '-a', '--amend', '--no-edit');
    });
    const state = fakeGh(fx);
    const g = gate({ cwd: cloneAt(fx, `gate-${Math.random().toString(36).slice(2)}`), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
    assert.equal(g.mode, 'resume');
    assert.throws(() => publish(publishArgs(fx, g, { gh: state.gh })), re);
    assert.equal(state.prs.length, 0);
  }
});

test('publish refuses an audit result whose patch is missing, but publishes an empty patch as "no changes"', (t) => {
  const fx = makeOrigin(t);
  const state = fakeGh(fx);
  const g = gate({ cwd: cloneAt(fx, 'gate'), ref: 'refs/heads/main', hasKey: true, repo: REPO, gh: state.gh });
  const resultDir = path.join(fx.root, 'result');
  fs.mkdirSync(resultDir, { recursive: true });
  fs.writeFileSync(path.join(resultDir, 'summary.md'), 'Reviewed 1 commit; added one lesson.\n');
  assert.throws(() => publish(publishArgs(fx, g, { gh: state.gh })), /has no changes\.patch/);
  assert.deepEqual(originBranches(fx), []);

  fs.writeFileSync(path.join(resultDir, 'changes.patch'), '');
  fs.writeFileSync(path.join(resultDir, 'summary.md'), 'Reviewed 1 commit; no findings.\n');
  const out = publish(publishArgs(fx, g, { gh: state.gh }));
  assert.deepEqual(git(fx.origin, 'diff', '--name-only', fx.head, `refs/heads/${out.branch}`).split('\n'), ['LESSONS.md']);
});

test('each case gets its own origin: pushes to one never reach another or the shared template', (t) => {
  const a = makeOrigin(t);
  const dir = cloneAt(a, 'push');
  git(dir, 'commit', '-q', '--allow-empty', '-m', 'only in a');
  git(dir, 'push', '-q', 'origin', 'HEAD:refs/heads/main', 'HEAD:refs/heads/extra');
  assert.notEqual(git(a.origin, 'rev-parse', 'main'), a.head);
  const b = makeOrigin(t);
  assert.equal(git(b.origin, 'rev-parse', 'main'), b.head);
  assert.equal(git(b.origin, 'for-each-ref', '--format=%(refname)', 'refs/heads/'), 'refs/heads/main');
});

test('the fixture copies tracked files only, never untracked files from the working tree', (t) => {
  const src = makeTempDir(t, 'duohelm-src-');
  const dest = makeTempDir(t, 'duohelm-dest-');
  git(src, 'init', '-q', '-b', 'main');
  fs.writeFileSync(path.join(src, 'tracked.txt'), 'committed\n');
  git(src, 'add', 'tracked.txt');
  git(src, 'commit', '-q', '-m', 'x');
  fs.writeFileSync(path.join(src, 'tracked.txt'), 'edited, not committed\n');
  fs.writeFileSync(path.join(src, '.env'), 'TOKEN=secret\n');
  fs.mkdirSync(path.join(src, 'debug'));
  fs.writeFileSync(path.join(src, 'debug', 'out.log'), 'noise\n');

  assert.deepEqual(copyTrackedFiles(src, dest), ['tracked.txt']);
  assert.deepEqual(fs.readdirSync(dest), ['tracked.txt']);
  assert.equal(fs.readFileSync(path.join(dest, 'tracked.txt'), 'utf8'), 'edited, not committed\n');
});
