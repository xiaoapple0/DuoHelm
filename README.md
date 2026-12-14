# DuoHelm

DuoHelm 目前处在**平台建设阶段（Issue #7 的 M0、Issue #20 的 M1 内核与插件托管、Issue #36 的 M2 本地基础设施，Issue #63 的 M3 控制 API 与 CLI / TUI 客户端，以及 Issue #84 的零构建主壳前端 `web/` 与 Wails v3 桌面外壳 `duohelm-desktop`）**：已有 monorepo 骨架、构建与静态检查的工程护栏、Agent 协作基础设施，以及 M1 的**最小插件托管**与 M2 的**本地基础设施**（`duohelm daemon` 打开 SQLite 并校验审计链、按参数打开密钥库、启动事件总线、全局急停与调度器，再拉起插件目录下的插件，最后默认启动回环上的控制 API，收到信号时先关闭控制 API、再按相反顺序有序停机），**没有任何业务功能**（真实交易日历与调度任务等属于后续里程碑；M3.4a 起 `duohelm status`、M3.4b 起 `plugin` / `task` / `audit` 子命令、M3.4c 起 `halt` / `resume` / `events` 经控制 API 查看与操作内核，M3.5a 起 `duohelm tui` 提供终端界面：状态栏与插件卡片墙，M3.5b 起另有急停 / 解除、任务面板、事件流驱动的刷新与断线重连）。

## 当前交付内容

