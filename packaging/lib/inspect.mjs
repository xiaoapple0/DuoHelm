/**
 * 只读取条目名的压缩包 / 安装包检视器（Issue #87 P8.3b），纯 Node 标准库，供 packaging/verify-no-probes.mjs 使用。
 *
 * 目标是“发布物里到底有哪些路径”，不解出文件内容。判定是 Fail-Closed 的：凡是不同解包器可能读出不同名字的写法，
 * 都把每一种读法都交给调用方检查（候选名），读不懂或有歧义的结构一律抛 [InspectError]，绝不当作“空”：
 *   - tar：ustar 前缀字段、GNU 长名（L / K）、pax 的 path / linkpath / size 一并考虑；校验头校验和；
 *     目录与链接条目带非零 size（不同实现会按不同长度跳过数据，借此把条目藏进“数据”里）、稀疏文件（S）、结束标记之后的非零数据一律拒绝；
 *   - zip：中央目录与本地头的名字必须逐字节一致；Info-ZIP Unicode Path 扩展名、UTF-8 / Latin-1 两种解读都作为候选；
 *     zip64、前置数据、多个都“恰好落在文件末尾”的目录结束记录（注释里藏假记录）一律拒绝；
 *   - deb（ar 容器）：control.tar.* 与 data.tar.* 逐个展开；gzip 用内置 zlib，xz / zstd / bzip2 经外部命令（可注入，便于离线测试）。
 */
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import { pipeline } from 'node:stream';
import zlib from 'node:zlib';

/** 无法可靠读出条目名（损坏、截断、不支持、有歧义）。调用方必须按“未测到”处理，不得当作通过。 */
export class InspectError extends Error {}

/** 解压后字节数上限（防压缩炸弹）：发布物的真实体量是数百 MB。 */
export const DEFAULT_MAX_BYTES = 32 * 1024 ** 3;
const MAX_META = 1 << 20; // pax / GNU 长名的正文上限

// ---------------------------------------------------------------- 嗅探

/** 按文件头判定容器类型：'zip' | 'gzip' | 'ar' | null。 */
export function sniff(file) {
  const fd = fs.openSync(file, 'r');
  try {
    const b = Buffer.alloc(8);
    const n = fs.readSync(fd, b, 0, 8, 0);
    if (n >= 4 && b[0] === 0x50 && b[1] === 0x4b && ((b[2] === 3 && b[3] === 4) || (b[2] === 5 && b[3] === 6))) return 'zip';
    if (n >= 2 && b[0] === 0x1f && b[1] === 0x8b) return 'gzip';
    if (n >= 8 && b.toString('latin1') === '!<arch>\n') return 'ar';
    return null;
  } finally {
    fs.closeSync(fd);
  }
}

// ---------------------------------------------------------------- tar

class ChunkReader {
  constructor(iterable, maxBytes) {
    this.it = iterable[Symbol.asyncIterator]();
    this.buf = Buffer.alloc(0);
    this.total = 0;
    this.max = maxBytes;
    this.eof = false;
  }

  async fill(n) {
    while (this.buf.length < n && !this.eof) {
      const { value, done } = await this.it.next();
      if (done) {
        this.eof = true;
        break;
      }
      this.total += value.length;
      if (this.total > this.max) throw new InspectError(`解压后的数据超过 ${this.max} 字节上限`);
      this.buf = this.buf.length ? Buffer.concat([this.buf, value]) : value;
    }
  }

  /**
   * 关闭上游迭代器：提前返回或抛错时，让上游异步生成器的 finally（如 externalDecompress 的杀子进程、关文件流）与流的销毁真正执行。
   * 关闭自身失败不得掩盖扫描本身的结果，因此吞掉拒绝。
   */
  async close() {
    try {
      await this.it.return?.();
    } catch {
      // 上游清理失败不改变扫描结论
    }
  }

  /** 读 n 字节；只在流结束时才会少于 n。 */
  async read(n) {
    await this.fill(n);
    const out = this.buf.subarray(0, n);
    this.buf = this.buf.subarray(n);
    return out;
  }

  /** 跳过 n 字节；流提前结束返回 false。 */
  async skip(n) {
    while (n > 0) {
      if (this.buf.length === 0) {
        await this.fill(1);
        if (this.buf.length === 0) return false;
      }
      const k = Math.min(n, this.buf.length);
      this.buf = this.buf.subarray(k);
      n -= k;
    }
    return true;
  }
}

function cstr(buf) {
  const z = buf.indexOf(0);
  return (z < 0 ? buf : buf.subarray(0, z)).toString('utf8');
}

