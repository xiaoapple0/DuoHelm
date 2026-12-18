# 子系统设计参考（Subsystem Design References）

本目录记录 DuoHelm 各核心子系统的**当前职责边界、单一真相源（Source of Truth）、主运行时路径、状态转换、约束与验证命令**。修改任何子系统前，先从下表找到对应参考文档，并跟随其中的源码链接核实当前实现。

| 子系统 | 设计参考 |
| --- | --- |
| Agent 自动化开发治理、演进闭环与仓库级机械守卫 | [Agent 自动化开发与守卫体系](agent-workflow.md) |
| 本地存储（数据目录、SQLite WAL 与 PRAGMA、唯一写事务入口 `WithWriteTx`、自研迁移器与编号分配、数据目录单实例锁、审计日志的表结构 / 哈希链定义 / payload 脱敏 / `Append`·`AppendTx` / 链校验 `Verify` 与链尾锚点 `Head` 及其已知边界、配置存储 `config_kv` 的命名 / 值约定与同事务审计，严禁存放密钥；远程管理存储 `kernel/internal/remote`（Issue #86 R1a：迁移 `0060_remote.sql` 的 `remote_settings` / `remote_devices` / `remote_passkeys`、只存会话令牌 SHA-256 哈希、`Enable` / `Disable` / `Pair` / `Revoke` / `RegisterPasskey` 与同事务审计、吊销设备同事务失效其全部 Passkey、读取 Fail-Closed；R1b 强制 TLS 层：`CheckListen` 非回环必须 TLS 且无明文开关、`files` 证书按注入时钟轮询热加载并在文件损坏时保留旧证书、`auto_ca` 私有子目录自签 CA 与带 SAN 的服务端证书及 CA 公钥导出；R1c：内存一次性配对令牌与 `GET` 只渲染确认页 / `POST` 才兑换、`__Host-` 会话 Cookie、按来源与全局桶的防暴力限速及 `remote.auth_lockout` 审计、白名单默认拒绝的角色裁决 `Authorize`；R2a：请求安全中间件 `Security`（`Host` 白名单、`noFramedAPI`、`/api/` 只收 `POST` 且同源 `Origin`、设备 Cookie 常量时间比对与节流更新 `last_seen_ns`，前三步 403 且无 CORS 头）与经 daemon 钩子注入的远程审计上下文（`client = web`、`device_id`、`role`、`remote_addr`、`reauth_cred_id`）；R2b-1：高危操作授权令牌（默认 60 秒、单次、绑定 `device_id` 与目标高危方法）与本机一次性确认码（8 位、默认 2 分钟、单次核销、失败计入限速、令牌与确认码不进日志与错误）；R2b-2a：WebAuthn 数据解析与验签纯函数（自研最小 CBOR 子集、COSE ES256 公钥、`authenticatorData`、`clientDataJSON` 校验与 ECDSA P-256 验签，只支持 attestation `none`，无第三方依赖；挑战与 `sign_count` 规则由 R2b-2b 的 `Passkeys` 负责；R2b-2b：Passkey 注册 / 断言流程 `Passkeys`（仅 HTTPS + 非 IP 域名，纯 IP 引导本机确认码；挑战单次、可注入时钟过期；仅 admin 为自身设备绑定；`sign_count` 全零放行、否则严格递增，回退拒绝并写 `remote.security` 审计；通过后签发授权令牌）；R3a-1：`Server` 的 HTTPS 服务封装（`/pair/`、`/api/` 的认证 → 角色裁决 → 二次验证 → 注入的 KernelService handler、只读静态前端、严格 CSP 与安全响应头）与 7 个远程自有接口（只读 `GetSession`、`UnlockSecrets` 等，没有任何改远程配置的接口）；R3a-2：`kernel/cmd/duohelm` 的 `remoteController` 把它装配进 daemon，默认不监听，运行中热启停 / 改地址 / 改证书不重启 daemon，非回环监听写周期风险日志，停机最先关闭远程服务，并有真实 daemon + 真实 HTTPS 的跨角色端到端测试；R3b：`remoteAdminAdapter` 实现本机 `RemoteAdminService` 的控制器接口，新增审计 `remote.pair_link` / `remote.confirm_code`，凭证不进审计）；M2 基础设施层的包依赖方向 `archtest` R9–R15 与“只有 `store` 可以直接导入 `modernc.org/sqlite`”） | [本地存储](storage.md) |
| 进程内事件总线（Topic 语法与 `.` 边界前缀匹配、`Publish` 永不阻塞与满缓冲丢弃计数、全序保序、可注入时钟填写 `TsNs`、关闭语义） | [进程内事件总线](eventbus.md) |
| 交易日感知的调度引擎骨架（M2.7a：`Asia/Shanghai` 时区与 `time/tzdata`、`civil` 日期 / 时刻类型、`Calendar` 接口与模拟 / 测试日历、任务规格与 `Validate`、纯函数 `Next` / `Prev` 与 Fail-Closed 日历错误及扫描上限；M2.7b：迁移 `0030_scheduler.sql`、任务 `Upsert` / `Delete` 与同事务审计、运行记录读写与 `(task_id, scheduled_for_ns)` 唯一、`RegisterHandler`；M2.7c：可注入时钟 `Clock` 驱动的运行引擎 `Engine`（检查链、放行检查 `Gate`、同任务防重叠、handler 超时与 panic 处理、`sched_run` 状态流转）、`scheduler.run.*` 事件发布、重启恢复；仅骨架：只有 `duohelm daemon` 一个调用方，且不注册任何任务） | [交易日感知的调度引擎](scheduler.md) |
| 密钥库（M2.6a / M2.6b：`Store` 接口 `Set` / `Get` / `Delete`、`id` 复用 `manifest.ValidateIdentifier` 并限定小写与 128 字节、值上限 2560 字节、显式选择后端不静默回退、可判别错误 `ErrNotFound` / `ErrUnavailable` / `ErrBadPassphrase` / `ErrCorrupted`；口令加密文件后端 `secrets.enc`：Argon2id + XChaCha20-Poly1305、AAD=条目 id、`check` 校验块、`kdf` 上下限先于 Argon2 检查、原子写、口令文件语义、POSIX `0600` 检查与 Windows 按句柄校验仅本人可访问的 DACL；系统密钥库后端（M2.6b）：服务名 `DuoHelm`、Windows 凭据管理器 `advapi32` / Linux Secret Service `godbus` / macOS `security -i` 三平台自写封装、每次调用默认 5 秒超时且超时 / 不可达 / 被锁返回 `ErrUnavailable`、macOS Set 后读回校验、`realkeyring` 手动测试不进默认测试与 CI；`duohelm daemon` 按 `--secrets-backend` 打开它但不读写条目；目前仅 `kernel/internal/gatewayclient` 的 `PeerStore`（G1c）读写 `gw.key.<gateway_id>` 条目，daemon 已在 G3b-1 装配它，其余没有调用方；Issue #86 R2c：`LockedStore` 锁定态启动与内存解锁 / 锁回、`ErrLocked`、`--secrets-deferred-unlock`、`secrets.lock_state` 审计与事件，远程解锁 HTTP 接口已由 `remote.Server` 提供（R3a-1），由 `kernel/cmd/duohelm` 的 `remoteController` 装配进 daemon（R3a-2，仅 `remote_settings.enabled = 1` 时监听）） | [密钥库](secrets.md) |
| 插件进程托管引擎（清单、本机 IPC 与鉴权、六状态机、握手校验、Health 探活、退避重启、进程树清理、优雅停用、日志转发与 daemon 信号停机，以及网关侧最小插件宿主 `gateway/internal/host`） | [插件进程托管引擎](plugin-supervisor.md) |
| 全局急停（M3.1：`kernel/internal/halt` 的 `Controller`——持久化的内核级单一开关、迁移 `0040_halt.sql` 的单行 `halt_state` 表、`Halt` / `Resume` 在同一写事务里更新状态并写明文 `kernel.halt` / `kernel.resume` 审计、提交后才更新内存并发布 `kernel.halt` 事件、幂等不写库 / 审计 / 事件、实现 `scheduler.Gate`（急停时拒绝放行，原因 `halted`）、`Open` 对非法行 Fail-Closed、不依赖 `config`；M3.3 起 `duohelm daemon` 装配它：`halt.Open` 失败拒绝启动、同一个控制器作为调度器 `Gate`、经控制 API 的 `haltAdapter` 暴露；M3.7：`archtest` R18 锁定它只依赖 `store`、`audit`、`eventbus`、`scheduler`，R17 要求除 `kernel/cmd/duohelm` 外任何包都不得导入它） | [全局急停](halt.md) |
| 控制 API（M3.2a 骨架、M3.2b 只读查询、M3.2c 写操作、M3.2d 事件流与 Issue #86 R3b：独立的本机 `RemoteAdminService`（`Enable` / `Disable` / `GetRemoteStatus` / `CreatePairing` / `ListDevices` / `RevokeDevice` / `CreateConfirmCode`，只挂在回环控制 API 的 guard 之后，远程 HTTPS 端口 404，凭证用 `RemoteCredential` 脱敏）；G3b-1 跨机网关 RPC `ListGateways` / `PairGateway` / `UnpairGateway` 及 `gateway.state` 事件映射、配对码脱敏、与客户端取消脱钩的操作 context、daemon 装配 `gatewayclient.Manager` 与急停同步：`kernel/apistate` 的状态文件 `<数据目录>/api.json`——字段固定、POSIX `0600`、临时文件 `fsync` 后原子重命名、Fail-Closed 读取区分 `ErrNotRunning` / `ErrInvalid`、按 Token 校验的删除、Token 脱敏；`kernel/internal/api` 的 Connect 服务端——只监听回环 IP 字面量、HTTP/1.1 + h2c、32 字节随机会话 Token、Host / Origin / Bearer 校验、`DuoHelm-Client` 客户端类型解析、流级 context 与有序 `Shutdown`、`GetStatus` 与六个只读查询 RPC（排序、`next_run_ns` 留空规则、`limit` 越界不截断、审计升降序与分页、`VerifyAudit` 链校验失败为正常响应、读取失败为 `CodeInternal`，配套 `audit.Log.List` 与 `scheduler.Store.ListRunsDesc`）、写操作（`StartPlugin` / `StopPlugin` / `PausePlugin` 的错误映射、停用列表 `plugins.disabled` 的互斥锁串行化持久化与失败提示、`StopPlugin` 幂等、生效时写 `actor = user` 的 `plugin.*` 审计并记录 client；`Halt` / `Resume` 转发给急停控制器，reason 最长 256 字节）；事件流 `WatchEvents`（`EventSource` 小接口、前缀严格校验与 `.` 边界过滤、`plugin.state` / `scheduler.run.*` / `kernel.halt` 映射、流内 `seq`、`Dropped` 增长时先发 `EventsDropped`、注入时钟 30 秒 `Heartbeat`、不支持断线续传，断线后先取快照再重新订阅）；`archtest` R16 要求 `api` 单包且不依赖其他 `kernel/internal` 包，R17 要求除 `kernel/cmd/duohelm` 外任何包都不得导入 `api` 与 `halt`；M3.3 起 `duohelm daemon` 默认装配它：适配器在 `kernel/cmd/duohelm`、最后启动并写 `api.json`、停机时最先关闭、`--api=false` 可关闭、`plugins.disabled` 非法值拒绝启动） | [控制 API](control-api.md) |
| CLI 与 TUI 客户端（M3.4a：`kernel/client`——读状态文件并 Fail-Closed、基于 `netguard.NewTransport()` 的 HTTP/1.1 + 明文 HTTP/2 传输、`http.Client.Timeout == 0`、Connect 拦截器注入 `Authorization` 与 `DuoHelm-Client`、事件流 90 秒空闲看门狗与 `ErrStreamIdle`、`ErrNotRunning` / `ErrStateInvalid` / `ErrUnauthenticated` 错误分类；`kernel/cli` 的 cobra 命令树——`daemon` 参数原样透传且拒绝前置全局参数、`--version`、全局 `--data-dir` / `--json`（protojson）、退出码 0 / 1 / 2 / 3、`duohelm status`、`tui` 与 `daemon` 的注入钩子；`apistate.DefaultDataDir` 供 daemon 与客户端共用；M3.4b：`plugin list|start|stop|pause`、`task list|runs`、`audit tail|verify`——表格人类输出、`--json` 输出响应消息、服务端文本转义控制字符、`audit tail` 反转为 seq 升序、`audit verify` 失败退出码 1；M3.4c：`halt` 立即执行、`resume` 的三条确认路径（`--yes`、终端内输入 `resume`、非终端以用法错误拒绝，终端检测可注入）、`events` 的人类 / JSON Lines 输出、`EventsDropped` 提示、不打印 `Heartbeat`、Ctrl+C 退出码 0、断连与看门狗超时退出码 1；Issue #86 R3b：`remote enable|disable|status|pair|devices list|devices revoke|confirm-code`（路径转绝对路径、用法错误不发请求、凭证只在成功 stdout）；G3b-2：`gateway list|pair|unpair`——表格 / `--json`、`pair` 的必填参数与用法错误不回显取值、跨公网提示写 stderr、配对码从错误与提示里抹掉（`redactedError` 保留错误链与退出码 3）、真实 `duohelm` + `duohelm-gateway` 两进程端到端测试；M3.5a / M3.5b：`kernel/tui` 终端界面——纯函数式 `Model`（I/O 经注入的 `API` 与 `tea.Cmd`，测试不依赖 TTY）、≥ 80 列多列卡片墙与窄终端单列、常驻底部状态栏（连接状态、内核版本、最近刷新时间、急停时红底高亮并固定显示 `HALTED 已急停`、首个快照前“急停状态未知”）、方向键 / `hjkl` 选择与 `s` / `x` / `p` 插件启停暂停、客户端类型固定 `tui`、服务端文本转义；M3.5b：`H` 立即急停与 `R` + `y` 二次确认解除（契约核对、结果按序号排序）、`t` 任务面板（任务表加选中任务的最近运行记录）、启动快照后订阅 `WatchEvents` 事件驱动刷新（不再轮询，`EventsDropped` 重取快照）、事件流结束或看门狗超时进入“正在重连”并按 1s–30s 指数退避重新读取状态文件、先快照后订阅、断线期间界面可用；M3.7：`archtest` R1 把 `kernel/client` 与 `kernel/apistate` 也禁止依赖 `kernel/internal`，R19 只允许 `kernel/cli`、`kernel/cmd/duohelm` 与 `gateway/cmd/duohelm-gateway` 导入 cobra，R20 只允许 `kernel/tui` 导入 `charmbracelet`；探针 P9 在无桌面 Linux 容器的 SSH + tmux 下实测通过，决策记录已改为已定（已落地）） | [CLI 与 TUI](cli-tui.md) |
| 桌面外壳与主壳前端（Issue #84：`web/` 根模块纯 Go 嵌入包——零构建原生 HTML / CSS / ES 模块、`//go:embed` 逐个列出运行文件并导出 `Files() fs.FS`、前端只请求同源 `/api/` 且不使用 Wails 绑定、Token 永不进入 JS、只依赖标准库（`archtest` R21）；`desktop/` 独立 Go 模块 `duohelm-desktop`（Wails `v3.1.0`）——`daemonctl` 复用或脱离外壳拉起 `duohelm daemon`（POSIX `Setsid`、Windows `DETACHED_PROCESS` + breakaway 与回退、只信任“连接被拒”判残留、状态未知不拉起第二个内核、数据目录锁兜底）、`proxy` 同源 `/api/` 反向代理（剥离 `Origin` 等浏览器头、注入 Token 与 `DuoHelm-Client: desktop`、逐帧 flush、仅对本外壳拉起的内核自动恢复）、`loopback` Windows 回环承载层（绕开 Wails 在 Windows 上缓冲流式响应；`Host` / `Origin` / `Sec-Fetch-Site` / 一次性钥匙换 `HttpOnly + SameSite=Strict` 会话 Cookie 四道访问控制）、托盘急停由 Go 侧直接调用 `Halt`、关窗销毁 WebView 驻留托盘；Linux 构建固定 `-tags gtk3`；依赖方向 `archtest` R21–R23：`desktop/` 不得依赖 `kernel/internal` 与 `probes`、Wails 只能出现在 `desktop/`；Linux 真机内存复测尚无留档） | [桌面外壳与主壳前端](desktop-shell.md) |
| 跨机网关（Issue #85，模拟版：`internal/gwcrypto`——ECDSA P-256 自签 CA 与端实体证书、叶证书 SHA-256 指纹固定的 TLS 1.3 双向认证配置、一次性配对码（内嵌服务端指纹前缀与校验位），只依赖标准库；`gateway/` 独立网关宿主 `duohelm-gateway`——`state` 持久化与不可信状态文件 Fail-Closed、`auth` 配对会话与单内核约束、`guard` 方法白名单 / 每分钟频次上限 / 本地“禁止执行”开关且限额只允许调低、`server` 失联保护 `Isolated`（初始为真、心跳超时锁存）/ 急停 `Halted` 状态机与“认证 → `Safety.Admit` → 转发”拦截链、`admin` 本机回环管理面与 `gateway-api.json`、`host` 真实托管 `sim-echo` 子进程；`kernel/internal/gatewayclient`——内核主动连接、经 `internal/egress` 出站、5 秒心跳 / 15 秒超时、重连退避 1–30 秒、`locked` / `offline` / `reconciling` / `online` 状态、对账与急停同步完成前拒绝转发、`gateway.state` 事件、`PeerStore`（迁移 `0050_gateway.sql`，私钥只存密钥库 `gw.key.<gateway_id>`）；依赖方向 `archtest` R24–R30；探针 P6 三平台实测全部通过，真实 QMT 等业务插件装入网关属后续业务阶段） | [跨机网关](gateway.md) |

