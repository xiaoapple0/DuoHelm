/**
 * CLI 入口判断（scripts/lib/direct-run.mjs）的回归测试。
 *
 * 判断错成“不是直接运行”时，脚本主流程整段跳过、进程静默退出 0，守卫等于放行。Node 默认把 ESM 主模块解析为
 * 真实路径，argv[1] 却保留调用时的联接 / 符号链接路径，所以这里经链接真实启动每个入口并核对退出码与 stderr。
 * 链接只指向临时目录里的副本，不指向真实仓库。
 */
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

import { isolatedEnv } from './test-support.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

/** 全部 CLI 入口：不做任何实际工作就能确认主流程执行了的参数、退出码与 stderr。 */
const ENTRIES = [
  { script: 'scripts/check-commit-messages.mjs', status: 2, stderr: /Usage:/ },
  { script: 'scripts/nightly-audit.mjs', status: 2, stderr: /Usage:/ },
  { script: 'scripts/check-generated.mjs', status: 2, stderr: /用法/ },
  { script: 'scripts/main-ci-scope.mjs', status: 2, stderr: /用法/ },
  { script: 'scripts/generate-proto.mjs', status: 2, stderr: /用法/ },
  // 不能用空参数：会真的调用 git 与 go list
  { script: 'scripts/test-affected.mjs', args: () => ['--bogus'], status: 2, stderr: /用法/ },
  { script: 'scripts/check-repo-guards.mjs', args: (base) => [path.join(base, 'empty')], status: 1, stderr: /Repository guard checks failed/ },
  { script: 'packaging/build.mjs', status: 1, stderr: /缺少 --product/ },
  { script: 'packaging/release-ci.mjs', status: 1, stderr: /未知子命令/ },
  { script: 'packaging/release-manifest.mjs', status: 1, stderr: /缺少 --dir/ },
  { script: 'packaging/verify-no-probes.mjs', status: 2, stderr: /没有给出任何要扫描的路径/ },
];

/** 临时目录（已解析为真实路径），含一个供子进程当 cwd 的空目录 empty/。 */
function tempBase(t) {
  const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-direct-run-')));
  t.after(() => fs.rmSync(base, { recursive: true, force: true }));
  fs.mkdirSync(path.join(base, 'empty'));
  return base;
}

/** base/real/ 是 scripts/ 与 packaging/ 的副本，base/link 是指向它的目录联接（POSIX 上是目录符号链接）。 */
function linkFixture(t) {
  const base = tempBase(t);
  const real = path.join(base, 'real');
  fs.cpSync(path.join(REPO, 'scripts'), path.join(real, 'scripts'), { recursive: true });
  fs.cpSync(path.join(REPO, 'packaging'), path.join(real, 'packaging'), { recursive: true });
  fs.symlinkSync(real, path.join(base, 'link'), 'junction');
  return base;
}

function runNode(base, args) {
  return spawnSync(process.execPath, args, { cwd: path.join(base, 'empty'), encoding: 'utf8', env: isolatedEnv() });
}

function assertRan(result, status, stderr) {
  assert.equal(result.status, status, `stdout: ${result.stdout}\nstderr: ${result.stderr}`);
  assert.match(result.stderr, stderr);
}

test('经目录联接或符号链接运行 CLI 入口，退出码与 stderr 和真实路径一致', async (t) => {
  const base = linkFixture(t);
  const variants = [
    ['真实路径', 'real', []],
    ['链接路径', 'link', []],
    ['链接路径 + --preserve-symlinks-main', 'link', ['--preserve-symlinks-main']],
  ];
  for (const { script, args = () => [], status, stderr } of ENTRIES) {
    for (const [name, root, flags] of variants) {
      await t.test(`${script}（${name}）`, () => {
        assertRan(runNode(base, [...flags, path.join(base, root, script), ...args(base)]), status, stderr);
      });
    }
  }
});

