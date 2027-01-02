# 打包（packaging）

Issue #87 P8.3a-1：三平台共用的构建入口、无桌面包（CLI / 网关）的 `.tar.gz` / `.zip`、Windows 桌面绿色版 `.zip`，以及 Windows NSIS 安装包。
Issue #87 P8.3a-2：macOS `.app` / DMG（`macos/`）与 Linux deb / AppImage / systemd 单元（`linux/`），复用同一个构建入口与暂存布局。
Issue #87 P8.3b：发布打包工作流 `.github/workflows/release-package.yml`、发布物“不含 probes/”机械校验 `verify-no-probes.mjs` 与更新清单生成 `release-manifest.mjs`（见文末“发布流水线与验包”）。
Issue #151 U1 / U2 / U3：按渠道编译期注入内置更新配置、预发布签名与自动发布，以及发布流程、正式版离线签名手册与密钥轮换文档（见文末“发布流水线与验包”与“发布与正式版离线签名”）。
本目录是 Node.js（≥ 22）脚本、一个 NSIS 脚本，以及 macOS / Linux 的 shell 脚本（`.sh`、`AppRun`）与模板（`.plist`、`.service`），不引入任何第三方依赖。

## 构建入口

```sh
node packaging/build.mjs --product <cli|gateway|desktop> --format <archive|nsis|dmg|deb|appimage> --version <SemVer> [--channel <stable|prerelease>] \
     --out <输出目录> --uv-bin <uv 可执行文件> [--goos <os> --goarch <arch>] [--makensis <路径>] [--appimagetool <路径>] [--skip-runtime]
```

| 产品 | 格式 | 平台 | 产物 |
| --- | --- | --- | --- |
| `cli`（`duohelm`：内核 / CLI / TUI） | `archive` | windows/amd64、linux/amd64、linux/arm64、darwin/amd64、darwin/arm64 | `duohelm-<版本>-<os>-<arch>.tar.gz`（Windows 为 `.zip`） |
| `gateway`（`duohelm-gateway`） | `archive`、`nsis` | windows/amd64 | `duohelm-gateway-<版本>-windows-amd64.zip` / `…-setup.exe` |
| `cli` | `deb` | linux/amd64、linux/arm64 | `duohelm-<版本>-linux-<arch>.deb`（包名 `duohelm`，无桌面服务端版，带 `systemd --user` 单元） |
| `desktop`（`duohelm-desktop.exe` + `duohelm.exe`） | `archive`、`nsis` | windows/amd64 | `duohelm-desktop-<版本>-windows-amd64.zip`（绿色版） / `…-setup.exe` |
| `desktop` | `dmg` | darwin/amd64、darwin/arm64 | `duohelm-desktop-<版本>-darwin-<arch>.dmg`（内含 `DuoHelm.app`，只能在 macOS 上构建） |
| `desktop` | `deb` | linux/amd64、linux/arm64 | `duohelm-desktop-<版本>-linux-<arch>.deb`（包名 `duohelm-desktop`，与 `duohelm` 互相 Conflicts） |
| `desktop` | `appimage` | linux/amd64 | `duohelm-desktop-<版本>-linux-amd64.AppImage`（仅 x86_64） |

其他组合一律拒绝。每个产物旁写一个 `<产物>.sha256`。输出已存在时拒绝覆盖。