- **Go 根模块** `github.com/xiaoapple0/duohelm`（版本见下文工具链表）：
  - `kernel/cmd/duohelm`：内核、CLI、TUI 共用二进制的入口（M3.4a 起由 `kernel/cli` 的 cobra 解析，退出码 0 成功 / 1 运行期错误 / 2 用法错误 / 3 无法连接内核），支持 `--version`、`status [--data-dir <目录>] [--json]`、`plugin list|start|stop|pause`、`task list|runs`、`audit tail|verify`（M3.4b）、`halt`、`resume [--yes]`、`events [--topic <前缀>]`（M3.4c，均支持 `--data-dir` 与 `--json`；`events` 的 `--json` 为 JSON Lines）、`tui`（M3.5a / M3.5b，经 `cli.Env.RunTUI` 注入 `kernel/tui.Run`）与 `daemon --plugins-dir <目录> [--runtime-dir <目录>] [--data-dir <目录>] [--secrets-backend none|keyring|file] [--secrets-passphrase-file <路径>] [--api=false]` 子命令（M1.9 启用插件目录下的全部插件并在收到 SIGINT / SIGTERM 后并发有序停用、清理进程树；M2.8b 起按固定顺序装配：`store.Open`（单实例锁与迁移）→ `audit.Verify`（失败即拒绝启动并报首个出错 `seq`）→ 按 `--secrets-backend`（默认 `none`；`file` 必须给口令文件，密钥文件为 `<数据目录>/secrets.enc`）打开密钥库 → 写审计 `kernel.start` → 事件总线 → 全局急停（`halt.Open`，非法行拒绝启动）→ 读取 `kernel/plugins.disabled`（非法值拒绝启动）→ 调度器（`WeekdayCalendar` 覆盖当年与次年、无任务，`Gate` 为急停控制器）→ 插件托管（停用列表中的插件登记但不启动）→ 控制 API（M3.3，回环随机端口 + 会话 Token，写 `<数据目录>/api.json`，`--api=false` 关闭），插件状态变化经 `OnStateChange` 写 `plugin.state` 审计并发布 `plugin.state` 事件；停机时最先关闭控制 API（取消活跃事件流并删除 `api.json`），其余按反序，最后写 `kernel.stop` 并关闭 `store`；`--data-dir` 省略时为 `<os.UserConfigDir()>/duohelm`；`daemon` 的参数解析保持原样、必须写在 `daemon` 之后）；M1 的 daemon 不自动创建插件的 `.venv`，缺环境的插件直接进入 `failed`。
  - `kernel/internal/manifest`：插件清单（`duohelm.toml`）加载与 fail-closed 校验（纯 Go，无 CGO，经 `github.com/pelletier/go-toml/v2` 解析）：未知键（含大小写写错）、缺失必填项、空串、重复项、越权的 tier/权限组合、非法网络端点与契约声明、非法超时一律报错并返回 nil 清单；另提供 `CheckCompatibility`（对照内核契约表）与 `SupportsPlatform`。只实现 M1 模式，`[gateway.guard]`、`[requires]`、`[ui]` 尚未支持（出现即按未知键拒绝）；由 `supervisor` 在拉起前调用。
  - `kernel/internal/proctree`：跨平台进程树管理原语（纯 Go，无 CGO，按构建标签拆分）：`Start` / `Terminate(grace)` / `Wait` / `PID`。Windows 用 Job Object（`CREATE_SUSPENDED` → 加入 Job → `ResumeThread`，`KILL_ON_JOB_CLOSE` 且不设 `BREAKAWAY_OK`）；Linux / macOS 用独立进程组，并以内核自身二进制重新执行出的 watchdog 子进程（P2 方案 A）在内核被强杀时清理整个进程组。`setsid` / `setpgid` 逃逸的进程不在 POSIX 保证范围内（包注释写明）；由 `supervisor` 统一收口调用（`archtest` R8 禁止其他内部包直接依赖它）。
  - `kernel/internal/pluginipc`：内核与插件的本机通信传输（默认回环 TCP，UDS 备选）、环境变量注入契约、一次性会话 Token 与就绪文件（M1.6）；会话私有目录 POSIX 上为 `0700`，Windows 上创建时一步设置受保护的仅本人 + `SYSTEM` DACL 并校验实际生效的 DACL。
  - `kernel/internal/supervisor`：插件进程托管引擎（M1.7）：六状态机、握手校验、Health 探活、退避重启、优雅停用、日志转发与多插件 `Manager`；内核日志用标准库 `log/slog`（插件 stdout / stderr 经它转发，`duohelm daemon` 亦用它记录发现与停机）；契约见 [插件进程托管引擎](docs/subsystems/plugin-supervisor.md)。
  - `gateway/cmd/duohelm-gateway`：独立网关宿主的最小入口，目前只支持 `--version`。
  - `proto/`、`gen/go/` 与 `gen/python/`：用 `buf` 管理的契约（`duohelm.plugin.v1` 的 `PluginLifecycle`、业务无关的 `duohelm.echo.v1` 的 `EchoService`，以及内核控制 API 契约 `duohelm.kernel.v1` 的 `KernelService`、跨机网关协议契约 `duohelm.gateway.v1` 的 `GatewayControlService`（跨机控制面：Pair / Heartbeat / SyncSafetyState / GetGatewayStatus）与仅挂在网关本机回环管理监听器上的 `GatewayAdminService`（Issue #85 G1a，仅契约与生成物，尚无服务端与客户端实现）()=>'——M3.0 的契约与生成物；'服务端见下文 `kernel/internal/api`，客户端见下文 `kernel/client`、`kernel/cli`（M3.4a / M3.4b / M3.4c）与 `kernel/tui`（M3.5a / M3.5b）），由 `scripts/generate-proto.mjs` 统一生成 Go 与 Python 代码（含 `protoc-gen-connect-go` 对全部含 `service` 的 proto 生成的 `*connect/` Go 子包）并入库（`gen/` 是纯生成目录，禁止手工修改），CI 校验它与重新生成的结果一致。
  - `internal/testsandbox`：零污染测试沙箱，把用户目录与临时目录重定向到测试私有目录，清理代理、Git 与 `DUOHELM_` 环境变量，并检查测试启动的后台任务与子进程在测试结束前退出。
  - `internal/winacl`：Windows 上“仅本人可访问”的 NTFS DACL 设置与校验（纯 Go，无 CGO）：`SetPrivateDir` 一步新建受保护的私有目录，`CheckPrivateDir` / `CheckPrivateHandle` 只校验实际生效的 DACL（白名单为当前用户、`SYSTEM`、`Administrators`，未知 ACE 类型 Fail-Closed，不跟随符号链接与目录联接）；已接入 `kernel/internal/store` 的数据目录、`kernel/internal/secrets` 的口令文件与 `secrets.enc`（按已打开的句柄校验）和 `kernel/internal/pluginipc` 的会话私有目录；非 Windows 平台是空桩。
  - `web/`：零构建前端的嵌入包（根模块纯 Go、无 CGO，只依赖标准库 `embed` 与 `io/fs`，由 `archtest` R21 机械锁定；D1a 骨架，Issue #84；设计见 [桌面外壳与主壳前端](docs/subsystems/desktop-shell.md)）：`//go:embed` 逐个列出运行文件（不用目录通配，`*.test.mjs` 与 `*.d.ts` 不进入嵌入清单）并导出 `Files() fs.FS`；`web/lib/connect.js` 是零依赖 Connect JSON 客户端（`callUnary` 一元调用与 `watchEvents` 服务端流：增量解码分帧、拒绝压缩 / 未知标志 / 超过 4 MiB 的帧、识别结束帧、1s–30s 指数退避重连、可注入时钟的 90 秒看门狗、`EventsDropped` 与重连时回调通知上层重新取快照），`web/lib/types.d.ts` 声明 `KernelService` 的 JSON 类型；D1b 起有主壳：`web/index.html` + `web/styles.css`（CSS 变量浅 / 深色主题，跟随 `prefers-color-scheme` 并可手动切换、偏好存 `localStorage`；桌面侧栏、≤640px 顶部紧凑导航；严格 CSP 友好：无内联脚本 / 事件 / 样式、无外链），`web/lib/ui.js`（区域级错误边界 `mountSafe`、可访问的确认弹窗、主题偏好与格式化工具），`web/app.js`（路由与底部常驻状态栏：连接状态、内核版本、插件计数、固定文字 `已急停 HALTED`；点击“急停”立即调用 `Halt`，“解除急停”经二次确认调用 `Resume`；读不到急停状态时显示“未知”而不是“未急停”）；D1c 起三个主视图已接入（`web/pages/`）：`plugins.js` 是首页默认视图（插件卡片墙：`name`、`plugin_id`、六状态徽章、`reason`、自动暂停、连续失败、停用标记；启动 / 停用 / 暂停按钮按状态禁用，展示后端返回的错误文案，操作后刷新；预留扩展面板插槽的占位注释，不实现 iframe 宿主），`tasks.js`（只读任务列表，点击展开 `ListTaskRuns` 的最近运行记录，倒序），`audit.js`（最新在前的审计日志分页：降序 `ListAudit` 无“往前翻”游标，所以第 2 页起用升序 `after_seq` 窗口并以第 1 页的最大 `seq` 为锚点；脱敏 JSON 详情只改缩进不改 token；“校验哈希链”调用 `VerifyAudit`，展示 `valid`、记录数、链尾哈希或 `failed_seq` 与 `reason`，`valid` 只有明确为 `true` 才算通过），`common.js` 是三页共用的合并刷新器与格式化工具；`web/app.js` 把 `WatchEvents` 事件分发给当前页面（`pluginStateChanged` 刷新插件墙与审计页首页、`taskRun` 刷新任务列表与已展开任务的运行记录、`haltChanged` 刷新审计页首页，`eventsDropped` 与重连成功触发当前页全量刷新）；`connect.js` 的调用方只有 `web/app.js`（页面经 `ctx.call` 间接调用）；离线单测经 `task web:test` 运行（只需 Node.js ≥ 22，无 npm 安装）。
  - `desktop/`：桌面外壳的独立 Go 模块（`github.com/xiaoapple0/duohelm/desktop`，`replace` 指向根模块；Wails 需要 CGO 与系统 WebView，所以不放进根 `go.mod`，根模块保持纯 Go 无 CGO；Issue #84 的 D2a / D2b / D2c / D2d / D2e / D3；唯一依赖 Wails `v3.1.0` 的是 `desktop/cmd/duohelm-desktop`；`archtest` R22 禁止 `desktop/` 依赖 `kernel/internal` 与 `probes` 并核对 `desktop/go.mod`，R23 禁止根模块导入或 require Wails；子系统设计、同源代理与 Windows 回环绕过的安全模型、进程脱离语义见 [桌面外壳与主壳前端](docs/subsystems/desktop-shell.md)）：`desktop/internal/daemonctl` 的 `Ensure` 读 `api.json` 并经 `netguard` 调 `GetStatus`（`DuoHelm-Client: desktop`，默认 5 秒超时）：成功即复用，只有状态文件不存在、连接被拒绝（`ECONNREFUSED` / `WSAECONNREFUSED`）或状态文件无效（先备份为 `api.json.corrupt-<时间戳>`）才拉起脱离外壳的 `duohelm daemon`（POSIX `Setsid`；Windows `DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB`，被作业对象拒绝时回退为不带 breakaway 并记警告），超时、非 200、鉴权失败等一律报“内核状态未知”而不拉起第二个实例，返回值区分“复用已有内核”与“由本外壳拉起”；`desktop/internal/proxy`（D2b）是同源 `/api/` 反向代理（`http.Handler`）：只接受 `/api/` 前缀并剥离 `/api` 后转发到内核的回环 IP 字面量地址，转发前删除 `Origin`、`Referer`、`Cookie`、`Authorization` 与 `Sec-Fetch-*`、改写 `Host`、注入 `Authorization: Bearer <token>` 与 `DuoHelm-Client: desktop`，基于 `netguard.NewTransport()` 且 `FlushInterval = -1` 逐帧透传 `WatchEvents`；仅当当前内核由本外壳拉起（`Started`）且没有用户停机意图时，上游连接被拒绝或中断才按代际单飞（最小间隔 500 ms，时钟可注入）调用 `daemonctl.Ensure` 热切换目标，复用的已有内核退出后不自动拉起（由用户显式 `Proxy.Ensure`）；可安全重放的非流式请求重试一次，流式请求返回 502，内核返回 401 / 403 时只重读 `api.json` 更新目标、不重试当次请求；代理自己的错误是固定文案的 Connect 风格 JSON，不含 Token 与路径（由 `duohelm-desktop` 装配）；`desktop/internal/loopback`（D2c）是 Windows 上的本机回环 HTTP 承载层（Wails 在 Windows 上会缓冲流式响应，所以页面与 `/api/` 改由它在 `127.0.0.1:0` 上托管，`/api/` 交给上面的代理，页面来自 `web.Files()`）：每个请求按固定顺序通过四道判定，任一失败返回固定文案的 403 且不带任何 `Access-Control-*` 头——`Host` 严格等于 `127.0.0.1:<端口>`、`Origin` 缺失或严格等于本源、`Sec-Fetch-Site` 在允许集合内（`same-site` / `cross-site` 一律拒绝）、凭据为会话 Cookie；`EntryURL()` 每次生成新的 32 字节随机一次性入口钥匙（默认 60 秒有效，用后即焚，时钟可注入，前三道失败不消耗钥匙），`GET /_auth/<钥匙>` 命中后签发 32 字节随机会话 Cookie（`HttpOnly; SameSite=Strict; Path=/`）并 303 重定向到 `/`，密钥与 Cookie 常量时间比较，日志不含路径、钥匙与 Cookie（Windows 上由 `duohelm-desktop` 装配）；`desktop/internal/guardtest` 是根模块 `netguard` 出站静态守卫在该模块里的同口径副本（根守卫扫描不进入独立模块）。`desktop/cmd/duohelm-desktop`（D2d）是 Wails v3 桌面外壳主程序：参数 `--data-dir`、`--daemon-bin`（默认同目录 `duohelm`）、`--plugins-dir`（传给拉起的 daemon）、`--proxy-mode auto|wails|loopback`（`auto` 在 Windows 选 `loopback`，其余选 `wails`）、`--close-mode destroy|hide`（默认 `destroy`）与 `--version`；单实例 `UniqueID` 固定为 `cn.duohelm.desktop`（第二实例唤起主窗口后退出）；`duohelm daemon` 的复用或拉起放在 `ApplicationStarted` 之后；托盘菜单“显示窗口”“急停”（Go 侧经根模块 `kernel/client` 直接调用 `Halt`，不经 WebView、前端与同源代理）与“退出外壳”（不停止后台 daemon）；`destroy` 模式关窗销毁 WebView、点托盘或第二实例转交时重建，真正退出前先放行 `WindowClosing`；Windows 的 `WebviewUserDataPath` 为 `<数据目录>/webview2`；系统通知失败只记日志。它不在根模块的 `go build ./...` / `go test ./...` 之内，需进入 `desktop/` 运行 `go test ./...`（Linux 构建需 CGO 与 `-tags gtk3`）；三平台 CI 是 `.github/workflows/desktop.yml`（D2e，见下文“持续集成”）；`desktop/internal/proxy/e2e_test.go`（D2e）是 desktop ↔ 真实 `duohelm daemon` 的离线端到端联调回归：测试在根模块里 `CGO_ENABLED=0` 构建一份真实 `duohelm`（或取环境变量 `DESKTOP_E2E_DUOHELM_BIN`），在零污染沙箱里由“外壳替身进程”（测试二进制自重入，运行 `daemonctl` + `proxy` + `loopback`）拉起空插件目录的 daemon，验证 `proxy` 直连与 `loopback`（一次性入口钥匙 + 会话 Cookie）两条路径对真实内核转发 `GetStatus`、`Halt` / `Resume`，`WatchEvents` 在单次状态变化后 10 秒内（远小于 30 秒心跳）收到 `HaltChanged`，随后硬杀外壳替身并确认 daemon 仍是同一进程、同一次启动且可被新的 `daemonctl.Ensure` 复用，最后终止 daemon 并确认没有残留进程与监听。
  - `internal/netguard`：受控拨号入口，项目自己的网络客户端经它拨号时只能连接本机回环，非回环目标在拨号前即被拒绝（不是整个进程的断网）。
  - `kernel/internal/store`：本地存储底座（M2.2a / M2.2b，纯 Go 驱动 `modernc.org/sqlite`，无 CGO）：数据目录（POSIX 上必须 `0700`、Windows 上 DACL 必须仅本人可访问，更宽即报错；新建时 Windows 一步设置受保护的私有 DACL）、`<数据目录>/duohelm.db`、每个连接都生效的 PRAGMA（WAL、外键、`busy_timeout`、`synchronous=FULL`）、只读的 `DB()`、唯一写入口 `WithWriteTx`（进程内串行、开始即取写锁、出错 / panic 回滚）与自研迁移器（`//go:embed migrations`、`schema_migrations`、高版本 Fail-Closed），以及 `<数据目录>/duohelm.lock` 单实例锁（排他、非阻塞的操作系统文件锁，同一目录第二次打开立即返回 `ErrLocked`，进程退出含强杀由系统自动释放）；`store` 自身不含业务表，各业务包带自己的迁移文件；契约见 [本地存储](docs/subsystems/storage.md)。
  - `kernel/internal/audit`：只追加审计哈希链（M2.4a / M2.4b，迁移 `0010_audit.sql`）：`audit_log` 表与拒绝 `UPDATE` / `DELETE` / 覆盖已有 `seq` 的触发器、`actor` / 点分小写 `action` 校验、`payload` 按“规范化（`UseNumber` 保 int64 精度）→ 在副本上递归按键名子串脱敏 → 序列化（≤ 64 KiB）”处理且不改入参、逐字节的 `duohelm.audit.v1` SHA-256 哈希链（固定向量测试锁定）、`Append` 与在调用方写事务内写入的 `AppendTx`（外层回滚不留记录）、时间经可注入时钟；链校验 `Verify`（读池快照内流式校验，逐行按 seq → 列类型 → `prev_hash` → `hash` 顺序检查，返回带首个出错 `seq` 与原因的 `VerifyError`）与链尾锚点 `Head`（已知边界：库内链发现不了末尾整体截断，需外部锚点比对），由 `duohelm daemon` 启动时校验、写 `kernel.start` / `kernel.stop` / `plugin.state`，`scheduler` 与 `config` 经它写审计；契约见 [本地存储](docs/subsystems/storage.md) 的“审计日志”一节。
  - `kernel/internal/config`：配置存储（M2.5，迁移 `0020_config.sql`）：`config_kv` 表按命名空间（`kernel` 或经 `manifest.ValidatePluginID` 校验的插件 id）与键（经 `manifest.ValidateIdentifier` 校验，不复制正则）保存合法 JSON 值（≤ 64 KiB，原样保存）、`Get`（不存在返回 `ErrNotFound`）/ `Set` / `Delete` / `List`（按 key 排序），`Set` / `Delete` 在同一写事务内调用 `audit.AppendTx` 写 `config.change` 审计（`payload` 只含 `namespace` / `key` / `op` / `old_sha256` / `new_sha256`，不记原值），审计失败则配置与审计一并回滚；**严禁存放密钥**（密钥走 `secrets`）；目前唯一的调用方是 daemon（M3.3）的 `kernel/plugins.disabled`（停用插件列表），其余键尚无调用方；契约见 [本地存储](docs/subsystems/storage.md) 的“配置存储”一节。
  - `kernel/internal/eventbus`：进程内发布订阅事件总线（M2.3）：点分小写 Topic（非法 Topic 与前缀 panic）、按 `.` 边界的前缀订阅（空前缀订阅全部）、`Publish` 永不阻塞发布者（订阅者缓冲区满时丢弃该条并累计 `Dropped()`）、所有订阅者看到同一全序、`TsNs` 经可注入时钟填写、`Close` 幂等并关闭通道；不持久化、不跨进程，发布者是 `scheduler`（`scheduler.run.*`）与 `duohelm daemon`（`plugin.state`），订阅者是控制 API 的 `WatchEvents`（经 `EventSource` 小接口，daemon 的 `eventAdapter` 每条流订阅一次，M3.3）；契约见 [进程内事件总线](docs/subsystems/eventbus.md)。
  - `kernel/internal/scheduler`：交易日感知的调度引擎骨架（M2.7a 纯逻辑与类型 + M2.7b 任务持久化与审计，迁移 `0030_scheduler.sql` + M2.7c 运行引擎与重启恢复）：交易时刻与自然日一律按 `Asia/Shanghai` 解释（导入 `time/tzdata`，无系统时区库的平台也可用）、`civil.Date` / `civil.TimeOfDay` 值类型、`Calendar` 接口（`ErrOutOfRange`）与模拟日历 `WeekdayCalendar`（**只按周一至周五，不含节假日，不可用于真实交易**）、测试日历 `FixedCalendar`、任务规格 `Task`（触发器 `TradingDayAt` / `Once`，错过补偿 `MisfireSkip` / `MisfireRunUntil`）与 `Validate`（`ID` 复用 `manifest.ValidateIdentifier`、`Deadline` 须严格晚于触发时刻）、纯函数 `Next(cal, task, after)` / `Prev(cal, task, notAfter)`（日历出错时仍返回当日触发时刻并带 `CalendarErr`，非交易日连续扫描上限 400 个自然日）；M2.7b 增加：`sched_task` / `sched_run` 表（`(task_id, scheduled_for_ns)` 唯一）、`Store.Upsert`（先 `Task.Validate`）/ `Delete` 与 `audit.AppendTx` 在同一写事务里写 `scheduler.task.upsert` / `scheduler.task.delete` 审计、运行记录读写、严格解码的版本化规格 JSON、`Registry.RegisterHandler`（重复注册返回错误；M2 无生产 handler）；M2.7c 增加：可注入时钟 `Clock` 驱动的运行引擎 `Engine`（`Start` / `Stop` / `Reload`；到点依次检查启用状态 → 日历（`CalendarErr` 记 `skipped / calendar_unavailable`）→ 放行检查 `Gate`（默认 `AllowAll`）→ handler 是否已注册 → 同任务防重叠（`previous_still_running`），通过后生成 128 位随机十六进制 `run_id`、记 `running`、带超时（默认 5 分钟）在独立协程调用 handler，流转 `succeeded` / `failed`，panic 被捕获、错误文本按 rune 边界截断到 1 KiB）、经 `eventbus` 发布 `scheduler.run.{started,finished,skipped,missed}`、内核重启恢复（遗留 `running` 改为 `failed / kernel_restarted`，对每个启用任务只处理最近一次错过的触发，按 `Misfire` 补跑或记 `missed`）、`Store.FinishRun` / `FailRunning`；由 `duohelm daemon` 装配并启停（不注册任何任务）；契约见 [交易日感知的调度引擎](docs/subsystems/scheduler.md)。
  - `kernel/internal/halt`：全局急停（M3.1，迁移 `0040_halt.sql`）：持久化的内核级单一开关，`Controller`（`Open` / `State` / `Halt` / `Resume` / `Allow`）把状态存在单行 `halt_state` 表里并缓存在内存；`Halt` / `Resume` 经互斥锁串行化，在**同一个**写事务里更新 `halt_state` 并经 `audit.AppendTx` 写明文 `kernel.halt` / `kernel.resume` 审计（payload 含 `client` 与 `reason`），提交后才更新内存并发布 `kernel.halt` 事件，已处于目标状态时幂等（不写库 / 审计 / 事件）；实现 `scheduler.Gate`（急停时 `Allow` 返回 `(false, "halted")`，只拦截调度触发，不停用或暂停插件）；`Open` 对非法行 Fail-Closed 返回 `ErrCorruptState`；时间经可注入时钟；不依赖 `config`；已由 `duohelm daemon` 装配（M3.3：`halt.Open` 失败拒绝启动，同一个控制器作为调度器 `Gate`，并经控制 API 暴露）；契约见 [全局急停](docs/subsystems/halt.md)。
  - `kernel/apistate`：控制 API 的状态文件（M3.2a，只依赖标准库与仅 Windows 编译的 `internal/winacl`、不依赖 `kernel/internal`，CLI / TUI 经它发现内核；`DefaultDataDir()` 是 daemon 与客户端共用的默认数据目录）：`<数据目录>/api.json`（`{"version":1,"addr","token","pid","started_at_ns"}`），`Write` 先写同目录临时文件（POSIX `0600`；Windows 写入 Token 前先给它设置并复核受保护的仅本人 + `SYSTEM` DACL）、`fsync` 后原子重命名，`Read` Fail-Closed（不存在为 `ErrNotRunning`；版本不认识、字段缺失 / 多余 / 重复 / 大小写不符、`addr` 不是规范回环 IP 字面量、Token 不是 32 字节 Base64URL、非普通文件或符号链接、POSIX 权限比 `0600` 宽、Windows 上 DACL 允许本人 / `SYSTEM` / `Administrators` 之外的主体均为 `ErrInvalid`），`Remove` 只在 Token 仍是自己写入的那份时才删除，`State` 的 `String()` / `Format` / slog / JSON 都屏蔽 Token；契约见 [控制 API](docs/subsystems/control-api.md)。
  - `kernel/client`：CLI / TUI 等同机客户端连接内核的基础包（M3.4a，不依赖 `kernel/internal`）：`Dial` 读状态文件（Fail-Closed）并构造生成的 Connect 客户端——基于 `netguard.NewTransport()`、HTTP/1.1 + 明文 HTTP/2、`http.Client.Timeout == 0`，拦截器给每个请求注入 `Authorization` 与 `DuoHelm-Client`；`Client.Watch` 包装 `WatchEvents`，90 秒（注入时钟）无任何消息即取消流并返回 `ErrStreamIdle`；`ErrNotRunning` / `ErrStateInvalid` / `ErrUnauthenticated` 可用 `errors.Is` 判别，Token 不出现在错误与格式化输出里；契约见 [CLI 与 TUI](docs/subsystems/cli-tui.md)。
  - `kernel/cli`：duohelm 命令行（M3.4a / M3.4b / M3.4c，cobra，不依赖 `kernel/internal` 与 `kernel/tui`）：`daemon`（`DisableFlagParsing`、参数原样交给 `parseDaemonArgs`、拒绝写在 `daemon` 之前的全局参数）、`status`、`plugin list|start|stop|pause`、`task list|runs`、`audit tail|verify`、`halt`、`resume`（没有 `--yes` 时终端内输入 `resume` 确认、非终端以用法错误拒绝）、`events`（持续输出、Ctrl+C 退出码 0、断连 / 看门狗超时退出码 1）、`tui` 入口（`RunTUI` 钩子，由 `kernel/cmd/duohelm` 注入 `kernel/tui.Run`）、全局 `--data-dir` / `--json`（protojson）、统一退出码 0 / 1 / 2 / 3；契约见 [CLI 与 TUI](docs/subsystems/cli-tui.md)。
  - `kernel/tui`：duohelm 终端界面（M3.5a / M3.5b，Bubble Tea + Lip Gloss，只依赖 `kernel/client`、`gen/go/...` 与标准库，不依赖 `kernel/internal`，受 `archtest` R1 约束）：`duohelm tui` 在备用屏幕里运行，`Model` 的 `Update` / `View` 是纯函数式的、所有 I/O 经注入的 `API` 接口与 `tea.Cmd`，测试不依赖真实 TTY；宽度 ≥ 80 列为多列插件卡片墙、更窄单列，常驻底部状态栏（连接状态含“正在重连”、内核版本、最近刷新时间与急停状态——急停时整条红底高亮并固定显示文字 `HALTED 已急停`，第一份快照之前显示“急停状态未知”）与快捷键栏；方向键 / `hjkl` 选择，`s` / `x` / `p` 启动 / 停用 / 暂停选中插件，`H` 立即急停、`R` 解除急停（需按 `y` 二次确认）、`t` 切换任务面板（任务列表与选中任务的最近运行记录），`q` / `Ctrl+C` 退出；启动取快照、之后订阅 `WatchEvents` 由事件驱动刷新（不再轮询，`EventsDropped` 重取快照）；事件流结束或看门狗超时即显示“正在重连”并保留旧数据，按 1s–30s 指数退避重新读取状态文件、先取快照再订阅，断线期间界面可用、操作提示“未连接”；客户端类型固定为 `tui`，服务端文本经转义显示；契约见 [CLI 与 TUI](docs/subsystems/cli-tui.md)。
  - `kernel/internal/api`：控制 API 服务端（M3.2a 骨架、M3.2b 只读查询、M3.2c 写操作与 M3.2d 事件流，Connect 协议、单包、不依赖其他 `kernel/internal` 包，由 `archtest` R16 锁定）：只监听回环 IP 字面量（默认 `127.0.0.1:0`），HTTP/1.1 + h2c，启动时生成 32 字节随机 Base64URL Token 并写状态文件；每个请求（含流）依次校验 `Host`（只允许 `127.0.0.1` / `localhost` / `[::1]` 加实际端口，否则 403）、`Origin`（带该头一律 403）与 `Authorization: Bearer`（常量时间比较，失败为 `CodeUnauthenticated`，不回显收到的值），`DuoHelm-Client` 只认 `cli` / `tui` / `desktop` / `web`（其余为 `unknown`）；`Shutdown` 先取消流级 context、再 `http.Server.Shutdown`、最后删除状态文件；已实现 `GetStatus` 与全部只读查询 RPC（`ListPlugins` 按 `name`、`ListTasks` 按 `id` 排序且未启用 / 无下一次触发时不设置 `next_run_ns`、`ListTaskRuns` 按 `scheduled_for_ns` 倒序、`ListAudit` 升降序与分页、`VerifyAudit` 链校验失败是 `valid = false` 的正常响应、`GetHalt`），读取失败是 `CodeInternal` 而不是空结果，数据经 `HaltReader` / `PluginReader` / `TaskReader` / `AuditReader` 小接口注入；配套新增只读的 `audit.Log.List` 与 `scheduler.Store.ListRunsDesc`；写操作已实现：`StartPlugin` / `StopPlugin` / `PausePlugin` 经 `PluginController` 执行（`ErrAlreadyRunning` / `ErrNotRunning` / `ErrNotStarted` 为 `CodeFailedPrecondition`，不存在为 `CodeNotFound`），停用列表 `plugins.disabled` 经 `DisabledStore` 在一把互斥锁内“读 → 改 → 写”并在持久化失败时给出明确提示，`StopPlugin` 对已 `off` 且已在列表的插件是不写配置不写审计的幂等空操作，实际生效的操作经 `AuditWriter` 写 `actor = user` 的 `plugin.start` / `plugin.stop` / `plugin.pause`（payload 含 `name`、`plugin_id`、`client`）；`Halt` / `Resume` 校验 reason（最长 256 字节）后转发给 `HaltController`；服务端流 `WatchEvents`（M3.2d）经 `EventSource` 小接口订阅（适配器固定订阅空前缀、缓冲 256），先在 `api` 内严格校验 `topic_prefixes`（非法前缀为 `CodeInvalidArgument`，绝不交给会对非法前缀 `panic` 的事件总线）并在流内按 `.` 边界过滤，把 `plugin.state`、`scheduler.run.*`、`kernel.halt` 映射为契约事件（未知 Topic 与 Payload 类型不符的事件丢弃）、维护流内从 1 递增的 `seq`、订阅 `Dropped()` 增长时先发 `EventsDropped`、经注入时钟每 30 秒发 `Heartbeat`，客户端断开或 `Shutdown` 时关闭订阅并退出，不支持断线续传（断线后先取快照再重新订阅）；`duohelm daemon` 自 M3.3 起默认装配它（适配器在 `kernel/cmd/duohelm/controlapi.go`，最后启动并写 `api.json`，停机时最先关闭，`--api=false` 关闭）；契约见 [控制 API](docs/subsystems/control-api.md)。
  - `kernel/internal/secrets`：密钥库（M2.6a / M2.6b，纯 Go，无 CGO）：`Store` 接口（`Set` / `Get` / `Delete`）、可判别错误（`ErrNotFound` / `ErrUnavailable` / `ErrBadPassphrase` / `ErrCorrupted` 等）与 `Open`（`Backend` 必须显式选择 `keyring` 或 `file`，不做静默回退）；`id` 先经 `manifest.ValidateIdentifier` 再限定小写 `^[a-z0-9_][a-z0-9_.-]*$` 且 1–128 字节，值上限 2560 字节；口令加密文件后端 `<数据目录>/secrets.enc`（Argon2id `memory_kib=131072` / `time=3` / `threads=4` + 32 字节盐，XChaCha20-Poly1305 逐条加密且 AAD 为条目 id，首次创建即写入 `check` 校验块使空库也能发现错误口令，`version` / `alg` / `kdf` 上下限在运行 Argon2 之前检查，文件大小有上限，临时文件 + `fsync` + 原子重命名，口令从私有文件读取且只去末尾一个换行，口令文件与 `secrets.enc` 必须仅本人可访问：POSIX 上权限不宽于 `0600`，Windows 上对已打开的句柄校验实际生效的 DACL，只允许当前用户、`SYSTEM`、`Administrators`，过宽即返回 `ErrInsecurePermissions`，不自动修改）；系统密钥库后端（`keyring`，M2.6b）：服务名固定 `DuoHelm`，三平台自写薄封装（Windows 经 `golang.org/x/sys/windows` 调 advapi32 凭据 API、Linux 经 `godbus/dbus/v5` 使用 Secret Service、macOS 调 `/usr/bin/security -i`，Set 之后读回校验），每次调用默认 5 秒超时，超时 / 不可达 / 被锁返回 `ErrUnavailable`，不静默退回文件，`//go:build realkeyring` 手动测试不进默认测试与 CI；`duohelm daemon` 按 `--secrets-backend` 打开它并在 `kernel.start` 审计里报告后端名，不读取任何条目，其余没有调用方；契约见 [密钥库](docs/subsystems/secrets.md)。
  - `kernel/archtest`：用测试锁定包依赖方向（`kernel/cli`、`kernel/tui`、`gateway` 不得依赖 `kernel/internal`，根 `internal` 不得依赖 `kernel`、`gateway`，生产代码不得依赖 `probes/`）、M1 运行时层的依赖方向（R6–R8：`manifest` 不得依赖 `supervisor` / `proctree` / `pluginipc`，`proctree` 与 `pluginipc` 互不依赖且不得依赖 `supervisor`，除 `supervisor` 外的 `kernel/internal` 包不得直接依赖 `proctree`）、M2 本地基础设施层的依赖方向（R9–R15：`store`、`audit`、`config`、`secrets`、`eventbus`、`scheduler` 不得依赖 `supervisor` / `proctree` / `pluginipc`，反向亦然，`eventbus` 是叶子包，`store` 是最底层，`audit` 与 `secrets` 的依赖范围收窄，只有 `store` 可以直接导入 `modernc.org/sqlite`）、M3 控制 API 与客户端的依赖方向（R1 的来源在 M3.7 扩展到 `kernel/client` 与 `kernel/apistate`；R16：`kernel/internal/api` 不得依赖任何其他 `kernel/internal` 包且保持单包；R17：除 `kernel/cmd/duohelm` 与包自身外，任何包（含测试文件）不得直接导入 `kernel/internal/api` 与 `kernel/internal/halt`；R18：`halt` 只依赖 `store`、`audit`、`eventbus`、`scheduler`，不得依赖 `config`、`secrets`、`supervisor`、`proctree`、`pluginipc`、`api`；R19：只有 `kernel/cli` 与 `kernel/cmd/duohelm` 可以直接导入 `github.com/spf13/cobra`；R20：只有 `kernel/tui` 可以直接导入 `github.com/charmbracelet/...`）、桌面外壳与零构建前端的依赖方向（Issue #84 D3，R21：`web` 只能依赖标准库，不得依赖项目内任何包、第三方库或 `import "C"`；R22：独立模块 `desktop/` 的任何包不得依赖 `kernel/internal` 与 `probes`，且 `desktop/go.mod` 的模块路径必须是 `<根模块>/desktop`、必须 `replace <根模块> => ..`、不得 require / replace probes 模块，扫描含 Linux 的 `-tags gtk3` 环境；R23：根模块任何包不得导入 `github.com/wailsapp/...`，根 `go.mod` 不得 require 它）以及 `probes/` 约定。
  - `probes/`：技术可行性探针目录，每个探针是独立 Go 模块，约定见 [probes/README.md](probes/README.md)；目前有探针 P1（[probes/p1-local-ipc](probes/p1-local-ipc/README.md)，本地通信）、探针 P2（[probes/p2-process-tree](probes/p2-process-tree/README.md)，进程树清理）、探针 P3（[probes/p3-secret-store](probes/p3-secret-store/README.md)，系统密钥库三平台对比与口令加密文件兜底方案）、探针 P7（[probes/p7-desktop-shell](probes/p7-desktop-shell/README.md)，桌面外壳 Wails v3 可行性；P7a 进程关系验证、P7b 同源代理与服务端长流验证与 P7c 打包形态与资源占用实测，推荐结论经 Maintainer 确认（门禁 `DESKTOP_SMOKE`），决策记录“客户端形态：桌面外壳”已改为已定（已落地）；Linux 真机内存复测尚无留档，P7 在 CI `xvfb-run` 下实测的 345.3 / 172.3 MB 仍超出原阈值）与探针 P9（[probes/p9-cli-tui](probes/p9-cli-tui/README.md)，无桌面 Linux 与 SSH 下的 daemon + CLI + TUI；仅手动工作流 `probe-p9.yml`，2026-12-13 在 GitHub Actions 的 `debian:12-slim` 容器里实测：26 项必需检查全部 PASS，`TERM` 为 `xterm-256color`、`vt100`、`dumb` 下 TUI 的渲染、急停、解除、退出与终端恢复均通过，结论经 Maintainer 确认，见探针 README 的“实测结论”；决策记录“客户端形态：CLI 与 TUI”已改为已定（已落地））。
  - `sdk/python/`：Python 工具链（`uv` / `ruff` / `pyright` / `pytest`，三平台 CI）与 `duohelm_sdk` 插件运行时（M1.8：读取 `DUOHELM_*` 环境变量、仅回环绑定、Bearer Token 拦截器、内置 `PluginLifecycle`、信号与异步 Shutdown、就绪文件原子发布），经本地路径依赖把 `gen/python`（包名 `duohelm-proto`）装进自己的 `.venv`。
  - `plugins/sim-echo/`：第一个插件，模拟回声（`duohelm.echo.v1.EchoService` 与 `PluginLifecycle`），带延迟响应、主动崩溃、拉起长阻塞孙进程三种测试模式，是 supervisor 端到端测试的真实被测对象；自带 `duohelm.toml`、`pyproject.toml` 与 `uv.lock`。
