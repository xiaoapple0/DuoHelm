# CLI 与 TUI（客户端）

本参考文档描述 `duohelm` 二进制里的客户端侧：客户端基础包 `kernel/client`、命令行 `kernel/cli`（cobra）与二进制入口 `kernel/cmd/duohelm` 的接线。终端界面 `kernel/tui`（`duohelm tui`，Bubble Tea + Lip Gloss）由 M3.5a 起提供骨架、状态栏与插件卡片墙，M3.5b 起提供急停 / 解除、任务面板、事件流驱动的刷新与断线重连。

> **目前实现到 M3.5b，另有 G3b-2 的 `gateway` 子命令**：`kernel/client`（全部）、cobra 迁移（`--version`、`daemon` 行为不变）、全局参数 `--data-dir` / `--json`、统一退出码、`duohelm status`、`duohelm tui` 的注入钩子（未注入时运行期错误），以及 M3.4b 的查询与插件操作命令：`plugin list|start|stop|pause`、`task list|runs`、`audit tail|verify`，Issue #87 P8.1b 的 `plugin setup`（不连接内核），以及 M3.4c 的急停与事件命令：`halt`、`resume`、`events`；Issue #85 G3b-2 的跨机网关命令：`gateway list|pair|unpair`；Issue #86 R3b 的远程管理命令：`remote enable|disable|status|pair|devices list|devices revoke|confirm-code`；M3.5a 起 `duohelm tui` 可用（状态栏、插件卡片墙、插件启停暂停）；M3.5b 起 TUI 另有急停（`H`）与解除（`R` 加二次确认）、任务面板（`t`）、“初始快照 + `WatchEvents` 事件流”驱动的刷新（不再轮询）以及断线后按 1s–30s 指数退避的自动重连（含重新读取状态文件）。控制 API 的服务端契约见 [控制 API](control-api.md)。

## 职责与边界

- **负责**：
  - `kernel/client`：读取状态文件（`kernel/apistate`，Fail-Closed）、构造生成的 `KernelServiceClient`（基于 `netguard.NewTransport()`，HTTP/1.1 + 明文 HTTP/2，`http.Client.Timeout == 0`）、经 Connect 拦截器给每个请求注入 `Authorization: Bearer <Token>` 与 `DuoHelm-Client`、事件流 90 秒空闲看门狗（`Client.Watch`，经注入时钟，返回 `ErrStreamIdle`）、错误分类（`ErrNotRunning` / `ErrStateInvalid` / `ErrUnauthenticated` / `ErrStreamIdle`，`errors.Is` 判别）、`RequestShutdown` 与 `WaitStopped`（Issue #87 P8.0，等待 `api.json` 消失且端口关闭）；生成的客户端嵌入在 `Client` 里，新增的 RPC 随契约自动可用，包括 Issue #86 R3b 的 `Client.RemoteAdmin`（独立的 `RemoteAdminServiceClient`，与 `KernelServiceClient` 共用同一个 HTTP 客户端与拦截器，同样带 Token 与客户端类型，见 `kernel/client/remoteadmin_test.go`），以及 G3b-1 的 `ListGateways` / `PairGateway` / `UnpairGateway`（经同一拦截器带 Token 与客户端类型，错误码原样保留，见 `kernel/client/gateway_test.go`；CLI 的 `duohelm gateway` 子命令见“网关命令（Issue #85 G3b-2）”一节，TUI 没有网关界面）；
  - `kernel/tui`：M3.5a–b 的终端界面（见“终端界面（M3.5a / M3.5b）”一节）；`Run` 是 `duohelm tui` 的入口，由 `kernel/cmd/duohelm` 注入 `Env.RunTUI`；
  - `kernel/cli`：cobra 命令树、全局参数、退出码映射 `ExitCode`、`--json`（protojson）输出、`status` 与 M3.4b 各查询 / 插件操作命令的人类输出（表格、服务端文本的转义）、`audit tail` 的反转与 `audit verify` 的失败退出、M3.4c 的 `halt` / `resume`（含确认）与 `events` 的输出和退出码映射，Issue #87 P8.0 的 `shutdown`（见“停机命令”一节），M3.4b 之外的 `gateway list|pair|unpair`（G3b-2，含配对码脱敏）、`watchlist list|add|remove`（见“自选名单命令”一节）与 `remote ...`（Issue #86 R3b，见“远程管理命令”一节），以及 `daemon` / `tui` 的注入钩子（`Env.RunDaemon`、`Env.RunTUI`）与 `resume` 的终端检测钩子（`Env.Stdin`、`Env.IsTerminal`）；
  - `kernel/apistate.DefaultDataDir()`：默认数据目录 `<os.UserConfigDir()>/duohelm` 的唯一实现，daemon 与客户端共用，避免两份实现漂移。
- **不负责**：
  - 服务端、鉴权与状态文件的写入（[控制 API](control-api.md)）；
  - 自动重连：`kernel/client` 不重连，只在断线时返回可判别的错误；重连由 TUI 负责（M3.5b，见“断线重连”），CLI 的 `events` 不重连；
  - 版本协商：`GetStatus` 的 `api_version` 由调用方判断；
  - 桌面外壳与网页客户端（它们是同一套 API 的另外两个客户端，不在本文档；桌面外壳与主壳前端见 [桌面外壳与主壳前端](desktop-shell.md)，网页远程管理的前端见该文档的“远程模式”一节）。
