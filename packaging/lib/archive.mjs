/**
 * 确定性的 .tar.gz / .zip 写入器（Issue #87 P8.3a-1），纯 Node 标准库。
 *
 * 为什么自己写而不调用系统 tar / zip / Compress-Archive：打包要在 Windows、Linux、macOS 三种宿主上跑出同一份结构——
 * Windows PowerShell 5.1 的 Compress-Archive 会写反斜杠路径，Git Bash 没有 zip，bsdtar 与 GNU tar 的头格式也不同；
 * 而更新器的安全解压器（internal/update/extract.go）对条目极其严格（只放行普通文件与目录、拒绝链接/PAX/反斜杠/冒号/
 * 以点或空格结尾的名字）。自己写才能保证“写出来的一定是解压器放行的形状”，并且字节级可复现（固定时间戳、固定属主、条目排序）。
 *
 * 只收录普通文件与目录：遇到符号链接、设备等直接报错（Fail-Closed），不跟随也不跳过。
 * 权限只有两档：含任一可执行位的文件为 0755，其余 0644，目录 0755（与解压器的归一化口径一致）。
 */
import fs from 'node:fs';
import path from 'node:path';
import { Readable } from 'node:stream';
import { pipeline } from 'node:stream/promises';
import zlib from 'node:zlib';

import { assertNoForbidden } from './validate.mjs';

/** 固定的条目时间：2020-01-01T00:00:00Z；SOURCE_DATE_EPOCH 可覆盖（秒）。 */
export function entryTime(env = process.env) {
  const raw = env.SOURCE_DATE_EPOCH;
  if (raw === undefined || raw === '') return 1577836800;
  if (!/^[0-9]+$/.test(raw)) throw new Error(`SOURCE_DATE_EPOCH 必须是非负整数秒，得到 ${JSON.stringify(raw)}`);
  const n = Number(raw);
  // zip 的 DOS 时间只能表示 1980–2107。
  if (n < 315532800 || n > 4354819199) throw new Error(`SOURCE_DATE_EPOCH ${raw} 超出 1980–2107 的 DOS 时间范围`);
  return n;
}

/**
 * 递归收集目录下的全部条目（相对路径使用正斜杠，按字节序排序，目录在其内容之前）。
 * @param {string} root 磁盘上的根目录
 * @param {string} prefix 归档内的顶层目录名（必须是单个安全路径段）
 * @param {{exec?: (relPath:string)=>boolean}} [opts] exec 判定某个文件是否可执行（默认读磁盘权限位；Windows 宿主上没有权限位，须由调用方指定）
 * @returns {{name:string, dir:boolean, mode:number, size:number, file?:string}[]}
 */
export function collectEntries(root, prefix, opts = {}) {
  if (!/^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(prefix) || prefix.endsWith('.')) throw new Error(`归档顶层目录名不合法: ${JSON.stringify(prefix)}`);
  const entries = [{ name: `${prefix}/`, dir: true, mode: 0o755, size: 0 }];
  const walk = (abs, rel) => {
    const names = fs.readdirSync(abs).sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)));
    for (const n of names) {
      const childAbs = path.join(abs, n);
      const childRel = rel ? `${rel}/${n}` : n;
      const st = fs.lstatSync(childAbs);
      if (st.isSymbolicLink()) throw new Error(`拒绝打包符号链接: ${childAbs}`);
      if (st.isDirectory()) {
        entries.push({ name: `${prefix}/${childRel}/`, dir: true, mode: 0o755, size: 0 });
        walk(childAbs, childRel);
      } else if (st.isFile()) {
        const isExec = opts.exec ? opts.exec(childRel) : (st.mode & 0o111) !== 0;
        entries.push({ name: `${prefix}/${childRel}`, dir: false, mode: isExec ? 0o755 : 0o644, size: st.size, file: childAbs });
      } else {
        throw new Error(`拒绝打包非普通文件: ${childAbs}`);
      }
    }
  };
  walk(root, '');
  assertEntryNames(entries.map((e) => e.name));
  return entries;
}

/** 条目名校验：与 internal/update 的 cleanEntryName 同方向的收紧，并确保不含被禁路径段（probes/）。 */
export function assertEntryNames(names) {
  const seen = new Set();
  for (const name of names) {
    const body = name.endsWith('/') ? name.slice(0, -1) : name;
    if (body === '' || body.startsWith('/') || /[\\:\u0000-\u001f\u007f]/.test(body)) throw new Error(`归档条目名不合法: ${JSON.stringify(name)}`);
    for (const seg of body.split('/')) {
      if (seg === '' || seg === '.' || seg === '..' || /[. ]$/.test(seg)) throw new Error(`归档条目名不合法: ${JSON.stringify(name)}`);
    }
    // 与解压器一致：大小写折叠后相同视为重名。
    const key = body.toLowerCase();
    if (seen.has(key)) throw new Error(`归档条目重名（大小写折叠后）: ${JSON.stringify(name)}`);
    seen.add(key);
  }
  assertNoForbidden(names);
}

