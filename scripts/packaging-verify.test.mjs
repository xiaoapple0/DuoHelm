/**
 * packaging/verify-no-probes.mjs 与 packaging/lib/inspect.mjs 的离线测试（Issue #87 P8.3b）。
 *
 * 压缩包全部由本文件里的最小构造器现场拼出（不复用被测的读取器，也不依赖系统 tar / zip / ar / xz），
 * 这样才能构造出“正常写入器不会产生”的对抗样本：藏在 pax / GNU 长名 / ustar 前缀里的名字、tar 结束标记之后的数据、
 * 中央目录与本地头不一致的 zip、注释里的假目录结束记录等。xz 解压经注入的外部解压器模拟；不联网、不读宿主配置。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import zlib from 'node:zlib';
import { fileURLToPath } from 'node:url';

import { isolatedEnv } from './test-support.mjs';
import { main, scanPaths } from '../packaging/verify-no-probes.mjs';
import { crc32 } from '../packaging/lib/archive.mjs';
import { FORBIDDEN_NAMES, assertNoForbidden, forbiddenName, forbiddenReason, forbiddenSegment, normalizeSegment } from '../packaging/lib/validate.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const SCRIPT = path.join(REPO, 'packaging', 'verify-no-probes.mjs');

function sandbox(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-verify-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

async function run(args, opts) {
  const out = [];
  const err = [];
  const code = await main(args, { out: (m) => out.push(m), err: (m) => err.push(m), opts });
  return { code, out: out.join('\n'), err: err.join('\n') };
}

// ---------------------------------------------------------------- 最小构造器

/** 一个 512 字节 tar 头。 */
function tarHdr({ name, type = '0', size = 0, linkname = '', prefix = '', magic = 'ustar\0', badSum = false }) {
  const h = Buffer.alloc(512);
  h.write(name, 0, 'utf8');
  h.write('0000644\0', 100, 'ascii');
  h.write('0000000\0', 108, 'ascii');
  h.write('0000000\0', 116, 'ascii');
  h.write(`${size.toString(8).padStart(11, '0')}\0`, 124, 'ascii');
  h.write('00000000000\0', 136, 'ascii');
  h.fill(0x20, 148, 156);
  h.write(type, 156, 'ascii');
  h.write(linkname, 157, 'utf8');
  h.write(magic, 257, 'ascii');
  h.write('00', 263, 'ascii');
  h.write(prefix, 345, 'utf8');
  let sum = 0;
  for (const b of h) sum += b;
  h.write(`${(badSum ? sum + 1 : sum).toString(8).padStart(6, '0')}\0 `, 148, 'ascii');
  return h;
}

const pad512 = (n) => Buffer.alloc((512 - (n % 512)) % 512);

/** 条目：{name, type?, data?, linkname?, prefix?, size?（覆盖头里的 size）}。 */
function tarBytes(entries, { end = true } = {}) {
  const parts = [];
  for (const e of entries) {
    const data = Buffer.from(e.data ?? '');
    parts.push(tarHdr({ ...e, size: e.size ?? data.length }));
    if (data.length) parts.push(data, pad512(data.length));
  }
  if (end) parts.push(Buffer.alloc(1024));
  return Buffer.concat(parts);
}

/** pax 扩展头条目（x）：records 是 {key: value}。 */
function paxEntry(records) {
  let body = '';
  for (const [k, v] of Object.entries(records)) {
    const rest = ` ${k}=${v}\n`;
    let len = rest.length + 1;
    while (String(len).length + rest.length !== len) len = String(len).length + rest.length;
    body += `${len}${rest}`;
  }
  return { name: 'PaxHeader', type: 'x', data: body };
}

function writeTarGzFile(dir, name, entries, opts) {
  const f = path.join(dir, name);
  fs.writeFileSync(f, zlib.gzipSync(tarBytes(entries, opts)));
  return f;
}

