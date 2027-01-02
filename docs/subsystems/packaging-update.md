# 打包、uv 引导与自动更新（Packaging, uv Bootstrap & Auto-Update）

> **目前实现到 Issue #151 U3**（在 Issue #87 P8.4b 之上）：插件环境准备 `internal/pyenv`（P8.1a、P8.1b）、自研更新模块 `internal/update` 与共用命令逻辑 `internal/updatecli`（P8.2a–P8.2c）、有序停机 RPC（P8.0）、三平台打包 `packaging/`（P8.3a-1、P8.3a-2）、发布打包工作流与“不含 `probes/`”机械校验（P8.3b）、探针 P8（P8.4a）与依赖边界 `archtest` R33–R37（P8.4b），以及按发布渠道编译期注入的内置更新源与信任公钥 `internal/updatecli/builtin`（Issue #151 U1，依赖边界 R38）、发布流水线的签名与自动发布（Issue #151 U2，见“发布流水线”），以及发布流程、正式版离线签名操作手册、密钥轮换与跳转域名变化的处理（Issue #151 U3，见“发布流程与正式版离线签名”，仅文档）。**仍然没有任何业务功能**；各平台代码签名凭证未接入（见“已知边界”）。

本页是这块子系统的契约入口：只写职责边界、单一真相源、运行时路径、约束与验证命令，实现细节与易变的参数以链接到的源码和各包注释为准。

## 职责与边界

这个子系统让一份发布物在**没有预装 Python 的用户机器**上装得上、跑得起来，并能被**签名的更新包安全地替换**。它由四块互相只经窄接口连接的部件组成：

| 部件 | 负责 | 不负责 |
| --- | --- | --- |
| 插件环境准备 `internal/pyenv` | 按插件目录的 `duohelm.toml` + `pyproject.toml` + `uv.lock`，经随附的 `uv sync --frozen --no-dev` 把独立 `.venv` 建到**数据目录**（`<数据目录>/venvs/<plugin_id>-<uv.lock SHA-256 前 12 位>`，该目录属于另一份程序或无法判断时末尾再加 `-<内置 Python 目录哈希前 8 位>`）；幂等、核对环境指向的 Python、失败清理、隔离宿主机 `uv` / `pip` / `PYTHON*` 环境 | 拉起插件进程（`supervisor` 永远不创建环境）；下载 Python；清理旧环境 |
| 更新模块 `internal/update` | 清单契约与 Ed25519 验签（防降级、防冻结）、更新包安全解压、经 `internal/egress` 的流式下载校验、固定顺序的更新编排、安装渠道判定与四个渠道的替换 / 回滚 | 命令行与终端交互（`internal/updatecli`）；停 daemon 的具体手段与业务门禁（由调用方注入）；写审计 |
| 更新命令 `internal/updatecli` + `kernel/cli`、`gateway/cmd/duohelm-gateway` | `update check` / `update apply`：来源（镜像站 URL 或离线目录）、信任公钥、确认提示、退出码；经 `kernel/client` 调 `Shutdown` 停内核 | 签名、解压、下载（都在 `internal/update`）；写审计（CLI 受 R1 约束不持有数据库） |
| 打包 `packaging/` 与发布工作流 | 三平台共用的构建入口、统一产物布局、随附 `uv` 与内置 Python 与预构建 wheel、NSIS / DMG / deb / AppImage / 压缩包、`systemd --user` 单元、发布物“不含 `probes/` 与 eltdx”校验、签名清单生成与发布流水线（签名、Draft 发布、发布后自检） | 真实证书与私钥（仓库不保管，签名与公证由环境变量门控）；签名私钥（正式私钥离线保管，测试私钥只在 CI 的 Environment Secret 里） |

不在范围内：deb 渠道与 Windows 桌面绿色版的自动替换（只做“检查与提示”）、把数据放在程序目录里的“便携模式”、Windows MSI（P7 选定 NSIS）、Fedora RPM / Flatpak / Snap、交易日历在线更新、任何业务插件。

## 单一真相源

| 内容 | 源码 |
| --- | --- |
| `uv` 版本 | [`Taskfile.yml`](../../Taskfile.yml) 的 `UV_VERSION`（全仓唯一真源，`scripts/check-repo-guards.mjs` 强制核对；打包随附的 `uv` 必须与之同版本） |
| `uv` 定位与环境准备 | [`internal/pyenv/uv.go`](../../internal/pyenv/uv.go)（`ResolveUV`）、[`internal/pyenv/envpython.go`](../../internal/pyenv/envpython.go)（环境指向的 Python 是否可用、选择环境目录）、[`internal/pyenv/pyenv.go`](../../internal/pyenv/pyenv.go)（`EnsureEnv`、`Options`、环境目录与完成标记、隔离的 `UV_*` 环境） |
| daemon 与 CLI 接入 | [`kernel/cmd/duohelm/venvsetup.go`](../../kernel/cmd/duohelm/venvsetup.go)（`--auto-setup-venv`）、[`kernel/cli/pluginsetup.go`](../../kernel/cli/pluginsetup.go)（`duohelm plugin setup`）；环境目录与插件目录分离见 [插件进程托管引擎](plugin-supervisor.md)（`Options.VenvDir`） |
| 更新清单、签名与防降级 / 防冻结 | [`internal/update/manifest.go`](../../internal/update/manifest.go)、[`trust.go`](../../internal/update/trust.go)、[`update.go`](../../internal/update/update.go)（包注释是处理顺序的契约）、[`semver.go`](../../internal/update/semver.go)、[`strictjson.go`](../../internal/update/strictjson.go) |
| 安全解压 | [`internal/update/extract.go`](../../internal/update/extract.go) |
| 下载与编排 | [`internal/update/download.go`](../../internal/update/download.go)、[`apply.go`](../../internal/update/apply.go)（`Updater.Apply`、`PreApplyGuard`、`StopDaemonFunc`） |
| 渠道判定与替换 | [`internal/update/channel.go`](../../internal/update/channel.go)、[`installer.go`](../../internal/update/installer.go)、[`install_archive.go`](../../internal/update/install_archive.go)、[`install_macos.go`](../../internal/update/install_macos.go)、[`install_nsis.go`](../../internal/update/install_nsis.go)、[`install_deb.go`](../../internal/update/install_deb.go) |
| 内置更新源与信任公钥 | [`internal/updatecli/builtin/builtin.go`](../../internal/updatecli/builtin/builtin.go)（按渠道写死的 `Sources`、默认清单地址与公钥常量，渠道名经 `-ldflags -X` 注入）、[`packaging/lib/validate.mjs`](../../packaging/lib/validate.mjs)（`RELEASE_CHANNELS` 与渠道推导）、[`packaging/lib/stage.mjs`](../../packaging/lib/stage.mjs)（`-ldflags` 注入）；装配点 [`kernel/cmd/duohelm/main.go`](../../kernel/cmd/duohelm/main.go) 与 [`gateway/cmd/duohelm-gateway/main.go`](../../gateway/cmd/duohelm-gateway/main.go) 的 `updateEnv()` |
| 更新命令 | [`internal/updatecli/updatecli.go`](../../internal/updatecli/updatecli.go)、[`kernel/cli/update.go`](../../kernel/cli/update.go)、[`gateway/cmd/duohelm-gateway/update.go`](../../gateway/cmd/duohelm-gateway/update.go)；命令语义另见 [CLI 与 TUI](cli-tui.md)“更新命令” |
| 离线签名工具（不随客户端分发） | [`internal/update/cmd/duohelm-sign`](../../internal/update/cmd/duohelm-sign/main.go) |
| 有序停机与更新审计 | [`kernel/internal/api/shutdown.go`](../../kernel/internal/api/shutdown.go)（`kernel.shutdown`，见 [控制 API](control-api.md)“有序停机”）、[`kernel/internal/runver`](../../kernel/internal/runver/runver.go)（`kernel.updated`，迁移 `0070_run_version.sql`，见 [本地存储](storage.md)“内核版本记录”） |
| 打包 | [`packaging/README.md`](../../packaging/README.md)（构建入口、统一产物布局、各平台细节与坑点）、[`packaging/build.mjs`](../../packaging/build.mjs)、[`packaging/lib/stage.mjs`](../../packaging/lib/stage.mjs)（暂存布局的文件头注释）、[`packaging/verify-no-probes.mjs`](../../packaging/verify-no-probes.mjs)、[`packaging/release-manifest.mjs`](../../packaging/release-manifest.mjs) |
| 发布与实测工作流 | [`.github/workflows/release-package.yml`](../../.github/workflows/release-package.yml)（P8.3b、Issue #151 U2）、[`packaging/release-ci.mjs`](../../packaging/release-ci.mjs)（发布判定逻辑：触发上下文、发布集合与摘要校验、资产核对、自检结果与跳转链白名单）、[`.github/workflows/probe-p8.yml`](../../.github/workflows/probe-p8.yml)（P8.4a，仅手动） |
| 实测探针与结论 | [`probes/p8-packaging-update`](../../probes/p8-packaging-update/README.md) |
| 依赖边界 | [`kernel/archtest/rules_test.go`](../../kernel/archtest/rules_test.go) 的 R33–R38 与 [`kernel/archtest/doc.go`](../../kernel/archtest/doc.go) |

