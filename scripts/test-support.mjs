/**
 * 测试子进程的隔离环境（scripts/*.test.mjs 共用）。
 *
 * 临时目录不等于隔离环境：上游进程（Agent、git hook、IDE）带着 GIT_DIR / GIT_WORK_TREE 时，
 * 即使 cwd 指向临时目录，git 仍会操作那座仓库；全局配置里的签名、hooks、模板也会改变测试行为。
 * 这里保留启动工具所需的系统变量（PATH、SystemRoot、TEMP 等），清除全部 GIT_* 与 DUOHELM_* 变量，
 * 把 HOME / USERPROFILE / APPDATA / LOCALAPPDATA / XDG_* 与 git 的全局 / 系统配置指向测试夹具。
 */
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

let fixtureDir = null;

/** 进程级夹具：一份最小的全局 gitconfig 与一个空 hooks 目录，进程退出时删除。 */
function fixture() {
  if (fixtureDir) return fixtureDir;
  fixtureDir = fs.mkdtempSync(path.join(os.tmpdir(), 'duohelm-test-home-'));
  const hooks = path.join(fixtureDir, 'empty-hooks');
  fs.mkdirSync(hooks);
  for (const dir of ['xdg/data', 'xdg/cache', 'xdg/state', 'appdata/roaming', 'appdata/local']) {
    fs.mkdirSync(path.join(fixtureDir, dir), { recursive: true });
  }
  const gitPath = (p) => p.split(path.sep).join('/');
  fs.writeFileSync(
    path.join(fixtureDir, 'gitconfig'),
    [
      '[user]',
      '\tname = DuoHelm Test',
      '\temail = test@example.invalid',
      '[init]',
      '\tdefaultBranch = main',
      '[commit]',
      '\tgpgsign = false',
      '[tag]',
      '\tgpgsign = false',
      '[core]',
      `\thooksPath = ${gitPath(hooks)}`,
      '',
    ].join('\n')
  );
  // .gitconfig 放在 HOME 下，供不认识 GIT_CONFIG_GLOBAL 的 git（< 2.32）使用
  fs.copyFileSync(path.join(fixtureDir, 'gitconfig'), path.join(fixtureDir, '.gitconfig'));
  process.on('exit', () => fs.rmSync(fixtureDir, { recursive: true, force: true }));
  return fixtureDir;
}

function isScrubbed(name) {
  const upper = name.toUpperCase();
  return upper.startsWith('GIT_') || upper.startsWith('DUOHELM_');
}

/**
 * 返回给子进程用的环境：基于 base（默认 process.env）去掉 GIT_* / DUOHELM_*，
 * 指向测试夹具，再叠加 extra（值为 undefined 表示删除该变量）。
 */
export function isolatedEnv(extra = {}, base = process.env) {
  const home = fixture();
  const env = {};
  for (const [k, v] of Object.entries(base)) {
    if (!isScrubbed(k)) env[k] = v;
  }
  // 与 docs/code-standards.md“测试彻底隔离宿主机环境”一致：用户目录与各类配置/缓存目录都指向夹具
  Object.assign(env, {
    HOME: home,
    USERPROFILE: home,
    APPDATA: path.join(home, 'appdata', 'roaming'),
    LOCALAPPDATA: path.join(home, 'appdata', 'local'),
    XDG_CONFIG_HOME: path.join(home, 'xdg'),
    XDG_DATA_HOME: path.join(home, 'xdg', 'data'),
    XDG_CACHE_HOME: path.join(home, 'xdg', 'cache'),
    XDG_STATE_HOME: path.join(home, 'xdg', 'state'),
    GIT_CONFIG_NOSYSTEM: '1',
    GIT_CONFIG_GLOBAL: path.join(home, 'gitconfig'),
  });
  for (const [k, v] of Object.entries(extra)) {
    if (v === undefined) delete env[k];
    else env[k] = v;
  }
  return env;
}

/**
 * 把当前测试进程自身的环境换成隔离环境。被测模块在进程内直接 spawn git（继承 process.env）时用它；
 * node --test 为每个测试文件单独起进程，所以只影响调用它的那个文件。
 */
export function isolateProcessEnv() {
  const env = isolatedEnv();
  for (const k of Object.keys(process.env)) {
    if (!(k in env)) delete process.env[k];
  }
  Object.assign(process.env, env);
}
