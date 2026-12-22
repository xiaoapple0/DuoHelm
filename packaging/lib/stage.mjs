/**
 * 发布产物的暂存目录（Issue #87 P8.3a-1，P8.3a-2 起 DMG / deb / AppImage 也从这里取料）：三平台、各种格式共用同一套布局，这里是它的单一真相源。
 *
 *   <暂存目录>/
 *     duohelm[.exe]                 内核 / CLI（cli、desktop 产品）
 *     duohelm-desktop[.exe]         桌面外壳（desktop 产品）
 *     duohelm-gateway[.exe]         独立网关宿主（gateway 产品）
 *     uv[.exe]                      随附 uv（版本与 Taskfile.yml 的 UV_VERSION 一致）；与 duohelm 同目录，pyenv.ResolveUV 据此找到它
 *     .duohelm-install-channel      安装渠道标记（archive / nsis / macos-app / deb），更新器 internal/update.DetectChannel 据此选替换策略
 *     setup-plugin.cmd              仅 gateway：安装时离线建插件 .venv（网关宿主没有内置环境准备）
 *     plugins/sim-echo/             插件源码 + 脱离相对路径的 pyproject.toml 与 uv.lock
 *     wheels/                       duohelm-sdk、duohelm-proto 与第三方运行期依赖的 wheel（门禁 PKG_DEPS 方案 b）
 *     python/cpython-<版本>-…/      随包内置的 python-build-standalone（门禁 PY_RUNTIME）；运行时 UV_PYTHON_INSTALL_DIR 指向 python/
 *     LICENSE、README.txt
 *
 * macOS .app、Linux deb、AppImage 在各自的 packaging/macos、packaging/linux 里把这套暂存树重排成平台约定的目录（不改变其中的相对关系：
 * uv 始终与 duohelm 同目录，plugins / wheels / python 始终是同一个根下的三个兄弟目录）。
 *
 * 构建只编译白名单里的三个包（见 [GO_PACKAGES]），从不使用 ./...，因此 probes/ 下的独立模块不可能被编进来；
 * 暂存完成后再对整棵树做一次“不含 probes/ 路径段”的断言。
 */
import fs from 'node:fs';
import path from 'node:path';

import { copyTree, buildWheelsAndLock, stagePluginSources, uvEnv, runOrThrow } from './pyplugin.mjs';
import { CHANNEL_MARKER_NAME, RELEASE_CHANNELS, assertNoForbidden } from './validate.mjs';

/** 随包的插件（平台阶段只有模拟回声插件）。 */
export const BUNDLED_PLUGINS = Object.freeze(['sim-echo']);

/**
 * 随包内置的 CPython 版本（python-build-standalone，经固定版本的 uv 取得，因此构建可复现）。
 * 必须满足插件的 requires-python，并且与下载第三方 wheel 时使用的解释器同一个版本。
 */
export const PYTHON_VERSION = '3.12.16';

/** 随包 macOS 应用支持的最低系统版本：Go 构建的 MACOSX_DEPLOYMENT_TARGET 与 Info.plist 的 LSMinimumSystemVersion 共用（探针 P7c 的 macOS 12 基线）。 */
export const MACOS_MIN_VERSION = '12.0';

/** 发布渠道的注入目标（internal/updatecli/builtin 的未导出变量 channel，包路径由 internal/updatecli/builtin/builtin_test.go 锁定）。 */
export const CHANNEL_VAR = 'github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel';

/**
 * 白名单：可执行文件名（不含 .exe）→ 要编译的包、工作目录（相对仓库根）与是否需要 CGO。
 * update: true 表示该二进制链接了内置更新配置（internal/updatecli/builtin），构建时要注入发布渠道；桌面外壳不链接它，不注入。
 */
export const GO_PACKAGES = Object.freeze({
  duohelm: { pkg: './kernel/cmd/duohelm', dir: '.', update: true },
  'duohelm-gateway': { pkg: './gateway/cmd/duohelm-gateway', dir: '.', update: true },
  // 桌面外壳是独立 Go 模块（desktop/）；Windows 上 Wails 纯 Go（WebView2），不需要 CGO。
  'duohelm-desktop': { pkg: './cmd/duohelm-desktop', dir: 'desktop', gui: true },
});

/** 取 Taskfile.yml 里唯一的 uv 版本真源。 */
export function readUvVersion(taskfileText) {
  const m = /^\s*UV_VERSION:\s*([0-9]+\.[0-9]+\.[0-9]+)\s*$/m.exec(taskfileText);
  if (!m) throw new Error('Taskfile.yml 里没有 UV_VERSION');
  return m[1];
}

