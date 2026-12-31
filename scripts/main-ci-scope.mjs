#!/usr/bin/env node
/**
 * 判定推送到 main 的提交是否已经在 PR 上通过全部必需检查（.github/workflows/main.yml 的 reuse job）。
 *
 * 只有下面全部成立才输出 verified=true，main 上随之只跑 PR 没覆盖的 macOS ARM 检查与缓存更新：
 * 1. 事件是 push，ref 是 refs/heads/main；
 * 2. 恰好一个已合并、目标是本仓库 main、merge_commit_sha 等于本次提交的 PR（直接推送查不到）；
 * 3. 本次提交与 PR head 的 git tree 相同；
 * 4. 推送前的 main 是 PR head 的祖先，即 PR CI 测过的合并结果就是 head 的代码；
 * 5. head 上 pull_request 事件的 ci / go / desktop / python 运行每一次都成功，pr-title 的最新一次成功；
 * 6. 这些运行（同一工作流取最新一次）里，REQUIRED_CHECKS 逐个存在且结论为 success。
 * 任何异常、非 2xx、字段缺失、列表不全都按“不知道”处理：verified=false，跑全部检查。
 *
 * 已知局限：API 不提供 PR 运行当时的目标分支，先以别的分支为目标跑完检查、再改为 main 且没有新提交的 PR 识别不出
 * （规则集的必需检查同样接受这种情况）。
 *
 * 用法：node scripts/main-ci-scope.mjs decide
 * 环境变量：GITHUB_EVENT_NAME、GITHUB_REF、GITHUB_SHA、GITHUB_REPOSITORY、GITHUB_API_URL、GITHUB_SERVER_URL、
 * GITHUB_TOKEN、BEFORE_SHA（github.event.before）、GITHUB_OUTPUT、GITHUB_STEP_SUMMARY。
 * 退出码：0 已给出判定（含 verified=false）；1 写不出 GITHUB_OUTPUT（下游读到空输出，跑全部）；2 用法错误。
 */
import fs from 'node:fs';

import { isDirectRun } from './lib/direct-run.mjs';

const perOs = (name, oses) => oses.map((os) => `${name} (${os}-latest)`);
const ALL_OS = ['ubuntu', 'windows', 'macos'];
const LINUX_WINDOWS = ['ubuntu', 'windows'];

/** main 规则集的必需检查，按产生它们的工作流分组；main-ci-scope.test.mjs 与工作流文件核对。 */
export const REQUIRED_CHECKS = {
  'ci.yml': [...perOs('Repository guards', LINUX_WINDOWS), 'Commit message ledger'],
  'pr-title.yml': ['PR title is Chinese'],
  'go.yml': [...perOs('Go build and test', ALL_OS), 'Go lint and buf (ubuntu-latest)'],
  'desktop.yml': perOs('Desktop build and test', ALL_OS),
  'python.yml': perOs('Python lint, typecheck and test', ALL_OS),
};
/** 改标题会在同一提交上留下被取消或失败的旧运行，这个工作流只看最新一次。 */
const LATEST_ONLY = 'pr-title.yml';

/** 精简模式下 main 上不运行的检查（PR 专属的两项本来就不在 main 上运行，不列）。 */
export const SKIPPED_WHEN_VERIFIED = [
  ...perOs('Repository guards', LINUX_WINDOWS),
  ...perOs('Go test', LINUX_WINDOWS),
  'Go race (ubuntu-latest)',
  ...perOs('Go build and test', ALL_OS),
  'Go lint and buf (ubuntu-latest)',
  ...perOs('Desktop build and test', LINUX_WINDOWS),
  ...perOs('Python lint, typecheck and test', LINUX_WINDOWS),
];
/** 精简模式下仍在 macOS ARM 上运行的检查。 */
export const KEPT_WHEN_VERIFIED = [
  'Go test (macos-latest)',
  'Go race (macos-latest)',
  'Desktop build and test (macos-latest)',
  'Python lint, typecheck and test (macos-latest)',
];

const SHA_RE = /^[0-9a-f]{40}$/;
const REPO_RE = /^[\w.-]+\/[\w.-]+$/;
const PAGE = 100;

const delay = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

/** 返回 get(path)：GET 一次并解析 JSON；非 2xx、超时、解析失败都抛出。 */
export function createApi({ apiUrl, token, fetchImpl = fetch, timeoutMs = 20000 }) {
  return async (path) => {
    if (!token) throw new Error('缺少 GITHUB_TOKEN');
    const res = await fetchImpl(`${apiUrl}${path}`, {
      headers: {
        Accept: 'application/vnd.github+json',
        Authorization: `Bearer ${token}`,
        'X-GitHub-Api-Version': '2022-11-28',
        'User-Agent': 'main-ci-scope',
      },
      signal: AbortSignal.timeout(timeoutMs),
    });
    if (!res.ok) throw new Error(`HTTP ${res.status}：${path}`);
    return res.json();
  };
}

