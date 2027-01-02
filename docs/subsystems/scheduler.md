# 交易日感知的调度引擎（Scheduler）

本参考文档描述内核的调度引擎 `kernel/internal/scheduler`。它描述 M2.7a 的纯逻辑与类型、M2.7b 的任务持久化与审计、运行记录读写与进程内回调注册，以及 M2.7c 的运行引擎、放行检查、事件发布与重启恢复。

> **现状**：本包只定义日历接口 `Calendar` 与测试实现 `FixedCalendar`；daemon 用的日历是 [`marketdata/calendar`](marketdata.md) 保存在行情库里的 baostock 交易日历。目前只有一个生产任务：历史行情更新 `marketdata.history_update`（见 [行情契约与基础类型](marketdata.md) 的“历史更新任务”）；调度器不调用插件（调度目标只会是内核进程内注册的 Go 回调）。
>
> **只有 daemon 一个调用方**：`duohelm daemon`（M2.8b）在启动时创建引擎（日历为本地保存的交易日历、事件总线、handler 注册表）：先注册历史行情更新的 handler 并用 `Ensure` 登记任务，再 `Start`；插件发起启用后启动日历更新，日历内容变化时调用 `Reload`，停机时在停用插件之后 `Stop`；顺序见 [plugin-supervisor.md](plugin-supervisor.md) 的“daemon 装配与信号停机”。M3.3 起 `Gate` 是全局急停的 `halt.Controller`（急停时触发被拦截、记为跳过，原因 `halted`），详见 [控制 API](control-api.md) 的“daemon 中的装配（M3.3）”。历史行情更新任务使用任务级超时（4 小时，其他任务仍是默认 5 分钟）；测试另经 `daemonConfig.setupScheduler` 注册测试 handler。

## 职责与边界

- **负责**（M2.7a）：
  - 交易所时区：`Asia/Shanghai`，并经 `time/tzdata` 保证没有系统时区数据库的平台也能加载；
  - 值类型 `civil.Date`（年-月-日）与 `civil.TimeOfDay`（时:分:秒）；
  - 交易日历接口 `Calendar`、`ErrOutOfRange`，以及测试实现 `FixedCalendar`；
  - 任务规格 `Task`、触发器 `TradingDayAt` / `Once`、错过补偿策略 `MisfireSkip` / `MisfireRunUntil` 与校验 `Task.Validate`；
  - 纯函数 `Next` / `Prev`：给定任务与时刻，算出下一次 / 最近一次应触发时刻。
- **负责**（M2.7b）：
  - 迁移 `0030_scheduler.sql`：`sched_task`（任务）与 `sched_run`（运行记录，`(task_id, scheduled_for_ns)` 唯一）；
  - `Store`：任务 `Upsert` / `Ensure` / `Delete` / `Get` / `List`（写操作与审计同事务）、运行记录 `InsertRun` / `GetRun` / `FindRun` / `ListRuns` / `ListRunsDesc`；
  - 任务规格 JSON 的编码与严格解码；
  - `Registry`：进程内回调注册 `RegisterHandler`，以及回调类型 `HandlerFunc` 与 `RunInfo`。
- **负责**（M2.7c）：
  - `Clock` / `Timer` 可注入时钟接口与 `SystemClock`；
  - `Engine`（`NewEngine` / `Start` / `Stop` / `Reload`）：触发循环、检查链、同任务防重叠、handler 的超时与 panic 处理、`sched_run` 的状态流转、`run_id` 生成；
  - 放行检查接口 `Gate` 与默认实现 `AllowAll`（全局急停 `kernel/internal/halt` 的 `Controller` 实现了它，见 [halt.md](halt.md)；daemon 自 M3.3 起把它设为 `Options.Gate`，不再用默认 `AllowAll`）；
  - 事件发布（`scheduler.run.{started,finished,skipped,missed}`，Payload 为 `RunEvent`）；
  - 内核重启恢复（遗留 `running` → `failed / kernel_restarted`，错过触发的补跑或 `missed`）；
  - `Store.FinishRun` / `Store.FailRunning`（运行记录的状态流转）。