## 主运行时路径

### 一、首次运行：免预装 Python 地建出插件环境

1. 安装包按统一布局放下 `duohelm`、随附 `uv`、`plugins/`、`wheels/`、`python/`（内置 python-build-standalone）与渠道标记 `.duohelm-install-channel`；安装目录可以是只读的。
2. `duohelm daemon --auto-setup-venv --offline-venv --wheel-dir wheels --python-dir python`（桌面外壳与 `systemd --user` 单元替用户带上这些参数）在**每个插件拉起之前**调 `pyenv.EnsureEnv`：校验插件目录里的 `duohelm.toml` / `pyproject.toml` / `uv.lock` 都是普通文件（缺失或符号链接逃逸 Fail-Closed）→ 环境已就绪（完成标记里的 `uv.lock` SHA-256 一致、解释器是普通文件、`pyvenv.cfg` 的 `home` 仍指向 `--python-dir` 内有效的 Python）则跳过 → 否则 `uv sync --frozen --no-dev` 到数据目录，并设 `UV_PYTHON_DOWNLOADS=never`、`UV_PYTHON_PREFERENCE=only-managed`、`UV_PYTHON_INSTALL_DIR=<包>/python`，继承来的 `UV_*`、`PIP_*`、`PYTHON*`、`VIRTUAL_ENV` 一律剔除。
3. 成功后环境目录经 `LaunchSpec.VenvDir` 交给 supervisor 的默认命令构造器；失败（找不到 `uv`、缺 `uv.lock`、非零退出、超时）使该插件进入 `failed` 并带原因，**不影响其他插件**。`duohelm plugin setup` 用同一口径在 daemon 之外一次性建好。
4. 网关宿主 `duohelm-gateway` 目前**没有接入** `pyenv`：它要求 `--plugin-dir` 里已有 `.venv`，所以网关包带 `setup-plugin.cmd` 用同样的离线设置建环境（NSIS 安装时自动运行）。

依赖交付与 Python 来源由两个已确认的门禁决定（Maintainer 已确认，见 [平台技术选型决策记录](../decisions/platform-tech-stack.md)）：

- **`PKG_DEPS` 方案 (b)**：发布打包期预构建 `duohelm-sdk` 与 `duohelm-proto` 的 wheel，放进随附的 `wheels/`，并为发布产物生成脱离相对路径、全部来自本地 wheels 目录的 `pyproject.toml` 与 `uv.lock`；产物不携带 `sdk/python` 与 `gen/python` 源码，仓库开发态的 editable 路径依赖保持不变。
- **`PY_RUNTIME` 默认推荐**：随包内置 python-build-standalone（`install_only_stripped`），运行时设 `UV_PYTHON_DOWNLOADS=never`、`UV_PYTHON_PREFERENCE=only-managed` 与 `UV_PYTHON_INSTALL_DIR`。

### 二、更新：验签 → 下载 → 门禁 → 停内核 → 替换 → 失败回滚

`duohelm update apply`（网关为 `duohelm-gateway update apply`）：

1. **确认**：`--yes`，或标准输入是终端并输入 `update`；否则在任何网络请求与文件改动之前以用法错误（退出码 2）拒绝。
2. **渠道判定** `DetectChannel`：读安装标记，或在结构上无歧义的位置（`.app` 包内、`/usr/bin` 等 dpkg 管理目录）判定；判不出或自相矛盾返回 `ErrUnknownChannel`，**不默认当作 `archive`**。
3. **验签**（`Verifier.Open`）：对 `manifest.json` 的**原样字节**在内置 / `--pubkey-file` 的信任集合里验 Ed25519 签名，通过后才把同一份字节交给严格解码器（键名大小写敏感、重复键与未知键拒绝、所有字段必填），不做规范化，所以“被签名的字节”与“被解析的字节”不会分叉；随后 `expires_at` 防冻结（`ErrManifestExpired`）、版本比较（`dev` 构建 `ErrDevVersion`、目标低于当前 `ErrDowngrade`、等于当前 `ErrUpToDate`、当前低于 `min_from_version` `ErrBelowMinFrom`）。
4. **下载校验**：只经 `internal/egress`（白名单只取自调用方内置的更新源常量，强制 HTTPS，不读代理环境变量）流式写入同分区的私有暂存文件，边下边算 SHA-256，字节上限取清单 `size` 与调用方上限的较小者；摘要不符 `ErrChecksumMismatch`、超限 `ErrDownloadTooLarge`；正文读取结束时 ctx 已取消或超时则返回 ctx 的错误，优先于其他判断；失败一律删除暂存文件。`--offline-dir` 不发任何网络请求，但校验口径一致。
5. **安全门禁** `PreApplyGuard`（调用方注入；nil 不是放行）→ **停内核** `StopDaemonFunc`：CLI 经 `kernel/client` 调 `Shutdown`，请求里带 `update_to_version` 与 `artifact_sha256`，daemon **先写 `kernel.shutdown` 审计、落库后才触发**与 `SIGTERM` 相同的有序停机，CLI 再 `WaitStopped`；内核没在运行视为没有可停的 daemon（不写审计）。
6. **渠道替换**（`Installer.Install`），失败时编排层调 `Rollback`（只撤销本次 `Install` 自己做过的改动）：

