#!/usr/bin/env node
/**
 * 夜间复盘审计（.github/workflows/nightly-audit.yml）的判断与发布逻辑。
 *
 * 工作流只准备环境并调用这里的三个子命令；逻辑集中在本文件，由 scripts/nightly-audit.test.mjs 离线回归。
 * 水位线（LESSONS.md 第 1 行）是“下次从哪里开始审”的依据，所以只有真正审完的 main 提交才能推进它：
 *
 *   gate     audit job、运行 Claude 之前：只接受 refs/heads/main；水位线必须是可解析、且为 main HEAD 祖先的提交；
 *            仍有未关闭的复盘 PR 或没有新提交时跳过；同一水位线已有推送成功却从未开过 PR 的复盘分支时，
 *            进入 resume 模式（不再调用模型，只补开 PR）。
 *   package  audit job、Claude 之后：只允许改 LESSONS.md 与 docs/code-standards.md；没有 Claude 写的摘要
 *            就视为没有审完，直接失败（水位线不动，下次自动重试）；打包补丁与摘要。
 *   publish  publish job（不运行 Claude，持有写权限）：复核补丁范围、摘要与第 1 行，推进水位线，跑守卫与
 *            提交信息守卫，提交到按审查区间命名的分支，推送并开 PR；resume 模式只补开 PR。
 */
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { checkCommitMessage } from './check-commit-messages.mjs';
import { parseWatermark } from './check-repo-guards.mjs';

export const ALLOWED_FILES = ['LESSONS.md', 'docs/code-standards.md'];
export const BRANCH_PREFIX = 'nightly-audit/';
const SHORT_LEN = 12;

export class AuditError extends Error {}

function run(cmd, args, { cwd, allowFail = false, label } = {}) {
  const res = spawnSync(cmd, args, { cwd, encoding: 'utf8', maxBuffer: 64 * 1024 * 1024 });
  if (res.error) throw res.error;
  if (res.status !== 0 && !allowFail) {
    // label 用于含凭据的命令：报错时不回显参数
    throw new AuditError(`${label ?? `${cmd} ${args.join(' ')}`} failed (exit ${res.status}): ${res.stderr.trim()}`);
  }
  return res;
}

const git = (cwd, ...args) => run('git', args, { cwd }).stdout.trim();

function ghJson(gh, args) {
  const res = gh(args);
  if (res.status !== 0) throw new AuditError(`gh ${args.join(' ')} failed (exit ${res.status}): ${String(res.stderr).trim()}`);
  return JSON.parse(res.stdout || 'null');
}

export function defaultGh(args) {
  return spawnSync('gh', args, { encoding: 'utf8' });
}

/** 审查区间 mark..head 的结果分支名：同一区间的重试落在同一个分支上。 */
export function branchFor(mark, head) {
  return `${BRANCH_PREFIX}${mark.slice(0, SHORT_LEN)}-${head.slice(0, SHORT_LEN)}`;
}

const BRANCH_RE = /^nightly-audit\/([0-9a-f]{12})-([0-9a-f]{12})$/;
const PR_FIELDS = 'number,headRefName,baseRefName,isCrossRepository';

/**
 * 只有本仓库发起、目标为 main、分支名符合审查区间格式的 PR 才是复盘 PR。
 * 外部 fork 用同样前缀的分支开 PR，不能让夜间复盘一直跳过。
 */
export function isOwnAuditPr(pr) {
  return !pr.isCrossRepository && pr.baseRefName === 'main' && BRANCH_RE.test(pr.headRefName);
}

/**
 * resume 前复核已推送的结果分支：PR 展示的是整条分支相对 main 的差异，所以只看最后一个提交不够。
 * 必须恰好是所审 main 提交上的一个结果提交、只改两个允许的文件、水位线从 mark 推进到该 main 提交。
 */
function verifyResultBranch(cwd, branch, tip, mark) {
  const refuse = (why) => {
    throw new AuditError(`Existing branch ${branch} ${why}; refusing to open a PR. Inspect or delete the branch by hand.`);
  };
  const parsed = BRANCH_RE.exec(branch);
  if (!parsed) refuse('is not named nightly-audit/<mark12>-<head12>');
  const parents = git(cwd, 'rev-list', '--parents', '-n', '1', tip).split(' ').slice(1);
  if (parents.length !== 1) refuse('does not end in a single-parent result commit');
  const base = parents[0];
  if (!base.startsWith(parsed[2])) refuse(`is not exactly one commit on the audited main commit ${parsed[2]}`);
  if (run('git', ['merge-base', '--is-ancestor', base, 'HEAD'], { cwd, allowFail: true }).status !== 0) {
    refuse(`is based on ${base}, which is not on main`);
  }
  const outside = git(cwd, 'diff', '--name-only', base, tip).split('\n').filter(Boolean).filter((p) => !ALLOWED_FILES.includes(p));
  if (outside.length) refuse(`touches ${outside.join(', ')}`);
  const newMark = parseWatermark(firstLine(git(cwd, 'show', `${tip}:LESSONS.md`)));
  if (newMark !== base.slice(0, SHORT_LEN)) refuse(`sets the watermark to ${newMark}, not to the audited commit ${base.slice(0, SHORT_LEN)}`);
  const oldMark = parseWatermark(firstLine(git(cwd, 'show', `${base}:LESSONS.md`)));
  const oldFull = oldMark && run('git', ['rev-parse', '--verify', '--quiet', `${oldMark}^{commit}`], { cwd, allowFail: true }).stdout.trim();
  if (oldFull !== mark) refuse(`was audited from ${oldMark}, not from the current watermark ${mark.slice(0, SHORT_LEN)}`);
}

