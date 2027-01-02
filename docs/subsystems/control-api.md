# 控制 API（Control API）

本参考文档描述内核对本机客户端开放的控制面：状态文件 `kernel/apistate`（M3.2a）、Connect 服务端 `kernel/internal/api`（M3.2a 骨架、M3.2b 只读查询、M3.2c 写操作、M3.2d 事件流）与 `duohelm daemon` 里的装配（`kernel/cmd/duohelm`，M3.3）。契约本身（`duohelm.kernel.v1.KernelService` 的方法与消息）定义在 [`proto/duohelm/kernel/v1/kernel.proto`](../../proto/duohelm/kernel/v1/kernel.proto)，Go 生成物在 [`gen/go/duohelm/kernel/v1/`](../../gen/go/duohelm/kernel/v1)。

> **目前实现到 daemon 装配（M3.3）**：服务端已实现契约里的全部 RPC：`GetStatus`、六个只读查询 RPC（`ListPlugins`、`ListTasks`、`ListTaskRuns`、`ListAudit`、`VerifyAudit`、`GetHalt`）、六个写 RPC（`StartPlugin` / `StopPlugin` / `PausePlugin`、`Halt` / `Resume`、Issue #87 P8.0 的本机专用有序停机 `Shutdown`）、三个跨机网关 RPC（`ListGateways`、`PairGateway`、`UnpairGateway`，Issue #85 G3b-1）、两个自选名单 RPC（`ListWatchlist`、`UpdateWatchlist`）与服务端流 `WatchEvents`。`duohelm daemon` 已装配它：默认启动时在 `127.0.0.1` 随机端口启动控制 API 并写状态文件（`--api=false` 关闭），适配器把 `supervisor`、`scheduler`、`audit`、`halt`、`config`、`eventbus` 接到 `api` 的数据来源、执行方与事件源接口上，全局急停控制器同时作为调度器的 `Gate`；详见下文“daemon 中的装配（M3.3）”。跨机网关（G3b-1）另装配 `gatewayclient.Manager`，详见下文“跨机网关（Issue #85 G3b-1）”。客户端侧见 [CLI 与 TUI](cli-tui.md)：`kernel/client` 读取状态文件并拨号（M3.4a），`duohelm status` 已是第一个真实客户端，M3.4b 起 `plugin` / `task` / `audit` 子命令覆盖全部只读查询与插件写操作，M3.4c 起 `halt` / `resume` / `events` 覆盖急停、解除与事件流；M3.5a 起 `duohelm tui`（`kernel/tui`）提供状态栏与插件卡片墙，M3.5b 起 TUI 另有急停 / 解除、任务面板、`WatchEvents` 事件驱动刷新与断线重连。

## 职责与边界

- **负责**：
  - 状态文件 `<数据目录>/api.json` 的格式、原子写、Fail-Closed 读取与按 Token 校验的删除（`kernel/apistate`）；同一套实现经 `WriteFile` / `ReadFile` / `RemoveFile` 接受调用方指定的文件名（须以 `.json` 结尾且有文件名主体、不含路径分隔符、冒号与 NUL；冒号在三平台一律拒绝，以免 Unix 上放过 `C:x.json`、Windows 上放过 NTFS 备用数据流；不合法则不写、不读、不删，读取返回 `ErrInvalid`；权限过宽的报错带实际文件名），语义与默认的 `api.json` 完全一致，供网关本机管理服务的 `gateway-api.json` 复用（Issue #85 G2c）；
  - 在回环地址上提供 HTTP/1.1 + h2c 的 Connect / gRPC / gRPC-Web 服务；
  - 会话 Token 的生成与鉴权、`Host` / `Origin` 校验、`DuoHelm-Client` 客户端类型解析（`kernel/internal/api`）；
  - 流级 context 与有序停机；
  - `GetStatus` 与六个只读查询 RPC 的参数校验、排序、枚举映射与错误映射（M3.2b）；
  - 五个写 RPC（M3.2c；Issue #87 P8.0 另增本机专用的 `Shutdown`，见“有序停机”一节）：插件启停暂停的错误映射、停用列表 `plugins.disabled` 的串行化读改写与持久化失败提示、`StopPlugin` 幂等、插件操作审计；`Halt` / `Resume` 的参数校验与转发；
  - 事件流 `WatchEvents`（M3.2d）：订阅前缀的严格校验与流内过滤、总线事件到契约事件的映射、流内 `seq`、丢弃通知与心跳；
  - 跨机网关三个 RPC 与 `gateway.state` 事件映射（Issue #85 G3b-1）：错误映射、配对码脱敏、与客户端取消脱钩的操作 context；
  - 自选名单两个 RPC：错误映射与 `watchlist.update` 审计（见“自选名单”一节）；
  - 本机 `RemoteAdminService`（Issue #86 R3b）：独立于 `KernelService` 的远程管理本机管理面，只挂在回环控制 API 的 guard 之后，远程 HTTPS 端口不挂载（见下文“本机 RemoteAdminService（Issue #86 R3b）”）。
- **不负责**：
  - 与内核各子系统的接线：`api` 只依赖本包里定义的小接口，由 daemon（`kernel/cmd/duohelm/controlapi.go`，M3.3）的适配器把 `supervisor`、`scheduler`、`audit`、`config`、`halt`、`eventbus` 接上；
  - 事件的持久化与断线续传（事件总线本身不持久化，见下文“事件流”）；
  - 客户端：CLI / TUI / 桌面外壳 / 网页都只是客户端，统一走同一套 API，没有任何客户端专属的后门接口；
  - TLS、多用户 / 多凭据、远程访问（后者由 [远程网页管理](remote-web.md) 另行落地，不经本回环 API）。
- **依赖方向**：`kernel/internal/api` **不导入任何其他 `kernel/internal` 包**，由 `archtest` 规则 **R16** 机械锁定（必须保持单包：子包依赖 `api` 本身也会被判为违规）；它可以依赖 `kernel/apistate`、生成的契约 `gen/go`、`connectrpc.com/connect` 与标准库。`kernel/apistate` 只依赖标准库，以及仅 Windows 才编译的根 `internal/winacl`（DACL 校验，R3 允许；它不是 `kernel/internal`）与其依赖 `golang.org/x/sys/windows`，因为 CLI / TUI 要读它，受 R1（`kernel/cli`、`kernel/tui`、`kernel/client`、`kernel/apistate` 不得依赖 `kernel/internal`；M3.7 把后两者加入来源）约束。除 `kernel/cmd/duohelm` 与包自身外，任何包（含测试文件）不得导入 `kernel/internal/api` 与 `kernel/internal/halt`，由 R17 锁定；`api` 反向依赖 `halt` 由 R16 抓。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 状态文件契约（格式、Fail-Closed 读取、Token 脱敏、已知限制） | [`kernel/apistate/doc.go`](../../kernel/apistate/doc.go) 的包注释 |
| `State`、`Write`、`Read`、`Remove`、`Validate`、严格解析，以及指定文件名的 `WriteFile` / `ReadFile` / `RemoveFile` / `ValidateFileName`（网关的 `gateway-api.json` 复用，Issue #85 G2c） | [`kernel/apistate/apistate.go`](../../kernel/apistate/apistate.go) |
| POSIX 权限检查（`0600`）与 Windows 的 NTFS DACL 设置 / 校验（`winacl.CheckPrivateHandle`） | [`perm_unix.go`](../../kernel/apistate/perm_unix.go)、[`perm_windows.go`](../../kernel/apistate/perm_windows.go) |
| 服务端契约（范围、依赖方向、安全模型、停机顺序、已知限制） | [`kernel/internal/api/doc.go`](../../kernel/internal/api/doc.go) 的包注释 |
| `Serve`、`Options`、`Server`、`Shutdown`、`StreamContext`、Token 生成、监听地址校验 | [`kernel/internal/api/server.go`](../../kernel/internal/api/server.go) |
| Host / Origin / Bearer 校验中间件与客户端类型解析 | [`kernel/internal/api/middleware.go`](../../kernel/internal/api/middleware.go) |
| 无鉴权服务 handler `NewServiceHandler` / `HandlerOptions`（Issue #86 R0，`Serve` 复用同一份服务实现） | [`kernel/internal/api/handler.go`](../../kernel/internal/api/handler.go) |
| 审计元数据与客户端标注 `WithAuditMeta` / `AuditMetaFrom` / `WithClient`、合并规则 `mergeAuditMeta`（Issue #86 R0） | [`kernel/internal/api/auditmeta.go`](../../kernel/internal/api/auditmeta.go) |
| 急停审计的附加字段 `halt.WithAuditExtra`（由 `haltAdapter` 把 `api.AuditMetaFrom` 转交，Issue #86 R0） | [`kernel/internal/halt/auditextra.go`](../../kernel/internal/halt/auditextra.go)、[`kernel/cmd/duohelm/controlapi.go`](../../kernel/cmd/duohelm/controlapi.go) |
| 无鉴权 handler 与审计元数据的测试 | [`kernel/internal/api/service_test.go`](../../kernel/internal/api/service_test.go)、[`kernel/internal/halt/auditextra_test.go`](../../kernel/internal/halt/auditextra_test.go)、[`kernel/cmd/duohelm/controlapi_test.go`](../../kernel/cmd/duohelm/controlapi_test.go) |
| `GetStatus` 与 `kernelHandler`（各 RPC 实现分布在 `handler.go`、`query.go`、`write.go`、`events.go`） | [`kernel/internal/api/handler.go`](../../kernel/internal/api/handler.go) |
| 事件流 `WatchEvents`、事件源接口 `EventSource` / `EventSubscription`、值类型 `SourceEvent` / `PluginStateEvent` / `TaskRunEvent`、前缀校验 `validTopicPrefix` 与过滤 `topicMatches`、`EventBufferSize` / `HeartbeatInterval`、Topic 常量 | [`kernel/internal/api/events.go`](../../kernel/internal/api/events.go) |
| 写 RPC（`StartPlugin`、`StopPlugin`、`PausePlugin`、`Halt`、`Resume`）、执行方接口 `PluginController` / `DisabledStore` / `AuditWriter` / `HaltController`、`ErrAlreadyRunning` / `ErrNotRunning` / `ErrNotStarted`、`MaxHaltReasonBytes`、`ActorUser` | [`kernel/internal/api/write.go`](../../kernel/internal/api/write.go) |
| 只读查询 RPC（`ListPlugins`、`ListTasks`、`ListTaskRuns`、`ListAudit`、`VerifyAudit`、`GetHalt`）、数据来源的值类型、`ErrNotFound` / `ErrInvalidArgument`、条数上限与默认值常量 | [`kernel/internal/api/query.go`](../../kernel/internal/api/query.go) |
| 数据来源接口 `HaltReader`、`PluginReader`、`TaskReader`、`AuditReader`、`Options` 与串行化写操作的 `Server.pluginMu` | [`kernel/internal/api/server.go`](../../kernel/internal/api/server.go) |
| 审计分页读取 `Log.List`（`ErrInvalidQuery`、`ErrCorruptRow`） | [`kernel/internal/audit/list.go`](../../kernel/internal/audit/list.go) |
| 运行记录倒序读取 `Store.ListRunsDesc` | [`kernel/internal/scheduler/store.go`](../../kernel/internal/scheduler/store.go) |
| 可注入时钟与定时器（`Clock.Now` / `Clock.NewTimer`，心跳用） | [`kernel/internal/api/clock.go`](../../kernel/internal/api/clock.go) |
| 守卫（非测试代码不得直接读系统时间、不得导入其他 `kernel/internal` 包） | [`kernel/internal/api/guard_test.go`](../../kernel/internal/api/guard_test.go) |
| daemon 装配（启动 / 停机顺序、`--api`、`ready` 测试钩子）与适配器（`pluginAdapter`、`disabledList`、`taskAdapter`、`auditAdapter`、`haltAdapter`、`eventAdapter`） | [`kernel/cmd/duohelm/daemon.go`](../../kernel/cmd/duohelm/daemon.go)、[`kernel/cmd/duohelm/controlapi.go`](../../kernel/cmd/duohelm/controlapi.go)；远程网页管理的装配与热生效控制器见 [`remotectl.go`](../../kernel/cmd/duohelm/remotectl.go) |
| daemon 端到端测试（状态文件与鉴权、停用持久化与重启、急停拦截、事件流、审计与 Token 脱敏、非法 `plugins.disabled`、停机） | [`kernel/cmd/duohelm/daemon_api_test.go`](../../kernel/cmd/duohelm/daemon_api_test.go)、[`controlapi_test.go`](../../kernel/cmd/duohelm/controlapi_test.go) |
| 有序停机 RPC `Shutdown`（Issue #87 P8.0）：`ShutdownController` 接口、参数校验、`kernel.shutdown` 审计、受理标记；`Options.Shutdown` 只供 `Serve` 注入 | [`kernel/internal/api/shutdown.go`](../../kernel/internal/api/shutdown.go)、[`shutdown_test.go`](../../kernel/internal/api/shutdown_test.go) |
| 跨机网关 RPC（`ListGateways`、`PairGateway`、`UnpairGateway`）、`GatewayController` 接口、`GatewayInfo` / `GatewayState` / `PairingCode` 与网关错误哨兵、`gateway.state` 的值类型 `GatewayStateEvent`（`events.go`） | [`kernel/internal/api/gateway.go`](../../kernel/internal/api/gateway.go)、[`events.go`](../../kernel/internal/api/events.go) |
| 本机 `RemoteAdminService`（Issue #86 R3b）：`RemoteAdminController` 接口与值类型、`RemoteCredential`、参数校验与错误映射、`Options.RemoteAdmin` 挂载；契约 `remote_admin.proto` | [`kernel/internal/api/remoteadmin.go`](../../kernel/internal/api/remoteadmin.go)、[`server.go`](../../kernel/internal/api/server.go)、[`proto/duohelm/kernel/v1/remote_admin.proto`](../../proto/duohelm/kernel/v1/remote_admin.proto)；daemon 适配器 [`kernel/cmd/duohelm/remoteadmin.go`](../../kernel/cmd/duohelm/remoteadmin.go)；测试 `kernel/internal/api/remoteadmin_test.go` 与 `kernel/cmd/duohelm/remoteadmin_test.go` |
| 自选名单 RPC、`WatchlistController` 接口、错误映射与审计 | [`kernel/internal/api/watchlist.go`](../../kernel/internal/api/watchlist.go) |
| 自选名单适配器 `watchlistAdapter` | [`kernel/cmd/duohelm/watchlist.go`](../../kernel/cmd/duohelm/watchlist.go) |
| 网关适配器 `gatewayAdapter`、急停转发 `haltForwarder`、daemon 装配 | [`kernel/cmd/duohelm/gateway.go`](../../kernel/cmd/duohelm/gateway.go)、[`daemon.go`](../../kernel/cmd/duohelm/daemon.go) |
| 网关 RPC 与装配的测试 | [`kernel/internal/api/gateway_test.go`](../../kernel/internal/api/gateway_test.go)、[`kernel/cmd/duohelm/gateway_test.go`](../../kernel/cmd/duohelm/gateway_test.go)、[`kernel/client/gateway_test.go`](../../kernel/client/gateway_test.go) |
| 依赖方向规则 R1（含 `kernel/apistate`、`kernel/client`）、R16、R17、R18（`halt`）、R19（cobra）、R20（`charmbracelet`） | [`kernel/archtest/rules_test.go`](../../kernel/archtest/rules_test.go) 的 `importRules` |