/**
 * 版本（与可选的发布渠道）注入与精简符号表的 -ldflags 字符串；版本号已由 validateVersion 保证不含空白与引号。
 * releaseChannel 只接受 RELEASE_CHANNELS 里的名字（其余抛错，不拼进命令行）。
 */
export function ldflags(version, { gui = false, goos = '', releaseChannel } = {}) {
  const flags = ['-s', '-w', `-X main.version=${version}`];
  if (releaseChannel !== undefined) {
    if (!RELEASE_CHANNELS.includes(releaseChannel)) throw new Error(`未知发布渠道 ${JSON.stringify(releaseChannel)}`);
    flags.push(`-X ${CHANNEL_VAR}=${releaseChannel}`);
  }
  if (gui && goos === 'windows') flags.push('-H windowsgui');
  return flags.join(' ');
}

/** 一个二进制的 go build 调用描述（命令、参数、工作目录、环境）。 */
export function goBuildCommand(req, exeName, repoRoot, outFile) {
  const base = exeName.endsWith('.exe') ? exeName.slice(0, -4) : exeName;
  if (!Object.hasOwn(GO_PACKAGES, base)) throw new Error(`不在构建白名单里的可执行文件: ${exeName}`);
  const spec = GO_PACKAGES[base];
  if (/probes/i.test(spec.pkg) || /probes/i.test(spec.dir)) throw new Error(`构建目标不得位于 probes/ 下: ${spec.pkg}`);
  const cgo = spec.gui && req.goos !== 'windows' ? '1' : '0';
  // Wails v3.1.0 在 Linux 默认是 GTK4 / WebKitGTK 6.0，目标发行版基线（Ubuntu 22.04 / Debian 12）提供的是 WebKit2GTK 4.1，所以必须 -tags gtk3
  // （见 docs/subsystems/desktop-shell.md）。GOFLAGS 被清空，标签只能经命令行参数传入。
  const tags = spec.gui && req.goos === 'linux' ? ['-tags', 'gtk3'] : [];
  const env = { ...process.env, GOOS: req.goos, GOARCH: req.goarch, CGO_ENABLED: cgo, GOFLAGS: '' };
  // 与 Info.plist 的 LSMinimumSystemVersion 一致，cgo 的 clang 据此设置最低系统版本。
  if (req.goos === 'darwin') env.MACOSX_DEPLOYMENT_TARGET = MACOS_MIN_VERSION;
  return {
    cmd: 'go',
    args: ['build', '-trimpath', ...tags, '-ldflags', ldflags(req.version, { gui: spec.gui, goos: req.goos, releaseChannel: spec.update ? req.releaseChannel : undefined }), '-o', outFile, spec.pkg],
    cwd: path.join(repoRoot, spec.dir),
    // GOFLAGS 显式清空：继承来的 -tags / -mod 之类会改变产物，发布构建不接受宿主环境的影响。
    env,
  };
}

export function renderMarker(channel) {
  return `${channel}\n`;
}

/** Windows 上网关版的离线建环境脚本：uv 与 Python 都来自安装目录，永不联网、永不读宿主机 uv 配置。 */
export function renderSetupPluginCmd(pluginName = 'sim-echo') {
  return [
    '@echo off',
    'rem 由 DuoHelm 安装程序生成：用随附 uv 与内置 Python，离线为网关托管的插件准备 .venv。',
    'setlocal',
    'set "ROOT=%~dp0"',
    'set "UV_NO_CONFIG=1"',
    'set "UV_NO_PROGRESS=1"',
    'set "UV_PYTHON_INSTALL_DIR=%ROOT%python"',
    'set "UV_PYTHON_DOWNLOADS=never"',
    'set "UV_PYTHON_PREFERENCE=only-managed"',
    'set "UV_CACHE_DIR=%TEMP%\\duohelm-uv-cache"',
    `set "UV_PROJECT_ENVIRONMENT=%ROOT%plugins\\${pluginName}\\.venv"`,
    `"%ROOT%uv.exe" sync --frozen --no-dev --offline --no-index --find-links "%ROOT%wheels" --directory "%ROOT%plugins\\${pluginName}"`,
    'exit /b %ERRORLEVEL%',
    '',
  ].join('\r\n');
}

