/**
 * 由暂存目录构建 AppImage（Issue #87 P8.3a-2）。经 packaging/build.mjs --format appimage 调用，不单独使用。
 *
 * AppDir 布局：AppRun、duohelm-desktop.desktop、duohelm-desktop.png、usr/lib/duohelm/（暂存树 + .duohelm-bundle-version）。
 * 不捆绑 WebKitGTK / GTK（依赖系统的 4.1 版本）：WebKitGTK 的辅助进程路径在编译期写死，社区的捆绑做法体积与维护成本都高（探针 P7c 的结论）。
 * 常驻内核不从挂载点运行：见 packaging/linux/AppRun 的说明。仅 x86_64（appimagetool 与探针实测的范围）。
 */
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

import { copyTree } from '../lib/pyplugin.mjs';
import { assertNoForbidden } from '../lib/validate.mjs';
import { HERE, iconPng, listFiles, normalizeModes, renderDesktopEntry } from './lib.mjs';

/** 固定版本与摘要（与探针 P7c 实测的 appimagetool 1.9.1 同一个，摘要来自发布页）。构建时仍会从 GitHub 下载 AppImage 运行时，需要联网。 */
export const APPIMAGETOOL = Object.freeze({
  url: 'https://github.com/AppImage/appimagetool/releases/download/1.9.1/appimagetool-x86_64.AppImage',
  sha256: 'ed4ce84f0d9caff66f50bcca6ff6f35aae54ce8135408b3fa33abfc3cb384eb0',
});

/** 取得 appimagetool：用户给了路径就用它（必须是普通文件），否则下载固定版本并校验 SHA-256，摘要不符删除并失败。 */
export function ensureAppImageTool({ explicit, dir, run, tool = APPIMAGETOOL, log = () => {} }) {
  if (explicit !== undefined) {
    if (!fs.existsSync(explicit) || !fs.statSync(explicit).isFile()) throw new Error(`--appimagetool 不是普通文件: ${explicit}`);
    return explicit;
  }
  fs.mkdirSync(dir, { recursive: true });
  const dest = path.join(dir, 'appimagetool');
  log(`下载 appimagetool（固定版本，校验 SHA-256）`);
  const res = run('curl', ['-fsSL', '--retry', '3', '-o', dest, tool.url], {});
  if (res.status !== 0) throw new Error(`下载 appimagetool 失败（退出码 ${res.status}）：${String(res.stderr).slice(-500)}`);
  const got = crypto.createHash('sha256').update(fs.readFileSync(dest)).digest('hex');
  if (got !== tool.sha256) {
    fs.rmSync(dest, { force: true });
    throw new Error(`appimagetool 的 SHA-256 不符：期望 ${tool.sha256}，得到 ${got}`);
  }
  fs.chmodSync(dest, 0o755);
  return dest;
}

/** 在 appDir 里铺好 AppDir。 */
export function layoutAppDir({ req, stageDir, appDir }) {
  const lib = path.join(appDir, 'usr', 'lib', 'duohelm');
  copyTree(stageDir, lib);
  fs.writeFileSync(path.join(lib, '.duohelm-bundle-version'), `${req.version}\n`);
  fs.copyFileSync(path.join(HERE, 'AppRun'), path.join(appDir, 'AppRun'));
  fs.chmodSync(path.join(appDir, 'AppRun'), 0o755);
  fs.writeFileSync(path.join(appDir, 'duohelm-desktop.desktop'), renderDesktopEntry({ exec: 'AppRun' }));
  fs.writeFileSync(path.join(appDir, 'duohelm-desktop.png'), iconPng());
}

/**
 * @param {{req:object, stageDir:string, outDir:string, workDir:string, run:Function, appimagetool?:string, log?:Function, hostPlatform?:string}} o
 */
export function buildAppImage(o) {
  const { req, stageDir, outDir, workDir, run } = o;
  const log = o.log ?? (() => {});
  if (req.format !== 'appimage') throw new Error('buildAppImage 只用于 appimage 格式');
  if ((o.hostPlatform ?? process.platform) !== 'linux') throw new Error('AppImage 只能在 Linux 上构建');
  const outFile = path.join(outDir, req.artifactName);
  if (fs.existsSync(outFile)) throw new Error(`输出文件已存在，拒绝覆盖: ${outFile}`);
  const tool = ensureAppImageTool({ explicit: o.appimagetool, dir: path.join(workDir, 'tools'), run, log });
  const appDir = path.join(workDir, 'DuoHelm.AppDir');
  fs.rmSync(appDir, { recursive: true, force: true });
  fs.mkdirSync(appDir, { recursive: true });
  layoutAppDir({ req, stageDir, appDir });
  assertNoForbidden(listFiles(appDir));
  normalizeModes(appDir);
  // 容器与 CI 里没有 FUSE：用 --appimage-extract-and-run 运行 appimagetool 自己。
  const res = run(tool, ['--appimage-extract-and-run', appDir, outFile], { env: { ...process.env, ARCH: 'x86_64' } });
  if (res.status !== 0) throw new Error(`appimagetool 失败（退出码 ${res.status}）：${String(res.stderr || res.stdout || '').slice(-2000)}`);
  if (!fs.existsSync(outFile)) throw new Error(`appimagetool 报告成功但没有产出 ${outFile}`);
  return outFile;
}