- **依赖方向**：`kernel/client` 只依赖 `kernel/apistate`、`gen/go`、`connectrpc.com/connect`、`internal/netguard` 与标准库；`kernel/cli` 依赖 `kernel/client` 与 cobra，**不导入 `kernel/tui`**，也不导入 daemon 的实现（由 `kernel/cmd/duohelm` 注入）；`kernel/tui` 只依赖 `kernel/client`、`gen/go/...`、Bubble Tea、Lip Gloss 与标准库（不导入 `kernel/cli`，避免把 cobra 带进来）。三者都不得依赖 `kernel/internal/...`（`archtest` R1 机械约束 `kernel/cli`、`kernel/tui`、`kernel/client` 与 `kernel/apistate`，M3.7 把后两者加入来源）。第三方库的范围同样由规则锁定：只有 `kernel/cli`（含子包）、`kernel/cmd/duohelm` 与 `gateway/cmd/duohelm-gateway`（网关自己的二进制，不属于本文档范围）可以直接导入 cobra（R19），只有 `kernel/tui`（含子包）可以直接导入 `github.com/charmbracelet/...`（R20）；`kernel/cmd/duohelm` 是唯一可以导入 `kernel/internal/api` 与 `kernel/internal/halt` 的包（R17）。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 连接、拦截器、传输配置 | [`kernel/client/client.go`](../../kernel/client/client.go)（`Dial`、`Options`、`newHTTPClient`、`interceptor`） |
| 错误类别与分类规则 | [`kernel/client/errors.go`](../../kernel/client/errors.go) |
| 流空闲看门狗 | [`kernel/client/watch.go`](../../kernel/client/watch.go)（`Watch`、`EventStream`、`StreamIdleTimeout`）、[`clock.go`](../../kernel/client/clock.go) |
| 命令树、全局参数、退出码 | [`kernel/cli/cli.go`](../../kernel/cli/cli.go)（`Execute`、`ExitCode`、`UsageError`） |
| `status` 与 `--json` 输出 | [`kernel/cli/status.go`](../../kernel/cli/status.go)、[`dial.go`](../../kernel/cli/dial.go)（`writeJSON`） |
| `plugin` / `task` / `audit` 子命令 | [`kernel/cli/plugin.go`](../../kernel/cli/plugin.go)、[`task.go`](../../kernel/cli/task.go)、[`audit.go`](../../kernel/cli/audit.go)，`plugin setup` 在 [`pluginsetup.go`](../../kernel/cli/pluginsetup.go)；表格输出与转义在 [`render.go`](../../kernel/cli/render.go)（`cell`、`writeTable`）；统一的“拨号 + 超时 + 关闭”在 [`dial.go`](../../kernel/cli/dial.go)（`withClient`） |
| TUI 的状态机、渲染、I/O 接口与入口 | [`kernel/tui/model.go`](../../kernel/tui/model.go)（`Model`、`Update`、连接代数与重连状态机、急停 / 解除确认）、[`view.go`](../../kernel/tui/view.go)（`View`、状态栏、卡片墙、提示行）、[`panel.go`](../../kernel/tui/panel.go)（任务面板）、[`watch.go`](../../kernel/tui/watch.go)（事件流泵 `pump` 与 goroutine 跟踪器）、[`io.go`](../../kernel/tui/io.go)（`API`、`NewAPI`、`Redial`）、[`run.go`](../../kernel/tui/run.go)（`Run`）、[`clean.go`](../../kernel/tui/clean.go)（服务端文本转义） |
| `remote` 子命令（Issue #86 R3b） | [`kernel/cli/remote.go`](../../kernel/cli/remote.go)（`newRemoteCmd`）；真实 daemon 的端到端测试在 [`kernel/cmd/duohelm/remoteadmin_test.go`](../../kernel/cmd/duohelm/remoteadmin_test.go) |
| `gateway` 子命令与配对码脱敏 | [`kernel/cli/gateway.go`](../../kernel/cli/gateway.go)（`newGatewayCmd`、`redactCode`、`redactError`）；真实 daemon + 真实 `duohelm-gateway` 的端到端测试在 [`kernel/cmd/duohelm/e2e_gateway_test.go`](../../kernel/cmd/duohelm/e2e_gateway_test.go) |
| `update` 子命令（Issue #87 P8.2c） | [`kernel/cli/update.go`](../../kernel/cli/update.go)（`newUpdateCmd`、`stopKernelForUpdate`）；check / apply 的共用逻辑在 [`internal/updatecli`](../../internal/updatecli/updatecli.go)；进程内端到端测试在 [`kernel/cli/update_test.go`](../../kernel/cli/update_test.go) 与 [`update_helpers_test.go`](../../kernel/cli/update_helpers_test.go) |
| 二进制入口与 daemon 接线 | [`kernel/cmd/duohelm/main.go`](../../kernel/cmd/duohelm/main.go) |
| 默认数据目录 | [`kernel/apistate/datadir.go`](../../kernel/apistate/datadir.go) |

## 命令与全局参数

| 命令 | 说明 | 状态 |
| --- | --- | --- |
| `duohelm --version` | 输出 `duohelm <版本>`，退出码 0 | M3.4a |
| `duohelm daemon <参数…>` | 常驻内核；参数原样交给 `parseDaemonArgs`（cobra 子命令 `DisableFlagParsing`），必须写在 `daemon` 之后 | M3.4a（行为不变） |
| `duohelm status` | 内核版本、API 版本、已运行时长、急停状态（已急停时以 `!!! 已急停 !!!` 醒目标出并列出时间、原因、发起方）、插件按状态计数、任务数 | M3.4a |
| `duohelm tui` | 终端界面（见“终端界面（M3.5a / M3.5b）”）；`Env.RunTUI` 未注入时返回运行期错误（退出码 1）；内核未运行等拨号错误按退出码 3；正常退出（`q` / Ctrl+C）退出码 0 | 入口 M3.4a，实现 M3.5a / M3.5b |
| `duohelm plugin list` | 全部插件的表格，列 `NAME`、`PLUGIN ID`、`STATE`、`DISABLED`、`REASON`（按名称升序，即内核返回的顺序） | M3.4b |
| `duohelm plugin start\|stop\|pause <插件名>` | 启动（恢复）、停用（持久化“用户停用”）、暂停；成功后输出该插件操作返回时刻的快照（同一张表，仅一行） | M3.4b |
| `duohelm plugin setup <插件目录名>\|--all --plugins-dir <目录> [--uv-bin <路径>] [--wheel-dir <目录>] [--python-dir <目录>] [--offline] [--json]` | Issue #87 P8.1b（`--python-dir` 是 P8.3a-1 增加的：随包内置的受管 Python 目录，必须是已存在的目录、显式空白值是用法错误；给出后 `pyenv.Options.ManagedPythonOnly` 生效，uv 只用其中的 Python、`UV_PYTHON_DOWNLOADS=never`，口径与 `duohelm daemon --python-dir` 相同，见 [插件进程托管引擎](plugin-supervisor.md)）：**不连接内核、不写审计**（不要求 daemon 在运行，直接调用根 `internal/pyenv`，所以不违反 R1），为 `<插件根目录>/<名>`（或 `--all`：按 daemon 的发现规则枚举，只看含 `duohelm.toml` 的直接子目录、跳过 `.` 开头的）在 `<数据目录>/venvs/<plugin_id>-<uv.lock 哈希前 12 位>`（该环境属于另一份程序时末尾加内置 Python 目录的哈希，见 [打包、uv 引导与自动更新](packaging-update.md)）准备独立环境，口径与 `duohelm daemon --auto-setup-venv` 完全一致（`--data-dir` 默认同 daemon），已就绪幂等跳过。`--plugins-dir` 必填；`<插件目录名>` 与 `--all` 必须且只能给一个；名称只能是一级目录名（含路径分隔符、`.` / `..`、`.` 开头一律用法错误，不会逃出插件根目录）；显式给出的空白 `--uv-bin` / `--wheel-dir` / `--python-dir` / `--data-dir` 是用法错误；`--wheel-dir` 必须是已存在的目录；uv 依次按 `--uv-bin`、`duohelm` 同目录随附的 `uv`（`Env.ExeDir`）、`PATH` 定位，所有目录与 uv 在开始处理任何插件之前校验。一个插件失败不影响其余，全部处理完后有失败退出码 1（错误说明失败个数），`--json` 与人类输出都先输出完整结果：人类输出是 `NAME`、`PLUGIN ID`、`RESULT`（`synced` / `ready` / `failed`）、`ENV DIR / ERROR` 表（`--all` 没有插件时输出“没有插件”）；`--json` 是 `{ok, data_dir, uv, offline, plugins: [{name, plugin_id, ok, synced, env_dir, python, error}]}`（非 protojson，这是它与其他命令的差异，同 `audit verify` 一样失败时仍先输出结果）。Ctrl+C 取消时不再处理后面的插件。 | P8.1b |
| `duohelm task list` | 任务表，列 `ID`、`HANDLER`、`ENABLED`、`NEXT RUN`、`TRIGGER`（没有下一次触发时 `NEXT RUN` 为 `-`） | M3.4b |
| `duohelm task runs <任务ID> [--limit N]` | 任务最近的运行记录（内核顺序：最新在前），列 `RUN ID`、`STATUS`、`SCHEDULED`、`STARTED`、`FINISHED`、`REASON`（未设置的时刻为 `-`） | M3.4b |
| `duohelm audit tail [--limit N]` | 审计链最新的若干条记录，**按 seq 升序**（最新在最后），列 `SEQ`、`TIME`、`ACTOR`、`ACTION`、`PAYLOAD` | M3.4b |
| `duohelm update check [--manifest-url URL\|--offline-dir 目录] [--pubkey-file 文件] [--json]` | 检查是否有可用更新（见“更新命令（Issue #87 P8.2c）”），只读，不改任何文件 | P8.2c |
| `duohelm update apply [同 check 的参数] [--yes]` | 验签、下载校验、停内核、替换二进制、冒烟，失败回滚；标准输入不是终端且没有 `--yes` 时用法错误 | P8.2c |
| `duohelm audit verify` | 校验审计链；通过时输出记录数、链尾 seq 与哈希，不通过时退出码 1 并输出首个出错 seq 与原因 | M3.4b |
| `duohelm halt [--reason <文本>]` | 全局急停，立即执行不需要确认；输出已急停状态 | M3.4c |
| `duohelm resume [--reason <文本>] [--yes]` | 解除急停；没有 `--yes` 时终端内要输入 `resume` 确认，非终端以用法错误拒绝 | M3.4c |
| `duohelm shutdown [--reason <文本>] [--wait 30s]` | 请求本机内核有序停机（Issue #87 P8.0，`KernelService.Shutdown`）：内核先写 `kernel.shutdown` 审计，再走与 SIGTERM 相同的停机路径；默认等待内核真正退出（`api.json` 消失且端口关闭），`--wait 0` 只确认已受理；内核未运行退出码 3，被拒绝、等待超时退出码 1 | Issue #87 P8.0 |
| `duohelm events [--topic <前缀>]...` | 持续打印内核事件直到 Ctrl+C；`--json` 为 JSON Lines | M3.4c |
| `duohelm gateway list` | 已配对网关的表格，列 `ID`、`NAME`、`ADDR`、`STATE`、`ENABLED`、`PAIRED AT`（按网关 ID 升序，即内核返回的顺序）；没有网关时输出“没有已配对的网关” | G3b-2 |
| `duohelm gateway pair --name <名> --addr <host:port> --code <配对码> [--fingerprint <指纹>]` | 用网关本机 `duohelm-gateway pair` 给出的一次性配对码配对；成功后输出新网关的一行表；非私网地址的风险提示（建议改用 WireGuard / Tailscale）写到 stderr | G3b-2 |
| `duohelm gateway unpair <网关ID>` | 解除内核侧的配对（断开连接、删记录与私钥）；提示网关主机上另需 `duohelm-gateway unpair` | G3b-2 |