- **不负责**：交易日历数据的保存与更新（见 [行情契约与基础类型](marketdata.md) 的“交易日历”）、“交易日内偏移”与条件触发、调用插件。
- 依赖方向：依赖 [`manifest`](../../kernel/internal/manifest/validate.go) 的 `ValidateIdentifier`（任务 ID、Handler、Exchange、run_id 的格式）、[`store`](../../kernel/internal/store/tx.go)（`WithWriteTx`）、[`audit`](../../kernel/internal/audit/audit.go)（`AppendTx`、`Clock`）与 [`eventbus`](../../kernel/internal/eventbus/bus.go)（发布事件，叶子包）；不读取系统时间（时间经 `Clock` / `audit.Clock` 注入，只有 `clock.go` 例外）。该依赖方向由 `archtest` 规则 R9（不依赖 `supervisor`、`proctree`、`pluginipc`）与 R11（它们也不得反向依赖 `scheduler`）机械锁定，见 [本地存储](storage.md) 的“包依赖方向”一节。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约（骨架声明、时区与夏令时假设、已知限制） | [`kernel/internal/scheduler/doc.go`](../../kernel/internal/scheduler/doc.go) 的包注释 |
| 时区 `Location` 与 `time/tzdata` 导入 | [`kernel/internal/scheduler/tz.go`](../../kernel/internal/scheduler/tz.go) |
| `Calendar`、`ErrOutOfRange`、`FixedCalendar` | [`kernel/internal/scheduler/calendar.go`](../../kernel/internal/scheduler/calendar.go) |
| `Task`、`Trigger`、`MisfirePolicy`、`Validate` | [`kernel/internal/scheduler/task.go`](../../kernel/internal/scheduler/task.go) |
| `Next` / `Prev`、`Occurrence`、`MaxScanDays`、`ErrNoOccurrence`、`ErrScanLimit` | [`kernel/internal/scheduler/occurrence.go`](../../kernel/internal/scheduler/occurrence.go) |
| `civil.Date`、`civil.TimeOfDay` | [`kernel/internal/scheduler/civil/civil.go`](../../kernel/internal/scheduler/civil/civil.go) |
| `Store`（`Upsert` / `Ensure` / `Delete` / `Get` / `List`、运行记录读写）、`Run`、`RunStatus`、错误值、审计 action | [`kernel/internal/scheduler/store.go`](../../kernel/internal/scheduler/store.go) |
| 任务规格 JSON 的格式、编码与严格解码 | [`kernel/internal/scheduler/spec.go`](../../kernel/internal/scheduler/spec.go) |
| `Registry`、`RegisterHandler`、`HandlerFunc`、`RunInfo`、`ErrHandlerExists` | [`kernel/internal/scheduler/handler.go`](../../kernel/internal/scheduler/handler.go) |
| `Clock`、`Timer`、`SystemClock`（唯一允许读取系统时间与创建定时器的文件） | [`kernel/internal/scheduler/clock.go`](../../kernel/internal/scheduler/clock.go) |
| `Engine`、`Options`、`Gate`、`AllowAll`、触发循环、检查链、handler 执行与超时、`Start` / `Stop` / `Reload` | [`kernel/internal/scheduler/engine.go`](../../kernel/internal/scheduler/engine.go) |
| 重启恢复（遗留 `running`、最近一次错过的触发与 `Misfire` 处理） | [`kernel/internal/scheduler/recover.go`](../../kernel/internal/scheduler/recover.go) |
| 事件 Topic、`RunEvent`、`reason` 取值与截断 | [`kernel/internal/scheduler/events.go`](../../kernel/internal/scheduler/events.go) |
| 运行记录状态流转（`FinishRun`、`FailRunning`） | [`kernel/internal/scheduler/store.go`](../../kernel/internal/scheduler/store.go) |
| 表结构（`sched_task`、`sched_run`）与约束 | [`kernel/internal/store/migrations/0030_scheduler.sql`](../../kernel/internal/store/migrations/0030_scheduler.sql) |

## 主运行时路径

纯函数与同步的持久化调用（M2.7a / M2.7b）：

1. `Next(cal, task, after)`：校验触发器 → 取 `Asia/Shanghai` → 按触发器类型计算：
   - `Once`：`At` 严格晚于 `after` 则返回它，否则 `ErrNoOccurrence`；**不查询日历**（`cal` 可为 nil）；
   - `TradingDayAt`：从 `after` 所在的上海自然日起逐日检查，只检查触发时刻严格晚于 `after` 的日子，把交易日的触发时刻返回，见下文“重要约束”。
2. `Prev(cal, task, notAfter)`：与 `Next` 对称，向过去逐日扫描，返回触发时刻**不晚于** `notAfter` 的最近一次（供重启恢复使用）。

3. `Store.Upsert(ctx, Task)`：先 `Task.Validate`（不合法返回 `ErrInvalid`，不写库、不写审计）→ 编码规格 JSON → 在一个 `store.WithWriteTx` 里写 `sched_task`（`ON CONFLICT (id) DO UPDATE`）并 `audit.AppendTx` 追加 `scheduler.task.upsert`。
4. `Store.Ensure(ctx, Task)`：与 `Upsert` 相同的校验与编码 → 在一个写事务里读旧行、比较，只有不存在或规格不同才写入（规则见下文“按需写入”）。
5. `Store.Delete(ctx, id)`：同一个写事务里读取旧行 → 删除 → `audit.AppendTx` 追加 `scheduler.task.delete`；任务不存在返回 `ErrNotFound`，不写审计。
6. `Store.InsertRun`：校验后 `INSERT ... ON CONFLICT (task_id, scheduled_for_ns) DO NOTHING`，未写入任何行即返回 `ErrRunExists`。
7. `Registry.RegisterHandler(name, fn)`：注册进程内回调。

运行引擎的路径见下文“运行引擎（M2.7c）”。