| 渠道 | 行为 |
| --- | --- |
| `archive`（无桌面压缩包、AppImage 落地目录；目录用户可写。Windows 桌面绿色版见下一行） | 安全解压到暂存 → 旧二进制改名 `.bak` → 新二进制就位（POSIX `0755`）→ `--version` 冒烟 → 通过才清理 `.bak`；任一步失败还原 `.bak`。Windows 上正在运行的旧 exe 无法立即删除，`.bak` 留到下次更新清理 |
| `archive` 且可执行文件旁有 `duohelm-desktop.exe`（Windows 桌面绿色版，Issue #160） | **只做“检查与提示”**：`ArchiveInstaller.Preflight` 在下载与停 daemon 之前返回 `DesktopManualUpgradeError`（`ErrManualUpgrade`），给出要下载的文件名与步骤。原因：制品固定按组件 `duohelm` 选择，会下到命令行版压缩包，而本安装器只替换主二进制，桌面外壳、插件与 wheels 会留在旧版本却报告成功；提示因此也不引用清单里的下载地址。查询该文件时出现“不存在”以外的错误按未知处理并拒绝，`update check` 经 `channel_error` 报告 |
| `macos-app` | **整体替换 `.app` 包**（替换包内单个文件会破坏代码签名与公证），替换前后 `codesign --verify`，失败还原旧 `.app` |
| `nsis`（Windows） | 有序停机后静默执行经验签的新安装包，安装包自己负责替换，更新器校验安装后版本；执行之后无法回滚 |
| `deb` | **只做“检查与提示”**（新版本与下载地址 / apt 命令），在下载之前返回 `ManualUpgradeError`，绝不自行替换，避免与 `dpkg` 数据库不一致 |

7. **新版本 daemon 启动**：`runver.Record` 在 `kernel.start` 之前、同一写事务里比较“上次运行的版本”，版本变化就写 `kernel.updated`（`from_version`、`to_version`）。因此一次完整更新的审计顺序是 `kernel.shutdown` → `kernel.stop` → `kernel.updated` → `kernel.start`（三平台探针实测，见下）。

更新器**不重启 daemon**：更新（或失败回滚）之后 daemon 保持停止，输出会提示用户启动；服务端版 deb 的 `systemd --user` 单元用 `Restart=on-failure`，有序停机退出码为 0，不会被立刻拉回来。

## 内置更新配置与发布渠道（Issue #151 U1）

发布构建里的 `duohelm` 与 `duohelm-gateway` 在编译期内置更新源白名单、默认清单地址与信任公钥，按**发布渠道**取值（`internal/updatecli/builtin`，由两个二进制入口的 `updateEnv()` 装配进 `updatecli.Env`）：

| 渠道 | 判定 | 默认清单地址（`DefaultManifestURL`） | 信任公钥 |
| --- | --- | --- | --- |
| `stable`（正式） | 版本号不带预发布标识 | `https://github.com/xiaoapple0/DuoHelm/releases/latest/download/manifest.json` | 只有正式公钥 `stable-2026` |
| `prerelease`（预发布） | 版本号带预发布标识（`-alpha.1`、`-rc.1`） | `https://github.com/xiaoapple0/DuoHelm/releases/download/channel-prerelease/manifest.json`（固定 Tag 下的预发布 Release，每次发布覆盖） | 测试公钥 `prerelease-2026` 与正式公钥 `stable-2026`（预发布用户才能升级到正式版） |

- **更新源白名单**（`Sources`，两个渠道相同）：`github.com:443` 与 `release-assets.githubusercontent.com:443`（按 GitHub Release 资产下载的实测跳转链写死，精确匹配、不用通配）。跳转域名变化时，需发新版更新白名单；旧客户端无法跟随新跳转，只能手动更新（Fail-Closed，处理步骤见“发布流程与正式版离线签名”第四节）。
- **来源只有源码常量**：域名、清单地址与公钥都写死在 `builtin.go`，不来自命令行、环境变量或清单；构建时唯一注入的是渠道名 `-X github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel=<stable|prerelease>`（只对 `duohelm` 与 `duohelm-gateway` 注入，桌面外壳不链接这份配置）。渠道**不写进清单**（清单的 `channel` 字段表示安装渠道），而是用不同的清单地址区分。
- **`packaging/build.mjs --channel`**：可省略，缺省按版本号推导；显式给出时必须是 `RELEASE_CHANNELS` 之一且与版本号推导的渠道一致，否则在编译之前拒绝（正式渠道配预发布版本号会信任错误的公钥集合）。
- **Fail-Closed 的空配置**：`dev` 构建、没有注入渠道（直接 `go build`）、渠道名不认识、版本号不是严格 SemVer、渠道与版本号不一致、公钥常量损坏，一律得到空配置：没有白名单项、没有信任公钥、没有默认清单地址，`--manifest-url` 被拒绝，只剩 `--offline-dir` + `--pubkey-file`。`--pubkey-file` 给出时仍取代内置公钥。
- **私钥**：正式私钥离线保管、不进入任何 CI；测试私钥只在 CI 的 `release-prerelease` Environment Secret `UPDATE_SIGNING_KEY_PRERELEASE` 里，签名使用 `key_id` `prerelease-2026`（签名与自动发布见下一节“发布流水线”，正式版离线签名与密钥轮换手册见“发布流程与正式版离线签名”）。
- **验包**：`verify-nsis.sh`、`verify-zip.sh`（Windows 桌面绿色版，用系统自带的 `System32\tar.exe` 解压）、`verify-dmg.sh`、`verify-linux.sh` 逐个检查随包可执行文件（`duohelm`、`duohelm-desktop`、`duohelm-gateway`）的 `--version` 等于安装的版本（缺注入的二进制会报 `dev`）；`scripts/packaging-channel.test.mjs` 静态锁定每个产品的检查清单与 `PRODUCTS` 一致。

## 发布流水线（Issue #151 U2）

`.github/workflows/release-package.yml` 是唯一的发布工作流（不另写新的 workflow，清单文件名、字段与签名格式以 `internal/update` 为准，不改清单 Schema）。判定逻辑集中在 [`packaging/release-ci.mjs`](../../packaging/release-ci.mjs)，由 `scripts/packaging-release-ci.test.mjs` 覆盖；工作流的结构约束（权限、Environment、Secret、触发器、job 条件）由 `scripts/packaging-release.test.mjs` 静态守住。