/** 手工 zip（只用 stored）：条目 {name, data?, extra?, localName?, localExtra?, flags?}。comment 与 trailer 用于构造歧义。 */
function zipBytes(entries, { comment = Buffer.alloc(0) } = {}) {
  const locals = [];
  const centrals = [];
  let pos = 0;
  for (const e of entries) {
    const data = Buffer.from(e.data ?? '');
    const name = Buffer.from(e.name, 'utf8');
    const lname = Buffer.from(e.localName ?? e.name, 'utf8');
    const lextra = e.localExtra ?? Buffer.alloc(0);
    const extra = e.extra ?? Buffer.alloc(0);
    const crc = crc32(data);
    const lh = Buffer.alloc(30);
    lh.writeUInt32LE(0x04034b50, 0);
    lh.writeUInt16LE(20, 4);
    lh.writeUInt16LE(e.flags ?? 0x0800, 6);
    lh.writeUInt32LE(crc, 14);
    lh.writeUInt32LE(data.length, 18);
    lh.writeUInt32LE(data.length, 22);
    lh.writeUInt16LE(lname.length, 26);
    lh.writeUInt16LE(lextra.length, 28);
    const local = Buffer.concat([lh, lname, lextra, data]);
    const ch = Buffer.alloc(46);
    ch.writeUInt32LE(0x02014b50, 0);
    ch.writeUInt16LE(20, 4);
    ch.writeUInt16LE(20, 6);
    ch.writeUInt16LE(e.flags ?? 0x0800, 8);
    ch.writeUInt32LE(crc, 16);
    ch.writeUInt32LE(data.length, 20);
    ch.writeUInt32LE(data.length, 24);
    ch.writeUInt16LE(name.length, 28);
    ch.writeUInt16LE(extra.length, 30);
    ch.writeUInt32LE(pos, 42);
    centrals.push(Buffer.concat([ch, name, extra]));
    locals.push(local);
    pos += local.length;
  }
  const cd = Buffer.concat(centrals);
  const eocd = Buffer.alloc(22);
  eocd.writeUInt32LE(0x06054b50, 0);
  eocd.writeUInt16LE(entries.length, 8);
  eocd.writeUInt16LE(entries.length, 10);
  eocd.writeUInt32LE(cd.length, 12);
  eocd.writeUInt32LE(pos, 16);
  eocd.writeUInt16LE(comment.length, 20);
  return Buffer.concat([...locals, cd, eocd, comment]);
}

/** Info-ZIP Unicode Path 扩展字段（0x7075）。 */
function unicodePathExtra(name) {
  const n = Buffer.from(name, 'utf8');
  const b = Buffer.alloc(4 + 5 + n.length);
  b.writeUInt16LE(0x7075, 0);
  b.writeUInt16LE(5 + n.length, 2);
  b[4] = 1;
  n.copy(b, 9);
  return b;
}

/** ar 容器（deb）。 */
function arBytes(members) {
  const parts = [Buffer.from('!<arch>\n')];
  for (const m of members) {
    const data = Buffer.from(m.data);
    const h = Buffer.alloc(60, 0x20);
    h.write(`${m.name}/`, 0, 'latin1');
    h.write(String(data.length), 48, 'latin1');
    h.write('`\n', 58, 'latin1');
    parts.push(h, data);
    if (data.length % 2) parts.push(Buffer.from('\n'));
  }
  return Buffer.concat(parts);
}

const cleanTarEntries = [
  { name: 'duohelm-1.0.0/', type: '5' },
  { name: 'duohelm-1.0.0/duohelm', data: 'bin' },
  { name: 'duohelm-1.0.0/plugins/sim-echo/a.py', data: 'x' },
];

function debFile(dir, name, tarEntries, { dataExt = 'gz', control = true, dataName } = {}) {
  const dataTar = tarBytes(tarEntries);
  const members = [{ name: 'debian-binary', data: '2.0\n' }];
  if (control) members.push({ name: 'control.tar.gz', data: zlib.gzipSync(tarBytes([{ name: './control', data: 'Package: x\n' }])) });
  members.push({ name: dataName ?? `data.tar.${dataExt}`, data: dataExt === 'gz' ? zlib.gzipSync(dataTar) : dataTar });
  const f = path.join(dir, name);
  fs.writeFileSync(f, arBytes(members));
  return f;
}

// ---------------------------------------------------------------- 判定口径

test('禁入判定：probes 路径段与探针 / 发布方工具名，大小写、分隔符、末尾点与空格、流后缀都不能绕过', () => {
  for (const p of ['probes/x', 'a/Probes/b', 'PROBES\\x', 'a\\probes', 'probes.', 'probes /x', 'a/probes../b', 'probes:stream/x', 'x/probes ./y']) {
    assert.ok(forbiddenSegment(p), `应拒绝 ${JSON.stringify(p)}`);
  }
  for (const p of ['duohelm-sign', 'bin/duohelm-sign.exe', 'DuoHelm-Sign.EXE', 'a/mock-daemon', 'check72.exe', 'p7-desktop-shell', 'x\\p3-secret-store.exe', 'duohelm-sign.exe.', 'duohelm-sign ']) {
    assert.ok(forbiddenName(p), `应拒绝 ${JSON.stringify(p)}`);
    assert.ok(forbiddenReason(p));
  }
  // 只按整段匹配，相似名字不误伤
  for (const p of ['probes-not/x', 'myprobes/x', 'duohelm-signer', 'duohelm-sign.txt', 'check7', 'plugins/sim-echo/a.py', 'duohelm', 'duohelm-gateway.exe', 'shell']) {
    assert.equal(forbiddenReason(p), null, `不应拒绝 ${JSON.stringify(p)}`);
  }
  assert.equal(normalizeSegment('Probes. .'), 'probes');
  assert.throws(() => assertNoForbidden(['a/b', 'bin/duohelm-sign.exe']), /duohelm-sign/);
  assert.throws(() => assertNoForbidden(['a/b', 'c/probes ']), /probes/);
});

