// Package server 是 duohelm-gateway 跨机服务端：失联保护 / 急停安全状态机 [Safety]（G2b-1），以及 gRPC 服务端 [Server]
// （G2b-2）——实现 GatewayControlService（Pair / Heartbeat / SyncSafetyState / GetGatewayStatus），
// 把 auth 认证与 [Safety.Admit] 裁决串成拦截链，并把其余调用（EchoService、PluginLifecycle 等）经可注入的 [Backend] 原样转发；
// 同时提供进程内模拟回声后端 [EchoBackend]（不拨号、不监听端口）。
//
// 安全状态由三个相互独立的标志构成，任何一个成立网关都拒绝转发（与 gateway.proto 的 SafetyState 一致）：
//   - Isolated（失联保护）：初始为 true。只有已配对内核先建立心跳流（[Safety.OpenHeartbeat]），
//     且在这条流存活期间完成一次状态同步（[Safety.Sync]），才解除；心跳超时（默认 15s）、流关闭
//     ([Safety.Close])、被新流取代或 [Safety.Isolate] 之后立即回到 true，并且必须重新建流、重新同步才能再次解除。
//     失联保护期间到达的调用（含网络恢复前积压的请求）一律返回 Unavailable。
//   - Halted（内核急停）：最近一次同步过来的内核急停状态，为 true 时返回 FailedPrecondition。
//   - ExecutionDisabled（本地禁止执行）：来自 guard，持久化，返回 FailedPrecondition。
//
// [Safety.Admit] 的裁决顺序固定：失联保护 → 急停 → guard（本地禁止执行 → 白名单 → 频次）。
//
// 实现约定：
//   - 超时由读路径按注入时钟惰性判定并“锁存”：一旦发现某条流已超时，它就永久失效，之后迟到的心跳不能复活它
//     （[Safety.Beat] 返回 [ErrStreamClosed]），内核必须重建心跳流并重新同步。[Safety] 本身不启动 goroutine 或定时器，
//     时间推进完全由注入的时钟决定，测试不需要真实 sleep。
//   - 心跳间隔为负（时钟回拨）按超时处理（Fail-Closed）；系统时钟的读数带单调时间，不受墙钟回拨影响。
//   - 平台阶段一个网关只配对一个内核，所以同一时刻只有一条有效心跳流：新流取代旧流，旧流之后的心跳与关闭都不再生效
//     （旧流关闭不会误伤新流）。[Safety.Sync] 不绑定具体的流，总是成功并记录内核急停状态；
//     只有当前有一条存活的流时才解除失联保护，没有存活流时返回的快照 Isolated 仍为 true（与 gateway.proto 一致）。
//
// 服务端与转发（见 [Server]）：
//   - 拦截链固定为 认证 → Admit 裁决 → 处理器；只有 GatewayControlService 的四个方法按完整方法名精确豁免 Admit
//     （它们是解除失联保护的途径），其余一切调用（含已知服务上的未知方法、duohelm.gateway.* 下的任何方法）都先裁决；
//   - 转发层不解析消息，只透传字节；duohelm.gateway.* 命名空间永不转发；后端错误只保留 gRPC 状态码，信息换成固定文本；
//   - 裁决只在调用开始时进行，已转发的长流不会被中途打断；
//   - 没有明文模式：[ServerConfig.TLS] 必填。
//
// 受 archtest R2 约束，本包不得导入 kernel/internal。
package server