| job | 何时运行 | 做什么 |
| --- | --- | --- |
| `meta` | 总是 | 版本号与 Tag 必须是严格 SemVer（Tag 正则取自 `validate.mjs` 的 `SEMVER_RE`，与 `internal/update` 同口径）；输出 `version`、`tag`、`release_channel`（`stable` / `prerelease`）、`publish` 与 `source_date_epoch`（归档条目时间）。发布时另检查：被打 Tag 的提交在 `origin/main` 的祖先链上、没有同名 Release、仓库是 `xiaoapple0/DuoHelm` |
| `build` | 总是 | 五个原生 runner 构建并验包（linux-amd64、linux-arm64、windows-amd64、macos-arm64、macos-amd64；macOS 不做 Universal，AppImage 只有 amd64，共 16 个制品） |
| `release` | 总是 | 汇总、再扫描“不含 `probes/`”、生成 `SHA256SUMS` 与未签名的 `manifest.json`（上传为 `manifest-unsigned`），再用本次运行里现场生成的临时测试密钥（`key_id=test-release`）签名并自检；**`dry_run` 到此为止** |
| `sign` | 仅发布且渠道为 `prerelease` | 绑定 Environment `release-prerelease`，用 Secret `UPDATE_SIGNING_KEY_PRERELEASE` 对 `manifest.json` 签名（`key_id` 与公钥取自 `builtin.go`）；反向自检：公钥验签通过、篡改 1 字节必须失败、新构建的 `duohelm update check --offline-dir --pubkey-file`（以及只用内置信任集）接受清单且拒绝被篡改的清单、上传目录里只有 `SHA256SUMS`、`manifest.json`、`manifest.json.sig`（没有私钥、公钥文件与 `duohelm-sign`） |
| `publish` | 仅发布 | **唯一持有 `contents: write` 的 job**。再次核对发布集合（五平台制品齐全、摘要与 `SHA256SUMS` 一致、清单里的 URL / 摘要 / 大小与制品对应），写权限令牌下再查一次同名 Release（含草稿），`gh release create --draft --verify-tag` 上传全部制品与清单文件并核对资产名集合恰好相等。预发布：自动公开，再把 `manifest.json` 与 `manifest.json.sig` `--clobber` 到固定 Tag `channel-prerelease`（已公开的预发布 Release，只放这两个文件）；正式版：只上传未签名的 `manifest.json`、不上传 `.sig`，停在 Draft，由 Maintainer 离线签名、上传 `manifest.json.sig` 后手动公开（操作手册见“发布流程与正式版离线签名”） |
| `verify-published` | 仅预发布且 `publish` 成功 | 发布后真实下载自检：用新构建的 `duohelm update check --manifest-url` 经内置更新源白名单真实拉取 `channel-prerelease` 的清单，清单版本必须是本次版本；再用 `curl` 核对清单与制品下载的每一跳跳转都在白名单内（不在白名单即失败）。GitHub 侧偶有短暂延迟，最多重试 6 次 |

- **触发**：推送 `v*` Tag 即发布；`workflow_dispatch` 的 `dry_run` 默认 `true`，此时不创建 Release、不进入 Environment、不读任何 Secret，只验证五平台构建与临时密钥签名；`dry_run=false` 只能从 Tag `v<version>` 运行，不允许从分支发布。
- **归档时间戳**：`meta` 用 `release-ci.mjs epoch` 统一计算 `source_date_epoch`，经 `build` 的 job 级环境变量 `SOURCE_DATE_EPOCH` 供五个平台共用（Linux 由 `baseline-build.sh` 校验后传进容器）。ref 是 Tag 时取打 Tag 时间（轻量 Tag 为提交时间），是分支时取提交时间。读取前必须从 origin 重新抓取 Tag 并核对它仍指向触发提交：`actions/checkout` 会把附注 Tag 覆盖成轻量引用，直接读本地 Tag 会不报错地得到提交时间。`archive.mjs` 把空值当作未设置并回退到 2020-01-01，所以 `build` 先用 `check-epoch` 拒绝空值；本地打包不设置该变量时仍是 2020-01-01。
- **权限**：工作流默认只读；只有 `publish` job 有 `contents: write`；Secret 只有 `UPDATE_SIGNING_KEY_PRERELEASE` 一个，只出现在 `sign` job 的签名步骤的 `env` 里，私钥写入 `RUNNER_TEMP` 的 0600 文件并在步骤结束时删除。正式私钥不进入任何 CI。
- **渠道**：由版本号决定（见上一节），不写进清单；预发布清单经 `channel-prerelease` 提供，正式清单经 `releases/latest/download/`（需要 Maintainer 公开 Draft 后才可见）。
- **一次性前提**（Maintainer 手动配置，不属于任何 PR）：Tag Ruleset 保护 `v*` 与 `channel-prerelease`；Environment `release-prerelease` 只允许 `v*-*` Tag 部署并放测试私钥；`channel-prerelease` 这个预发布 Release 若不存在，`publish` 会尝试创建，Ruleset 不允许时失败并提示 Maintainer 手动创建一次。
- **失败后重跑**：`publish` 中途失败会遗留 Draft 或半成品，同名 Release 检查（含草稿）会拒绝重跑，需要 Maintainer 确认后手动删除再重发，流水线不会自行覆盖或删除任何 Release。发布流程总览、正式版离线签名手册与密钥轮换见下一节“发布流程与正式版离线签名”。
- **已知窗口**：`channel-prerelease` 的两个文件是先后覆盖的，覆盖期间客户端可能读到新 `manifest.json` 配旧 `.sig`，验签失败按 Fail-Closed 拒绝，重试即可。
- **未覆盖**：正式版在 Draft 阶段匿名下载不到，所以没有发布后真实下载自检；Windows Authenticode 与 macOS 签名公证仍由环境变量门控、流水线不设置（正式版发布前需补齐，缺任一证书时流水线应失败，属后续工作）。

## 发布流程与正式版离线签名（Issue #151 U3）

本节是 Maintainer 的操作手册，描述的行为以 `release-package.yml`、`packaging/release-ci.mjs`、`internal/update/cmd/duohelm-sign` 与 `internal/updatecli/builtin` 为准；流水线或常量变了，本节必须同步改。命令以 POSIX shell 书写（Windows 用 Git Bash；macOS 没有 `sha256sum` 时用 `shasum -a 256`）。

### 一、发布流程总览

1. **合入与演练**：待发布的提交已在 `origin/main` 上（Tag 指向的提交不在 `main` 祖先链上时 `meta` 拒绝发布）。打 Tag 前运行 `gh workflow run main.yml --ref main` 跑一次全部检查，确认全部成功且该运行的 `headSha` 就是要打 Tag 的提交；合并后自动触发的精简运行不能代替它（见[代码与验证规范](../code-standards.md)的发布门槛；`Release Package` 本身不检查 CI 结果）。可先从 Actions 手动运行 `Release Package`，保持 `dry_run=true`（默认）：只验证五平台构建、验包与临时密钥签名，不创建 Release、不进入 Environment、不读任何 Secret。
2. **打 Tag**：版本号必须是严格 SemVer（无前导 0、无 `+build`），Tag 为 `v<版本>`，由有权限的管理员创建并推送（Tag Ruleset 禁删、禁强推）。必须用附注 Tag（`git tag -a v<版本> -m "<说明>"`）：轻量 Tag 没有自己的时间，流水线不会报错，但压缩包内的文件时间会变成提交时间。预发布 Tag（`v0.1.0-alpha.1`、`v1.0.0-rc.1`）走预发布渠道，否则走正式渠道，没有手工选择渠道的入口。
3. **流水线**：`meta` → `build`（五平台）→ `release`（再扫描、`SHA256SUMS`、未签名 `manifest.json`、临时密钥自检）→ 渠道分叉：

