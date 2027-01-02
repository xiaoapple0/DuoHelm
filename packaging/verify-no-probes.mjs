#!/usr/bin/env node
/**
 * 发布物“绝不含 probes/、探针二进制、duohelm-sign 与 eltdx”的机械校验（Issue #87 P8.3b）。
 *
 *   node packaging/verify-no-probes.mjs <路径>...
 *
 * 每个路径是一个目录（递归扫描）或一个 .zip / .tar.gz / .tgz / .tar / .deb 产物（展开后逐条检查条目名）。
 * 目录里遇到的压缩包（按文件头判定，不看扩展名：.whl 与改了名的压缩包同样展开）也会展开一层。
 * 发现 probes/ 路径段、探针 / 发布方工具的文件名（packaging/lib/validate.mjs 的 FORBIDDEN_NAMES，含离线签名工具 duohelm-sign），
 * 或只许个人使用的 eltdx（同文件的 forbiddenPersonalUse：插件目录、入口包、wheel、源码包、dist-info）时，逐条打印违规并以退出码 1 结束。判定与构建期的 assertNoForbidden 同一口径（大小写不敏感、两种分隔符、忽略末尾的点与空格）。
 *
 * 退出码：0 通过；1 发现违规；2 没能完成检查（路径不存在、压缩包损坏 / 截断 / 有歧义、格式不支持、外部解压命令缺失、
 * 或一个条目都没扫到）。“什么都没测到”与“读不懂”一律不是通过。
 *
 * 不展开的内容：NSIS 安装包、DMG、AppImage 本身（Node 无法读取；发布流水线分别扫描它们的暂存目录 / 挂载点 / 解出的目录），
 * 压缩包内部再嵌套的压缩包（只检查它的条目名）。扫描里遇到这类文件会打印 NOTE。
 */
import fs from 'node:fs';
import path from 'node:path';

import { isDirectRun } from './lib/direct-run.mjs';
import { InspectError, listDeb, listTarGz, listZip, scanTarStream, sniff } from './lib/inspect.mjs';
import { forbiddenReason } from './lib/validate.mjs';

const ARCHIVE_EXT = /\.(zip|tar\.gz|tgz|tar|deb)$/i;
const OPAQUE_NAME = /(-setup\.exe|\.dmg|\.appimage|\.msi|\.pkg)$/i;

/**
 * 扫描若干路径。
 * @param {string[]} roots
 * @param {{external?: Function, commands?: object, maxBytes?: number}} [opts] 透传给 listDeb / scanTarStream（测试注入）
 * @returns {Promise<{violations: {where:string, entry:string, reason:string}[], errors: string[], notes: string[], entries: number, archives: number}>}
 */