## 状态文件 `api.json`

路径固定为 `<数据目录>/api.json`（`apistate.FileName`），内容是一个字段固定、全部必填的 JSON 对象：

```json
{"version":1,"addr":"127.0.0.1:43210","token":"<base64url 无填充，32 字节随机数>","pid":4242,"started_at_ns":1700000000000000000}
```

| 字段 | 约束 |
| --- | --- |
| `version` | 当前只认识 `1` |
| `addr` | IP 字面量回环地址（`127.0.0.1` 或 `::1` 一类）加端口 1–65535；规范写法，不接受主机名、zone、IPv4 映射地址 |
| `token` | 恰好 32 字节随机数的 Base64URL（无填充）编码，每次内核启动轮换 |
| `pid` | 内核进程 ID，必须为正，仅供诊断 |
| `started_at_ns` | 内核启动时刻（Unix 纳秒），必须为正 |

- **`Write`**：先校验 `State`（与 `Read` 同一套），再在同目录用 `os.CreateTemp` 创建临时文件（POSIX `0600`；Windows 上在写入 Token 之前先给这个新文件设置受保护的仅本人 + `SYSTEM` DACL，再用同一个句柄经 `winacl.CheckPrivateHandle` 复核，复核失败即返回错误、Token 不落盘，所以数据目录被放宽时文件也不会继承过宽的 ACE），写入、`fsync`、关闭后原子重命名为 `api.json`（文件保留这份 DACL），最后尽力 `fsync` 目录；任一步失败都会删除临时文件，原有 `api.json` 保持不变。读者因此不会读到半截文件。Windows 上目标正被别的进程读取时（例如内核崩溃后残留的 `api.json` 正被桌面外壳轮询），重命名会遇到共享冲突，`Write` 以 10ms 间隔重试、最多 5 秒，仍失败才返回错误。
- **`Read`（Fail-Closed）**：
  - 文件不存在 → `ErrNotRunning`，这是**唯一**表示“内核未运行”的结果；
  - `api.json` 不是普通文件（目录、符号链接，含悬空链接；先 `Lstat` 拒绝链接，再对已打开的句柄复查是普通文件与权限，不比较两次检查是否同一文件——`Write` 的原子重命名随时可能合法地替换它）、超过 4096 字节、POSIX 上权限比 `0600` 宽（任何组 / 其他用户权限位）、Windows 上已打开句柄的实际生效 DACL 允许了当前用户、`SYSTEM`、`Administrators` 之外的主体（如 `Users`、`Everyone`）或所有者不是当前用户 / `Administrators`（经 `winacl.CheckPrivateHandle` 校验同一个已打开的句柄，不按路径重查，无 TOCTOU；错误同时满足 `errors.Is(err, ErrInvalid)` 与 `errors.Is(err, winacl.ErrInsecure)`，含真实路径与可复制的 `icacls` 修复指引，不自动修改权限；读不到安全描述符、遇到无法解析的 ACE 同样拒绝）、JSON 不是单个对象、字段缺失 / 多余 / 重复 / 键名大小写不符、类型不符、`version` 不认识、`addr` 不是规范的回环地址、`token` 不是 32 字节 Base64URL、`pid` 或 `started_at_ns` 非正 → `ErrInvalid`；
  - 其他读取失败（权限不足等）返回带原因的普通错误；
  - **除“成功”外的任何结果，调用方都不得尝试连接**。解析器是自写的严格实现（逐键读取），不使用 `json.Unmarshal` 到结构体：后者键名大小写不敏感、重复键取末值、缺失字段取零值，与“字段固定、全部必填”不符。
- **`Remove(dataDir, expect)`**：只有文件内容仍是自己写入的那一份（`token` 经 `crypto/subtle` 常量时间比较）才删除。文件不存在、或内容已是别的实例写的（token 不同）都返回 `nil` 且不删除，避免误删新实例的文件；文件存在但无法解析时返回错误且不删除（无法确认归属）。它不做权限检查，权限被改宽的文件仍能被写入者清理。“读 → 比较 → 删除”不是原子的，依赖 `store` 的数据目录单实例锁保证同一时刻只有一个写入者。
- **Token 脱敏**：`State` 的 `String()`、`GoString()`、`Format`（全部 `fmt` 动词）、`LogValue()`（slog）与 `MarshalJSON()` 都输出 `[REDACTED]` 代替 Token；`Redacted()` 返回屏蔽后的副本。文件格式由内部的线格式结构定义，所以直接 `json.Marshal(State)` 得到的是屏蔽形式、不是文件内容。

## 服务端主运行时路径

1. **`api.Serve(Options)`**：
   1. 校验选项：`DataDir`、`Halt`、`Plugins`、`Tasks`、`Audit`、`PluginCtl`、`Disabled`、`Recorder`、`HaltCtl`、`Events` 必填；`ListenAddr` 默认 `127.0.0.1:0`，**只接受 IP 字面量 `127.0.0.1` 或 `::1` 加端口**，主机名（含 `localhost`）、通配地址、其他回环地址（如 `127.0.0.2`）、带 zone 的地址一律拒绝；
   2. 生成 32 字节 `crypto/rand` Token（Base64URL 无填充）；
   3. `net.Listen`，并再核对一次实际地址是回环；
   4. 构造 `http.Server`：`ReadHeaderTimeout` 10 秒、`MaxHeaderBytes` 32 KiB，**不设置** `ReadTimeout` / `WriteTimeout`（会截断服务端流），`Protocols` 同时启用 HTTP/1.1 与未加密 HTTP/2（h2c，不新增依赖）；请求消息上限 1 MiB（`connect.WithReadMaxBytes`）；
   5. `apistate.Write` 写状态文件（任何一步失败都关闭监听、不留下状态文件），然后开始服务。
2. **每个请求**依次经过最外层 HTTP 中间件（对所有路径与方法生效，含流与未知路径）：
   1. **Host**：`Host`（HTTP/2 下为 `:authority`，不区分大小写）只能是 `127.0.0.1:<端口>`、`localhost:<端口>`、`[::1]:<端口>`（`<端口>` 为实际监听端口），否则 **HTTP 403**（防 DNS 重绑定）；
   2. **Origin**：请求带 `Origin` 头（即使值为空）一律 **HTTP 403**。CLI / TUI 不发送 `Origin`，浏览器跨源请求一定带它；桌面外壳由其 Go 侧同源代理（`desktop/internal/proxy`）转发并去掉它（同时去掉 `Referer`、`Cookie`、客户端自带的 `Authorization` 与 `Sec-Fetch-*`，改写 `Host`，注入 Token 与 `DuoHelm-Client: desktop`）；
   3. **鉴权**：必须恰好一个 `Authorization: Bearer <token>`（方案不区分大小写，Token 经 `crypto/subtle.ConstantTimeCompare` 比较）；缺失或错误返回 `CodeUnauthenticated`，经 `connect.ErrorWriter` 按请求的线协议（Connect、gRPC、gRPC-Web）编码，错误信息固定、不回显收到的值。鉴权发生在读取请求体与协议解析**之前**，所以未知方法与未实现的方法在鉴权前同样表现为 `Unauthenticated`；
   4. **客户端类型**：`DuoHelm-Client` 头只接受 `cli`、`tui`、`desktop`、`web`（精确匹配），缺失或其他值记为 `unknown`，**不拒绝请求**，通过 context 传给处理器（`api.ClientFrom(ctx)`），之后的写操作审计用它填 `client`。它是客户端自报的，不是安全边界。
3. **`GetStatus`**：返回 `kernel_version`、`api_version`（整数常量 `1`）、`started_at_ns`、`halt`、`plugins` 计数与 `task_count`。数据经 `HaltReader`（内存读取、不做 I/O）、`PluginReader`、`TaskReader` 取得；`TaskCount` 返回错误时映射为 `CodeInternal`（细节只写日志，不回显给客户端，更不会报成 0 个任务）。启动时刻来自 `Options.StartedAt`，为零时取 `Serve` 被调用时注入时钟 `Clock` 的当前时间。
4. **只读查询 RPC**：见下节“只读查询（M3.2b）”。
5. **写 RPC**：见下节“写操作（M3.2c）”。
6. **事件流 RPC**（`WatchEvents`）：见下节“事件流（M3.2d）”。契约里的全部 RPC 均已实现；`kernelHandler` 仍内嵌 `UnimplementedKernelServiceHandler`，契约将来新增而服务端尚未实现的 RPC 会在鉴权通过后返回 `CodeUnimplemented`。

