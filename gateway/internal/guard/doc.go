// Package guard 实现网关在内核之外独立执行的兜底防线：转发前的方法白名单、每分钟调用次数上限，
// 以及本地“禁止执行”开关（ExecutionDisabled）。
//
// 裁决（[Guard.Check]）按固定顺序，第一个不通过的原因决定错误码，且只有放行的调用才占用频次额度：
//  1. ExecutionDisabled 为 true：FailedPrecondition（"gateway: 本地已禁止执行"）；
//  2. 方法不在白名单：PermissionDenied；
//  3. 滑动 1 分钟窗口内放行次数已达上限：PermissionDenied。
//
// 约定：
//   - 配置（白名单、上限、开关）的唯一真相源是 [state.Store]（guard.json）；每次裁决读取它的内存快照，
//     修改先落盘成功再生效，落盘失败返回错误且配置不变。尤其是打开“禁止执行”失败时，调用方必须报告失败，
//     不能当作已禁止。
//   - 方法名按 gRPC 的 FullMethod（`/<包名>.<服务名>/<方法名>`）去掉恰好一个前导斜杠后与白名单精确比较
//     （区分大小写，不做任何其他规范化）；没有前导斜杠、空串或其他写法一律不在白名单里。
//   - 限额与白名单只允许调低（[Guard.Lower]）：放宽返回 [ErrWiden]，数值或条目不合法返回 [ErrInvalid]。
//     要放宽只能在网关主机上本地修改配置文件后重启，本包不提供入口。
//   - 频次窗口按注入时钟计时，不启动任何 goroutine 或定时器；时钟回拨时较新的记录继续占用额度直到时钟追上（偏向拒绝）。
//
// 范围：不依赖 gRPC 服务端，只使用 gRPC 的 status / codes 构造错误；失联保护与急停状态机见 gateway/internal/server。
// 受 archtest R2 约束，本包不得导入 kernel/internal。
package guard
