/**
 * 由暂存目录构建 Debian 包（Issue #87 P8.3a-2）。经 packaging/build.mjs --format deb 调用，不单独使用。
 *
 * 两个包（同一份暂存布局，目录都是 /usr/lib/duohelm，所以互相 Conflicts / Replaces）：
 *   duohelm          无桌面服务端版（product=cli）：duohelm + uv + 插件 + 内置 Python + systemd --user 单元模板
 *   duohelm-desktop  桌面版（product=desktop）：在上面基础上加 duohelm-desktop、.desktop 条目与图标
 *
 * 布局：
 *   /usr/lib/duohelm/…                       暂存树原样（root 所有、只读；插件环境由各用户在数据目录离线准备）；渠道标记是 deb，更新器只提示不替换
 *   /usr/bin/duohelm、/usr/bin/duohelm-desktop  指向上面的符号链接（Go 的 os.Executable 在 Linux 上返回解析后的真实路径，uv 因此仍与 duohelm 同目录）
 *   /usr/share/doc/<包>/copyright            LICENSE
 *   /usr/lib/systemd/user/duohelm.service    仅服务端版
 *   /usr/share/applications、/usr/share/icons 仅桌面版
 *
 * 在 Ubuntu 22.04 基线容器里构建（packaging/linux/baseline-build.sh）：glibc 取目标发行版里最老的 2.35，产物才能在 Ubuntu 24.04 与 Debian 12 上运行。
 */
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

import { copyTree } from '../lib/pyplugin.mjs';
import { assertNoForbidden, debVersion } from '../lib/validate.mjs';
import { LIB_DIR, debDesktopExec, iconPng, listFiles, normalizeModes, renderDesktopEntry, renderUnit } from './lib.mjs';

const MAINTAINER = 'DuoHelm Project <noreply@example.invalid>';

/**
 * Depends。桌面版：WebKitGTK 4.1、GTK3（24.04 起包名带 t64 后缀，所以用 | 备选）、AppIndicator（托盘），glibc 取构建基线 2.35。
 * 服务端版：Go 二进制是静态的，只有内置 python-build-standalone（gnu 变体，glibc 基线 2.17）需要 libc6。
 */
export function debDepends(product) {
  if (product === 'desktop') return 'libwebkit2gtk-4.1-0, libgtk-3-0 | libgtk-3-0t64, libayatana-appindicator3-1, libc6 (>= 2.35)';
  if (product === 'cli') return 'libc6 (>= 2.17)';
  throw new Error(`没有 ${product} 的 deb Depends`);
}

/** DEBIAN/control。 */
export function renderControl({ req, installedSizeKb }) {
  if (req.format !== 'deb') throw new Error('renderControl 只用于 deb 格式');
  if (!Number.isInteger(installedSizeKb) || installedSizeKb < 1) throw new Error(`Installed-Size 不合法: ${installedSizeKb}`);
  const other = req.product === 'cli' ? 'duohelm-desktop' : 'duohelm';
  const summary = req.product === 'cli' ? 'DuoHelm 内核（无桌面服务端版）' : 'DuoHelm 桌面客户端';
  const long = req.product === 'cli'
    ? ['内核、命令行与 TUI，内置 uv、Python 与插件，插件环境离线准备。', '附带 systemd --user 单元（systemctl --user enable --now duohelm）。']
    : ['桌面外壳、内核、命令行，内置 uv、Python 与插件，插件环境离线准备。'];
  return [
    `Package: ${req.debPackage}`,
    `Version: ${debVersion(req.version)}`,
    'Section: utils',
    'Priority: optional',
    `Architecture: ${req.goarch}`,
    `Maintainer: ${MAINTAINER}`,
    `Installed-Size: ${installedSizeKb}`,
    `Depends: ${debDepends(req.product)}`,
    `Conflicts: ${other}`,
    `Replaces: ${other}`,
    'Homepage: https://github.com/xiaoapple0/duohelm',
    `Description: ${summary}`,
    ...long.map((l) => ` ${l}`),
    '',
  ].join('\n');
}

/**
 * 卸载后清理：dpkg 只删它自己登记的文件，以 root 运行内核或插件时 Python 会在 /usr/lib/duohelm 下写 __pycache__，
 * 它们让目录删不掉。这里只删这些缓存目录，再删空目录（-empty 保证不碰任何非空目录），不对安装目录做递归删除。
 * 升级（$1 = upgrade）时不清理：新版本已解包到同一目录。
 */
export const POSTRM = `#!/bin/sh
set -e
case "$1" in
  remove | purge)
    if [ -d ${LIB_DIR} ]; then
      find ${LIB_DIR} -type d -name __pycache__ -prune -exec rm -rf {} + 2> /dev/null || true
      find ${LIB_DIR} -depth -type d -empty -delete 2> /dev/null || true
    fi
    ;;
esac
exit 0
`;

