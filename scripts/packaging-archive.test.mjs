/**
 * packaging/lib/archive.mjs 的离线测试：写出的 .tar.gz / .zip 必须字节可复现、结构正确，且被独立实现读回一致。
 * 独立读回用 Node 自带 zlib 手写的最小读取器（不复用被测的写入器）；另与 Go 安全解压器的互认由提交说明里的手工验证记录。
 */
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import zlib from 'node:zlib';

import { assertEntryNames, collectEntries, crc32, entryTime, tarHeader, writeTarGz, writeZip } from '../packaging/lib/archive.mjs';

function tree(t) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-pkg-archive-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const src = path.join(root, 'src');
  fs.mkdirSync(path.join(src, 'plugins', 'sim-echo'), { recursive: true });
  fs.writeFileSync(path.join(src, 'duohelm'), 'binary-bytes');
  fs.writeFileSync(path.join(src, '.duohelm-install-channel'), 'archive\n');
  fs.writeFileSync(path.join(src, 'plugins', 'sim-echo', 'a.py'), 'print("中文")\n'.repeat(500));
  fs.writeFileSync(path.join(src, 'empty.txt'), '');
  return { root, src };
}
const exec = (rel) => rel === 'duohelm';

function readTar(file) {
  const buf = zlib.gunzipSync(fs.readFileSync(file));
  const out = [];
  let off = 0;
  while (off + 512 <= buf.length) {
    const h = buf.subarray(off, off + 512);
    if (h.every((b) => b === 0)) break;
    const cstr = (a, b) => h.subarray(a, b).toString('utf8').replace(/\0.*$/s, '');
    const name = (cstr(345, 500) ? `${cstr(345, 500)}/` : '') + cstr(0, 100);
    const size = parseInt(cstr(124, 136), 8);
    let sum = 0;
    for (let i = 0; i < 512; i++) sum += i >= 148 && i < 156 ? 0x20 : h[i];
    assert.equal(parseInt(cstr(148, 154), 8), sum, `校验和 ${name}`);
    out.push({ name, type: String.fromCharCode(h[156]), mode: parseInt(cstr(100, 107), 8), size, mtime: parseInt(cstr(136, 147), 8), uid: parseInt(cstr(108, 115), 8), data: buf.subarray(off + 512, off + 512 + size) });
    off += 512 + Math.ceil(size / 512) * 512;
  }
  return out;
}

function readZip(file) {
  const buf = fs.readFileSync(file);
  const eocd = buf.lastIndexOf(Buffer.from([0x50, 0x4b, 0x05, 0x06]));
  assert.ok(eocd >= 0);
  const n = buf.readUInt16LE(eocd + 10);
  let p = buf.readUInt32LE(eocd + 16);
  const out = [];
  for (let i = 0; i < n; i++) {
    assert.equal(buf.readUInt32LE(p), 0x02014b50);
    const method = buf.readUInt16LE(p + 10), crc = buf.readUInt32LE(p + 16), csize = buf.readUInt32LE(p + 20), usize = buf.readUInt32LE(p + 24);
    const nl = buf.readUInt16LE(p + 28), attrs = buf.readUInt32LE(p + 38), lho = buf.readUInt32LE(p + 42);
    const name = buf.subarray(p + 46, p + 46 + nl).toString('utf8');
    const lnl = buf.readUInt16LE(lho + 26), lel = buf.readUInt16LE(lho + 28);
    const raw = buf.subarray(lho + 30 + lnl + lel, lho + 30 + lnl + lel + csize);
    const data = method === 8 ? zlib.inflateRawSync(raw) : raw;
    assert.equal(data.length, usize);
    assert.equal(crc32(data), crc, `CRC ${name}`);
    out.push({ name, mode: (attrs >>> 16) & 0o7777, isDir: ((attrs >>> 16) & 0o170000) === 0o040000, data, madeBy: buf.readUInt16LE(p + 4) >> 8 });
    p += 46 + nl + buf.readUInt16LE(p + 30) + buf.readUInt16LE(p + 32);
  }
  return out;
}

test('collectEntries：排序、目录先于内容、权限只有 0755 / 0644', (t) => {
  const { src } = tree(t);
  const names = collectEntries(src, 'duohelm-1.0.0-linux-amd64', { exec }).map((e) => `${e.name}:${e.mode.toString(8)}`);
  assert.deepEqual(names, [
    'duohelm-1.0.0-linux-amd64/:755',
    'duohelm-1.0.0-linux-amd64/.duohelm-install-channel:644',
    'duohelm-1.0.0-linux-amd64/duohelm:755',
    'duohelm-1.0.0-linux-amd64/empty.txt:644',
    'duohelm-1.0.0-linux-amd64/plugins/:755',
    'duohelm-1.0.0-linux-amd64/plugins/sim-echo/:755',
    'duohelm-1.0.0-linux-amd64/plugins/sim-echo/a.py:644',
  ]);
});

