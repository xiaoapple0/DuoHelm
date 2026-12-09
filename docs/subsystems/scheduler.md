# 交易日感知的调度引擎（Scheduler）

本参考文档描述内核的调度引擎 `kernel/internal/scheduler`。它只描述**当前已落地**的部分：M2.7a 的纯逻辑与类型、M2.7b 的任务持久化与审计、运行记录读写与进程内回调注册。

> **M2 只是骨架**：交易日历只有模拟实现（`WeekdayCalendar` 只按周一至周五判断，**不含节假日，不可用于真实交易**）与测试实现（`FixedCalendar`）；没有任何生产环境的 handler；调度器不调用插件（调度目标只会是内核进程内注册的 Go 回调）。真实交易日历数据属业务启动阶段。
>
> **尚未落地**：运行引擎、放行检查、事件发布、`sched_run` 状态流转与重启恢复（M2.7c）。本文只在它们落地时补充；当前没有定时器，也没有任何调用方接入（daemon 装配属 M2.8b）。

## 职责与边界

- **负责**（M2.7a）：
  - 交易所时区：`Asia/Shanghai`，并经 `time/tzdata` 保证没有系统时区数据库的平台也能加载；
  - 值类型 `civil.Date`（年-月-日）与 `civil.TimeOfDay`（时:分:秒）；
  - 交易日历接口 `Calendar`、`ErrOutOfRange`，以及模拟 / 测试实现 `WeekdayCalendar`、`FixedCalendar`；
  - 任务规格 `Task`、触发器 `TradingDayAt` / `Once`、错过补偿策略 `MisfireSkip` / `MisfireRunUntil` 与校验 `Task.Validate`；
  - 纯函数 `Next` / `Prev`：给定任务与时刻，算出下一次 / 最近一次应触发时刻。
- **负责**（M2.7b）：
  - 迁移 `0030_scheduler.sql`：`sched_task`（任务）与 `sched_run`（运行记录，`(task_id, scheduled_for_ns)` 唯一）；
  - `Store`：任务 `Upsert` / `Delete` / `Get` / `List`（写操作与审计同事务）、运行记录 `InsertRun` / `GetRun` / `FindRun` / `ListRuns`；
  - 任务规格 JSON 的编码与严格解码；
  - `Registry`：进程内回调注册 `RegisterHandler`，以及回调类型 `HandlerFunc` 与 `RunInfo`。
- **不负责**：真实交易日历数据与更新、“交易日内偏移”与条件触发、定时器与运行引擎（含 `sched_run` 的状态流转、run_id 生成、重启恢复）、事件发布、调用插件。
- 依赖方向：依赖 [`manifest`](../../kernel/internal/manifest/validate.go) 的 `ValidateIdentifier`（任务 ID、Handler、Exchange、run_id 的格式）、[`store`](../../kernel/internal/store/tx.go)（`WithWriteTx`）与 [`audit`](../../kernel/internal/audit/audit.go)（`AppendTx`、`Clock`）；不读取系统时间（时间经 `audit.Clock` 注入）。该依赖方向的 `archtest` 规则在 M2.8c 统一补充。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约（骨架声明、时区与夏令时假设、已知限制） | [`kernel/internal/scheduler/doc.go`](../../kernel/internal/scheduler/doc.go) 的包注释 |
| 时区 `Location` 与 `time/tzdata` 导入 | [`kernel/internal/scheduler/tz.go`](../../kernel/internal/scheduler/tz.go) |
| `Calendar`、`ErrOutOfRange`、`WeekdayCalendar`、`FixedCalendar` | [`kernel/internal/scheduler/calendar.go`](../../kernel/internal/scheduler/calendar.go) |
| `Task`、`Trigger`、`MisfirePolicy`、`Validate` | [`kernel/internal/scheduler/task.go`](../../kernel/internal/scheduler/task.go) |
| `Next` / `Prev`、`Occurrence`、`MaxScanDays`、`ErrNoOccurrence`、`ErrScanLimit` | [`kernel/internal/scheduler/occurrence.go`](../../kernel/internal/scheduler/occurrence.go) |
| `civil.Date`、`civil.TimeOfDay` | [`kernel/internal/scheduler/civil/civil.go`](../../kernel/internal/scheduler/civil/civil.go) |
| `Store`（`Upsert` / `Delete` / `Get` / `List`、运行记录读写）、`Run`、`RunStatus`、错误值、审计 action | [`kernel/internal/scheduler/store.go`](../../kernel/internal/scheduler/store.go) |
| 任务规格 JSON 的格式、编码与严格解码 | [`kernel/internal/scheduler/spec.go`](../../kernel/internal/scheduler/spec.go) |
| `Registry`、`RegisterHandler`、`HandlerFunc`、`RunInfo`、`ErrHandlerExists` | [`kernel/internal/scheduler/handler.go`](../../kernel/internal/scheduler/handler.go) |
| 表结构（`sched_task`、`sched_run`）与约束 | [`kernel/internal/store/migrations/0030_scheduler.sql`](../../kernel/internal/store/migrations/0030_scheduler.sql) |