## 只读查询（M3.2b）

六个只读 RPC 都只读、幂等，不写审计、不改任何状态。`api` 包不依赖其他内部包，数据来自 `Options` 里的四个小接口，由 daemon（M3.3）写适配器接上：

| 接口 | 方法 | 来源（M3.3 适配） |
| --- | --- | --- |
| `HaltReader` | `HaltState()`（内存读取、不做 I/O） | `halt` |
| `PluginReader` | `PluginCounts()`、`ListPlugins() []PluginInfo`（均为内存读取、不做 I/O） | `supervisor` |
| `TaskReader` | `TaskCount(ctx)`、`ListTasks(ctx)`、`ListTaskRuns(ctx, taskID, limit)` | `scheduler.Store`（`List`、`Get`、`ListRunsDesc`）与调度计算 |
| `AuditReader` | `ListAudit(ctx, afterSeq, limit, descending)`、`VerifyAudit(ctx)` | `audit.Log`（`List`、`Verify`） |

适配器返回的值类型（`PluginInfo`、`TaskInfo`、`TaskRun`、`AuditRecord`、`AuditVerification`）与契约消息一一对应，服务端只做排序、校验与映射，不做存储访问。

| RPC | 语义 |
| --- | --- |
| `ListPlugins` | 返回全部插件的状态快照，**按 `name` 升序（字节序）**，排序在服务端完成，不依赖来源顺序，也不修改来源返回的切片。`PluginState` 映射到契约枚举的六个值（`off`、`starting`、`active`、`paused`、`failed`、`incompatible`）；**不认识的状态映射为 `PLUGIN_STATE_UNSPECIFIED`**（记错误日志，客户端按“未知”处理），不当作任何一种已知状态。没有插件时返回空列表。 |
| `ListTasks` | 返回注册的全部任务，**按 `id` 升序（字节序）**。`trigger_summary` 由适配器给出（人类可读的触发器概述）。**`next_run_ns` 只在任务已启用且适配器给出正数时设置**；未启用、没有可预期的下一次触发（日历不可用、计算失败等）或值非正时一律**留空（不设置）**，绝不用 `0` 代替，也不暴露未启用任务的值。读取失败为 `CodeInternal`，不报成空列表。 |
| `ListTaskRuns` | 返回任务最近的运行记录，**按 `scheduled_for_ns` 倒序（最新在前）**。`task_id` 为空、适配器报 `ErrInvalidArgument`（格式不合法）、`limit` 越界为 `CodeInvalidArgument`；任务不存在（适配器报 `ErrNotFound`）为 `CodeNotFound`。`limit` 为 `0` 取默认 `50`，有效范围 1–500，**负数或大于 500 视为越界、不截断**。`started_at_ns` / `finished_at_ns` 是 `optional`：没有该时刻时不设置，不用 `0` 代替；`status` 原样透传。适配器返回的条数超过 `limit` 视为违约，按未知处理（`CodeInternal`），不静默放大响应。 |
| `ListAudit` | 分页读取审计链。`descending = false`：返回 `seq > after_seq` 的最早 `limit` 条，按 `seq` 升序；`descending = true`：**忽略 `after_seq`**（服务端传 `0`），返回链尾最新的 `limit` 条，按 `seq` 降序。`after_seq` 为负、`limit` 越界（默认 `100`，有效范围 1–1000，不截断）为 `CodeInvalidArgument`。`payload_json` 是已脱敏的规范化 JSON，`hash_hex` 是 32 字节哈希的小写十六进制。适配器返回的条数超过 `limit` 同样按 `CodeInternal` 处理。 |
| `VerifyAudit` | 校验整条链。**链校验不通过是正常响应**：`valid = false`，并带 `failed_seq` 与 `reason`；只有读库等 I/O 失败才是 `CodeInternal`。`valid = true` 时带 `record_count`、`tail_seq`、`tail_hash_hex`。 |
| `GetHalt` | 返回当前全局急停状态（内存读取）。 |

**错误映射口径**（`ListTasks`、`ListTaskRuns`、`ListAudit`、`VerifyAudit` 共用）：读取失败是“未知”，绝不报成空结果或 `valid = true`；`context.Canceled` / `DeadlineExceeded` 是 `CodeCanceled`；其余错误是 `CodeInternal`，**细节只写日志**，响应里只有固定文案，不回显数据库错误、路径或 SQL。

**存储侧的配套只读方法**：
- `audit.Log.List(ctx, afterSeq, limit, descending)`：在读池的一个快照里分页读取，不写库、不校验链；升序取 `seq > afterSeq` 的最早 `limit` 条，降序忽略 `afterSeq` 取最新 `limit` 条；`afterSeq` 为负或 `limit < 1` 返回 `ErrInvalidQuery`（不截断，上限由调用方决定）；读到列类型不符或 `prev_hash` / `hash` 长度不是 32 字节的行返回 `ErrCorruptRow`，**不跳过该行**；`ctx` 取消返回 ctx 错误，不把部分结果当完整页。
- `scheduler.Store.ListRunsDesc(ctx, taskID, limit)`：按 `scheduled_for_ns` 倒序在 SQL 里 `LIMIT`；`task_id` 格式不合规或 `limit < 1` 返回 `ErrInvalid`；没有记录返回空切片，**不检查任务是否存在**（适配器要区分 `NotFound` 时先 `Get`）。

## 写操作（M3.2c）

五个写 RPC 同样只依赖本包定义的小接口，由 daemon（M3.3）写适配器接上；`api` 自己不访问存储，也不导入 `supervisor` / `halt` / `config` / `audit`：

| 接口 | 方法 | 来源（M3.3 适配） |
| --- | --- | --- |
| `PluginController` | `Plugin(name)`（内存读取）、`Start`、`Stop`、`Pause` | `supervisor.Manager` |
| `DisabledStore` | `LoadDisabled(ctx)`、`SaveDisabled(ctx, names)` | `config` 的 `kernel` 命名空间键 `plugins.disabled`（排好序、去重的 JSON 字符串数组） |
| `AuditWriter` | `Record(ctx, actor, action, payload)` | `audit.Log` |
| `HaltController` | `Halt` / `Resume(ctx, actor, client, reason)`（参数不合法返回 `ErrInvalidArgument`） | `halt.Controller` |

适配器用 `api.ErrNotFound`（插件不存在）、`ErrInvalidArgument`（`HaltController` 的参数不合法）与 `ErrAlreadyRunning` / `ErrNotRunning` / `ErrNotStarted`（分别对应 `supervisor` 的同名错误；都可以用 `%w` 包装）告知服务端可预期的结果。

### 插件操作：错误映射

| 情形 | 结果 |
| --- | --- |
| `name` 为空 | `CodeInvalidArgument` |
| 插件不存在（`ErrNotFound`，含读取快照时） | `CodeNotFound`；**不会进入停用列表**（先读快照，不存在就在碰停用列表之前返回） |
| `Start` 时已在运行（`ErrAlreadyRunning`）、`Pause` 时未在运行（`ErrNotRunning`） | `CodeFailedPrecondition` |
| `Start` 的静态判定失败（`ErrNotStarted`） | `CodeFailedPrecondition`，信息为“插件未能启动：<`Status.Reason`>”。此时插件状态**已变为** `failed` / `incompatible`，客户端随后 `ListPlugins` 能看到新状态；**不移出停用列表**、不写审计 |
| 其他错误 | `CodeInternal`（取消 / 超时为 `CodeCanceled`），细节只写日志，响应里只有固定文案 |
| 读取停用列表失败 | `CodeInternal`，**插件操作不会执行**（读不到列表就无法保证持久化，宁可不动） |

响应里的插件快照在操作返回时取得。`StartPlugin` / `StopPlugin` 的 `disabled` 由服务端按停用列表覆盖（持久化失败时按实际保存结果）；`PausePlugin` 不读停用列表，`disabled` 取 `PluginController.Plugin` 给出的值（适配器应与 `ListPlugins` 一致）。

### 停用持久化与互斥锁

- `StopPlugin` 成功后把 `name` 加入 `plugins.disabled`；`StartPlugin` 成功（返回 nil，已进入 `starting`）且插件在列表中时把它移出；`ErrNotStarted` 时**不**移出；`PausePlugin` 不持久化（也不读停用列表，快照里的 `disabled` 取适配器给出的值），重启后按是否在停用列表决定。保存时服务端传入的 `names` 一定是排好序、去重、不含空串的。
- `config` 没有读改写原子操作，所以 `StartPlugin` / `StopPlugin` 在**同一把互斥锁**（`Server.pluginMu`）内完成“读快照 → 读停用列表 → 插件操作 → 保存停用列表 → 写审计”整体，避免 `StopPlugin("a")` 与 `StopPlugin("b")`、或同一插件的 `Start` 与 `Stop` 交错造成丢更新。代价是启停在同一内核内一次只处理一个；`PausePlugin` 不持锁。
- **操作已生效后不再受客户端取消影响**：插件操作返回之后的持久化与审计使用 `context.WithoutCancel`，客户端中途断开不会让停用状态丢失。
- **持久化失败**：插件已完成的状态变化**不回滚**，返回 `CodeInternal`。`StopPlugin`：“插件已停用，但停用状态未能保存，重启后会重新启用”；`StartPlugin`：“插件已启动，但停用状态未能清除，重启后仍会保持停用”。重试即可补救：`StopPlugin` 对“已 `off` 但不在列表”的插件只补加入列表；`StartPlugin` 遇到 `ErrAlreadyRunning` 不会修正列表，此时先 `StopPlugin` 再 `StartPlugin`。
- **`StopPlugin` 幂等**：插件已是 `off` 且已在停用列表时，直接返回当前快照，**不写配置、不写审计、不再调用 `Stop`**；已是 `off` 但不在列表（例如启动失败后）时，只把它加入列表并写审计；列表里有但插件在运行（上次 `Start` 没能清除）时照常停止、不重写列表、写审计。

### 审计

- 每个**实际生效**的插件写操作写一条审计：`actor = "user"`，action 为 `plugin.start` / `plugin.stop` / `plugin.pause`，payload 含 `name`、`plugin_id`、`client`（`client` 取自请求头 `DuoHelm-Client`，缺失或不认识记 `unknown`）。
- **失败与幂等空操作不写审计**：`NotFound`、`FailedPrecondition`（含 `ErrNotStarted`）、`Internal`、`StopPlugin` 幂等路径都不写。
- **操作已生效而审计写入失败**（或同时持久化失败）：状态不回滚，返回 `CodeInternal`，信息写明“插件已…，但审计记录写入失败”；持久化失败时仍会尝试写审计（操作确已发生）。
- **审计与停用列表不在同一事务**：停用列表的写入另由 `config.Set` 产生一条 `config.change`（`key = plugins.disabled`），与 `plugin.stop` / `plugin.start` 是两条独立的审计，**不要求同事务**；崩溃发生在两者之间时，可能只有其中一条，状态以 `plugins.disabled` 的当前值为准。
- 插件状态自身的变化（`plugin.state`）由 daemon 的状态回调写入，与这里的 `plugin.*` 是不同的审计，互不替代。
- 急停与解除的审计由 `halt` 包写入（`kernel.halt` / `kernel.resume`，与状态变化同事务，见 [全局急停](halt.md)）；`api` 不另写。

### `Halt` / `Resume`