| 步骤 | 预发布渠道 | 正式渠道 |
| --- | --- | --- |
| 签名 | `sign` job 绑定 Environment `release-prerelease`，用 Secret `UPDATE_SIGNING_KEY_PRERELEASE` 以 `prerelease-2026` 签名并做反向自检 | **不签名**，不进入任何 Environment，正式私钥不在 CI |
| `publish` | 创建 Draft、上传全部制品与清单文件、核对资产集合 → **自动公开** → 覆盖 `channel-prerelease` 下的 `manifest.json` / `manifest.json.sig` | 创建 Draft、上传全部制品与**未签名**的 `manifest.json`（没有 `.sig`），**停在 Draft** |
| 发布后自检 | `verify-published`：真实拉取 `channel-prerelease` 清单并核对跳转链 | 没有（Draft 匿名下载不到），由下面的手册第 7 步手动完成 |
| 客户端何时可见 | 公开且 `channel-prerelease` 覆盖之后 | Maintainer 上传 `.sig` 并公开之后，经 `releases/latest/download/manifest.json` |

4. **预发布版不需要人工操作**；流水线中途失败遗留的 Draft 或半成品需要 Maintainer 确认后手动删除再重发（见“发布流水线”的“失败后重跑”）。**正式版从这里起进入下面的离线签名手册。**

### 二、正式版离线签名操作手册

**前提**：正式私钥 `stable-2026.key` 只在离线机器上（建议断网的专用机器 + 至少两份冷备），从不复制到 CI、云盘或开发机；`gh` 已登录且对仓库有写权限（Draft 只有有写权限的账号看得到）。**本流水线目前不检查 Windows Authenticode 与 macOS 签名 / 公证凭证**（见“未覆盖”）：正式版签名前必须由 Maintainer 自行确认两者已按预期完成，未签名的安装包不得公开。

1. **确认 Draft 与构建来源**：在 Actions 里找到该 Tag 的 `Release Package` 运行，五个平台、`release`、`publish` 全部成功，构建提交就是 Tag 指向的提交；Draft 的 Release Notes 里有构建提交与流水线链接。
2. **取回将被签名的字节**：只下载清单与校验和（需要全部制品做摘要复核时去掉 `--pattern`）：

   ```sh
   mkdir release-v1.0.0 && cd release-v1.0.0
   gh release download v1.0.0 --repo xiaoapple0/DuoHelm --pattern manifest.json --pattern SHA256SUMS
   ```

3. **人工核对清单内容**（签名是对 `manifest.json` **原样字节**的背书，不要用编辑器打开后保存）：`version` 等于 Tag 去掉 `v`；每个 `url` 都以 `https://github.com/xiaoapple0/DuoHelm/releases/download/v1.0.0/` 开头；每个 `sha256` 与 `SHA256SUMS` 里同名制品的摘要一致（AppImage 只在 `SHA256SUMS`、不在清单里）；`expires_at` 在未来。**清单有效期是生成后 30 天**（`release-manifest.mjs --valid-days` 默认值），`duohelm-sign sign` 会拒绝已过期的清单，所以必须在期限内完成签名与公开；超期只能放弃该版本号、发新的补丁版本重来（Tag 受保护、流水线不会覆盖已有 Release）。需要时用 `gh release download` 下载全部制品后执行 `sha256sum -c SHA256SUMS` 复核摘要。
4. **用本仓库该 Tag 的源码编译签名工具**（在离线机器上，工作区干净、`git rev-parse HEAD` 等于 Tag 提交；`duohelm-sign` 不随任何发布物分发）：

   ```sh
   go build -o duohelm-sign ./internal/update/cmd/duohelm-sign
   ```

5. **离线签名**（`key_id` 必须与源码里正式渠道内置的 `stable-2026` 一致，否则客户端报 `ErrUnknownKey`；`sign` 拒绝覆盖已有的 `.sig`，除非显式 `-force`）：

   ```sh
   ./duohelm-sign sign -key /path/to/stable-2026.key -id stable-2026 -manifest manifest.json -out manifest.json.sig
   ```

6. **本地验签与端到端自检**（上传之前）：
   - 公钥验签，公钥取自经评审合入的 `builtin.go` 里的 `pubKeyStable`，写成 `stable-2026 <Base64 公钥>` 一行的 `.pub` 文件（不要从私钥文件派生公钥来自证，那样验不出“私钥与客户端内置公钥不匹配”）：`./duohelm-sign verify -pub stable-2026.pub -manifest manifest.json -sig manifest.json.sig`，必须成功；
   - 篡改 1 字节必须失败：复制 `manifest.json` 与 `.sig` 到临时目录，向清单末尾追加一个空格后重跑 `verify`，必须报错退出；
   - 用本次新构建的 `duohelm`（从 Draft 里的 `duohelm-<版本>-<os>-<arch>.tar.gz` / `.zip` 解出）读取离线目录：`duohelm update check --json --offline-dir <放有 manifest.json 与 manifest.json.sig 的目录>`，不带 `--pubkey-file`（走二进制内置的信任集），再带 `--pubkey-file stable-2026.pub` 各跑一次，都应验签通过且清单版本是本次版本（该二进制版本与清单相同，所以报告“已是最新”，不是验签错误）。
7. **上传 `.sig`、公开并自检**：

   ```sh
   gh release upload v1.0.0 manifest.json.sig --repo xiaoapple0/DuoHelm
   gh release view v1.0.0 --repo xiaoapple0/DuoHelm --json assets --jq '.assets[].name'   # 应比 Draft 多且仅多一个 manifest.json.sig
   gh release edit v1.0.0 --repo xiaoapple0/DuoHelm --draft=false --latest
   ```

   公开后立即做发布后自检（正式版没有流水线自检）：匿名 `curl -sL https://github.com/xiaoapple0/DuoHelm/releases/latest/download/manifest.json` 与 `…/manifest.json.sig` 的字节必须与本地已签名的文件逐字节相同；再用本次新二进制运行 `duohelm update check --json`（不带任何来源参数，走内置白名单与默认清单地址），结果必须是验签通过、清单版本为本次版本。任何一项不符：`gh release edit v1.0.0 --draft=true` 撤回并排查（已被客户端取走的清单无法召回，降级被防降级机制拒绝，所以错误版本只能靠发更高版本补救）。
8. **清理**：删除下载目录里的临时篡改副本；私钥文件不离开冷备介质与离线机器；把操作记录（Tag、清单 SHA-256、签名时间）留在 Release 或仓库的发布记录里。

### 三、密钥轮换

信任公钥是**编译期常量**，只在 `internal/updatecli/builtin/builtin.go`；客户端没有远程吊销，也不会从清单或网络学到新公钥。因此轮换必须分两个版本、先让客户端“认识”新钥匙，再用它签名；新增 `key_id` 而不修改既有项（`key_id` 形如 `stable-2027`）。

**计划内轮换（以正式密钥为例）**

