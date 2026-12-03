#!/usr/bin/env node
/**
 * 提交信息守卫：把 docs/code-standards.md「五、提交规范」中可机械判断的部分变成检查。
 *
 * 1. Subject 形如 `<area>: <行为变化>`（area 为小写字母、数字及 . _ / -）；
 * 2. Body 必须包含未覆盖披露行：以 `Not run` / `Not tried` / `Not covered` 开头
 *    （全部覆盖时写 `Not run: none`）。
 * 合并提交（多个父提交）跳过。
 *
 * 用法：
 *   node scripts/check-commit-messages.mjs <rev-list 参数...>     # 例：origin/main..HEAD
 *   node scripts/check-commit-messages.mjs --message-file <path>   # 可作为 commit-msg 钩子
 */

import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const SUBJECT_RE = /^[a-z0-9][a-z0-9._/-]*: \S/;
const DISCLOSURE_RE = /^\s*(?:[-*]\s*)?Not (?:run|tried|covered)\b/im;

/** 去掉 git 注释行（commit-msg 钩子收到的文件里会有），返回规范化文本。 */
function normalize(message) {
  return message
    .replace(/\r\n/g, '\n')
    .split('\n')
    .filter((l) => !l.startsWith('#'))
    .join('\n')
    .trim();
}

export function checkCommitMessage(message) {
  const errors = [];
  const text = normalize(message);
  const [subject = '', ...rest] = text.split('\n');
  const body = rest.join('\n');

  if (!SUBJECT_RE.test(subject)) {
    errors.push(`subject must look like "<area>: <observable behavior change>", got "${subject}"`);
  }
  if (!body.trim()) {
    errors.push('body is empty: record why, Red-before-Green, commands run, and a "Not run" disclosure');
  } else if (!DISCLOSURE_RE.test(body)) {
    errors.push('body must contain a "Not run" / "Not tried" / "Not covered" disclosure line ("Not run: none" if everything was covered)');
  }
  return errors;
}

function git(args, cwd) {
  const res = spawnSync('git', args, { cwd, encoding: 'utf8', maxBuffer: 64 * 1024 * 1024 });
  if (res.status !== 0) {
    throw new Error(`git ${args.join(' ')} failed: ${res.stderr.trim()}`);
  }
  return res.stdout;
}

/** 检查 rev-list 参数选出的所有非合并提交，返回 [{ sha, subject, errors }]（只含有问题的）。 */
export function checkCommitRange(revArgs, cwd = process.cwd()) {
  const out = git(['log', '--format=%H%x00%P%x00%B%x1e', ...revArgs], cwd);
  const failures = [];
  for (const record of out.split('\x1e')) {
    const trimmed = record.replace(/^\n/, '');
    if (!trimmed.trim()) continue;
    const [sha, parents, message] = trimmed.split('\x00');
    if (parents.trim().split(/\s+/).filter(Boolean).length > 1) continue;
    const errors = checkCommitMessage(message);
    if (errors.length > 0) {
      failures.push({ sha, subject: normalize(message).split('\n')[0], errors });
    }
  }
  return failures;
}

function isDirectRun() {
  if (!process.argv[1]) return false;
  const a = path.resolve(process.argv[1]);
  const b = path.resolve(fileURLToPath(import.meta.url));
  return process.platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
}

if (isDirectRun()) {
  const args = process.argv.slice(2);
  if (args[0] === '--message-file') {
    if (!args[1]) {
      console.error('Usage: check-commit-messages.mjs --message-file <path>');
      process.exit(2);
    }
    const errors = checkCommitMessage(fs.readFileSync(args[1], 'utf8'));
    if (errors.length > 0) {
      console.error('Commit message check failed (see docs/code-standards.md section 5):');
      for (const e of errors) console.error(`  - ${e}`);
      process.exit(1);
    }
    process.exit(0);
  }

  if (args.length === 0) {
    console.error('Usage: check-commit-messages.mjs <rev-list args...>   e.g. origin/main..HEAD');
    process.exit(2);
  }

  const failures = checkCommitRange(args);
  if (failures.length > 0) {
    console.error(`Commit message checks failed for ${failures.length} commit(s) (see docs/code-standards.md section 5):`);
    for (const f of failures) {
      console.error(`  ${f.sha.slice(0, 12)} ${f.subject}`);
      for (const e of f.errors) console.error(`    - ${e}`);
    }
    process.exit(1);
  }
  console.log(`Commit message checks passed for ${args.join(' ')}`);
}