function firstLine(text) {
  return text.split(/\r?\n/, 1)[0];
}

export function gate({ cwd, ref, hasKey, repo, gh = defaultGh }) {
  if (!hasKey) return { run: false, notice: 'ANTHROPIC_API_KEY is not configured; nightly audit skipped.' };
  if (ref !== 'refs/heads/main') {
    throw new AuditError(`Nightly audit only runs on refs/heads/main (this run is on ${ref}); dispatch it from main.`);
  }

  const line = firstLine(fs.readFileSync(path.join(cwd, 'LESSONS.md'), 'utf8'));
  const markSha = parseWatermark(line);
  if (!markSha) throw new AuditError(`LESSONS.md line 1 is not a reviewed-through watermark with a commit id: ${line}`);
  const resolved = run('git', ['rev-parse', '--verify', '--quiet', `${markSha}^{commit}`], { cwd, allowFail: true });
  if (resolved.status !== 0) throw new AuditError(`Watermark ${markSha} is not a commit in this repository.`);
  const mark = resolved.stdout.trim();
  const head = git(cwd, 'rev-parse', 'HEAD');
  if (run('git', ['merge-base', '--is-ancestor', mark, head], { cwd, allowFail: true }).status !== 0) {
    throw new AuditError(`Watermark ${markSha} is not an ancestor of main ${head}; fix LESSONS.md line 1 by hand.`);
  }

  const open = ghJson(gh, ['pr', 'list', '--repo', repo, '--state', 'open', '--limit', '200', '--json', PR_FIELDS]).filter(isOwnAuditPr);
  if (open.length > 0) {
    const list = open.map((pr) => `#${pr.number}`).join(', ');
    return { run: false, notice: `Nightly audit pull request(s) still open (${list}); skipping until they are merged or closed.` };
  }

  // 上次已推送结果分支、但开 PR 失败：补开 PR，不重复审查。开过 PR（被关闭）的分支不算；
  // fork 里同名分支开的 PR 与本仓库的结果分支无关，不算。
  const refs = ghJson(gh, ['api', `repos/${repo}/git/matching-refs/heads/${BRANCH_PREFIX}`]) ?? [];
  for (const r of refs) {
    const branch = r.ref.replace(/^refs\/heads\//, '');
    const parsed = BRANCH_RE.exec(branch);
    if (!parsed || parsed[1] !== mark.slice(0, SHORT_LEN)) continue;
    const prs = ghJson(gh, ['pr', 'list', '--repo', repo, '--state', 'all', '--head', branch, '--json', PR_FIELDS]).filter(
      (pr) => !pr.isCrossRepository
    );
    if (prs.length === 0) {
      return { run: true, mode: 'resume', mark, head, short: head.slice(0, SHORT_LEN), count: 0, branch };
    }
  }

  const count = Number(git(cwd, 'rev-list', '--count', `${mark}..${head}`, '--', '.', ':(exclude)LESSONS.md'));
  if (count === 0) return { run: false, notice: `No new commits since ${markSha}; nothing to review.` };
  return { run: true, mode: 'audit', mark, head, short: head.slice(0, SHORT_LEN), count, branch: branchFor(mark, head) };
}

function changedPaths(cwd) {
  const out = run('git', ['status', '--porcelain=v1', '-z', '--untracked-files=all'], { cwd }).stdout;
  const entries = out.split('\0').filter(Boolean);
  const paths = [];
  for (let i = 0; i < entries.length; i++) {
    const e = entries[i];
    paths.push(e.slice(3));
    if (e[0] === 'R' || e[0] === 'C') paths.push(entries[++i]);
  }
  return paths;
}

function readSummary(file) {
  const text = file && fs.existsSync(file) ? fs.readFileSync(file, 'utf8') : '';
  if (!text.trim()) {
    throw new AuditError(
      'Claude did not write the audit summary, so the audit is not treated as complete. ' +
        'Nothing is published and the watermark stays where it is; the next run retries.'
    );
  }
  return text;
}

export function packageResult({ cwd, summaryFile, resultDir }) {
  const unexpected = changedPaths(cwd).filter((p) => !ALLOWED_FILES.includes(p));
  if (unexpected.length) {
    throw new AuditError(`Audit modified files outside ${ALLOWED_FILES.join(' and ')}: ${unexpected.join(', ')}`);
  }
  const summary = readSummary(summaryFile);
  fs.mkdirSync(resultDir, { recursive: true });
  const patch = run('git', ['diff', '--binary', '--', ...ALLOWED_FILES], { cwd }).stdout;
  fs.writeFileSync(path.join(resultDir, 'changes.patch'), patch);
  fs.writeFileSync(path.join(resultDir, 'summary.md'), summary);
  return { patchBytes: Buffer.byteLength(patch), summaryBytes: Buffer.byteLength(summary) };
}

/** 北京时间戳，例如 2026-12-03 02:30 +0800。 */
export function stamp(now) {
  const t = new Date(now.getTime() + 8 * 3600 * 1000).toISOString();
  return `${t.slice(0, 10)} ${t.slice(11, 16)} +0800`;
}

function rewriteWatermark(file, watermark) {
  const text = fs.readFileSync(file, 'utf8');
  const nl = text.indexOf('\n');
  const eol = nl > 0 && text[nl - 1] === '\r' ? '\r\n' : '\n';
  fs.writeFileSync(file, `${watermark}${eol}${nl >= 0 ? text.slice(nl + 1) : ''}`);
}

function createPr({ gh, repo, branch, title, bodyFile }) {
  const res = gh(['pr', 'create', '--repo', repo, '--base', 'main', '--head', branch, '--title', title, '--body-file', bodyFile]);
  if (res.status !== 0) {
    throw new AuditError(
      `gh pr create failed (exit ${res.status}): ${String(res.stderr).trim()}. ` +
        `Branch ${branch} is pushed; the next run opens the pull request without re-running the audit.`
    );
  }
  return String(res.stdout).trim();
}

export function publish({
  cwd,
  mode,
  resultDir,
  mark,
  head,
  short,
  count,
  branch,
  repo,
  serverUrl = 'https://github.com',
  token = '',
  gh = defaultGh,
  now = new Date(),
  log = console.log,
}) {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'nightly-audit-'));
  // 凭据只在需要它的那一条 git 命令里提供（checkout 未持久化凭据），不写入 .git/config
  const auth = token ? Buffer.from(`x-access-token:${token}`).toString('base64') : '';
  if (auth) log(`::add-mask::${auth}`);
  const authArgs = auth ? ['-c', `http.${serverUrl}/.extraheader=AUTHORIZATION: basic ${auth}`] : [];

  if (mode === 'resume') {
    run('git', [...authArgs, 'fetch', '--no-tags', 'origin', `+refs/heads/${branch}:refs/remotes/origin/${branch}`], {
      cwd,
      label: `git fetch origin ${branch}`,
    });
    const tip = `refs/remotes/origin/${branch}`;
    verifyResultBranch(cwd, branch, tip, mark);
    const bodyFile = path.join(tmp, 'body.md');
    fs.writeFileSync(bodyFile, git(cwd, 'log', '-1', '--format=%b', tip));
    const url = createPr({ gh, repo, branch, title: git(cwd, 'log', '-1', '--format=%s', tip), bodyFile });
    return { mode, branch, url };
  }

  if (git(cwd, 'rev-parse', 'HEAD') !== head) throw new AuditError(`Checkout is not at the audited main commit ${head}.`);
  const summary = readSummary(path.join(resultDir, 'summary.md'));

  // 补丁来自运行 Claude 的 job：在有写权限的 job 中再校验一次，只允许触及两个文件
  // 打包步骤总会写出补丁：零字节表示“审完、无改动”，文件缺失说明产物不完整，不能当成无发现
  const patch = path.join(resultDir, 'changes.patch');
  if (!fs.existsSync(patch)) {
    throw new AuditError('The audit result has no changes.patch (an empty file means "no changes"); refusing to publish.');
  }
  if (fs.statSync(patch).size > 0) {
    const touched = run('git', ['apply', '--numstat', patch], { cwd })
      .stdout.split('\n')
      .filter(Boolean)
      .map((l) => l.split('\t').slice(2).join('\t'));
    const outside = touched.filter((p) => !ALLOWED_FILES.includes(p));
    if (outside.length) {
      throw new AuditError(`Audit patch touches files outside ${ALLOWED_FILES.join(' and ')}: ${outside.join(', ')}`);
    }
    run('git', ['apply', '--index', patch], { cwd });
  }

  // 下面只改写第 1 行：补丁若在水位线上方插行或删掉水位线，会吞掉一行正文或留下旧水位线
  const lessons = path.join(cwd, 'LESSONS.md');
  if (firstLine(fs.readFileSync(lessons, 'utf8')) !== firstLine(git(cwd, 'show', 'HEAD:LESSONS.md'))) {
    throw new AuditError('The audit patch changed line 1 of LESSONS.md (the reviewed-through watermark); refusing to overwrite it.');
  }
  const watermark = `<!-- reviewed-through: ${short} (${stamp(now)}) -->`;
  if (parseWatermark(watermark) !== short) throw new AuditError(`Cannot build a watermark for ${short}.`);
  rewriteWatermark(lessons, watermark);

  run(process.execPath, [path.join(cwd, 'scripts', 'check-repo-guards.mjs'), cwd], { cwd });

  run('git', ['add', '--', ...ALLOWED_FILES], { cwd });
  const changed = git(cwd, 'diff', '--cached', '--name-only').split('\n').filter(Boolean).length;
  const message = [
    `lessons: nightly audit reviewed ${count} commit(s) through ${short}`,
    '',
    `Automated nightly audit of ${mark}..${head} (docs/agent-operations.md section 4).`,
    `Files changed by the audit: ${changed} (watermark update included).`,
    '',
    summary.trim(),
    '',
    'Verified: node scripts/check-repo-guards.mjs -> passed',
    '',
    'Not run:',
    '- Test suites (this commit only edits governance docs).',
    '- Human review of the lessons above; the Maintainer reviews this PR before merging.',
    '',
  ].join('\n');
  const problems = checkCommitMessage(message);
  if (problems.length) throw new AuditError(`Generated commit message is invalid: ${problems.join('; ')}`);
  const msgFile = path.join(tmp, 'commit-msg.txt');
  fs.writeFileSync(msgFile, message);

  git(cwd, 'switch', '-q', '-c', branch);
  run('git', ['-c', 'user.name=github-actions[bot]', '-c', 'user.email=41898282+github-actions[bot]@users.noreply.github.com',
    'commit', '-q', '-F', msgFile], { cwd });
  // “+”：同名分支只可能是本区间此前被关闭的复盘 PR 留下的（未开 PR 的会走 resume），可以覆盖
  run('git', [...authArgs, 'push', 'origin', `+HEAD:refs/heads/${branch}`], { cwd, label: `git push origin ${branch}` });

  const bodyFile = path.join(tmp, 'body.md');
  fs.writeFileSync(bodyFile, summary);
  const url = createPr({ gh, repo, branch, title: `lessons: nightly audit through ${short}`, bodyFile });
  return { mode, branch, url };
}

