# 交易日感知的调度引擎（Scheduler）

本参考文档描述内核的调度引擎 `kernel/internal/scheduler`。它只描述**当前已落地**的部分：M2.7a 的纯逻辑与类型。

> **M2 只是骨架**：交易日历只有模拟实现（`WeekdayCalendar` 只按周一至周五判断，**不含节假日，不可用于真实交易**）与测试实现（`FixedCalendar`）；没有任何生产环境的 handler；调度器不调用插件（调度目标只会是内核进程内注册的 Go 回调）。真实交易日历数据属业务启动阶段。
>
> **尚未落地**：任务持久化与审计（M2.7b）、运行引擎、放行检查、事件发布与重启恢复（M2.7c）。本文只在它们落地时补充，当前没有定时器、没有存储、也没有任何调用方接入。

## 职责与边界

- **负责**（M2.7a）：
  - 交易所时区：`Asia/Shanghai`，并经 `time/tzdata` 保证没有系统时区数据库的平台也能加载；
  - 值类型 `civil.Date`（年-月-日）与 `civil.TimeOfDay`（时:分:秒）；
  - 交易日历接口 `Calendar`、`ErrOutOfRange`，以及模拟 / 测试实现 `WeekdayCalendar`、`FixedCalendar`；
  - 任务规格 `Task`、触发器 `TradingDayAt` / `Once`、错过补偿策略 `MisfireSkip` / `MisfireRunUntil` 与校验 `Task.Validate`；
  - 纯函数 `Next` / `Prev`：给定任务与时刻，算出下一次 / 最近一次应触发时刻。
- **不负责**：真实交易日历数据与更新、“交易日内偏移”与条件触发、存储、定时器与运行引擎、事件发布、调用插件。
- 依赖方向：只依赖 [`manifest`](../../kernel/internal/manifest/validate.go) 的 `ValidateIdentifier`（任务 ID、Handler、Exchange 的格式）；不读取系统时间。该依赖方向的 `archtest` 规则在 M2.8c 统一补充。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约（骨架声明、时区与夏令时假设、已知限制） | [`kernel/internal/scheduler/doc.go`](../../kernel/internal/scheduler/doc.go) 的包注释 |
| 时区 `Location` 与 `time/tzdata` 导入 | [`kernel/internal/scheduler/tz.go`](../../kernel/internal/scheduler/tz.go) |
| `Calendar`、`ErrOutOfRange`、`WeekdayCalendar`、`FixedCalendar` | [`kernel/internal/scheduler/calendar.go`](../../kernel/internal/scheduler/calendar.go) |
| `Task`、`Trigger`、`MisfirePolicy`、`Validate` | [`kernel/internal/scheduler/task.go`](../../kernel/internal/scheduler/task.go) |
| `Next` / `Prev`、`Occurrence`、`MaxScanDays`、`ErrNoOccurrence`、`ErrScanLimit` | [`kernel/internal/scheduler/occurrence.go`](../../kernel/internal/scheduler/occurrence.go) |
| `civil.Date`、`civil.TimeOfDay` | [`kernel/internal/scheduler/civil/civil.go`](../../kernel/internal/scheduler/civil/civil.go) |

## 主运行时路径

目前没有运行时路径：没有调用方，也没有后台协程。可观察的行为只有两个纯函数：

1. `Next(cal, task, after)`：校验触发器 → 取 `Asia/Shanghai` → 按触发器类型计算：
   - `Once`：`At` 严格晚于 `after` 则返回它，否则 `ErrNoOccurrence`；**不查询日历**（`cal` 可为 nil）；
   - `TradingDayAt`：从 `after` 所在的上海自然日起逐日检查，只检查触发时刻严格晚于 `after` 的日子，把交易日的触发时刻返回，见下文“重要约束”。
2. `Prev(cal, task, notAfter)`：与 `Next` 对称，向过去逐日扫描，返回触发时刻**不晚于** `notAfter` 的最近一次（供 M2.7c 的重启恢复使用）。

**与 Issue #36 草案写法的差异**：`Next` / `Prev` 比草案多一个 `cal Calendar` 参数（`Next(cal, task, after)`），因为纯函数没有其他途径取得交易日历。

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

## 失败与兼容行为

- `Next` / `Prev` 对非法触发器（nil、指针、非法时刻、空 `Exchange`、零值 `Once`）、`TradingDayAt` 配 nil 日历、时区加载失败一律返回错误，不猜测、不 panic。
- 错过补偿策略（`MisfirePolicy`）目前只有类型与校验，没有被任何代码执行；其语义（`missed` / 补执行）由 M2.7c 落地。
- 任务规格的持久化格式（JSON）尚未确定，由 M2.7b 定义。

## 验证命令

```sh
go test ./kernel/internal/scheduler/... -count=1
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
task lint
task test
```

测试全部离线、在 `internal/testsandbox` 沙箱内运行，不靠 `sleep`，覆盖：`ZONEINFO` / `GOROOT` 指向空目录时 `Asia/Shanghai` 仍可加载（子进程）与 `time/tzdata` 导入的静态检查；`Next` / `Prev` 在触发时刻两侧 1ns、跨周末、UTC 输入、跨 UTC 日界的上海自然日、日历范围起止边界与范围外每个自然日都带 `CalendarErr`；扫描上限两侧各一例；`Once` 不查询日历（间谍日历与 nil 日历）；非法触发器；`Task.Validate` 的正反例（含 `Deadline` 等于 / 早于 `At`、UTC 输入的 `Once`）；以及禁止直接读取系统时间的静态守卫及其夹具。
