/**
 * CLI 入口判断：本文件是否被 `node <file>` 直接执行（而不是被 import）。
 *
 * Windows 文件系统不区分大小写，argv[1] 与 import.meta.url 只有盘符或目录大小写不同时必须仍视为直接运行，
 * 否则机械校验会静默退出 0、什么都没检查（Fail-Open）。与 scripts/check-repo-guards.mjs 的 isDirectRun() 同口径。
 */
import path from 'node:path';
import { fileURLToPath } from 'node:url';

/**
 * @param {string} metaUrl 调用方的 import.meta.url
 * @param {string|undefined} [argv1] 默认 process.argv[1]
 * @param {string} [platform] 默认 process.platform
 */
export function isDirectRun(metaUrl, argv1 = process.argv[1], platform = process.platform) {
  if (!argv1) return false;
  const a = path.resolve(argv1);
  const b = path.resolve(fileURLToPath(metaUrl));
  return platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
}
