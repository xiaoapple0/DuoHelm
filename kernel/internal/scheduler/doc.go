// Package scheduler 是交易日感知的调度引擎骨架。目前含两部分：
//
//   - M2.7a 的纯逻辑与类型：交易所时区、交易日历接口与模拟实现、任务规格与校验、“下一次 / 最近一次应触发时刻”
//     的纯函数计算；
//   - M2.7b 的持久化：迁移 0030_scheduler.sql 的 sched_task / sched_run 两张表、[Store]（任务 Upsert / Delete /
//     Get / List 与运行记录的写入与读取）、进程内回调注册 [Registry]。
//
// 不含定时器与运行引擎（运行引擎、放行检查、sched_run 状态流转与重启恢复见后续 M2.7c，尚未落地）。
//
// # 只是骨架（不可用于真实交易）
//
// M2 只提供模拟日历与测试日历：WeekdayCalendar 只按“周一至周五”判断，**不含任何节假日，
// 不可用于真实交易**；FixedCalendar 由调用方显式列出交易日，仅供测试。真实交易日历数据属业务启动阶段。
// 调度目标只会是内核进程内注册的 Go 回调，调度器不调用插件。
//
// # 时区
//
// 交易时刻一律按 Asia/Shanghai 解释（见 Location）。本包导入 time/tzdata，使没有系统时区数据库的
// 系统（如 Windows）也能加载该时区；代价是二进制增大约 450 KiB。假定该时区没有夏令时（1991 年起如此）；
// 历史上的夏令时区间不在支持范围内。
//
// # 持久化与审计
//
// [Store.Upsert] 先调用 [Task.Validate]，不合法返回满足 errors.Is(err, [ErrInvalid]) 的错误，不写库也不写审计；
// 随后与 [Store.Delete] 一样在同一个 store.WriteTx 里写 sched_task 并调用 audit.AppendTx 追加
// scheduler.task.upsert / scheduler.task.delete 审计（actor 固定为 "kernel"），任一步失败整个事务回滚。
// 任务规格以版本化 JSON 存在 sched_task.spec：id 与 enabled 只存在于表的列里，不进 JSON；读取时严格解码并重新
// 校验，损坏的行让 Get / List 返回错误（List 整体失败，不跳过），绝不当作“不存在”。
// sched_run 的 (task_id, scheduled_for_ns) 唯一，保证同一次触发只记一条：重复写入返回 [ErrRunExists]。
// 不设外键，删除任务保留历史运行记录。M2.7b 只提供运行记录的写入与读取，状态流转属 M2.7c。
//
// # 回调注册
//
// [Registry.RegisterHandler] 注册进程内回调（名字与 Task.Handler 用同一个校验，重复注册返回错误且不覆盖）。
// M2 没有任何生产环境的 handler，只有测试注册的回调；调度器不调用插件。Upsert 不检查 Handler 是否已注册。
//
// # 纯函数与时钟
//
// Next / Prev 是纯函数：当前时间由调用方作为参数传入。本包的非测试代码不得直接读取系统时间或使用定时器
// （由 guard_test.go 机械检查）：持久化的时间戳经可注入的 audit.Clock 取得（生产用 audit.SystemClock，
// 它定义在 audit 包里），运行引擎引入后同样经可注入时钟取时间。
//
// # 已知限制
//
//   - 日历接口带 exchange 参数，但 WeekdayCalendar 忽略它（所有交易所同一套周一至周五规则，仅要求非空）；
//     FixedCalendar 按交易所分别列出，遇到未列出的交易所返回错误而不是“非交易日”。
//   - 秒精度：TimeOfDay 不含小数秒。
//   - 读回的 Once.At 是 UTC 时区（与写入值 Equal，不一定 ==）。
package scheduler