function parseNumber(buf, what) {
  if (buf[0] & 0x80) {
    // GNU base-256；高位第二位为负号标志
    if (buf[0] & 0x40) throw new InspectError(`tar 头的 ${what} 为负数`);
    let v = buf[0] & 0x3f;
    for (let i = 1; i < buf.length; i++) {
      v = v * 256 + buf[i];
      if (v > Number.MAX_SAFE_INTEGER) throw new InspectError(`tar 头的 ${what} 过大`);
    }
    return v;
  }
  const s = buf.toString('latin1').replace(/[\0 ]+$/, '').replace(/^ +/, '');
  if (s === '') return 0;
  if (!/^[0-7]+$/.test(s)) throw new InspectError(`tar 头的 ${what} 不是八进制数: ${JSON.stringify(s)}`);
  return parseInt(s, 8);
}

function validChecksum(h) {
  let stored;
  try {
    stored = parseNumber(h.subarray(148, 156), 'chksum');
  } catch {
    return false;
  }
  let unsigned = 0;
  let signed = 0;
  for (let i = 0; i < 512; i++) {
    const b = i >= 148 && i < 156 ? 0x20 : h[i];
    unsigned += b;
    signed += b > 127 ? b - 256 : b;
  }
  return stored === unsigned || stored === signed;
}

function parsePax(body) {
  const out = {};
  let pos = 0;
  while (pos < body.length) {
    const sp = body.indexOf(0x20, pos);
    const len = sp < 0 ? NaN : Number(body.subarray(pos, sp).toString('latin1'));
    if (!Number.isInteger(len) || len < 1 || pos + len > body.length || body[pos + len - 1] !== 0x0a || sp + 1 >= pos + len) {
      throw new InspectError('pax 扩展头格式不合法');
    }
    const rec = body.subarray(sp + 1, pos + len - 1).toString('utf8');
    const eq = rec.indexOf('=');
    if (eq < 0) throw new InspectError('pax 记录缺少 =');
    out[rec.slice(0, eq)] = rec.slice(eq + 1);
    pos += len;
  }
  return out;
}

/**
 * 读取 tar 字节流并对每个条目调用 emit(候选名[], 链接目标候选[])。
 * requireTar 为 false 时，首块不是合法 tar 头就返回 { isTar: false }（用于嗅探到 gzip 的任意文件）；为 true 时抛错。
 */
export async function scanTarStream(chunks, emit, { requireTar = true, maxBytes = DEFAULT_MAX_BYTES } = {}) {
  const r = new ChunkReader(chunks, maxBytes);
  try {
    return await scanTarReader(r, emit, requireTar);
  } finally {
    // 无论正常结束、提前返回（非 tar 的 gzip）还是抛 InspectError，都要关闭上游，避免外部解压子进程与文件流泄漏
    await r.close();
  }
}

