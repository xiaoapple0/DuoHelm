// Package halt 是 DuoHelm 内核的全局急停（M3.1）：一个持久化的内核级单一开关。处于急停时，调度引擎在任务到点时
// 拒绝放行（本包的 [Controller] 实现 scheduler.Gate，拒绝原因为 "halted"，本次触发被记为 skipped 且不调用 handler）。
//
// # 语义与边界（平台阶段）
//
// 急停只拦截调度器触发，不停用、不暂停任何插件（平台阶段插件没有交易能力；将来订单与网关接入后，它们同样以本开关为准）。
// 解除急停后，下一次到点的触发恢复正常；急停期间错过的触发按各任务自己的 misfire 策略处理，本包不做补偿。
// “解除需要人工确认”由客户端负责（CLI 交互确认 / TUI 二次确认），本包不做交互。
//
// # 持久化、审计与事件
//
// 状态存放在迁移 0040_halt.sql 创建的 halt_state 表（至多一行，没有这一行视为从未急停），该行始终记录最近一次状态变化
// （急停或解除）。[Controller.Halt] / [Controller.Resume] 在**同一个** store.WithWriteTx 写事务里更新 halt_state 并经
// audit.AppendTx 写一条明文审计（action 为 kernel.halt / kernel.resume，payload 为 {"client":…, "reason":…}，另可经 [WithAuditExtra] 并入附加字段，同名的 client 与 reason 以控制器给出的为准），
// 所以不会出现“状态变了没有审计，或有审计状态没变”。事务提交成功之后才更新内存状态并向事件总线发布 [TopicHalt]
// （Payload 是按值的 [State]）；事务失败时内存状态与事件都不变。已处于目标状态的 Halt / Resume 是幂等空操作：
// 不写库、不写审计、不发事件，直接返回当前状态。
//
// 为什么不经 config 包：config 的 config.change 审计只含新旧值的哈希，审计链里看不出某次变更是急停还是解除，也查不到
// 发起的客户端与原因；而配置表只保留最新值，后续操作会覆盖之前的客户端与原因。急停是需要事后追查的安全操作，必须在审计链里
// 留下明文记录。因此本包不依赖 config。
//
// # 失败语义（Fail-Closed）
//
// [Open] 读到的行不合法（halted 不是 0 / 1、since_ns 不为正、by_client 为空或不合规、reason 超长或含控制字符、列类型不符等）
// 时返回错误，调用方（daemon）应拒绝启动，而不是当作“未急停”。写入前对新状态使用同一套校验，保证写进去的状态下次一定能 Open。
// 读取失败意味着未知，不等于未急停。
//
// # 并发
//
// Halt / Resume 经互斥锁串行化；[Controller.State] 与 [Controller.Allow] 只读内存快照（原子指针），不做 I/O、不等待写事务，
// 并发安全。
//
// # 已知限制
//
// 内存状态假定本进程是该数据目录的唯一写入者（store 的数据目录单实例锁保证）。actor 由 audit 校验：Halt / Resume
// 在幂等空操作的路径上不写审计，所以不校验 actor。
package halt