test('FORBIDDEN_NAMES 覆盖 probes/ 下每个探针模块、p7 的检查程序与 internal/update/cmd 下的每个命令（新增后必须登记）', () => {
  const names = new Set(FORBIDDEN_NAMES);
  const probesDir = path.join(REPO, 'probes');
  const modules = fs.readdirSync(probesDir, { withFileTypes: true }).filter((d) => d.isDirectory()).map((d) => d.name);
  assert.ok(modules.length >= 7, `应枚举到 probes/ 下的探针模块，实际 ${modules}`);
  for (const m of modules) assert.ok(names.has(m), `探针模块 probes/${m} 没有登记到 FORBIDDEN_NAMES`);
  const cmdDir = path.join(probesDir, 'p7-desktop-shell', 'cmd');
  const cmds = fs.readdirSync(cmdDir, { withFileTypes: true }).filter((d) => d.isDirectory()).map((d) => d.name);
  assert.ok(cmds.includes('check72'));
  // shell 名字太泛（见 validate.mjs 的说明），由 probes/ 路径段覆盖
  for (const c of cmds.filter((x) => x !== 'shell')) assert.ok(names.has(c), `p7 的程序 ${c} 没有登记到 FORBIDDEN_NAMES`);
  const signCmds = fs.readdirSync(path.join(REPO, 'internal', 'update', 'cmd'), { withFileTypes: true }).filter((d) => d.isDirectory()).map((d) => d.name);
  assert.ok(signCmds.includes('duohelm-sign'));
  for (const c of signCmds) assert.ok(names.has(c), `internal/update/cmd/${c} 没有登记到 FORBIDDEN_NAMES`);
});

const ELTDX_NAMES = [
  'plugins/eltdx/duohelm.toml',
  'plugins/Eltdx/x',
  'plugins\\ELTDX\\x',
  'x/duohelm_eltdx/__init__.py',
  'x/DuoHelm.Eltdx/a',
  'x/duohelm--eltdx/a',
  'wheels/eltdx-3.4.3-cp310-abi3-win_amd64.whl',
  'wheels/duohelm_eltdx-0.1.0-py3-none-any.whl',
  'wheels/eltdx-3.4.3.tar.gz',
  'site-packages/eltdx-3.4.3.dist-info/METADATA',
  'site-packages/eltdx/_native.pyd',
  'a/eltdx./b',
  'a/eltdx /b',
  'a/eltdx:stream',
  'a/eltdx_extra',
];

test('禁入判定：eltdx 的目录、入口包、wheel、源码包与 dist-info 都被拒绝，大小写与分隔符变体不能绕过', () => {
  for (const p of ELTDX_NAMES) {
    assert.match(forbiddenReason(p) ?? '', /eltdx 只许个人使用，不得随包分发/, `应拒绝 ${JSON.stringify(p)}`);
    assert.throws(() => assertNoForbidden(['a/b', p]), /eltdx 只许个人使用/);
  }
  for (const p of ['myeltdx/x', 'eltdxs/x', 'x/eltdx2', 'x/my-eltdx-3.4.3.whl', 'x/duohelm-eltdxs', 'plugins/sim-echo/a.py']) {
    assert.equal(forbiddenReason(p), null, `不应拒绝 ${JSON.stringify(p)}`);
  }
});

test('目录与压缩包里的 eltdx 都被发现，相似名字不误伤', async (t) => {
  const dir = sandbox(t);
  const root = path.join(dir, 'out');
  fs.mkdirSync(path.join(root, 'wheels'), { recursive: true });
  fs.writeFileSync(path.join(root, 'wheels', 'myeltdx-1.0-py3-none-any.txt'), 'x');
  assert.equal((await run([root])).code, 0);
  fs.writeFileSync(path.join(root, 'wheels', 'eltdx-3.4.3-cp310-abi3-win_amd64.whl'), zipBytes([{ name: 'a', data: 'x' }]));
  const bad = await run([root]);
  assert.equal(bad.code, 1);
  assert.match(bad.err, /FORBIDDEN: .*eltdx-3\.4\.3.*只许个人使用/);

  const zip = path.join(dir, 'bad.zip');
  fs.writeFileSync(zip, zipBytes([{ name: 'duohelm-1.0.0/plugins/eltdx/duohelm.toml', data: 'x' }]));
  assert.equal((await run([zip])).code, 1);
  const tar = writeTarGzFile(dir, 'bad.tar.gz', [{ name: 'duohelm-1.0.0/lib/eltdx-3.4.3.dist-info/METADATA', data: 'x' }]);
  assert.equal((await run([tar])).code, 1);
});

// ---------------------------------------------------------------- 目录

test('干净的目录通过；放入假 probes/x 必须以退出码 1 失败并指出条目（Red-before-Green 的核心用例）', async (t) => {
  const dir = sandbox(t);
  fs.mkdirSync(path.join(dir, 'plugins', 'sim-echo'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'duohelm'), 'bin');
  fs.writeFileSync(path.join(dir, 'plugins', 'sim-echo', 'a.py'), 'x');
  const ok = await run([dir]);
  assert.equal(ok.code, 0, ok.err);
  assert.match(ok.out, /PASS/);

  fs.mkdirSync(path.join(dir, 'probes'));
  fs.writeFileSync(path.join(dir, 'probes', 'x'), 'fake');
  const bad = await run([dir]);
  assert.equal(bad.code, 1);
  assert.match(bad.err, /FORBIDDEN: .*probes/);
  assert.match(bad.err, /FAIL/);
});

