#!/usr/bin/env node
/**
 * 生成物一致性检查（Generated Code Drift Guard）
 *
 * 入库的生成代码（如 buf 生成的 gen/）必须与“干净目录重新生成”的结果逐字节一致：
 * 1. 先检查生成目录相对 HEAD 没有任何差异（含未跟踪文件）。有差异就直接报错并停止，
 *    不重新生成——否则删除再生成会把待排查的手改现场销毁；
 * 2. 删除生成目录，运行生成命令；
 * 3. 再次检查生成目录相对 HEAD 没有任何差异。能抓到生成器版本漂移、契约改了没重新生成，
 *    以及已入库但生成器不再产出的陈旧文件。
 * 验收用 `git status --porcelain -- <dir>`，不用 `git diff --exit-code`（它会漏掉未跟踪的新文件）。
 * 任何一步 git 或生成命令失败都按失败处理：读取失败是 unknown，不是“没有差异”。
 *
 * 用法：node scripts/check-generated.mjs [--repo-root <dir>] --dir <生成目录> -- <生成命令...>
 * 退出码：0 通过，1 检查未通过，2 用法错误。
 */

import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

function runGit(repoRoot, args) {
  const r = spawnSync('git', args, { cwd: repoRoot, encoding: 'utf8' });
  if (r.error || r.status !== 0) {
    const reason = r.error ? r.error.message : (r.stderr || '').trim() || `退出码 ${r.status}`;
    return { ok: false, reason: `git ${args.join(' ')} 失败：${reason}` };
  }
  return { ok: true, stdout: r.stdout };
}

/** 返回生成目录相对 HEAD 的差异行（`git status --porcelain` 输出）；git 失败时返回 error。 */
function porcelain(repoRoot, genDir) {
  // -uall：未跟踪目录展开为逐个文件，报错信息才能指出具体文件名
  const r = runGit(repoRoot, ['status', '--porcelain', '-uall', '--', genDir]);
  if (!r.ok) return { error: r.reason };
  return { lines: r.stdout.split(/\r?\n/).filter((l) => l.trim() !== '') };
}

export function checkGenerated({ repoRoot, genDir, command }) {
  if (!Array.isArray(command) || command.length === 0) {
    return ['缺少生成命令'];
  }
  const dirPath = path.resolve(repoRoot, genDir);
  const rel = path.relative(repoRoot, dirPath);
  if (rel === '' || rel.startsWith('..') || path.isAbsolute(rel)) {
    return [`生成目录必须位于仓库内且不能是仓库根目录：${genDir}`];
  }

  const before = porcelain(repoRoot, genDir);
  if (before.error) return [before.error];
  if (before.lines.length > 0) {
    return [
      `${genDir}/ 在重新生成之前就与 HEAD 不一致（手改过生成文件、或有未提交 / 未跟踪的文件），` +
        `为保留现场未重新生成：\n${before.lines.join('\n')}`,
    ];
  }

  fs.rmSync(dirPath, { recursive: true, force: true });
  const gen = spawnSync(command[0], command.slice(1), { cwd: repoRoot, encoding: 'utf8' });
  if (gen.error || gen.status !== 0) {
    const reason = gen.error
      ? gen.error.message
      : `退出码 ${gen.status}\n${(gen.stderr || '').trim()}`;
    return [`生成命令失败（${command.join(' ')}）：${reason}`];
  }

  const after = porcelain(repoRoot, genDir);
  if (after.error) return [after.error];
  if (after.lines.length > 0) {
    return [
      `${genDir}/ 与重新生成的结果不一致，请重新生成并提交（或回退手改）：\n${after.lines.join('\n')}`,
    ];
  }
  return [];
}

function parseArgs(argv) {
  const opts = { repoRoot: process.cwd(), genDir: null, command: [] };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--') {
      opts.command = argv.slice(i + 1);
      break;
    } else if (a === '--repo-root') {
      opts.repoRoot = argv[++i];
    } else if (a === '--dir') {
      opts.genDir = argv[++i];
    } else {
      return null;
    }
  }
  if (!opts.repoRoot || !opts.genDir || opts.command.length === 0) return null;
  return opts;
}

// 与 check-repo-guards.mjs 的 isDirectRun() 同写法：Windows 文件系统不区分大小写，
// argv[1] 与 import.meta.url 只有大小写不同时必须仍视为直接运行，否则脚本会静默退出 0 而什么都没检查。
export function isDirectRun(argv1 = process.argv[1], metaUrl = import.meta.url, platform = process.platform) {
  if (!argv1) return false;
  const a = path.resolve(argv1);
  const b = path.resolve(fileURLToPath(metaUrl));
  return platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
}

if (isDirectRun()) {
  const opts = parseArgs(process.argv.slice(2));
  if (!opts) {
    console.error(
      '用法：node scripts/check-generated.mjs [--repo-root <dir>] --dir <生成目录> -- <生成命令...>'
    );
    process.exit(2);
  }
  const errors = checkGenerated(opts);
  if (errors.length > 0) {
    for (const e of errors) console.error(`check-generated: ${e}`);
    process.exit(1);
  }
  console.log(`check-generated: ${opts.genDir}/ 与重新生成的结果一致`);
}