- **版本号**必须是严格 SemVer（口径与 `internal/update/semver.go` 相同：无前导 0、无 `+build`、无 `v` 前缀）。`dev` 等未注入的版本无法被更新器识别为可更新，所以拒绝打包。版本经 `-ldflags "-s -w -X main.version=<版本>"` 注入；桌面外壳在 Windows 上另加 `-H windowsgui`。
- **发布渠道与内置更新配置**（Issue #151 U1）：版本号带预发布标识（`-alpha.1`、`-rc.1`）为 `prerelease` 渠道，否则为 `stable` 渠道。`duohelm` 与 `duohelm-gateway` 额外注入 `-X github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel=<渠道>`，它决定内置的更新源白名单、默认清单地址与信任公钥集合（正式渠道只信任 `stable-2026`，预发布渠道信任 `prerelease-2026` 与 `stable-2026`；常量写死在 `internal/updatecli/builtin`，构建时不可改）。桌面外壳不链接这份配置，不注入。`--channel` 可省略（按版本号推导）；显式给出时必须与版本号推导的渠道一致，否则编译之前就拒绝。`dev` 或未注入渠道的构建内置配置为空。契约见 [打包、uv 引导与自动更新](../docs/subsystems/packaging-update.md)“内置更新配置与发布渠道”。
- **只编译白名单里的三个包**（`./kernel/cmd/duohelm`、`./gateway/cmd/duohelm-gateway`、`desktop` 模块的 `./cmd/duohelm-desktop`），从不使用 `./...`；`GOFLAGS` 显式清空，不受宿主环境影响。`probes/` 是独立模块，不可能被编进来；暂存完成后对整棵树、写入压缩包的条目名再各断言一次“没有 `probes` 路径段”（大小写不敏感）。P8.3b 的发布验包复用同一判定（`packaging/lib/validate.mjs` 的 `forbiddenReason` / `assertNoForbidden`，同时拒绝探针二进制名、`duohelm-sign` 与 eltdx）。
- **完整构建要在目标平台的原生 runner 上进行**：内置 Python 与 wheel 需要运行目标平台的 `uv` 与 `pip`。`--uv-bin` 跟随符号链接后必须是普通文件（Homebrew 等的链接形式可用，暂存为普通文件；悬空或指向目录拒绝），其版本必须等于 `Taskfile.yml` 的 `UV_VERSION`（目标平台不是宿主时无法运行它，只能由发布流水线保证）。`--skip-runtime` 只用于开发与测试（可交叉构建），产物没有内置 Python 与 wheel，**不能离线建环境，不得发布**。
- 压缩包用自研的确定性写入器：固定修改时间（默认 2020-01-01，可用 `SOURCE_DATE_EPOCH` 覆盖；发布流水线用打 Tag 时间，见文末 `release-package.yml`）、条目排序、uid / gid 为 0、权限只有 0755 / 0644、不含符号链接，同输入产出同字节。包内只有一个顶层目录 `<产物名去掉扩展名>/`，满足更新器 `internal/update` 对“压缩包根或唯一顶层目录里找到新二进制”的约定，并能通过它的安全解压器（拒绝链接、PAX 头、反斜杠、冒号、以点或空格结尾的名字）。

## 统一产物布局

三平台、压缩包、NSIS、DMG、deb 与 AppImage 共用同一套暂存布局（单一真相源是 `packaging/lib/stage.mjs` 的文件头注释）：

```text
duohelm[.exe]                  内核 / CLI（cli、desktop）
duohelm-desktop.exe            桌面外壳（desktop）
duohelm-gateway[.exe]          网关宿主（gateway）
uv[.exe]                       随附 uv，与二进制同目录（pyenv.ResolveUV 据此定位）
.duohelm-install-channel       安装渠道标记：archive / nsis / macos-app / deb（internal/update.DetectChannel 据此选替换策略）
setup-plugin.cmd               仅网关：离线建插件 .venv
plugins/sim-echo/              插件源码 + 脱离相对路径的 pyproject.toml 与 uv.lock
wheels/                        duohelm-sdk、duohelm-proto 与第三方运行期依赖的 wheel
python/cpython-<版本>-…/       内置 python-build-standalone
LICENSE、README.txt
```

### 依赖交付：预构建 wheel（门禁 PKG_DEPS 方案 b）

发布包里没有 `sdk/python` 与 `gen/python` 源码。开发态的 `plugins/sim-echo/uv.lock` 记录 PyPI 来源，**不能直接用于离线同步**（P8.3a-1 实测：`uv sync --frozen --offline --no-index --find-links` 不会用本地 wheel 顶替锁文件里的 PyPI 来源，报 “Network connectivity is disabled …”）。所以构建时：

1. `uv build --wheel` 构建 `duohelm-sdk` 与 `duohelm-proto`；
2. `uv export --frozen` 带哈希导出开发态锁文件里的第三方运行期依赖，`pip download --require-hashes --only-binary=:all: --no-deps` 按这份哈希下载目标平台的 wheel（字节必须与开发态 `uv.lock` 的哈希一致）；
3. 在暂存的插件目录里 `uv lock --offline --no-index --find-links ../../wheels`，生成**全部来自本地 wheels 目录**的 `uv.lock`；`assertLockRelocatable` 断言其中的来源只有相对路径 `registry = "../../wheels"`，没有 PyPI、绝对路径或 `file://`。
4. 生成的 `pyproject.toml` 去掉 `[tool.uv.sources]` 与 `[tool.ruff*]`，把路径依赖改写成 `名==版本`，并追加 `[tool.uv] package = false`（插件由 supervisor 以 cwd=插件目录执行 `python -m <entrypoint>`，不需要作为包安装）。无法识别的写法一律抛错，不猜测。