| `duohelm watchlist list` | 自选名单，每行一只，末行是“当前数量/上限”；空名单输出一行说明 | — |
| `duohelm watchlist add\|remove <代码>...` | 添加 / 删除自选证券（`600000.SH`、`510300.SH` 这样的写法） | — |

全局参数（写在子命令前后均可，对客户端命令生效）：

- `--data-dir <目录>`：定位状态文件 `<数据目录>/api.json`，默认与 daemon 相同（`apistate.DefaultDataDir`）；显式给出的纯空白是用法错误；
- `--json`：结构化输出，见下。

`daemon` 的参数不是全局参数：`duohelm --data-dir x daemon …`（在 `daemon` 之前写任何参数）是用法错误，提示“请把参数写在 daemon 之后”，不静默丢弃也不转发。`--version` 只能单独使用（`duohelm --version extra`、`duohelm --version daemon` 都是用法错误）。

## 退出码

所有子命令统一，0–3 由 `cli.ExitCode(err)` 映射；4 只由 `daemon` 使用，由 `kernel/cmd/duohelm` 的 `exitCode` 在其之上补充（`kernel/cli` 按 `archtest` R1 不能导入 `kernel/internal/store`）：

| 退出码 | 含义 |
| --- | --- |
| 0 | 成功 |
| 1 | 运行期错误（包括其他 RPC 错误——如 `NotFound`、`FailedPrecondition`、`InvalidArgument`、`Internal`，事件流看门狗超时，`daemon` / `tui` 未接入，`audit verify` 校验不通过，`resume` 在终端里没有输入 `resume`，以及 `events` 被断连 / 看门狗 / 内核关闭流结束） |
| 2 | 用法错误：`cli.UsageError`（包括 `resume` 没有 `--yes` 且标准输入不是终端、`events --topic` 为空白），以及 cobra 自身的参数解析错误（未知参数、未知子命令、缺参数、参数个数不对）；用法错误时 stdout 不输出任何内容 |
| 3 | 无法连接内核：未运行（状态文件不存在，或连接被拒绝——后者提示“状态文件可能残留自已退出的内核”）、状态文件非法、鉴权失败（提示“状态文件里的 Token 与运行中的内核不一致”） |
| 4 | 仅 `daemon`：数据目录已被另一个实例占用（`store.ErrLocked`），常量为 `apistate.ExitDataDirLocked`。桌面外壳据此区分“等持有者就绪”与“启动失败”（见 [desktop-shell.md](desktop-shell.md)），是跨进程契约 |

cobra 的 `SilenceErrors` / `SilenceUsage` 已打开，错误统一由 `main` 以 `duohelm: <错误>` 打印到 stderr。`kernel/cmd/duohelm` 的 `usageError` 是 `cli.UsageError` 的别名，所以 `parseDaemonArgs` 返回的用法错误同样退出码 2。

## `--json` 约定

输出 protojson（`UseProtoNames: true`、`EmitUnpopulated: true`），一条命令一个 JSON 文档（`events` 例外：每行一个 JSON，即 JSON Lines）。protojson 会故意随机化空白，所以输出再经 `json.Indent` 规整为确定的两空格缩进。失败时 stdout 为空，错误在 stderr，退出码按上表；**例外有两处**：`plugin setup` 有插件失败时同样先输出完整结果再退出码 1（见上表），以及 `audit verify` 校验不通过：校验不通过是正常响应（不是 RPC 错误），`--json` 下 stdout 先输出完整的响应文档（`valid=false`、`failed_seq`、`reason`），再以退出码 1 退出，错误同时写在 stderr。`plugin start|stop|pause --json` 输出各自的响应消息（`StartPluginResponse` 等，内含 `plugin` 快照），`audit tail --json` 输出 `ListAuditResponse`（`records` 已反转为 seq 升序），`halt --json` / `resume --json` 输出 `HaltResponse` / `ResumeResponse`。默认的人类输出（表格 / 键值）不保证稳定，脚本请用 `--json`。

## 客户端类型与审计

CLI 发送的 `DuoHelm-Client` 固定为 `cli`（TUI 为 `tui`：`tui.Run` 无论调用方传什么都强制为 `tui`；由 `kernel/client` 的 `Options.ClientType` 决定，只接受 `cli` / `tui` / `desktop` / `web`）。内核把客户端发起的操作审计为 `actor = user`、payload 的 `client` 为该值；`status` 是只读调用，不产生审计。

## 查询与插件操作命令（M3.4b）

