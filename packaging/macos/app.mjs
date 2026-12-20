/**
 * macOS .app 的纯函数辅助（Issue #87 P8.3a-2）：Info.plist 渲染与 Mach-O 文件扫描。
 * 不依赖 macOS 工具，所以三平台的离线测试都能跑。
 */
import fs from 'node:fs';
import path from 'node:path';

import { validateVersion } from '../lib/validate.mjs';
import { MACOS_MIN_VERSION } from '../lib/stage.mjs';

/** 与桌面外壳的 Wails UniqueID（desktop/cmd/duohelm-desktop/config.go）同一个标识。 */
export const BUNDLE_ID = 'cn.duohelm.desktop';
export const APP_NAME = 'DuoHelm';
/**
 * CFBundleExecutable：launcher.sh（补齐参数后 exec duohelm-desktop）。
 * 不能叫 DuoHelm：APFS / HFS+ 默认大小写不敏感，Contents/MacOS/DuoHelm 会与随附的 duohelm 是同一个文件，后写入的覆盖先写入的。
 */
export const APP_EXECUTABLE = 'DuoHelmLauncher';

function xmlEscape(s) {
  return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
}

/**
 * 渲染 Info.plist。CFBundleVersion / CFBundleShortVersionString 只允许点分数字（苹果的校验口径），所以取 SemVer 的 X.Y.Z；
 * 完整版本（含预发布号）放在自定义键 DuoHelmFullVersion。
 */
export function renderInfoPlist(version) {
  validateVersion(version);
  const core = version.split('-')[0];
  const rows = [
    ['CFBundleName', APP_NAME],
    ['CFBundleDisplayName', APP_NAME],
    ['CFBundleIdentifier', BUNDLE_ID],
    ['CFBundleExecutable', APP_EXECUTABLE],
    ['CFBundlePackageType', 'APPL'],
    ['CFBundleVersion', core],
    ['CFBundleShortVersionString', core],
    ['DuoHelmFullVersion', version],
    ['LSMinimumSystemVersion', MACOS_MIN_VERSION],
    ['LSApplicationCategoryType', 'public.app-category.utilities'],
  ];
  return [
    '<?xml version="1.0" encoding="UTF-8"?>',
    '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">',
    '<plist version="1.0">',
    '<dict>',
    ...rows.map(([k, v]) => `  <key>${xmlEscape(k)}</key><string>${xmlEscape(v)}</string>`),
    '  <key>NSHighResolutionCapable</key><true/>',
    '</dict>',
    '</plist>',
    '',
  ].join('\n');
}

/**
 * 判断文件头是否是 Mach-O（含 fat / universal）。0xCAFEBABE 也是 Java class 文件的魔数：fat 头第二个 32 位是架构个数（很小），
 * class 文件那里是 minor/major 版本号（major ≥ 45），以此区分。
 */
export function isMachOHeader(buf) {
  if (buf.length < 8) return false;
  const magic = buf.readUInt32BE(0);
  if ([0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe].includes(magic)) return true;
  if (magic === 0xcafebabe || magic === 0xcafebabf) {
    const n = buf.readUInt32BE(4);
    return n >= 1 && n <= 30;
  }
  return false;
}

/**
 * 递归找出 root 下的全部 Mach-O 普通文件（含 python-build-standalone 的 .so / .dylib 与解释器），按“最深路径在前”排序。
 * 公证要求包内每个 Mach-O 都签名，且签名顺序必须由内向外。符号链接一律报错（暂存阶段已解引用，出现说明布局被破坏）。
 */
export function findMachO(root) {
  const found = [];
  const walk = (dir) => {
    for (const name of fs.readdirSync(dir)) {
      const p = path.join(dir, name);
      const st = fs.lstatSync(p);
      if (st.isSymbolicLink()) throw new Error(`.app 里不应有符号链接: ${p}`);
      if (st.isDirectory()) walk(p);
      else if (st.isFile() && st.size >= 8) {
        const fd = fs.openSync(p, 'r');
        try {
          const head = Buffer.alloc(8);
          fs.readSync(fd, head, 0, 8, 0);
          if (isMachOHeader(head)) found.push(p);
        } finally {
          fs.closeSync(fd);
        }
      }
    }
  };
  walk(root);
  const depth = (p) => path.relative(root, p).split(path.sep).length;
  return found.sort((a, b) => depth(b) - depth(a) || (a < b ? -1 : a > b ? 1 : 0));
}