### Python 运行时（门禁 PY_RUNTIME）

内置 python-build-standalone，版本固定为 `lib/stage.mjs` 的 `PYTHON_VERSION`，经固定版本的 `uv python install` 取得，只复制真实的 `cpython-<版本>-…` 目录（跳过 uv 建立的小版本别名链接）。Linux / macOS 的发行版内部带相对符号链接（`bin/python`、`lib/libpython3.12.so` 等），暂存时受限解引用成普通文件（`copyTree` 的 `dereferenceInside`）：链接经 realpath 解析后必须严格落在该 `cpython-…` 目录内且是普通文件，越界、悬空、指向目录一律拒绝，保留可执行位；`copyTree` 默认（插件源码暂存等）仍拒绝任何符号链接。`cpython-…/share/terminfo`（Linux 发行版带的 ncurses 终端描述库，含 `2621A` 与 `2621a` 这类仅大小写不同的条目）不随包（`lib/stage.mjs` 的 `PYTHON_EXCLUDED_DIRS`，经 `copyTree` 的 `skipPath` 按完整路径整棵略过）：归档写入器与更新器解压器按大小写折叠拒绝重名，保留它会让 Linux 归档构建失败；插件运行时不使用 curses / terminfo。运行时 `duohelm daemon --auto-setup-venv --offline-venv --wheel-dir wheels --python-dir python` 让 `pyenv` 以 `UV_PYTHON_DOWNLOADS=never`、`UV_PYTHON_PREFERENCE=only-managed`、`UV_PYTHON_INSTALL_DIR=<包>/python` 运行 uv（`--python-dir` 与 `pyenv.Options.ManagedPythonOnly`，见 [插件进程托管引擎](../docs/subsystems/plugin-supervisor.md)）。环境放在用户数据目录，安装目录保持只读。

网关宿主没有内置环境准备（`--plugin-dir` 要求插件目录里已有 `.venv`），所以网关包带 `setup-plugin.cmd`，用同样的离线设置建 `plugins/sim-echo/.venv`；NSIS 安装程序在安装时自动运行它，压缩包需手工运行一次。

## Windows NSIS（`windows/`）

- `installer.nsi`：桌面版与网关版共用，由 `build.mjs --format nsis` 经 `windows/build-nsis.mjs` 调用 `makensis`（`/DPRODUCT /DVERSION /DVERSION_NUM /DSTAGE /DOUTFILE`），不手工调用。
- 来自探针 P7c 的坑点已规避：安装、卸载、`.onInit`、`un.onInit` 与两个 Section 都 `SetRegView 64`（卸载程序是独立进程，视图要单独设）；静默卸载同步等待要用 `uninstall.exe /S _?=<目录>`；WebView2 只做检测与提示（桌面版），不内置引导程序、不联网下载；所有 `MessageBox` 带 `/SD`，静默模式不会卡住。
- 与更新器的约定：`<安装包> /S /D=<目录>`（`/D=` 必须是最后一个参数）静默安装；安装目录里有内容为 `nsis` 的渠道标记。更新后更新器用 `<安装后的主程序> --version` 校验。
- **卸载只删自己放进去的东西**：根目录文件逐个 `Delete`，`plugins`、`wheels`、`python` 三个自有子目录整体 `RMDir /r`，**绝不** `RMDir /r $INSTDIR`（用户可能把安装目录选在别人的目录上）。升级时把仍可能被占用的 exe 改名为 `*.old` 再覆盖，并先让旧内核 `duohelm.exe shutdown --wait 30s`。
- 桌面版开始菜单快捷方式带 `--plugins-dir "$INSTDIR\plugins" --daemon-arg=--auto-setup-venv --daemon-arg=--offline-venv --daemon-arg=--wheel-dir=… --daemon-arg=--python-dir=…`，所以首次启动时内核在用户数据目录离线建插件环境。
- `verify-nsis.sh <desktop|gateway> <安装包> <安装目录> <SemVer>`（Git Bash，需要管理员权限）：静默安装 → 校验文件、渠道标记、64 位视图里的卸载项与每个随包可执行文件的 `--version`（desktop 含 `duohelm.exe` 与 `duohelm-desktop.exe`，gateway 是 `duohelm-gateway.exe`；网关另校验 `.venv`）→ 在安装目录放一个“别人的文件” → `uninstall.exe /S _?=<目录>` 静默卸载 → 校验自有文件与注册表项都已清理、“别人的文件”还在。安装目录含空白或引号时以退出码 2 拒绝（Git Bash 会给这类参数自动补引号，NSIS 的 `/D=` 与 `_?=` 遇到引号会静默忽略而装进默认的 Program Files 目录）。由 P8.3b 的发布流水线调用。