/** 压缩包 / 安装包里的 README.txt：说明布局、如何启动与校验。 */
export function renderReadme(req) {
  const e = req.exe;
  const common = [
    `${req.display} ${req.version}（${req.goos}/${req.goarch}，安装渠道 ${req.channel}）`,
    '',
    '目录布局：',
    ...req.binaries.map((b) => `  ${b}`),
    `  uv${e}                  随附 uv（离线准备插件环境用）`,
    '  plugins/sim-echo/        内置模拟插件（源码 + uv.lock）',
    '  wheels/                  随附 wheel（SDK、契约与第三方运行期依赖）',
    '  python/                  内置 Python（python-build-standalone）',
    '',
  ];
  if (req.product === 'gateway') {
    return [
      ...common,
      '准备插件环境（安装程序已自动执行；压缩包需手工执行一次）：',
      '  setup-plugin.cmd',
      '',
      '启动网关：',
      `  duohelm-gateway${e} serve --listen <主机:端口> --plugin-dir plugins\\sim-echo`,
      '',
    ].join('\n');
  }
  const daemonCmd = (root) => `duohelm${e} daemon --plugins-dir ${root}plugins --auto-setup-venv --offline-venv --wheel-dir ${root}wheels --python-dir ${root}python`;
  const tail = [
    '查看插件：',
    `  duohelm${e} plugin list`,
    '',
    '更新：duohelm update check|apply（更新器依据本目录的 .duohelm-install-channel 选择替换策略，请不要删除该文件）。',
    '',
  ];
  if (req.format === 'deb') {
    // deb 里的文件归 root 且受 dpkg 管理：只读安装，环境在用户数据目录；升级靠 apt 或手动安装新 deb，更新器只提示。
    const lib = '/usr/lib/duohelm';
    return [
      ...common,
      `安装位置：${lib}（只读；插件环境在各用户的数据目录里离线准备，不需要预装 Python，不联网）。升级请安装新的 deb，更新器对 deb 渠道只提示、不替换。`,
      '',
      req.product === 'cli'
        ? '后台常驻：systemctl --user enable --now duohelm（单元文件 /usr/lib/systemd/user/duohelm.service；无人登录时常驻需要 loginctl enable-linger <用户>）'
        : '启动：从应用菜单打开 DuoHelm，或运行 duohelm-desktop。',
      `手工启动内核：${daemonCmd(`${lib}/`)}`,
      '',
      ...tail,
    ].join('\n');
  }
  if (req.format === 'dmg') {
    return [
      ...common,
      '把 DuoHelm.app 拖进“应用程序”即安装。首次启动时内核在用户数据目录离线准备插件环境（不需要预装 Python，不联网）。',
      'App 内布局：Contents/MacOS 放 duohelm-desktop、duohelm 与 uv，Contents/Resources 放 plugins、wheels、python 与渠道标记。',
      '没有经过 Apple 公证的构建（发布环境未配置证书）首次打开会被 Gatekeeper 拦截，需要在“系统设置 → 隐私与安全性”里手工放行。',
      '',
      ...tail,
    ].join('\n');
  }
  if (req.format === 'appimage') {
    return [
      ...common,
      'AppImage 的挂载点会随外壳退出而卸载，所以常驻的内核不能从挂载点运行：首次运行时 AppRun 把 duohelm、uv、插件与内置 Python',
      '复制到 $XDG_DATA_HOME/duohelm/appimage-runtime（默认 ~/.local/share/duohelm/appimage-runtime），内核与插件都从那里运行。',
      '系统需要自带 libwebkit2gtk-4.1-0、libgtk-3-0 与 libayatana-appindicator3-1（AppImage 不捆绑它们）。',
      '',
      ...tail,
    ].join('\n');
  }
  if (req.product === 'desktop') {
    // 桌面压缩包只有 Windows（绿色版）。更新器不替换它（internal/update 的 ArchiveInstaller.Preflight），所以不用通用的更新说明。
    return [
      ...common,
      `启动：把整个文件夹解压出来，双击 duohelm-desktop${e}。不要在压缩包里直接运行，也不要只拿出单个 exe。`,
      '首次启动时在用户数据目录离线准备插件环境（不需要预装 Python，不联网）。',
      '需要 Microsoft Edge WebView2 运行时：Windows 11 自带；Windows 10 若没有，请从微软官网安装。',
      '',
      '数据：设置与数据在 %APPDATA%\\duohelm，不在本文件夹里；删除本文件夹不会删除它们，把本文件夹拷到别的电脑也不会带走它们。',
      '',
      `更新（绿色版需手动升级；duohelm${e} update check 可查看有没有新版本，update apply 不会替换绿色版）：`,
      '  1. 从托盘图标退出 DuoHelm；',
      `  2. 在本文件夹里运行 duohelm${e} shutdown，停止后台内核；`,
      '  3. 把本文件夹改名留作备份，解压新版，再把解压出来的文件夹改成本文件夹原来的名字（完整路径不变，插件环境才能继续使用）；',
      `  4. 双击新版的 duohelm-desktop${e}，确认正常后再删除备份。`,
      '  若文件夹换了位置或名字、或升级后插件启动失败，请停止内核，删除 %APPDATA%\\duohelm\\venvs 后重新启动（只是插件环境，会自动重建）。',
      '',
      '查看插件：',
      `  duohelm${e} plugin list`,
      '',
    ].join('\n');
  }
  return [
    ...common,
    '启动内核（首次启动时在用户数据目录离线准备插件环境，不需要预装 Python，不联网）：',
    `  ${daemonCmd('')}`,
    '',
    ...tail,
  ].join('\n');
}

