# 打包（packaging）

Issue #87 P8.3a-1：三平台共用的构建入口、无桌面包（CLI / 网关）的 `.tar.gz` / `.zip`，以及 Windows NSIS 安装包。
本目录只有 Node.js（≥ 22）脚本与一个 NSIS 脚本，不引入任何第三方依赖。

## 构建入口

```sh
node packaging/build.mjs --product <cli|gateway|desktop> --format <archive|nsis> --version <SemVer> \
     --out <输出目录> --uv-bin <uv 可执行文件> [--goos <os> --goarch <arch>] [--makensis <路径>] [--skip-runtime]
```

| 产品 | 格式 | 平台 | 产物 |
| --- | --- | --- | --- |
| `cli`（`duohelm`：内核 / CLI / TUI） | `archive` | windows/amd64、linux/amd64、linux/arm64、darwin/amd64、darwin/arm64 | `duohelm-<版本>-<os>-<arch>.tar.gz`（Windows 为 `.zip`） |
| `gateway`（`duohelm-gateway`） | `archive`、`nsis` | windows/amd64 | `duohelm-gateway-<版本>-windows-amd64.zip` / `…-setup.exe` |
| `desktop`（`duohelm-desktop.exe` + `duohelm.exe`） | `nsis` | windows/amd64 | `duohelm-desktop-<版本>-windows-amd64-setup.exe` |

其他组合一律拒绝。每个产物旁写一个 `<产物>.sha256`。输出已存在时拒绝覆盖。

- **版本号**必须是严格 SemVer（口径与 `internal/update/semver.go` 相同：无前导 0、无 `+build`、无 `v` 前缀）。`dev` 等未注入的版本无法被更新器识别为可更新，所以拒绝打包。版本经 `-ldflags "-s -w -X main.version=<版本>"` 注入；桌面外壳在 Windows 上另加 `-H windowsgui`。
- **只编译白名单里的三个包**（`./kernel/cmd/duohelm`、`./gateway/cmd/duohelm-gateway`、`desktop` 模块的 `./cmd/duohelm-desktop`），从不使用 `./...`；`GOFLAGS` 显式清空，不受宿主环境影响。`probes/` 是独立模块，不可能被编进来；暂存完成后对整棵树、写入压缩包的条目名再各断言一次“没有 `probes` 路径段”（大小写不敏感）。P8.3b 的发布验包复用同一判定（`packaging/lib/validate.mjs` 的 `assertNoForbidden`）。
- **完整构建要在目标平台的原生 runner 上进行**：内置 Python 与 wheel 需要运行目标平台的 `uv` 与 `pip`。`--uv-bin` 跟随符号链接后必须是普通文件（Homebrew 等的链接形式可用，暂存为普通文件；悬空或指向目录拒绝），其版本必须等于 `Taskfile.yml` 的 `UV_VERSION`（目标平台不是宿主时无法运行它，只能由发布流水线保证）。`--skip-runtime` 只用于开发与测试（可交叉构建），产物没有内置 Python 与 wheel，**不能离线建环境，不得发布**。
- 压缩包用自研的确定性写入器：固定修改时间（2020-01-01，或 `SOURCE_DATE_EPOCH`）、条目排序、uid / gid 为 0、权限只有 0755 / 0644、不含符号链接，同输入产出同字节。包内只有一个顶层目录 `<产物名去掉扩展名>/`，满足更新器 `internal/update` 对“压缩包根或唯一顶层目录里找到新二进制”的约定，并能通过它的安全解压器（拒绝链接、PAX 头、反斜杠、冒号、以点或空格结尾的名字）。

## 统一产物布局

三平台、压缩包与 NSIS 共用同一套暂存布局（单一真相源是 `packaging/lib/stage.mjs` 的文件头注释）：