### Windows 桌面绿色版（Issue #160）

`--product desktop --format archive`（仅 windows/amd64）产出的 `.zip` 与安装包内容相同，只是渠道标记为 `archive`、没有快捷方式与注册表项。解压后双击 `duohelm-desktop.exe` 即可启动（外壳按自己所在目录补齐插件与离线环境参数）；需要系统已有 WebView2 运行时，包内不带也不检测安装。数据仍在 `%APPDATA%\duohelm`，不是把数据放在程序目录里的便携版。

更新器不替换绿色版，`duohelm update check` / `apply` 只给出手动升级步骤（见 [打包、uv 引导与自动更新](../docs/subsystems/packaging-update.md) 的渠道表）；同样的步骤写在包内 `README.txt`。

`verify-zip.sh <桌面版.zip> <解压目录> <SemVer>`（Git Bash，不需要管理员权限）：用 Windows 自带的 `System32\tar.exe` 解压（校验 CRC；条目名含非 ASCII 字符时会失败）→ 校验唯一顶层目录、随包文件、渠道标记与两个可执行文件的 `--version`。压缩包不合格以 1 退出，参数错误或解压工具缺失以 2 退出。由发布流水线调用；不启动界面。

### 代码签名（可选）

仓库不保管证书与私钥。发布环境设置 `DUOHELM_SIGN_HOOK`（绝对路径的 `.exe` 或 `.mjs`；`.cmd` / `.bat` 被拒绝，不存在或为空即报错）后，构建在“打包前”对自己编译的可执行文件（`duohelm.exe`、`duohelm-desktop.exe`、`duohelm-gateway.exe`）与“生成后”对 NSIS 安装包各调用一次 `<钩子> <文件>`；钩子非零退出即整个构建失败（Fail-Closed）。不签随附的 `uv.exe` 与 Python（保留上游签名）。未设置时只提示并产出未签名产物。

已知边界：NSIS 内嵌的 `uninstall.exe` 不在签名范围内（需要 `!uninstfinalize` 两遍构建，留给有证书的发布环境）。

## macOS DMG（`macos/`）

