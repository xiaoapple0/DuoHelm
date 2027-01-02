// Package api 是 DuoHelm 内核的控制 API 服务端（M3.2a 骨架、M3.2b 只读查询、M3.2c 写操作、M3.2d 事件流、G3b-1 跨机网关）：用 Connect 协议（connectrpc.com/connect）对本机客户端
// （CLI、TUI、桌面外壳 duohelm-desktop，以及将来的网页远程管理）提供 duohelm.kernel.v1.KernelService。客户端与内核之间没有任何客户端专属的后门接口。
//
// # 范围（M3.2a–d）
//
// 本包目前实现服务骨架、GetStatus 与全部只读查询 RPC（ListPlugins、ListTasks、ListTaskRuns、ListAudit、VerifyAudit、GetHalt，见 query.go）：
// 回环监听、HTTP/1.1 与 h2c、会话 Token 鉴权、Host / Origin 校验、客户端类型解析、状态文件（kernel/apistate）的写入与删除、有序停机。
// 写 RPC（StartPlugin、StopPlugin、PausePlugin、Halt、Resume，见 write.go）：插件操作经 [PluginController] 执行，停用列表（plugins.disabled）经 [DisabledStore]
// 在 Server.pluginMu 一把互斥锁内“读 → 改 → 写”，实际生效的操作经 [AuditWriter] 写 actor = user 的 plugin.start / plugin.stop / plugin.pause 审计（含 client）；
// 失败与 StopPlugin 的幂等空操作不写审计；操作生效后的持久化与审计失败不回滚状态，而是返回写明“已生效但某步失败”的 CodeInternal。
// Halt / Resume 校验 reason（最长 256 字节、不含控制字符）后转发给 [HaltController]（actor 固定为 user），幂等与审计由急停控制器负责。
// 服务端流 WatchEvents（events.go）经 [EventSource] 订阅（适配器固定订阅事件总线的空前缀、缓冲 [EventBufferSize]）：先在本包内严格校验 topic_prefixes
// （非法前缀返回 CodeInvalidArgument，绝不交给会对非法前缀 panic 的事件总线），再在流内按 '.' 边界过滤；把 plugin.state、scheduler.run.*、kernel.halt
// 映射为契约事件（不认识的 Topic 与 Payload 类型不符的事件丢弃），维护流内从 1 递增的 seq，订阅的 Dropped() 增长时先发 EventsDropped，
// 经 [Clock] 每 [HeartbeatInterval] 发一条 Heartbeat；流在客户端断开、Shutdown 或订阅关闭时结束，结束前一定关闭订阅并停止定时器。
// 不支持断线续传：断线后客户端先取快照再重新订阅。
// 跨机网关（Issue #85 G3b-1，gateway.go）：ListGateways、PairGateway、UnpairGateway 经 [GatewayController] 执行；配对码是 [PairingCode]，不进审计、日志与错误信息（会离开本包的文本先经 redactText 抹掉）；
// 配对与解除配对的 gateway.pair / gateway.unpair 审计由网关客户端在持久化的同一事务里写（actor = user），本包不重复写；写操作的 context 脱离客户端取消、随 Shutdown 取消并有 60 秒总时限；
// gateway.state 事件映射为 gateway_state_changed（[GatewayStateEvent]）。
// 自选名单（watchlist.go）：ListWatchlist、UpdateWatchlist 经 [WatchlistController] 执行；名单真的变化时写 actor = user 的 watchlist.update 审计
// （新增与删除的代码、操作后的数量、client），修改与写审计整体在一把锁内（[Options.WatchlistLock]）；审计失败不撤销名单，返回写明“已生效”的 CodeInternal。
// 只读查询只做参数校验、排序、枚举映射与错误映射：读取失败一律是 CodeInternal（取消与超时是 CodeCanceled），细节只写日志，不报成空结果。
//
// # 无鉴权服务 handler 与审计元数据（Issue #86 R0）
//
// [NewServiceHandler] 只构造 KernelService 的服务实现（无监听、不写状态文件、不含 Host / Origin / Bearer 校验），供远程网页管理这类自带鉴权的前置层复用；
// [Serve] 内部用同一份实现再套 guard。调用方必须自行完成全部认证，不得把它直接暴露到监听上。前置层用 [WithClient] 固定客户端类型，
// 用 [WithAuditMeta] 把 device_id 等字段送进审计：插件操作的审计 payload 并入这些字段（服务端字段优先，同名键被丢弃），
// 急停与网关写操作的 context 保留它们，由适配器经 [AuditMetaFrom] 读取并转交（kernel.halt 见 halt.WithAuditExtra）。
// 与 [Serve] 共用停用列表时用同一把 [Options.PluginLock] / [HandlerOptions.PluginLock]。
//
// # 依赖方向
//
// 本包不导入任何其他 kernel/internal 包（archtest R16，且本包必须保持单包，不建子包）：它在本包里定义自己需要的小接口
// （[HaltReader]、[PluginReader]、[TaskReader]、[AuditReader]，以及写操作的 [PluginController]、[DisabledStore]、[AuditWriter]、[HaltController]，以及事件流的 [EventSource]、跨机网关的 [GatewayController]），由 daemon（kernel/cmd/duohelm）写适配器
// 把 supervisor、scheduler、halt 等接上。因此本包可以完全用假实现做单元测试。本包可以依赖 kernel/apistate 与生成的契约 gen/go。
//
// # 安全模型
//
//   - 只监听回环地址：[Options.ListenAddr] 只接受 IP 字面量 127.0.0.1 或 ::1，默认 127.0.0.1:0（随机端口）；
//   - 会话 Token：启动成功后生成 32 字节 crypto/rand 随机数（Base64URL 无填充），经 apistate 写入 <数据目录>/api.json，每次启动轮换；
//   - 每个请求（含流）依次经过：Host 校验 → Origin 校验 → Bearer 鉴权。Host 只能是 127.0.0.1:<端口>、localhost:<端口>、
//     [::1]:<端口>（防 DNS 重绑定），否则 HTTP 403；带 Origin 头的请求一律 HTTP 403（CLI / TUI 不发送它，浏览器跨源请求一定带它）；
//     Authorization: Bearer <token> 用 crypto/subtle 常量时间比较，缺失或错误返回 CodeUnauthenticated（按请求的协议编码，
//     错误信息不回显收到的值）。鉴权在 HTTP 层完成，早于读取请求体与协议解析；
//   - 客户端类型取自请求头 DuoHelm-Client，只接受 cli、tui、desktop、web，缺失或其他值记为 unknown（不拒绝请求，只影响之后审计里的 client 字段）；
//   - Token 只出现在状态文件与请求头里：日志、错误信息与 panic 信息都不含它（[Server.State] 返回的 apistate.State 在格式化时也会屏蔽它）。
//
// # 停机顺序
//
// http.Server.Shutdown 会等所有进行中的 handler 返回，包括长期不结束的服务端流，所以服务持有一个流级 context
// （所有流 handler 都经 [Server.StreamContext] 从它派生）。[Server.Shutdown] 的顺序固定为：① 取消流级 context，
// 让进行中的流立即正常结束；② http.Server.Shutdown(ctx)，超过 ctx 期限仍未结束时强制关闭剩余连接；③ 删除状态文件（只删自己写的那一份）。
//
// # 时间
//
// 逻辑里不直接读取系统时间或创建定时器：启动时刻与事件流心跳都经可注入的 [Clock]（clock.go 是本包唯一允许读取系统时间的文件，由 guard_test.go 机械检查）。
//
// # 已知限制
//
//   - 只有一个会话 Token，没有按客户端区分的凭据；同机其他能读取状态文件的同用户进程都能调用 API（POSIX 靠 0600 与 0700 数据目录，
//     Windows 靠 apistate 设置并校验的 NTFS DACL）；
//   - 不提供 TLS：监听只在回环上，Token 与流量不离开本机；
//   - h2c 只支持“先验知识”方式（客户端直接说 HTTP/2），不支持 HTTP/1.1 Upgrade: h2c；
//   - 不限制并发连接数与单个客户端的请求速率。
package api
