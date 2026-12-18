// Package client 是 CLI、TUI 等同机客户端连接内核控制 API 的基础包（M3.4a）：发现状态文件、拨号、注入鉴权头、
// 流空闲看门狗与错误分类。服务端见 [控制 API]（kernel/internal/api），契约见 proto/duohelm/kernel/v1/kernel.proto。
//
// # 连接
//
// [Dial] 读取 <数据目录>/api.json（[apistate.Read]，Fail-Closed），构造生成的 kernelv1connect.KernelServiceClient：
//   - HTTP 客户端基于 netguard.NewTransport()，只能拨回环，不读代理环境变量；对其 Protocols 字段启用 HTTP/1.1 与明文 HTTP/2，
//     不写出 net/http 的 Transport 类型名（netguard 守卫禁止）。内核同时支持两种协议，服务端流在两种下都可用；
//   - 每个请求（一元与流）经 Connect 拦截器注入 Authorization: Bearer <Token> 与 DuoHelm-Client: <客户端类型>；
//   - http.Client.Timeout 固定为 0，否则服务端流会被整体超时切断；一元调用的超时由调用方经 context.WithTimeout 控制。
//
// [Client] 还持有独立的 RemoteAdmin 字段（kernelv1connect.RemoteAdminServiceClient，Issue #86 R3b）：本机管理远程网页管理的 RPC，
// 与 KernelService 客户端共用同一个 HTTP 客户端与拦截器（同样带 Token 与客户端类型）；远程 HTTPS 端口没有这个服务。
//
// Dial 只读状态文件、不发网络请求：内核是否真的在监听，要到第一次调用才知道。
//
// # 流空闲看门狗
//
// [Client.Watch] 包装 WatchEvents：每收到任意消息（含 Heartbeat）就推迟到期时刻，[StreamIdleTimeout]（90 秒，经注入的 [Clock]）
// 内没有收到任何消息就取消该流，[EventStream.Err] 返回 [ErrStreamIdle]，用于发现半开连接。CLI events 与 TUI 共用它。
// 内核不支持断线续传：断线（任何非 nil 的 Err）后调用方应先取快照再重新订阅，重连策略不在本包。
//
// # 错误分类
//
// 经 Client 发出的调用与 Dial 返回的错误，以下几类可用 errors.Is 判别（CLI 把它们统一映射为退出码 3）：
//   - [ErrNotRunning]：状态文件不存在，或连接被拒绝（后者提示状态文件可能残留自已退出的内核）；
//   - [ErrStateInvalid]：状态文件存在但不可信（版本不认识、字段异常、权限过宽等）；
//   - [ErrUnauthenticated]：内核拒绝了 Token（状态文件里的 Token 与运行中的内核不一致）；
//   - [ErrStreamIdle]：事件流看门狗超时。
//
// 其余错误（其他 RPC 错误码、取消、超时）原样返回，可用 connect.CodeOf 查看错误码。
//
// # Token 保密
//
// Token 只出现在状态文件与请求头里：本包的错误信息、[Client.String] 与日志都不含它。
//
// # 依赖与已知限制
//
// 只依赖 kernel/apistate、gen/go、connectrpc.com/connect、internal/netguard 与标准库，不依赖 kernel/internal/...。
// 本包不做自动重连与版本协商（GetStatus 的 api_version 由调用方判断）。
//
// [控制 API]: ../../docs/subsystems/control-api.md
package client