1. **离线生成新密钥对**：`duohelm-sign genkey -id stable-2027 -out-dir <离线目录>`（私钥权限 0600、不覆盖已有文件），私钥立即做至少两份冷备；公钥可以公开。
2. **版本 A（并存）**：在 `builtin.go` 里新增新公钥常量，并把它**加入**两个渠道的信任集（正式渠道：`stable-2026` + `stable-2027`；预发布渠道：`prerelease-2026` + `stable-2026` + `stable-2027`），保留旧项；版本 A 仍用旧私钥 `stable-2026` 离线签名（按第二节手册）。同步更新锁定公钥集合的测试（`builtin_test.go`、`scripts/packaging-release.test.mjs`、`scripts/packaging-release-ci.test.mjs`）与本文“内置更新配置与发布渠道”一节的公钥表。改动 `packaging/` 与 `.github/workflows/` 需要 Maintainer 人工审核。
3. **等待覆盖**：只有已升级到版本 A 或更高的客户端才认识新公钥。没有遥测，是否“够多”由 Maintainer 判断；落后的客户端在第 4 步之后验签得到 `ErrUnknownKey`，只能先手动更新（见第四节的手动路径）。
4. **版本 B（切换）**：从版本 B 起改用 `stable-2027` 离线签名（`duohelm-sign sign -id stable-2027 …`）。
5. **版本 C（下线旧钥）**：确认没有必须由旧钥签名的发布后，从信任集中移除 `stable-2026`，销毁或封存旧私钥，不再用于签名；常量可保留注释说明已下线。

**预发布（测试）密钥**：私钥在 Environment `release-prerelease` 的 Secret `UPDATE_SIGNING_KEY_PRERELEASE` 里，`sign` job 从 `builtin.go` 读取预发布的 `key_id` 与公钥来签名并自检。轮换顺序相同：先发一个并存版本（新增新公钥常量并加入预发布信任集，仍用旧私钥签），再改 `sign` job 读取的常量并替换 Secret 内容，之后才用新私钥签名；测试私钥只影响预发布渠道，正式渠道二进制不信任它。

**密钥泄露（应急）**：立即停止使用该私钥签名；客户端无法被远程告知吊销，仍信任泄露公钥的旧二进制只能靠升级摆脱。攻击者要利用泄露的私钥，还必须能把伪造清单送到客户端的白名单域名（需要控制仓库的 Release）。处置：核查并锁定 Release 写权限与 Tag Ruleset；若新钥已按上面第 2 步预置在客户端里，立即用新钥签发修复版并下线旧钥；若没有预置，新钥签的清单旧客户端不认，只能公告并让用户手动下载新安装包。这也是不要把第 2 步拖到出事才做的原因。

### 四、更新源跳转域名变化时的处理

白名单 `github.com:443` 与 `release-assets.githubusercontent.com:443` 是按实测跳转链写死的精确匹配（`builtin.go` 的 `sources()`），没有通配，也不能被命令行、环境变量或清单覆盖。GitHub 改变 Release 资产的下载跳转域名时，客户端的下载层（`internal/egress`）会拒绝不在白名单内的跳转：**清单本身也经同一跳转链下载，所以旧客户端连新版本都发现不了**，这是 Fail-Closed 的预期结果，不是故障。

1. **发现**：预发布流水线的 `verify-published` 会因跳转链出现不在白名单内的主机而失败；也可以手动 `curl -sIL https://github.com/xiaoapple0/DuoHelm/releases/latest/download/manifest.json` 查看每一跳的 `Location`，或对一个预发布 Release 资产跑 `node packaging/release-ci.mjs redirects --builtin internal/updatecli/builtin/builtin.go`（标准输入为 `curl -D -` 的响应头）。
2. **处理**：由 Maintainer 实测确认新的跳转域名后，在 `builtin.go` 把新域名按精确匹配加入 `sources()`（过渡期可同时保留旧域名），同步更新 `builtin_test.go`、`scripts/packaging-release-ci.test.mjs` 中锁定白名单的断言与本文“内置更新配置与发布渠道”一节的白名单描述，**发新版**。不得改成通配、也不得增加“跳过白名单”的开关。
3. **旧客户端只能手动更新**：已安装的旧版本无法自动发现或下载该新版；用户或 Maintainer 从 GitHub Release 页面（浏览器）手动下载新版安装包 / 压缩包重新安装，或者把 `manifest.json`、`manifest.json.sig` 与制品放进同一目录后用 `duohelm update apply --offline-dir <目录>`（不发网络请求，验签口径不变；清单 URL 最后一段决定制品文件名）。升级到含新白名单的版本之后，自动更新恢复。
4. **已发布的 Draft / 正式清单不受影响**：白名单只在客户端内置，改它不需要重签旧清单；但新旧域名并存之前发布的版本必须各自满足自己内置的白名单。

## 状态转换

- **插件环境**：`未就绪` →（`EnsureEnv` 成功，写完成标记）→ `就绪`；`uv.lock` 变化得到新的环境目录名，旧目录不被复用也不被自动清理；同步失败（非零退出、超时、取消、校验失败）删除整个环境目录，不留半成品；读取或解析完成标记或 `pyvenv.cfg` 出现任何异常都当作“未就绪”重新同步（unknown 不等于 ready）。
- **环境指向的 Python**（`pyvenv.cfg` 的 `home`，Issue #167，真相源 [`internal/pyenv/envpython.go`](../../internal/pyenv/envpython.go)）：`有效且位于 --python-dir 内` → 可用（没有 `--python-dir` 时可能是系统 Python，不要求位置）；`已不存在或没有解释器` → 在原目录重建；`有效但属于另一份内置 Python`、或 `pyvenv.cfg` 异常（缺失、非普通文件、超限、非 UTF-8、`home` 缺失 / 重复 / 非绝对路径）→ 旧环境可能正在使用，原样保留，在带 Python 目录哈希的专用目录里新建。同步后的校验用同一口径，不符即失败、不写完成标记。
- **一次更新**：`确认 → 渠道判定 → 验签 → 下载校验 → 门禁 → 停内核 → 替换 → [冒烟失败 → 回滚]`，前一步失败绝不进入后一步；只有 `Install` 失败才回滚（只有它之后才可能改动了安装目录）。停内核之后失败并回滚成功，旧版本文件完好，但 daemon 仍是停着的，`ApplyResult.DaemonStopped` 如实告知调用方。

## 重要约束

