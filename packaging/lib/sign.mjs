/**
 * 可选的 Authenticode 签名钩子（Issue #87 P8.3a-1）。
 *
 * 仓库不保管任何证书与私钥：发布流水线（P8.3b）在持有证书的环境里用环境变量 DUOHELM_SIGN_HOOK 指向一个可执行的签名程序，
 * 构建在“暂存好的 exe / dll 打包之前”与“最终安装包生成之后”各调用一次 `<钩子> <待签名文件>`；钩子非零退出即整个构建失败
 * （Fail-Closed：要求签名却没签上，绝不静默产出未签名的发布物）。未设置时只打印一条提示，产出未签名产物，验包照常进行。
 *
 * 钩子必须是绝对路径的可执行程序（.exe 或带解释器的脚本）；.mjs / .js 由当前 Node 运行；.cmd / .bat 被拒绝
 * （Node 不允许不经 shell 直接 spawn，经 shell 又会引入引号注入）；需要 signtool 时请写一个包装 exe 或 .mjs。
 * 已知边界：NSIS 内嵌的卸载程序 uninstall.exe 不在签名范围内（需要 !uninstfinalize 两遍构建，留给有证书的发布环境）。
 */
import fs from 'node:fs';
import path from 'node:path';

/** 解析 DUOHELM_SIGN_HOOK；未设置返回 null，设置了却不可用则抛错。 */
export function resolveSignHook(env = process.env) {
  const hook = env.DUOHELM_SIGN_HOOK;
  if (hook === undefined) return null;
  if (hook.trim() === '') throw new Error('DUOHELM_SIGN_HOOK 已设置但为空');
  if (!path.isAbsolute(hook)) throw new Error(`DUOHELM_SIGN_HOOK 必须是绝对路径: ${JSON.stringify(hook)}`);
  if (/\.(cmd|bat)$/i.test(hook)) throw new Error('DUOHELM_SIGN_HOOK 不支持 .cmd / .bat，请使用 .exe 或 .mjs');
  if (!fs.existsSync(hook) || !fs.statSync(hook).isFile()) throw new Error(`DUOHELM_SIGN_HOOK 不是已存在的文件: ${hook}`);
  return hook;
}

/**
 * 对 files 逐个调用签名钩子。hook 为 null 时返回 false（未签名）。
 * @param {{hook:string|null, files:string[], run:Function}} o
 */
export function signFiles({ hook, files, run }) {
  if (!hook) return false;
  const [cmd, pre] = /\.(mjs|js)$/i.test(hook) ? [process.execPath, [hook]] : [hook, []];
  for (const f of files) {
    const res = run(cmd, [...pre, f], {});
    if (res.status !== 0) throw new Error(`签名钩子对 ${f} 失败（退出码 ${res.status}）：${String(res.stderr || res.stdout || '').slice(-1000)}`);
  }
  return true;
}
