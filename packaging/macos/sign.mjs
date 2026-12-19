/**
 * macOS 代码签名与公证钩子（Issue #87 P8.3a-2）。仓库不保管任何苹果证书与凭证；发布环境用环境变量启用：
 *
 *   DUOHELM_MACOS_SIGN_IDENTITY   codesign 的签名身份（"Developer ID Application: …" 或证书 SHA-1）。设置即签名。
 *   DUOHELM_MACOS_NOTARY_PROFILE  notarytool 的钥匙串配置名（事先用 `xcrun notarytool store-credentials` 创建）。设置即公证并 staple；
 *                                 必须同时设置签名身份（未签名的包无法公证）。凭证不经命令行参数传递，不会出现在进程列表里。
 *   DUOHELM_MACOS_KEYCHAIN        可选：指定钥匙串文件（CI 里的临时钥匙串），同时用于 codesign 与 notarytool。
 *
 * 三个变量都不设置：产出未签名产物（只打印提示），CI 无证书时用来产出验包结果。任何一个“已设置但为空 / 含控制字符 /
 * 组合不合法”都直接失败（Fail-Closed）：要求签名却悄悄产出未签名的发布物比构建失败更糟。
 *
 * 顺序固定：.app 内全部 Mach-O 由内向外各签一次 → 签 .app → 验签 → （公证 .app 的 zip → staple .app）→ 封 DMG → 签 DMG → （公证 DMG → staple DMG）。
 * 全部签名都启用 hardened runtime、安全时间戳与 entitlements.plist（模板里写明了每一项的理由）。
 * 本文件所有外部命令经注入的 run 执行，离线测试用假执行器验证顺序与门控；真实签名与公证没有在本仓库实跑过（无凭证，披露 Not run）。
 */
import fs from 'node:fs';
import path from 'node:path';

import { findMachO } from './app.mjs';

const CONTROL = /[\u0000-\u001f\u007f]/;

function readVar(env, name) {
  if (!Object.hasOwn(env, name) || env[name] === undefined) return undefined;
  const v = env[name];
  if (v.trim() === '') throw new Error(`${name} 已设置但为空`);
  if (v !== v.trim() || CONTROL.test(v)) throw new Error(`${name} 含首尾空白或控制字符`);
  if (v.length > 256) throw new Error(`${name} 过长`);
  return v;
}

/** 解析签名 / 公证配置；全部未设置返回 null（未签名构建）。 */
export function resolveMacSigning(env = process.env) {
  const identity = readVar(env, 'DUOHELM_MACOS_SIGN_IDENTITY');
  const profile = readVar(env, 'DUOHELM_MACOS_NOTARY_PROFILE');
  const keychain = readVar(env, 'DUOHELM_MACOS_KEYCHAIN');
  if (identity === undefined && profile === undefined && keychain === undefined) return null;
  if (identity === undefined) throw new Error('设置了 DUOHELM_MACOS_NOTARY_PROFILE / DUOHELM_MACOS_KEYCHAIN 却没有设置 DUOHELM_MACOS_SIGN_IDENTITY：未签名的包无法公证');
  // "-" 是 ad-hoc 签名：不能公证、Gatekeeper 不认，发布构建不接受。
  if (identity === '-') throw new Error('DUOHELM_MACOS_SIGN_IDENTITY 不接受 ad-hoc 签名（-）');
  if (keychain !== undefined && !path.isAbsolute(keychain)) throw new Error(`DUOHELM_MACOS_KEYCHAIN 必须是绝对路径: ${keychain}`);
  return { identity, profile: profile ?? null, keychain: keychain ?? null };
}

/** codesign 的参数：hardened runtime + 安全时间戳 + entitlements（--force 以便重签 python-build-standalone 自带的 ad-hoc 签名）。 */
export function codesignArgs(cfg, target, entitlements) {
  const args = ['--force', '--sign', cfg.identity, '--timestamp', '--options', 'runtime'];
  if (cfg.keychain) args.push('--keychain', cfg.keychain);
  if (entitlements) args.push('--entitlements', entitlements);
  args.push(target);
  return args;
}

