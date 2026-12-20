# p8-packaging-update

探针 P8（Issue #87）：**发布物在干净机器上能不能装、能不能自己建出插件的 Python 环境、能不能被签名的更新安全地替换？**
本探针（P8.4a）把打包与更新的真实环境验证自动化为一个纯标准库的 Go 驱动：用 `packaging/build.mjs` 产出的两份真实 cli archive 产物
（旧版本、新版本），在隔离沙箱里装、跑、更新，把每项结论写成 PASS / FAIL 汇总表。它不复用产品里的签名工具与扫描逻辑
（独立实现 Ed25519 签名与 `probes/` 扫描），所以“产品接受或拒绝”的结论不依赖被测实现。

探针不使用任何真实凭证，运行阶段不访问外网（只有构建产物需要联网），不读写真实用户数据目录；更新签名用现场生成、随进程销毁的一次性 Ed25519 密钥。

## 运行方法

前置：Node.js ≥ 22、Go 1.26.0、与 `Taskfile.yml` 的 `UV_VERSION` 同版本的 `uv`（随附进产物，探针用 `-uv-version` 核对）。
下面的命令在仓库根目录与 `probes/p8-packaging-update/` 下分别运行，把 `<os>-<arch>` 换成本机平台（如 `linux-amd64`，Windows 产物是 `.zip`）。

```sh
# 1. 构建两个版本的 cli archive 产物（与发布流水线同一入口；Windows 上 --uv-bin 要带 .exe）
node packaging/build.mjs --product cli --format archive --version 1.0.0 --out /tmp/p8/pkg-1.0.0 --uv-bin "$(command -v uv)"
node packaging/build.mjs --product cli --format archive --version 1.1.0 --out /tmp/p8/pkg-1.1.0 --uv-bin "$(command -v uv)"

# 2. 运行探针（在 probes/p8-packaging-update/ 下）
cd probes/p8-packaging-update
go run . -package /tmp/p8/pkg-1.0.0/duohelm-1.0.0-<os>-<arch>.tar.gz \
         -new-package /tmp/p8/pkg-1.1.0/duohelm-1.1.0-<os>-<arch>.tar.gz \
         -version 1.0.0 -new-version 1.1.0 -uv-version "$(sed -n 's/^  UV_VERSION: *//p' ../../Taskfile.yml | tr -d '\r')"
```

| 参数 | 含义 |
| --- | --- |
| `-package` / `-new-package` | 旧、新版本的产物压缩包（`.tar.gz` 或 `.zip`，必填，不能是同一个文件） |
| `-version` / `-new-version` | 两个版本号（严格 `X.Y.Z`，必填，新版本必须更高，且与产物里 `duohelm --version` 一致） |
| `-uv-version` | 期望的随附 uv 版本（空则只记录不判定） |
| `-work-dir` | 工作目录（默认新建临时目录并在结束后删除；给定时保留，必须不存在或为空） |
| `-summary` | 把 Markdown 结果追加写到该文件（工作流写 `$GITHUB_STEP_SUMMARY`） |
| `-strict` | 要求干净环境：宿主 PATH 或沙箱 PATH 上找到系统 Python 即 FAIL（Linux 容器里使用） |
| `-timeout` | 整次运行的总时限（默认 40 分钟） |

退出码：0 全部通过（WARN、INFO、NOT RUN 不影响）、1 有 FAIL、2 用法错误。

探针自己的检查（纯离线，不拉起 daemon）：

```sh
cd probes/p8-packaging-update
gofmt -l . && go vet ./... && go test -count=1 ./...
```

端到端用例需要两份真实产物，用 `P8_E2E_OLD_PACKAGE`、`P8_E2E_NEW_PACKAGE`、`P8_E2E_OLD_VERSION`、`P8_E2E_NEW_VERSION` 给出，缺省时带原因跳过；
其中一条往旧产物里注入 `probes/` 条目，要求探针退出码为 1。

**三平台实测**（手动触发，不进入默认 CI）：Actions 里运行 `Probe P8 (manual)`（`.github/workflows/probe-p8.yml`）。
Linux 在最小容器 `debian:12-slim` 里以普通用户运行（容器无网络、无 Python，`-strict`）；Windows 与 macOS 直接在 runner 上运行。
结果在日志与 Job Summary 里，由人工回写本页“实测结论”。

## 通过标准

被测环境是“解压即用”的 archive 渠道（`.duohelm-install-channel` 为 `archive`）。下列检查的 ID 同时是汇总表里的 ID；**任何一项 FAIL 都使退出码为 1**，
“什么都没测到”（扫描 0 个条目、进程表读不到、空审计链）一律判 FAIL，而不是通过。