- 校验 `reason`（可选，**最长 256 字节**，超过为 `CodeInvalidArgument`、不截断；**不得含控制字符**（`unicode.IsControl`：换行、回车、制表符、NUL、ESC、DEL 与 C1 控制字符），否则为 `CodeInvalidArgument`，与 `halt.Controller` 的 `validateText` 同一口径；非法 UTF-8 到不了这里，protobuf 的字符串字段编解码已拒绝），随后转发给 `HaltController`：`actor` 固定为 `user`，`client` 取自请求头。参数不合法时不会触达急停控制器。
- **幂等由急停控制器负责**：已处于目标状态时返回当前状态，不写库、不写审计、不发事件，响应里是既有状态（`since_ns` / `reason` / `by_client` 保持首次的值）。`api` 不做自己的去重。
- 控制器返回 `ErrInvalidArgument`（可用 `%w` 包装，纵深防御：适配器把 `halt.ErrInvalid` 转成它）为 `CodeInvalidArgument`，不回显底层文本；其他错误为 `CodeInternal`（取消 / 超时为 `CodeCanceled`），细节只写日志。
- **“解除需要人工确认”由客户端负责**（CLI 交互确认 / `--yes`，TUI 二次确认），API 不做交互。

## 事件流（M3.2d）

`WatchEvents` 是服务端流：客户端给出 `topic_prefixes`，服务端把内核事件转成契约里的 `Event` 持续推送，直到客户端取消、内核停机或事件源关闭。`api` 不导入 `eventbus`，订阅经小接口 `EventSource`，由 daemon（M3.3）的适配器接上：

| 接口 / 类型 | 说明 |
| --- | --- |
| `EventSource.SubscribeEvents() EventSubscription` | 每条流调用一次。适配器的实现固定是事件总线的 `Subscribe("", EventBufferSize)`（**只订阅空前缀**，缓冲 256），再把总线事件转成 `SourceEvent` |
| `EventSubscription` | `C() <-chan SourceEvent`、`Dropped() uint64`（订阅因缓冲区满丢弃的累计数）、`Close()`，语义与总线订阅一致 |
| `SourceEvent{Topic, TsNs, Payload}` | `Payload` 必须是本包的值类型：`plugin.state` → `PluginStateEvent`，`scheduler.run.*` → `TaskRunEvent`，`kernel.halt` → `HaltState`、`gateway.state` → `GatewayStateEvent`（均按值）。适配器无法转换时把原 Payload 原样放进去，由服务端丢弃并记日志 |

### 订阅与过滤

- **严禁把客户端的字符串交给事件总线**：总线对非法前缀 `panic`。服务端先逐个校验 `topic_prefixes`——空串（表示全部），或用 `.` 分隔的非空段，每段以小写 ASCII 字母开头、其后只含小写字母、数字与 `_`；末尾 / 开头 / 连续的 `.`、大写、空白、控制字符、非 ASCII 一律不合法——任何一个不合法就返回 `CodeInvalidArgument`（信息只写第几个前缀不合法，不回显客户端传来的内容），**此时不会订阅，也不会创建定时器**。规则与 `eventbus` 的 Topic 命名一致，两边用同一批用例锁定口径（`events_test.go` 的 `TestValidTopicPrefix`）。
- 校验通过后每条流**只订阅一次空前缀**，在流循环里按与事件总线相同的 `.` 边界规则过滤：前缀等于 Topic，或 Topic 以 `前缀 + "."` 开头（`plugin` 匹配 `plugin.state`，不匹配 `plugins.x`；`scheduler.run.fin` 不匹配 `scheduler.run.finished`）。前缀列表为空或含空串表示全部。
- **事件映射**：

| 总线 Topic | 契约事件 | 说明 |
| --- | --- | --- |
| `plugin.state` | `PluginStateChanged` | `from` / `to` 经与 `ListPlugins` 相同的映射；不认识的状态映射为 `PLUGIN_STATE_UNSPECIFIED`（记错误日志），事件仍转发 |
| `scheduler.run.*`（`started` / `finished` / `skipped` / `missed` 等） | `TaskRunEvent` | `status` 等字段原样透传；Topic 恰为 `scheduler.run`（没有第三段）不转发 |
| `kernel.halt` | `HaltChanged` | 携带变化后的完整急停状态 |

- **不认识的 Topic 静默忽略；Topic 认识但 Payload 类型不符（含指针、`nil`）的事件丢弃**：第一次在日志里警告并写明 Topic 与实际类型，流结束时再记一条丢弃总数；不中断流，也不占用 `seq`。事件的 `ts_ns` 取总线给出的发布时刻。

### `seq`、丢弃通知与心跳

- **`seq`**：每条流各自从 1 起单调递增，每条**实际发送**的消息（事件、`EventsDropped`、`Heartbeat`）占一个；被过滤或丢弃的事件不占 `seq`。不同流之间没有关系。
- **`EventsDropped`**：订阅的 `Dropped()` 比上次报告时增长，就在发送下一条消息**之前**先发一条 `EventsDropped{dropped = 增量}`（占一个 `seq`）。检测发生在每次从订阅读到事件时（**即使该事件随后因前缀不匹配被过滤**）和每次心跳到点时，所以空闲流最迟 30 秒内也会收到通知。丢弃发生在过滤之前，服务端无法知道被丢的事件是否匹配本流的前缀，因此它是保守信号：客户端据此重新取快照（`GetStatus` / `ListPlugins` / `ListTasks` 等）。
- **`Heartbeat`**：流建立后每 `HeartbeatInterval`（30 秒，经注入的 `Clock.NewTimer`）发送一条，`ts_ns` 取注入时钟的当前时间；与是否有其他事件无关，每条心跳之后以“发送时刻 + 30 秒”重新计时（时钟一次跳过多个间隔也只发一条，不连发）。客户端 90 秒内没有收到任何消息（含心跳）即视为连接已死（看门狗在 `kernel/client`，见 [CLI 与 TUI](cli-tui.md)）。
- **响应头何时发出**：服务端到第一条消息（事件或首个心跳，最迟约 30 秒）才写出响应，所以客户端的 `WatchEvents` 调用在那之前不会返回（`kernel/client` 的 `Watch` 因此在后台打开流，调用方不会被阻塞）。客户端不能把“调用已返回”当作“订阅已建立”的信号；见下文“已知限制”。

### 不支持断线续传与恢复策略

事件总线不持久化、`seq` 只在流内有效，**不支持断线续传**，也没有“从某个 `seq` 继续”的参数。流断开（网络、内核重启、看门狗超时、`EventsDropped`）后，客户端的恢复策略固定为：

1. 先用 `GetStatus` / `ListPlugins` / `ListTasks` / `GetHalt` 等取得最新**快照**；
2. 再重新调用 `WatchEvents` 订阅（重连失败按指数退避）；
3. 新流的 `seq` 从 1 重新开始，**不要**与旧流的 `seq` 比较或拼接。

断线期间的事件不会补发；事件只用来触发局部刷新，权威状态永远以快照为准。

### 结束与资源释放

流在以下任一情形结束，结束前**一定**取消订阅（`Close`）并停止心跳定时器，不留 goroutine：

- 客户端取消或断开（请求 context 结束）：正常结束；
- 服务端 `Shutdown`：流 handler 经 `StreamContext` 派生，流级 context 被取消后立即正常结束（见下节“停机”）；
- 订阅通道被关闭（事件总线停机）：缓冲事件读完后正常结束，客户端按“断线”处理；
- `Send` 失败：流 context 已结束时视为正常结束，否则返回该错误。

## daemon 中的装配（M3.3）

`duohelm daemon`（`kernel/cmd/duohelm`）在 M2 的装配顺序上插入全局急停与控制 API。完整顺序（粗体为 M3.3 新增）：

`store.Open`（数据目录单实例锁 + 迁移）→ `audit.Verify`（失败拒绝启动）→ `store.OpenMarket`（行情库，失败拒绝启动）→ 密钥库 → 写审计 `kernel.start` → 创建事件总线 → **`halt.Open`（行不合法即拒绝启动）** → **读取 `kernel/plugins.disabled`（值非法即拒绝启动）** → 创建历史行情入口（只构造，不调用插件） → 打开名单服务（`universe.Open`，只读本地；自选名单的配置值不合法或行情库读取失败即拒绝启动） → 打开交易日历（只读本地，不联网） → 创建历史行情更新任务、注册 handler 并用 `Ensure` 登记（首次启动写一条 `scheduler.task.upsert` 审计） → 调度引擎（**`Options.Gate` 为急停控制器**） → 插件托管（**`plugins.disabled` 中的插件仍登记进 `Manager`、状态为 `off`，但不启动**） → 启动交易日历与名单服务的后台协程（`calendar.Start`、`universe.Start`）、盘中行情服务（`intraday.Service.Start`）与当天 K 线补缺（`backfill.Service.Start`） → **控制 API 启动并写 `api.json`**。

- **`halt.Open` 失败拒绝启动（Fail-Closed）**：`halt_state` 读不出或行不合法意味着“是否急停”未知，不当作“未急停”。启动时若处于急停状态，日志记一条警告。因为 `kernel.start` 已写入，拒绝启动也会经收尾路径写 `kernel.stop`（`reason = startup_failed`）。
- **`plugins.disabled` 的读取口径**：键不存在是空列表；值必须是**元素非空的 JSON 字符串数组**，`null`、对象、非字符串元素、空字符串元素、数组之后的多余内容都是非法值，拒绝启动，错误信息指明配置键 `kernel/plugins.disabled`（`config` 的 `kernel` 命名空间）。列表里有插件目录中不存在的名字时只记警告日志。`api` 的 `LoadDisabled` 用同一个解析函数，所以运行期读到非法值同样是错误而不是空列表。
- **被停用的插件**：用目录名登记进 `Manager`（客户端能看到它处于 `off` 且 `disabled = true`，并能 `StartPlugin`），但不参与 `StartAll`。因为 `Manager.StartAll` 会启动全部已登记的插件，这些插件在 `StartAll` 之后才登记；此前没有任何东西能操作它们（控制 API 在最后才启动），所以不存在被误启动的窗口。
- **控制 API 最后启动**：全部插件与调度器就绪之后才开放，客户端看到的是装配完整的内核。监听 `127.0.0.1` 的随机端口，不提供修改监听地址的参数（远程访问由 [远程网页管理](remote-web.md) 另行提供，不经本回环 API）。启动失败（监听、状态文件写入）拒绝整个 daemon 启动。
- **`--api=false`**：不启动控制 API、不监听端口、不写状态文件，日志写明“控制 API 已关闭”；其余装配（含急停与停用列表）照常。默认开启。`--api false`（空格分隔）不是合法写法（布尔参数只认 `--api`、`--api=true`、`--api=false`），会作为多余的位置参数被拒绝。
- **停机顺序**：**最先**关闭控制 API（取消活跃的事件流、关闭 HTTP 服务、删除自己写的状态文件；预算为 `shutdownTimeout`，独立于后面的收尾预算），然后停急停转发并断开网关，再关闭当天 K 线补缺（取消进行中的查询，见 [行情契约与基础类型](marketdata.md) 的“当天 K 线补缺”）、盘中行情服务（写入已走完的 K 线，见 [行情契约与基础类型](marketdata.md) 的“盘中行情”）、历史行情更新任务、交易日历服务、名单服务、历史行情入口（见 [行情契约与基础类型](marketdata.md)），之后才是——停用插件 → 排空 `plugin.state` 队列 → `scheduler.Stop` → 关闭事件总线 → 写 `kernel.stop` → 关闭密钥库 → 关闭 `store`（行情库随它一起关闭）。这样停机期间不会再有客户端写操作与插件停用、审计收尾交错，有活跃 `WatchEvents` 流时也不会卡到超时。
- **状态文件残留**：内核崩溃后 `api.json` 会留下；新实例启动时 `apistate.Write` 原子覆盖它（数据目录单实例锁保证不会覆盖仍在运行的实例）。客户端对“文件在但进程已退出”的处理：连接被拒绝时 `kernel/client` 返回 `ErrNotRunning` 并提示状态文件可能残留，CLI 退出码为 3（见 [CLI 与 TUI](cli-tui.md)）。

### 适配器