/** 递归列出目录下全部相对路径（正斜杠）。 */
export function listTree(root) {
  return fs.readdirSync(root, { recursive: true }).map((p) => String(p).split(path.sep).join('/')).sort();
}

/**
 * 不随包的 python-build-standalone 子树（相对 cpython-… 目录，正斜杠）。
 * - share/terminfo：Linux 发行版带的 ncurses 终端描述库，里面有大量仅大小写不同的条目（如 2621A 与 2621a）。归档写入器（assertEntryNames）与更新器的
 *   安全解压器（internal/update/extract.go 的 claim）都按大小写折叠拒绝重名，保留它会让 Linux 归档构建直接失败（Issue #87 P8 门禁探针实测）。
 *   插件运行时（uv 建环境、`python -m <entrypoint>`）不使用 curses / terminfo，去掉不影响功能。
 */
export const PYTHON_EXCLUDED_DIRS = Object.freeze(['share/terminfo']);

/**
 * 把完整 python-build-standalone 目录树（<install-dir> 下的 cpython-X.Y.Z-… 真实目录，跳过 uv 建立的小版本符号链接 / 联接点）复制到 dest。
 * Linux / macOS 的发行版内部带相对符号链接（bin/python → python3.12、lib/libpython3.12.so → …so.1.0 等）：它们被安全解引用成普通文件
 * （目标必须在该 cpython 目录之内，越界 / 悬空 / 指向目录一律拒绝），因为归档写入器与更新器的解压器都不允许归档内有符号链接。
 * fsApi 仅供测试注入。
 */
export function copyPythonRuntime(installDir, dest, pythonVersion = PYTHON_VERSION, fsApi = fs) {
  const re = new RegExp(`^cpython-${pythonVersion.replaceAll('.', '\\.')}-[A-Za-z0-9_]+-[A-Za-z0-9_]+-[A-Za-z0-9_]+$`);
  const picked = [];
  for (const name of fs.readdirSync(installDir).sort()) {
    const abs = path.join(installDir, name);
    const st = fs.lstatSync(abs);
    if (!re.test(name)) continue;
    if (st.isSymbolicLink()) continue; // uv 为小版本（cpython-3.12-…）建的别名，复制会重复一份，归档里也不允许链接
    if (!st.isDirectory()) throw new Error(`${abs} 不是目录`);
    picked.push(name);
  }
  if (picked.length !== 1) throw new Error(`${installDir} 里应恰好有一个 cpython-${pythonVersion}-… 目录，实际 ${JSON.stringify(picked)}`);
  const srcRoot = path.join(installDir, picked[0]);
  const excluded = PYTHON_EXCLUDED_DIRS.map((rel) => path.join(srcRoot, ...rel.split('/')));
  copyTree(srcRoot, path.join(dest, picked[0]), () => false, { dereferenceInside: srcRoot, skipPath: (p) => excluded.includes(p), fs: fsApi });
  return picked[0];
}

/**
 * --uv-bin 跟随符号链接后必须是普通文件（macOS Homebrew、Linux 包管理器里的 uv 常是指向真实二进制的链接）；悬空、指向目录、不存在都拒绝。
 * 随后的 copyFileSync 会解引用，暂存目录里落下的是普通文件。fsApi 仅供测试注入。
 */
export function assertUvBin(uvBin, fsApi = fs) {
  let ok = false;
  try { ok = fsApi.statSync(uvBin).isFile(); } catch { ok = false; }
  if (!ok) throw new Error(`--uv-bin 不是普通文件（或是悬空链接）: ${uvBin}`);
}

/** 目标平台是否就是当前宿主（完整构建要运行目标平台的 uv 与 pip，必须在原生 runner 上进行）。 */
export function isNativeTarget(req, host = { platform: process.platform, arch: process.arch }) {
  const goos = { win32: 'windows', linux: 'linux', darwin: 'darwin' }[host.platform];
  const goarch = { x64: 'amd64', arm64: 'arm64' }[host.arch];
  return goos === req.goos && goarch === req.goarch;
}