- **纯 Go、无 CGO**：`internal/pyenv`、`internal/update`、`internal/updatecli` 只用标准库（`crypto/ed25519`、`crypto/sha256`、`archive/tar`、`archive/zip`、`compress/gzip`），第三方依赖只有 `pyenv` 的 `go-toml`、`update` 的 `golang.org/x/sys`；不依赖任何外壳框架，`duohelm` / `duohelm-desktop` / `duohelm-gateway` 共用。
- **依赖边界由 `archtest` R33–R38 机械锁定**（直接 import，含测试文件）：
  - R33：`pyenv` 只依赖标准库、`go-toml` 与 `internal/testsandbox`（白名单，不依赖 `egress` / `netguard` / `proctree` / `pluginipc` / `update` / `kernel` / `gateway` 与其他任何包）；
  - R34：只有 `kernel/cli`、`kernel/cmd/duohelm`、`gateway/cmd/duohelm-gateway`（精确匹配）与 `pyenv` 自身可以导入 `pyenv`，所以 `supervisor` 与其余内部包不能创建环境；
  - R35：`update` 只依赖标准库、`golang.org/x/sys`、`egress`、`winacl` 与 `testsandbox`，`updatecli` 只依赖标准库、`update` 与 `testsandbox`（出站只在 `update.Downloader` 里经 `egress` 发生）；
  - R36：`update` 只能被 `updatecli`、`kernel/cli`、`gateway/cmd/duohelm-gateway` 导入，`updatecli` 只能被 `kernel/cli`、`kernel/cmd/duohelm`、`gateway/cmd/duohelm-gateway` 导入（更新能力只在命令入口汇合）；
  - R37：`runver` 只依赖标准库、`store`、`audit` 与 `testsandbox`，且只有 `kernel/cmd/duohelm` 与自身可以导入它；
  - R38：`internal/updatecli/builtin` 只依赖标准库、`update` 与 `updatecli`，且只有 `kernel/cmd/duohelm`、`gateway/cmd/duohelm-gateway`（精确匹配）与自身可以导入它：内置更新源与信任公钥只在二进制入口装配，`kernel/cli` 与 `updatecli` 只消费入口装配好的 `Env`；
  - 同时受既有规则约束：R1（`kernel/cli` 不依赖 `kernel/internal`，所以 CLI 不写审计、不持有数据库）、R3（根 `internal` 不依赖 `kernel` / `gateway`）、R4（生产代码不依赖 `probes`）、R8（`proctree` 收口在 `supervisor`）、R24（只有 `gatewayclient` 与 `update` 能导入 `egress`）。独立模块 `desktop/` 不在根模块扫描范围内、但 Go 的 `internal` 规则允许它导入 `internal/pyenv`、`internal/update`、`internal/updatecli`（直接导入 `update` 还会经 `update.Downloader` 间接获得 `egress` 的出站能力而绕过 R24），所以 [`desktop_test.go`](../../kernel/archtest/desktop_test.go) 的 `desktopRules` 对整个 desktop 模块（含测试文件与 `-tags gtk3` 环境）单独施加同型的 R34 / R36：`desktop/` 不得直接导入这三个包；将来外壳接入更新入口时须先同步改 R36 与 `desktopRules`。
- **Fail-Closed 验签与防篡改**：未签名、签名无效、公钥不在信任集合、SHA-256 不匹配、目标版本低于或等于当前版本、当前是 `dev` 构建、清单过期、压缩包路径穿越 / 绝对路径 / 符号链接 / 硬链接 / 大小写折叠重名 / 超限，一律拒绝并清理临时文件。信任集合只能由使用者在本机提供，清单自己不能声明信任谁。
- **出站只经 `egress`**：`internal/netguard` 只允许拨回环，没有“允许 HTTPS 外网”的选项；真实更新下载必须经 `internal/egress`，而回环测试通过**不能**证明真实下载可用。
- **审计一律由 daemon 写**：CLI 与 `internal/update` 都不写审计。内核运行时由旧 daemon 写 `kernel.shutdown`，新版本启动后由 `runver` 补写 `kernel.updated`；内核没在运行时 `update apply` 没有任何审计可写，`kernel.updated` 是唯一的更新审计。
- **`Shutdown` 只限本机**：回环控制 API 接受，远程 HTTPS 端口恒拒绝（`remote` 角色表的 `localOnly`，两道门独立）。
- **发布物绝不含 `probes/`**：`packaging/verify-no-probes.mjs` 递归扫描目录与 `.zip` / `.tar.gz` / `.deb` 内容（含探针二进制名与离线签名工具 `duohelm-sign`），“什么都没测到”与“读不懂”都不算通过；同一判定还拒绝只许个人使用的 eltdx（路径里任何一段在规范形上是 `eltdx`、`duohelm-eltdx` 或以它们加 `-` 开头，连续的 `-` `_` `.` 视作一个 `-`，覆盖插件目录、入口包、wheel、源码包与 `dist-info`；按名字判断，改名后复制进来的源码拦不住，靠评审），且 `BUNDLED_PLUGINS` 与随包插件的依赖都不含它（`scripts/packaging-stage.test.mjs`）；构建期暂存完成后也对整棵树与写入压缩包的条目名各断言一次。
- **仓库不保管证书与私钥**：Windows Authenticode（`DUOHELM_SIGN_HOOK`）、macOS 签名与公证（`DUOHELM_MACOS_SIGN_IDENTITY`、`DUOHELM_MACOS_NOTARY_PROFILE`）都由环境变量门控，未设置时产出未签名产物。

## 失败与兼容行为

- **缺锁文件、锁文件被改、wheel 被改 1 字节**：`uv sync --frozen` 按锁文件哈希拒绝，插件进入 `failed`；wheel 目录为空时失败，证明成功不是来自缓存或 PyPI。
- **更新被拒绝时旧版本完好**：篡改包体 / 签名 / 清单、未知 `key_id`、降级、低于 `min_from_version`、过期清单、非内置更新源的 HTTP 镜像，退出码均非 0，二进制逐字节不变、`--version` 仍是旧版本、daemon 仍在运行、不触发停机。
- **`--api=false` 的 daemon** 没有状态文件，CLI 无法发现也无法停它：更新照常替换磁盘上的二进制，旧进程继续运行旧版本直到用户手动重启（已知边界，见 [CLI 与 TUI](cli-tui.md)）。
- **网关没有停机接口也没有审计链**：`duohelm-gateway update apply` 不替它停机，数据目录里有运行中的网关时拒绝更新。
- **从没有 `0070` 的旧版本升级上来的第一次启动**只记录版本、不写 `kernel.updated`。

## 已知边界