`api` 不导入其他 `kernel/internal` 包，适配器在 `kernel/cmd/duohelm` 的 `controlapi.go`（下表）、`gateway.go` 与 `watchlist.go`（`watchlistAdapter`：`universe.Service` → `WatchlistController`，`ErrInvalid` / `ErrLimit` 映射为 `api.ErrInvalidArgument` / `ErrWatchlistLimit`）：

| 适配器 | 实现的 `api` 接口 | 对接 | 要点 |
| --- | --- | --- | --- |
| `pluginAdapter` | `PluginReader`、`PluginController` | `supervisor.Manager` | `name` 是插件目录名（`Manager` 的键）；`supervisor.ErrAlreadyRunning` / `ErrNotRunning` / `ErrNotStarted` 用 `%w` 映射为 `api` 的同名哨兵；`PluginCounts` 不认识的状态不计入任何一类；`Disabled` 取自停用列表的内存副本 |
| `disabledList` | `DisabledStore` | `config`（`kernel` / `plugins.disabled`） | `SaveDisabled` 经 `config.Set`（`actor = user`，产生 `config.change` 审计）；空列表写成 `[]` 而不是 `null`；成功之后才更新内存副本 |
| `taskAdapter` | `TaskReader` | `scheduler.Store`、交易日历（`marketdata/calendar`，与调度引擎同一个对象） | `trigger_summary`：`<交易所> 交易日 HH:MM[:SS] (Asia/Shanghai)`、`一次性 YYYY-MM-DD HH:MM`（按 Asia/Shanghai 显示）；`next_run_ns` 经 `scheduler.Next`，未启用、`Next` 出错、`Occurrence.CalendarErr != nil` 一律留空；`ListTaskRuns` 先 `Get` 确认任务存在，`scheduler.ErrNotFound` / `ErrInvalid` 映射为 `api.ErrNotFound` / `ErrInvalidArgument` |
| `auditAdapter` | `AuditReader`、`AuditWriter` | `audit.Log` | `VerifyAudit` 把 `*audit.VerifyError`（`errors.Is(err, audit.ErrChainInvalid)`）转成 `Valid = false` + `FailedSeq` + `Reason` 的正常结果，其他错误原样返回 |
| `haltAdapter` | `HaltReader`、`HaltController` | `halt.Controller` | `halt.ErrInvalid` 映射为 `api.ErrInvalidArgument`；同一个控制器也是调度器的 `Gate` |
| `eventAdapter` | `EventSource` | `eventbus.Bus` | 每条流订阅一次空前缀（缓冲 `api.EventBufferSize`）；转发协程把 `PluginStateEvent`（`PluginDir` → `Name`）、`scheduler.RunEvent`、`halt.State`、`gatewayclient.StateEvent`（`State` / `Previous` → `To` / `From`）转成 `api` 的值类型，不认识的 Payload 原样放进去由 `api` 丢弃并记日志；`Close` 取消总线订阅、通知转发协程退出并等它结束（订阅者不读事件时也不会卡住） |

### 测试钩子

`daemonConfig.ready` 的参数从 `*supervisor.Manager` 扩展为 `daemonReady`：`Manager`、`APIState`（地址与 Token，`--api=false` 时为零值）、`DataDir`、`Market`（已打开的行情库）、`History`（历史行情入口）、`Calendar`（交易日历服务）、`Universe`（名单服务）、`Intraday`（盘中行情服务）、`Tasks`（`scheduler.Store`）与 `Engine`；它在全部插件已发起启用、控制 API 已启动之后调用一次。`daemonConfig.setupScheduler` 在调度器启动之前交出 handler 注册表，供测试注册测试 handler（此时 daemon 已注册历史行情更新的 handler）；`daemonConfig.historyUpdateTune` 在创建历史行情更新任务前调整它的来源与选项（测试用它替换来源、名单与时钟，取数仍走真实的 `histupdate.Updater`）；`daemonConfig.DisableAPI` 对应 `--api=false`。`daemonConfig.calendarTune` 在打开交易日历前调整它的选项（测试用它替换数据来源），只作用于日历服务，引擎与任务适配器仍用系统时间。`daemonConfig.universeTune` 在打开名单服务前调整它的选项（测试用它替换成分股来源、时间与节拍）。`daemonConfig.intradayTune` 在创建盘中行情服务前调整它的选项（测试用它注入时钟、日历与名单）。`daemonConfig.backfillTune` 在创建当天 K 线补缺服务前调整它的选项（测试用它注入时钟）。

### 端到端测试

`daemon_api_test.go` 在 `testsandbox` 下运行，客户端经 `netguard` 只连回环，覆盖：状态文件出现且权限正确（POSIX `0600`）、带 Token 的 `GetStatus` 成功、无 Token / 错 Token 为 `Unauthenticated`、停机后文件删除；`--api=false`；sim-echo 的 `StopPlugin` → `off` 且持久化 → 重启保持 `off`（从未拉起进程）→ `StartPlugin` 后 `active` 且移出列表，对已运行插件 `StartPlugin` 为 `FailedPrecondition`；急停期间到点的任务记为 `skipped`（原因含 `halted`）、handler 不被调用，重启后急停保持，`Resume` 后下一次触发 `succeeded`（用真实时钟与 1.5 秒后触发的一次性任务，不靠固定 `sleep`，只轮询运行记录）；`WatchEvents` 收到 `kernel.halt` 与插件状态变化且 `seq` 从 1 严格递增（服务端到第一条消息才写响应头，客户端无法知道订阅何时完成，所以测试反复切换急停直到收到第一条事件）；审计链里 `actor = user` 的 `plugin.stop` / `plugin.start`（`client = cli`）、`config.change`（`key = plugins.disabled`）、`kernel.halt` / `kernel.resume`（`client`、`reason`）齐全，整条链 `Verify` 通过，日志与审计里搜不到 Token；`plugins.disabled` 写入八种非法值与 `halt_state` 行不合法时拒绝启动（错误指明配置键 / 急停状态，仍写 `kernel.stop`，不留状态文件）；列表里有不存在的插件名只记日志；有活跃 `WatchEvents` 流时停机迅速完成、流被结束；状态文件残留时新实例覆盖写入；适配器的错误映射（`FailedPrecondition` / `NotFound` / `InvalidArgument`，失败不写审计）。`controlapi_test.go` 对适配器做单元测试（触发摘要与 `next_run_ns` 留空规则、事件转换、订阅 `Close` 不泄漏、链校验失败的转换、停用列表的解析与空列表写成 `[]`）。

## 跨机网关（Issue #85 G3b-1）

三个跨机网关 RPC 与一个事件把内核的 `gatewayclient.Manager`（G3a，配对、mTLS 常驻连接、5 秒心跳、断线 Fail-Closed、重连对账）接进控制 API 与 daemon。`api` 仍不导入 `gatewayclient`（R16）：它只依赖本包的小接口 `GatewayController`，daemon 的 `gatewayAdapter`（[`kernel/cmd/duohelm/gateway.go`](../../kernel/cmd/duohelm/gateway.go)）把它接到 `Manager`。

| RPC | 行为 |
| --- | --- |
| `ListGateways` | 只读：返回全部已配对网关（`gateway_id`、名称、地址、服务端指纹、连接状态 `locked` / `offline` / `reconciling` / `online`、是否启用、配对时间），按 `gateway_id` 升序；不含私钥与证书。读不到列表（含 `gateway_peers` 行不合法）返回 `Internal`，不返回空列表；状态不认识时按 `UNSPECIFIED` 返回并记日志，绝不当作 `ONLINE` |
| `PairGateway` | 写：携带名称、地址、一次性配对码（可选完整服务端指纹）。参数校验、mTLS 握手指纹固定、持久化与 `gateway.pair` 审计（actor `user`，与配对记录同一事务）都在 `gatewayclient` 内完成，成功后 daemon 启动该网关的常驻连接。响应带跨公网风险提示等 `warnings` |
| `UnpairGateway` | 写：删除配对记录（同一事务写 `gateway.unpair` 审计，actor `user`）、提交后清理私钥条目，随后 daemon 重新对账，该网关的连接被关闭。网关不存在是 `NotFound`，`gateway_id` 不合法是 `InvalidArgument` |

事件 `gateway.state` 映射为 `Event.gateway_state_changed`（`gateway_id`、`from`、`to`、`reason`）：`gatewayclient.Manager` 在每个网关的状态变化时发布，`eventAdapter` 转成 `api.GatewayStateEvent`；Payload 类型不符丢弃并记日志，不认识的状态映射为 `UNSPECIFIED` 并记日志，与 `plugin.state` 同口径。

**错误映射**（适配器用 `%w` 包装哨兵，说明文本会返回给客户端，其中的配对码已被抹掉）：

| 条件 | Connect 码 |
| --- | --- |
| `ErrNotFound` | `NotFound` |
| `ErrInvalidArgument` | `InvalidArgument` |
| `ErrGatewaySecretsUnavailable`（`--secrets-backend none` 或密钥库不可用，**不联系网关**） | `FailedPrecondition`，提示以 `--secrets-backend keyring` 或 `file` 启动 |
| `ErrGatewayPairFailed`（网关拒绝、无法连接、指纹不符、响应与握手身份不一致、Manager 已关闭等，**没有任何持久化**） | `FailedPrecondition`，说明带原因 |
| `ErrGatewayPairPersist`（网关已接受配对、配对码已作废，但内核没能保存；含“该网关已配对”） | `Internal`，提示在网关本机 unpair 后重新配对 |
| `ErrGatewayKeyCleanup`（配对记录已删除，私钥条目清理失败） | `Internal`，写明“已解除配对” |
| `context.Canceled` / `DeadlineExceeded` | `Canceled` |
| 其他（含行不合法） | `Internal`，只返回“<操作>失败”，细节进日志 |

**配对码不进审计与日志**：`PairingCode` 是独立类型，`String` / `GoString` / `Format` / `LogValue` / `MarshalText` 都只输出 `[已隐藏]`，只有适配器交给 `gatewayclient` 时才 `Reveal`；会离开本包的错误与日志文本先经 `redactText` 抹掉配对码（原文与去掉 `-`、空格后的规范写法，大小写不敏感）、把控制字符换成空格并截断到 512 字节。`api` 自己不写网关审计（`gatewayclient` 已在持久化的同一事务里写，重复写会产生两条记录），actor 恒传 `ActorUser`；适配器拒绝非 `user` 的 actor，因为 `gatewayclient` 固定把配对审计记为 `user`，不能如实记账就不执行。

**操作与客户端连接脱钩**：`PairGateway` / `UnpairGateway` 的 context 脱离客户端请求的取消（客户端 Ctrl+C 或断线不会把操作中断在“网关已消耗配对码、内核尚未持久化”的半途），但在服务端 `Shutdown` 时取消，并有 60 秒总时限。

**daemon 装配顺序**：`halt.Open` 之后创建 `gatewayclient.Manager`（`HaltState` 取急停控制器的当前状态）→ 启动 `haltForwarder`（订阅 `kernel.halt`，每条事件调用 `Manager.HaltChanged`）→ `Manager.Start`（读出 `gateway_peers`，为每个已启用网关启动连接；读不到或行不合法**拒绝启动 daemon**，状态未知不等于没有网关；密钥库不可用时全部为 `locked`，不连接）→ 控制 API（`Options.Gateways` 必填）。`--api=false` 时已配对的网关仍保持连接与急停同步，只是没有配对入口。**停机顺序**：控制 API 先关闭 → `haltForwarder` 停止 → `Manager.Close`（有序断开全部网关连接并等常驻协程退出）→ 关闭历史行情入口 → 停用插件 → …… → 关闭密钥库 → 关闭 `store`（历史行情入口之前还有当天 K 线补缺、盘中行情服务、历史行情更新任务、交易日历服务与名单服务的关闭）；`Manager` 在密钥库与存储关闭之前停止，之后没有任何东西再使用它们。网关侧检测到心跳中断后自行进入失联保护，这是停机时期望的结果。