- **Agent 协作基础设施**（只需 Node.js 与 Git）：
  - Agent 入口与规范：`CLAUDE.md` → `AGENTS.md`、`LESSONS.md`。
  - 仓库守卫与提交信息守卫：`scripts/check-*.mjs`，PR CI 会运行。
  - 每个任务一个独立 worktree：`scripts/new-worktree.*`。
  - 仓库级测试套件锁：`scripts/with-suite-lock.*`，bash 与 PowerShell 两种入口共用同一把锁。
  - 在隔离环境中运行的脚本测试：`scripts/*.test.mjs`。
- **需要额外配置**：夜间复盘审计（`.github/workflows/nightly-audit.yml`）。
  - 需要在仓库 Secrets 中配置 `ANTHROPIC_API_KEY`，并在仓库设置中允许 GitHub Actions 创建 pull request。
  - 首次启用时，请从 `main` 手动触发一次，确认能开出复盘 PR。
  - 未配置时，它只输出提示并成功退出。

## 开发与 Agent 自动化协作

本仓库采用 **Agent-Native 自动化开发 + 工程护栏（Human-on-the-loop）** 研发规范，核心入口与制度如下：

- [CLAUDE.md](CLAUDE.md) / [AGENTS.md](AGENTS.md)：Coding Agent 统一入口与核心硬纪律
- [LESSONS.md](LESSONS.md)：夜间复盘教训库与“三振晋升 → 规则代码化”演进闭环
- [docs/code-standards.md](docs/code-standards.md)：代码、测试（强制 Red-before-Green）、提交审计账本与合入规范
- [docs/subsystems/README.md](docs/subsystems/README.md)：子系统架构契约索引与维护规则
- [docs/contributors.md](docs/contributors.md)：社区 PR 与外部 Issue 代码“先查害、再执行”安全防线与声誉治理
- [docs/agent-operations.md](docs/agent-operations.md)：多 Agent Worktree 隔离、`suite.lock` 测试互斥锁、公开 Issue 信任边界与夜间审计 SOP