| 编号 | 检查 ID | 通过条件 |
| --- | --- | --- |
| 1 干净环境与安装 | `env.nopython` | PATH 上没有系统 `python3` / `python`（`-strict` 时找到即 FAIL；否则只记 INFO，被测进程仍在只含系统目录的沙箱 PATH 下运行） |
| | `install.extract` `install.layout` `install.version` `install.uv` | 产物解压成功（拒绝链接、路径穿越、绝对路径、多个顶层目录）；含 duohelm、uv、plugins、wheels、python 与 archive 渠道标记；`duohelm --version` 等于旧版本号；随附 uv 可运行且版本等于 `-uv-version` |
| 2 内置 uv 与 .venv | `venv.lock` | 发布包的 `uv.lock` 脱离开发路径（来源只有相对路径 `../../wheels`） |
| | `venv.uv.offline-find-links` | `uv sync --frozen --offline --no-index --find-links <wheels>` 成功，依赖全部来自本地 wheels、解释器是内置 Python |
| | `venv.uv.tampered-wheel` `venv.uv.empty-wheels` | wheel 被改 1 字节时被锁文件哈希拒绝；wheel 目录为空时失败（证明成功不是来自缓存或 PyPI） |
| | `venv.uv.frozen-only` `venv.uv.offline-only` `venv.uv.no-index-only` | 只记录（INFO）：不加 `--find-links` 等参数时 uv 的真实行为 |
| | `venv.offline` `venv.normal` `venv.normal-nowheels` | `duohelm daemon --auto-setup-venv`（离线 `--offline-venv --wheel-dir`、常规 `--wheel-dir`、常规不加 wheel 目录）在死代理环境下把 sim-echo 建环境并在 `plugin list` 里到 `active`，有序停机后插件进程无残留 |
| | `venv.readonly` `venv.bytecode` | 建环境与插件运行不改动安装目录里的 plugins / wheels / python（POSIX 上先设只读，Windows 比对前后快照）；字节码缓存 `__pycache__` 单列（`venv.bytecode`，必需项）：supervisor 与网关 host 拉起插件时统一设置 `PYTHONDONTWRITEBYTECODE=1`，写了即 FAIL（Issue #151 U0 前是 WARN） |
| 3 无 probes/ | `nopro.selfcheck` | 扫描器自检：含 `probes/` 的 zip、tar.gz 与目录树必须被报警，干净样本必须通过 |
| | `nopro.archive-old` `nopro.archive-new` `nopro.tree-old` `nopro.tree-new` | 两份压缩包的条目名与两棵解压后的目录树都不含 `probes/` 路径段，也不含探针 / 发布方工具名；扫描条目数为 0 判 FAIL |
| 4 拒绝篡改与降级 | `update.reject.tamper-body` `tamper-sig` `tamper-manifest` `unknown-key` `downgrade` `below-min-from` `expired` | 本地签名镜像（`--offline-dir`）里：篡改包体 1 字节、篡改签名 1 个 Base64 字符、清单被改 1 字节、未知 key_id、降级、低于 `min_from_version`、过期清单，`duohelm update apply` 都退出码非 0；且旧版本完好（二进制逐字节不变、`--version` 仍是旧版本、安装目录顶层条目不变、daemon 仍在运行） |
| | `update.reject.http-mirror` `update.reject.noshutdown` `update.noop.same-version` | 指向本机 HTTP 镜像的 `--manifest-url` 被拒绝且镜像收到 0 次请求；被拒绝的更新没有触发停机（审计里无 `kernel.shutdown`）；同版本清单提示已是最新、不停 daemon |
| 5 应用有效新版本 | `update.check` `update.check.readonly` | `update check` 发现新版本、渠道 `archive`、摘要与清单一致，且不改动任何文件 |
| | `update.apply` `update.shutdown` | 在 daemon 运行时 `update apply` 成功；旧 daemon 经 Shutdown RPC 有序退出（退出码 0、`api.json` 消失、插件进程无残留） |
| | `update.replaced` `update.scope` | 二进制与新版本产物逐字节一致、`--version` 为新版本；plugins、wheels、python、uv 不变 |
| | `update.restart` `update.audit` `update.chain` `update.final-stop` | 新版本 daemon 用同一数据目录启动、sim-echo 回到 `active`；审计依次有 `kernel.shutdown`（带目标版本与摘要）→ `kernel.stop` → `kernel.updated` → `kernel.start`；更新前后审计链 seq 连续且 `duohelm audit verify` 通过；新 daemon 有序停机 |
| 6 签名清单 | `sign.windows` `sign.macos` `sign.linux-gpg` | **NOT RUN**：没有凭证，只记录前置、流程与本次运行的未签名状态；NOT RUN 既不是通过也不是失败 |

“本地签名镜像站”是 `--offline-dir` 目录，不是 HTTP 服务：经网络的 `--manifest-url` 只允许内置更新源白名单里的 HTTPS 地址（Issue #151 U1 起发布构建按渠道内置 GitHub 的更新源，探针的回环镜像不在其中；`--pubkey-file` 给出时取代内置公钥），
所以探针用 `--offline-dir` + `--pubkey-file` 测签名与哨兵检查，并另用一个回环 HTTP 镜像证明不在内置白名单里的更新源被拒绝。
Linux 容器里的更新走 `archive` 渠道，而不是 deb / apt。

