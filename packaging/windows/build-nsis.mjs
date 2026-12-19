/**
 * 由暂存目录构建 Windows NSIS 安装包（Issue #87 P8.3a-1）。经 packaging/build.mjs --format nsis 调用，不单独使用。
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { signFiles } from '../lib/sign.mjs';

/** X.Y.Z[-pre] → 四段数字版本（VIProductVersion 要求 X.X.X.X），预发布标识符不参与。 */
export function versionNum(version) {
  const core = version.split('-')[0];
  if (!/^\d+\.\d+\.\d+$/.test(core)) throw new Error(`无法从 ${version} 取数字版本`);
  const parts = core.split('.').map(Number);
  // VIProductVersion 每段 ≤ 65535。
  if (parts.some((n) => n > 65535)) throw new Error(`版本 ${version} 的某一段超过 65535，NSIS 版本资源放不下`);
  return `${core}.0`;
}

/** makensis 的参数。路径含引号时 makensis 的 /D 解析会被破坏，直接拒绝。 */
export function makensisArgs({ req, stageDir, outFile, nsiFile }) {
  for (const [what, p] of [['暂存目录', stageDir], ['输出文件', outFile], ['脚本', nsiFile]]) {
    if (/["\r\n]/.test(p)) throw new Error(`${what}路径含引号或换行，无法安全传给 makensis: ${JSON.stringify(p)}`);
  }
  return [
    '/V2',
    '/INPUTCHARSET', 'UTF8',
    `/DPRODUCT=${req.product}`,
    `/DVERSION=${req.version}`,
    `/DVERSION_NUM=${versionNum(req.version)}`,
    `/DSTAGE=${stageDir}`,
    `/DOUTFILE=${outFile}`,
    nsiFile,
  ];
}

/**
 * 签名暂存的可执行文件 → makensis → 签名安装包。
 * @param {{req:object, stageDir:string, outDir:string, makensis:string, run:Function, signHook:string|null, log?:Function}} o
 */
export function buildNsis(o) {
  const { req, stageDir, outDir, makensis, run, signHook } = o;
  const log = o.log ?? (() => {});
  if (req.format !== 'nsis') throw new Error('buildNsis 只用于 nsis 格式');
  const nsiFile = path.join(path.dirname(fileURLToPath(import.meta.url)), 'installer.nsi');
  const outFile = path.join(outDir, req.artifactName);
  if (fs.existsSync(outFile)) throw new Error(`输出文件已存在，拒绝覆盖: ${outFile}`);
  // 只签自己编译的可执行文件；随附的 uv.exe 与 Python 保留上游自己的签名（重签会覆盖它）。
  const toSign = req.binaries.map((b) => path.join(stageDir, b));
  if (!signFiles({ hook: signHook, files: toSign, run })) log('未设置 DUOHELM_SIGN_HOOK：安装包内的可执行文件与安装包本身都未签名');
  const res = run(makensis, makensisArgs({ req, stageDir, outFile, nsiFile }), { env: { ...process.env, MSYS2_ARG_CONV_EXCL: '*' } });
  if (res.status !== 0) throw new Error(`makensis 失败（退出码 ${res.status}）：${String(res.stderr || res.stdout || '').slice(-2000)}`);
  if (!fs.existsSync(outFile)) throw new Error(`makensis 报告成功但没有产出 ${outFile}`);
  signFiles({ hook: signHook, files: [outFile], run });
  return outFile;
}