- **位置参数**：`plugin start|stop|pause` 要且只要一个插件名（`plugin setup` 的参数规则见上表），`task runs` 要且只要一个任务 ID；缺少、多余、空串或纯空白都是用法错误（退出码 2），**不向内核发请求**。`plugin`、`task`、`audit` 单独使用或写未知子命令同样是用法错误。
- **`--limit`**：`task runs` 与 `audit tail` 的 `--limit` 是 32 位整数（超出范围或非数字是用法错误），取值**原样交给内核**，客户端不复制内核的边界，避免与契约漂移。两者省略 `--limit` 时的行为不同：`task runs` 发 0，由内核取默认 50；`audit tail` 由 CLI 自己取默认 **20**（最新 20 条，区别于 `ListAudit` 面向通用分页的内核默认 100）。显式给出的值（含 `--limit 0`）一律原样发出：0 表示内核默认值（`task runs` 为 50、`audit tail` 为 100），负数与超过上限（`task runs` 500、`audit tail` 1000）由内核返回 `InvalidArgument`，退出码 1。
- **`audit tail`**：以 `descending=true` 调用 `ListAudit`（取链尾最新的 limit 条、最新在前），再反转为 seq 升序输出，贴合 `tail` 的阅读习惯；`--json` 的 `records` 同样已反转。它不使用 `after_seq`，没有跟随（`-f`）模式，持续观察用 `events`。
- **`audit verify`**：先输出结果再退出，见“`--json` 约定”里的例外。人类输出为“审计链校验：通过 / 失败”“记录数”“链尾 seq”“链尾哈希”，失败时追加“首个出错 seq”与“原因”；错误信息（stderr）也带出错 seq 与原因。
- **`STATE`** 取值：`off`、`starting`、`active`、`paused`（自动暂停显示 `paused(auto)`）、`failed`、`incompatible`，枚举里未知的取值显示 `unknown`（`--json` 里仍是原始枚举值）。`DISABLED` 为 `yes` / `no`，是否持久化停用；空的 `PLUGIN ID`、`REASON` 等文本列显示 `-`。没有数据时输出一行说明（“没有插件”“没有任务”“没有运行记录”“审计链为空”）而不是只有表头。
- **服务端文本转义**：`REASON`、`PAYLOAD`、插件名等来自内核乃至插件的文本在人类输出里经 `cell` 处理：不可打印字符（换行、制表符、终端转义序列、行 / 段分隔符、双向文本覆盖符等）转成可见的 `\xNN` / `\uNNNN`，既不会打乱表格，也不能控制用户的终端；普通空格与 CJK 文本原样保留。`--json` 输出保持原文（由 JSON 自身转义）。
- **超时**：查询命令的一元调用 10 秒；`plugin start|stop|pause` 为 60 秒——停用要等插件有序退出，清单允许的最长 Shutdown 时限是 30 秒，沿用 10 秒会在内核仍在处理时由客户端先报超时。
- **审计**：写操作经控制 API 审计为 `actor = user`、payload 的 `client` 为 `cli`；只读命令不产生审计。

## 急停、解除与事件命令（M3.4c）

- **`halt [--reason <文本>]`**：**立即执行，不需要确认**（急停只会让系统更安全，门槛应最低），不读标准输入。`--reason` 原样交给内核（最长 256 字节由内核校验，超长为 `InvalidArgument`，退出码 1）。成功后输出“已急停”与内核返回的状态（自 / 原因 / 发起方，文本经 `cell` 转义）；`--json` 输出 `HaltResponse`。幂等：已急停时输出既有状态（首次急停的时间、原因与发起方）。
- **`resume [--reason <文本>] [--yes]`**：解除需要人工确认，由客户端负责（API 不做交互）。三条确认路径：
  1. **`--yes`**：跳过确认，不读标准输入，终端与非终端都可用（脚本必须显式给出）；
  2. **没有 `--yes` 且标准输入是终端**：在 **stderr** 输出提示（保证 `--json` 时 stdout 只有结果文档），读一行输入，去掉首尾空白后**区分大小写地等于 `resume`** 才继续；其他任何输入（含空行、`yes`、`RESUME`、EOF）都不解除，退出码 1，提示“已取消，未解除急停”，**不向内核发请求**；等待输入时收到停止请求（Ctrl+C）立即返回，同样不发请求；
  3. **没有 `--yes` 且标准输入不是终端**：直接以用法错误拒绝（退出码 2，提示加 `--yes`），不读输入——即使管道里喂了 `resume` 也不接受，不静默执行，也不发请求。
  “是否终端”经可注入的 `Env.IsTerminal(Env.Stdin)` 判断；`Env.Stdin` 或 `Env.IsTerminal` 为 nil 都按非终端处理（Fail-Closed，必须 `--yes`）。生产实现在 [`kernel/cmd/duohelm/terminal.go`](../../kernel/cmd/duohelm/terminal.go)：只有 `*os.File` 才可能是终端，用 `go-isatty` 判断，Windows 上 Git Bash / Cygwin 的伪终端（mintty）也算终端。解除成功输出“急停：已解除”；`--json` 输出 `ResumeResponse`。幂等：未急停时同样成功。
- **契约核对（两个命令）**：`Halt` 成功后内核返回的状态必须是已急停、`Resume` 成功后必须是未急停；否则返回运行期错误（退出码 1，提示用 `duohelm status` 核对），不向用户报一个与内核实际状态矛盾的“成功”。
- **`events [--topic <前缀>]...`**：持续打印内核事件。`--topic` 可重复，不写表示全部事件；前缀的命名规则由内核校验（非法返回 `InvalidArgument`，退出码 1），客户端只拒绝空串或纯空白的笔误（用法错误，退出码 2，不发请求）。
  - **输出**：人类模式每个事件一行——本机时区时间、`#<seq>`、Topic 与内容（插件状态 `from → to` 与原因、任务运行状态与原因、急停 / 解除、…）；服务端文本经 `cell` 转义，保证一事件一行且不会控制终端。`--json` 为 **JSON Lines**：每个事件一行紧凑 JSON（protojson，`UseProtoNames`、`EmitUnpopulated`），stdout 始终是纯 JSON Lines。
  - **不打印**：`Heartbeat`（只用于喂看门狗，两种模式都不输出）；没有可识别 payload 的事件（新服务端的新类型，按契约忽略）。
  - **`EventsDropped`**：人类模式输出醒目的“!!! 本流因消费过慢丢弃了 N 条事件 … 请用 duohelm status / plugin list / task list 重新查询 !!!”；`--json` 模式它就是流里的一行（`events_dropped`），不额外插入非 JSON 文本。
  - **结束与退出码**：收到停止请求（Ctrl+C / SIGTERM，由 `main` 取消 ctx）退出码 **0**；`kernel/client` 看门狗报 `ErrStreamIdle`（90 秒没有任何消息，含心跳）、流中途出错（连接断开）、内核正常关闭了流（停机）都是退出码 **1**，错误信息写明原因并说明“不会自动重连，请重新运行”（重连由 TUI 负责，CLI 不重连）；一开始就连不上内核或鉴权失败按 `client` 的分类退出码 **3**。若看门狗超时与停止请求同时发生，如实报告超时。
  - **没有整体超时**：`events` 经 `globals.dial` 直接拨号（不经 `withClient` 的一元超时），流的生命周期由 ctx 与看门狗决定；退出前先 `Close` 流再关闭连接。输出写入失败（例如 stdout 管道已关闭）立即以运行期错误退出。
- **审计**：`halt` / `resume` 在内核审计为 `kernel.halt` / `kernel.resume`（`actor = user`，payload 的 `client` 为 `cli`、`reason` 为 `--reason`）；`events` 是只读订阅，不产生审计。
- **同类点**：`status` 的急停块与 `halt` 共用 `haltDetailLines`，急停原因与发起方是其他客户端写入的文本，因此 `status` 也经 `cell` 转义（M3.4a 起原先直接输出原文，M3.4c 一并修正）。

## 停机命令（Issue #87 P8.0）

- **`duohelm shutdown`**：经 `kernel/client` 的 `RequestShutdown` 调用内核，再用 `WaitStopped` 等待退出（`--wait` 默认 30 秒，必须是非负时长，负数是用法错误；`--wait 0` 不等待、不创建定时器）。内核受理后没在时限内确认退出是运行期错误（退出码 1，stdout 不输出成功文档）。`shutdown` 命令本身不提供 `--update-to-version` / `--artifact-sha256`：更新字段只由 `duohelm update apply`（P8.2c，见“更新命令”一节）经 `client.ShutdownOptions` 传入。
- **`--json` 例外**：输出 `{"accepted": true, "already_in_progress": false, "stopped": true}`（不是 protojson：`stopped` 是客户端观察到的事实，不在 `ShutdownResponse` 里）；`--wait 0` 时 `stopped` 恒为 `false`。
- **审计**：由 daemon 写 `kernel.shutdown`（`actor = user`，payload 的 `client` 为 `cli`），CLI 不持有数据库（受 R1 约束）。
- **测试**：`kernel/cli/shutdown_test.go`（假内核，含等待退出、超时、`--wait 0`、内核拒绝、未运行、用法错误）与 `kernel/client/shutdown_test.go`（`WaitStopped` 三阶段、状态文件被新实例替换、状态文件无效 Fail-Closed）；真实二进制端到端见 [控制 API](control-api.md) 的“有序停机”。

