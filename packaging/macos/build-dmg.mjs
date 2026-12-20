/**
 * 由暂存目录构建 macOS DMG（Issue #87 P8.3a-2）。经 packaging/build.mjs --format dmg 调用，不单独使用。
 * 步骤：Info.plist → assemble-app.sh → [签名 .app → 公证 .app 的 zip 并 staple] → make-dmg.sh → [签名 DMG → 公证 DMG 并 staple]。
 * 方括号里的步骤由环境变量启用（见 sign.mjs）；没有证书时产出未签名的 DMG。DMG 只能在 macOS 上构建（hdiutil / ditto / codesign）。
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { APP_NAME, renderInfoPlist } from './app.mjs';
import { notarize, resolveMacSigning, signApp, signDmg, zipForNotary } from './sign.mjs';

const HERE = path.dirname(fileURLToPath(import.meta.url));

/**
 * @param {{req:object, stageDir:string, outDir:string, workDir:string, run:Function, env?:object, log?:Function, hostPlatform?:string}} o
 */
export function buildDmg(o) {
  const { req, stageDir, outDir, workDir, run } = o;
  const log = o.log ?? (() => {});
  const env = o.env ?? process.env;
  if (req.format !== 'dmg') throw new Error('buildDmg 只用于 dmg 格式');
  if ((o.hostPlatform ?? process.platform) !== 'darwin') throw new Error('DMG 只能在 macOS 上构建（需要 hdiutil、ditto 与 codesign）');
  const cfg = resolveMacSigning(env);
  const dmg = path.join(outDir, req.artifactName);
  if (fs.existsSync(dmg)) throw new Error(`输出文件已存在，拒绝覆盖: ${dmg}`);

  fs.mkdirSync(workDir, { recursive: true });
  const appDir = path.join(workDir, `${APP_NAME}.app`);
  const plist = path.join(workDir, 'Info.plist');
  fs.writeFileSync(plist, renderInfoPlist(req.version));
  must(run, '/bin/bash', [path.join(HERE, 'assemble-app.sh'), stageDir, appDir, plist, path.join(HERE, 'launcher.sh')], '组装 .app');

  const entitlements = path.join(HERE, 'entitlements.plist');
  if (cfg) {
    signApp({ app: appDir, cfg, entitlements, run, log });
    if (cfg.profile) {
      const zip = zipForNotary({ app: appDir, zip: path.join(workDir, `${APP_NAME}-notary.zip`), run });
      try {
        notarize({ target: zip, stapleTarget: appDir, cfg, run, log });
      } finally {
        fs.rmSync(zip, { force: true });
      }
    }
  } else {
    log('未设置 DUOHELM_MACOS_SIGN_IDENTITY：.app 与 DMG 都未签名、未公证（Gatekeeper 首次打开会拦截）');
  }

  must(run, '/bin/bash', [path.join(HERE, 'make-dmg.sh'), appDir, dmg, `${APP_NAME} ${req.version}`], '封装 DMG');
  if (!fs.existsSync(dmg)) throw new Error(`make-dmg.sh 报告成功但没有产出 ${dmg}`);
  if (cfg) {
    signDmg({ dmg, cfg, run });
    notarize({ target: dmg, stapleTarget: dmg, cfg, run, log });
  }
  return dmg;
}

function must(run, cmd, args, what) {
  const res = run(cmd, args, {});
  if (res.status !== 0) throw new Error(`${what}失败（退出码 ${res.status}）：${String(res.stderr || res.stdout || '').slice(-2000)}`);
}