// ---------------------------------------------------------------- tar.gz

const OCTAL_MAX_11 = 0o77777777777; // 8 GiB - 1，ustar 的 size 字段上限

function putOctal(buf, off, len, value) {
  const s = value.toString(8).padStart(len - 1, '0');
  if (s.length > len - 1) throw new Error(`tar 头字段溢出: ${value}`);
  buf.write(s, off, 'ascii');
  buf[off + len - 1] = 0;
}

function splitTarName(name) {
  const full = Buffer.from(name, 'utf8');
  if (full.length <= 100) return { name: full, prefix: Buffer.alloc(0) };
  // 在 '/' 处切成 prefix(≤155) + name(≤100)。
  for (let i = name.length - 1; i > 0; i--) {
    if (name[i] !== '/') continue;
    const p = Buffer.from(name.slice(0, i), 'utf8');
    const n = Buffer.from(name.slice(i + 1), 'utf8');
    if (p.length <= 155 && n.length > 0 && n.length <= 100) return { name: n, prefix: p };
  }
  throw new Error(`条目路径过长，无法用 ustar 表示: ${JSON.stringify(name)}`);
}

/** 生成一个 ustar 头（512 字节）。 */
export function tarHeader(entry, mtime) {
  if (entry.size > OCTAL_MAX_11) throw new Error(`文件超过 ustar 单文件 8 GiB 上限: ${entry.name}`);
  const h = Buffer.alloc(512);
  const { name, prefix } = splitTarName(entry.name);
  name.copy(h, 0);
  putOctal(h, 100, 8, entry.mode);
  putOctal(h, 108, 8, 0); // uid
  putOctal(h, 116, 8, 0); // gid
  putOctal(h, 124, 12, entry.dir ? 0 : entry.size);
  putOctal(h, 136, 12, mtime);
  h.fill(0x20, 148, 156); // 校验和字段先按空格计算
  h[156] = entry.dir ? 0x35 : 0x30; // '5' 目录，'0' 普通文件
  h.write('ustar\0', 257, 'ascii');
  h.write('00', 263, 'ascii');
  prefix.copy(h, 345);
  let sum = 0;
  for (const b of h) sum += b;
  h.write(sum.toString(8).padStart(6, '0'), 148, 'ascii');
  h[154] = 0;
  h[155] = 0x20;
  return h;
}

async function* tarChunks(entries, mtime) {
  for (const e of entries) {
    yield tarHeader(e, mtime);
    if (e.dir) continue;
    let written = 0;
    for await (const chunk of fs.createReadStream(e.file)) {
      written += chunk.length;
      yield chunk;
    }
    if (written !== e.size) throw new Error(`${e.file} 在打包期间大小发生变化（${e.size} → ${written}）`);
    const pad = (512 - (written % 512)) % 512;
    if (pad) yield Buffer.alloc(pad);
  }
  yield Buffer.alloc(1024); // 两个全零块结束
}

/** 写出确定性 .tar.gz（gzip 头不含文件名与时间）。 */
export async function writeTarGz(outFile, entries, mtime = entryTime()) {
  const gz = zlib.createGzip({ level: 9 });
  await pipeline(Readable.from(tarChunks(entries, mtime)), gz, fs.createWriteStream(outFile, { mode: 0o644 }));
  // Node 的 gzip 头 MTIME 为 0、OS 字节取决于平台；统一成 0xff（unknown）以便跨宿主字节一致。
  const fd = fs.openSync(outFile, 'r+');
  try {
    fs.writeSync(fd, Buffer.from([0xff]), 0, 1, 9);
  } finally {
    fs.closeSync(fd);
  }
}

// ---------------------------------------------------------------- zip

const CRC_TABLE = (() => {
  const t = new Uint32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    t[n] = c >>> 0;
  }
  return t;
})();

export function crc32(buf) {
  let c = 0xffffffff;
  for (let i = 0; i < buf.length; i++) c = CRC_TABLE[(c ^ buf[i]) & 0xff] ^ (c >>> 8);
  return (c ^ 0xffffffff) >>> 0;
}