test('目录里的探针二进制名、duohelm-sign（含 .exe）与深层 Probes 目录都被发现；根目录自身的名字不算', async (t) => {
  const dir = sandbox(t);
  const root = path.join(dir, 'probes-work', 'out'); // 根路径里的 probes-work 与根的名字无关
  fs.mkdirSync(path.join(root, 'bin'), { recursive: true });
  fs.writeFileSync(path.join(root, 'bin', 'DuoHelm-Sign.exe'), 'x');
  fs.writeFileSync(path.join(root, 'bin', 'mock-daemon'), 'x');
  fs.mkdirSync(path.join(root, 'a', 'b', 'Probes '), { recursive: true });
  const r = await run([root]);
  assert.equal(r.code, 1);
  assert.equal((r.err.match(/FORBIDDEN/g) ?? []).length, 3, r.err);
  assert.match(r.err, /DuoHelm-Sign\.exe/);
  assert.match(r.err, /mock-daemon/);
  assert.match(r.err, /Probes /);
});

test('目录里指向 probes/ 的符号链接被发现，且不跟随链接', async (t) => {
  const dir = sandbox(t);
  fs.writeFileSync(path.join(dir, 'a'), 'x');
  try {
    fs.symlinkSync('../probes/p1', path.join(dir, 'link'));
  } catch (e) {
    t.skip(`本机不能创建符号链接: ${e.code}`);
    return;
  }
  const r = await run([dir]);
  assert.equal(r.code, 1);
  assert.match(r.err, /链接目标/);
});

test('空目录、不存在的路径、没有参数、未知选项都是退出码 2（什么都没测到不是通过）', async (t) => {
  const dir = sandbox(t);
  fs.mkdirSync(path.join(dir, 'empty'));
  assert.equal((await run([path.join(dir, 'empty')])).code, 2);
  assert.equal((await run([path.join(dir, 'nope')])).code, 2);
  assert.equal((await run([])).code, 2);
  assert.equal((await run(['--bogus', dir])).code, 2);
});

test('目录里嗅探到的压缩包（含改了名的 tar.gz、.whl）会展开；不是 tar 的 gzip 与普通文件不误报', async (t) => {
  const dir = sandbox(t);
  writeTarGzFile(dir, 'renamed.bin', [...cleanTarEntries, { name: 'x/probes/y', data: 'p' }]);
  fs.writeFileSync(path.join(dir, 'pkg-1.0-py3-none-any.whl'), zipBytes([{ name: 'pkg/__init__.py', data: 'x' }, { name: 'probes/z.py', data: 'x' }]));
  fs.writeFileSync(path.join(dir, 'notes.txt.gz'), zlib.gzipSync('just text, not a tar'));
  fs.writeFileSync(path.join(dir, 'data.bin'), Buffer.from([1, 2, 3]));
  const r = await run([dir]);
  assert.equal(r.code, 1, r.err);
  assert.match(r.err, /renamed\.bin.*x\/probes\/y/);
  assert.match(r.err, /whl.*probes\/z\.py/);
  assert.equal((r.err.match(/FORBIDDEN/g) ?? []).length, 2, r.err);
  assert.doesNotMatch(r.err, /notes\.txt\.gz/);
  assert.doesNotMatch(r.err, /ERROR/);
});

test('目录里的安装包（-setup.exe / .dmg / .AppImage）只检查文件名并打印 NOTE；单独作为参数传入则拒绝', async (t) => {
  const dir = sandbox(t);
  fs.writeFileSync(path.join(dir, 'duohelm-desktop-1.0.0-windows-amd64-setup.exe'), 'MZ');
  fs.writeFileSync(path.join(dir, 'a.txt'), 'x');
  const r = await run([dir]);
  assert.equal(r.code, 0, r.err);
  assert.match(r.err, /NOTE:.*setup\.exe/);
  const single = await run([path.join(dir, 'duohelm-desktop-1.0.0-windows-amd64-setup.exe')]);
  assert.equal(single.code, 2);
  assert.match(single.err, /无法展开的安装包/);
  const unknown = await run([path.join(dir, 'a.txt')]);
  assert.equal(unknown.code, 2);
});

// ---------------------------------------------------------------- tar.gz