async function scanTarReader(r, emit, requireTar) {
  let pax = {};
  let longName = null;
  let longLink = null;
  let first = true;
  let entries = 0;
  for (;;) {
    const h = await r.read(512);
    if (h.length === 0) break; // 没有结束标记的 tar 也是合法的（只有 gzip 层的截断才算损坏，由 zlib 抛错）
    if (h.length < 512) {
      if (first && !requireTar) return { isTar: false, entries: 0 }; // 不足一个块的 gzip 内容不可能是 tar
      throw new InspectError('tar 在块中间被截断');
    }
    if (h.every((b) => b === 0)) {
      // 结束标记：之后只允许全零填充；有非零数据时，按 --ignore-zeros 读取的实现会读出更多条目。
      for (;;) {
        const c = await r.read(1 << 16);
        if (c.length === 0) break;
        if (c.some((b) => b !== 0)) throw new InspectError('tar 结束标记之后还有非零数据');
      }
      break;
    }
    if (!validChecksum(h)) {
      if (first && !requireTar) return { isTar: false, entries: 0 };
      throw new InspectError(first ? '不是 tar 归档（头校验和不符）' : 'tar 头校验和不符');
    }
    first = false;
    const type = h[156] === 0 ? '0' : String.fromCharCode(h[156]);
    let size = parseNumber(h.subarray(124, 136), 'size');
    if (type === 'S') throw new InspectError('不支持 GNU 稀疏文件条目（数据布局不同，无法可靠跳过）');

    if (type === 'L' || type === 'K' || type === 'x' || type === 'g') {
      if (size > MAX_META) throw new InspectError(`tar 元数据条目过大: ${size}`);
      const body = await r.read(size);
      if (body.length < size || !(await r.skip((512 - (size % 512)) % 512))) throw new InspectError('tar 在元数据条目中被截断');
      if (type === 'L') longName = cstr(body);
      else if (type === 'K') longLink = cstr(body);
      else {
        const rec = parsePax(body);
        if (type === 'x') pax = { ...pax, ...rec };
        else {
          // 全局 pax 头：path / linkpath 不会被任何条目的名字替换，但名字本身也不得违规
          const names = [rec.path, rec.linkpath].filter((x) => x !== undefined);
          if (names.length) emit(names, []);
        }
      }
      continue;
    }

    const name = cstr(h.subarray(0, 100));
    const prefix = cstr(h.subarray(345, 500));
    const names = [name];
    if (prefix) names.push(`${prefix}/${name}`);
    if (longName !== null) names.push(longName);
    if (pax.path !== undefined) names.push(pax.path);
    const links = [];
    if (type === '1' || type === '2') {
      links.push(cstr(h.subarray(157, 257)));
      if (longLink !== null) links.push(longLink);
      if (pax.linkpath !== undefined) links.push(pax.linkpath);
    }
    if (pax.size !== undefined) {
      if (!/^[0-9]+$/.test(pax.size)) throw new InspectError(`pax size 不合法: ${JSON.stringify(pax.size)}`);
      size = Number(pax.size);
    }
    longName = null;
    longLink = null;
    pax = {};
    emit(names, links);
    entries++;

    if ('123456'.includes(type)) {
      // 链接、设备、目录、FIFO 没有数据；带非零 size 时各实现的处理不同，无法确定下一个头的位置。
      if (size !== 0) throw new InspectError(`tar 条目 ${JSON.stringify(name)}（类型 ${type}）带非零 size ${size}`);
      continue;
    }
    if (!(await r.skip(Math.ceil(size / 512) * 512))) throw new InspectError(`tar 在条目 ${JSON.stringify(name)} 的数据中被截断`);
  }
  if (requireTar && first) throw new InspectError('空文件不是有效的 tar 归档');
  return { isTar: !first, entries };
}

function gunzipFile(file, start, end) {
  const opts = start === undefined ? {} : { start, end };
  return pipeline(fs.createReadStream(file, opts), zlib.createGunzip(), () => {});
}

/** 展开 .tar.gz / .tgz（requireTar 为 false 时允许“不是 tar”的 gzip 文件）。 */
export async function listTarGz(file, emit, opts = {}) {
  try {
    return await scanTarStream(gunzipFile(file), emit, opts);
  } catch (err) {
    if (err instanceof InspectError) throw err;
    throw new InspectError(`读取 gzip / tar 失败: ${err.message}`);
  }
}

// ---------------------------------------------------------------- zip

const EOCD_SIG = 0x06054b50;
const MAX_CENTRAL_DIR = 64 << 20;

function candidatesOfZipName(raw, flags, extra) {
  const out = new Set([raw.toString('utf8')]);
  if (!(flags & 0x0800)) out.add(raw.toString('latin1')); // 未声明 UTF-8 时，解包器按 CP437 / Latin-1 读
  for (let p = 0; p + 4 <= extra.length; ) {
    const id = extra.readUInt16LE(p);
    const len = extra.readUInt16LE(p + 2);
    if (p + 4 + len > extra.length) throw new InspectError('zip 扩展字段越界');
    if (id === 0x7075 && len > 5) out.add(extra.subarray(p + 9, p + 4 + len).toString('utf8')); // Info-ZIP Unicode Path
    p += 4 + len;
  }
  return [...out];
}

