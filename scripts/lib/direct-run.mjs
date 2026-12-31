/**
 * CLI 入口判断：本文件是否被 `node <file>` 直接执行（而不是被 import）。scripts/ 与 packaging/ 只此一份实现。
 *
 * 判断错成 false 时脚本主流程整段跳过、静默退出 0，机械校验什么都没检查（Fail-Open）。两种会让 argv[1] 与
 * import.meta.url 不同的场景必须仍视为直接运行：
 * - 大小写：Windows 文件系统不区分大小写，两者的盘符或目录大小写可能不同；
 * - 链接：Node 默认把 ESM 主模块解析为真实路径，argv[1] 却保留经目录联接 / 符号链接的调用路径。
 *   两侧都要解析，只解一侧会在 --preserve-symlinks-main 下出错。
 *
 * 位置约束：nightly-audit.yml 只把 scripts/ 复制出去运行，所以 scripts/ 下的非测试脚本不得 import scripts/ 之外的文件。
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

/** 解析链接后的绝对路径。路径不存在时按字面路径比较；其他错误是“未知”，抛出而不是当作“不是直接运行”。 */
function canonical(p, realpath) {
  const abs = path.resolve(p);
  try {
    return realpath(abs);
  } catch (err) {
    if (err.code === 'ENOENT' || err.code === 'ENOTDIR') return abs;
    throw err;
  }
}

/**
 * @param {string} metaUrl 调用方的 import.meta.url
 * @param {string|undefined} [argv1] 默认 process.argv[1]
 * @param {string} [platform] 默认 process.platform
 * @param {(p: string) => string} [realpath] 只供测试替换；默认用与 Node 加载器口径一致的 JS 版（不用 .native）
 */
export function isDirectRun(metaUrl, argv1 = process.argv[1], platform = process.platform, realpath = fs.realpathSync) {
  if (!argv1) return false;
  const a = canonical(argv1, realpath);
  const b = canonical(fileURLToPath(metaUrl), realpath);
  return platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
}