test('tar.gz：干净通过；任何位置的 probes/ 路径段与链接目标都被发现', async (t) => {
  const dir = sandbox(t);
  assert.equal((await run([writeTarGzFile(dir, 'ok.tar.gz', cleanTarEntries)])).code, 0);
  const bad = writeTarGzFile(dir, 'bad.tar.gz', [...cleanTarEntries, { name: 'duohelm-1.0.0/probes/x', data: 'p' }]);
  const r = await run([bad]);
  assert.equal(r.code, 1);
  assert.match(r.err, /duohelm-1\.0\.0\/probes\/x/);
  const link = writeTarGzFile(dir, 'link.tgz', [...cleanTarEntries, { name: 'duohelm-1.0.0/l', type: '2', linkname: '../probes/p1' }]);
  const rl = await run([link]);
  assert.equal(rl.code, 1);
  assert.match(rl.err, /链接目标/);
  const hard = writeTarGzFile(dir, 'hard.tar.gz', [...cleanTarEntries, { name: 'duohelm-1.0.0/h', type: '1', linkname: 'duohelm-1.0.0/mock-daemon' }]);
  assert.equal((await run([hard])).code, 1);
});

test('tar.gz：ustar 前缀、pax path、GNU 长名里藏的名字都被发现', async (t) => {
  const dir = sandbox(t);
  const viaPrefix = writeTarGzFile(dir, 'prefix.tar.gz', [{ name: 'x', prefix: 'a/probes', data: 'p' }]);
  assert.equal((await run([viaPrefix])).code, 1);
  const viaPax = writeTarGzFile(dir, 'pax.tar.gz', [paxEntry({ path: 'top/probes/x' }), { name: 'innocent', data: 'p' }]);
  const r = await run([viaPax]);
  assert.equal(r.code, 1);
  assert.match(r.err, /top\/probes\/x/);
  const viaPaxLink = writeTarGzFile(dir, 'paxlink.tar.gz', [paxEntry({ linkpath: 'probes/x' }), { name: 'l', type: '2' }]);
  assert.equal((await run([viaPaxLink])).code, 1);
  const viaGlobal = writeTarGzFile(dir, 'global.tar.gz', [{ ...paxEntry({ path: 'probes/g' }), type: 'g' }, { name: 'a', data: 'p' }]);
  assert.equal((await run([viaGlobal])).code, 1);
  const viaLong = writeTarGzFile(dir, 'long.tar.gz', [{ name: '././@LongLink', type: 'L', data: 'deep/probes/x\0' }, { name: 'short', data: 'p' }]);
  assert.equal((await run([viaLong])).code, 1);
  // pax 的 size 覆盖头里的 size：必须按它跳过数据，否则会把后面的条目读错位
  const payload = 'x'.repeat(2000);
  const viaPaxSize = writeTarGzFile(dir, 'paxsize.tar.gz', [paxEntry({ size: String(payload.length) }), { name: 'big', data: payload, size: 0 }, { name: 'after/probes/y', data: 'p' }]);
  assert.equal((await run([viaPaxSize])).code, 1);
});

test('tar.gz：对抗性或损坏的结构一律是退出码 2，不会静默通过', async (t) => {
  const dir = sandbox(t);
  const cases = {
    // 目录条目带非零 size：GNU tar 不跳过数据，库实现会跳过——数据里可以藏一个真实的头
    'dirsize.tar.gz': [{ name: 'd/', type: '5', size: 512, data: tarHdr({ name: 'probes/x' }) }],
    'linksize.tar.gz': [{ name: 'l', type: '2', linkname: 'a', size: 512, data: Buffer.alloc(512) }],
    'sparse.tar.gz': [{ name: 's', type: 'S', data: 'x' }],
    'badsum.tar.gz': [{ name: 'a', badSum: true, data: 'x' }],
    'paxbad.tar.gz': [{ name: 'PaxHeader', type: 'x', data: 'garbage without length' }],
  };
  for (const [name, entries] of Object.entries(cases)) {
    const r = await run([writeTarGzFile(dir, name, entries)]);
    assert.equal(r.code, 2, `${name}: ${r.err}`);
  }
  // 结束标记之后还有数据：按 --ignore-zeros 读取的实现会读出 probes/x
  const hidden = path.join(dir, 'hidden.tar.gz');
  fs.writeFileSync(hidden, zlib.gzipSync(Buffer.concat([tarBytes(cleanTarEntries), tarBytes([{ name: 'probes/x', data: 'p' }])])));
  const rh = await run([hidden]);
  assert.equal(rh.code, 2);
  assert.match(rh.err, /结束标记之后/);
  // 结束标记之后只有零填充是正常的
  const padded = path.join(dir, 'padded.tar.gz');
  fs.writeFileSync(padded, zlib.gzipSync(Buffer.concat([tarBytes(cleanTarEntries), Buffer.alloc(8192)])));
  assert.equal((await run([padded])).code, 0);
  // 截断的 gzip、不是 gzip 的 .tar.gz、空文件
  const whole = zlib.gzipSync(tarBytes([...cleanTarEntries, { name: 'big', data: 'z'.repeat(100000) }]));
  fs.writeFileSync(path.join(dir, 'cut.tar.gz'), whole.subarray(0, whole.length - 40));
  assert.equal((await run([path.join(dir, 'cut.tar.gz')])).code, 2);
  fs.writeFileSync(path.join(dir, 'fake.tar.gz'), 'not gzip at all');
  assert.equal((await run([path.join(dir, 'fake.tar.gz')])).code, 2);
  fs.writeFileSync(path.join(dir, 'empty.tar.gz'), zlib.gzipSync(Buffer.alloc(0)));
  assert.equal((await run([path.join(dir, 'empty.tar.gz')])).code, 2);
  fs.writeFileSync(path.join(dir, 'text.tar.gz'), zlib.gzipSync('plain text, not tar'));
  assert.equal((await run([path.join(dir, 'text.tar.gz')])).code, 2);
  // 解压后超过字节上限（压缩炸弹）
  const bomb = writeTarGzFile(dir, 'bomb.tar.gz', [{ name: 'z', data: Buffer.alloc(1 << 20) }]);
  const rb = await run([bomb], { maxBytes: 64 * 1024 });
  assert.equal(rb.code, 2);
  assert.match(rb.err, /上限/);
});

