// Package scheduler 是交易日感知的调度引擎。含三部分：
//
//   - M2.7a 的纯逻辑与类型：交易所时区、交易日历接口与测试实现、任务规格与校验、“下一次 / 最近一次应触发时刻”
//     的纯函数计算；
//   - M2.7b 的持久化：迁移 0030_scheduler.sql 的 sched_task / sched_run 两张表、[Store]（任务 Upsert / Delete /
//     Ensure / Get / List 与运行记录的写入、读取与状态流转）、进程内回调注册 [Registry]；
//   - M2.7c 的运行引擎 [Engine]：由可注入的 [Clock] 驱动的触发循环、放行检查 [Gate]、handler 的超时 / panic 处理、
//     sched_run 的状态流转、事件发布与重启恢复。
//
// # 日历来源与现状
//
// 本包只定义 [Calendar] 接口与测试实现 [FixedCalendar]（由调用方显式列出交易日）；生产环境的日历是
// kernel/internal/marketdata/calendar（保存在行情库里的 baostock 交易日历），本包不依赖它。
// 目前只有一个生产任务：daemon 注册的历史行情更新（kernel/internal/marketdata/histupdate/runner），它使用任务级超时；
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
//
// [Store.Ensure] 用于每次启动时登记任务：不存在就新建，规格不同才更新（保留库里的启用状态），规格相同时不写任何
// 内容，所以 updated_at_ns 不变、停机期间错过的触发仍按补偿规则处理。已有的行读不出来时返回错误，不覆盖。
// sched_run 的 (task_id, scheduled_for_ns) 唯一，保证同一次触发只记一条：重复写入返回 [ErrRunExists]。
// 不设外键，删除任务保留历史运行记录。运行记录的状态流转由 [Engine] 通过 [Store.FinishRun] / [Store.FailRunning] 完成。
//
// # 回调注册
//
// [Registry.RegisterHandler] 注册进程内回调（名字与 Task.Handler 用同一个校验，重复注册返回错误且不覆盖）。
// 目前唯一的生产 handler 是历史行情更新；调度器不调用插件。Upsert / Ensure 不检查 Handler 是否已注册，
// 触发时未注册的 Handler 记 skipped / handler_not_registered（fail-closed）。
//
// # 运行引擎
//
// [Engine.Start] 先做重启恢复，再启动触发循环；[Engine.Stop] 取消定时器并等待运行中的 handler。到点的触发依次检查
// 启用状态 → 日历（[Occurrence.CalendarErr] 非空即 skipped / calendar_unavailable）→ [Gate] → handler 是否已注册 →
// 同任务是否仍在运行（skipped / previous_still_running），全部通过才写 running 记录并在独立协程里带超时调用 handler。
// 排计划时日历出错的触发，到点时（任务仍启用）先按计划里的交易所再查一次：是交易日则清除错误、照常检查，
// 不是交易日则什么都不记，仍然出错才记 skipped。重启恢复当场查日历，已记下的 skipped 之后不补跑。
// 每次状态变化在 sched_run 提交之后经事件总线发布 scheduler.run.{started,finished,skipped,missed}（Payload 为 [RunEvent]）。
// 完整语义见 docs/subsystems/scheduler.md。
//
// # 纯函数与时钟
//
// Next / Prev 是纯函数：当前时间由调用方作为参数传入。本包的非测试代码不得直接读取系统时间、使用定时器或基于墙钟的
// context 超时（time.Now / time.After / context.WithTimeout 等，由 guard_test.go 机械检查），唯一例外是 clock.go
// （[SystemClock]）：持久化的时间戳经可注入的 audit.Clock 取得，运行引擎的当前时间与等待经可注入的 [Clock]
// （它包含 audit.Clock 的 Now，所以同一个假时钟可以同时注入两处），handler 超时用 Clock 的定时器配合
// context.WithCancelCause 实现。
//
// # 已知限制
//
//   - 日历接口带 exchange 参数，如何解释由实现决定；FixedCalendar 按交易所分别列出，遇到未列出的交易所返回错误
//     而不是“非交易日”。
//   - 秒精度：TimeOfDay 不含小数秒。
//   - 读回的 Once.At 是 UTC 时区（与写入值 Equal，不一定 ==）。
package scheduler