**急停同步**：急停 / 解除后，转发器通知 `Manager`，它重读当前急停状态并向每个在线网关推送 `SyncSafetyState`（上线 / 重连对账时同样带上当时的状态）。事件总线至多一次且缓冲满会丢弃：`Manager` 每次推送都重读急停状态，通知被合并也不会推旧值；即使通知被丢，会话在下一次心跳的 Pong 里发现网关回报的 `halted` 与内核不一致时同样重新同步，最长延迟一个心跳间隔（5 秒）。

**远程角色表**（`Shutdown` 例外：本机专用，登记在 `localOnly`，见下节“有序停机”）：#86 R1c 已在 `kernel/internal/remote/authz.go` 登记：`PairGateway` / `UnpairGateway` 为 `admin` 且需二次验证（`requireReauth`），`ListGateways` 为只读（`readonly` 起）；`remote` 的全方法遍历测试会在 `KernelService` 新增方法而未登记时失败。**客户端**：`kernel/client` 嵌入生成的 `KernelServiceClient`，三个方法随契约自动可用并同样带 Token 与客户端类型；CLI 子命令 `duohelm gateway list|pair|unpair` 由 G3b-2 落地（见 [CLI 与 TUI](cli-tui.md) 的“网关命令”一节）；TUI 没有网关界面。

测试：`kernel/internal/api/gateway_test.go`（假 `GatewayController`：排序与映射、错误映射、配对码在错误 / 日志 / 警告 / 格式化中被抹掉、与客户端取消脱钩与随 `Shutdown` 取消、事件映射与不认识的状态）与 `kernel/cmd/duohelm/gateway_test.go`（真实 daemon + 真实 mTLS gRPC 假网关：配对到上线、急停 / 解除下发、停机时网关连接已断开、解除配对、无密钥库 Fail-Closed 且不联系网关、重启带急停状态对账、行不合法拒绝启动、适配器错误映射与 actor 口径）。

## 自选名单（`ListWatchlist` / `UpdateWatchlist`）

名单本身的保存与校验见 [行情契约与基础类型](marketdata.md) 的“名单”。`api` 经小接口 `WatchlistController` 使用它（R16），`Options` 与 `HandlerOptions` 的 `Watchlist` 都必填。

| 方法 | 请求 | 响应 | 远程角色 |
| --- | --- | --- | --- |
| `ListWatchlist` | 无 | 当前名单（内存读取）、上限 | `readonly` |
| `UpdateWatchlist` | 要添加的代码、要删除的代码 | 操作后的名单、上限、实际新增与实际删除的代码 | `ops`，不需要二次验证 |

- **错误映射**：参数不合法为 `InvalidArgument`，超过上限为 `ResourceExhausted`，说明经 `scrub` 去掉控制字符并截断；其他错误按现有口径（取消或超时 `Canceled`，其余 `Internal`），不回显底层原因。
- **审计**：名单真的变化后写一条 `watchlist.update`（actor `user`，payload 含 `added`、`removed`、`count`、`client`，并入远程设备信息）；配置存储另写一条 `config.change`，两条不在同一事务里。写审计不受客户端断开影响；审计写入失败不撤销名单，返回 `Internal` 并写明“已生效，但审计记录写入失败”。没有变化或操作失败时不写。
- **顺序**：修改与写审计整体在 `WatchlistLock` 内，本机与远程并发修改时审计顺序与生效顺序一致。
- `--api=false` 时名单照常读取与维护，只是不能经本机 API 修改。

测试：`kernel/internal/api/watchlist_test.go` 与 `kernel/cmd/duohelm/watchlist_test.go`。

## 有序停机 `Shutdown`（Issue #87 P8.0）

daemon 此前只响应 `os.Interrupt` / `SIGTERM`。桌面外壳在 Windows 上以 `DETACHED_PROCESS` 拉起 daemon，它没有控制台，`GenerateConsoleCtrlEvent` 送不到，Go 映射的 `SIGTERM` 也不会触发——更新器与 CLI 无从通知它有序退出。`KernelService.Shutdown` 补上这条通道（只追加 RPC 与两个消息，`buf breaking` 不受影响）。

| 项 | 行为 |
| --- | --- |
| 请求 | `ShutdownRequest`：`reason`（最长 256 字节、无控制字符，与 `Halt` 同一校验 `checkReason`）、更新场景可选的 `update_to_version`（最长 64 字节、无控制字符）与 `artifact_sha256`（64 位小写十六进制；给出时必须同时给出 `update_to_version`）；不合法返回 `InvalidArgument`，此时既不写审计也不停机 |
| 调用方 | `duohelm update apply`（Issue #87 P8.2c，见 [CLI 与 TUI](cli-tui.md) 的“更新命令”）在内核运行时发送 `update_to_version`（目标版本）与 `artifact_sha256`（制品摘要）；`duohelm shutdown` 不带这两个字段。新版本 daemon 启动后另写 `kernel.updated`（与本审计不共享事务，见 [本地存储](storage.md) 的“内核版本记录”） |
| 顺序 | **先写 `kernel.shutdown` 审计（actor `user`，payload 含 `client` 与出现的 `reason` / `update_to_version` / `artifact_sha256`，再并入 `WithAuditMeta` 元数据），审计落库后才触发停机**；审计写入失败返回 `Internal` 且**不停机**（受理标记不置位，修复后可重试；调用方仍可用信号停机），错误文本不回显底层原因 |
| 触发 | `ShutdownController.RequestShutdown` 只登记并立即返回；daemon 的实现取消 `runDaemon` 的上下文（`context.WithCancelCause`，cause 为 `errShutdownRequested`），之后与收到 `SIGTERM` **完全相同的 `teardown("shutdown")` 路径**（先关远程服务与控制 API，再停用全部插件并清理进程树、排空 `plugin.state`、停调度器、写 `kernel.stop`）。响应在 `http.Server.Shutdown` 之前送达（它等进行中的请求结束） |
| 幂等 | 停机受理后再次调用返回 OK 且 `already_in_progress = true`，不重复写审计、不重复触发；“写审计 → 置标记 → 触发”在同一把互斥锁内，并发调用只有一次生效 |
| 仅限本机 | `Options.Shutdown` 只有 `Serve`（回环控制 API）接受；`HandlerOptions`（远程端口复用的 `NewServiceHandler`）**没有**这个字段，该 handler 上 `Shutdown` 恒返回 `PermissionDenied`、不写审计、不停机；`remote` 角色表另有 `localOnly` 集合明确登记它（`Authorize` 对任何角色恒 `(false, false)`，远程 HTTP 为 403，详见 [远程网页管理](remote-web.md)）。两道门独立，任一失效另一道仍拒绝 |
| 客户端 | `kernel/client`：`Client.RequestShutdown(ctx, ShutdownOptions)` 与 `Client.WaitStopped(ctx)`（轮询到状态文件 `api.json` 已消失**且**状态文件记录的端口不再接受连接，或状态文件已被另一个内核实例替换；状态文件不可信、端口探测非“拒绝连接”都视为尚未确认，超时错误写明最后一次观察；单次端口拨号上限 5 秒，Windows 对已关闭回环端口约 2 秒才返回“拒绝连接”）。**语义边界**：`teardown` 先关控制 API 并删除 `api.json`，之后才停用全部插件（最长约 30 秒）并关闭存储，所以 `WaitStopped` 返回只表示控制 API 已下线，daemon 进程可能仍在收尾、可执行文件与数据目录单实例锁尚未释放；替换二进制的更新器（P8.2b）须另行确认进程退出或锁释放。`apistate.Remove` 在 Windows 上对与 `WaitStopped` 并发读取状态文件造成的共享冲突做有界重试（5 秒），避免状态文件残留。CLI 见 [CLI 与 TUI](cli-tui.md) 的 `duohelm shutdown` |

测试：`kernel/internal/api/shutdown_test.go`（审计先于触发、字段与幂等、并发只写一次、审计失败不停机、参数校验含 `$` 末尾换行陷阱、`NewServiceHandler` 拒绝、`HandlerOptions` 无停机字段）；`kernel/internal/remote` 的全方法矩阵与 HTTP 矩阵（`localOnly` 对所有角色 403）；`kernel/cmd/duohelm/e2e_remote_test.go`（真实 daemon + 真实 HTTPS：三个角色远程调用 `Shutdown` 均为 `PermissionDenied` / 403，daemon 不停机、无 `kernel.shutdown` 审计）；`kernel/cmd/duohelm/e2e_shutdown_test.go`（`TestShutdownCLIEndToEnd`：真实二进制，用 `detachDaemon` 以与外壳相同的方式脱离拉起——Windows 为 `DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP`，其他平台为新会话——带真实的 sim-echo 插件，经 `duohelm shutdown` 有序停机，断言 daemon 退出码 0、`api.json` 消失、插件后代进程无残留、`kernel.shutdown` 先于 `kernel.stop`；`TestDaemonShutdownRPCSameAsSignal`：进程内，停机结果与信号停机一致）。

**未覆盖**：Windows 上 daemon 被 `TerminateProcess` 强杀不属于本通道；`Shutdown` 不等待停机完成（返回只表示已受理），确认退出由 `WaitStopped` 负责。

## 无鉴权服务 handler 与审计元数据（Issue #86 R0）

远程网页管理（Issue #86，`kernel/internal/remote`）要在自己的 HTTPS 服务里提供同一个 `KernelService`，但 R17 禁止 `remote` 导入 `api`，而 `Serve` 把回环监听、状态文件与最外层 guard（Host 回环白名单 → 带 `Origin` 一律 403 → Bearer）打包在一起，浏览器同源 `POST` 必带 `Origin`，不能直接复用。本包因此导出：

- **`NewServiceHandler(HandlerOptions) (path, http.Handler)`**：只有服务实现，**没有**监听、不写状态文件、**不含**任何 Host / Origin / Bearer 校验。`Serve` 内部用同一份实现（`newService` + `kernelService`）再套 guard，所以本机控制 API 的行为与测试不变，两条路径的 RPC 语义一致（`TestServiceHandlerMatchesGuardedServer` 对同样的请求逐字段比较响应与副作用）。调用方必须在它前面自行完成全部认证与请求防护，不得把它直接暴露到任何监听上。`HandlerOptions` 的字段与 `Options` 中同名字段一致（数据来源与执行方全部必填，缺失时 `NewServiceHandler` panic，`HandlerOptions.Validate()` 可先取得错误）。
- **`HandlerOptions.StreamContext`**：被取消时经该 handler 打开的 `WatchEvents` 流与网关写操作随之结束；调用方关闭自己的 `http.Server` 之前必须先取消它（`nil` 表示永不取消，`Shutdown` 会一直等到长流自己断开）。
- **`PluginLock`**（`Options` 与 `HandlerOptions` 都有）：串行化 `StartPlugin` / `StopPlugin` 的停用列表读改写。本机 `Serve` 与远程 handler 共用同一份 `plugins.disabled` 时，daemon 必须给两边传**同一把**锁；`nil` 为各自独立的互斥锁。
- **`WatchlistLock`**（`Options` 与 `HandlerOptions` 都有）：串行化 `UpdateWatchlist` 及其审计，两个 handler 同样必须传同一把锁，否则 `watchlist.update` 审计的先后可能与生效顺序相反。
- **`WithClient(ctx, client)`**：前置层鉴权后固定客户端类型（远程固定 `web`），经 `ParseClient` 规整。context 里没有标注时，handler 回退到 `DuoHelm-Client` 头（与 guard 同一口径，缺失或不认识为 `unknown`），客户端自报的头不得覆盖前置层固定的值。
- **`WithAuditMeta(ctx, meta)` / `AuditMetaFrom(ctx)`**：前置层把 `device_id`、`role`、`remote_addr` 等字段放进 context。规则：多次注入合并、同名键以后注入的为准；`meta` 被浅拷贝，`AuditMetaFrom` 返回副本；**合并进 payload 时服务端字段优先**（元数据里与 `name`、`plugin_id`、`client` 同名的键被丢弃，调用方不能借元数据改写服务端字段）；没有元数据时 payload 与改动前逐字节一致。元数据不是认证凭据，不得放入口令、Token、Cookie 等敏感值。

