// Package marketdata 是内核行情的基础类型：统一证券代码 Symbol 与快照、K 线、复权因子。
// 它与两份插件契约 duohelm.marketdata.realtime.v1、duohelm.marketdata.history.v1 对应，
// 换行情源时上层只认这里的类型。
//
// 单位与时间约定（与契约一致）：
//   - 价格是 int64，单位 0.0001 元（Price），一律是未复权价；
//   - 成交量单位是股（ETF 为份），不是手；
//   - 日期是 Asia/Shanghai 的公历日期（civil.Date）；
//   - 分钟 K 线用开始时刻标记，区间左闭右开，时区偏移必须是 +08:00。
//
// 各类型的 Validate 只检查单条数据，不合法返回错误而不修正。快照是否仍算实时价要结合订阅流里的
// 连接状态判断（规则见 realtime.proto），不在这里。从 proto 消息转换到这些类型的代码必须调用 Validate。
//
// 依赖范围：非测试代码只依赖标准库与 kernel/internal/scheduler/civil，不依赖生成代码、存储与调度器。
package marketdata