## 环境要求与工具链

### 工具链版本

下表是版本的**文档副本**，真源是“真源文件”一列。升级时先改真源，再改本表；`node scripts/check-repo-guards.mjs` 会逐行核对本表与真源，检查 `sdk/python/uv.lock` 把上表里的 Python 包解析到与 `pyproject.toml` 相同的版本，检查工作流里的 `astral-sh/setup-uv`（以及 pip 安装）使用的 uv 版本等于 `UV_VERSION`（禁止用 `astral.sh/uv/.../install.sh|ps1` 安装脚本装 uv），检查所有工作流里的 `task@版本` 与 `go.yml` 一致，并检查本文、`AGENTS.md`、`docs/code-standards.md` 里复述的 `task@版本` 调用命令与“Node.js ≥ N”要求，不一致即报错。

| 工具 | 版本 | 真源文件 |
| --- | --- | --- |
| Go | 1.26.0 | `go.mod` 的 `go` 行 |
| Node.js | ≥ 22 | `.github/workflows/*.yml` 的 `node-version` |
| Buf CLI | v1.76.0 | `Taskfile.yml` 的 `BUF_VERSION` |
| golangci-lint | v2.15.0 | `Taskfile.yml` 的 `GOLANGCI_LINT_VERSION` |
| go-task | v3.55.0 | `.github/workflows/go.yml` 的 `TASK` |
| uv | 0.13.9 | `Taskfile.yml` 的 `UV_VERSION` |
| Python | ≥ 3.11 | `sdk/python/pyproject.toml` 的 `requires-python` |
| ruff | 0.17.6 | `sdk/python/pyproject.toml`（`uv.lock` 须解析到同一版本） |
| pyright | 1.1.414 | 同上 |
| pytest | 9.2.0 | 同上 |
| grpcio | 1.86.0 | 同上 |
| grpcio-tools | 1.86.0 | 同上（必须与 grpcio 同版本：生成代码要求运行期 grpcio 不低于它） |
| protobuf | 7.36.2 | 同上 |
| protoc-gen-go | v1.36.12 | `proto/buf.gen.yaml` |
| protoc-gen-go-grpc | v1.6.2 | `proto/buf.gen.yaml` |
| protoc-gen-connect-go | v1.21.1 | `proto/buf.gen.yaml` |
| connectrpc.com/connect | v1.21.1 | `go.mod`（运行库，必须与 protoc-gen-connect-go 同版本） |