async function withRetry(fn, { attempts, delayMs, sleep, log }) {
  for (let i = 1; ; i++) {
    try {
      return await fn();
    } catch (err) {
      if (i >= attempts) throw err;
      log(`第 ${i}/${attempts} 次没有成功：${err.message}；${delayMs / 1000} 秒后重试`);
      await sleep(delayMs);
    }
  }
}

class Unverified extends Error {}

function require_(condition, reason) {
  if (!condition) throw new Unverified(reason);
}

/** { total_count, <key>: [...] } 形式的列表；缺字段或没有一次取全都按未知处理。 */
function fullList(body, key) {
  const items = body?.[key];
  require_(Array.isArray(items) && Number.isInteger(body.total_count), `接口返回缺少 total_count 或 ${key}`);
  require_(body.total_count <= items.length, `${key} 共 ${body.total_count} 条，只返回了 ${items.length} 条`);
  return items;
}

async function verify(event, api, retry) {
  const { name, ref, sha, before, repo } = event;
  require_(name === 'push', `事件是 ${name || '（空）'}，不是 push`);
  require_(ref === 'refs/heads/main', `ref 是 ${ref || '（空）'}，不是 refs/heads/main`);
  require_(REPO_RE.test(repo ?? ''), '缺少仓库名');
  require_(SHA_RE.test(sha ?? ''), '缺少本次提交的 SHA');
  require_(SHA_RE.test(before ?? '') && !/^0+$/.test(before), '缺少推送前的提交 SHA');
  const get = (path) => retry(() => api(`/repos/${repo}${path}`));

  const isThisMerge = (p) =>
    Boolean(p?.merged_at) && p.base?.ref === 'main' && p.base?.repo?.full_name === repo && p.merge_commit_sha === sha;
  // 刚合并时 PR 关联可能还没更新：查不到也重试
  const pulls = await retry(async () => {
    const list = await api(`/repos/${repo}/commits/${sha}/pulls?per_page=${PAGE}`);
    if (!Array.isArray(list)) throw new Error('commits/pulls 返回的不是列表');
    if (list.length < PAGE && !list.some(isThisMerge)) {
      throw new Unverified('没有已合并到本仓库 main、且 merge_commit_sha 等于本次提交的 PR（直接推送时如此）');
    }
    return list;
  });
  require_(pulls.length < PAGE, '关联的 PR 太多，列表可能不全');
  const merged = pulls.filter(isThisMerge);
  require_(merged.length === 1, `匹配本次提交的已合并 PR 有 ${merged.length} 个`);
  const pr = merged[0];
  const head = pr.head?.sha;
  require_(Number.isInteger(pr.number) && SHA_RE.test(head ?? ''), 'PR 缺少编号或 head SHA');

  const treeOf = async (commit) => {
    const tree = (await get(`/git/commits/${commit}`))?.tree?.sha;
    require_(SHA_RE.test(tree ?? ''), `读不到提交 ${commit} 的 tree`);
    return tree;
  };
  require_((await treeOf(sha)) === (await treeOf(head)), `本次提交与 PR #${pr.number} 的 head 代码不同`);

  const cmp = await get(`/compare/${before}...${head}?per_page=1`);
  require_(
    cmp?.behind_by === 0 && cmp.merge_base_commit?.sha === before,
    `推送前的 main（${before}）不是 PR head 的祖先，PR CI 测的合并结果可能与本次提交不同`
  );

  const runList = fullList(await get(`/actions/runs?head_sha=${head}&event=pull_request&per_page=${PAGE}`), 'workflow_runs');
  for (const run of runList) {
    require_(
      typeof run?.path === 'string' && Number.isInteger(run.id) && Number.isInteger(run.run_number),
      '工作流运行缺少 path、id 或 run_number'
    );
  }
  const succeeded = (x) => x.status === 'completed' && x.conclusion === 'success';
  const runs = [];
  for (const [file, checks] of Object.entries(REQUIRED_CHECKS)) {
    const own = runList
      .filter((r) => r.path.split('@')[0] === `.github/workflows/${file}` && r.head_sha === head && r.event === 'pull_request')
      .sort((a, b) => b.run_number - a.run_number);
    require_(own.length > 0, `PR head 上没有 ${file} 的 pull_request 运行`);
    for (const run of file === LATEST_ONLY ? own.slice(0, 1) : own) {
      require_(succeeded(run), `${file} 的运行 ${run.id} 是 ${run.status} / ${run.conclusion}`);
    }
    const jobs = fullList(await get(`/actions/runs/${own[0].id}/jobs?filter=latest&per_page=${PAGE}`), 'jobs');
    for (const check of checks) {
      const found = jobs.filter((j) => j?.name === check);
      require_(found.length > 0, `${file} 的运行 ${own[0].id} 缺少必需检查 ${check}`);
      require_(found.every(succeeded), `必需检查 ${check} 的结论是 ${found.map((j) => j.conclusion).join(', ')}`);
    }
    runs.push({ workflow: file, id: own[0].id });
  }
  return { verified: true, reason: `PR #${pr.number} 已在相同代码上通过全部必需检查`, pr: { number: pr.number, head }, runs };
}