- `assemble-app.sh` 把暂存目录重排成 `DuoHelm.app`：`Contents/MacOS` 放 `duohelm-desktop`、`duohelm`、`uv` 与 launcher `DuoHelmLauncher`（`CFBundleExecutable`），`Contents/Resources` 放渠道标记（`macos-app`，更新器据此整体替换 `.app`）、`plugins`、`wheels`、`python`。launcher 不能叫 `DuoHelm`：APFS / HFS+ 默认大小写不敏感，它会与随附的 `duohelm` 是同一个文件（`scripts/packaging-macos.test.mjs` 守卫了这点）。双击 `.app` 不会传参数，所以由 launcher（`launcher.sh`）补齐 `--daemon-bin`、`--plugins-dir` 与 `--daemon-arg=--auto-setup-venv --offline-venv --wheel-dir --python-dir` 后 exec 外壳。
- `make-dmg.sh` 用 `ditto` + `hdiutil create -format UDZO` 封装（带 `/Applications` 链接）。`hdiutil create` 不加 `-quiet`（它会关掉 stderr，失败原因丢失）；macOS runner 上偶发 `Resource busy`，所以失败后先删半成品、退避 3 秒，最多尝试 4 次，最终失败时 stderr 带着 hdiutil 的真实报错。`verify-dmg.sh` 的挂载与受检卸载同样不静默。脚本遵守 macOS 自带的 bash 3.2 与 BSD `install`（没有 `-D`）约束，由离线测试静态守卫；`assemble-app.sh` 在任何 POSIX 宿主上都可运行并被测试真实执行。
- `Info.plist` 由 `macos/app.mjs` 渲染：`CFBundleVersion` 取 SemVer 的 X.Y.Z，完整版本在 `DuoHelmFullVersion`；`CFBundleIdentifier` 与外壳的 Wails `UniqueID` 相同；最低系统版本 12.0，Go 构建带 `MACOSX_DEPLOYMENT_TARGET`。
- **签名与公证（环境变量门控，`macos/sign.mjs`）**：`DUOHELM_MACOS_SIGN_IDENTITY`（设置即签名）、`DUOHELM_MACOS_NOTARY_PROFILE`（notarytool 钥匙串配置名，设置即公证并 staple，必须同时有签名身份）、`DUOHELM_MACOS_KEYCHAIN`（可选，绝对路径）。全部不设置产出未签名产物；已设置但为空、含控制字符、ad-hoc（`-`）或组合不合法都直接失败。顺序固定：.app 内每个 Mach-O 由内向外各签一次（含内置 Python 的 `.so` / `.dylib`；用文件头判定 Mach-O，区分同为 `CAFEBABE` 的 Java class）→ 签 .app → 验签 →（公证 .app 的 zip → staple）→ 封 DMG → 签 DMG →（公证并 staple DMG）。全部启用 hardened runtime、安全时间戳与 `entitlements.plist`（只有 `network.client`、`network.server` 与 `disable-library-validation` 三项，各有理由，不含 JIT）；只有 notarytool 返回的 `status` 严格等于 `Accepted` 才 staple。凭证不经命令行传递。
- `verify-dmg.sh <dmg> <安装目录> <SemVer> <signed|unsigned>`（macOS）：挂载 → 拷出 .app → 校验布局、渠道标记、`Info.plist` 键、`duohelm` / `duohelm-desktop` / `DuoHelmLauncher` 的 `--version`（signed 模式另校验 codesign、stapler 与 spctl）。由 P8.3b 调用。

## Linux deb / AppImage / systemd（`linux/`）

- **基线构建**：`baseline-build.sh --repo --out --version --goroot --node --uv-bin` 在 `ubuntu:22.04` 容器里构建（glibc 2.35 是目标发行版里最老的，产物才能在 Ubuntu 22.04 / 24.04 与 Debian 12 上运行；桌面外壳要装 `libwebkit2gtk-4.1-dev libgtk-3-dev libayatana-appindicator3-dev` 并带 `-tags gtk3`；还要装 `file`：appimagetool 用它检测 ELF 架构，22.04 基础镜像没有）。参数值经 `-e` 环境变量传入容器，不拼进脚本文本；环境变量 `SOURCE_DATE_EPOCH` 非空时校验后一并传入（非法以 2 退出），未设置或为空则不传；`--print-only` 只打印 docker 命令。
- **deb**（`build-deb.mjs`）：安装到 `/usr/lib/duohelm`（root 只读，渠道标记 `deb`，更新器只提示、不替换），`/usr/bin` 放符号链接，LICENSE 放 `/usr/share/doc/<包>/copyright`；`Depends` 桌面版 `libwebkit2gtk-4.1-0, libgtk-3-0 | libgtk-3-0t64, libayatana-appindicator3-1, libc6 (>= 2.35)`，服务端版 `libc6 (>= 2.17)`；两个包互相 `Conflicts` / `Replaces`。预发布版本号在 deb 里用 `~` 连接。`postrm` 只在 remove / purge 时清理 `__pycache__` 与空目录，不对安装目录做递归删除。`dpkg-deb --root-owner-group -Zxz` 打包。
- **systemd --user**（`duohelm.service`，只在服务端版 deb 里，装到 `/usr/lib/systemd/user/`）：`systemctl --user enable --now duohelm`；`Restart=on-failure`（有序停机退出码为 0，不会被拉回来，否则更新器停掉旧内核后会立刻被重新拉起）、`KillMode=mixed`（只向 daemon 发 SIGTERM，由它有序停插件）、`WantedBy=default.target`。
- **AppImage**（`build-appimage.mjs` 与 `AppRun`，仅 x86_64）：不捆绑 WebKitGTK / GTK。挂载点随外壳退出卸载，而 daemon 脱离外壳常驻、插件又要用内置 Python，所以 `AppRun` 首次运行（或 AppImage 换了版本）把 `duohelm`、`uv`、插件、wheels、Python 与渠道标记（`archive`，用户可写，更新器可原地替换）复制到 `${XDG_DATA_HOME:-$HOME/.local/share}/duohelm/appimage-runtime`，再用该目录里的内核启动外壳；同版本再次运行不重装（不会把更新器升级过的内核还原），换版本前先请旧内核 `shutdown --wait 30s`，复制到 `.new` 后原子改名，`.lock` 目录串行化并发启动。appimagetool 默认下载固定版本并校验 SHA-256（需联网），也可用 `--appimagetool` 指定。
- `verify-linux.sh <deb|appimage> <文件> <desktop|cli> <SemVer>`：deb 需 root，校验元数据 → `apt-get install` → `dpkg -V` → 离线建插件环境 → 卸载无残留；AppImage 校验落地目录、渠道标记、不重装与离线建环境。由 P8.3b 在 22.04 / 24.04 / Debian 12 容器里调用。