/** 只读中央目录（并核对本地头）列出 zip 的条目名；每个条目的 emit 候选名含各种解读。 */
export function listZip(file, emit) {
  const fd = fs.openSync(file, 'r');
  try {
    const total = fs.fstatSync(fd).size;
    const readAt = (pos, len) => {
      const b = Buffer.alloc(len);
      let got = 0;
      while (got < len) {
        const n = fs.readSync(fd, b, got, len - got, pos + got);
        if (n === 0) throw new InspectError('zip 在预期位置之前结束（被截断）');
        got += n;
      }
      return b;
    };
    if (total < 22) throw new InspectError('不是 zip：文件小于目录结束记录');
    const tailLen = Math.min(total, 22 + 0xffff);
    const tail = readAt(total - tailLen, tailLen);
    const found = [];
    for (let i = tail.length - 22; i >= 0; i--) {
      if (tail.readUInt32LE(i) === EOCD_SIG && i + 22 + tail.readUInt16LE(i + 20) === tail.length) found.push(i);
    }
    if (found.length === 0) throw new InspectError('找不到目录结束记录（不是 zip、被截断或末尾有多余数据）');
    if (found.length > 1) throw new InspectError('存在多个都落在文件末尾的目录结束记录（不同解包器会选不同的目录）');
    const e = found[0];
    const eocdPos = total - tailLen + e;
    const disk = tail.readUInt16LE(e + 4);
    const cdDisk = tail.readUInt16LE(e + 6);
    const countHere = tail.readUInt16LE(e + 8);
    const count = tail.readUInt16LE(e + 10);
    const cdSize = tail.readUInt32LE(e + 12);
    const cdOffset = tail.readUInt32LE(e + 16);
    if (count === 0xffff || cdSize === 0xffffffff || cdOffset === 0xffffffff) throw new InspectError('不支持 zip64');
    if (eocdPos >= 20 && readAt(eocdPos - 20, 4).readUInt32LE(0) === 0x07064b50) throw new InspectError('不支持 zip64（存在 zip64 定位记录）');
    if (disk !== 0 || cdDisk !== 0 || countHere !== count) throw new InspectError('不支持分卷 zip');
    if (cdOffset + cdSize !== eocdPos) throw new InspectError('中央目录与目录结束记录之间有多余数据或前置数据');
    if (cdSize > MAX_CENTRAL_DIR) throw new InspectError(`中央目录过大: ${cdSize}`);
    const cd = readAt(cdOffset, cdSize);
    let p = 0;
    for (let i = 0; i < count; i++) {
      if (p + 46 > cd.length || cd.readUInt32LE(p) !== 0x02014b50) throw new InspectError(`中央目录第 ${i} 项不合法`);
      const flags = cd.readUInt16LE(p + 8);
      const nl = cd.readUInt16LE(p + 28);
      const el = cd.readUInt16LE(p + 30);
      const cl = cd.readUInt16LE(p + 32);
      const lho = cd.readUInt32LE(p + 42);
      if (p + 46 + nl + el + cl > cd.length) throw new InspectError(`中央目录第 ${i} 项越界`);
      const raw = cd.subarray(p + 46, p + 46 + nl);
      const names = new Set(candidatesOfZipName(raw, flags, cd.subarray(p + 46 + nl, p + 46 + nl + el)));
      // 本地头必须与中央目录一致：按本地头流式解压的实现会读出另一个名字。
      if (lho + 30 > cdOffset) throw new InspectError(`第 ${i} 项的本地头偏移越界`);
      const lh = readAt(lho, 30);
      if (lh.readUInt32LE(0) !== 0x04034b50) throw new InspectError(`第 ${i} 项的本地头签名不合法`);
      const lnl = lh.readUInt16LE(26);
      const lel = lh.readUInt16LE(28);
      if (lho + 30 + lnl + lel > cdOffset) throw new InspectError(`第 ${i} 项的本地头越界`);
      const lrest = readAt(lho + 30, lnl + lel);
      if (!lrest.subarray(0, lnl).equals(raw)) throw new InspectError(`第 ${i} 项的本地头名字与中央目录不一致`);
      for (const n of candidatesOfZipName(lrest.subarray(0, lnl), lh.readUInt16LE(6), lrest.subarray(lnl))) names.add(n);
      emit([...names], []);
      p += 46 + nl + el + cl;
    }
    if (p !== cd.length) throw new InspectError('中央目录末尾有多余字节');
    return { isTar: false, entries: count };
  } finally {
    fs.closeSync(fd);
  }
}

// ---------------------------------------------------------------- deb（ar 容器）

const EXTERNAL = Object.freeze({ xz: ['xz', ['-dc']], zst: ['zstd', ['-dc']], bz2: ['bzip2', ['-dc']] });