## 主运行时路径

目前没有后台协程，也没有调用方接入。可观察的行为是两个纯函数与一组同步的持久化调用：

1. `Next(cal, task, after)`：校验触发器 → 取 `Asia/Shanghai` → 按触发器类型计算：
   - `Once`：`At` 严格晚于 `after` 则返回它，否则 `ErrNoOccurrence`；**不查询日历**（`cal` 可为 nil）；
   - `TradingDayAt`：从 `after` 所在的上海自然日起逐日检查，只检查触发时刻严格晚于 `after` 的日子，把交易日的触发时刻返回，见下文“重要约束”。
2. `Prev(cal, task, notAfter)`：与 `Next` 对称，向过去逐日扫描，返回触发时刻**不晚于** `notAfter` 的最近一次（供 M2.7c 的重启恢复使用）。

3. `Store.Upsert(ctx, Task)`：先 `Task.Validate`（不合法返回 `ErrInvalid`，不写库、不写审计）→ 编码规格 JSON → 在一个 `store.WithWriteTx` 里写 `sched_task`（`ON CONFLICT (id) DO UPDATE`）并 `audit.AppendTx` 追加 `scheduler.task.upsert`。
4. `Store.Delete(ctx, id)`：同一个写事务里读取旧行 → 删除 → `audit.AppendTx` 追加 `scheduler.task.delete`；任务不存在返回 `ErrNotFound`，不写审计。
5. `Store.InsertRun`：校验后 `INSERT ... ON CONFLICT (task_id, scheduled_for_ns) DO NOTHING`，未写入任何行即返回 `ErrRunExists`。
6. `Registry.RegisterHandler(name, fn)`：注册进程内回调。

**与 Issue #36 草案写法的差异**：

- `Next` / `Prev` 比草案多一个 `cal Calendar` 参数（`Next(cal, task, after)`），因为纯函数没有其他途径取得交易日历。
- 持久化入口是 `Store` 的方法（`NewStore(st, log, clock)`），`RegisterHandler` 是 `Registry` 的方法而不是包级函数：注册表按实例隔离，测试之间不共享已注册的名字。`Upsert` / `Delete` 没有 actor 参数，审计 actor 固定为 `kernel`。

## 状态转换

纯函数，无状态：本包没有可变的全局状态（只有缓存的时区对象），`Next` / `Prev` 的结果完全由入参决定。

## 重要约束

- **时区**：交易时刻与“自然日”一律按 `Asia/Shanghai` 解释。任何传入的 `time.Time`（如 UTC）都先换算到上海再取日期；返回的 `Occurrence.At` 恒为上海时区。假定该时区没有夏令时（1991 年起如此）。加载失败返回错误，不退回 UTC 或本地时区。
- **`time/tzdata`**：`tz.go` 导入它使二进制自带时区数据（增大约 450 KiB）。测试在子进程里把 `ZONEINFO` 与 `GOROOT` 指向空目录证明仍能加载，并有静态检查保证导入存在；Linux / macOS 上系统时区目录仍在，所以那里的子进程用例本身不能证明嵌入数据生效，由静态检查兜底。
- **Fail-Closed 日历**：`Calendar` 返回任何错误（含 `ErrOutOfRange`）都是“未知”，不是“非交易日”。`TradingDayAt` 遇到日历错误时**仍返回该自然日的触发时刻**，并把错误放进 `Occurrence.CalendarErr`；调用方必须把这次触发记为 `skipped`（原因 `calendar_unavailable`）且绝不执行，再继续计算下一次，而不是静默不触发或空转。非交易日（`false, nil`）则被跳过。
- **扫描上限**：连续 `MaxScanDays`（400）个会向日历提问的自然日都不是交易日，返回 `ErrScanLimit`（例如稀疏的 `FixedCalendar`）；`after`（`Prev` 则是 `notAfter`）所在自然日若触发时刻已不合格则不计入。`ErrNoOccurrence`（仅 `Once`）、`ErrScanLimit` 与 `ErrOutOfRange` 各自可用 `errors.Is` 区分。
- **边界**：`Next` 严格晚于 `after`；`Prev` 不晚于 `notAfter`；`WeekdayCalendar` 的起止日期都含在范围内，范围外与非法 / 零值范围返回包装了 `ErrOutOfRange` 的错误。
- **模拟日历的限制**：`WeekdayCalendar` 忽略 `exchange`（只要求非空）；`FixedCalendar` 按交易所列出交易日，未列出的交易所返回错误（未知不等于非交易日），已列出交易所的集合之外是非交易日。
- **`Task.Validate`**：合并报告全部问题。`ID`、`Handler`、`Exchange` 都用 `manifest.ValidateIdentifier`；`Trigger`、`Misfire` 必填且只接受 `TradingDayAt` / `Once`、`MisfireSkip` / `MisfireRunUntil` 的**值**（指针、typed nil 与其他实现被拒绝）；时刻须在 `00:00:00` 至 `23:59:59`；`Once.At` 不得为零值；`MisfireRunUntil.Deadline` 必须**严格晚于**同一上海自然日内的触发时刻（`Once` 按上海日期与时刻比较，含小数秒）。M2.7b 的 `Upsert` 必须先调用它。
- **不读取系统时间**：本包与 `civil` 的非测试代码不得使用 `time.Now`、`time.After`、定时器等，由 [`guard_test.go`](../../kernel/internal/scheduler/guard_test.go) 机械检查（目前没有豁免文件）。

