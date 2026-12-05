import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

import { checkGenerated, isDirectRun } from './check-generated.mjs';
import { isolatedEnv, isolateProcessEnv } from './test-support.mjs';

// 被测模块在进程内直接 spawn git（继承 process.env），所以先把本进程环境换成隔离环境。
isolateProcessEnv();

const SCRIPT = path.join(path.dirname(fileURLToPath(import.meta.url)), 'check-generated.mjs');

// 桩生成器：模拟 buf generate，固定产出两个文件。不依赖 buf 与网络。
const STUB_GENERATOR = [
  "import fs from 'node:fs';",
  "fs.mkdirSync('gen/go', { recursive: true });",
  "fs.writeFileSync('gen/go/a.txt', 'alpha\\n');",
  "fs.writeFileSync('gen/go/b.txt', 'beta\\n');",
  '',
].join('\n');

function git(cwd, ...args) {
  const r = spawnSync('git', args, { cwd, encoding: 'utf8', env: isolatedEnv() });
  assert.equal(r.status, 0, `git ${args.join(' ')} 失败: ${r.stderr}`);
  return r.stdout;
}

/** 建一个临时 git 仓库：桩生成器与其产物 gen/go/{a,b}.txt 已提交，工作区干净。 */
function makeRepo(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-gen-test-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  git(dir, 'init', '-q');
  fs.writeFileSync(path.join(dir, 'generate.mjs'), STUB_GENERATOR);
  fs.mkdirSync(path.join(dir, 'gen/go'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'gen/go/a.txt'), 'alpha\n');
  fs.writeFileSync(path.join(dir, 'gen/go/b.txt'), 'beta\n');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-q', '-m', 'init');
  return dir;
}

const run = (dir) =>
  checkGenerated({ repoRoot: dir, genDir: 'gen', command: [process.execPath, 'generate.mjs'] });

test('入库产物与重新生成结果一致时通过', (t) => {
  const dir = makeRepo(t);
  assert.deepEqual(run(dir), []);
  // 检查结束后工作区仍是干净的，说明它没有留下副作用
  assert.equal(git(dir, 'status', '--porcelain'), '');
});

test('已跟踪的生成文件被手改（未提交）时报错，且不重新生成覆盖现场', (t) => {
  const dir = makeRepo(t);
  fs.writeFileSync(path.join(dir, 'gen/go/a.txt'), 'tampered\n');
  const errors = run(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /gen\/go\/a\.txt/);
  // 报错后手改内容必须还在：检查不能销毁待排查的现场
  assert.equal(fs.readFileSync(path.join(dir, 'gen/go/a.txt'), 'utf8'), 'tampered\n');
});

test('gen/ 下出现未跟踪的新文件时报错', (t) => {
  const dir = makeRepo(t);
  fs.writeFileSync(path.join(dir, 'gen/go/stray.txt'), 'stray\n');
  const errors = run(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /stray\.txt/);
  assert.ok(fs.existsSync(path.join(dir, 'gen/go/stray.txt')));
});

test('已提交但生成器不再产出的陈旧文件会报错', (t) => {
  const dir = makeRepo(t);
  fs.writeFileSync(path.join(dir, 'gen/go/stale.txt'), 'stale\n');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-q', '-m', 'stale');
  const errors = run(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /stale\.txt/);
});

test('已提交的产物与生成器当前输出不一致时报错', (t) => {
  const dir = makeRepo(t);
  fs.writeFileSync(path.join(dir, 'gen/go/a.txt'), 'old-output\n');
  git(dir, 'add', '-A');
  git(dir, 'commit', '-q', '-m', 'drift');
  const errors = run(dir);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /a\.txt/);
});

test('生成命令失败时报错，不把失败当作“无差异”', (t) => {
  const dir = makeRepo(t);
  const errors = checkGenerated({
    repoRoot: dir,
    genDir: 'gen',
    command: [process.execPath, '-e', 'process.exit(3)'],
  });
  assert.ok(errors.some((e) => /生成命令/.test(e)));
});

test('生成命令不存在时报错', (t) => {
  const dir = makeRepo(t);
  const errors = checkGenerated({
    repoRoot: dir,
    genDir: 'gen',
    command: ['duohelm-no-such-generator-binary'],
  });
  assert.ok(errors.some((e) => /生成命令/.test(e)));
});

test('目录不在 git 仓库内时报错（git 失败按 unknown 处理，而不是当作干净）', (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-gen-nogit-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const errors = run(dir);
  assert.ok(errors.length > 0);
});

test('命令行入口：干净时退出码 0，被篡改时退出码 1 且输出文件名', (t) => {
  const dir = makeRepo(t);
  const args = [SCRIPT, '--repo-root', dir, '--dir', 'gen', '--', process.execPath, 'generate.mjs'];
  const ok = spawnSync(process.execPath, args, { encoding: 'utf8', env: isolatedEnv() });
  assert.equal(ok.status, 0, ok.stderr);

  fs.writeFileSync(path.join(dir, 'gen/go/a.txt'), 'tampered\n');
  const bad = spawnSync(process.execPath, args, { encoding: 'utf8', env: isolatedEnv() });
  assert.equal(bad.status, 1);
  assert.match(bad.stderr, /gen\/go\/a\.txt/);
});

test('命令行入口：缺少生成命令时退出码 2', (t) => {
  const dir = makeRepo(t);
  const r = spawnSync(process.execPath, [SCRIPT, '--repo-root', dir, '--dir', 'gen'], {
    encoding: 'utf8',
    env: isolatedEnv(),
  });
  assert.equal(r.status, 2);
});

// isDirectRun 判断“本文件是否被直接执行”。判断错成 false 时脚本会静默退出 0、什么都没检查，
// 所以大小写处理要按平台单独锁定。（本机 Node 下 argv[1] 与 import.meta.url 的大小写恒一致，
// 无法靠子进程复现分歧，因此直接对纯函数传入大小写不同的路径。）
// 用当前操作系统的真实路径构造，保证在 Windows 与 Linux 上都能跑。
const swapCase = (s) => s.replace(/[a-z]/gi, (c) => (c === c.toLowerCase() ? c.toUpperCase() : c.toLowerCase()));
const FAKE = path.resolve('repo', 'scripts', 'check-generated.mjs');
const FAKE_URL = pathToFileURL(FAKE).href;

test('isDirectRun：Windows 上路径只有大小写不同也视为直接运行', () => {
  assert.notEqual(swapCase(FAKE), FAKE);
  assert.equal(isDirectRun(swapCase(FAKE), FAKE_URL, 'win32'), true);
});

test('isDirectRun：非 Windows 上大小写不同是不同文件，不视为直接运行', () => {
  assert.equal(isDirectRun(FAKE, FAKE_URL, 'linux'), true);
  assert.equal(isDirectRun(swapCase(FAKE), FAKE_URL, 'linux'), false);
});

test('isDirectRun：没有 argv[1] 或指向别的文件时为 false', () => {
  const other = path.resolve('repo', 'scripts', 'other.mjs');
  assert.equal(isDirectRun(undefined, FAKE_URL, 'linux'), false);
  assert.equal(isDirectRun(other, FAKE_URL, 'linux'), false);
  assert.equal(isDirectRun(other, FAKE_URL, 'win32'), false);
});