export async function scanPaths(roots, opts = {}) {
  const res = { violations: [], errors: [], notes: [], entries: 0, archives: 0 };

  const check = (where, names, links = []) => {
    res.entries++;
    for (const n of names) {
      const reason = forbiddenReason(n);
      if (reason) res.violations.push({ where, entry: n, reason });
    }
    for (const l of links) {
      const reason = forbiddenReason(l);
      if (reason) res.violations.push({ where, entry: `${names[0]} -> ${l}`, reason: `链接目标${reason}` });
    }
  };

  /** 展开一个压缩包；失败（损坏、有歧义、不支持）记为错误，不当作通过。 */
  const expand = async (file, where, explicit) => {
    const lower = file.toLowerCase();
    const magic = sniff(file);
    const emit = (names, links) => check(where, names, links);
    try {
      if (lower.endsWith('.deb')) {
        if (magic !== 'ar') throw new InspectError('扩展名是 .deb 但不是 ar 容器');
        await listDeb(file, emit, opts);
      } else if (lower.endsWith('.tar')) {
        await scanTarStream(fs.createReadStream(file), emit, { requireTar: true, maxBytes: opts.maxBytes });
      } else if (lower.endsWith('.tar.gz') || lower.endsWith('.tgz')) {
        if (magic !== 'gzip') throw new InspectError('扩展名是 .tar.gz / .tgz 但不是 gzip');
        await listTarGz(file, emit, { requireTar: true, maxBytes: opts.maxBytes });
      } else if (lower.endsWith('.zip') && magic !== 'zip') {
        throw new InspectError('扩展名是 .zip 但不是 zip');
      } else if (magic === 'zip') {
        listZip(file, emit);
      } else if (magic === 'gzip') {
        // 目录里嗅探到的 gzip：不是 tar 就只是一个压缩过的普通文件；是 tar 才逐条检查。
        const r = await listTarGz(file, emit, { requireTar: explicit, maxBytes: opts.maxBytes });
        if (!r.isTar) return false;
      } else {
        return false;
      }
      res.archives++;
      return true;
    } catch (err) {
      if (!(err instanceof InspectError)) throw err;
      res.errors.push(`${where}: ${err.message}`);
      return true;
    }
  };

  const walk = async (dir, rel, label) => {
    for (const name of fs.readdirSync(dir).sort()) {
      const abs = path.join(dir, name);
      const relPath = rel ? `${rel}/${name}` : name;
      const where = `${label}:${relPath}`;
      const st = fs.lstatSync(abs);
      // 只检查本段名字：祖先目录的名字在更早的递归层已检查过，违规目录整体算一条，不再下降。
      const reason = forbiddenReason(name);
      if (reason) {
        res.entries++;
        res.violations.push({ where: label, entry: relPath, reason });
        continue;
      }
      if (st.isSymbolicLink()) {
        check(label, [relPath], [fs.readlinkSync(abs)]);
      } else if (st.isDirectory()) {
        check(label, [relPath]);
        await walk(abs, relPath, label);
      } else if (st.isFile()) {
        check(label, [relPath]);
        if (OPAQUE_NAME.test(name)) res.notes.push(`${where} 是 Node 无法展开的安装包，只检查了文件名；其内容须由暂存目录 / 挂载点 / 解出的目录的扫描覆盖`);
        await expand(abs, `${label}:${relPath}`, false);
      } else {
        res.errors.push(`${where}: 既不是普通文件、目录也不是符号链接，无法检查`);
      }
    }
  };

  for (const root of roots) {
    let st;
    try {
      st = fs.lstatSync(root);
    } catch (err) {
      res.errors.push(`${root}: 无法读取（${err.code ?? err.message}）`);
      continue;
    }
    if (st.isDirectory()) {
      // 根目录自身的名字不检查（CI 的临时目录名与本检查无关），只看其中的相对路径。
      await walk(root, '', root);
    } else if (st.isFile()) {
      const base = path.basename(root);
      check(root, [base]);
      if (OPAQUE_NAME.test(base) && !ARCHIVE_EXT.test(base)) {
        res.errors.push(`${root}: 是 Node 无法展开的安装包，请改为扫描它的暂存目录 / 挂载点 / 解出的目录`);
      } else if (!(await expand(root, root, true))) {
        res.errors.push(`${root}: 不是支持的压缩包格式（.zip / .tar.gz / .tgz / .tar / .deb），无法检查其内容`);
      }
    } else {
      res.errors.push(`${root}: 既不是普通文件也不是目录`);
    }
  }
  if (roots.length === 0) res.errors.push('没有给出任何要扫描的路径');
  else if (res.entries === 0 && res.errors.length === 0) res.errors.push('一个条目都没扫到（空目录？），不能当作通过');
  return res;
}

/** 命令行入口，返回退出码。 */
export async function main(argv, { out = console.log, err = console.error, opts = {} } = {}) {
  if (argv.includes('-h') || argv.includes('--help')) {
    out('用法: node packaging/verify-no-probes.mjs <目录|.zip|.tar.gz|.tgz|.tar|.deb>...');
    return 0;
  }
  const flags = argv.filter((a) => a.startsWith('-'));
  if (flags.length) {
    err(`未知选项: ${flags.join(' ')}`);
    return 2;
  }
  const res = await scanPaths(argv, opts);
  for (const n of res.notes) err(`NOTE: ${n}`);
  for (const v of res.violations) err(`FORBIDDEN: ${v.where}: ${JSON.stringify(v.entry)}（${v.reason}）`);
  for (const e of res.errors) err(`ERROR: ${e}`);
  if (res.violations.length > 0) {
    err(`FAIL: 发现 ${res.violations.length} 处违规（发布物不得含 probes/、探针二进制、duohelm-sign 或 eltdx）`);
    return 1;
  }
  if (res.errors.length > 0) {
    err(`FAIL: ${res.errors.length} 个路径没能完成检查，不能当作通过`);
    return 2;
  }
  out(`PASS: 已检查 ${res.entries} 个条目（展开 ${res.archives} 个压缩包），没有 probes/ 路径段、探针二进制名、duohelm-sign 或 eltdx`);
  return 0;
}

if (isDirectRun(import.meta.url)) {
  main(process.argv.slice(2)).then(
    (code) => {
      process.exitCode = code;
    },
    (e) => {
      console.error(`packaging/verify-no-probes.mjs: ${e.stack ?? e.message}`);
      process.exitCode = 2;
    }
  );
}
