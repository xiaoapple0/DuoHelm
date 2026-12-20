#!/usr/bin/env node
/**
 * 由发布制品目录生成 SHA256SUMS 与更新清单 manifest.json（Issue #87 P8.3b）。清单的签名由 duohelm-sign 完成（见 release-package.yml）。
 *
 *   node packaging/release-manifest.mjs --dir <制品目录> --version <SemVer> --base-url <https://…> \
 *        --manifest <manifest.json> --checksums <SHA256SUMS> [--valid-days 30] [--now <RFC3339>]
 *
 * 目录里只允许出现 build.mjs 会产出的制品（文件名必须正好是某个合法 产品 / 格式 / 平台 组合在该版本下的名字）及它们的 .sha256 旁路文件，
 * 旁路文件里的摘要必须与重新计算的一致；其他文件、版本不符的制品、没有旁路文件的制品一律报错（Fail-Closed）。
 * 清单口径见 internal/update/manifest.go：每个制品由 (os, arch, component, channel) 唯一索引；AppImage 的格式不在清单的 format 集合里，
 * 它只进 SHA256SUMS、不进清单（桌面版的 Linux 更新走 deb 渠道提示与压缩包渠道）。
 */
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';

import { FORMAT_CHANNEL, PRODUCTS, TARGETS, validateRequest, validateVersion } from './lib/validate.mjs';

const COMPONENT = Object.freeze({ cli: 'duohelm', desktop: 'duohelm-desktop', gateway: 'duohelm-gateway' });
const MANIFEST_FORMAT = Object.freeze({ nsis: 'exe', dmg: 'dmg', deb: 'deb' }); // archive 按平台取 zip / tar.gz；appimage 不进清单

/** 该版本下全部合法制品的 文件名 → 请求 映射。 */
export function knownArtifacts(version) {
  const out = new Map();
  for (const product of Object.keys(PRODUCTS)) {
    for (const format of Object.keys(FORMAT_CHANNEL)) {
      for (const t of TARGETS) {
        let req;
        try {
          req = validateRequest({ product, format, version, goos: t.goos, goarch: t.goarch });
        } catch {
          continue; // 不在矩阵里的组合
        }
        out.set(req.artifactName, req);
      }
    }
  }
  return out;
}

function sha256File(file) {
  return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');
}

/**
 * @returns {{manifest: object, checksums: string, artifacts: string[]}}
 */
export function buildRelease({ dir, version, baseUrl, now = new Date(), validDays = 30 }) {
  validateVersion(version);
  const u = new URL(baseUrl);
  if (u.protocol !== 'https:' || u.username || u.password || u.search || u.hash) throw new Error(`--base-url 必须是不含用户信息 / 查询 / 片段的 https 地址: ${baseUrl}`);
  if (!Number.isInteger(validDays) || validDays < 1 || validDays > 365) throw new Error(`--valid-days 必须是 1..365 的整数: ${validDays}`);
  const known = knownArtifacts(version);
  const files = fs.readdirSync(dir).sort();
  const artifacts = [];
  for (const f of files) {
    const abs = path.join(dir, f);
    if (!fs.lstatSync(abs).isFile()) throw new Error(`制品目录里有非普通文件: ${f}`);
    if (f.endsWith('.sha256')) {
      if (!files.includes(f.slice(0, -'.sha256'.length))) throw new Error(`旁路文件 ${f} 没有对应的制品`);
      continue;
    }
    if (!known.has(f)) throw new Error(`制品目录里有不认识的文件（或版本不是 ${version}）: ${f}`);
    artifacts.push(f);
  }
  if (artifacts.length === 0) throw new Error(`${dir} 里没有任何制品`);

  const entries = [];
  const sums = [];
  const seen = new Set();
  for (const f of artifacts) {
    const abs = path.join(dir, f);
    const digest = sha256File(abs);
    const side = `${abs}.sha256`;
    if (!fs.existsSync(side)) throw new Error(`制品 ${f} 没有 .sha256 旁路文件`);
    if (fs.readFileSync(side, 'utf8') !== `${digest}  ${f}\n`) throw new Error(`制品 ${f} 的 .sha256 旁路文件与实际摘要不符`);
    sums.push(`${digest}  ${f}`);
    const req = known.get(f);
    const format = req.format === 'archive' ? req.archiveFormat : MANIFEST_FORMAT[req.format];
    if (format === undefined) continue; // appimage
    const key = [req.goos, req.goarch, COMPONENT[req.product], req.channel].join('/');
    if (seen.has(key)) throw new Error(`清单索引重复: ${key}（${f}）`);
    seen.add(key);
    entries.push({
      os: req.goos,
      arch: req.goarch,
      component: COMPONENT[req.product],
      channel: req.channel,
      url: `${baseUrl.replace(/\/+$/, '')}/${encodeURIComponent(f)}`,
      sha256: digest,
      size: fs.statSync(abs).size,
      format,
    });
  }
  if (entries.length === 0) throw new Error('没有任何制品可以进入清单');
  entries.sort((a, b) => `${a.os}/${a.arch}/${a.component}/${a.channel}`.localeCompare(`${b.os}/${b.arch}/${b.component}/${b.channel}`));
  const rfc3339 = (d) => d.toISOString().replace(/\.\d{3}Z$/, 'Z');
  const manifest = {
    schema_version: 1,
    version,
    published_at: rfc3339(now),
    expires_at: rfc3339(new Date(now.getTime() + validDays * 86400000)),
    min_from_version: '0.0.0',
    artifacts: entries,
  };
  return { manifest, checksums: `${sums.join('\n')}\n`, artifacts };
}

function main(argv) {
  const { values } = parseArgs({
    args: argv,
    strict: true,
    options: { dir: { type: 'string' }, version: { type: 'string' }, 'base-url': { type: 'string' }, manifest: { type: 'string' }, checksums: { type: 'string' }, 'valid-days': { type: 'string', default: '30' }, now: { type: 'string' } },
  });
  for (const k of ['dir', 'version', 'base-url', 'manifest', 'checksums']) if (!values[k]) throw new Error(`缺少 --${k}`);
  if (!/^[0-9]+$/.test(values['valid-days'])) throw new Error(`--valid-days 必须是整数: ${values['valid-days']}`);
  let now = new Date();
  if (values.now !== undefined) {
    now = new Date(values.now);
    if (Number.isNaN(now.getTime())) throw new Error(`--now 不是合法时间: ${values.now}`);
  }
  const r = buildRelease({ dir: values.dir, version: values.version, baseUrl: values['base-url'], now, validDays: Number(values['valid-days']) });
  for (const out of [values.manifest, values.checksums]) if (fs.existsSync(out)) throw new Error(`拒绝覆盖已存在的文件: ${out}`);
  fs.writeFileSync(values.manifest, `${JSON.stringify(r.manifest, null, 2)}\n`);
  fs.writeFileSync(values.checksums, r.checksums);
  console.error(`[release] ${r.artifacts.length} 个制品，${r.manifest.artifacts.length} 个进入清单 → ${values.manifest}、${values.checksums}`);
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    main(process.argv.slice(2));
  } catch (err) {
    console.error(`packaging/release-manifest.mjs: ${err.message}`);
    process.exitCode = 1;
  }
}
