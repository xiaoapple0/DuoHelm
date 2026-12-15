// Package gatewayclient 是内核侧的跨机网关客户端。目前落地：已配对网关的持久化存储 [PeerStore]（Issue #85 G1c），
// 以及 [Manager] / [Client] 骨架、状态枚举 [State]、经 internal/egress 的 mTLS 指纹固定建连与配对流程 [Manager.Pair]（G3a-1），
// 常驻长连接、5 秒双向心跳、断线 Fail-Closed、指数退避重连与对账、急停推送和 gateway.state 事件（G3a-2）。daemon 已在 G3b-1 装配它（`kernel/cmd/duohelm/gateway.go`）。
//
// # 连接管理（G3a-1）
//
//   - 状态：[StateLocked]（密钥库不可用，不连接）、[StateOffline]、[StateReconciling]（已建连、未完成对账与急停同步，仍拒绝转发）、
//     [StateOnline]。只有 online 时 [Client.Conn] 返回连接，其余返回满足 errors.Is(err, [ErrGatewayOffline]) 的错误。
//   - 出站只经 internal/egress：白名单是已启用的 gateway_peers.addr 加上正在进行的 [Manager.Pair] 目标，每次拨号重新求值；
//     本包不直接调用 net.Dial*。服务端叶证书指纹在配对时固定，之后不使用系统根证书池。
//   - 配对：本地校验（含“给定完整指纹必须匹配配对码内嵌前缀”）全部先于联网；握手强制校验服务端指纹前缀，冒名服务端收不到配对码；
//     响应里的指纹与 gateway_id 必须与握手所见一致；配对码与私钥不进日志、审计与错误信息。
//   - 密钥库不可用时所有网关为 locked，配对与连接 Fail-Closed；[Manager.Unlock] / [Manager.WatchUnlock] 是解锁通知的适配入口，
//     解锁后自动尝试连接。
//
// # 常驻连接、心跳与 Fail-Closed（G3a-2）
//
// [Manager.Start] 与 [Manager.Unlock] 为每个已启用且未 locked 的网关启动一个常驻 goroutine（session.go），[Manager.Close]
// 取消并等待它们全部退出。一次会话的流程：
//
//  1. 建连并确认网关身份，状态 [StateReconciling]（拒绝转发）；
//  2. 建立 Heartbeat 流并立即发出 seq=1 的 Ping。协议要求 SyncSafetyState 必须在心跳流建立之后，所以等到第一条 Pong
//     （证明网关已登记这条流）才发起同步；同步携带发送瞬间的全局急停状态（[ManagerConfig.HaltState]）与随机 reconcile_nonce；
//  3. 同步确认（nonce 原样回显、网关确认的 halted 与所发送的一致、isolated 为 false）后才切换到 [StateOnline] 并发布事件，
//     任何一项不满足都不上线。确认还必须是“最新”的：同步在途期间急停状态发生过变化（或确认的 halted 已不是内核当前值）时，
//     这次确认已过期，先补推最新状态并保持 [StateReconciling]，等最新状态被确认后才上线，期间始终拒绝转发；
//  4. online 期间每个心跳间隔（默认 5s）发一条 Ping。超过心跳超时（默认 15s，必须大于间隔）没收到 Pong、流断开、Pong 的 seq 不是
//     “已发出且严格递增”、Pong 缺少安全状态或报告 isolated=true、任何一次同步失败，一律 Fail-Closed；
//  5. Fail-Closed 的顺序是先把状态置为 [StateOffline]（此后 [Client.Conn] 立即返回 [ErrGatewayOffline]）并发布事件，再关闭连接、
//     取消在途调用；随后按指数退避（[ManagerConfig.ReconnectInitial] 起每次翻倍、不超过 ReconnectMax，到达 online 后重置）重连，
//     重连后重新走 1–3，对账完成前不恢复转发。
//
// 急停状态变化时 daemon 调用 [Manager.HaltChanged]，每个已建连网关的会话立即重读 HaltState 并推送 SyncSafetyState（通知会被合并，
// 推送期间的再次变化会在其后补推）；推送失败按失联处理（Fail-Closed 并重新对账）。Pong 回报的 halted 与内核当前不一致时同样重新同步。
// 离线网关不推送，重连对账时带上当时的急停状态。HaltState 必填（没有可信来源就无法对账，拒绝默认“未急停”）。
//
// 每次状态变化在事件总线上发布 [TopicGatewayState]（"gateway.state"）事件，Payload 为按值的 [StateEvent]（网关、新状态、旧状态、原因）；
// 事件在状态变化的同一临界区内发布，所以顺序与状态变化一致，但与总线上所有事件一样至多一次、不保证送达，可靠状态请读 [Client.State]。
//
// 时间全部可注入：心跳节拍、超时与退避用 [Timers]（[SystemTimers] 为默认），时钟读数用 [Clock]；测试用与假时钟联动的假定时器推进，
// 不靠 sleep。
//

// # 持久化
//
// 已配对网关存放在迁移 0050_gateway.sql 创建的 gateway_peers 表。本包是唯一写它的地方：[PeerStore.SavePeer] 与
// [PeerStore.DeletePeer] 在同一个写事务里写表与审计（gateway.pair / gateway.unpair），事务回滚时审计一并回滚。
//
// 客户端私钥（PKCS#8 PEM，约 240 字节）绝不进 SQLite、日志、审计或错误信息：它存放在密钥库（secrets）里，
// 条目 id 固定为 "gw.key.<gateway_id>"，表里只记录这个 id。
//
// # 一致性（表与密钥库是两个存储，没有跨存储事务）
//
//   - SavePeer：先写私钥，再开写事务写表与审计；事务失败则回滚删除刚写入的私钥（删除失败时返回的错误如实说明残留）。
//     同一 gateway_id 已存在时拒绝（[ErrPeerExists]），不覆盖已配对网关的私钥。
//   - DeletePeer：先在写事务里删表并写审计，提交后再删私钥。提交后删私钥失败时，网关已解除配对，错误满足
//     errors.Is(err, [ErrKeyCleanup])，残留的私钥条目无人引用。
//
// # Fail-Closed
//
//   - 密钥库不可用（NewPeerStore 收到 nil）时，SavePeer、DeletePeer 与 LoadClientCert 一律返回满足
//     errors.Is(err, [ErrSecretsUnavailable]) 的错误：不写表、不写审计、不读私钥。ListPeers 与 GetPeer 只读公开信息，不受影响。
//   - 读到的行不合法（列类型、gateway_id、指纹、证书与指纹不一致、secret_key_id 不是 "gw.key.<gateway_id>" 等）返回
//     [ErrCorruptPeer]，绝不当作“没有这个网关”或“没有网关”。
//   - 地址与名称、证书与私钥不匹配、指纹不合法都在写入之前拒绝（[ErrInvalid]），没有任何副作用。
//
// 时间只经可注入的 [Clock] 读取（guard_test.go 机械检查本包不直接使用系统时间）。本包只依赖 store、audit、secrets、
// 根模块的 internal/gwcrypto（证书与指纹校验）与 internal/egress（唯一的出站入口）。
package gatewayclient