- **Go**：`go.mod` 的 `go` 行是构建与测试要求的最低版本，CI 的构建、测试 job 用 `go-version-file: go.mod` 读取它。内核与网关是纯 Go（无 CGO），CI 用 `CGO_ENABLED=0 go build ./kernel/... ./gateway/...` 验收。
- **Buf、golangci-lint、go-task** 不需要预先安装：`Taskfile.yml` 与 CI 都经 `go run <模块>@<固定版本>` 调用它们，首次运行需要联网下载到 Go 模块缓存，之后走缓存。它们要求的 Go 版本可能比 `go.mod` 里的新，本机 `GOTOOLCHAIN` 保持默认的 `auto` 即可自动取用更新的工具链；设为 `local` 时则需要本机 Go 不低于这些工具要求的版本。
- **Node.js ≥ 22**（与 CI 一致；`node --test "scripts/*.test.mjs"` 的 glob 参数需要 Node 21+）与 **Git ≥ 2.31**（`with-suite-lock` 依赖 `git rev-parse --path-format=absolute`）用于仓库守卫与协作脚本。
- **uv 与 Python 工具**：`uv` 需要预先安装且版本必须等于 `Taskfile.yml` 的 `UV_VERSION`（`scripts/generate-proto.mjs` 会校验本机 uv 版本；CI 经 `astral-sh/setup-uv` 读取同一值安装）。`ruff`、`pyright`、`pytest`、`grpcio`、`grpcio-tools`、`protobuf` 在 `sdk/python/pyproject.toml` 里用 `==` 精确固定并锁进 `sdk/python/uv.lock`，不需要单独安装：`task py:*` 经 `uv run --frozen --directory sdk/python` 在该目录的 `.venv` 里运行（首次运行需要联网下载依赖与 Python 解释器）。
- **Shell**：PowerShell 脚本兼容 Windows PowerShell 5.1 与 PowerShell 7+。`with-suite-lock` 在 Windows 上由 PowerShell 持锁（Git Bash 入口也需要 `powershell.exe` 或 `pwsh.exe`；手动直接运行 `.ps1` 时，默认的脚本执行策略可能拒绝加载，需要像 `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/with-suite-lock.ps1 -- <command...>` 那样加 `-ExecutionPolicy Bypass`），在 Linux 等系统上需要 util-linux 的 `flock`（macOS 默认没有，可 `brew install flock`）。