/** 默认的外部解压：把文件的 [start, end) 喂给 `<cmd> -dc`，逐块产出标准输出；命令缺失或非零退出都抛 [InspectError]。 */
export async function* externalDecompress(kind, file, start, end, commands = {}) {
  const [defCmd, args] = EXTERNAL[kind];
  const cmd = commands[kind] ?? defCmd;
  const child = spawn(cmd, args, { stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true });
  let stderr = '';
  child.stderr.on('data', (d) => {
    if (stderr.length < 4000) stderr += d;
  });
  const exited = new Promise((resolve, reject) => {
    child.once('error', (err) => reject(new InspectError(err.code === 'ENOENT' ? `找不到 ${cmd}，无法展开 .${kind} 压缩的 deb 成员` : `启动 ${cmd} 失败: ${err.message}`)));
    child.once('close', (code) => resolve(code));
  });
  exited.catch(() => {});
  child.stdin.on('error', () => {}); // 读取方提前结束时 EPIPE 不是错误
  const src = fs.createReadStream(file, { start, end: end - 1 });
  src.on('error', (err) => child.stdin.destroy(err));
  src.pipe(child.stdin);
  try {
    for await (const chunk of child.stdout) yield chunk;
    const code = await exited;
    if (code !== 0) throw new InspectError(`${cmd} 以退出码 ${code} 结束: ${stderr.trim()}`);
  } finally {
    child.kill();
    src.destroy();
    child.stdout.destroy();
    child.stderr.destroy();
    child.stdin.destroy();
    // 等子进程真正退出再返回：否则 Windows 上仍被占用的句柄会拖住临时目录删除（启动失败时 exited 已被拒绝，吞掉即可）
    await exited.catch(() => {});
  }
}

/**
 * 展开 .deb：解析 ar 容器，对每个 control.tar.* / data.tar.* 成员列出条目。至少要有一个 data.tar 成员。
 * @param {{external?: (kind:string, file:string, start:number, end:number)=>AsyncIterable<Buffer>, maxBytes?: number}} [opts]
 */
export async function listDeb(file, emit, opts = {}) {
  const external = opts.external ?? ((kind, f, s, e) => externalDecompress(kind, f, s, e, opts.commands));
  const fd = fs.openSync(file, 'r');
  const members = [];
  try {
    const total = fs.fstatSync(fd).size;
    const readAt = (pos, len) => {
      const b = Buffer.alloc(len);
      if (fs.readSync(fd, b, 0, len, pos) !== len) throw new InspectError('ar 在预期位置之前结束（被截断）');
      return b;
    };
    if (total < 8 || readAt(0, 8).toString('latin1') !== '!<arch>\n') throw new InspectError('不是 ar / deb 文件');
    for (let pos = 8; pos < total; ) {
      const h = readAt(pos, 60);
      if (h.subarray(58, 60).toString('latin1') !== '`\n') throw new InspectError('ar 成员头的结束标记不合法');
      let name = h.subarray(0, 16).toString('latin1').replace(/ +$/, '');
      if (name.startsWith('#1/') || name === '//' || name === '/') throw new InspectError(`不支持的 ar 成员名 ${JSON.stringify(name)}（长名表 / BSD 扩展名）`);
      name = name.replace(/\/$/, '');
      const sizeText = h.subarray(48, 58).toString('latin1').trim();
      if (!/^[0-9]+$/.test(sizeText)) throw new InspectError(`ar 成员 ${JSON.stringify(name)} 的大小不合法`);
      const size = Number(sizeText);
      const start = pos + 60;
      if (start + size > total) throw new InspectError(`ar 成员 ${JSON.stringify(name)} 超出文件末尾（被截断）`);
      members.push({ name, start, end: start + size });
      pos = start + size + (size % 2);
    }
  } finally {
    fs.closeSync(fd);
  }
  let dataMembers = 0;
  let entries = 0;
  for (const m of members) {
    emit([m.name], []);
    const mt = /^(control|data)\.tar(?:\.([A-Za-z0-9]+))?$/.exec(m.name);
    if (!mt) continue;
    if (mt[1] === 'data') dataMembers++;
    const ext = mt[2];
    if (m.end === m.start) throw new InspectError(`deb 成员 ${JSON.stringify(m.name)} 为空`);
    let stream;
    if (ext === undefined) stream = fs.createReadStream(file, { start: m.start, end: m.end - 1 });
    else if (ext === 'gz') stream = gunzipFile(file, m.start, m.end - 1);
    else if (ext === 'xz' || ext === 'zst' || ext === 'bz2') stream = external(ext, file, m.start, m.end);
    else throw new InspectError(`不支持的 deb 成员压缩格式 ${JSON.stringify(m.name)}`);
    try {
      entries += (await scanTarStream(stream, emit, { requireTar: true, maxBytes: opts.maxBytes })).entries;
    } catch (err) {
      if (err instanceof InspectError) throw new InspectError(`${m.name}: ${err.message}`);
      throw new InspectError(`${m.name}: 读取失败: ${err.message}`);
    }
  }
  if (dataMembers === 0) throw new InspectError('deb 里没有 data.tar 成员');
  return { isTar: false, entries };
}