**与 Issue #36 草案写法的差异**：

- 任务级超时：草案写“任务级可配置，默认 5 分钟”，但任务规格 JSON 已固化为 v1，不为超时新增字段；因此用 `Options.DefaultTimeout`（默认 5 分钟）与可选的 `Options.TaskTimeout func(Task) time.Duration`（每次运行先问它，返回值大于 0 则覆盖默认值）实现；daemon 用它给历史行情更新任务 4 小时超时。
- 引擎方法 `Reload`：草案没有。`Store.Upsert` / `Ensure` / `Delete` 不通知引擎，所以 `Start` 之后任务有变更时调用 `Reload`（触发时仍会重新读取任务，见下文）；daemon 的任务登记在 `Start` 之前完成，运行中只在交易日历内容变化时调用 `Reload`（重算规则见下文“Reload”）。
- 放行检查接口 `Allow(ctx, task) (bool, reason string)` 按草案实现；引擎构造是 `NewEngine(Options)`，`Options` 必填 `Store`、`Registry`、`Calendar`。
- `Next` / `Prev` 比草案多一个 `cal Calendar` 参数（`Next(cal, task, after)`），因为纯函数没有其他途径取得交易日历。
- 持久化入口是 `Store` 的方法（`NewStore(st, log, clock)`），`RegisterHandler` 是 `Registry` 的方法而不是包级函数：注册表按实例隔离，测试之间不共享已注册的名字。`Upsert` / `Ensure` / `Delete` 没有 actor 参数，审计 actor 固定为 `kernel`。

## 状态转换

`Next` / `Prev` 是纯函数，无状态：本包没有可变的全局状态（只有缓存的时区对象），结果完全由入参决定。

**`Engine`**：`new` →（`Start`）→ `running` →（`Stop`）→ `stopped`，不可逆；`new` 也可直接 `Stop` 进入 `stopped`；`Start` 失败（读取 / 恢复出错）或 `Start` 期间被 `Stop` 同样进入 `stopped`。只能 `Start` 一次：重复 `Start` 返回 `ErrAlreadyStarted`，`Stop` 之后 `Start` 返回 `ErrEngineStopped`；`Stop` 幂等。

**运行记录**：`running` →（handler 返回或超时）→ `succeeded` / `failed`；`skipped` 与 `missed` 一经写入即终态，从不经过 `running`。`FinishRun` 只作用于 `running` 的记录，绝不覆盖已结束的记录。

## 重要约束

- **时区**：交易时刻与“自然日”一律按 `Asia/Shanghai` 解释。任何传入的 `time.Time`（如 UTC）都先换算到上海再取日期；返回的 `Occurrence.At` 恒为上海时区。假定该时区没有夏令时（1991 年起如此）。加载失败返回错误，不退回 UTC 或本地时区。
- **`time/tzdata`**：`tz.go` 导入它使二进制自带时区数据（增大约 450 KiB）。测试在子进程里把 `ZONEINFO` 与 `GOROOT` 指向空目录证明仍能加载，并有静态检查保证导入存在；Linux / macOS 上系统时区目录仍在，所以那里的子进程用例本身不能证明嵌入数据生效，由静态检查兜底。
- **Fail-Closed 日历**：`Calendar` 返回任何错误（含 `ErrOutOfRange`）都是“未知”，不是“非交易日”。`TradingDayAt` 遇到日历错误时**仍返回该自然日的触发时刻**，并把错误放进 `Occurrence.CalendarErr`；调用方必须按 fail-closed 处理：带着错误时绝不直接执行，也不能当作非交易日，而不是静默不触发或空转。运行引擎到点时会再查一次日历（见“到点复查日历”），仍然出错才记 `skipped`（原因 `calendar_unavailable`）。非交易日（`false, nil`）则被跳过。`Calendar` 实现必须并发安全且不能阻塞：引擎持锁时与不持锁时都会调用它。
- **扫描上限**：连续 `MaxScanDays`（400）个会向日历提问的自然日都不是交易日，返回 `ErrScanLimit`（例如稀疏的 `FixedCalendar`）；`after`（`Prev` 则是 `notAfter`）所在自然日若触发时刻已不合格则不计入。`ErrNoOccurrence`（仅 `Once`）、`ErrScanLimit` 与 `ErrOutOfRange` 各自可用 `errors.Is` 区分。
- **边界**：`Next` 严格晚于 `after`；`Prev` 不晚于 `notAfter`。
- **日历实现**：生产实现只接受 `sse` 与 `szse`（见 [行情契约与基础类型](marketdata.md)）；`FixedCalendar` 按交易所列出交易日，未列出的交易所返回错误（未知不等于非交易日），已列出交易所的集合之外是非交易日。
- **`Task.Validate`**：合并报告全部问题。`ID`、`Handler`、`Exchange` 都用 `manifest.ValidateIdentifier`；`Trigger`、`Misfire` 必填且只接受 `TradingDayAt` / `Once`、`MisfireSkip` / `MisfireRunUntil` 的**值**（指针、typed nil 与其他实现被拒绝）；时刻须在 `00:00:00` 至 `23:59:59`；`Once.At` 不得为零值；`MisfireRunUntil.Deadline` 必须**严格晚于**同一上海自然日内的触发时刻（`Once` 按上海日期与时刻比较，含小数秒）。`Upsert` 与 `Ensure` 写入前必须先调用它。
- **不读取系统时间**：本包与 `civil` 的非测试代码不得使用 `time.Now`、`time.After`、定时器等，也不得使用基于墙钟的 `context.WithTimeout` / `WithDeadline`（含 `Cause` 变体），由 [`guard_test.go`](../../kernel/internal/scheduler/guard_test.go) 机械检查；唯一的豁免是整个 `clock.go` 文件（口径是文件级，点导入一律判违规）。