function must(run, cmd, args, what) {
  const res = run(cmd, args, {});
  if (res.status !== 0) throw new Error(`${what} 失败（退出码 ${res.status}）：${String(res.stderr || res.stdout || '').slice(-2000)}`);
  return res;
}

/** .app 里必须被签名的主二进制（相对 .app 的路径）：外壳、随附的 duohelm 与 uv。 */
export const REQUIRED_SIGNED = Object.freeze(['Contents/MacOS/duohelm-desktop', 'Contents/MacOS/duohelm', 'Contents/MacOS/uv']);

/** 由内向外签名整个 .app 并验签。返回签过的文件个数（不含 .app 本身）。 */
export function signApp({ app, cfg, entitlements, run, log = () => {} }) {
  const files = findMachO(app);
  for (const need of REQUIRED_SIGNED) {
    if (!files.includes(path.join(app, ...need.split('/')))) throw new Error(`.app 里没有找到应签名的 Mach-O ${need}（文件缺失或不是 Mach-O）`);
  }
  log(`签名 ${files.length} 个 Mach-O 文件`);
  for (const f of files) must(run, 'codesign', codesignArgs(cfg, f, entitlements), `codesign ${f}`);
  must(run, 'codesign', codesignArgs(cfg, app, entitlements), `codesign ${app}`);
  must(run, 'codesign', ['--verify', '--deep', '--strict', '--verbose=2', app], `codesign --verify ${app}`);
  return files.length;
}

/** 签名 DMG 本身（DMG 里没有可签的内部代码，只签容器）。 */
export function signDmg({ dmg, cfg, run }) {
  must(run, 'codesign', codesignArgs(cfg, dmg, null), `codesign ${dmg}`);
  must(run, 'codesign', ['--verify', '--strict', '--verbose=2', dmg], `codesign --verify ${dmg}`);
}

/** notarytool 的输出里取出 JSON（它可能在 JSON 前后打印进度行）。 */
export function parseNotaryResult(stdout) {
  const m = /\{[\s\S]*\}/.exec(String(stdout));
  if (!m) throw new Error(`无法解析 notarytool 的输出: ${String(stdout).slice(-500)}`);
  try {
    return JSON.parse(m[0]);
  } catch (e) {
    throw new Error(`无法解析 notarytool 的 JSON 输出: ${e.message}`);
  }
}

/**
 * 公证并 staple。target 必须是 .zip 或 .dmg（notarytool 不接受 .app 目录），stapleTarget 是被 staple 的对象（.app 或 .dmg）。
 * 只有 status 严格等于 Accepted 才算通过（--wait 在 Invalid 时的退出码不可依赖）。cfg.profile 为空时跳过并返回 false。
 */
export function notarize({ target, stapleTarget, cfg, run, log = () => {} }) {
  if (!cfg.profile) {
    log(`未设置 DUOHELM_MACOS_NOTARY_PROFILE：跳过公证 ${stapleTarget}`);
    return false;
  }
  const args = ['notarytool', 'submit', target, '--keychain-profile', cfg.profile];
  if (cfg.keychain) args.push('--keychain', cfg.keychain);
  args.push('--wait', '--output-format', 'json');
  const res = run('xcrun', args, {});
  if (res.status !== 0) throw new Error(`notarytool submit 失败（退出码 ${res.status}）：${String(res.stderr || res.stdout || '').slice(-2000)}`);
  const out = parseNotaryResult(res.stdout);
  if (out.status !== 'Accepted') {
    throw new Error(`公证未通过（status=${JSON.stringify(out.status)}，提交 ID ${JSON.stringify(out.id)}）：用 xcrun notarytool log <ID> 查看原因`);
  }
  must(run, 'xcrun', ['stapler', 'staple', stapleTarget], `stapler staple ${stapleTarget}`);
  must(run, 'xcrun', ['stapler', 'validate', stapleTarget], `stapler validate ${stapleTarget}`);
  return true;
}

/** 为公证准备 .app 的 zip（notarytool 不接受目录）；返回 zip 路径。 */
export function zipForNotary({ app, zip, run }) {
  if (fs.existsSync(zip)) throw new Error(`公证用 zip 已存在: ${zip}`);
  must(run, 'ditto', ['-c', '-k', '--keepParent', app, zip], `ditto 打包 ${app}`);
  return zip;
}