## 更新命令（Issue #87 P8.2c）

- **`duohelm update check`**：读清单与签名（`--manifest-url`，或离线的 `--offline-dir`，二者互斥且必须给一个），用 `--pubkey-file`（duohelm-sign 生成的公钥文件，给出时只信任其中的公钥）或内置公钥验签，再判定防冻结（`ErrManifestExpired`）、防降级（`ErrDowngrade`）、最低可升级版本（`ErrBelowMinFrom`）；`dev` 构建恒返回 `ErrDevVersion`，已是最新不是错误。人类输出给出当前 / 最新版本、渠道与制品摘要，`--json` 输出结构化文档。渠道判不出、或确认不了能否替换时，只报告版本信息与 `channel_error`，不给制品；deb 与 Windows 桌面绿色版只给出 `manual_upgrade` 提示，`update apply` 在下载与停内核之前以同样的提示拒绝。
- **`duohelm update apply`**：先检查 `--yes` 或“标准输入是终端并输入 `update`”，不满足在**任何网络请求之前**返回用法错误（退出码 2）；然后按 `update.Updater.Apply` 的固定顺序“验签清单 → 下载校验 → 安全门禁 → 停内核 → 替换 → 失败回滚”执行。停内核的步骤：先 `checkDataDir`，经 `kernel/client` 拨号——内核未运行（`ErrNotRunning`，含过期状态文件）视为没有可停的 daemon；内核在运行就发 `RequestShutdown`，**`update_to_version` 为目标版本、`artifact_sha256` 为制品摘要**，再 `WaitStopped` 等它退出；内核拒绝停机或没在时限内退出则中止，旧二进制保持不动。`--api=false` 的 daemon 没有状态文件，CLI 无法发现也无法停它：更新照常替换磁盘上的二进制，那个旧进程继续运行旧版本，直到用户手动重启（已知边界）。
- **审计**：CLI 不导入 `audit`、不持有数据库（R1）。内核在运行时由 daemon 写 `kernel.shutdown`（payload 含 `client`、`reason`、`update_to_version`、`artifact_sha256`），新版本启动后由 `runver` 写 `kernel.updated`（`from_version`、`to_version`，见 [本地存储](storage.md) 的“内核版本记录”）。
- **来源与信任**：更新源白名单（`Env.Sources`）与内置公钥（`Env.TrustKeys`）是 `kernel/cmd/duohelm` 经 `internal/updatecli/builtin` 按发布渠道装配的编译期常量（Issue #151 U1），绝不取自命令行 / 环境变量 / 清单；`dev` 构建与未注入渠道的构建为空，此时只有 `--offline-dir` + `--pubkey-file` 可用，`--manifest-url` 会被白名单拒绝且不发出请求。`--offline-dir` 里的制品文件名取清单 URL 路径的最后一段，只放行目录内的普通文件（不跟随符号链接），验证口径与网络下载一致。
- **退出码**：用法错误 2；验签失败、被降级、已过期、下载校验失败、替换失败等运行期错误 1；内核没有运行不是错误（没有东西可停，也不写审计）。apply 在停掉内核之后失败时，stderr 额外提示“更新失败，但更新前运行中的 daemon 已停止，请检查后重新启动它”。
- **测试**：`kernel/cli/update_test.go`（进程内 `httptest` TLS 签名镜像站 + 假内核 + archive 渠道的真实 `DetectChannel` 与安装器：发现更新、篡改清单 / 签名 / 包体被拒、降级 / 过期 / 低于最低版本 / dev、白名单外镜像不拨号、非终端无 `--yes`、交互确认、停机请求带版本与摘要且先于替换、内核拒绝停机时中止、冒烟失败回滚、离线目录成功与篡改、POSIX 真实二进制 `--version` 生效）。

## 网关命令（Issue #85 G3b-2）

- **`gateway list`**：只读，`--json` 输出 `ListGatewaysResponse`。`STATE` 取 `locked` / `offline` / `reconciling` / `online`，未设置或不认识的取值一律显示 `unknown`，绝不当作 `online`；服务端文本（名称、地址）经 `cell` 转义。
- **`gateway pair`**：`--name`、`--addr`、`--code` 必填（缺失或纯空白是用法错误，退出码 2，不发请求）；`--fingerprint` 可选，给出时也不得为空白，完整校验由内核与握手完成。位置参数一律是用法错误，且用法错误文本不回显取值（cobra 默认的 `unknown command "<值>"` 会把误写成位置参数的配对码原样打印，因此不用 `cobra.NoArgs`）。超时 60 秒（内核要拨号、握手、写库与写密钥库）。成功后 `--json` 输出 `PairGatewayResponse`（含 `warnings`）；人类模式输出新网关一行表，`warnings` 以 `警告: …` 写到 **stderr**（跨公网地址会得到“建议先用 WireGuard 或 Tailscale 等虚拟内网”的提示，提示文本由内核的 `gatewayclient` 生成，CLI 不另做地址判定）。配对码一经网关接受即作废，重复使用同一个码退出码 1。
- **配对码脱敏（第二道防线）**：内核已保证配对码不进审计、日志与错误信息；CLI 仍在输出前把它从错误文本、`warnings` 与 `--json` 的 `warnings` 里抹成 `[已隐藏]`（原文以及去掉 `-` 与空格后的规范写法，大小写不敏感）。错误经 `redactedError` 包装，文本是脱敏后的，`Unwrap` 保留原错误链，因此 `ExitCode` 仍把“无法连接内核”判为 3。配对码只来自命令行参数：它可能被同机其他用户的进程列表看到，请只在可信的单用户主机上使用并避免记入 shell 历史（本期没有从文件或标准输入读取配对码的选项）。
- **`gateway unpair <网关ID>`**：退出码 1 表示内核拒绝（例如 `NotFound`、密钥库不可用）；成功后 `--json` 输出空的 `UnpairGatewayResponse`。只删内核侧的记录，网关主机仍保留内核的客户端证书，须另在网关主机执行 `duohelm-gateway unpair`。
- **审计**：配对与解除配对在内核审计为 `gateway.pair` / `gateway.unpair`（`actor = user`），`list` 是只读。
- **端到端测试**：[`kernel/cmd/duohelm/e2e_gateway_test.go`](../../kernel/cmd/duohelm/e2e_gateway_test.go) 按当前源码构建真实的 `duohelm` 与 `duohelm-gateway`（网关用进程内模拟回声后端），各起一个进程、各用独立临时数据目录，只通过两个二进制的命令行驱动：CLI 配对 → `gateway list` 报 `online`、网关本机 `status` 报已配对且已解除失联保护 → `duohelm halt` 后网关 `state.halted` 为真（连接保持在线）→ 强杀网关后内核报 `offline`（Fail-Closed）→ 重启网关后内核自动重连回 `online`，并把急停状态重新同步给新实例 → `resume` 后网关 `halted` 回到假 → `gateway unpair`；最后断言两个进程的日志与审计都不含配对码。测试不带 `-short` 时才运行（构建与进程启动较慢，约 20 秒）。

## 自选名单命令