## 持久化与审计（M2.7b）

**表结构**（`0030_scheduler.sql`，迁移只增不改）：

- `sched_task(id TEXT PRIMARY KEY, spec BLOB NOT NULL, enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)), updated_at_ns INTEGER NOT NULL)`：`updated_at_ns` 经可注入的 `audit.Clock` 在写事务内读取。
- `sched_run(run_id TEXT PRIMARY KEY, task_id, scheduled_for_ns, started_at_ns, finished_at_ns, status CHECK (status IN ('running','succeeded','failed','skipped','missed')), reason TEXT NOT NULL DEFAULT '', UNIQUE (task_id, scheduled_for_ns))`：唯一约束保证同一任务的同一次触发只记一条、不重复执行。**不设外键**：删除任务保留它的历史运行记录；因此同 ID 的任务被删除后重建，同一触发时刻（例如同一个 `Once.At`）仍会命中唯一约束。

**规格 JSON**（`sched_task.spec`，版本 `v: 1`）：`id` 与 `enabled` **只存在于表的列里**，不进 JSON（同一事实只有一份真相源，不会互相漂移）；JSON 含 `handler`、`trigger`、`misfire`：

| 字段 | 取值 |
| --- | --- |
| `trigger` | `{"type":"trading_day_at","exchange":"…","at":{"hour":H,"minute":M,"second":S}}` 或 `{"type":"once","once_at":"<UTC 的 RFC 3339 纳秒>"}` |
| `misfire` | `{"type":"skip"}` 或 `{"type":"run_until","deadline":{"hour":H,"minute":M,"second":S}}` |

`Once.At` 统一换算到 UTC 再按 RFC 3339（含纳秒）编码：同一时刻总是得到相同字节，不受 `UnixNano` 的年份范围限制；读回的 `Once.At` 是 UTC 时区，与原值 `Equal`（不一定 `==`）。年份超出 0000–9999 时编码失败，`Upsert` / `Ensure` 返回 `ErrInvalid`。

**严格解码**（读取时）：未知字段、未知版本、未知类型标签、类型不匹配的字段（如 `trading_day_at` 带 `once_at`）、缺失或为 `null` 的时刻字段（`at` / `deadline` 必须同时有 `hour`、`minute`、`second`，不会悄悄当作 0）、尾部多余内容、`enabled` 列不是 0 / 1、解码后 `Task.Validate` 不通过，以及原始字节不是规范形式，都返回错误。`Get` 返回非 `ErrNotFound` 的错误；`List` 只要有一行损坏就**整体失败**（错误里带任务 ID），不跳过该行——读取失败是“未知”，不是“没有这个任务”。**规范形式比对**：标准库 `encoding/json` 对键名大小写不敏感、重复键取最后一个、容忍空白与键序差异，所以解码并 `Validate` 通过后，还会把结果按写入时的同一编码（`encodeSpec`，确定性）重新编码，与列里的原始字节逐字节比对，不一致即报错。大小写变体、重复键、多余空白、键序不同等任何非本包写出的写法都因此被拒绝（fail-closed）。

**按需写入（`Ensure`）**：用于内核每次启动时登记任务。读取、比较与写入在同一个 `WithWriteTx` 里，并发调用不会重复新建。

| 库里的情况 | 处理 | `enabled` | 审计 |
| --- | --- | --- | --- |
| 没有这一行 | 新建 | 用传入值 | `scheduler.task.upsert`，`created: true` |
| 规格相同 | 不执行任何写语句，返回 nil（`updated_at_ns` 不变） | 不变 | 无 |
| 规格不同 | 更新 `spec` 与 `updated_at_ns` | 保留库里的值 | `scheduler.task.upsert`，`created: false`，`enabled` 为保留的值 |
| 读取失败、规格损坏或 `enabled` 非法 | 返回错误，不覆盖 | 不变 | 无 |

“规格相同”指已有行通过严格解码后，原始字节与新任务的编码逐字节相同（同一时刻、不同时区写法的 `Once` 算相同）。只有 `Enabled` 不同也算相同，要改启用状态用 `Upsert`。不变的任务不刷新 `updated_at_ns`，所以重启时再次登记后，停机期间错过的触发仍按 `Misfire` 处理；`Upsert` 则总是写入并刷新。应在 `Engine.Start` 之前调用 `Ensure`，之后调用要再 `Reload`。