## 实测结论

**Windows 11 本机（windows/amd64，Go 1.26.0，uv 0.13.9，旧 1.0.0 → 新 1.1.0，`.zip` 产物）**：退出码 0，**PASS 39、FAIL 0、WARN 1、INFO 6、NOT RUN 3**。

- 干净环境：宿主与沙箱 PATH 上都没有 Python；产物 52.7 MiB，解压后 3710 个条目，扫描不含 `probes/`。
- 内置 uv：发布包的锁文件是可搬迁的（来源为相对路径 `../../wheels`），因此 `--frozen`、`--frozen --offline`、`--frozen --no-index` **不加 `--find-links` 也都成功**
  （`--find-links` 不是必须的，只是让“依赖只来自 wheel 目录”显式化）；wheel 被改 1 字节被锁文件哈希拒绝，wheel 目录为空时失败。
  `duohelm daemon --auto-setup-venv`：离线建环境到 `active` 约 3.2 s，常规约 2.5 s，不带 `--wheel-dir` 的常规模式同样成功（锁文件指向安装目录里的 wheels）。
- 拒绝：包体、签名、清单篡改，未知 key_id，降级，低于 `min_from_version`，过期清单与 HTTP 镜像全部被拒绝，旧版本完好，且没有触发停机。
- 应用：`update apply`（含有序停机）约 6.8 s；审计顺序为 `kernel.shutdown` → `kernel.stop` → `kernel.updated` → `kernel.start`，更新阶段结束时审计链 10 条记录，`audit verify` 通过。
- **`venv.bytecode`（已改为必需 PASS，Issue #151 U0）**：下方实测数字是该改动之前的历史运行——当时安装目录可写时，Python 往 `plugins/sim-echo/duohelm_sim_echo/__pycache__` 等写了 6 处字节码缓存（WARN）。
  对只读安装位置没有影响，但对已签名、公证的 macOS `.app` 包会破坏签名。决策是不做预编译，由 supervisor 与网关 host 给插件进程统一设置 `PYTHONDONTWRITEBYTECODE=1`（`internal/pluginipc.InterpreterEnv`），此后插件运行后出现任何新增或变化的 `__pycache__` 都判 FAIL（见 [打包、uv 引导与自动更新](../../docs/subsystems/packaging-update.md)）。
- **INFO `update.leftover`**：Windows 上正在运行的旧 `duohelm.exe` 无法立即删除，更新后顶层多了 `duohelm.exe.bak`，要到下次更新才清理。
- 签名 / 公证 / GPG：`NOT RUN`（无凭证）。

**三平台 Actions 实测**（2026-12-20，手动工作流 `Probe P8 (manual)`，[运行 50590563136](https://github.com/xiaoapple0/DuoHelm/actions/runs/50590563136)，提交 `8c7df46`，旧 1.0.0 → 新 1.1.0）：三平台**全部退出码 0、FAIL 0**。

| 平台 | PASS | WARN | INFO | NOT RUN |
| --- | --- | --- | --- | --- |
| windows-amd64（runner 本机） | 38 | 1（`venv.bytecode`） | 7 | 3 |
| linux-amd64（`debian:12-slim` 容器，普通用户，无 Python，`-strict`） | 41 | 0 | 5 | 3 |
| macos-arm64（runner 本机） | 40 | 0 | 6 | 3 |

- Linux 容器 PATH 上没有系统 Python（`-strict` 通过）；Windows 与 macOS runner 宿主上有 Python（`env.nopython` 记 INFO），被测进程在只含系统目录的沙箱 PATH 下运行。
- 三平台的 `venv.*`、`update.reject.*`、`update.apply` 与审计顺序（`kernel.shutdown` → `kernel.stop` → `kernel.updated` → `kernel.start`）结论与上面 Windows 本机一致；WARN 只有 Windows 的 `venv.bytecode`（该项此后已改为必需 PASS），Linux 与 macOS 没有出现该 WARN。
- 签名 / 公证 / GPG 在三平台均为 `NOT RUN`（无凭证）。
- 发布打包流水线（`release-package.yml`，[运行 50590577715](https://github.com/xiaoapple0/DuoHelm/actions/runs/50590577715)）的 NSIS、DMG（未签名）、deb（Ubuntu 22.04 / 24.04 与 Debian 12 容器）与 AppImage 验包结果见 [打包、uv 引导与自动更新](../../docs/subsystems/packaging-update.md)。
- 没有覆盖：真机（GPU、真实桌面）、Fedora / RPM、真实证书签名链、AppImage 的非 x86_64 与非 FUSE 环境。