- **`watchlist list`**：调用 `ListWatchlist`；**`watchlist add|remove <代码>...`**：共用一个构造函数，都调用 `UpdateWatchlist`，整个请求全部成功或全部不生效。
- 命令行只检查给了参数、参数不是空白（否则用法错误，退出码 2，不连接内核）；代码格式由内核判断，内核拒绝时退出码 1。
- 默认输出先说明哪些真的变了（“已添加” / “已删除”）、哪些原本就在或不在名单里，再列出操作后的名单与“当前数量/上限”。`--json` 输出响应消息。
- 测试：`kernel/cli/watchlist_test.go`。

## 远程管理命令（Issue #86 R3b）

`duohelm remote` 是本机 `RemoteAdminService` 的客户端（契约见 [控制 API](control-api.md)），全部支持 `--data-dir` 与 `--json`；只有持有数据目录里状态文件 Token 的本机进程能用它们，远程 HTTPS 端口不提供这些接口。实现在 [`kernel/cli/remote.go`](../../kernel/cli/remote.go)，测试在 `kernel/cli/remote_test.go`（假 `RemoteAdminService`）与 `kernel/cmd/duohelm/remoteadmin_test.go`（真实 daemon + 真实 HTTPS）。

| 命令 | 行为 |
| --- | --- |
| `duohelm remote enable [--addr host:port] [--tls-cert 文件 --tls-key 文件] [--allowed-host 主机]...` | 启用并让监听器**立即生效**（无需重启 daemon）；已启用时再次执行即修改监听地址 / 证书。默认监听 `127.0.0.1:8443`；不给证书由内核生成自签 CA；给用户自有证书时两个参数必须同时给（按 flag 是否出现判断：显式传入空串 `--tls-cert ""` 是用法错误、退出码 2，不会回退为自签证书），**路径在 CLI 里转成绝对路径**（内核进程的工作目录不同）。非回环地址打印安全风险提示（stderr）。没有“允许明文 HTTP”的选项 |
| `duohelm remote disable` | 关闭并立即停止监听、断开全部活跃连接；设备记录保留 |
| `duohelm remote status [--ca]` | 配置与运行状态（启用 / 运行中 / 监听地址 / TLS 模式 / 设备数 / `last_error`）；`--ca` **只**把自签 CA 公钥证书 PEM 写到 stdout（没有时退出码 1 且 stdout 为空），便于重定向成文件在设备上信任；`--ca` 与 `--json` 互斥（用法错误，退出码 2） |
| `duohelm remote pair --role readonly\|ops\|admin --name <设备名> [--ttl 5m]` | 生成**一次性**配对链接（stdout：设备名、角色、到期时间与链接；风险提示在 stderr）；`--ttl` 须为整秒、1s–1h，默认 5 分钟 |
| `duohelm remote devices list [--all]` | 设备表格（`ID` / `NAME` / `ROLE` / `CREATED AT` / `LAST SEEN` / `REVOKED AT`），`--all` 含已吊销的；未知角色显示 `unknown` |
| `duohelm remote devices revoke <device-id>` | 立即吊销（Cookie 下一次请求即 401，Passkey 同事务失效）；重复吊销幂等，输出“此前已吊销” |
| `duohelm remote confirm-code [--ttl 2m]` | 生成本机一次性确认码，供没有 Passkey 的远程设备在高危操作的二次验证里填入；`--ttl` 整秒、1s–10m |

- **退出码**：0 成功；1 服务端拒绝或运行期错误（如远程未运行时 `pair`、端口被占用、设备不存在）；2 用法错误（缺 / 非法 `--role`、`--name` 空白、证书与私钥没成对、`--ttl` 非整秒 / 越界、缺少子命令、多余位置参数、`devices revoke` 缺 ID——全部在**发请求之前**拒绝）；3 无法连接内核或 Token 被拒。
- **凭证不泄露**：配对链接与确认码**只**出现在成功输出的 stdout（那正是命令要给出的东西）；错误信息只含服务端的固定说明，不含链接、确认码、会话 Token；`--json` 时不写 stderr、stdout 是单个 JSON 文档；服务端文本（设备名、`last_error`）输出前转义控制字符。
- **风险提示**：非回环监听、`admin` 角色、链接是一次性凭证等提示由内核给出，CLI 写 stderr（前缀“警告: ”），不混进 stdout；当前是**打印提示、不交互确认**（避免阻塞自动化脚本；用 `status` / `--json` 可读到 `non_loopback` 与 `warnings`）。
- **已知边界**：桌面外壳与 TUI 没有远程管理界面（远程管理界面只在网页端，见 [桌面外壳与主壳前端](desktop-shell.md)）；没有 `remote passkey` 管理命令（Passkey 在远程网页端“设备与安全”页注册，Issue #86 R3c）。

## 终端界面（M3.5a / M3.5b）

`duohelm tui [--data-dir <目录>]` 在备用屏幕里运行 Bubble Tea 程序，是内核的又一个客户端：与 CLI 走同一套控制 API，没有专属后门，客户端类型固定为 `tui`（内核把它写进操作审计的 `client` 字段）。关闭或崩溃的 TUI 不影响内核。

- **结构（纯函数式 Model）**：`Model` 的 `Update` / `View` 是值接收者的纯函数，所有 I/O 经注入的 `API` 接口（`Snapshot`、`PluginOp`、`Halt`、`Resume`、`Tasks`、`TaskRuns`、`Watch`、`Redial`；生产实现 `NewAPI(*client.Client, redial)`）与 `tea.Cmd` 完成，结果以消息回到 `Update`。测试直接构造消息驱动 `Update`、断言 `View` 的文本，**不依赖真实 TTY**；另有注入输入输出（`tea.WithInput` / `tea.WithOutput`）的程序循环用例经真实 `kernel/client` 对进程内假内核跑通“启动 → 急停 / 解除 → 事件刷新 → 内核重启后重连 → 看门狗超时重连”。
- **布局**：窗口宽度 ≥ 80 列时卡片墙多列（每 40 列一列，最多 4 列），更窄单列；自上而下是标题行（插件数或任务面板；急停时追加原因与发起方）、卡片墙或任务面板、提示行（确认提示、操作反馈或连接状态）、**常驻底部的状态栏**、快捷键栏（最后一行，随模式变化）。已知窗口高度时状态栏贴底；卡片或任务放不下时只显示包含选中项的那几行并给出“显示第 a-b 行 / 个，共 n 个”。每行都按显示宽度（CJK 占两列）截断，不会超出窗口宽度。
- **状态栏**：从左到右是急停状态、连接状态（`已连接` / `正在连接` / `正在重连`）、`内核 <版本>`、`刷新 <最近一次成功取快照的本机时间 HH:MM:SS>`（没有则 `-`）。**急停时排在最前的固定文字 `HALTED 已急停`，同时整条状态栏红底高亮——高亮不能替代文字**（无色终端、探针 P9 的 `tmux capture-pane` 断言都依赖这段文字）。未急停显示 `未急停`；**还没有得到第一份快照时显示 `急停状态未知`，不会冒充“未急停”**（断线重连期间保留最后一次已知状态，同时连接状态显示 `正在重连`）。
- **插件卡片**：名称、插件 ID、状态（`off` / `starting` / `active` / `paused` / `paused(auto)` / `failed` / `incompatible` / `unknown`，与 CLI 的 `STATE` 同一口径，同时用颜色区分）、是否已停用（`· 已停用`）、原因摘要（截断到卡片宽度；状态行与“显示第 a-b 行”提示同样截断，极窄终端里卡片也固定为 6 行高）。选中的卡片边框高亮，名称前加 `> `（不靠颜色也能看出）。
- **快捷键**：

  | 键 | 作用 |
  | --- | --- |
  | 方向键 / `h` `j` `k` `l` | 选择卡片（左右 ±1，上下 ±列数，到边界夹住；向下落到不满的最后一行时选中最后一张）；任务面板里 `↑` `↓` / `k` `j` 选择任务，左右键无作用 |
  | `s` / `x` / `p` | 对选中的插件启动（恢复）/ 停用（持久化“用户停用”）/ 暂停；任务面板打开时不生效（按键不会漏到插件操作） |
  | `H` | 立即急停，**不需要确认**（急停是安全动作，宁可误触也不能让人在紧急时多按一次键） |
  | `R` | 解除急停，**需要二次确认**（见下） |
  | `t` | 切换任务面板（任务列表 + 选中任务的最近运行记录） |
  | `q` / `Ctrl+C` | 退出（退出码 0） |