/**
 * @param {{event: {name: string, ref: string, sha: string, before: string, repo: string},
 *   api: (path: string) => Promise<any>, sleep?: (ms: number) => Promise<void>}} input
 * @returns {Promise<{verified: boolean, reason: string, pr: {number: number, head: string} | null, runs?: object[]}>}
 */
export async function decideScope({ event, api, sleep = delay, attempts = 4, delayMs = 15000, log = () => {} }) {
  const retry = (fn) => withRetry(fn, { attempts, delayMs, sleep, log });
  try {
    return await verify(event, api, retry);
  } catch (err) {
    const reason = err instanceof Unverified ? err.message : `判定过程出错：${err?.message ?? err}`;
    return { verified: false, reason, pr: null };
  }
}

/** Job Summary 的 Markdown。 */
export function renderSummary(result, { repo, serverUrl = 'https://github.com' }) {
  const base = `${serverUrl}/${repo}`;
  if (result.verified !== true) {
    return ['## main CI：运行全部检查', '', `原因：${result.reason}`, ''].join('\n');
  }
  return [
    '## main CI：只运行 macOS ARM 检查与缓存更新',
    '',
    `依据：[PR #${result.pr.number}](${base}/pull/${result.pr.number}) 的 head \`${result.pr.head}\` 代码与本次提交相同，14 项必需检查全部成功。`,
    '',
    ...result.runs.map((r) => `- [${r.workflow} 的 PR 运行](${base}/actions/runs/${r.id})`),
    '',
    '| 检查 | 本次 main 运行 |',
    '| --- | --- |',
    ...SKIPPED_WHEN_VERIFIED.map((name) => `| ${name} | 未运行 |`),
    ...KEPT_WHEN_VERIFIED.map((name) => `| ${name} | 在 macOS ARM 上运行 |`),
    '',
    '`Cache only:` 开头的 job 只更新缓存，不是检查。本次运行的成功不能作为发布依据（见 docs/code-standards.md 的发布门槛）。',
    '',
  ].join('\n');
}

export async function main(argv, env, { api, sleep, log = console.log } = {}) {
  if (argv.length !== 1 || argv[0] !== 'decide') {
    console.error('用法：node scripts/main-ci-scope.mjs decide');
    return 2;
  }
  const result = await decideScope({
    event: {
      name: env.GITHUB_EVENT_NAME,
      ref: env.GITHUB_REF,
      sha: env.GITHUB_SHA,
      before: env.BEFORE_SHA,
      repo: env.GITHUB_REPOSITORY,
    },
    api: api ?? createApi({ apiUrl: env.GITHUB_API_URL || 'https://api.github.com', token: env.GITHUB_TOKEN }),
    sleep,
    log,
  });
  log(`verified=${result.verified}：${result.reason}`);
  if (env.GITHUB_STEP_SUMMARY) {
    try {
      const summary = renderSummary(result, { repo: env.GITHUB_REPOSITORY, serverUrl: env.GITHUB_SERVER_URL });
      fs.appendFileSync(env.GITHUB_STEP_SUMMARY, summary);
    } catch (err) {
      log(`写 Job Summary 失败：${err.message}`);
    }
  }
  try {
    if (!env.GITHUB_OUTPUT) throw new Error('没有设置 GITHUB_OUTPUT');
    fs.appendFileSync(env.GITHUB_OUTPUT, `verified=${result.verified}\n`);
  } catch (err) {
    console.error(`写 GITHUB_OUTPUT 失败：${err.message}`);
    return 1;
  }
  return 0;
}

if (isDirectRun(import.meta.url)) {
  process.exitCode = await main(process.argv.slice(2), process.env);
}