**审计**（`actor` 固定为 `kernel`，`payload` 经审计层规范化，键按字典序）：

| action | payload |
| --- | --- |
| `scheduler.task.upsert` | `task_id`、`enabled`、`created`（新建为 `true`，覆盖为 `false`；`Ensure` 没有写入时不产生审计）、`spec`（刚写入的规格 JSON） |
| `scheduler.task.delete` | `task_id`、`enabled`、`spec`（被删任务的规格）；被删行的规格不是合法 JSON 时改记 `spec_corrupt: true`，保证损坏的行仍可删除 |

`enabled` 在 payload 里，所以启用 / 停用也会留下审计。payload 的键名都不含审计脱敏的子串（`secret`、`token` 等）。

**运行记录**：`InsertRun` 校验 `RunID` / `TaskID`（`manifest.ValidateIdentifier`）、`Status` 是五个已知值之一、`Reason` ≤ `MaxReasonBytes`（1 KiB），并要求状态与时间戳一致：`running` 有 `StartedAtNs` 无 `FinishedAtNs`；`succeeded` / `failed` 两者都有；`skipped` / `missed` 无 `StartedAtNs`、有 `FinishedAtNs`。`run_id`（128 位随机数的十六进制，32 个小写字符）由运行引擎生成并传入。`GetRun` / `FindRun` / `ListRuns` / `ListRunsDesc` 对格式不合规的 `run_id` / `task_id` 返回 `ErrInvalid`（与 `Get` / `Delete` 同一口径，不当作“不存在”或空列表）。运行记录**不写审计**。读取是 `GetRun`、`FindRun`、`ListRuns`、`ListRunsDesc`；`ListRunsDesc(ctx, taskID, limit)`（M3.2b，供控制 API 的 `ListTaskRuns`）按 `scheduled_for_ns` 倒序（最新在前）在 SQL 里 `LIMIT limit` 条，`task_id` 格式不合规或 `limit < 1` 返回 `ErrInvalid`，没有记录返回空切片，**不检查任务是否存在**（要区分“不存在”先 `Get`），只读不写；状态流转是 `FinishRun`（`running` → `succeeded` / `failed`，记录不存在或已不在 `running` 返回包装了 `ErrNotFound` 的错误，不覆盖）与 `FailRunning`（把全部遗留的 `running` 在一个写事务里改为 `failed` 并返回它们）。

**回调注册**：`Registry.RegisterHandler(name, fn)` 的 `name` 与 `Task.Handler` 用同一个校验（`manifest.ValidateIdentifier`），`fn` 不得为 nil，重复注册返回 `ErrHandlerExists` 且**不覆盖**原回调；`Registry` 零值可用、并发安全。`Upsert` / `Ensure` **不检查** `Handler` 是否已注册（启动时任务可能先于回调就绪；目前唯一的生产 handler 是历史行情更新）；引擎在触发时发现未注册的 `Handler` 按 fail-closed 处理：记 `skipped / handler_not_registered`，不运行。

## 运行引擎（M2.7c）

**构造与生命周期**：`NewEngine(Options)`——`Store`、`Registry`、`Calendar` 必填；`Bus`（为空则不发布事件）、`Clock`（默认 `SystemClock`）、`Gate`（默认 `AllowAll`）、`DefaultTimeout`（默认 5 分钟，负数非法）、`TaskTimeout`、`Logger`（默认 `slog.Default()`）可选。`Start(ctx)` 的 `ctx` **只管启动阶段**（读写存储、恢复），返回后引擎的生命周期由 `Stop` 决定，与 `ctx` 无关。`Stop(ctx)`：先把引擎置为 `stopped` 并取消触发循环的定时器，再等待触发循环退出和运行中的 handler 返回；`ctx` 到期时取消这些 handler 的 ctx 并返回包装了 `ctx.Err()` 的错误（仍在运行的记录在下次启动时改为 `failed / kernel_restarted`）。在 `Start` 返回之后调用的 `Stop`，返回 nil 之后不会再有触发、写入或事件（`Start` 与 `Stop` 并发时，`Start` 内的恢复阶段可能在 `Stop` 返回之后仍写入记录与发布事件；调用方应先等 `Start` 返回，daemon 装配的停机顺序天然满足）。

**触发循环**：一个协程，只有一个定时器（指向所有计划里最早的触发时刻，经 `Clock.NewTimer(绝对时刻)` 创建）。没有任何计划时只等 `Reload` 或 `Stop`，不轮询、不空转。到点后循环取出全部不晚于当前时间的触发（时刻相同按任务 ID 顺序），先把该任务的计划推进到 `Next(after=该触发时刻)`，再处理这次触发——所以日历范围外的每个自然日都会在该日 `At` 醒来复查日历，仍然出错就记一条 `skipped`，而不是静默或空转；时钟长时间跳变（如机器休眠）时每个到点的触发时刻按顺序逐个处理，不丢也不合并（复查为休市的不留记录）。`Next` 失败（`ErrScanLimit`、日历为 nil 等）只记日志并让该任务退出计划，`Reload` 后重试；`Once` 触发后自然退出计划。**触发循环从不等待 handler**。

