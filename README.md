# DuoHelm

DuoHelm 目前处在**平台建设阶段（Issue #7 的 M0，以及 Issue #20 的 M1 内核与插件托管）**：已有 monorepo 骨架、构建与静态检查的工程护栏、Agent 协作基础设施，以及 M1 的**最小插件托管**（`duohelm daemon` 拉起插件目录下的插件并在收到信号时停用），**没有任何业务功能**（调度、事件总线、CLI/TUI 与 Connect API 等属于后续里程碑）。

## 当前交付内容

- **Go 根模块** `github.com/xiaoapple0/duohelm`（版本见下文工具链表）：
  - `kernel/cmd/duohelm`：内核、CLI、TUI 共用二进制的最小入口，支持 `--version` 与最小的 `daemon --plugins-dir <目录> [--runtime-dir <目录>]` 子命令（M1.9：启用插件目录下的全部插件，收到 SIGINT / SIGTERM 后并发有序停用并清理进程树；没有 cobra、Connect API 与 TUI）；M1 的 daemon 不自动创建插件的 `.venv`，缺环境的插件直接进入 `failed`；`kernel/cli`、`kernel/tui` 是占位包。
  - `kernel/internal/manifest`：插件清单（`duohelm.toml`）加载与 fail-closed 校验（纯 Go，无 CGO，经 `github.com/pelletier/go-toml/v2` 解析）：未知键（含大小写写错）、缺失必填项、空串、重复项、越权的 tier/权限组合、非法网络端点与契约声明、非法超时一律报错并返回 nil 清单；另提供 `CheckCompatibility`（对照内核契约表）与 `SupportsPlatform`。只实现 M1 模式，`[gateway.guard]`、`[requires]`、`[ui]` 尚未支持（出现即按未知键拒绝）；由 `supervisor` 在拉起前调用。
  - `kernel/internal/proctree`：跨平台进程树管理原语（纯 Go，无 CGO，按构建标签拆分）：`Start` / `Terminate(grace)` / `Wait` / `PID`。Windows 用 Job Object（`CREATE_SUSPENDED` → 加入 Job → `ResumeThread`，`KILL_ON_JOB_CLOSE` 且不设 `BREAKAWAY_OK`）；Linux / macOS 用独立进程组，并以内核自身二进制重新执行出的 watchdog 子进程（P2 方案 A）在内核被强杀时清理整个进程组。`setsid` / `setpgid` 逃逸的进程不在 POSIX 保证范围内（包注释写明）；由 `supervisor` 统一收口调用（`archtest` R8 禁止其他内部包直接依赖它）。
  - `kernel/internal/pluginipc`：内核与插件的本机通信传输（默认回环 TCP，UDS 备选）、环境变量注入契约、一次性会话 Token 与就绪文件（M1.6）。
  - `kernel/internal/supervisor`：插件进程托管引擎（M1.7）：六状态机、握手校验、Health 探活、退避重启、优雅停用、日志转发与多插件 `Manager`；内核日志用标准库 `log/slog`（插件 stdout / stderr 经它转发，`duohelm daemon` 亦用它记录发现与停机）；契约见 [插件进程托管引擎](docs/subsystems/plugin-supervisor.md)。
  - `gateway/cmd/duohelm-gateway`：独立网关宿主的最小入口，目前只支持 `--version`。
  - `proto/`、`gen/go/` 与 `gen/python/`：用 `buf` 管理的契约（`duohelm.plugin.v1` 的 `PluginLifecycle`、业务无关的 `duohelm.echo.v1` 的 `EchoService`），由 `scripts/generate-proto.mjs` 统一生成 Go 与 Python 代码并入库（`gen/` 是纯生成目录，禁止手工修改），CI 校验它与重新生成的结果一致。
  - `internal/testsandbox`：零污染测试沙箱，把用户目录与临时目录重定向到测试私有目录，清理代理、Git 与 `DUOHELM_` 环境变量，并检查测试启动的后台任务与子进程在测试结束前退出。
  - `internal/netguard`：受控拨号入口，项目自己的网络客户端经它拨号时只能连接本机回环，非回环目标在拨号前即被拒绝（不是整个进程的断网）。
  - `kernel/internal/store`：本地存储底座（M2.2a / M2.2b，纯 Go 驱动 `modernc.org/sqlite`，无 CGO）：数据目录（POSIX 上必须 `0700`，更宽即报错）、`<数据目录>/duohelm.db`、每个连接都生效的 PRAGMA（WAL、外键、`busy_timeout`、`synchronous=FULL`）、只读的 `DB()`、唯一写入口 `WithWriteTx`（进程内串行、开始即取写锁、出错 / panic 回滚）与自研迁移器（`//go:embed migrations`、`schema_migrations`、高版本 Fail-Closed），以及 `<数据目录>/duohelm.lock` 单实例锁（排他、非阻塞的操作系统文件锁，同一目录第二次打开立即返回 `ErrLocked`，进程退出含强杀由系统自动释放）；`store` 自身不含业务表，各业务包带自己的迁移文件；契约见 [本地存储](docs/subsystems/storage.md)。
  - `kernel/internal/audit`：只追加审计哈希链（M2.4a / M2.4b，迁移 `0010_audit.sql`）：`audit_log` 表与拒绝 `UPDATE` / `DELETE` / 覆盖已有 `seq` 的触发器、`actor` / 点分小写 `action` 校验、`payload` 按“规范化（`UseNumber` 保 int64 精度）→ 在副本上递归按键名子串脱敏 → 序列化（≤ 64 KiB）”处理且不改入参、逐字节的 `duohelm.audit.v1` SHA-256 哈希链（固定向量测试锁定）、`Append` 与在调用方写事务内写入的 `AppendTx`（外层回滚不留记录）、时间经可注入时钟；链校验 `Verify`（读池快照内流式校验，逐行按 seq → 列类型 → `prev_hash` → `hash` 顺序检查，返回带首个出错 `seq` 与原因的 `VerifyError`）与链尾锚点 `Head`（已知边界：库内链发现不了末尾整体截断，需外部锚点比对），目前没有调用方接入；契约见 [本地存储](docs/subsystems/storage.md) 的“审计日志”一节。
  - `kernel/internal/config`：配置存储（M2.5，迁移 `0020_config.sql`）：`config_kv` 表按命名空间（`kernel` 或经 `manifest.ValidatePluginID` 校验的插件 id）与键（经 `manifest.ValidateIdentifier` 校验，不复制正则）保存合法 JSON 值（≤ 64 KiB，原样保存）、`Get`（不存在返回 `ErrNotFound`）/ `Set` / `Delete` / `List`（按 key 排序），`Set` / `Delete` 在同一写事务内调用 `audit.AppendTx` 写 `config.change` 审计（`payload` 只含 `namespace` / `key` / `op` / `old_sha256` / `new_sha256`，不记原值），审计失败则配置与审计一并回滚；**严禁存放密钥**（密钥走后续的 `secrets`）；目前没有调用方接入；契约见 [本地存储](docs/subsystems/storage.md) 的“配置存储”一节。
  - `kernel/internal/eventbus`：进程内发布订阅事件总线（M2.3）：点分小写 Topic（非法 Topic 与前缀 panic）、按 `.` 边界的前缀订阅（空前缀订阅全部）、`Publish` 永不阻塞发布者（订阅者缓冲区满时丢弃该条并累计 `Dropped()`）、所有订阅者看到同一全序、`TsNs` 经可注入时钟填写、`Close` 幂等并关闭通道；不持久化、不跨进程，目前没有发布者或订阅者接入；契约见 [进程内事件总线](docs/subsystems/eventbus.md)。
  - `kernel/internal/scheduler`：交易日感知的调度引擎骨架（M2.7a 纯逻辑与类型 + M2.7b 任务持久化与审计，迁移 `0030_scheduler.sql` + M2.7c 运行引擎与重启恢复）：交易时刻与自然日一律按 `Asia/Shanghai` 解释（导入 `time/tzdata`，无系统时区库的平台也可用）、`civil.Date` / `civil.TimeOfDay` 值类型、`Calendar` 接口（`ErrOutOfRange`）与模拟日历 `WeekdayCalendar`（**只按周一至周五，不含节假日，不可用于真实交易**）、测试日历 `FixedCalendar`、任务规格 `Task`（触发器 `TradingDayAt` / `Once`，错过补偿 `MisfireSkip` / `MisfireRunUntil`）与 `Validate`（`ID` 复用 `manifest.ValidateIdentifier`、`Deadline` 须严格晚于触发时刻）、纯函数 `Next(cal, task, after)` / `Prev(cal, task, notAfter)`（日历出错时仍返回当日触发时刻并带 `CalendarErr`，非交易日连续扫描上限 400 个自然日）；M2.7b 增加：`sched_task` / `sched_run` 表（`(task_id, scheduled_for_ns)` 唯一）、`Store.Upsert`（先 `Task.Validate`）/ `Delete` 与 `audit.AppendTx` 在同一写事务里写 `scheduler.task.upsert` / `scheduler.task.delete` 审计、运行记录读写、严格解码的版本化规格 JSON、`Registry.RegisterHandler`（重复注册返回错误；M2 无生产 handler）；M2.7c 增加：可注入时钟 `Clock` 驱动的运行引擎 `Engine`（`Start` / `Stop` / `Reload`；到点依次检查启用状态 → 日历（`CalendarErr` 记 `skipped / calendar_unavailable`）→ 放行检查 `Gate`（默认 `AllowAll`）→ handler 是否已注册 → 同任务防重叠（`previous_still_running`），通过后生成 128 位随机十六进制 `run_id`、记 `running`、带超时（默认 5 分钟）在独立协程调用 handler，流转 `succeeded` / `failed`，panic 被捕获、错误文本按 rune 边界截断到 1 KiB）、经 `eventbus` 发布 `scheduler.run.{started,finished,skipped,missed}`、内核重启恢复（遗留 `running` 改为 `failed / kernel_restarted`，对每个启用任务只处理最近一次错过的触发，按 `Misfire` 补跑或记 `missed`）、`Store.FinishRun` / `FailRunning`；目前没有调用方接入（daemon 装配属 M2.8b）；契约见 [交易日感知的调度引擎](docs/subsystems/scheduler.md)。
  - `kernel/internal/secrets`：密钥库（M2.6a，纯 Go，无 CGO）：`Store` 接口（`Set` / `Get` / `Delete`）、可判别错误（`ErrNotFound` / `ErrUnavailable` / `ErrBadPassphrase` / `ErrCorrupted` 等）与 `Open`（`Backend` 必须显式选择 `keyring` 或 `file`，不做静默回退）；`id` 先经 `manifest.ValidateIdentifier` 再限定小写 `^[a-z0-9_][a-z0-9_.-]*# DuoHelm

DuoHelm 目前处在**平台建设阶段（Issue #7 的 M0，以及 Issue #20 的 M1 内核与插件托管）**：已有 monorepo 骨架、构建与静态检查的工程护栏、Agent 协作基础设施，以及 M1 的**最小插件托管**（`duohelm daemon` 拉起插件目录下的插件并在收到信号时停用），**没有任何业务功能**（调度、事件总线、CLI/TUI 与 Connect API 等属于后续里程碑）。

## 当前交付内容

- **Go 根模块** `github.com/xiaoapple0/duohelm`（版本见下文工具链表）：
  - `kernel/cmd/duohelm`：内核、CLI、TUI 共用二进制的最小入口，支持 `--version` 与最小的 `daemon --plugins-dir <目录> [--runtime-dir <目录>]` 子命令（M1.9：启用插件目录下的全部插件，收到 SIGINT / SIGTERM 后并发有序停用并清理进程树；没有 cobra、Connect API 与 TUI）；M1 的 daemon 不自动创建插件的 `.venv`，缺环境的插件直接进入 `failed`；`kernel/cli`、`kernel/tui` 是占位包。
  - `kernel/internal/manifest`：插件清单（`duohelm.toml`）加载与 fail-closed 校验（纯 Go，无 CGO，经 `github.com/pelletier/go-toml/v2` 解析）：未知键（含大小写写错）、缺失必填项、空串、重复项、越权的 tier/权限组合、非法网络端点与契约声明、非法超时一律报错并返回 nil 清单；另提供 `CheckCompatibility`（对照内核契约表）与 `SupportsPlatform`。只实现 M1 模式，`[gateway.guard]`、`[requires]`、`[ui]` 尚未支持（出现即按未知键拒绝）；由 `supervisor` 在拉起前调用。
  - `kernel/internal/proctree`：跨平台进程树管理原语（纯 Go，无 CGO，按构建标签拆分）：`Start` / `Terminate(grace)` / `Wait` / `PID`。Windows 用 Job Object（`CREATE_SUSPENDED` → 加入 Job → `ResumeThread`，`KILL_ON_JOB_CLOSE` 且不设 `BREAKAWAY_OK`）；Linux / macOS 用独立进程组，并以内核自身二进制重新执行出的 watchdog 子进程（P2 方案 A）在内核被强杀时清理整个进程组。`setsid` / `setpgid` 逃逸的进程不在 POSIX 保证范围内（包注释写明）；由 `supervisor` 统一收口调用（`archtest` R8 禁止其他内部包直接依赖它）。
  - `kernel/internal/pluginipc`：内核与插件的本机通信传输（默认回环 TCP，UDS 备选）、环境变量注入契约、一次性会话 Token 与就绪文件（M1.6）。
  - `kernel/internal/supervisor`：插件进程托管引擎（M1.7）：六状态机、握手校验、Health 探活、退避重启、优雅停用、日志转发与多插件 `Manager`；内核日志用标准库 `log/slog`（插件 stdout / stderr 经它转发，`duohelm daemon` 亦用它记录发现与停机）；契约见 [插件进程托管引擎](docs/subsystems/plugin-supervisor.md)。
  - `gateway/cmd/duohelm-gateway`：独立网关宿主的最小入口，目前只支持 `--version`。
  - `proto/`、`gen/go/` 与 `gen/python/`：用 `buf` 管理的契约（`duohelm.plugin.v1` 的 `PluginLifecycle`、业务无关的 `duohelm.echo.v1` 的 `EchoService`），由 `scripts/generate-proto.mjs` 统一生成 Go 与 Python 代码并入库（`gen/` 是纯生成目录，禁止手工修改），CI 校验它与重新生成的结果一致。
  - `internal/testsandbox`：零污染测试沙箱，把用户目录与临时目录重定向到测试私有目录，清理代理、Git 与 `DUOHELM_` 环境变量，并检查测试启动的后台任务与子进程在测试结束前退出。
  - `internal/netguard`：受控拨号入口，项目自己的网络客户端经它拨号时只能连接本机回环，非回环目标在拨号前即被拒绝（不是整个进程的断网）。
  - `kernel/internal/store`：本地存储底座（M2.2a / M2.2b，纯 Go 驱动 `modernc.org/sqlite`，无 CGO）：数据目录（POSIX 上必须 `0700`，更宽即报错）、`<数据目录>/duohelm.db`、每个连接都生效的 PRAGMA（WAL、外键、`busy_timeout`、`synchronous=FULL`）、只读的 `DB()`、唯一写入口 `WithWriteTx`（进程内串行、开始即取写锁、出错 / panic 回滚）与自研迁移器（`//go:embed migrations`、`schema_migrations`、高版本 Fail-Closed），以及 `<数据目录>/duohelm.lock` 单实例锁（排他、非阻塞的操作系统文件锁，同一目录第二次打开立即返回 `ErrLocked`，进程退出含强杀由系统自动释放）；`store` 自身不含业务表，各业务包带自己的迁移文件；契约见 [本地存储](docs/subsystems/storage.md)。
  - `kernel/internal/audit`：只追加审计哈希链（M2.4a / M2.4b，迁移 `0010_audit.sql`）：`audit_log` 表与拒绝 `UPDATE` / `DELETE` / 覆盖已有 `seq` 的触发器、`actor` / 点分小写 `action` 校验、`payload` 按“规范化（`UseNumber` 保 int64 精度）→ 在副本上递归按键名子串脱敏 → 序列化（≤ 64 KiB）”处理且不改入参、逐字节的 `duohelm.audit.v1` SHA-256 哈希链（固定向量测试锁定）、`Append` 与在调用方写事务内写入的 `AppendTx`（外层回滚不留记录）、时间经可注入时钟；链校验 `Verify`（读池快照内流式校验，逐行按 seq → 列类型 → `prev_hash` → `hash` 顺序检查，返回带首个出错 `seq` 与原因的 `VerifyError`）与链尾锚点 `Head`（已知边界：库内链发现不了末尾整体截断，需外部锚点比对），目前没有调用方接入；契约见 [本地存储](docs/subsystems/storage.md) 的“审计日志”一节。
  - `kernel/internal/config`：配置存储（M2.5，迁移 `0020_config.sql`）：`config_kv` 表按命名空间（`kernel` 或经 `manifest.ValidatePluginID` 校验的插件 id）与键（经 `manifest.ValidateIdentifier` 校验，不复制正则）保存合法 JSON 值（≤ 64 KiB，原样保存）、`Get`（不存在返回 `ErrNotFound`）/ `Set` / `Delete` / `List`（按 key 排序），`Set` / `Delete` 在同一写事务内调用 `audit.AppendTx` 写 `config.change` 审计（`payload` 只含 `namespace` / `key` / `op` / `old_sha256` / `new_sha256`，不记原值），审计失败则配置与审计一并回滚；**严禁存放密钥**（密钥走后续的 `secrets`）；目前没有调用方接入；契约见 [本地存储](docs/subsystems/storage.md) 的“配置存储”一节。
  - `kernel/internal/eventbus`：进程内发布订阅事件总线（M2.3）：点分小写 Topic（非法 Topic 与前缀 panic）、按 `.` 边界的前缀订阅（空前缀订阅全部）、`Publish` 永不阻塞发布者（订阅者缓冲区满时丢弃该条并累计 `Dropped()`）、所有订阅者看到同一全序、`TsNs` 经可注入时钟填写、`Close` 幂等并关闭通道；不持久化、不跨进程，目前没有发布者或订阅者接入；契约见 [进程内事件总线](docs/subsystems/eventbus.md)。
  - `kernel/internal/scheduler`：交易日感知的调度引擎骨架（M2.7a 纯逻辑与类型 + M2.7b 任务持久化与审计，迁移 `0030_scheduler.sql` + M2.7c 运行引擎与重启恢复）：交易时刻与自然日一律按 `Asia/Shanghai` 解释（导入 `time/tzdata`，无系统时区库的平台也可用）、`civil.Date` / `civil.TimeOfDay` 值类型、`Calendar` 接口（`ErrOutOfRange`）与模拟日历 `WeekdayCalendar`（**只按周一至周五，不含节假日，不可用于真实交易**）、测试日历 `FixedCalendar`、任务规格 `Task`（触发器 `TradingDayAt` / `Once`，错过补偿 `MisfireSkip` / `MisfireRunUntil`）与 `Validate`（`ID` 复用 `manifest.ValidateIdentifier`、`Deadline` 须严格晚于触发时刻）、纯函数 `Next(cal, task, after)` / `Prev(cal, task, notAfter)`（日历出错时仍返回当日触发时刻并带 `CalendarErr`，非交易日连续扫描上限 400 个自然日）；M2.7b 增加：`sched_task` / `sched_run` 表（`(task_id, scheduled_for_ns)` 唯一）、`Store.Upsert`（先 `Task.Validate`）/ `Delete` 与 `audit.AppendTx` 在同一写事务里写 `scheduler.task.upsert` / `scheduler.task.delete` 审计、运行记录读写、严格解码的版本化规格 JSON、`Registry.RegisterHandler`（重复注册返回错误；M2 无生产 handler）；M2.7c 增加：可注入时钟 `Clock` 驱动的运行引擎 `Engine`（`Start` / `Stop` / `Reload`；到点依次检查启用状态 → 日历（`CalendarErr` 记 `skipped / calendar_unavailable`）→ 放行检查 `Gate`（默认 `AllowAll`）→ handler 是否已注册 → 同任务防重叠（`previous_still_running`），通过后生成 128 位随机十六进制 `run_id`、记 `running`、带超时（默认 5 分钟）在独立协程调用 handler，流转 `succeeded` / `failed`，panic 被捕获、错误文本按 rune 边界截断到 1 KiB）、经 `eventbus` 发布 `scheduler.run.{started,finished,skipped,missed}`、内核重启恢复（遗留 `running` 改为 `failed / kernel_restarted`，对每个启用任务只处理最近一次错过的触发，按 `Misfire` 补跑或记 `missed`）、`Store.FinishRun` / `FailRunning`；目前没有调用方接入（daemon 装配属 M2.8b）；契约见 [交易日感知的调度引擎](docs/subsystems/scheduler.md)。
 且 1–128 字节，值上限 2560 字节；口令加密文件后端 `<数据目录>/secrets.enc`（Argon2id `memory_kib=131072` / `time=3` / `threads=4` + 32 字节盐，XChaCha20-Poly1305 逐条加密且 AAD 为条目 id，首次创建即写入 `check` 校验块使空库也能发现错误口令，`version` / `alg` / `kdf` 上下限在运行 Argon2 之前检查，临时文件 + `fsync` + 原子重命名，口令从 `0600` 文件读取且只去末尾一个换行，POSIX 上 `0600` 权限检查）；**Windows 不检查文件权限（已知限制）**；系统密钥库后端（`keyring`）属 M2.6b，当前选择它返回 `ErrUnavailable`；目前没有调用方接入；契约见 [密钥库](docs/subsystems/secrets.md)。
  - `kernel/archtest`：用测试锁定包依赖方向（`kernel/cli`、`kernel/tui`、`gateway` 不得依赖 `kernel/internal`，根 `internal` 不得依赖 `kernel`、`gateway`，生产代码不得依赖 `probes/`）、M1 运行时层的依赖方向（R6–R8：`manifest` 不得依赖 `supervisor` / `proctree` / `pluginipc`，`proctree` 与 `pluginipc` 互不依赖且不得依赖 `supervisor`，除 `supervisor` 外的 `kernel/internal` 包不得直接依赖 `proctree`）以及 `probes/` 约定。
  - `probes/`：技术可行性探针目录，每个探针是独立 Go 模块，约定见 [probes/README.md](probes/README.md)；目前有探针 P1（[probes/p1-local-ipc](probes/p1-local-ipc/README.md)，本地通信）、探针 P2（[probes/p2-process-tree](probes/p2-process-tree/README.md)，进程树清理）与探针 P3（[probes/p3-secret-store](probes/p3-secret-store/README.md)，系统密钥库三平台对比与口令加密文件兜底方案）。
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

### 持续集成

- `.github/workflows/ci.yml`：仓库治理守卫（Node），在 Linux 与 Windows 上运行，另有 PR 提交信息守卫。
- `.github/workflows/go.yml`：
  - Linux、Windows、macOS 三平台运行 `go build`、`go vet`、`gofmt -l`、`go test`，以及 `CGO_ENABLED=0` 的内核与网关构建；
  - 三平台在 `go test` 之前先装固定版本 uv 并执行 `uv sync --frozen --directory plugins/sim-echo`（supervisor 的 sim-echo 端到端测试直接启动该 `.venv`，测试本身不联网）；
  - Linux 与 macOS 另跑 `go test -race ./...`（Windows 的 `-race` 要等 runner 的 C 工具链验证后再启用）；
  - Linux 上运行 `golangci-lint`、`buf lint`、生成物一致性检查（`gen/go` 与 `gen/python`，该 job 先安装固定版本 uv 并按 `uv.lock` 准备 `sdk/python` 依赖），PR 上还有 `buf breaking`。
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