function dosDateTime(epochSeconds) {
  const d = new Date(epochSeconds * 1000);
  const time = (d.getUTCHours() << 11) | (d.getUTCMinutes() << 5) | (d.getUTCSeconds() >> 1);
  const date = ((d.getUTCFullYear() - 1980) << 9) | ((d.getUTCMonth() + 1) << 5) | d.getUTCDate();
  return { time, date };
}

const ZIP_LIMIT = 0xfffffffe; // 不实现 zip64：任何超过 4 GiB 的偏移或大小都直接拒绝
const S_IFREG = 0o100000;
const S_IFDIR = 0o040000;

/** 写出确定性 .zip（UTF-8 名字标志、Unix 属主 + 权限位、deflate）。不支持 zip64。 */
export function writeZip(outFile, entries, mtime = entryTime()) {
  if (entries.length >= 0xffff) throw new Error('条目数超过 zip 的 65535 上限（未实现 zip64）');
  const { time, date } = dosDateTime(mtime);
  const fd = fs.openSync(outFile, 'w', 0o644);
  let pos = 0;
  const write = (buf) => {
    let off = 0;
    while (off < buf.length) off += fs.writeSync(fd, buf, off, buf.length - off, pos + off);
    pos += buf.length;
    if (pos > ZIP_LIMIT) throw new Error('zip 超过 4 GiB（未实现 zip64）');
  };
  const central = [];
  try {
    for (const e of entries) {
      const nameBuf = Buffer.from(e.name, 'utf8');
      const data = e.dir ? Buffer.alloc(0) : fs.readFileSync(e.file);
      if (!e.dir && data.length !== e.size) throw new Error(`${e.file} 在打包期间大小发生变化（${e.size} → ${data.length}）`);
      const method = data.length === 0 ? 0 : 8;
      const body = method === 8 ? zlib.deflateRawSync(data, { level: 9 }) : data;
      const crc = crc32(data);
      const offset = pos;
      const lh = Buffer.alloc(30);
      lh.writeUInt32LE(0x04034b50, 0);
      lh.writeUInt16LE(20, 4); // version needed
      lh.writeUInt16LE(0x0800, 6); // UTF-8 名字
      lh.writeUInt16LE(method, 8);
      lh.writeUInt16LE(time, 10);
      lh.writeUInt16LE(date, 12);
      lh.writeUInt32LE(crc, 14);
      lh.writeUInt32LE(body.length, 18);
      lh.writeUInt32LE(data.length, 22);
      lh.writeUInt16LE(nameBuf.length, 26);
      lh.writeUInt16LE(0, 28);
      write(lh);
      write(nameBuf);
      write(body);
      central.push({ e, nameBuf, method, crc, csize: body.length, usize: data.length, offset });
    }
    const cdStart = pos;
    for (const c of central) {
      const ch = Buffer.alloc(46);
      ch.writeUInt32LE(0x02014b50, 0);
      ch.writeUInt16LE((3 << 8) | 20, 4); // made by: Unix
      ch.writeUInt16LE(20, 6);
      ch.writeUInt16LE(0x0800, 8);
      ch.writeUInt16LE(c.method, 10);
      ch.writeUInt16LE(time, 12);
      ch.writeUInt16LE(date, 14);
      ch.writeUInt32LE(c.crc, 16);
      ch.writeUInt32LE(c.csize, 20);
      ch.writeUInt32LE(c.usize, 24);
      ch.writeUInt16LE(c.nameBuf.length, 28);
      ch.writeUInt16LE(0, 30); // extra
      ch.writeUInt16LE(0, 32); // comment
      ch.writeUInt16LE(0, 34); // disk
      ch.writeUInt16LE(0, 36); // internal attrs
      const unixMode = (c.e.dir ? S_IFDIR : S_IFREG) | c.e.mode;
      ch.writeUInt32LE(((unixMode << 16) | (c.e.dir ? 0x10 : 0)) >>> 0, 38);
      ch.writeUInt32LE(c.offset, 42);
      write(ch);
      write(c.nameBuf);
    }
    const cdSize = pos - cdStart;
    const eocd = Buffer.alloc(22);
    eocd.writeUInt32LE(0x06054b50, 0);
    eocd.writeUInt16LE(central.length, 8);
    eocd.writeUInt16LE(central.length, 10);
    eocd.writeUInt32LE(cdSize, 12);
    eocd.writeUInt32LE(cdStart, 16);
    write(eocd);
  } finally {
    fs.closeSync(fd);
  }
}