## 持久化与审计（M2.7b）

**表结构**（`0030_scheduler.sql`，迁移只增不改）：

- `sched_task(id TEXT PRIMARY KEY, spec BLOB NOT NULL, enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)), updated_at_ns INTEGER NOT NULL)`：`updated_at_ns` 经可注入的 `audit.Clock` 在写事务内读取。
- `sched_run(run_id TEXT PRIMARY KEY, task_id, scheduled_for_ns, started_at_ns, finished_at_ns, status CHECK (status IN ('running','succeeded','failed','skipped','missed')), reason TEXT NOT NULL DEFAULT '', UNIQUE (task_id, scheduled_for_ns))`：唯一约束保证同一任务的同一次触发只记一条、不重复执行。**不设外键**：删除任务保留它的历史运行记录；因此同 ID 的任务被删除后重建，同一触发时刻（例如同一个 `Once.At`）仍会命中唯一约束。

**规格 JSON**（`sched_task.spec`，版本 `v: 1`）：`id` 与 `enabled` **只存在于表的列里**，不进 JSON（同一事实只有一份真相源，不会互相漂移）；JSON 含 `handler`、`trigger`、`misfire`：

| 字段 | 取值 |
| --- | --- |
| `trigger` | `{"type":"trading_day_at","exchange":"…","at":{"hour":H,"minute":M,"second":S}}` 或 `{"type":"once","once_at":"<UTC 的 RFC 3339 纳秒>"}` |
| `misfire` | `{"type":"skip"}` 或 `{"type":"run_until","deadline":{"hour":H,"minute":M,"second":S}}` |

`Once.At` 统一换算到 UTC 再按 RFC 3339（含纳秒）编码：同一时刻总是得到相同字节，不受 `UnixNano` 的年份范围限制；读回的 `Once.At` 是 UTC 时区，与原值 `Equal`（不一定 `==`）。年份超出 0000–9999 时编码失败，`Upsert` 返回 `ErrInvalid`。

**严格解码**（读取时）：未知字段、未知版本、未知类型标签、类型不匹配的字段（如 `trading_day_at` 带 `once_at`）、缺失或为 `null` 的时刻字段（`at` / `deadline` 必须同时有 `hour`、`minute`、`second`，不会悄悄当作 0）、尾部多余内容、`enabled` 列不是 0 / 1、解码后 `Task.Validate` 不通过，以及原始字节不是规范形式，都返回错误。`Get` 返回非 `ErrNotFound` 的错误；`List` 只要有一行损坏就**整体失败**（错误里带任务 ID），不跳过该行——读取失败是“未知”，不是“没有这个任务”。**规范形式比对**：标准库 `encoding/json` 对键名大小写不敏感、重复键取最后一个、容忍空白与键序差异，所以解码并 `Validate` 通过后，还会把结果按写入时的同一编码（`encodeSpec`，确定性）重新编码，与列里的原始字节逐字节比对，不一致即报错。大小写变体、重复键、多余空白、键序不同等任何非本包写出的写法都因此被拒绝（fail-closed）。

**审计**（`actor` 固定为 `kernel`，`payload` 经审计层规范化，键按字典序）：