## 测试

离线测试放在 `scripts/packaging-*.test.mjs`（被 `node --test "scripts/*.test.mjs"` 与 CI 覆盖）：版本号与矩阵校验、tar.gz / zip 写入器的独立读回与确定性、pyproject 改写与锁文件可迁移断言、构建白名单与版本注入、暂存布局、签名钩子、`installer.nsi` 的静态约束（`SetRegView 64`、不整体递归删除安装目录、`File` 清单与暂存布局一致、卸载覆盖全部根文件、注册表项成对）、`verify-nsis.sh` 与 `verify-zip.sh` 的参数校验。外部命令（go、uv、makensis、签名钩子）一律用注入的假执行器，不联网、不读宿主机配置。

`scripts/packaging-macos.test.mjs` 与 `scripts/packaging-linux.test.mjs`（P8.3a-2）覆盖：`Info.plist`、Mach-O 判定、签名 / 公证环境变量门控与调用顺序（假执行器）、`assemble-app.sh` / `launcher.sh` / `AppRun` 在沙箱里的真实运行、bash 3.2 与 BSD `install` 的静态守卫、deb 的 control / Depends / 版本转换 / 文件树 / `postrm`、systemd 单元与 `.desktop` 渲染、`baseline-build.sh --print-only` 与各验包脚本的参数校验。

`makensis` 编译、静默安装 / 卸载、真实的 hdiutil / codesign / notarytool / stapler、dpkg-deb、appimagetool、docker 基线容器构建与 `apt` 安装的实跑需要对应的原生 runner 与工具链（也不能离线，部分需要苹果证书），不在这些离线测试里，由 P8.3b 的发布流水线用 `verify-nsis.sh`、`verify-zip.sh`、`verify-dmg.sh` 与 `verify-linux.sh` 覆盖。

## 发布流水线与验包（P8.3b）

### `verify-no-probes.mjs`：发布物绝不含 probes/ 与 eltdx

```sh
node packaging/verify-no-probes.mjs <目录|.zip|.tar.gz|.tgz|.tar|.deb>...
```

递归扫描目录、展开压缩包 / deb 并逐条检查条目名。判定（`lib/validate.mjs`，构建期的 `assertNoForbidden` 是同一口径）：任何位置出现 `probes/` 路径段，或探针 / 发布方工具的文件名（`probes/` 每个模块目录名、`check71` / `check72` / `check74` / `mock-daemon`、离线签名工具 `duohelm-sign`；忽略一个 `.exe`），或只许个人使用的 eltdx（任一段把连续的 `-` `_` `.` 统一成一个 `-` 后是 `eltdx`、`duohelm-eltdx` 或以它们加 `-` 开头：插件目录、入口包、wheel、源码包、`dist-info`），即为违规。匹配大小写不敏感、两种分隔符、忽略末尾的点与空格与 NTFS 流后缀。`scripts/packaging-verify.test.mjs` 枚举 `probes/`、`probes/p7-desktop-shell/cmd` 与 `internal/update/cmd`，新增探针或命令却没登记到 `FORBIDDEN_NAMES` 时测试失败。

