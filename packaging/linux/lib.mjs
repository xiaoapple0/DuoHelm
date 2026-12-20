/**
 * Linux 打包（deb / AppImage）的共用纯函数（Issue #87 P8.3a-2）：安装目录、systemd 单元、.desktop 条目、图标与权限归一化。
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const HERE = path.dirname(fileURLToPath(import.meta.url));

/** deb 的安装目录（Debian 政策里 /usr/lib/<包名> 放架构相关的私有文件；internal/update 的 DetectChannel 也把 /usr/lib/ 视为 dpkg 管理区）。 */
export const LIB_DIR = '/usr/lib/duohelm';

/** 进入 systemd 单元与 .desktop 的路径只接受这些字符：绝对路径、不含空白、引号、% 与反斜杠（它们在单元与 Exec= 里都有特殊含义）。 */
const SAFE_DIR = /^\/[A-Za-z0-9._+/-]+$/;

export function assertSafeDir(dir) {
  if (typeof dir !== 'string' || !SAFE_DIR.test(dir) || dir.includes('//') || dir.split('/').includes('..') || dir.endsWith('/')) {
    throw new Error(`安装目录不合法（需要绝对路径，只含字母数字与 ._+-/，不含空白、% 与 ..）: ${JSON.stringify(dir)}`);
  }
  return dir;
}

/** 把 duohelm.service 模板里的 @LIBDIR@ 替换成安装目录；模板里残留任何 @…@ 占位符都视为错误。 */
export function renderUnit(libDir = LIB_DIR, template = fs.readFileSync(path.join(HERE, 'duohelm.service'), 'utf8')) {
  assertSafeDir(libDir);
  const out = template.replaceAll('@LIBDIR@', () => libDir);
  const left = /@[A-Z_]+@/.exec(out);
  if (left) throw new Error(`单元模板里有未替换的占位符 ${left[0]}`);
  if (!/^ExecStart=/m.test(out)) throw new Error('单元模板里没有 ExecStart=');
  return out;
}

/** 桌面版的 .desktop 条目。exec 是 Exec= 的完整命令（deb：外壳的绝对路径 + 参数；AppImage：AppRun）。 */
export function renderDesktopEntry({ exec, icon = 'duohelm-desktop' }) {
  if (/[\r\n]/.test(exec) || /[\r\n]/.test(icon)) throw new Error('.desktop 条目的字段不得含换行');
  return [
    '[Desktop Entry]',
    'Type=Application',
    'Name=DuoHelm',
    'Comment=DuoHelm 桌面客户端',
    `Exec=${exec}`,
    `Icon=${icon}`,
    'Categories=Utility;',
    'Terminal=false',
    '',
  ].join('\n');
}

/** deb 里 .desktop 的 Exec：外壳 + 与 macOS launcher 同口径的参数（首次启动在用户数据目录离线准备插件环境）。 */
export function debDesktopExec(libDir = LIB_DIR) {
  assertSafeDir(libDir);
  return [
    `${libDir}/duohelm-desktop`,
    `--plugins-dir ${libDir}/plugins`,
    '--daemon-arg=--auto-setup-venv',
    '--daemon-arg=--offline-venv',
    `--daemon-arg=--wheel-dir=${libDir}/wheels`,
    `--daemon-arg=--python-dir=${libDir}/python`,
  ].join(' ');
}

/** 图标：沿用探针 P7c 的占位 PNG（项目目前没有正式图标）。 */
export function iconPng() {
  return Buffer.from(fs.readFileSync(path.join(HERE, 'icon.png.b64'), 'utf8').trim(), 'base64');
}

/**
 * 归一化目录树的权限：目录 0755，文件有任一可执行位的 0755、其余 0644（dpkg-deb 与 squashfs 都按磁盘权限打包，
 * 调用者的 umask 不能漏进产物）。符号链接不处理。
 */
export function normalizeModes(root) {
  const walk = (dir) => {
    fs.chmodSync(dir, 0o755);
    for (const name of fs.readdirSync(dir)) {
      const p = path.join(dir, name);
      const st = fs.lstatSync(p);
      if (st.isSymbolicLink()) continue;
      if (st.isDirectory()) walk(p);
      else if (st.isFile()) fs.chmodSync(p, st.mode & 0o111 ? 0o755 : 0o644);
    }
  };
  walk(root);
}

/** 目录树里全部普通文件的相对路径（正斜杠，排序）。 */
export function listFiles(root) {
  const out = [];
  const walk = (dir, rel) => {
    for (const name of fs.readdirSync(dir).sort()) {
      const p = path.join(dir, name);
      const r = rel ? `${rel}/${name}` : name;
      const st = fs.lstatSync(p);
      if (st.isDirectory()) walk(p, r);
      else if (st.isFile()) out.push(r);
    }
  };
  walk(root, '');
  return out;
}