- **急停与解除（M3.5b）**：
  - `H` 在任何连接状态下都可用，不被进行中的插件操作挡住：已连接时直接调用 `Halt`；未连接（正在重连或首次连接失败）时先重新读取状态文件并拨号再调用（内核可能已重启，旧连接上的 Token 失效），仍失败就在提示行写明原因，且此时不再对旧连接取快照（它必然失败，只会冲掉失败提示并额外推高重连退避，重连沿用已有的退避计划）。`H` / `R` 都不填写 `reason`（传空串，内核不记原因）；固定为 `tui` 的是客户端类型（请求头 `DuoHelm-Client`，内核记入审计的 `client` 字段）。
  - `R` 只在“已连接、急停状态已知且为已急停、没有急停请求在途”时进入确认态，否则在提示行说明（“未连接，无法解除急停”“急停状态未知，无法解除急停”“当前未急停，无需解除”…），不发请求。确认态下提示行显示“确认解除急停？按 y 确认，按其他键取消”，**只有小写 `y` 才发出 `Resume`**；其他任何键（含 `q`）取消并提示“已取消，未解除急停”；`Ctrl+C` 仍然退出。等待确认期间状态变了（连接断开、事件或快照报告已解除）确认即作废，按 `y` 时再核对一次，不盲发。
  - **契约核对**：`Halt` 成功后内核返回的状态必须是已急停、`Resume` 成功后必须是未急停（同 CLI）；否则提示“请求已返回，但内核报告的急停状态与操作不符，请以状态栏为准并核对 duohelm status”。
  - **结果顺序**：每次急停 / 解除请求带递增序号，只有最近一次请求的结果更新提示与状态；任何一次返回都让在途快照作废并立即重取，最终以快照为准。`HaltChanged` 事件带完整急停状态，直接局部更新状态栏（不等快照），并同样令在途快照作废、重取一次核对。
- **任务面板（M3.5b）**：`t` 打开后上半部分是任务表（ID、HANDLER、启用、下次运行、触发；`ListTasks`），下半部分是选中任务的最近 10 条运行记录（RUN ID、STATUS、计划、开始、结束、原因；`ListTaskRuns`）。打开时、连接恢复后、收到任务运行事件（`TaskRun`）与 `EventsDropped` 时重新取任务表，任务表回来后再按选中任务取运行记录；关闭时不发请求。选择按任务 ID 在刷新后保持，选中的任务消失时夹回范围内。每次查询带序号，只接受最近一次的结果，选中项变化后迟到的旧运行记录被丢弃。读取失败时保留旧数据并标出“读取任务失败，显示的是旧数据”；断线时仍可浏览已取到的数据，移动选择只提示“未连接，无法读取运行记录”，连接恢复后自动重取。高度不足时任务表与运行记录平分剩余行，运行记录放不下时只显示前几条。
- **插件操作**：只对选中的插件、一次一个；上一个操作未完成、当前不是“已连接”、没有插件时只在提示行说明，**不发请求**。调用超时 60 秒（同 CLI 的 `plugin start|stop|pause`：停用要等插件有序退出）。成功后卡片直接更新为操作返回的快照；失败在提示行显示 `<动作> <插件> 失败: <内核原因>`，数据不变。提示行是一次性反馈，不会永久占住：刷新失败时（没有操作在进行）旧的操作反馈让位给连接状态；从未连接恢复为“已连接”时，此前遗留的错误提示（如“未连接，无法启动插件”）一并清除。操作完成会令此前已发出的刷新作废（它们可能比操作结果旧）并立即重新取一次快照，所以界面不会短暂回退到旧状态。
- **数据刷新（M3.5b：事件驱动，不再轮询）**：启动时取一次快照（`GetStatus` + `ListPlugins`，两次调用，不是原子快照；超时 10 秒），**取到快照之后才订阅** `WatchEvents`（`kernel/client` 的 `Watch`，带 90 秒空闲看门狗），此后由事件驱动：
  - `PluginStateChanged` → 重新取快照；`HaltChanged` → 直接更新急停状态并重取快照；`TaskRun` → 任务面板打开时重取任务数据；`EventsDropped`（本流消费过慢被丢弃了事件）→ 提示“事件流丢弃了 N 条事件，已重新取快照”并重取快照与任务数据；`Heartbeat` 与未知类型只用于喂看门狗，按契约忽略。
  - 重取快照时已有一次在进行则只记下“回来后再取一次”（合并突发事件），不并发发请求。服务端没有“从某序号续传”，所以快照加订阅是唯一的恢复策略；订阅在取到快照之后建立，两者之间发生的变化可能漏掉，这个窗口由下一次事件或重连时的快照补上。
  - 选择按**插件名**在刷新后保持，不因列表增减而跳到别的插件；选中的插件消失时夹回范围内。
- **断线重连（M3.5b）**：事件流结束（内核关闭了流、连接中断）或看门狗报 `ErrStreamIdle`（90 秒没有任何消息，含心跳），或快照失败，界面立即进入 `正在重连`：状态栏与提示行写明原因（“事件流 90 秒没有收到任何消息（看门狗超时）”“内核关闭了事件流（可能已停机）”“事件流中断: …”或快照错误）与“N 秒后重试”，**继续显示旧数据**，界面保持可用（可以浏览、切换任务面板、退出）；需要连接的操作在提示行写“未连接 …”，不发请求（`H` 例外，见上）。
  - **退避**：1s、2s、4s … 上限 30s 的指数退避；到点后**重新读取状态文件并拨号（`Redial`，内核重启后地址与 Token 都会变）→ 先取快照 → 再订阅事件流**，快照成功才算重连成功，退避在事件流送来第一条消息（含心跳）后才归零，所以“连上又立刻被断开”的循环不会把退避重置成 1 秒。重连失败（含重新拨号失败，如状态文件缺失）继续退避，并显示最近一次失败原因。
  - **连接代数**：每次进入重连令连接代数加一，旧代的事件、流结束通知、快照结果与定时全部忽略；同时取消旧事件流，避免重连后两个流并存。
- **服务端文本转义**：插件名、插件 ID、原因、任务 ID / handler / 触发摘要 / 运行原因、内核版本、急停原因与发起方、RPC 错误信息显示前都经 `clean` 转义不可打印字符（与 `kernel/cli` 的 `cell` 同一口径，各留一份是因为 `kernel/tui` 不能依赖带 cobra 的 `cli` 包），一条文本永远只占一行，也不能让插件控制用户的终端。
- **时间**：`kernel/tui` 不直接读系统时间，“最近刷新时间”经注入的 `client.Clock`（`Config.Clock`，默认 `client.SystemClock`），退避定时经注入的 `Config.After`（生产实现是 `tea.Tick`，测试里直接投递消息）；`guard_test.go` 按导入本地名机械检查。看门狗用的是 `client.Clock`，端到端测试用假时钟推进 90 秒复现超时。
- **退出与终端**：`Run` 使用备用屏幕，退出后恢复原来的终端内容；收到停止信号（ctx 取消）时程序结束并返回 nil。在途的快照、插件操作、急停与任务查询 RPC 以及事件流都挂在 `run` 自己派生的 ctx 上，无论因 q / Ctrl+C、停止信号还是出错退出，返回前都会取消它们，不会撑到超时；事件流的 goroutine 由跟踪器登记，退出时先取消再等待全部结束、最后才关闭连接，不遗留后台 goroutine。标准输入输出不是终端时 Bubble Tea 报错，按运行期错误退出码 1。