- **退出码**：0 通过；1 发现违规（逐条打印）；2 没能完成检查——路径不存在、压缩包损坏 / 截断 / 有歧义、格式不支持、外部解压命令缺失，或一个条目都没扫到。“什么都没测到”与“读不懂”都不是通过。
- **Fail-Closed 的读取器**（`lib/inspect.mjs`，只读条目名）：tar 同时检查 ustar 前缀、GNU 长名与 pax `path` / `linkpath`，按 pax `size` 跳过数据，拒绝目录 / 链接条目带非零 size、稀疏文件、校验和错误与结束标记之后的非零数据；zip 要求中央目录与本地头名字一致，同时检查 Info-ZIP Unicode Path 扩展与 UTF-8 / Latin-1 两种解读，拒绝 zip64、前置数据与多个末尾目录结束记录；deb 展开 `control.tar.*` 与 `data.tar.*`（gzip 用内置 zlib，xz / zstd / bzip2 调用系统的 `xz` / `zstd` / `bzip2`，缺失时退出码 2）；链接目标也要检查；解压后字节数有上限。扫描提前结束（超限、校验和错误、识别出不是 tar）时一定关闭上游迭代器，外部解压子进程与文件流不泄漏。CLI 入口（`verify-no-probes.mjs`、`release-manifest.mjs`、`release-ci.mjs`、`build.mjs`）经 `lib/direct-run.mjs` 的 `isDirectRun` 判断，Windows 上路径只有大小写不同时仍视为直接运行，经目录联接或符号链接运行时与真实路径行为一致，不会静默退出 0。
- 目录里按**文件头**判定压缩包（`.whl` 与改了名的压缩包同样展开），符号链接不跟随。
- **不展开的内容**：NSIS 安装包、DMG、AppImage 本身（Node 读不了，扫描目录时打印 NOTE，单独作为参数传入则退出码 2）——流水线分别扫描 NSIS 的暂存目录、挂载后的 DMG 与 `--appimage-extract` 解出的目录；压缩包内部再嵌套的压缩包（如 deb 里的 wheel）只检查它的条目名。

### `release-manifest.mjs`：校验和与更新清单

`node packaging/release-manifest.mjs --dir <制品目录> --version <SemVer> --base-url <https://…> --manifest <manifest.json> --checksums <SHA256SUMS>`：目录里只允许 `build.mjs` 产出的制品及其 `.sha256`（文件名必须正好是该版本下某个合法组合的名字，旁路摘要与实测一致），否则报错。清单字段口径与 `internal/update/manifest.go` 一致；AppImage 的格式不在清单的 `format` 集合里，只进 `SHA256SUMS`。

### `release-package.yml`

只由 `workflow_dispatch`（输入严格 SemVer 版本号与 `dry_run`，默认 `true`）与 `v*` tag 触发，不挂 `pull_request` 与分支 push，默认权限只读（只有 `publish` job 有 `contents: write`），第三方 action 固定到 SHA，只有 `sign` job 的一个步骤读测试私钥 Secret。`meta` 解析并校验版本号与 Tag（发布时另查 `origin/main` 祖先链与同名 Release）并输出发布渠道与归档时间戳；`build` 在五个原生 runner（linux amd64 / arm64、windows amd64、macOS arm64 / amd64）上构建并验包后上传制品；`release` 汇总、再扫描最终发布集合、生成校验和与未签名清单并用临时测试密钥自检（`dry_run` 到此为止）；发布时预发布版再经 `sign`（Environment `release-prerelease`）→ `publish`（Draft、上传、自动公开、覆盖 `channel-prerelease`）→ `verify-published`（真实下载自检），正式版不签名，`publish` 只上传未签名清单并停在 Draft。完整契约见 [打包、uv 引导与自动更新](../docs/subsystems/packaging-update.md)“发布流水线”，发布流程、正式版离线签名与密钥轮换见同页“发布流程与正式版离线签名”。判定逻辑在 `release-ci.mjs`（触发上下文、发布集合与摘要校验、资产核对、自检结果、跳转链白名单），由 `scripts/packaging-release-ci.test.mjs` 覆盖。

压缩包内文件的修改时间：`meta` 用 `release-ci.mjs epoch` 算出 `SOURCE_DATE_EPOCH`，五个平台共用。从 Tag 运行时是打 Tag 时间（附注 Tag；轻量 Tag 没有自己的时间，用提交时间），从分支 `dry_run` 时是提交时间；`build` 在构建前用 `check-epoch` 拒绝空值。zip 的时间按 UTC 写入且不带时区，解压工具通常直接当作本地时间显示，会与打 Tag 的本地时间相差一个时区；tar.gz 没有这个问题。这里只固定时间来源，不保证 deb、AppImage、NSIS 与 DMG 重复构建后逐字节一致。