function writeOutputs(file, values) {
  const text = Object.entries(values).map(([k, v]) => `${k}=${v ?? ''}\n`).join('');
  if (file) fs.appendFileSync(file, text);
  else process.stdout.write(text);
}

function isMain() {
  if (!process.argv[1]) return false;
  return path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url));
}

if (isMain()) {
  const env = process.env;
  const cmd = process.argv[2];
  try {
    if (cmd === 'gate') {
      const out = gate({ cwd: process.cwd(), ref: env.GITHUB_REF, hasKey: env.HAS_KEY === 'true', repo: env.GITHUB_REPOSITORY });
      if (out.notice) console.log(`::notice::${out.notice}`);
      writeOutputs(env.GITHUB_OUTPUT, {
        run: String(out.run),
        mode: out.mode,
        mark: out.mark,
        head: out.head,
        short: out.short,
        count: out.count,
        branch: out.branch,
      });
    } else if (cmd === 'package') {
      const out = packageResult({ cwd: process.cwd(), summaryFile: env.SUMMARY_FILE, resultDir: env.RESULT_DIR });
      console.log(`Packaged audit result: patch ${out.patchBytes} bytes, summary ${out.summaryBytes} bytes.`);
    } else if (cmd === 'publish') {
      const out = publish({
        cwd: process.cwd(),
        mode: env.MODE,
        resultDir: env.RESULT_DIR,
        mark: env.MARK,
        head: env.HEAD_SHA,
        short: env.SHORT,
        count: env.COUNT,
        branch: env.BRANCH,
        repo: env.GITHUB_REPOSITORY,
        serverUrl: env.GITHUB_SERVER_URL,
        token: env.GH_TOKEN,
      });
      console.log(`Opened ${out.url} from ${out.branch} (${out.mode}).`);
    } else {
      console.error('Usage: node scripts/nightly-audit.mjs gate|package|publish');
      process.exit(2);
    }
  } catch (err) {
    if (!(err instanceof AuditError)) throw err;
    console.log(`::error::${err.message}`);
    process.exit(1);
  }
}