- **内置配置与发布流水线已接通，但尚未做过一次真实发布**：发布构建（带渠道注入）内置更新源与公钥，`release-package.yml` 的预发布签名与发布 job 已就绪（见“发布流水线”），但流水线只在 Tag 推送或 `dry_run=false` 时才会签名与创建 Release，本仓库的真实发布与 `v0.1.0-alpha.2` 的真机自动更新验证尚未进行。`dev` 与直接 `go build` 的构建没有内置配置，只能 `--offline-dir` + `--pubkey-file`。
- **代码签名 / 公证 / GPG 仓库**：三项都是 `NOT RUN`（没有凭证），探针只记录前置、流程与未签名状态；未签名的 macOS `.app` 会被 Gatekeeper 拒绝，Windows 未签名安装包会触发 SmartScreen。NSIS 内嵌的 `uninstall.exe` 不在签名范围内（需要 `!uninstfinalize` 两遍构建）。
- **Python 字节码缓存（Issue #151 U0 已处理）**：Python 默认会往源码所在的 `__pycache__` 写字节码缓存（P8 实测 Windows 安装目录可写时写了 6 处）；对已签名、公证的 macOS `.app` 包，往包内写文件会破坏代码签名的封印，root 属主的 deb 目录里则会留下卸载清理不到的缓存。决策：**不做预编译，拉起插件进程时统一设置 `PYTHONDONTWRITEBYTECODE=1`**，安装目录因此可以保持只读。内核 `supervisor` 与网关 `host` 共用 [`pluginipc.InterpreterEnv`](../../internal/pluginipc/interpreter_env.go)（同时设置 `PYTHONUNBUFFERED=1`、`PYTHONUTF8=1`），宿主环境里已有的同名变量（含 `=0` 与大小写不同的写法）会被剔除，不能让它失效；两处的单测都断言子进程环境含该变量。探针 `venv.bytecode` 因此从 WARN 改为必需项：插件运行后安装目录里出现任何新增或变化的 `__pycache__` 即 FAIL。下方“实测结论”的数字是该决策之前的历史运行，Windows 那 1 条 WARN 即此项；`postrm` 对 `__pycache__` 的清理保留，只作为用户手动运行 Python 或旧版本遗留缓存的兜底。
- **Windows 的 `.bak` 残留**：更新后顶层多一个 `duohelm.exe.bak`（旧 exe 被占用无法立即删除，探针 `update.leftover` INFO），到下次更新才清理。
- **移动程序目录或内置 Python 换版本后，插件环境自动重建（Issue #167），但有以下边界**：旧目录不自动清理，两份程序共用数据目录时会各留一个环境，可在停止内核后删除 `<数据目录>/venvs`，下次启动离线重建；内置 Python 目录里同时有多个版本（例如把新版压缩包覆盖解压到旧目录）时，只要环境指向的旧版本仍有效就继续使用它；程序目录在插件运行中被移走时，原地重建会影响该进程，Windows 上被占用的文件删不掉、同步失败，停止插件后再 start 即可。环境准备失败是永久错误，插件进入 `failed`、不自动重试。网关不用 `pyenv`：插件目录里的 `.venv` 随网关安装目录移动后同样失效，需重新执行 `setup-plugin.cmd`（Windows）或 `uv sync --frozen`。
- **跨进程没有环境锁**：daemon 与 CLI 同时为同一插件准备环境时没有文件锁，依赖 `uv` 自身对环境与缓存的加锁。
- **清理旧环境、在线更新的重启 daemon**：都不在本期范围。
- **三平台原生 runner 之外的覆盖**：Windows 与 macOS 的探针与发布验包在 GitHub Actions 托管 runner 上运行，Linux 在最小容器 `debian:12-slim` 与 `ubuntu:22.04 / 24.04`、`debian:12` 的 deb 验包容器里运行；Fedora / RPM、真机（带 GPU 与真实桌面）上的安装体验、AppImage 在非 x86_64 与非 FUSE 环境、真实的证书签名链都没有覆盖。

## 实测结论（探针 P8，三平台）

2026-12-20 在 GitHub Actions 手动运行 `Probe P8 (manual)`（[运行 50590563136](https://github.com/xiaoapple0/DuoHelm/actions/runs/50590563136)，提交 `8c7df46`，旧 1.0.0 → 新 1.1.0，cli archive 产物），三平台**全部 PASS、0 FAIL**：

| 平台 | PASS | WARN | INFO | NOT RUN |
| --- | --- | --- | --- | --- |
| windows-amd64（runner 本机） | 38 | 1（`venv.bytecode`） | 7 | 3（签名） |
| linux-amd64（`debian:12-slim` 容器，普通用户，无 Python，`-strict`） | 41 | 0 | 5 | 3（签名） |
| macos-arm64（runner 本机） | 40 | 0 | 6 | 3（签名） |

要点：

- **干净环境**：Linux 容器 PATH 上没有系统 `python3` / `python`（`-strict` 通过）；Windows 与 macOS runner 宿主上有 Python，被测进程在只含系统目录的沙箱 PATH 里运行。
- **离线建环境**：发布包的 `uv.lock` 是可搬迁的（来源只有相对路径 `registry = "../../wheels"`），因此 `uv sync --frozen`、`--frozen --offline`、`--frozen --no-index` **不加 `--find-links` 也都成功**——`--find-links` 不是必须的，只是让“依赖只来自 wheel 目录”显式化；wheel 被改 1 字节被锁文件哈希拒绝，wheel 目录为空时失败。这与 P8.3a-1 的另一个实测一致：开发态 `uv.lock`（PyPI 来源）与 `--offline --no-index --find-links` 组合**不能**离线同步，必须用发布期重新生成的本地来源锁文件。`duohelm daemon --auto-setup-venv` 的离线 / 常规 / 不带 `--wheel-dir` 三种模式都把 `sim-echo` 建到 `active`。
- **拒绝与应用**：全部拒绝场景（见上）旧版本完好；合法新版本在 daemon 运行中更新成功，审计顺序 `kernel.shutdown` → `kernel.stop` → `kernel.updated` → `kernel.start`，更新前后审计链 seq 连续且 `duohelm audit verify` 通过，新 daemon 用同一数据目录启动、`sim-echo` 回到 `active`。
- **发布打包流水线**（[Release Package 运行 50590577715](https://github.com/xiaoapple0/DuoHelm/actions/runs/50590577715)，同一提交）：五个原生 runner 全部成功；发布物扫描 `verify-no-probes.mjs` 全部 PASS；Windows gateway 与 desktop 的 NSIS 静默安装 / 卸载 PASS；macOS DMG（未签名模式）安装 / 校验 / 卸载 PASS；Linux cli 与 desktop deb 在 Ubuntu 22.04 / 24.04 / Debian 12 容器里的安装、运行、卸载无残留 PASS，AppImage（amd64）PASS。
- **WARN 与 INFO**：`venv.bytecode`（Windows 那 1 条 WARN；该项已在 Issue #151 U0 改为必需 PASS，见“已知边界”，下一次三平台实测应为 0 WARN）、`update.leftover`（Windows `.bak`）、`venv.uv.frozen-only` 等三项只记录 uv 的真实行为、`env.nopython`（Windows 与 macOS 宿主有 Python）。

逐项的通过标准与数据见 [探针 P8 README](../../probes/p8-packaging-update/README.md)。

## 验证命令

```sh
# 依赖边界（R33–R38 及其反例）
go test -count=1 ./kernel/archtest/

# 各部件的离线单元与集成测试
go test -count=1 ./internal/pyenv/... ./internal/update/... ./internal/updatecli/... ./kernel/internal/runver/... ./kernel/cli/... ./kernel/cmd/duohelm/...

# 打包与发布验包的离线测试（Node.js ≥ 22）
node --test "scripts/*.test.mjs"

# 探针 P8 自身的离线检查（三平台实测走 Actions 的 Probe P8 (manual)）
cd probes/p8-packaging-update && gofmt -l . && go vet ./... && go test -count=1 ./...
```

完整的本地必跑守卫见 [AGENTS.md](../../AGENTS.md)。`makensis` 编译、真实的 hdiutil / codesign / notarytool / stapler、`dpkg-deb`、appimagetool 与 docker 基线容器构建需要对应的原生 runner 与工具链（部分需要证书），不在离线测试里，由发布流水线 `release-package.yml` 与探针工作流 `probe-p8.yml` 覆盖。