元数据的流向：
- 插件操作（`plugin.start` / `plugin.stop` / `plugin.pause`）：`api` 在调用 `AuditWriter.Record` 前把元数据并入 payload；
- 急停 / 解除：`kernel.halt` / `kernel.resume` 审计由 `halt.Controller` 在自己的写事务里写，`api` 把带元数据的 ctx 原样交给 `HaltController`，`haltAdapter` 用 `halt.WithAuditExtra(ctx, api.AuditMetaFrom(ctx))` 转交（`halt` 不能导入 `api`，R17），`client` 与 `reason` 仍以控制器给出的为准；
- 跨机网关：写操作的 context 经 `context.WithoutCancel` 派生，保留元数据，`GatewayController` 适配器可经 `AuditMetaFrom` 读取；`gateway.pair` / `gateway.unpair` 审计由网关客户端在持久化事务里写，**目前没有消费元数据**（R3a-1 只封装 HTTPS 服务；R3a-2 装配后评估：远程来源的 `gateway.pair` / `gateway.unpair` 审计要带 `device_id` 需改 `gatewayclient` 的签名，保持不变，留待后续，但 `remoteAuditInjector` 已把元数据放进 context，适配器随时可经 `AuditMetaFrom` 读取）。

## 远程网页管理的 daemon 装配（Issue #86 R3a-2）

`duohelm daemon` 创建 `remoteController`（第 8a 步，R3b 起先于本机控制 API 创建，因为 `RemoteAdminService` 经它启停；此时只构造、不读库、不监听；第 8b 步按 `remote_settings` 启动）（`kernel/cmd/duohelm/remotectl.go`），把 R0 的 `api.NewServiceHandler` 注入 `remote.Server`：
- **共享与隔离**：远程 handler 与本机 `api.Serve` 使用同一份 `api.HandlerOptions`（同一批插件 / 任务 / 审计 / 急停 / 事件 / 网关适配器）与**同一把** `PluginLock`（二者并发 `StartPlugin` / `StopPlugin` 不会互相覆盖 `plugins.disabled`）和**同一把** `WatchlistLock`，但各有自己的 `StreamContext`：停止远程只取消远程的 `WatchEvents` 流，不影响本机控制 API。`remoteAuditInjector` 对每个已认证请求执行 `api.WithClient(ctx, web)` 与 `api.WithAuditMeta(ctx, AuditInfo.Meta())`，所以远程操作写入的 `plugin.*` / `kernel.halt` / `kernel.resume` 审计带 `client = web`、`device_id`、`role`、`remote_addr`。
- **`--api=false`**：只关闭本机控制 API，不影响远程按 `remote_settings` 启动；远程默认关闭，`remote_settings.enabled = 0`（或没有该行）时不监听、不占端口。
- **停机**：收尾最先 `remoteController.Close`（取消远程长流 → 停监听 → 等协程退出），之后才关闭本机控制 API，网关与存储随后关闭。
- 控制器的启停 / 热生效语义、失败处理与已知边界见 [本地存储](storage.md) 的“daemon 装配与热生效控制器（R3a-2）”要点；测试见 `kernel/cmd/duohelm/remotectl_test.go` 与 `e2e_remote_test.go`。

## 本机 RemoteAdminService（Issue #86 R3b）

远程网页管理的**本机管理面**：独立服务 `duohelm.kernel.v1.RemoteAdminService`（[`proto/duohelm/kernel/v1/remote_admin.proto`](../../proto/duohelm/kernel/v1/remote_admin.proto)），7 个 RPC：`Enable`、`Disable`、`GetRemoteStatus`、`CreatePairing`、`ListDevices`、`RevokeDevice`、`CreateConfirmCode`。它**不扩展** `KernelService`（`KernelService` 的方法与消息不变，`buf breaking` 无破坏）。
- **只挂在本机控制 API 上**：`Options.RemoteAdmin`（`RemoteAdminController` 接口）非 nil 时，`Serve` 把它挂在与 `KernelService` 同一个 mux 上，即**同一层 guard**（`Host` 回环白名单 → 带 `Origin` 一律 403 → Bearer Token）之后；`Options.RemoteAdmin == nil`（例如测试）时该路径 404。`HandlerOptions` **没有** `RemoteAdmin` 字段、`NewServiceHandler` 也不挂载它，所以远程 HTTPS 服务（`remote.Server`）在结构上拿不到这个服务：已认证的任何角色（含 `admin`）请求 `/api/duohelm.kernel.v1.RemoteAdminService/*` 都是 **404**（未认证是 401：认证先于路由），带本机 Bearer Token 也不会得到成功响应。测试：`TestNewServiceHandlerDoesNotServeRemoteAdmin`、`TestHandlerOptionsHasNoRemoteAdminField`（反射）、`TestRemoteAdminNotMountedWhenAbsent`、`TestRemoteAdminRequiresGuard`，以及真实 daemon + 真实 HTTPS 的 `TestRemoteAdminE2EFullFlowAndRemotePort404`。
- **依赖方向**：`api` 不能导入 `remote`（R16），所以只定义 `RemoteAdminController` 接口与值类型（`RemoteStatus`、`RemoteEnableRequest`、`RemotePairRequest` / `RemotePairResult`、`RemoteDevice`、`RemoteConfirmCode`、枚举 `RemoteRole` / `RemoteTLSMode`），由 daemon 的 `remoteAdminAdapter`（[`kernel/cmd/duohelm/remoteadmin.go`](../../kernel/cmd/duohelm/remoteadmin.go)）用 `remote.Store` 与 `remoteController` 实现。
- **参数校验**（在 handler 里、调用控制器之前，失败是 `InvalidArgument` 且不产生任何副作用）：`role` 必须是已知的 `readonly` / `ops` / `admin`（未设置或不认识的枚举值拒绝，不当作默认角色）；`CreatePairing` 的 `ttl_seconds` 在 `[0, 3600]`（0 = 默认 5 分钟）、`CreateConfirmCode` 在 `[0, 600]`（0 = 默认 2 分钟）；`listen_addr`、`device_id` 非空。适配器只会选 `auto_ca` 或 `files` 两种 TLS 模式（没有“明文 HTTP”选项），监听地址等字段格式由 `remote.Store` 在**落库之前**校验（不合规的配置不落库）。
- **错误映射**：`ErrNotFound` → `NotFound`；`ErrInvalidArgument` → `InvalidArgument`；`ErrRemoteNotRunning`（远程服务未运行时生成配对链接 / 确认码）与 `ErrRemoteApplyFailed`（配置已保存但监听器没有起来，如端口被占用、证书无效）→ `FailedPrecondition`；`ErrRemoteTooMany`（未兑换的配对链接 / 确认码达上限）→ `ResourceExhausted`；context 取消 / 超时 → `Canceled`（固定文案“操作已取消或超时”）；其余 → `Internal`，细节只进服务端日志、不回显给客户端。返回给客户端的错误说明经 `scrub`（即 `redactText(s, "")`）处理：只把控制字符替换为空格并按 512 字节（`maxGatewayErrorBytes`）截断，**不会**扫描或抹除任意“疑似密钥”；凭证不外泄靠下一条的 `RemoteCredential` 脱敏、错误文案的固定映射，以及不把凭证本身传入错误或日志来保证。
- **凭证不外泄**：配对链接与确认码是一次性凭证，用 `RemoteCredential` 类型承载——`String` / `GoString` / `Format` / `LogValue` / `MarshalText` 全部输出固定占位，只有 `Reveal` 能取出明文，且只写进**成功响应**。它们不进错误信息、不进日志、不进审计（审计只记设备名、角色、有效期与客户端类型，且 audit 本身还会脱敏含 `token` / `secret` 等子串的键）。`GetRemoteStatus` 的 `last_error` 同样只经 `scrub`（去控制字符并截断），不做密钥抹除。
- **与客户端取消脱钩**：写操作（`Enable` / `Disable` / `CreatePairing` / `RevokeDevice` / `CreateConfirmCode`）的 context 经 `detachedOpContext`（与网关写操作共用）派生：保留元数据与客户端类型、不随客户端断线取消、随 `Shutdown` 取消，并有 60 秒上限；这样 CLI 在监听器热切换途中 Ctrl+C 不会留下“配置已写、监听未收敛”的半成品。
- **审计**：`remote.enable` / `remote.disable` / `remote.revoke` 由 `remote.Store` 在写事务里记（`actor = user`，`client` 为 `cli` 等本机客户端类型，不会是 `web`）；新增 `remote.pair_link`（设备名、角色、`expires_at_ns`、`non_loopback`）与 `remote.confirm_code`（`expires_at_ns`）由适配器**先写审计、再交出凭证**：写不进审计就不把凭证交给调用方（Fail-Closed）。
- **热生效**：`Enable` = 校验 → `remote.Store.Enable` 落库 → `remoteController.Reconfigure` 让监听器收敛 → 返回状态；`Disable` 同理。第二步失败时配置已保存、监听器保持停止（Fail-Closed），返回 `FailedPrecondition`，再次 `Enable` 即可重试。
- **风险提示**：`Enable` / `GetRemoteStatus` 的 `warnings` 以**配置的**监听地址为准（启动失败时同样提示）：非回环监听提示“向网络暴露、只在可信网络使用、不要直连公网”；已启用但未监听提示去看 `last_error`；`CreatePairing` 另提示“链接是一次性凭证”，角色为 `admin` 时提示高危权限；监听通配地址（`0.0.0.0` / `::`）时配对链接的主机取 `allowed_hosts` 的第一项（缺端口补监听端口），没有则保留实际监听地址并提示替换。CLI 把这些提示写 stderr（见 [CLI 与 TUI 客户端](cli-tui.md)）。
- **已知边界**：桌面外壳的反向代理没有转发 `RemoteAdminService`（外壳只代理 `KernelService`），桌面里的前端因此按本机模式运行、没有远程管理入口（远程管理界面只在经 `remote.Server` 访问的网页端，见 [桌面外壳与主壳前端](desktop-shell.md)）；`Disable` / `RevokeDevice` 对已处于目标状态的对象幂等且不重复写审计；`GetRemoteStatus` 返回的自签 CA 是公钥证书（公开信息），不含私钥。

## 停机

`http.Server.Shutdown` 会等所有进行中的 handler 返回，包括长期不结束的服务端流，所以服务持有一个**流级 context**，所有流 handler 必须经 `Server.StreamContext(ctx)` 从它派生。`Server.Shutdown(ctx)` 的顺序固定为：

1. 取消流级 context，让进行中的流立即正常结束；
2. `http.Server.Shutdown(ctx)`；`ctx` 到期仍有 handler 未返回时强制 `Close`，返回的错误里含 `context.DeadlineExceeded`；
3. 删除状态文件（`apistate.Remove`，只删自己写的那一份）——**即使第 2 步超时也会执行**。

`Shutdown` 幂等：重复调用返回第一次的结果。daemon 在停机时**最先**调用它（之后不再接受客户端操作），并在停用插件与关闭 `store` 之前完成（见下文“daemon 中的装配（M3.3）”）。

测试覆盖“有活跃流时 `Shutdown` 迅速返回”两处：测试专用的阻塞流 handler（`blockingStream`，经 `StreamContext` 等待，覆盖 HTTP/1.1 与 h2c 两种连接）断言 `Shutdown` 远小于传入超时返回、流以正常结束收场、返回后 handler 计数归零；真实的 `WatchEvents` 流上（`TestShutdownWithActiveWatchEventsIsFast`）同样断言快速返回、流正常结束，并且 `Shutdown` 返回时全部订阅已 `Close`、全部心跳定时器已停止。