| 平台 | 构建 | 验包 |
| --- | --- | --- |
| Linux（`ubuntu-latest`、`ubuntu-24.04-arm`） | `linux/baseline-build.sh`（ubuntu:22.04 容器）：cli 压缩包、cli / desktop deb、desktop AppImage（仅 amd64） | `verify-no-probes.mjs`；在 ubuntu:22.04 / ubuntu:24.04 / debian:12 容器里 `verify-linux.sh deb`；amd64 上 `verify-linux.sh appimage`，并 `--appimage-extract` 后再扫描 |
| Windows（`windows-latest`） | cli / gateway / desktop 压缩包、gateway / desktop NSIS | 扫描暂存目录与 zip；`windows/verify-nsis.sh` 静默安装 / 卸载；`windows/verify-zip.sh` 解压校验桌面绿色版 |
| macOS（`macos-latest`、`macos-15-intel`） | cli 压缩包、desktop DMG（未签名） | 扫描暂存目录、tar.gz 与挂载后的 DMG；`macos/verify-dmg.sh … unsigned` |

`release` job 的临时测试密钥（`key_id=test-release`）只用来验证“清单契约 + 签名工具”整条链路：私钥与 `duohelm-sign` 都在 `RUNNER_TEMP`，上传目录只有 `manifest.json`、`manifest.json.sig`、`SHA256SUMS` 与公钥，任何渠道的信任集里都没有这把公钥，它不是更新源。真正随 Release 发布的清单由 `sign` job 用 `prerelease-2026` 签名（预发布），正式版由 Maintainer 离线签名。Windows 代码签名与 macOS 签名 / 公证保持环境变量门控且这里不设置（产出未签名产物），启用方式见上文各节。`scripts/packaging-release.test.mjs` 静态守住触发器、权限（唯一写权限在 `publish`）、SHA 固定、Secret 与 Environment 的位置、`dry_run` 默认值、不上传暂存目录与私钥、每个平台都调用验包与 `verify-no-probes.mjs`、构建矩阵与发布集合一致等结构约束（`release-package.yml` 平时不会在 PR CI 里运行）。

### 发布与正式版离线签名（Issue #151 U3）

本目录的脚本与 `release-package.yml` 只负责构建、验包、生成**未签名**的清单并上传；谁来签名取决于发布渠道（由版本号决定，见上文“发布渠道与内置更新配置”）：

- **预发布版**（`v0.1.0-alpha.1` 这类带预发布标识的 Tag）：全自动。`sign` job 用 Environment `release-prerelease` 的 Secret `UPDATE_SIGNING_KEY_PRERELEASE`（`key_id` 为 `prerelease-2026`）签名，`publish` 创建 Draft、上传、自动公开并覆盖 `channel-prerelease` 的清单，`verify-published` 做发布后真实下载自检。
- **正式版**：流水线**不签名**，`publish` 只上传全部制品与未签名的 `manifest.json`（没有 `manifest.json.sig`）并停在 Draft。Maintainer 在离线机器上用正式私钥（`stable-2026`，不入库、不入任何 CI）依次执行：`gh release download` 取回 `manifest.json` 与 `SHA256SUMS` 并人工核对 → 用该 Tag 的源码 `go build -o duohelm-sign ./internal/update/cmd/duohelm-sign` → `duohelm-sign sign -key stable-2026.key -id stable-2026 -manifest manifest.json -out manifest.json.sig` → `duohelm-sign verify` 与新构建的 `duohelm update check --offline-dir` 本地验签（篡改 1 字节必须失败）→ `gh release upload` 上传 `.sig` → `gh release edit --draft=false --latest` 公开 → 匿名下载与 `duohelm update check` 做发布后自检。清单有效期是生成后 30 天，超期 `duohelm-sign sign` 拒绝签名。逐步命令与核对项见 [打包、uv 引导与自动更新](../docs/subsystems/packaging-update.md)“发布流程与正式版离线签名”第二节。
- **密钥轮换**：信任公钥是 `internal/updatecli/builtin` 里的编译期常量，先发一个新旧公钥并存的版本（仍用旧私钥签），再改用新私钥签名，最后下线旧公钥，不可一步切换（落后的客户端会得到未知密钥错误，只能手动更新）。步骤见同页第三节。
- **跳转域名变化**：更新源白名单写死 `github.com:443` 与 `release-assets.githubusercontent.com:443`，不用通配。GitHub 改变资产下载的跳转域名时，发新版更新白名单；旧客户端无法自动发现或下载（Fail-Closed），只能手动更新。步骤见同页第四节。