test('tar.gz：独立读回内容、权限、固定时间与属主一致，且两次写出字节完全相同', async (t) => {
  const { root, src } = tree(t);
  const entries = collectEntries(src, 'pkg', { exec });
  const a = path.join(root, 'a.tar.gz'), b = path.join(root, 'b.tar.gz');
  await writeTarGz(a, entries, entryTime({}));
  await writeTarGz(b, collectEntries(src, 'pkg', { exec }), entryTime({}));
  assert.deepEqual(fs.readFileSync(a), fs.readFileSync(b), '同输入必须同字节（可复现构建）');
  const got = readTar(a);
  assert.deepEqual(got.map((e) => e.name), entries.map((e) => e.name));
  const bin = got.find((e) => e.name === 'pkg/duohelm');
  assert.equal(bin.type, '0');
  assert.equal(bin.mode, 0o755);
  assert.equal(bin.data.toString(), 'binary-bytes');
  assert.equal(got.find((e) => e.name === 'pkg/').type, '5');
  assert.equal(got.find((e) => e.name === 'pkg/plugins/sim-echo/a.py').data.toString(), 'print("中文")\n'.repeat(500));
  for (const e of got) {
    assert.equal(e.mtime, 1577836800);
    assert.equal(e.uid, 0);
  }
  assert.equal(fs.readFileSync(a)[9], 0xff, 'gzip OS 字节统一，跨宿主一致');
});

test('zip：独立读回内容 / CRC / Unix 权限位一致，目录条目带斜杠，字节可复现', (t) => {
  const { root, src } = tree(t);
  const a = path.join(root, 'a.zip'), b = path.join(root, 'b.zip');
  writeZip(a, collectEntries(src, 'pkg', { exec }), entryTime({}));
  writeZip(b, collectEntries(src, 'pkg', { exec }), entryTime({}));
  assert.deepEqual(fs.readFileSync(a), fs.readFileSync(b));
  const got = readZip(a);
  const bin = got.find((e) => e.name === 'pkg/duohelm');
  assert.equal(bin.mode, 0o755);
  assert.equal(bin.madeBy, 3);
  assert.equal(bin.data.toString(), 'binary-bytes');
  assert.equal(got.find((e) => e.name === 'pkg/empty.txt').data.length, 0);
  assert.ok(got.find((e) => e.name === 'pkg/plugins/').isDir);
  assert.equal(got.find((e) => e.name === 'pkg/plugins/sim-echo/a.py').data.toString(), 'print("中文")\n'.repeat(500));
});

test('条目名校验：路径穿越、绝对路径、反斜杠、冒号、点结尾、重名与 probes/ 一律拒绝', () => {
  for (const bad of ['../x', 'a/../x', '/abs', 'a\\b', 'a:b', 'a/./b', 'a//b', 'a./b', 'a /b', 'x\u0000y', 'a/probes/b', 'Probes/x']) {
    assert.throws(() => assertEntryNames([bad]), Error, `应拒绝 ${JSON.stringify(bad)}`);
  }
  assert.throws(() => assertEntryNames(['a/B', 'a/b']), /重名/);
  assert.doesNotThrow(() => assertEntryNames(['pkg/', 'pkg/a.txt', 'pkg/.hidden']));
});

test('collectEntries：目录名不合法或树里含 probes/ 目录时拒绝，符号链接 Fail-Closed', (t) => {
  const { src } = tree(t);
  assert.throws(() => collectEntries(src, '../evil'), /顶层目录/);
  assert.throws(() => collectEntries(src, 'a/b'), /顶层目录/);
  fs.mkdirSync(path.join(src, 'probes'));
  fs.writeFileSync(path.join(src, 'probes', 'x'), 'x');
  assert.throws(() => collectEntries(src, 'pkg'), /probes/);
  fs.rmSync(path.join(src, 'probes'), { recursive: true });
  try {
    fs.symlinkSync(path.join(src, 'duohelm'), path.join(src, 'link'));
  } catch (err) {
    t.diagnostic(`本机不能创建符号链接，跳过链接用例: ${err.code}`);
    return;
  }
  assert.throws(() => collectEntries(src, 'pkg'), /符号链接/);
});

test('tar 头：超长路径用 prefix 拆分，无法表示时报错而不是截断；SOURCE_DATE_EPOCH 校验', () => {
  const long = `pkg/${'d'.repeat(60)}/${'e'.repeat(60)}/file.txt`;
  const h = tarHeader({ name: long, dir: false, mode: 0o644, size: 1 }, 0);
  assert.equal(h.subarray(345, 500).toString().replace(/\0.*$/s, ''), `pkg/${'d'.repeat(60)}/${'e'.repeat(60)}`);
  assert.equal(h.subarray(0, 100).toString().replace(/\0.*$/s, ''), 'file.txt');
  assert.throws(() => tarHeader({ name: `pkg/${'x'.repeat(300)}`, dir: false, mode: 0o644, size: 1 }, 0), /过长/);
  assert.equal(entryTime({ SOURCE_DATE_EPOCH: '1700000000' }), 1700000000);
  for (const v of ['abc', '-1', '1.5', '100']) assert.throws(() => entryTime({ SOURCE_DATE_EPOCH: v }), /SOURCE_DATE_EPOCH/);
});