### 任务入口

`Taskfile.yml` 是 Go、`buf` 与 Python（`uv`）任务的统一入口，Windows、macOS、Linux 上用同一套任务名。本机没有安装 `task` 时用下面的形式（以下把它简写为 `task`）：

```sh
go run github.com/go-task/task/v3/cmd/task@v3.55.0 <任务名>
```

| 任务 | 作用 |
| --- | --- |
| `build` | `go build ./...` |
| `test` | `go test ./...`，本任务不加套件锁（CI 同样直接运行）；多会话并行需要互斥时，在最外层经 `scripts/with-suite-lock.*` 包一次（如 `bash scripts/with-suite-lock.sh -- task test`），严禁嵌套 |
| `fmt:check` | `gofmt -l .` 的输出必须为空 |
| `vet` | `go vet ./...` |
| `lint` | 固定版本的 `golangci-lint`，只扫描根模块（不含 `probes/` 下的独立模块） |
| `buf:lint` | 对 `proto/` 运行 `buf lint` |
| `buf:breaking` | 对比 `BUF_BREAKING_BASE`（默认 `origin/main`）上的契约，检查是否引入破坏性变更 |
| `generate` | 由 `proto/` 重新生成 `gen/go/` 与 `gen/python/`（统一入口 `scripts/generate-proto.mjs`：先 `buf generate`，再经 `uv run` 调 `grpc_tools.protoc`） |
| `generate:check` | 校验入库的 `gen/`（Go 与 Python）与干净目录重新生成的结果一致 |
| `py:sync-plugins` | 按 `uv.lock` 准备 `plugins/sim-echo/.venv`；`task test` 里的 sim-echo 端到端测试直接启动它，必须先执行（`.venv` 缺失时该测试失败而不是跳过；测试本身离线） |
| `py:lint` | `ruff check` 与 `ruff format --check`（`sdk/python` 与 `plugins/sim-echo`） |
| `py:typecheck` | `pyright`（`sdk/python` 与 `plugins/sim-echo`） |
| `py:test` | `pytest`（`sdk/python` 与 `plugins/sim-echo/tests`；没有收集到用例即失败） |
| `web:test` | `node --test "web/lib/*.test.mjs" "web/pages/*.test.mjs"`：`web/` 前端离线单测（无 npm 安装、无构建；要求 Node.js >= 22；含 `web/pages/*.test.mjs` 三个视图与 app 集成测试） |