事件流的测试（`events_test.go`，用假事件源 `fakeEvents` 与可手动推进的假时钟 `fakeClock`，经真实回环服务与 Connect 客户端调用，离线、不依赖 `sleep`）覆盖：前缀校验与过滤函数的表驱动用例（含 `.` 边界、大写、空白、控制字符、非 ASCII）；非法前缀返回 `InvalidArgument` 且不触达事件源、不创建定时器、不回显前缀；三类已知事件的字段映射与 `seq`；不认识的 Topic 与 Payload 类型不符（字符串、指针、`nil`、别的类型）被丢弃且不占 `seq`、有日志；不认识的插件状态；九组前缀过滤组合；`Dropped` 增长时先发 `EventsDropped`（只报增量、事件被过滤或流空闲时同样触发）；假时钟下 29 秒不发、30 秒发 `Heartbeat`、心跳后重新计时、时钟大步前进只发一条；多条流各自的 `seq` 与订阅；客户端断开后订阅被 `Close`、定时器停止、handler 退出（HTTP/1.1 与 h2c）；事件源关闭后流正常结束；未鉴权请求不订阅；`HeartbeatInterval` 与 `EventBufferSize` 的契约取值。

写操作的测试（`write_test.go`，用同时实现四个执行方接口的假实现 `fakeWriter`，经真实回环服务与 Connect 客户端调用，离线、不依赖 `sleep`）覆盖：启动 / 停止 / 暂停的成功路径与响应快照（`StartPlugin` / `StopPlugin` 的 `disabled` 由服务端覆盖）；停用列表保存时排序去重；`StartPlugin` 移出列表、`ErrNotStarted` 保留列表且带 `Status.Reason`、`ErrAlreadyRunning` 不改列表；`StopPlugin` 幂等（第二次不写配置不写审计）、“已 off 但不在列表”只补加入、“在列表但在运行”只停止；`NotFound` / `FailedPrecondition` / `Internal` / `InvalidArgument` / `Canceled` 的完整错误映射且响应不含底层错误文本；读取停用列表失败时不执行插件操作；持久化失败与审计失败的提示、状态不回滚、重试可补救；客户端在操作进行中取消后停用列表仍被保存；审计的 `actor` / `action` / `name` / `plugin_id` / `client`（`tui` / `desktop` / 缺失与伪造值为 `unknown`）；失败与幂等不写审计；`Halt` / `Resume` 的转发参数、`reason` 的 256 字节边界（含多字节字符）与控制字符（换行、回车、制表符、NUL、ESC、DEL、C1）拒绝、控制器错误映射（含 `ErrInvalidArgument`）、未鉴权无副作用；以及多 goroutine 并发启停**不同插件**（48 个，最终列表完整、无丢更新）与**同一插件**（多轮，“在停用列表”与“状态为 off”一致）。并发用例在 Windows 本机只能跑普通模式，`-race` 须在 Linux / macOS 上运行。

只读查询的测试（`query_test.go`，用假数据来源，经真实回环服务与 Connect 客户端调用，离线、不依赖 `sleep`）覆盖：`PluginState` 六个已知值与未知值的映射；`ListPlugins` 乱序来源按 `name` 排序且不改动来源切片；`ListTasks` 按 `id` 排序、`next_run_ns` 在未启用 / 为空 / 非正时留空；`ListTaskRuns` 与 `ListAudit` 的 `limit` 默认值、上下边界与越界（不截断）、`after_seq` 为负、降序时忽略 `after_seq`；`NotFound` / `InvalidArgument` / `Internal` / `Canceled` 的错误映射且响应不含底层错误文本；来源返回超过 `limit` 条按 `Internal`；`VerifyAudit` 的 `valid = false` 正常响应与 I/O 错误；`GetHalt`；全部只读 RPC 缺 Token 时为 `Unauthenticated`。存储侧 `audit/list_test.go` 与 `scheduler/store_test.go` 覆盖升降序、翻页、`limit` 边界、非法参数、只读不改链、`ctx` 取消与损坏行 fail-closed。

## 重要约束

- **Token 只出现在状态文件与请求头里**：不得出现在日志、错误信息、审计 payload、panic 信息、`--json` 输出或测试失败输出中。本包的日志只记录远端地址、路径与拒绝原因类别；测试用捕获的 `slog` 输出断言对的 Token 与错的 Token 都不会出现。
- **回环 + Token + Host / Origin 三层**：只监听回环不足以防止本机浏览器页面通过 DNS 重绑定或跨源请求访问，所以 Host 与 Origin 校验是必需的；任何一层都不能因为“另一层已经够了”而省略。
- **时间可注入**：非测试代码不得直接调用 `time.Now` / `time.After` 等（`guard_test.go` 机械检查，`clock.go` 整文件豁免）。
- **写操作不回滚已生效的状态**：插件已完成的启停、急停变化不会因为随后的持久化或审计失败被撤销，而是返回明确说明“已生效但某步失败”的错误；失败与幂等空操作不写审计。
- **读取失败是未知，不是空**：所有只读 RPC 在数据来源返回错误时都报错（`CodeInternal` / `CodeCanceled`），不返回空列表或 `valid = true`；链校验失败不属于读取失败，是 `valid = false` 的正常响应。
- **没有客户端专属后门**：所有客户端走同一个 `KernelService`；客户端类型只用于审计与展示。
- **单包**：`kernel/internal/api` 不建子包（R16）。
- **`NewServiceHandler` 绝不自带鉴权**：它的使用者必须自己在前面做 Host / Origin / 会话认证；元数据合并时服务端字段不可被覆盖。

## 失败与兼容行为

- **启动失败**：监听、Token 生成、状态文件写入任何一步失败都返回错误，不留下监听端口或状态文件；daemon 据此拒绝整个 daemon 启动（已启动的插件、调度器等经同一条收尾路径停用，并写 `kernel.stop`）；要不要控制 API 由 `--api=false` 显式决定，不会静默降级。
- **服务循环异常退出**：记录日志，`Server.Done()` 关闭、`Server.Err()` 给出原因；不会自动重启。
- **内核崩溃**：遗留的 `api.json` 仍可被 `Read` 读出（`Read` 不检查 `pid` 是否存活）；客户端连接失败时应报“内核未响应”，并可提示状态文件可能是陈旧的。新实例启动时 `Write` 会原子覆盖它。
- **版本兼容**：`api.json` 的 `version` 与 `GetStatus` 的 `api_version` 都是整数常量 `1`；不兼容变更时提升它们，旧客户端读到不认识的版本按 Fail-Closed 拒绝连接。

## 已知限制

- 只有一个会话 Token，没有按客户端区分的凭据；同机其他能读取状态文件的同用户进程都能调用 API。POSIX 靠 `0600` 的状态文件与 `0700` 的数据目录；Windows 靠 NTFS DACL：`Write` 给状态文件设置仅本人 + `SYSTEM` 的受保护 DACL，`Read` 对已打开的句柄校验实际生效的 DACL，过宽即 `ErrInvalid`（数据目录自身的私有化由 `store` 负责）。
- Windows 上读者打开 `api.json` 期间，`Write` 的重命名与 `Remove` 的删除会遇到共享冲突：两者都有界重试（5 秒），读者一直不放手才返回错误，不会静默覆盖。真正的权限错误与共享冲突同为 `ERROR_ACCESS_DENIED`，因此也要等满上限才报出。
- Windows 上重命名或删除 `api.json` 的瞬间，单次 `Read` 仍可能偶发共享冲突并返回普通错误（不是 `ErrNotRunning` / `ErrInvalid`），`Read` 自身不重试：`daemonctl` 等待就绪时会继续轮询，但它的首次探测会返回“内核状态未知”，CLI 会直接报错，重新执行即可。
- 不提供 TLS（监听只在回环上）；h2c 只支持先验知识方式，不支持 HTTP/1.1 `Upgrade: h2c`。
- 不限制并发连接数与单个客户端的请求速率。
- `WatchEvents` 的真实事件源（`eventAdapter`）在总线订阅之外多一层缓冲（转发协程加一个容量 256 的通道），所以订阅者来不及读时先在这一层积压，积压满之后总线才开始丢弃；丢弃计数仍取自总线订阅，`EventsDropped` 因此可能晚于“实际开始积压”出现。
- 事件流不支持断线续传，也没有“订阅已建立”的确认消息（服务端到第一条消息才写响应头）：客户端先取快照再订阅时，两者之间发生的事件会丢；先订阅再取快照也做不到无缝，因为订阅是否建立无从得知。客户端应把事件当作刷新触发器，在重连、`EventsDropped` 与关键操作之后重新取快照。若要消除这个窗口，需要在契约里加入“订阅就绪”的约定（例如流建立后立即发一条 `Heartbeat`），属契约语义变更，不在 M3.2d 范围内。
- `EventsDropped` 是保守信号：丢弃发生在前缀过滤之前，被丢的事件可能与本流的前缀无关。
- 停用列表的内存副本（`ListPlugins` 与 `Plugin` 用它填 `disabled`，因为它们必须是内存读取）只在 `SaveDisabled` 成功之后更新；`LoadDisabled` 每次读 `config`。持久化失败时两者暂时不一致，与下条同口径，由客户端重试修复。
- 插件操作串行化在一把进程内互斥锁上，只在单个内核进程内有效（数据目录单实例锁保证只有一个内核）；`StartPlugin` 在锁内调用 `PluginController.Start`，若适配器的 `Start` 长时间阻塞，会阻塞其他插件的启停。
- 停用列表保存失败时，内存里的插件状态与持久化的列表会暂时不一致（见上文“持久化失败”），内核不会自动重试，由客户端重试修复。
- `ListTasks` 与 `GetStatus` 的任务数量每次都 `scheduler.Store.List` 读库并解码全部任务规格，任务很多时开销与任务数成正比；任何一个任务规格损坏都会让这两个 RPC 报 `CodeInternal`（读取失败是未知，不当作少一个任务）。平台阶段任务数量级很小，不做缓存。
- `ListAudit` 的升序翻页依赖调用方带回上一页最后一条的 `seq`；两次请求之间链只追加不删除，所以不会重复或漏记录，但降序的“最新 N 条”在两次请求之间可能已不是最新。
- `VerifyAudit` 与 `audit.Verify` 一样发现不了链尾被整体截断（需外部锚点，见 [本地存储](storage.md)），并且校验整条链的耗时与链长成正比；本接口不限速。
- 网关写操作的事件顺序不保证：`PairGateway` 返回时网关通常还在 `reconciling`，上线（`online`）经 `gateway.state` 事件或再次 `ListGateways` 获知；`UnpairGateway` 返回时连接已关闭，但 `gateway.state` 事件至多一次，可能丢。急停同步经事件总线转发，事件被丢时最长延迟一个心跳间隔（5 秒）自愈。
- `PairGateway` 在网关接受配对后、内核持久化前崩溃（或持久化失败）时，网关侧的配对码已作废而内核没有记录，需在网关本机 unpair 后重新配对（`ErrGatewayPairPersist` 的说明已这样提示）。

## 验证命令

```sh
go test ./kernel/apistate ./kernel/internal/api ./kernel/internal/audit ./kernel/internal/scheduler ./kernel/cmd/duohelm ./kernel/archtest   # kernel/cmd/duohelm 含 sim-echo 端到端，先 task py:sync-plugins
go vet ./kernel/apistate ./kernel/internal/api ./kernel/internal/audit ./kernel/internal/scheduler ./kernel/cmd/duohelm
node scripts/check-repo-guards.mjs
```

涉及并发、流或定时器的改动在 Linux / macOS 上另跑 `CGO_ENABLED=1 go test -race ./kernel/internal/api ./kernel/cmd/duohelm`（Windows 本机没有 cgo 工具链，见 [LESSONS.md](../../LESSONS.md)）。