// ---------------------------------------------------------------- zip

test('zip：干净通过；条目名、反斜杠路径与 Unicode Path 扩展里的 probes 都被发现', async (t) => {
  const dir = sandbox(t);
  const w = (name, entries, opts) => {
    const f = path.join(dir, name);
    fs.writeFileSync(f, zipBytes(entries, opts));
    return f;
  };
  assert.equal((await run([w('ok.zip', [{ name: 'duohelm-1.0.0/duohelm.exe', data: 'x' }])])).code, 0);
  assert.equal((await run([w('bad.zip', [{ name: 'duohelm-1.0.0/probes/x', data: 'x' }])])).code, 1);
  assert.equal((await run([w('bs.zip', [{ name: 'a\\Probes\\x', data: 'x' }])])).code, 1);
  assert.equal((await run([w('sign.zip', [{ name: 'a/duohelm-sign.exe', data: 'x' }])])).code, 1);
  // 头里是无害的名字，Unicode Path 扩展给出另一个名字（识别该扩展的解包器会用它）
  const u = unicodePathExtra('probes/x');
  assert.equal((await run([w('uni.zip', [{ name: 'innocent', data: 'x', extra: u, localExtra: u }])])).code, 1);
  // 未声明 UTF-8 的高位字节名：UTF-8 与 Latin-1 两种解读都检查（这里两者都不含 probes，只验证不崩溃且通过）
  assert.equal((await run([w('latin.zip', [{ name: 'café/x', data: 'x', flags: 0 }])])).code, 0);
});

test('zip：中央目录与本地头不一致、假目录结束记录、zip64、截断、前置数据一律是退出码 2', async (t) => {
  const dir = sandbox(t);
  const w = (name, buf) => {
    const f = path.join(dir, name);
    fs.writeFileSync(f, buf);
    return f;
  };
  // 中央目录说 okayyy/x，本地头说 probes/x（流式解压的实现读本地头）
  const mismatch = await run([w('mismatch.zip', zipBytes([{ name: 'okayyy/x', localName: 'probes/x', data: 'x' }]))]);
  assert.equal(mismatch.code, 2);
  assert.match(mismatch.err, /本地头/);
  // 注释里藏一个假的目录结束记录，使两个记录都“落在文件末尾”
  const fake = zipBytes([{ name: 'probes/x', data: 'x' }]);
  const hidden = zipBytes([{ name: 'ok/x', data: 'x' }]);
  const eocdFake = fake.subarray(fake.length - 22);
  const withComment = zipBytes([{ name: 'ok/x', data: 'x' }], { comment: eocdFake });
  assert.ok(hidden.length < withComment.length);
  const amb = await run([w('ambiguous.zip', withComment)]);
  assert.equal(amb.code, 2);
  assert.match(amb.err, /多个/);
  // zip64 标记
  const z64 = zipBytes([{ name: 'a', data: 'x' }]);
  z64.writeUInt32LE(0xffffffff, z64.length - 22 + 16);
  assert.equal((await run([w('z64.zip', z64)])).code, 2);
  // 截断与前置数据
  const good = zipBytes([{ name: 'a/b', data: 'x'.repeat(100) }]);
  assert.equal((await run([w('cut.zip', good.subarray(0, good.length - 30))])).code, 2);
  assert.equal((await run([w('prefixed.zip', Buffer.concat([Buffer.from('#!/bin/sh\n'), good]))])).code, 2);
  assert.equal((await run([w('trailing.zip', Buffer.concat([good, Buffer.from('junk')]))])).code, 2);
  // 扩展名是 .zip 但不是 zip
  assert.equal((await run([w('fake.zip', Buffer.from('not a zip file at all, definitely not')) ])).code, 2);
});

// ---------------------------------------------------------------- deb