/**
 * 在 stageDir 里组装整套产物。run(cmd, args, {cwd, env}) 是外部命令执行器（测试注入假实现）。
 * @param {{req:object, repoRoot:string, stageDir:string, workDir:string, uvBin:string, run:Function, skipRuntime?:boolean, native?:boolean, log?:Function}} o
 */
export function stageProduct(o) {
  const { req, repoRoot, stageDir, workDir, uvBin, run } = o;
  const log = o.log ?? (() => {});
  if (fs.existsSync(stageDir)) throw new Error(`暂存目录已存在，拒绝覆盖: ${stageDir}`);
  fs.mkdirSync(stageDir, { recursive: true });

  // 1. 编译（白名单包 + 版本注入）。
  for (const exe of req.binaries) {
    const c = goBuildCommand(req, exe, repoRoot, path.join(stageDir, exe));
    log(`编译 ${exe}`);
    runOrThrow(run, c.cmd, c.args, { cwd: c.cwd, env: c.env }, `编译 ${exe}`);
    if (!fs.existsSync(path.join(stageDir, exe))) throw new Error(`go build 报告成功但没有产出 ${exe}`);
  }

  // 2. 随附 uv。
  assertUvBin(uvBin);
  fs.copyFileSync(uvBin, path.join(stageDir, `uv${req.exe}`));

  // 3. 内置 Python 与插件（源码、wheels、uv.lock）。
  const pythonDir = path.join(stageDir, 'python');
  const wheelsDir = path.join(stageDir, 'wheels');
  const pluginsRoot = path.join(stageDir, 'plugins');
  if (o.skipRuntime) {
    log('跳过内置 Python 与 wheels（--skip-runtime：仅用于开发与测试，产物不能离线建环境）');
    fs.mkdirSync(pythonDir);
    fs.mkdirSync(wheelsDir);
  } else {
    if (!o.native) throw new Error('完整构建（内置 Python 与 wheels）要运行目标平台的 uv 与 pip，必须在目标平台的原生 runner 上进行；跨平台开发请加 --skip-runtime');
    const tmpPy = path.join(workDir, 'python-install');
    fs.mkdirSync(tmpPy, { recursive: true });
    log(`取得内置 Python ${PYTHON_VERSION}`);
    runOrThrow(
      run,
      uvBin,
      ['python', 'install', PYTHON_VERSION, '--install-dir', tmpPy],
      { cwd: workDir, env: uvEnv({ cacheDir: path.join(workDir, 'uv-cache'), pythonDir: tmpPy, extra: { UV_PYTHON_DOWNLOADS: 'automatic', UV_PYTHON_PREFERENCE: 'managed' } }) },
      '安装内置 Python',
    );
    copyPythonRuntime(tmpPy, pythonDir);
    fs.mkdirSync(wheelsDir);
  }
  for (const name of BUNDLED_PLUGINS) {
    const pluginDir = path.join(pluginsRoot, name);
    const { sources } = stagePluginSources({ repoRoot, pluginName: name, destDir: pluginDir });
    if (!o.skipRuntime) {
      log(`构建 wheels 并生成 ${name} 的 uv.lock`);
      buildWheelsAndLock({
        run, uvBin, repoRoot, pluginName: name, pluginDir, wheelsDir, pythonDir, pythonVersion: PYTHON_VERSION,
        cacheDir: path.join(workDir, 'uv-cache'), sources,
      });
    }
  }

  // 4. 渠道标记、网关的建环境脚本、LICENSE 与 README。
  fs.writeFileSync(path.join(stageDir, CHANNEL_MARKER_NAME), renderMarker(req.channel));
  if (req.product === 'gateway') fs.writeFileSync(path.join(stageDir, 'setup-plugin.cmd'), renderSetupPluginCmd());
  fs.copyFileSync(path.join(repoRoot, 'LICENSE'), path.join(stageDir, 'LICENSE'));
  fs.writeFileSync(path.join(stageDir, 'README.txt'), renderReadme(req));

  assertNoForbidden(listTree(stageDir));
  return stageDir;
}

/** 压缩包里应当是可执行的相对路径（Windows 宿主没有权限位，不能读磁盘）：根目录的 duohelm*、uv 与 python 运行时里的可执行文件由 execBits 决定。 */
export function isExecutablePath(rel, req) {
  if (req.binaries.includes(rel) || rel === `uv${req.exe}`) return true;
  if (req.goos === 'windows') return /\.(exe|dll|pyd|cmd|bat)$/i.test(rel);
  return false;
}