**Reload**：重新读取全部任务并按**当前**日历重算，规格没变的任务也一样（日历可能变了）。原计划的时刻还没到：从现在往后算；已到点但还没处理：从该时刻前 1 纳秒算起，日历仍判定为交易日时这次触发不丢。当前时间在取得引擎锁之后读。多个 `Reload` 整体串行（加锁顺序 `reloadMu` → `mu`），读到旧任务列表的一方不能覆盖新任务。任一行损坏时返回错误、原计划不变。已写入的运行记录不撤销，过去的时刻不补跑。

**触发时重新读取任务**：每次触发都 `Store.Get` 当前的任务，启用状态与 `Handler` 以触发那一刻库里的值为准（触发**时刻**仍由计划时读到的规格决定，规格里的触发器改了要 `Reload`）。任务已被删除：静默丢弃并退出计划（不留记录）；读取失败：只记日志并放弃本次触发——**不确定能不能跑时绝不调用 handler**。

**到点复查日历**：排计划时日历出错（`Occurrence.CalendarErr` 非空）而任务仍启用时，引擎在进入检查链之前再调用一次 `IsTradingDay`，因为日历可能已经取到而 `Reload` 还没执行或失败了。查询用**计划里的**触发器的交易所与触发时刻的上海日期（触发时刻是按它算的；库里的触发器改了还没 `Reload` 时不用新的），不持有引擎的锁。计划里的触发器不是 `TradingDayAt` 时保留原错误。

| 复查结果 | 处理 |
| --- | --- |
| 是交易日 | 清除错误，照常走检查链（启用、`Gate`、handler 注册、防重叠） |
| 不是交易日 | 结束这次触发：不运行、不写记录、不发事件 |
| 仍然出错 | 换成这次的错误，记 `skipped / calendar_unavailable` |

已停用的任务不查日历，仍记 `task_disabled`。计划没有日历错误时不复查。与 `Reload` 同时发生时，同一时刻最多运行一次，由运行记录的唯一约束保证。

**检查链**（顺序固定，任一不满足记 `skipped` 及原因，不调用 handler；`(task_id, scheduled_for_ns)` 已有记录则什么都不做）：

| 顺序 | 检查 | 不满足时的 `skipped` reason |
| --- | --- | --- |
| 1 | 任务启用 | `task_disabled` |
| 2 | `Occurrence.CalendarErr` 为空（日历可用；排计划时出错的先经到点复查） | `calendar_unavailable`（fail-closed，错误本身只进日志） |
| 3 | `Gate.Allow` 放行（panic 按拒绝） | `gate_denied`；`Gate` 给了原因时为 `gate_denied: <原因>`（`Gate` panic 为 `gate_denied: gate_panic`） |
| 4 | `Handler` 已注册 | `handler_not_registered` |
| 5 | 同任务没有上一轮仍在运行 | `previous_still_running` |

**同任务防重叠**用进程内的“运行中”登记（不读 DB）：登记发生在写 `running` 记录之前，与“引擎仍在运行”的判断在同一把锁内，所以 `Stop` 返回后不会再有新运行。登记在 handler **真正返回之后**才清除；正常结束时先清除登记、再发 `finished` 事件（收到 `finished` 时同任务的新触发已可运行）。

**运行**：通过检查链后生成 `run_id`（`crypto/rand` 的 128 位、32 个小写十六进制字符；**每条运行记录都有 `run_id`**，包括 `skipped` / `missed`），写 `running` 记录（它同时是“同一次触发只跑一次”的占位：写入失败或该触发时刻已有记录都**不调用 handler**），用 `Clock` 的定时器创建超时，发布 `started`，在独立协程里调用 handler。`ctx` 由 `context.WithCancelCause` 创建，超时由注入时钟的定时器触发取消（不使用 `context.WithTimeout`，所以假时钟可推进）。结束后写 `succeeded` / `failed`（错误文本规整为合法 UTF-8 并按 **rune 边界**截断到 1 KiB）。结果的落盘不随 `Stop` 的取消而取消：结果必须写下。

- **超时**：到点即取消 handler 的 `ctx` 并记 `failed`（`reason` 以 `handler_timeout` 开头，含超时时长）。handler 可能不理会 `ctx`、仍在运行，此时登记保留到它真正返回，期间同任务的新触发仍记 `previous_still_running`，`Stop` 也会等它（这就是 handler 必须尊重 `ctx` 的原因）。
- **panic**：被捕获，记 `failed`（`reason` 以 `handler_panic: ` 开头），堆栈进日志，不影响触发循环与其他任务。
- **写入失败**：`running` 写不进去 → 不调用 handler；结果写不进去 → 记录保持 `running` 直到下次启动（改为 `failed / kernel_restarted`），不发布 `finished`。