| action | payload |
| --- | --- |
| `scheduler.task.upsert` | `task_id`、`enabled`、`created`（新建为 `true`，覆盖为 `false`）、`spec`（刚写入的规格 JSON） |
| `scheduler.task.delete` | `task_id`、`enabled`、`spec`（被删任务的规格）；被删行的规格不是合法 JSON 时改记 `spec_corrupt: true`，保证损坏的行仍可删除 |

`enabled` 在 payload 里，所以启用 / 停用也会留下审计。payload 的键名都不含审计脱敏的子串（`secret`、`token` 等）。

**运行记录**：`InsertRun` 校验 `RunID` / `TaskID`（`manifest.ValidateIdentifier`）、`Status` 是五个已知值之一、`Reason` ≤ `MaxReasonBytes`（1 KiB），并要求状态与时间戳一致：`running` 有 `StartedAtNs` 无 `FinishedAtNs`；`succeeded` / `failed` 两者都有；`skipped` / `missed` 无 `StartedAtNs`、有 `FinishedAtNs`。`run_id`（128 位随机数的十六进制）由 M2.7c 的运行引擎生成并传入。`GetRun` / `FindRun` / `ListRuns` 对格式不合规的 `run_id` / `task_id` 返回 `ErrInvalid`（与 `Get` / `Delete` 同一口径，不当作“不存在”或空列表）。运行记录**不写审计**；本阶段只有写入与读取（`GetRun`、`FindRun`、`ListRuns`），状态流转与启动时把遗留的 `running` 改为 `failed` 属 M2.7c。

**回调注册**：`Registry.RegisterHandler(name, fn)` 的 `name` 与 `Task.Handler` 用同一个校验（`manifest.ValidateIdentifier`），`fn` 不得为 nil，重复注册返回 `ErrHandlerExists` 且**不覆盖**原回调；`Registry` 零值可用、并发安全。`Upsert` **不检查** `Handler` 是否已注册（启动时任务可能先于回调就绪；M2 没有任何生产 handler），未注册的 `Handler` 如何处理由 M2.7c 在触发时决定。

## 失败与兼容行为

- `Next` / `Prev` 对非法触发器（nil、指针、非法时刻、空 `Exchange`、零值 `Once`）、`TradingDayAt` 配 nil 日历、时区加载失败一律返回错误，不猜测、不 panic。
- 错过补偿策略（`MisfirePolicy`）目前只有类型与校验，没有被任何代码执行；其语义（`missed` / 补执行）由 M2.7c 落地。
- 任务规格 JSON 带版本号；读到不认识的版本、字段或类型标签一律报错而不是忽略。本包没有从旧版本迁移规格的逻辑（目前只有 v1）。
- `Upsert` / `Delete` 的任一步（含审计）失败，整个写事务回滚：`sched_task` 与 `audit_log` 都不留下变更。

## 验证命令

```sh
go test ./kernel/internal/scheduler/... -count=1
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
task lint
task test
```

测试全部离线、在 `internal/testsandbox` 沙箱内运行，不靠 `sleep`，覆盖 M2.7b：任务 CRUD 与 JSON 往返（含 `Once.At` 的纳秒与非 UTC 时区）、`Upsert` 拒绝只能被 `Validate` 拦住的非法规格且 `sched_task` / `audit_log` 行数不变、审计 payload 的精确内容、用 `BEFORE INSERT` 触发器注入审计失败后新建 / 覆盖 / 删除都整体回滚（反向：任务写入失败不留审计，`Verify` 通过）、十余种损坏规格的 `Get` / `List` 失败与损坏行可删除、`CHECK` 约束、`(task_id, scheduled_for_ns)` 唯一（含并发抢同一次触发与 `run_id` 主键冲突不被误报为 `ErrRunExists`）、运行记录的状态与时间戳一致性、删除任务保留运行记录、`RegisterHandler` 的重复 / 非法名 / nil / 并发；以及 M2.7a：`ZONEINFO` / `GOROOT` 指向空目录时 `Asia/Shanghai` 仍可加载（子进程）与 `time/tzdata` 导入的静态检查；`Next` / `Prev` 在触发时刻两侧 1ns、跨周末、UTC 输入、跨 UTC 日界的上海自然日、日历范围起止边界与范围外每个自然日都带 `CalendarErr`；扫描上限两侧各一例；`Once` 不查询日历（间谍日历与 nil 日历）；非法触发器；`Task.Validate` 的正反例（含 `Deadline` 等于 / 早于 `At`、UTC 输入的 `Once`）；以及禁止直接读取系统时间的静态守卫及其夹具。
