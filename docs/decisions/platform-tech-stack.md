# 平台技术选型决策记录

本页记录 DuoHelm 平台阶段（[Issue #7](https://github.com/xiaoapple0/DuoHelm/issues/7) 的 M0）已做出的技术选型，只写**选择、简短理由和验证状态**。它不是子系统设计参考，不描述运行时契约，也不属于 [docs/subsystems/](../subsystems/README.md)；子系统契约在对应能力落地后另写。

## 状态说明

| 状态 | 含义 |
| --- | --- |
| 已定（已落地） | 选择已确认，仓库里已有对应代码与检查，“落地依据”列给出入口。 |
| 已定（尚未落地） | 选择已确认，但仓库里还没有对应实现；首批相关代码引入时再落地。 |
| 暂定，待 Pn 验证 | 选择尚未经技术探针验证，探针结论可能改变它。探针编号取自 Issue #7；目前 `probes/` 下有探针 P1（[probes/p1-local-ipc](../../probes/p1-local-ipc/README.md)）与探针 P2（[probes/p2-process-tree](../../probes/p2-process-tree/README.md)）与探针 P3（[probes/p3-secret-store](../../probes/p3-secret-store/README.md)）与探针 P7（[probes/p7-desktop-shell](../../probes/p7-desktop-shell/README.md)）与探针 P9（[probes/p9-cli-tui](../../probes/p9-cli-tui/README.md)），约定见 [probes/README.md](../../probes/README.md)；P1（本地通信）、P2（进程树清理）与 P3（密钥存储）已在 Windows、Linux、macOS 三平台实测，其结论已由 Maintainer 合入的实现确认并落地（见下表“本地插件通信”“插件运行时”“密钥存储”三行的落地依据），不再属于待验证项；P9（CLI 与 TUI）已在 GitHub Actions 的无桌面 Linux 容器里经 SSH 与 tmux 实测，结论经 Maintainer 确认并落地（见下表“客户端形态：CLI 与 TUI”一行的落地依据），同样不再属于待验证项；其余各项（桌面外壳 P7 的实测结论待 Maintainer 确认，远程管理 P10 尚未实测）仍是待验证项。 |

工具的具体版本以各自的真源文件为准，见 [README.md](../../README.md) 的“工具链版本”表，本页不重复版本号。

## 已定

| 决策项 | 选择 | 状态 | 简短理由 | 落地依据 |
| --- | --- | --- | --- | --- |
| 内核与网关语言 | Go，纯 Go、无 CGO | 已定（已落地） | 单二进制分发，三平台交叉编译。 | [go.mod](../../go.mod)；[go.yml](../../.github/workflows/go.yml) 里关闭 CGO 的内核与网关构建步骤 |
| 契约工具链 | Buf，由单一契约来源生成各端代码，生成物入库 | 已定（已落地） | 单一来源避免多端契约漂移；生成物入库后，干净检出不装 Buf 也能构建与测试。 | [proto/buf.yaml](../../proto/buf.yaml)、[proto/buf.gen.yaml](../../proto/buf.gen.yaml)、[Taskfile.yml](../../Taskfile.yml) 的 `generate:check` |
| 插件运行时 | Python + `uv`，每个插件独立虚拟环境，用户侧免预装 Python | 已定（已落地） | 插件之间依赖互不污染；用户不需要自己准备 Python。 | 插件独立 `.venv`：[plugins/sim-echo](../../plugins/sim-echo)（M1.8，PR #33）；插件 SDK：[sdk/python](../../sdk/python)；内核托管：[kernel/internal/supervisor](../../kernel/internal/supervisor) 拉起 `.venv` 内的 `python -m <entrypoint>`，经 [kernel/internal/proctree](../../kernel/internal/proctree)（M1.5，PR #30，采用 P2 方案）清理整棵进程树；入口 `duohelm daemon`（M1.9）。M1 的 daemon 不自动创建 `.venv`，用户侧免预装 Python 的打包与自动环境准备仍待 P8，契约见 [插件进程托管引擎](../subsystems/plugin-supervisor.md) |
| 本地插件通信 | gRPC + Protobuf over 回环 TCP（`127.0.0.1` 随机端口 + 会话 Token + 就绪文件交换端口），三平台统一；UDS 作为备选，stdio 管道作最后兜底 | 已定（已落地） | 复用同一份 Buf 契约；三平台探针均通过，且不依赖 Windows 最低版本（UDS 需要 Windows 10 1803+）。同机进程可连、浏览器经 localhost 访问等风险由会话 Token 与 M1.6 约束兜底。UDS 的备选方案与改用条件见 [P1 探针 README](../../probes/p1-local-ipc/README.md)，该段随 PR #26 合入。 | P1 结论回写（PR #26、#27）；传输与会话 Token 实现 [kernel/internal/pluginipc](../../kernel/internal/pluginipc)（M1.6，PR #31，TCP 为默认传输）；Python 端实现 [sdk/python](../../sdk/python)（M1.8，PR #33）；端到端验证 [e2e_simecho_test.go](../../kernel/internal/supervisor/e2e_simecho_test.go)；契约与已知边界见 [插件进程托管引擎](../subsystems/plugin-supervisor.md) |
| 密钥存储 | 系统密钥库，三平台都用内核自写的薄封装（不用 `99designs/keyring`，不直接依赖 `zalando/go-keyring`）：Windows 经 `golang.org/x/sys/windows` 调 advapi32 的 `CredWriteW` / `CredReadW` / `CredDeleteW`，Linux 经 `godbus/dbus/v5` 使用 Secret Service，macOS 调 `/usr/bin/security -i`；没有系统密钥库的环境用口令加密文件（Argon2id + XChaCha20-Poly1305）。两个后端由用户**显式选择**，不做静默回退；值上限统一 2560 字节，id 限定小写 | 已定（已落地） | 三平台 `CGO_ENABLED=0` 下都可用：`99designs/keyring` 的 macOS 后端需要 CGO，`go-keyring` 在 macOS 上条目名含反斜杠或单引号时出错、值上限 3003 字节且钥匙串被锁时挂起，所以三平台统一自写薄封装；文件后端不静默替代系统密钥库，避免用户误以为密钥在系统密钥库里。 | 探针 P3 实测与推荐 [probes/p3-secret-store/README.md](../../probes/p3-secret-store/README.md)（CI 运行 48013463222、48019503898），Maintainer 于 2026-12-09 确认；实现 [kernel/internal/secrets](../../kernel/internal/secrets)：文件后端（M2.6a，PR #55）、系统密钥库后端（M2.6b，服务名 `DuoHelm`，每次调用默认 5 秒超时，超时 / 不可达 / 被锁返回 `ErrUnavailable`；Windows、Linux 与 macOS 的 `realkeyring` 手动测试结果见 [密钥库](../subsystems/secrets.md) 的“系统密钥库后端”一节）；契约见 [密钥库](../subsystems/secrets.md)。`duohelm daemon` 经 `--secrets-backend` 显式选择后端并在启动时打开（M2.8b，PR #58），目前没有读写密钥的调用方 |
| 本地存储与审计 | SQLite（WAL，纯 Go 驱动 `modernc.org/sqlite`）+ 追加式哈希链审计日志；迁移用仓库内自研的最小迁移器 | 已定（已落地） | 嵌入式存储，纯 Go 驱动不引入 CGO；哈希链让审计记录可校验是否被篡改。 | 存储底座 [kernel/internal/store](../../kernel/internal/store)：数据目录、每个连接都生效的 PRAGMA、唯一写事务入口与迁移器（M2.2a，PR #41）、数据目录单实例锁（M2.2b，PR #42）；审计 [kernel/internal/audit](../../kernel/internal/audit)：`audit_log` 表与拒绝 `UPDATE` / `DELETE` 的触发器、哈希链与脱敏（M2.4a，PR #44）、`Verify` / `Head` 链校验与链尾锚点（M2.4b，PR #45）；`duohelm daemon` 启动时先校验审计链、失败即拒绝启动（M2.8b，PR #58）；只有 `store` 可以直接导入驱动由 `archtest` 规则 R15 锁定（M2.8c）；契约见 [本地存储](../subsystems/storage.md) |
| 客户端 ↔ 内核协议 | Connect 协议，默认只监听回环并要求会话 Token；远程管理默认关闭 | 已定（已落地） | 回环加会话 Token 是最小暴露面。 | 契约与生成物（M3.0）；服务端 [kernel/internal/api](../../kernel/internal/api)（M3.2a–M3.2d）与状态文件 [kernel/apistate](../../kernel/apistate)，已由 `duohelm daemon` 装配（M3.3，默认开启，`--api=false` 关闭）；客户端侧：`kernel/client` 与 `duohelm status`（M3.4a）、`plugin` / `task` / `audit` 子命令（M3.4b）、`halt` / `resume` / `events`（M3.4c）与 `duohelm tui`（M3.5a：状态栏与插件卡片墙；M3.5b：急停 / 解除、任务面板、事件流驱动的刷新与断线重连）；依赖方向由 `archtest` R1（客户端与 `kernel/apistate`、`kernel/client` 不得依赖 `kernel/internal`）、R16（`api` 单包）、R17（只有 `kernel/cmd/duohelm` 可导入 `api` 与 `halt`）锁定（M3.7）；各子任务随 Issue #63 的 PR #69–#80 合入；契约见 [控制 API](../subsystems/control-api.md)、[CLI 与 TUI](../subsystems/cli-tui.md) |
| 客户端形态：CLI 与 TUI | CLI 用 `cobra`，TUI 用 Bubble Tea，与内核同一二进制 | 已定（已落地） | 一个二进制覆盖内核、CLI、TUI 三种入口。 | 代码：[kernel/cli](../../kernel/cli)（cobra，M3.4a–c）、[kernel/tui](../../kernel/tui)（Bubble Tea + Lip Gloss，M3.5a–b）、入口 [kernel/cmd/duohelm](../../kernel/cmd/duohelm)；依赖范围由 `archtest` R19（只有 `kernel/cli` 与 `kernel/cmd/duohelm` 可导入 cobra）、R20（只有 `kernel/tui` 可导入 `charmbracelet`）锁定（M3.7）；探针 P9（[probes/p9-cli-tui](../../probes/p9-cli-tui/README.md)，PR #81）2026-12-13 在 GitHub Actions 的 `debian:12-slim` 容器（无任何图形库包）里经 `ssh -tt` 与 tmux 实测：26 项必需检查全部 PASS（`TERM` 为 `xterm-256color`、`vt100`、`dumb` 下 TUI 的渲染、急停、解除、退出与终端恢复均通过，二进制静态链接、daemon 无共享库映射），结论经 Maintainer 确认，无遗留问题；红底高亮只在 `xterm-256color` 下出现，其余 `TERM` 靠固定文字 `HALTED 已急停` 表达（设计如此）；Windows 与 macOS 终端下的 TUI 渲染不在 P9 范围内 |

## 暂定，待探针验证

| 决策项 | 当前选择 | 状态 | 简短理由 |
| --- | --- | --- | --- |
| 跨机网关协议 | 复用插件 gRPC 契约 + mTLS + 一次性配对码 + 证书指纹固定；由内核主动连接网关 | 暂定，待 P6 验证（模拟版） | 一套契约覆盖本地与跨机；内核主动外连网关，内核所在机器不需要开放入站端口。 |
| 客户端形态：桌面外壳 | Wails v3 + 原生 HTML/CSS/JS（零构建，`//go:embed`）；WebView 受阻时切换 Tauri 2 | 暂定，待 P7 验证 | 与内核同为 Go 技术栈，前端不引入构建链。 |
| 远程管理方案 | 具体方案尚未确定（默认关闭，见上表“客户端 ↔ 内核协议”） | 暂定，待 P10 验证 | 方案由探针结论决定。 |
| 打包与更新 | Go 交叉编译 + `uv` 携带独立 Python + 带签名校验的更新 | 暂定，待 P8 验证 | 用户侧免预装运行时，更新包可校验来源。 |

## 维护方式

某项探针有结论或某项选择落地后，更新本页对应行的状态；实测结论写在该探针目录的 `README.md`。