/** md5sums：全部普通文件（dpkg -V 据此校验安装后的文件）。 */
export function renderMd5sums(rootDir) {
  return listFiles(rootDir)
    .filter((f) => !f.startsWith('DEBIAN/'))
    .map((f) => `${crypto.createHash('md5').update(fs.readFileSync(path.join(rootDir, f))).digest('hex')}  ${f}`)
    .join('\n') + '\n';
}

/**
 * 在 rootDir 下铺好 deb 的文件树（不含 DEBIAN/）。symlink 可注入（测试里不依赖宿主的符号链接权限）。
 */
export function layoutDebTree({ req, stageDir, rootDir, symlink = fs.symlinkSync }) {
  const lib = path.join(rootDir, ...LIB_DIR.split('/').filter(Boolean));
  copyTree(stageDir, lib);
  // LICENSE 按 Debian 习惯放 /usr/share/doc/<包>/copyright，不在安装目录里重复。
  const doc = path.join(rootDir, 'usr', 'share', 'doc', req.debPackage);
  fs.mkdirSync(doc, { recursive: true });
  fs.renameSync(path.join(lib, 'LICENSE'), path.join(doc, 'copyright'));
  fs.mkdirSync(path.join(rootDir, 'usr', 'bin'), { recursive: true });
  for (const exe of req.binaries) symlink(`${LIB_DIR}/${exe}`, path.join(rootDir, 'usr', 'bin', exe));
  if (req.product === 'cli') {
    const unitDir = path.join(rootDir, 'usr', 'lib', 'systemd', 'user');
    fs.mkdirSync(unitDir, { recursive: true });
    fs.writeFileSync(path.join(unitDir, 'duohelm.service'), renderUnit(LIB_DIR));
  } else {
    const apps = path.join(rootDir, 'usr', 'share', 'applications');
    const icons = path.join(rootDir, 'usr', 'share', 'icons', 'hicolor', '64x64', 'apps');
    fs.mkdirSync(apps, { recursive: true });
    fs.mkdirSync(icons, { recursive: true });
    fs.writeFileSync(path.join(apps, 'duohelm-desktop.desktop'), renderDesktopEntry({ exec: debDesktopExec(LIB_DIR) }));
    fs.writeFileSync(path.join(icons, 'duohelm-desktop.png'), iconPng());
  }
}

/**
 * @param {{req:object, stageDir:string, outDir:string, workDir:string, run:Function, log?:Function, hostPlatform?:string, symlink?:Function}} o
 */
export function buildDeb(o) {
  const { req, stageDir, outDir, workDir, run, symlink } = o;
  const log = o.log ?? (() => {});
  if (req.format !== 'deb') throw new Error('buildDeb 只用于 deb 格式');
  if ((o.hostPlatform ?? process.platform) !== 'linux') throw new Error('deb 只能在 Linux 上构建（需要 dpkg-deb 与符号链接）');
  const outFile = path.join(outDir, req.artifactName);
  if (fs.existsSync(outFile)) throw new Error(`输出文件已存在，拒绝覆盖: ${outFile}`);
  const rootDir = path.join(workDir, 'deb-root');
  fs.rmSync(rootDir, { recursive: true, force: true });
  fs.mkdirSync(rootDir, { recursive: true });
  layoutDebTree({ req, stageDir, rootDir, ...(symlink ? { symlink } : {}) });
  assertNoForbidden(listFiles(rootDir));

  const debian = path.join(rootDir, 'DEBIAN');
  fs.mkdirSync(debian);
  fs.writeFileSync(path.join(debian, 'md5sums'), renderMd5sums(rootDir));
  fs.writeFileSync(path.join(debian, 'postrm'), POSTRM);
  fs.chmodSync(path.join(debian, 'postrm'), 0o755);
  const bytes = listFiles(rootDir).reduce((n, f) => n + fs.statSync(path.join(rootDir, f)).size, 0);
  fs.writeFileSync(path.join(debian, 'control'), renderControl({ req, installedSizeKb: Math.max(1, Math.ceil(bytes / 1024)) }));
  normalizeModes(rootDir);

  log(`dpkg-deb 构建 ${req.artifactName}`);
  // xz：Ubuntu 22.04 与 Debian 12 的 dpkg 都能读；不依赖构建机 dpkg 的默认压缩算法（新版默认 zstd，老 apt 读不了）。
  const res = run('dpkg-deb', ['--root-owner-group', '-Zxz', '--build', rootDir, outFile], {});
  if (res.status !== 0) throw new Error(`dpkg-deb 失败（退出码 ${res.status}）：${String(res.stderr || res.stdout || '').slice(-2000)}`);
  if (!fs.existsSync(outFile)) throw new Error(`dpkg-deb 报告成功但没有产出 ${outFile}`);
  return outFile;
}