一个子系统可以横跨多个目录、包甚至仓库；其设计参考聚焦这些部件协同对外提供的契约行为，不需要逐一罗列每个内部函数。

---

## 维护子系统参考文档

- **同 PR 同步更新**：当变更修改了已记录的职责边界、对外接口、状态转换、主运行时路径、兼容性规则或失败行为时，必须在**同一个 PR** 中更新对应子系统的设计参考。不改变既有契约的纯内部重构无需修改文档描述。
- **单一真相源**：每条架构事实只在一份设计参考中维护，其他文档或 Agent 指引通过链接引用，避免多处拷贝导致漂移。
- **链接符号而非拷贝实现**：优先链接源文件路径与关键符号名，解释类型签名本身无法表达的字段语义、不变量与约束，避免大段复制易变的源码细节。
- **新增子系统文档要求**：新建参考文档必须包含：职责与边界、单一真相源、主运行时路径、状态转换、重要约束、失败与兼容行为、以及现有验证命令，并同步登记到本页顶部索引表（机械守卫 `scripts/check-repo-guards.mjs` 会自动校验索引完整性）。当前实现与未来提案分开记录，未落地的方案应留在 Issue 或 PR 中。

---

## 描述 PR 的语义变更

针对每个受影响的子系统，PR 描述必须写清楚：

1. **触发条件与 Before / After 可观察行为**；
2. 涉及的**接口、持久化状态、兼容性与失败行为变化**；
3. 链接受影响的**子系统设计参考、实现源码位置与验证证据**；
4. 若为纯重构，明确声明“保持既有文档契约不变”。

这是作者提交的语义声明，审查者必须对照实际 diff 与周边调用链逐项核验，而非直接视作自动成立的兼容性结论。

---

## 审查子系统变更清单

1. 识别受影响的子系统与真实运行时路径；
2. 将 PR 声明的 before/after 行为与 base/head 源码逐一比对，追踪变更行之外的调用方与状态转换；
3. 检查变更后的契约是否已同步更新到对应参考文档，且所有源码及文档链接均可正常解析；
4. 检查引用的测试或运行证据是否真正覆盖了声明的行为，并明确列出未运行的检查项。

> 仅更新文档不能证明实现正确；行为变更必须配套可复现的自动化测试与运行证据。
