# 跨机网关（独立网关协议层，模拟版）

本文记录 DuoHelm 跨机网关协议层（[Issue #85](https://github.com/xiaoapple0/DuoHelm/issues/85)）当前的职责边界、单一真相源、主运行时路径、状态转换、重要约束与验证命令。它覆盖三部分：独立网关宿主 `duohelm-gateway`（`gateway/`）、内核侧网关客户端（`kernel/internal/gatewayclient`）与两端共用的密码学原语（`internal/gwcrypto`）；本机管理面、控制 API 与 CLI 的接线只在“单一真相源”一节列出入口，细节以各自的设计参考为准。

**范围声明（平台阶段）**：协议层与网关宿主用平台阶段的模拟插件 `sim-echo`（`duohelm.plugin.v1` + `duohelm.echo.v1`）验证，**仍然没有任何业务功能**——QMT / 券商交易接口、真实订单模型、资金持仓对账与风控规则，以及真实 QMT 插件装入网关，都属后续业务阶段，不在本阶段交付。决策记录见 [平台技术选型决策记录](../decisions/platform-tech-stack.md) 的“跨机网关协议”一行（已定，模拟版已落地）。

## 职责与边界

为什么需要独立网关：部分未来插件原生只支持单一操作系统（例如某交易接口只支持 Windows）。网关宿主部署在支持该插件的主机上，内核经统一的网关协议与它通信；同一个插件在本地运行和装进网关时，对内核暴露的 gRPC 契约完全一致。

| 角色 | 职责 | 不负责 |
| --- | --- | --- |
| 内核网关客户端 `gatewayclient` | **主动连接**网关；配对与持久化已配对网关；5 秒双向心跳；断线 / 超时即 Fail-Closed；重连后强制状态核对与急停同步；发布 `gateway.state` 事件 | 不监听任何端口（内核常在 NAT 后，无需开放入站端口）；不决定业务调用的内容；不托管网关上的插件 |
| 网关宿主 `duohelm-gateway` | 监听 mTLS 端口；一次性配对码与单内核约束；心跳超时进入失联保护；在内核之外独立执行兜底防线（方法白名单、每分钟频次上限、本地“禁止执行”开关）；转发到托管插件；本机回环管理面 | 不提供网页管理界面（只经本机 CLI 管理）；不做平台中继；一个网关同时只配对一个内核 |
| 密码学原语 `gwcrypto` | ECDSA P-256 自签 CA 与端实体证书、叶证书 SHA-256 指纹固定的 TLS 1.3 双向认证配置、一次性配对码 | 不读写磁盘、不拨号、不监听、不持有配对会话状态 |

关键设计事实：

- **连接方向固定为“内核主动连接网关”**。网关常部署在地址固定的主机，内核常在 NAT 后。
- **证书指纹固定，不使用系统根证书池**。身份由叶证书的 SHA-256 指纹决定（规范写法为 64 位小写十六进制），双方在配对时固定对方指纹；之后所有通信强制 mTLS，只信任已固定的指纹。
- **跨机通道直接复用本地插件契约**：`GatewayControlService`（配对、心跳、安全同步、状态查询）与 `PluginLifecycle`、`EchoService` 共用同一条 mTLS gRPC 连接；`GatewayAdminService` 只挂在网关本机回环管理监听器上，**绝不**挂在跨机端口。
- **网关托管的插件不进入内核的插件列表**：不出现在 `ListPlugins`、卡片墙与插件急停计数里，只经 `gatewayclient` 与探针 P6 调用（统一纳管属业务阶段）。
- **跨公网不提供中继**：对非回环且非私网地址，CLI 给出使用 WireGuard / Tailscale 等虚拟内网的安全提示。
- **出站只经 `internal/egress`**：内核连接网关必须拨非回环地址，而 [`internal/netguard`](../../internal/netguard/netguard.go) 只允许回环且不放宽，所以 `gatewayclient` 经显式白名单入口 [`internal/egress`](../../internal/egress/egress.go)（白名单取自 `gateway_peers.addr` 与正在进行的 `Pair` 目标），不得直接调用 `net.Dial*`。

## 单一真相源

| 内容 | 位置 |
| --- | --- |
| 跨机控制契约 `GatewayControlService`（`Pair`、`Heartbeat`、`SyncSafetyState`、`GetGatewayStatus`）与本机管理契约 `GatewayAdminService`；错误码约定、`gateway_id` 格式、演进规则 | [`proto/duohelm/gateway/v1/gateway.proto`](../../proto/duohelm/gateway/v1/gateway.proto)（生成物 `gen/go/duohelm/gateway/v1/`、`gen/python/`，只能经 `task generate` 更新） |
| 证书、指纹固定与配对码原语：`GenerateIdentity`、`CertFingerprintSHA256` / `ParseFingerprint`、`NewPinnedClientTLSConfig` / `NewPinnedServerTLSConfig`（含可选客户端证书模式）、`GeneratePairingCode` / `ParsePairingCode` / `VerifyPairingCode` | [`internal/gwcrypto`](../../internal/gwcrypto/doc.go)（[`identity.go`](../../internal/gwcrypto/identity.go)、[`tlsconfig.go`](../../internal/gwcrypto/tlsconfig.go)、[`pairing.go`](../../internal/gwcrypto/pairing.go)、[`fingerprint.go`](../../internal/gwcrypto/fingerprint.go)） |
| 显式非回环出站入口 | [`internal/egress`](../../internal/egress/egress.go) |
| 网关私有数据目录与持久化（`identity.json`、`peers.json`、`guard.json`） | [`gateway/internal/state`](../../gateway/internal/state/doc.go) |
| 配对码会话、单内核约束与跨机监听器认证（拦截器：未命中白名单的连接只能调 `Pair`） | [`gateway/internal/auth`](../../gateway/internal/auth/doc.go)（[`pairing.go`](../../gateway/internal/auth/pairing.go)、[`interceptor.go`](../../gateway/internal/auth/interceptor.go)） |
| 兜底防线：方法白名单、每分钟频次上限、本地“禁止执行”开关，`Check` 的裁决顺序，`Lower` 只允许调低 | [`gateway/internal/guard`](../../gateway/internal/guard/doc.go) |
| 失联保护 / 急停安全状态机 `Safety` 与 gRPC 服务端 `Server`（拦截链、转发层、`Backend` 接口、进程内 `EchoBackend`） | [`gateway/internal/server`](../../gateway/internal/server/doc.go)（[`safety.go`](../../gateway/internal/server/safety.go)、[`server.go`](../../gateway/internal/server/server.go)、[`proxy.go`](../../gateway/internal/server/proxy.go)） |
| 本机回环管理服务与状态文件 `gateway-api.json` | [`gateway/internal/admin`](../../gateway/internal/admin/doc.go)（文件格式复用 [`kernel/apistate`](../../kernel/apistate) 的 `WriteFile` / `ReadFile` / `RemoveFile`） |
| 真实托管 `sim-echo` 子进程的最小插件宿主 | [`gateway/internal/host`](../../gateway/internal/host/doc.go) |
| 网关 CLI 与 `serve` 装配 | [`gateway/cmd/duohelm-gateway`](../../gateway/cmd/duohelm-gateway/main.go)（[`cli.go`](../../gateway/cmd/duohelm-gateway/cli.go)、[`serve.go`](../../gateway/cmd/duohelm-gateway/serve.go)、[`commands.go`](../../gateway/cmd/duohelm-gateway/commands.go)） |
| 内核侧已配对网关持久化 `PeerStore`（表 `gateway_peers`，迁移 `0050_gateway.sql`；客户端私钥只存密钥库 `gw.key.<gateway_id>`） | [`kernel/internal/gatewayclient/store.go`](../../kernel/internal/gatewayclient/store.go)、[`0050_gateway.sql`](../../kernel/internal/store/migrations/0050_gateway.sql)；表结构与一致性见 [本地存储](storage.md) |
| 内核侧 `Manager` / `Client`、配对流程、心跳会话、状态枚举与 `gateway.state` 事件 | [`kernel/internal/gatewayclient`](../../kernel/internal/gatewayclient/doc.go)（[`manager.go`](../../kernel/internal/gatewayclient/manager.go)、[`pair.go`](../../kernel/internal/gatewayclient/pair.go)、[`session.go`](../../kernel/internal/gatewayclient/session.go)、[`state.go`](../../kernel/internal/gatewayclient/state.go)） |
| 控制 API 三个网关 RPC、`GatewayController` 接口与事件映射；daemon 装配与急停转发 | [控制 API](control-api.md)；[`kernel/internal/api`](../../kernel/internal/api)、[`kernel/cmd/duohelm/gateway.go`](../../kernel/cmd/duohelm/gateway.go) |
| CLI `duohelm gateway list / pair / unpair` | [`kernel/cli/gateway.go`](../../kernel/cli/gateway.go)；总体见 [CLI 与 TUI 客户端](cli-tui.md) |
| 依赖方向规则 R24–R30 | [`kernel/archtest/rules_test.go`](../../kernel/archtest/rules_test.go)（`importRules`；规则说明见 [`doc.go`](../../kernel/archtest/doc.go)） |
| 探针 P6（模拟版）与三平台实测结论 | [`probes/p6-gateway-sim`](../../probes/p6-gateway-sim/README.md)、手动工作流 [`probe-p6.yml`](../../.github/workflows/probe-p6.yml) |

## 主运行时路径

### 配对

1. 网关主机上执行 `duohelm-gateway serve --listen <host:port> [--plugin-dir <插件目录>]`：首次启动生成自签 CA 与服务端证书并持久化；`gateway_id` 固定为服务端叶证书 SHA-256 指纹前 16 字节的小写十六进制（32 个字符），满足密钥库条目 id 约束。
2. 同一台机器上执行 `duohelm-gateway pair [--ttl 5m]`：经 `gateway-api.json` 找到本机管理服务，生成一次性配对码。配对码默认 5 分钟有效，内嵌服务端叶证书指纹的前 10 字节与校验位；已配对一个内核时拒绝生成，须先 `unpair`。
3. 内核侧 `duohelm gateway pair --name … --addr … --code … [--fingerprint …]`：所有本地校验（含“给定的完整指纹必须与配对码内嵌前缀一致”）先于联网；经 `egress`（白名单为本次地址）发起临时 TLS 连接，**握手中出示本内核新生成的客户端证书**，并强制校验服务端指纹前缀——冒名服务端收不到配对码；握手通过后调用 `GatewayControlService.Pair`。
4. 网关以握手里的客户端证书为准（请求体不接受另给的证书），校验配对码后把客户端叶证书指纹**原子持久化**到白名单并作废配对码，返回 `gateway_id`、完整服务端指纹与 CA 证书。
5. 内核校验响应里的指纹与 `gateway_id` 与握手所见一致，再由 `PeerStore.SavePeer` 先写私钥到密钥库、再在同一写事务里写 `gateway_peers` 与 `gateway.pair` 审计；之后启动该网关的常驻连接。

配对码、客户端私钥与 Token 是敏感值：类型自带屏蔽，不进入日志、审计、事件、错误信息与 `--json` 输出；配对码无效 / 过期 / 已用 / 已锁定对客户端使用同一条错误信息（连续 5 次失败整体作废）。

### 常驻连接、心跳与对账

对每个已启用的已配对网关，内核维持一个常驻会话（[`session.go`](../../kernel/internal/gatewayclient/session.go)）：

1. 经 `egress` 建立 mTLS + 指纹固定连接，状态为 `reconciling`（仍拒绝转发）。
2. 建立 `Heartbeat` 双向流并发出 `seq=1` 的 Ping；收到第一条 Pong（证明网关已登记这条流）后，发起 `SyncSafetyState`：携带发送瞬间的全局急停状态与随机 `reconcile_nonce`。
3. 同步确认——nonce 原样回显、网关确认的 `halted` 与所发送的一致、`isolated` 为 `false`——且确认没有过期（同步在途期间急停状态变化过则先补推最新状态）后才切到 `online` 并发布事件。
4. `online` 期间每 5 秒一条 Ping。超过 15 秒没有 Pong、流断开、Pong 的 `seq` 不是“已发出且严格递增”、Pong 缺少安全状态或报告 `isolated=true`、任何一次同步失败，一律 Fail-Closed：**先**把状态置为 `offline`（此后 `Client.Conn` 立即返回满足 `errors.Is(err, ErrGatewayOffline)` 的错误）并发布事件，再关闭连接、取消在途调用，随后按指数退避（1 秒起每次翻倍、上限 30 秒，到达 `online` 后重置）重连并重新走 1–3。
5. 全局急停状态变化时 daemon 调用 `Manager.HaltChanged`，每个已建连网关的会话立即推送 `SyncSafetyState`；推送失败按失联处理。离线网关不推送，重连对账时带上当时的急停状态。推送次数不等于急停变化次数，同一状态可能重复推送；每次推送都携带发送瞬间的最新状态；网关必须幂等处理，不得用推送次数推断急停变化次数。

时间全部可注入（心跳节拍、超时、退避与时钟读数），测试不靠真实 `sleep`。

### 网关侧转发与裁决

拦截链固定为 **认证 → `Safety.Admit` 裁决 → 处理器**。只有 `GatewayControlService` 的四个方法按完整方法名精确豁免裁决（它们是解除失联保护的途径），其余一切调用——含已知服务上的未知方法、`duohelm.gateway.*` 下的任何方法——都先裁决。裁决顺序固定：

1. **失联保护**（`Isolated`）：返回 `Unavailable`；
2. **内核急停**（`Halted`）：返回 `FailedPrecondition`；
3. **`guard`**：本地“禁止执行”开关打开返回 `FailedPrecondition`；方法不在白名单或超过每分钟上限返回 `PermissionDenied`。

转发层不解析消息、只透传字节；`duohelm.gateway.*` 命名空间永不转发；后端错误只保留 gRPC 状态码、信息换成固定文本。裁决只在调用开始时进行，已转发的长流不会被中途打断。

## 状态转换

### 内核侧网关状态（`gatewayclient.State`）

| 状态 | 含义 | 转入 | 转出 |
| --- | --- | --- | --- |
| `locked` | 密钥库不可用（`--secrets-backend none` 或锁定态），读不到私钥：不连接，配对与连接均 Fail-Closed | 启动 / 密钥库锁定 | 密钥库解锁（`Manager.Unlock` / `WatchUnlock`；daemon 以 `--secrets-deferred-unlock` 启动时由 `secrets.lock_state` 事件触发 `Manager.Unlock`）后自动尝试连接 |
| `offline` | 未连接或已 Fail-Closed：拒绝一切转发，返回 `ErrGatewayOffline` | 心跳超时、流断开、同步失败、被停用 | 退避重连建连成功 → `reconciling` |
| `reconciling` | 已建连、未完成对账与急停同步：仍拒绝转发 | 建连成功 | 同步确认且最新 → `online`；任何失败 → `offline` |
| `online` | 已对账，转发放行 | 同步确认 | 任何失联条件 → `offline` |

每次变化在事件总线发布 `gateway.state`（至多一次、不保证送达；可靠状态请读 `Client.State`），控制 API 映射为 `Event.gateway_state_changed`。

### 网关侧安全状态（`server.Safety`）

三个相互独立的标志，任何一个成立网关都拒绝转发：

| 标志 | 初始值 | 置真 | 置假 |
| --- | --- | --- | --- |
| `Isolated`（失联保护） | `true` | 心跳超时（默认 15 秒，`--heartbeat-timeout` 可配）、流关闭或被新流取代、`unpair` 断开 | 已配对内核先建立心跳流，且在这条流存活期间完成一次 `SyncSafetyState` |
| `Halted`（内核急停） | `false` | 最近一次同步的内核急停状态为真 | 内核同步 `halted=false` |
| `ExecutionDisabled`（本地禁止执行） | 持久化值（默认 `false`） | 本机 `disable-execution`（持久化成功才算生效） | 本机 `enable-execution` |

要点：超时由读路径按注入时钟惰性判定并**锁存**——一旦某条流超时，它永久失效，迟到的心跳不能复活它，内核必须重建心跳流并重新同步；同一时刻只有一条有效心跳流（平台阶段单内核），新流取代旧流且旧流之后的心跳与关闭都不再生效；心跳间隔为负（时钟回拨）按超时处理。

## 重要约束

- **Fail-Closed 贯穿两端**：内核侧断线即离线并拒发；网关侧失联即拒收（含网络恢复前积压的请求）；重连后在 `SyncSafetyState` 确认之前两端都不恢复转发。网络中断时内核的急停指令送不到，**失联保护就是网关侧的急停**。
- **读取、解析或校验失败是“未知”而不是“空”**：网关 `state` 文件存在但不可信（权限过宽、格式不符、字段缺失或多余、证书与私钥不匹配）一律返回错误，绝不静默重新生成身份、清空白名单或恢复默认限额；`gateway_peers` 行不合法返回 `ErrCorruptPeer`，不当作“没有网关”。
- **私钥只在密钥库 / 受保护文件里**：内核客户端私钥（PKCS#8 PEM，约 240 字节，低于 `secrets` 单条目 2560 字节上限）只存密钥库，严禁明文写入 SQLite 或配置文件；网关的数据目录 POSIX 上恰为 `0700`（属主为当前用户）、文件 `0600`，Windows 上经 `internal/winacl` 创建与校验受保护 DACL；符号链接 / 目录联接 / 过宽权限一律拒绝且不自动改权限。
- **限额只允许调低**：`SetGuard` 放宽返回 `InvalidArgument`；要放宽只能在网关主机上本地修改配置文件后重启。本地“禁止执行”开关持久化，网关重启后保持；与内核急停相互独立。
- **本机管理面的安全模型**：只监听 `127.0.0.1` 随机端口；最外层中间件顺序固定 Host → Origin → Bearer 鉴权，Token 每次启动轮换并经常量时间比较；`gateway-api.json` 经 `kernel/apistate` 的原子写与 Fail-Closed 读取，POSIX `0600` / Windows 受保护 DACL。
- **自更新**：`duohelm-gateway update check|apply`（Issue #87 P8.2c，组件名 `duohelm-gateway`，共用 `internal/updatecli`）。网关没有停机接口也没有审计链，所以 `apply` 不替它停机：数据目录下的状态文件指向的管理地址仍有网关在监听时中止更新，不替换任何文件；状态文件存在但不可信（损坏、权限过宽、不是普通文件）或读取失败时同样 Fail-Closed 中止（只有状态文件不存在，或其管理地址已无人监听，才视为没有运行；判定与 `serve` 启动前宽松的 `checkNotRunning` 不同）；这是尽力而为的检查而不是锁，挡不住另一个数据目录下的网关，也挡不住检查之后才启动的网关（Windows 上替换运行中的二进制会失败并回滚）。
- **单内核**：平台阶段一个网关同时只配对一个内核；第二次配对须先在网关本机 `unpair`（多内核语义属后续阶段）。
- **证书到期**：叶证书默认有效期 10 年；固定的是叶证书指纹，过期后只能重新配对；到期前 30 天由使用方发布告警（续期流程属后续阶段）。
- **纯 Go、无 CGO**：只用标准库 `crypto/*`，`CGO_ENABLED=0 go build ./kernel/... ./gateway/...` 必须通过。
- **插件 `.venv` 需预先准备**：`--plugin-dir` 指向的插件须已 `uv sync --frozen`，缺失是明确的启动错误，**不会**悄悄退回进程内回声后端；平台阶段宿主不自动重启插件，需要恢复时重启网关。
- **控制 API 的角色表**：`PairGateway` / `UnpairGateway` 属高危操作；#86 的远程角色表合入后须登记为管理员且需二次验证（`ListGateways` 为只读）。

### 依赖方向守卫（`archtest` R24–R30）

| 规则 | 约束 |
| --- | --- |
| R2 / R3（既有） | `gateway` 不得依赖 `kernel/internal`；根 `internal` 不得依赖 `kernel`、`gateway`。所以两端共用的代码只能放根 `internal`（如 `gwcrypto`、`egress`）、生成契约 `gen/go` 与 `kernel/apistate` |
| R24 | 只有 `kernel/internal/gatewayclient` 与 `internal/update`（含各自测试文件）可以直接导入 `internal/egress` |
| R25 | `internal/gwcrypto`（含子包与测试文件）只依赖标准库与根 `internal` 的其他包（目前只有 `netguard`、`testsandbox`），不得依赖第三方库、`import "C"`（CGO）、生成契约 `gen`，或 `internal` 之外的任何项目内包（`web`、`desktop`、`kernel`、`gateway`、`probes` 与将来新增的顶层包；以“标准库 + 根 `internal`”白名单表达，Fail-Closed，导入 `kernel` / `gateway` / `probes` 时与 R3 / R4 同时报告） |
| R26 | `kernel/internal/gatewayclient` 只依赖 `store`、`audit`、`secrets`、`eventbus` 与 `egress`、`gwcrypto`、生成契约；不得直接依赖 `config`、`scheduler`、`halt`、`api`、`manifest`、`supervisor`、`proctree`、`pluginipc` 与 `kernel/cli`、`kernel/tui`、`kernel/client` |
| R27 | 只有 `kernel/cmd/duohelm`（精确匹配，不含子包）与 `gatewayclient` 自身可以直接导入 `gatewayclient`——网关客户端只在 daemon 里汇合 |
| R28 | `kernel` 的任何包（含传递依赖）不得依赖 `gateway`（R2 的反方向：内核进程不链接网关实现，网关的兜底防线保持独立） |
| R29 | 网关内只有 `gateway/internal/host`（含子包）可以直接依赖 `internal/proctree` 与 `internal/pluginipc`（内核侧对应的收口是 R8） |
| R30 | 网关内部分层：`state` ← `auth`、`guard` ← `server` ← `admin`，`host` 是叶子（不依赖也不被 `state`、`auth`、`guard`、`server`、`admin` 依赖，只经 `server.Backend` 的结构化接口由 `serve` 装配对接） |

每条规则都有只触发它自己的反例测试；R27 的禁止目标目录若被改名或搬走，由 `TestGatewayclientRuleTargetExists` 判失败，避免规则静默失效。独立模块 `desktop/` 不在根模块扫描内，R24 由 `desktop_test.go` 单独施加，其余规则对 `desktop/` 无需重复（它不得依赖 `kernel/internal`，见 [桌面外壳](desktop-shell.md)）。

## 失败与兼容行为

| 场景 | 行为 |
| --- | --- |
| 密钥库不可用（`--secrets-backend none` / 锁定） | 网关状态为 `locked`，配对与连接 Fail-Closed 报错并提示先配置密钥库；`ListPeers` / `GetPeer` 只读公开信息，不受影响 |
| 配对时服务端指纹与配对码内嵌前缀（或另给的完整指纹）不一致 | 在联网前或握手阶段被拒，配对码不被消耗 |
| 已配对内核的客户端证书被篡改（指纹改变）/ 陌生客户端证书 | TLS 握手阶段被网关拒绝（无有效配对会话时），或只能调 `Pair`（有配对会话时），其余方法一律 `Unauthenticated` |
| `unpair` | 作废未使用的配对码、清空白名单、立即断开已建立的跨机连接，网关进入失联保护；幂等 |
| 写表失败 | `SavePeer` 回滚删除刚写入的私钥；`DeletePeer` 在提交后删私钥失败时，网关已解除配对，错误满足 `ErrKeyCleanup`，残留私钥条目无人引用 |
| 契约演进 | `gateway.proto` 只追加字段、不改号、不复用号、不删字段，`buf breaking` 机械强制；服务名与方法名一经发布即固定 |
| 非回环地址 | 允许；非回环且非私网地址在 CLI 输出安全提示（推荐 WireGuard / Tailscale）。回环测试通过**不能**证明跨机可用，非回环出站由 `internal/egress` 的单测（注入底层拨号）覆盖 |

## 探针 P6 实测结论（模拟版）

[探针 P6](../../probes/p6-gateway-sim/README.md) 用真实编译的 `duohelm`、`duohelm-gateway` 与由网关真实托管的 `sim-echo`，经进程内 TCP 代理（50ms 往返延迟、彻底断网与恢复）逐项验证七个场景：一次性配对与重用被拒、篡改证书 / 错误指纹被 mTLS 拒绝、经网关调用 `sim-echo`（一元与双向流）、断网后 15 秒内双端 Fail-Closed / 失联保护且积压请求被拒、恢复后自动重连对账与急停下发、本地开关 / 限额 / 内核 `halt` 阻断转发、无残留进程。

2026-12-18 手动工作流在 `ubuntu-latest`、`macos-latest`、`windows-latest` 三平台**全部通过**（[运行 50194361254](https://github.com/xiaoapple0/DuoHelm/actions/runs/50194361254)），Maintainer 已确认（门禁 `P6` 放行），数值见探针 README 的“实测结论”。探针不覆盖：静默丢包 / 黑洞式断网（心跳超时由两端可注入时钟的单元测试覆盖）、非回环网络（由 `egress` 单测覆盖）与真实 QMT 等业务插件装入网关（属后续业务阶段）。

## 验证命令

```sh
# 密码学原语、网关宿主、内核客户端与依赖方向守卫（离线，测试均在 testsandbox 沙箱里运行）
go test ./internal/gwcrypto/... ./internal/egress/... ./gateway/... ./kernel/internal/gatewayclient/... ./kernel/archtest/...
# 控制 API 与 daemon 装配、真实 duohelm daemon + 真实 duohelm-gateway 的端到端
go test ./kernel/internal/api/... ./kernel/cmd/duohelm/... ./kernel/cli/...
# 契约
task buf:lint && task buf:breaking && task generate:check
# 无 CGO 构建
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
# 探针 P6 的离线单测；完整七个场景（需先 task py:sync-plugins 准备 sim-echo 的 .venv）
cd probes/p6-gateway-sim && go test ./... && P6_E2E=1 go test -run EndToEnd -v ./...
```

涉及 goroutine、心跳与重连的改动在 Linux / macOS 另跑 `CGO_ENABLED=1 go test -race ./...`（CI 在这两个平台运行，Windows 暂不运行）；三平台实测用手动工作流 `probe-p6.yml`（`gh workflow run probe-p6.yml`）。