test('经文件符号链接运行脚本仍执行主流程', (t) => {
  const base = linkFixture(t);
  const link = path.join(base, 'entry-link.mjs');
  try {
    fs.symlinkSync(path.join(base, 'real', 'scripts', 'check-commit-messages.mjs'), link, 'file');
  } catch (err) {
    if (err.code !== 'EPERM') throw err;
    t.skip('宿主无权限创建文件符号链接（Windows 未开启开发者模式且非管理员）');
    return;
  }
  assertRan(runNode(base, [link]), 2, /Usage:/);
});

test('按夜间复盘工作流只复制 scripts/ 后，快照里的 nightly-audit.mjs 能加载并运行', (t) => {
  // 工作流的快照方式一变这里就失败，提醒同步更新下面的复制步骤
  const workflow = fs.readFileSync(path.join(REPO, '.github', 'workflows', 'nightly-audit.yml'), 'utf8');
  for (const line of [
    'run: cp -R scripts "$HOME/nightly-audit-tooling"',
    'run: node "$HOME/nightly-audit-tooling/nightly-audit.mjs" package',
  ]) {
    assert.ok(workflow.includes(line), `nightly-audit.yml 里没有 ${line}`);
  }
  const base = tempBase(t);
  const snapshot = path.join(base, 'snapshot', 'nightly-audit-tooling');
  fs.cpSync(path.join(REPO, 'scripts'), snapshot, { recursive: true });
  assertRan(runNode(base, [path.join(snapshot, 'nightly-audit.mjs')]), 2, /Usage:/);
});

test('realpath 遇到 ENOENT / ENOTDIR 以外的错误时抛出；路径不存在时按路径字符串比较', async () => {
  // 动态导入：实现缺失时只让本用例失败，不连累上面的链接用例
  const { isDirectRun } = await import('./lib/direct-run.mjs');
  const file = path.resolve('no-such-dir', 'entry.mjs');
  const other = path.resolve('no-such-dir', 'other.mjs');
  const url = pathToFileURL(file).href;
  const failWith = (code) => () => {
    throw Object.assign(new Error(code), { code });
  };
  assert.throws(() => isDirectRun(url, file, process.platform, failWith('EACCES')), { code: 'EACCES' });
  for (const code of ['ENOENT', 'ENOTDIR']) {
    assert.equal(isDirectRun(url, file, process.platform, failWith(code)), true, code);
    assert.equal(isDirectRun(url, other, process.platform, failWith(code)), false, code);
  }
});

// 守卫范围：只识别字面量 process.argv[1] 和对 isDirectRun 的调用；用解构等方式另写的判断识别不到。
test('scripts/ 与 packaging/ 的入口判断只有一份实现，调用方写法统一且都登记在链接回归表里', () => {
  const IMPL = 'scripts/lib/direct-run.mjs';
  const REEXPORT = 'packaging/lib/direct-run.mjs';
  const sources = new Map();
  for (const [prefix, dir] of [
    ['scripts', path.join(REPO, 'scripts')],
    ['packaging', path.join(REPO, 'packaging')],
  ]) {
    for (const entry of fs.readdirSync(dir, { recursive: true })) {
      if (!entry.endsWith('.mjs') || entry.endsWith('.test.mjs')) continue;
      const rel = `${prefix}/${entry.split(path.sep).join('/')}`;
      sources.set(rel, fs.readFileSync(path.join(dir, entry), 'utf8'));
    }
  }
  assert.ok(sources.has(IMPL), `缺少 ${IMPL}`);

  const handwritten = [...sources].filter(([rel, src]) => rel !== IMPL && src.includes('process.argv[1]')).map(([rel]) => rel);
  assert.deepEqual(handwritten, [], '入口判断必须经 isDirectRun，不得另写 argv[1] 比较');

  const callers = [...sources].filter(([rel, src]) => rel !== IMPL && rel !== REEXPORT && src.includes('isDirectRun(')).map(([rel]) => rel);
  assert.deepEqual(callers.sort(), ENTRIES.map((e) => e.script).sort(), '调用 isDirectRun 的入口要登记到 ENTRIES');

  for (const rel of callers) {
    assert.match(sources.get(rel), /^if \(isDirectRun\(import\.meta\.url\)\) \{/m, `${rel} 的入口写法不符合约定`);
  }
});