## 主运行时路径

`duohelm status` 与 M3.4b、`halt` / `resume` 的各命令共用同一条路径（`events` 经 `globals.dial` 直接拨号，不设整体超时，见“急停、解除与事件命令”）：`Execute` → cobra 解析（`PersistentPreRun` 标记“已进入运行函数”，此前的错误一律映射为用法错误）→ `globals.withClient`（`client.Dial` 读状态文件、不发网络请求，再以 `context.WithTimeout` 限时调用，结束后关闭连接）→ 对应 RPC（`GetStatus`、`ListPlugins` 等）→ 人类输出或 `writeJSON`。任何一步的连接类错误都经 `kernel/client` 的拦截器分类，`ExitCode` 据此得到 3。

事件流 `Client.Watch`：立即返回 `EventStream`，在后台打开 `WatchEvents`（服务端到第一条消息才写响应头，最迟约 30 秒，所以 `WatchEvents` 调用本身可能阻塞，不能放在调用方的 goroutine 里），看门狗从调用 `Watch` 起计时。看门狗只在“最近一次消息 + 90 秒”到点时复核：期间有新消息就按新到期时刻重新计时，否则标记空闲并取消流，`Err()` 返回 `ErrStreamIdle`。`Receive` 同步更新“最近一次消息”时刻，所以假时钟下“收到消息”与“推进时钟”的先后是确定的。 `EventStream` 不是并发安全的：`Receive` / `Event` / `Err` / `Close` 都不得与 `Receive` 并发调用；要中断阻塞中的 `Receive` 请取消传给 `Watch` 的 ctx，待它返回 false 再 `Close`。

## 重要约束

- **Token 不外泄**：Token 只出现在状态文件与请求头里。`client.Client`、拦截器与 `apistate.State` 的所有格式化路径都屏蔽它；错误信息只含状态文件路径与固定说明；cli 测试对每个场景的 stdout / stderr / 错误信息断言不含 Token。
- **Fail-Closed**：状态文件缺失、非法、权限过宽都不尝试连接；其他读取失败（权限、I/O）原样报错，不冒充“未运行”。
- **一元超时在调用方**：`http.Client.Timeout` 固定为 0（否则服务端流被整体切断），一元调用用 `context.WithTimeout`。
- **传输配置**：对 `netguard.NewTransport()` 的返回值直接设置 `Protocols`，代码里不写出 `net/http` 的传输类型名（netguard 守卫禁止）。Go 在 HTTP/1.1 与明文 HTTP/2 同时启用时对 `http://` 使用 HTTP/1.1，只启用明文 HTTP/2 时才是 prior knowledge 的 h2c；测试覆盖 HTTP/1.1 与纯 h2c 两种组合下的一元与流。
- **时间可注入**：`kernel/client` 与 `kernel/cli` 不在逻辑里直接调用 `time.Now` / `time.After` 等，经 `client.Clock`；`kernel/client/guard_test.go` 与 `kernel/cli/guard_test.go` 按导入本地名机械检查。

## 失败与兼容行为

- 位置参数 / `--limit` 解析错误、未知子命令：用法错误（退出码 2），不发请求，stdout 为空。
- `plugin start|stop|pause` 对不存在的插件（`NotFound`）、状态不允许（`FailedPrecondition`）以及 `task runs` 对不存在的任务，错误信息为“<动作> <名称>: <内核原因>”，退出码 1。

- 未知的 `api.json` 版本、多余或缺失字段、非回环地址：`ErrStateInvalid`（退出码 3）。
- 内核崩溃后残留的 `api.json`：`Dial` 成功，第一次调用连接被拒绝，分类为 `ErrNotRunning` 并提示残留（Windows 的 `WSAECONNREFUSED` 与 POSIX 的 `ECONNREFUSED` 都识别）。
- 状态文件里的 Token 与运行中的内核不一致（例如内核重启换了 Token）：`ErrUnauthenticated`。
- 其他 RPC 错误码（`NotFound`、`Internal` 等）原样返回，退出码 1；调用方取消不被分类。

## 已知限制

- `kernel/client` 不自动重连，也不做 `api_version` 协商。
- `status` 的“自”时间戳、M3.4b 各表格的时间列与 `events` 的时间都按本机时区显示。
- `events` 不自动重连，断开后需用户重新运行；它也不补发断线期间错过的事件（`EventsDropped` 之后同理，需重新查询快照）。
- TUI（M3.5b）的事件流没有“从某序号续传”：重连靠“快照 + 重新订阅”，取到快照与订阅建立之间发生的变化可能漏掉，直到下一个事件或下一次重连才补上；断线期间界面显示的是旧数据，旧数据里的急停状态可能已过时（状态栏同时显示“正在重连”）。内核挂起而连接不断时，最长要等 90 秒（看门狗，服务端每 30 秒发一次心跳）才会进入“正在重连”。卡片按显示宽度截断，但终端对少数 Unicode 字符宽度的判定不一致时边框可能错位。
- TUI 的颜色仅是辅助：无色终端（如 `TERM=dumb`）下状态靠文字、选中靠 `> ` 标记；无桌面 Linux 的 SSH + tmux 下的实际渲染（含 `TERM=xterm-256color`、`vt100`、`dumb`）由探针 P9（[probes/p9-cli-tui](../../probes/p9-cli-tui/README.md)，手动工作流 `probe-p9.yml`）验证，2026-12-13 的实测在三种 `TERM` 下全部通过（结果与数值见该探针 README 的“实测结论”，结论已经 Maintainer 确认）；Windows 与 macOS 终端下的渲染目前没有探针覆盖。
- `update apply` 在内核停止之后、新版本启动之前没有任何守护：它不负责重启 daemon，需要用户手动运行 `duohelm daemon`（服务端版 deb 随附的 systemd --user 单元用 `Restart=on-failure`，有序停机的退出码为 0 不会被拉回来，用 `systemctl --user restart duohelm` 启动；deb 渠道与 Windows 桌面绿色版（Issue #160）本身只提示、不替换，Issue #87 P8.3a-2）；macOS `.app` 与 NSIS 安装包的真实替换不在 CI 里覆盖（探针 P8.4a）。
- `resume` 的终端检测只看标准输入：标准输入是终端而 stdout 被重定向时仍会提示并等待输入（提示写在 stderr）。
- 表格按字符个数而不是显示宽度对齐，含中文的列在终端里可能略有错位（文本列都放在最后一列以减小影响）；人类输出不保证稳定，脚本请用 `--json`。
- Windows 上读取状态文件时校验其 NTFS DACL 仅本人（含 `SYSTEM`、`Administrators`）可访问，过宽即按“状态文件无效”处理且不连接（见 [控制 API](control-api.md) 的 `Read` 与已知限制）；不会自动修改权限，错误信息带 `icacls` 修复指引。

## 验证命令

```sh
go test ./kernel/client/ ./kernel/cli/ ./kernel/tui/ ./kernel/apistate/ ./kernel/cmd/duohelm/
go list -deps ./kernel/client ./kernel/cli ./kernel/tui | grep kernel/internal   # 期望无输出
```

探针 P9（独立模块，不在上面的命令范围内；运行方法见其 README）：

```sh
cd probes/p9-cli-tui && go test ./...                                  # 离线单元测试（假内核、假窗格）
cd probes/p9-cli-tui && P9_DUOHELM_BIN=<duohelm 路径> go test ./...     # 另跑真实二进制的 CLI 全流程
```