```text
duohelm[.exe]                  内核 / CLI（cli、desktop）
duohelm-desktop.exe            桌面外壳（desktop）
duohelm-gateway[.exe]          网关宿主（gateway）
uv[.exe]                       随附 uv，与二进制同目录（pyenv.ResolveUV 据此定位）
.duohelm-install-channel       安装渠道标记：archive 或 nsis（internal/update.DetectChannel 据此选替换策略）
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

内置 python-build-standalone，版本固定为 `lib/stage.mjs` 的 `PYTHON_VERSION`，经固定版本的 `uv python install` 取得，只复制真实的 `cpython-<版本>-…` 目录（跳过 uv 建立的小版本别名链接）。Linux / macOS 的发行版内部带相对符号链接（`bin/python`、`lib/libpython3.12.so` 等），暂存时受限解引用成普通文件（`copyTree` 的 `dereferenceInside`）：链接经 realpath 解析后必须严格落在该 `cpython-…` 目录内且是普通文件，越界、悬空、指向目录一律拒绝，保留可执行位；`copyTree` 默认（插件源码暂存等）仍拒绝任何符号链接。运行时 `duohelm daemon --auto-setup-venv --offline-venv --wheel-dir wheels --python-dir python` 让 `pyenv` 以 `UV_PYTHON_DOWNLOADS=never`、`UV_PYTHON_PREFERENCE=only-managed`、`UV_PYTHON_INSTALL_DIR=<包>/python` 运行 uv（`--python-dir` 与 `pyenv.Options.ManagedPythonOnly`，见 [插件进程托管引擎](../docs/subsystems/plugin-supervisor.md)）。环境放在用户数据目录，安装目录保持只读。

网关宿主没有内置环境准备（`--plugin-dir` 要求插件目录里已有 `.venv`），所以网关包带 `setup-plugin.cmd`，用同样的离线设置建 `plugins/sim-echo/.venv`；NSIS 安装程序在安装时自动运行它，压缩包需手工运行一次。

## Windows NSIS（`windows/`）

- `installer.nsi`：桌面版与网关版共用，由 `build.mjs --format nsis` 经 `windows/build-nsis.mjs` 调用 `makensis`（`/DPRODUCT /DVERSION /DVERSION_NUM /DSTAGE /DOUTFILE`），不手工调用。
- 来自探针 P7c 的坑点已规避：安装、卸载、`.onInit`、`un.onInit` 与两个 Section 都 `SetRegView 64`（卸载程序是独立进程，视图要单独设）；静默卸载同步等待要用 `uninstall.exe /S _?=<目录>`；WebView2 只做检测与提示（桌面版），不内置引导程序、不联网下载；所有 `MessageBox` 带 `/SD`，静默模式不会卡住。
- 与更新器的约定：`<安装包> /S /D=<目录>`（`/D=` 必须是最后一个参数）静默安装；安装目录里有内容为 `nsis` 的渠道标记。更新后更新器用 `<安装后的主程序> --version` 校验。
- **卸载只删自己放进去的东西**：根目录文件逐个 `Delete`，`plugins`、`wheels`、`python` 三个自有子目录整体 `RMDir /r`，**绝不** `RMDir /r $INSTDIR`（用户可能把安装目录选在别人的目录上）。升级时把仍可能被占用的 exe 改名为 `*.old` 再覆盖，并先让旧内核 `duohelm.exe shutdown --wait 30s`。
- 桌面版开始菜单快捷方式带 `--plugins-dir "$INSTDIR\plugins" --daemon-arg=--auto-setup-venv --daemon-arg=--offline-venv --daemon-arg=--wheel-dir=… --daemon-arg=--python-dir=…`，所以首次启动时内核在用户数据目录离线建插件环境。
- `verify-nsis.sh <desktop|gateway> <安装包> <安装目录> <SemVer>`（Git Bash，需要管理员权限）：静默安装 → 校验文件、渠道标记、64 位视图里的卸载项与 `--version`（网关另校验 `.venv`）→ 在安装目录放一个“别人的文件” → `uninstall.exe /S _?=<目录>` 静默卸载 → 校验自有文件与注册表项都已清理、“别人的文件”还在。安装目录含空白或引号时以退出码 2 拒绝（Git Bash 会给这类参数自动补引号，NSIS 的 `/D=` 与 `_?=` 遇到引号会静默忽略而装进默认的 Program Files 目录）。由 P8.3b 的发布流水线调用。

### 代码签名（可选）

仓库不保管证书与私钥。发布环境设置 `DUOHELM_SIGN_HOOK`（绝对路径的 `.exe` 或 `.mjs`；`.cmd` / `.bat` 被拒绝，不存在或为空即报错）后，构建在“打包前”对自己编译的可执行文件（`duohelm.exe`、`duohelm-desktop.exe`、`duohelm-gateway.exe`）与“生成后”对 NSIS 安装包各调用一次 `<钩子> <文件>`；钩子非零退出即整个构建失败（Fail-Closed）。不签随附的 `uv.exe` 与 Python（保留上游签名）。未设置时只提示并产出未签名产物。

已知边界：NSIS 内嵌的 `uninstall.exe` 不在签名范围内（需要 `!uninstfinalize` 两遍构建，留给有证书的发布环境）。

## 测试

离线测试放在 `scripts/packaging-*.test.mjs`（被 `node --test "scripts/*.test.mjs"` 与 CI 覆盖）：版本号与矩阵校验、tar.gz / zip 写入器的独立读回与确定性、pyproject 改写与锁文件可迁移断言、构建白名单与版本注入、暂存布局、签名钩子、`installer.nsi` 的静态约束（`SetRegView 64`、不整体递归删除安装目录、`File` 清单与暂存布局一致、卸载覆盖全部根文件、注册表项成对）、`verify-nsis.sh` 的参数校验。外部命令（go、uv、makensis、签名钩子）一律用注入的假执行器，不联网、不读宿主机配置。

`makensis` 编译、静默安装 / 卸载的实跑需要 Windows 原生 runner 与 NSIS，不在这些离线测试里，由 P8.3b 的发布流水线用 `verify-nsis.sh` 覆盖。