## 事件（M2.7c）

Topic 与 Payload（`RunEvent`，按值发布，发布后不再修改）：

| Topic | 何时发布 | `Status` | `Reason` |
| --- | --- | --- | --- |
| `scheduler.run.started` | `running` 记录写入之后 | `running` | 空 |
| `scheduler.run.finished` | `succeeded` / `failed` 写入之后（含启动时遗留 `running` 改为 `failed`） | `succeeded` / `failed` | 空 / 错误文本、`handler_timeout…`、`handler_panic…`、`kernel_restarted` |
| `scheduler.run.skipped` | `skipped` 记录写入之后 | `skipped` | 检查链的原因 |
| `scheduler.run.missed` | `missed` 记录写入之后 | `missed` | `misfire_skip` / `misfire_deadline_passed` |

字段：`TaskID`、`RunID`、`Status`、`Reason`、`ScheduledFor`（本应触发的时刻，`Asia/Shanghai`）。事件**在数据库提交之后**发布，并且遵守总线的“至多一次”语义（订阅者缓冲区满则丢弃，见 [eventbus.md](eventbus.md)）：需要可靠结果请读 `sched_run`。

## 重启恢复（M2.7c）

`Start` 在启动循环之前按下列顺序恢复（读取任务失败——任一行损坏——则 `Start` 返回错误且引擎不可再用；读取失败是“未知”，不是“没有任务”）。恢复当场查日历，没有“排计划时的旧结论”，因此不做到点复查：日历未知的错过触发记为 `skipped` 后不补跑。

1. `FailRunning`：把所有遗留的 `running` 记录在一个写事务里改为 `failed / kernel_restarted`（结束时刻为启动时刻），并为每条发布 `finished` 事件；
2. 对每个**启用**的任务，用 `Prev(now)` 只考虑**最近一次**不晚于 `now` 的触发（更早的不补），仅当它同时满足下列条件才算“错过”：
   - 该时刻**不早于**任务最后一次写入的时刻（`sched_task.updated_at_ns`）：任务创建或修改之前，这个任务（这份规格）并不存在，不是错过；时刻**恰等于** `updated_at` 算错过（边界归“任务已存在”一侧）；
   - `sched_run` 里没有该时刻的记录；读取记录失败是“未知”，只记日志，不补跑也不记 `missed`；
3. 错过的触发按下表处理：

| 情形 | 处理 |
| --- | --- |
| 该时刻 `CalendarErr` 非空 | `skipped / calendar_unavailable`，**不补跑**（即使是 `MisfireRunUntil`） |
| `MisfireSkip` | `missed / misfire_skip` |
| `MisfireRunUntil`，当前时间**严格早于**本应触发时刻所在上海自然日的 `Deadline` | 走与正常触发**完全相同的检查链**补跑一次（所以 `Gate` 仍然生效，拒绝则记 `skipped`），`ScheduledFor` 是本应触发的时刻 |
| `MisfireRunUntil`，已到或过了 `Deadline`（恰等于也算过） | `missed / misfire_deadline_passed` |

4. 为每个启用的任务建立初始计划（`Next(after=now)`；`Prev` 含 `now`、`Next` 不含，所以恰好落在 `now` 的触发归恢复路径处理，不会重复也不会遗漏）。

被停用的任务不做恢复。`Once` 错过按同一规则处理。

## 失败与兼容行为

- `Next` / `Prev` 对非法触发器（nil、指针、非法时刻、空 `Exchange`、零值 `Once`）、`TradingDayAt` 配 nil 日历、时区加载失败一律返回错误，不猜测、不 panic。
- 错过补偿策略（`MisfirePolicy`）只在重启恢复里执行，见下文“重启恢复”。
- 任务规格 JSON 带版本号；读到不认识的版本、字段或类型标签一律报错而不是忽略。本包没有从旧版本迁移规格的逻辑（目前只有 v1）。
- `Upsert` / `Ensure` / `Delete` 的任一步（含审计）失败，整个写事务回滚：`sched_task` 与 `audit_log` 都不留下变更。
- `Ensure` 读不出已有的行（读取失败、规格损坏、`enabled` 非法）时返回错误、不覆盖；只有确认没有这一行才新建。
- 引擎的 `Start` 在读取 / 恢复失败时返回错误并进入 `stopped`；运行期间的存储错误（读任务、写记录）只记日志，对应的那次触发被放弃或保持 `running` 到下次启动，**不会**因为不确定而调用 handler。
- 触发循环只在日志里报告无法计算下一次触发的任务（`ErrScanLimit` 等），不会热循环；`Reload` 会重试。

## 已知限制（M2.7c）