test('deb：control.tar 与 data.tar 都被展开；probes/ 与 duohelm-sign 被发现；符号链接（/usr/bin/duohelm）不误报', async (t) => {
  const dir = sandbox(t);
  const okEntries = [
    { name: './usr/lib/duohelm/duohelm', data: 'bin' },
    { name: './usr/bin/duohelm', type: '2', linkname: '/usr/lib/duohelm/duohelm' },
  ];
  const ok = await run([debFile(dir, 'ok.deb', okEntries)]);
  assert.equal(ok.code, 0, ok.err);
  assert.match(ok.out, /展开 1 个压缩包/);
  assert.equal((await run([debFile(dir, 'bad.deb', [...okEntries, { name: './usr/lib/duohelm/probes/x', data: 'p' }])])).code, 1);
  assert.equal((await run([debFile(dir, 'sign.deb', [...okEntries, { name: './usr/lib/duohelm/duohelm-sign', data: 'p' }])])).code, 1);
  // 未压缩的 data.tar
  assert.equal((await run([debFile(dir, 'plain.deb', [...okEntries, { name: './probes/x', data: 'p' }], { dataExt: '' , dataName: 'data.tar' })])).code, 1);
});

test('deb：xz 经外部解压器展开（注入）；命令缺失、非零退出、没有 data.tar、截断都是退出码 2', async (t) => {
  const dir = sandbox(t);
  const entries = [{ name: './usr/lib/duohelm/duohelm', data: 'bin' }, { name: './probes/x', data: 'p' }];
  // data.tar.xz 的成员内容在测试里实际是 gzip；注入的“xz”按 gzip 解开，以便离线验证调用链与参数
  const xzFile = debFile(dir, 'xz.deb', entries, { dataExt: 'gz', dataName: 'data.tar.xz' });
  const calls = [];
  const fakeXz = async function* (kind, file, start, end) {
    calls.push(kind);
    yield zlib.gunzipSync(fs.readFileSync(file).subarray(start, end));
  };
  const r = await run([xzFile], { external: fakeXz });
  assert.equal(r.code, 1, r.err);
  assert.deepEqual(calls, ['xz']);
  // 默认外部解压：命令不存在时给出明确错误而不是当作通过
  const missing = await run([xzFile], { commands: { xz: 'duohelm-no-such-xz-binary' } });
  assert.equal(missing.code, 2);
  assert.match(missing.err, /找不到 duohelm-no-such-xz-binary/);
  // 外部命令非零退出
  const failing = await run([xzFile], {
    external: async function* () {
      yield tarBytes([{ name: 'a', data: 'x' }]).subarray(0, 512);
      throw new (await import('../packaging/lib/inspect.mjs')).InspectError('xz 以退出码 1 结束: corrupt');
    },
  });
  assert.equal(failing.code, 2);
  // 没有 data.tar 成员、截断、不是 ar
  const noData = path.join(dir, 'nodata.deb');
  fs.writeFileSync(noData, arBytes([{ name: 'debian-binary', data: '2.0\n' }, { name: 'control.tar.gz', data: zlib.gzipSync(tarBytes([{ name: './control', data: 'x' }])) }]));
  assert.equal((await run([noData])).code, 2);
  const good = fs.readFileSync(debFile(dir, 'good.deb', entries.slice(0, 1)));
  fs.writeFileSync(path.join(dir, 'cut.deb'), good.subarray(0, good.length - 20));
  assert.equal((await run([path.join(dir, 'cut.deb')])).code, 2);
  fs.writeFileSync(path.join(dir, 'fake.deb'), 'not an ar archive');
  assert.equal((await run([path.join(dir, 'fake.deb')])).code, 2);
});

// ---------------------------------------------------------------- 真实进程

test('命令行入口：退出码 0 / 1 / 2 经真实 node 进程返回', (t) => {
  const dir = sandbox(t);
  const clean = path.join(dir, 'clean');
  fs.mkdirSync(clean);
  fs.writeFileSync(path.join(clean, 'duohelm'), 'x');
  const exec = (...args) => spawnSync(process.execPath, [SCRIPT, ...args], { encoding: 'utf8', env: isolatedEnv(), cwd: dir });
  assert.equal(exec(clean).status, 0);
  fs.mkdirSync(path.join(clean, 'probes'));
  fs.writeFileSync(path.join(clean, 'probes', 'x'), 'x');
  const bad = exec(clean);
  assert.equal(bad.status, 1);
  assert.match(bad.stderr, /FORBIDDEN/);
  assert.equal(exec(path.join(dir, 'missing')).status, 2);
  assert.equal(exec().status, 2);
});

test('构建产物的真实写入器：scanPaths 能读回 archive.mjs 写出的 .tar.gz 与 .zip，并发现手工塞进去的 probes/', async (t) => {
  const { writeTarGz, writeZip } = await import('../packaging/lib/archive.mjs');
  const dir = sandbox(t);
  const src = path.join(dir, 'src');
  fs.mkdirSync(src);
  fs.writeFileSync(path.join(src, 'duohelm'), 'bin');
  const entries = [
    { name: 'duohelm-1.0.0/', dir: true, mode: 0o755, size: 0 },
    { name: 'duohelm-1.0.0/duohelm', dir: false, mode: 0o755, size: 3, file: path.join(src, 'duohelm') },
  ];
  const bad = [...entries, { name: 'duohelm-1.0.0/probes/x', dir: false, mode: 0o644, size: 3, file: path.join(src, 'duohelm') }];
  await writeTarGz(path.join(dir, 'ok.tar.gz'), entries);
  writeZip(path.join(dir, 'ok.zip'), entries);
  await writeTarGz(path.join(dir, 'bad.tar.gz'), bad);
  writeZip(path.join(dir, 'bad.zip'), bad);
  for (const n of ['ok.tar.gz', 'ok.zip']) {
    const r = await scanPaths([path.join(dir, n)]);
    assert.deepEqual([r.violations.length, r.errors.length, r.entries], [0, 0, 3], n); // 文件名 + 两个条目
  }
  for (const n of ['bad.tar.gz', 'bad.zip']) {
    const r = await scanPaths([path.join(dir, n)]);
    assert.equal(r.violations.length, 1, n);
    assert.equal(r.violations[0].entry, 'duohelm-1.0.0/probes/x');
  }
});