### 持续集成

- `.github/workflows/ci.yml`：仓库治理守卫（Node），在 Linux 与 Windows 上运行（含 `web/` 前端的 `node --test` 离线单测，与 `task web:test` 同一条命令），另有 PR 提交信息守卫。
- `.github/workflows/go.yml`：
  - Linux、Windows、macOS 三平台运行 `go build`、`go vet`、`gofmt -l`、`go test`，以及 `CGO_ENABLED=0` 的内核与网关构建；
  - 三平台在 `go test` 之前先装固定版本 uv 并执行 `uv sync --frozen --directory plugins/sim-echo`（supervisor 的 sim-echo 端到端测试直接启动该 `.venv`，测试本身不联网）；
  - Linux 与 macOS 另跑 `go test -race ./...`（Windows 的 `-race` 要等 runner 的 C 工具链验证后再启用）；
  - Linux 上运行 `golangci-lint`、`buf lint`、生成物一致性检查（`gen/go` 与 `gen/python`，该 job 先安装固定版本 uv 并按 `uv.lock` 准备 `sdk/python` 依赖），PR 上还有 `buf breaking`。
- `.github/workflows/desktop.yml`（D2e）：桌面外壳（`desktop/` 独立模块，不在 `go.yml` 的 `./...` 之内）的三平台 CI，监听 `push` 到 `main` 与 `pull_request`，带与 `go.yml` 相同口径的 `changes` 检测（纯文档 PR 跳过代码步骤）；Linux、Windows、macOS 各自在 `desktop/` 下运行 `gofmt -l`、`go vet ./...`、`go test ./...`（Linux 与 macOS 加 `-race`；含上述联调回归）、固定版本 `golangci-lint`（版本读自 `Taskfile.yml`）与 `duohelm-desktop` 构建及 `--version` 冒烟；Linux 先安装 `pkg-config libwebkit2gtk-4.1-dev libgtk-3-dev libayatana-appindicator3-dev` 并设 `GOFLAGS=-tags=gtk3`，Windows 设 `CGO_ENABLED=0`。
- `.github/workflows/python.yml`：Linux、Windows、macOS 三平台运行 `task py:lint`、`py:typecheck`、`py:test`，并用 `uv lock --check` 核对 `sdk/python` 与 `plugins/sim-echo` 的 `uv.lock` 没有落后于各自的 `pyproject.toml`。
- **插件的独立虚拟环境**（已落地，M1.8）：插件用 `uv` 管理自己的 `.venv`（`pyproject.toml` + `uv.lock`，同样经本地路径依赖装入 `gen/python`），首个插件是 `plugins/sim-echo/`（M1.8）：它的 `.venv` 与 `sdk/python` 的 `.venv` 相互独立，但 ruff / pyright / pytest 复用 `sdk/python` 固定的工具链，经 `task py:*` 一并检查；`python.yml` 另对它运行 `uv lock --check`，`go.yml` 的 `test` 作业先 `uv sync --frozen --directory plugins/sim-echo` 再跑 `go test`。
- 守卫的 Node 入口、Go / `buf` 的 `task` 入口与 Python 的 `task py:*` 入口彼此独立，互不替代。