- **只有一个生产任务**：daemon 注册的历史行情更新；没有创建或修改任务的 API 与命令行，调度器不调用插件。
- **日历未知期间不补跑**：已记为 `skipped / calendar_unavailable` 的触发，日历到手后不补跑。这包括重启恢复：启动时本地日历不覆盖某次已过时刻的触发日期（例如长期关机后缓存过期），该次就记为跳过，即使几分钟后取到日历也不再运行。daemon 在 `Engine.Start` 之前已读出本地日历。
- **休市的更正依赖 `Reload`**：计划没有日历错误时到点不复查；日历把某天由交易日改为休市后，若 `Reload` 还没执行或失败（例如任一任务行损坏），任务仍会在该日运行。
- **长时间休眠后恢复**：几天前因日历未知而排下的触发，复查为交易日后会运行（与没有日历错误时一致），handler 要能接受较早的 `ScheduledFor`。
- **何时不算错过**：在触发时刻之后才首次登记的任务，当天那次不算错过；`Ensure` 因规格变化而更新时刷新写入时间，更新之前错过的触发不再补跑。
- **`Store` 变更不会通知引擎**：`Start` 之后 `Upsert` / `Ensure` / `Delete` 需要调用 `Reload` 才会改变计划；触发时刻之外的字段（启用状态、`Handler`）每次触发时重新读取。
- **恢复只看最近一次**：停机期间错过多个触发，只处理最近一次，更早的没有记录（`Misfire` 策略的设计语义）。
- **handler 必须尊重 `ctx`**：不理会 `ctx` 的 handler 在超时后仍占着同任务的登记，且让 `Stop` 等到它返回或期限到。
- **事件至多一次**：见上文“事件”。

## 验证命令

```sh
go test ./kernel/internal/scheduler/... -count=1
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
task lint
task test
```

测试全部离线、在 `internal/testsandbox` 沙箱内运行，不靠 `sleep`，覆盖 M2.7b：任务 CRUD 与 JSON 往返（含 `Once.At` 的纳秒与非 UTC 时区）、`Upsert` 拒绝只能被 `Validate` 拦住的非法规格且 `sched_task` / `audit_log` 行数不变、审计 payload 的精确内容、用 `BEFORE INSERT` 触发器注入审计失败后新建 / 覆盖 / 删除都整体回滚（反向：任务写入失败不留审计，`Verify` 通过）、十余种损坏规格的 `Get` / `List` 失败与损坏行可删除、`CHECK` 约束、`(task_id, scheduled_for_ns)` 唯一（含并发抢同一次触发与 `run_id` 主键冲突不被误报为 `ErrRunExists`）、运行记录的状态与时间戳一致性、删除任务保留运行记录、`RegisterHandler` 的重复 / 非法名 / nil / 并发；以及 M2.7a：`ZONEINFO` / `GOROOT` 指向空目录时 `Asia/Shanghai` 仍可加载（子进程）与 `time/tzdata` 导入的静态检查；`Next` / `Prev` 在触发时刻两侧 1ns、跨周末、UTC 输入、跨 UTC 日界的上海自然日、日历范围起止边界与范围外每个自然日都带 `CalendarErr`；扫描上限两侧各一例；`Once` 不查询日历（间谍日历与 nil 日历）；非法触发器；`Task.Validate` 的正反例（含 `Deadline` 等于 / 早于 `At`、UTC 输入的 `Once`）；以及禁止直接读取系统时间的静态守卫及其夹具。这些用例用只在测试里编译的 `WeekdayCalendar`（`weekday_calendar_test.go`）。`reload_test.go` 覆盖日历变化后重算、已到点触发不丢不重、并发 `Reload` 串行。`Ensure` 的用例覆盖新建、规格相同时不执行写语句（触发器拦截任何写入）、更新保留启用状态、损坏与读不出的行不覆盖、审计失败回滚、并发只新建一次，以及重启时再次 `Ensure` 后错过的触发仍补跑。

M2.7c 的引擎测试用带定时器的假时钟（`Advance` 让到点的定时器触发；`WaitTimerAt` 等“引擎已经在等某个时刻”，事件订阅作为结果的同步点），没有墙钟 `sleep`：交易日触发 / 周末不触发 / 日历范围外每个自然日一条 `skipped`（逐日与一次跳多天）/ 放行拒绝与 `Gate` panic / 同任务不重叠（含 `finished` 事件发布时登记已清除）/ handler 超时（默认与任务级覆盖，差 1ns 不超时）/ handler 忽略 `ctx` / panic 隔离 / 错误文本按 rune 边界截断 / 未注册 handler / 触发时重新读取（停用、删除）/ `Reload` / `Once` / `Stop` 之后不再触发、等待 handler 与期限到期 / 重启恢复（`kernel_restarted`、`MisfireSkip`、`RunUntil` 的截止边界、周末、已有记录、任务创建在触发之后、日历不可用、`Gate` 仍生效）/ 到点复查日历（交易日、休市、复查后 `Gate` 仍生效、停用任务不查、按计划里的交易所查、仍出错、无错误不复查）；以及 `FinishRun` / `FailRunning` 的存储测试，静态守卫新增 `context.WithTimeout` 等的检查与 `clock.go` 的文件级豁免。