// ---------------------------------------------------------------- 上游清理与入口判断（审核 #1 / #2 阻塞项）

/** 产出若干块后挂起的上游；记录 finally 是否被执行（模拟 externalDecompress 的 child.kill / src.destroy）。 */
function trackedSource(state, chunks) {
  return (async function* () {
    state.started = true;
    try {
      for (const c of chunks) yield c;
      await new Promise(() => {}); // 之后永不结束：只有被 return() 才能走到 finally
    } finally {
      state.cleaned = true;
    }
  })();
}

test('scanTarStream：超过 maxBytes、头校验和错误、非 tar 的 gzip 提前返回时，都会关闭上游（子进程与文件流不泄漏）', async () => {
  const { InspectError, scanTarStream } = await import('../packaging/lib/inspect.mjs');
  const good = tarBytes([{ name: 'a', data: 'x' }]);

  const over = {};
  await assert.rejects(scanTarStream(trackedSource(over, [good]), () => {}, { maxBytes: 600 }), InspectError);
  assert.equal(over.cleaned, true, 'maxBytes 超限后上游 finally 必须执行');

  const bad = {};
  const badHdr = tarHdr({ name: 'a', badSum: true });
  await assert.rejects(scanTarStream(trackedSource(bad, [Buffer.concat([good.subarray(0, 1024), badHdr])]), () => {}), InspectError);
  assert.equal(bad.cleaned, true, '头校验和错误后上游 finally 必须执行');

  const notTar = {};
  const r = await scanTarStream(trackedSource(notTar, [Buffer.alloc(512, 0x41)]), () => {}, { requireTar: false });
  assert.equal(r.isTar, false);
  assert.equal(notTar.cleaned, true, '识别出不是 tar 而提前返回后上游 finally 必须执行');
});

test('deb：data.tar.xz 的外部解压在扫描中途失败时，注入的解压器清理逻辑实际执行', async (t) => {
  const dir = sandbox(t);
  const state = {};
  const file = debFile(dir, 'xz.deb', [{ name: './a', data: 'x' }], { dataExt: 'gz', dataName: 'data.tar.xz' });
  const r = await run([file], {
    // 第二个头的校验和错误：control.tar.gz 正常通过，data.tar.xz 在扫描中途抛 InspectError
    external: () => trackedSource(state, [tarBytes([{ name: './a', data: 'x' }], { end: false }), tarHdr({ name: 'b', badSum: true })]),
  });
  assert.equal(r.code, 2, r.err);
  assert.equal(state.cleaned, true);
});

test('isDirectRun：Windows 上路径只有大小写不同也视为直接运行；其他平台区分大小写', async () => {
  const { isDirectRun } = await import('../packaging/lib/direct-run.mjs');
  const url = 'file:///C:/Repo/packaging/verify-no-probes.mjs';
  const real = fileURLToPath(url);
  const swapped = real.replace(/[A-Za-z]/g, (c) => (c === c.toLowerCase() ? c.toUpperCase() : c.toLowerCase()));
  assert.equal(isDirectRun(url, real, 'win32'), true);
  assert.equal(isDirectRun(url, swapped, 'win32'), true);
  assert.equal(isDirectRun(url, undefined, 'win32'), false);
  assert.equal(isDirectRun(url, path.join(path.dirname(real), 'other.mjs'), 'win32'), false);
  assert.equal(isDirectRun(url, real, 'linux'), true);
  assert.equal(isDirectRun(url, swapped, 'linux'), swapped === real);
});

// 同一行内 process.argv[1] 与 === 并排：手写入口比较的特征
const ARGV1_COMPARE = /process\.argv\[1\].*===|===.*process\.argv\[1\]/;

test('packaging/ 下所有 CLI 入口都经 isDirectRun 判断，不得再手写大小写敏感的 argv[1] 比较（同类点排查）', () => {
  const offenders = [];
  const walk = (d) => {
    for (const e of fs.readdirSync(d, { withFileTypes: true })) {
      const p = path.join(d, e.name);
      if (e.isDirectory()) walk(p);
      else if (e.name.endsWith('.mjs') && ARGV1_COMPARE.test(fs.readFileSync(p, 'utf8'))) offenders.push(path.relative(REPO, p));
    }
  };
  walk(path.join(REPO, 'packaging'));
  assert.deepEqual(offenders, []);
});