### 已约定、尚未落地

下面几项是已确定的约定，但仓库里还没有对应的代码或 CI，**现在不要求遵守，也没有机械守卫**；首批相关代码引入时再落地并移出本节：

- **日志（网关）**：网关用标准库 `log/slog`（目前网关没有任何日志代码；内核侧已落地，见上文 `kernel/internal/supervisor`）。

## 无人值守边界

- **自动恢复，无需人工**：测试锁的持有者崩溃或被杀后，下一个等待者直接接手（无论它用的是 Bash 还是 PowerShell 入口）；夜间复盘的结果分支已推送、但开 PR 失败时，下次运行只补开 PR，不再调用模型。
- **保留原状态，下次自动重试**：夜间复盘没有写出审计摘要、补丁越出 `LESSONS.md` / `docs/code-standards.md` 或改动了水位线、守卫或提交信息检查失败时，不发布、不推进水位线；没有新提交或仍有未关闭的复盘 PR 时直接跳过。
- **必须等人决定**：合入任何 PR（包括复盘 PR 与其中的规则晋升）；水位线格式错误或不在 `main` 历史上时修正 `LESSONS.md` 第 1 行；外部/社区 PR 触发“先查害、再执行”熔断时的裁决，以及运行或吸收公开 Issue 中未获维护者授权作者在正文或评论附带的补丁、脚本或复现代码；等锁超时时排查仍在占锁的进程。

## 本地校验

提交或推送前运行仓库级机械守卫，以及对应的 Go 与 Python 检查（完整清单见 [AGENTS.md](AGENTS.md) 的“本地必跑守卫检查”）：

```sh
node scripts/check-repo-guards.mjs
node --test "scripts/*.test.mjs"
node scripts/check-commit-messages.mjs origin/main..HEAD
```
