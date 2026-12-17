// Package admin 是 duohelm-gateway 的本机回环管理服务：实现 gateway.proto 的 GatewayAdminService
// （CreatePairingCode / Unpair / GetLocalStatus / GetGuard / SetGuard / SetExecutionDisabled），
// 只供同一台机器上的 `duohelm-gateway` CLI 调用，绝不挂在跨机 mTLS 端口上（跨机端口只承载 GatewayControlService 与转发）。
//
// # 传输与安全模型（与内核控制 API 同口径）
//
//   - 只监听 127.0.0.1 上的随机端口（[Serve] 没有可配置的监听地址），协议是 Connect（HTTP/1.1，JSON 与二进制均可，也接受明文 HTTP/2）；
//   - 最外层 HTTP 中间件对所有路径与方法统一生效，顺序固定：Host → Origin → Bearer 鉴权。
//     Host 只能是 127.0.0.1 / localhost / [::1] 加实际监听端口（防 DNS 重绑定）；带 Origin 头（即使值为空）一律 403（浏览器跨源请求一定带它）；
//     Authorization 必须恰好一个 `Bearer <token>`，Token 是 32 字节随机数的 Base64URL（无填充）编码，每次启动轮换，经常量时间比较；
//   - 不提供任何跳过鉴权的开关。
//
// # 状态文件 gateway-api.json
//
// 监听成功、Token 生成之后，[Serve] 把地址与 Token 原子写入 <网关数据目录>/gateway-api.json（[StateFileName]），
// 格式、权限与读取校验完全复用 kernel/apistate（经它新增的 WriteFile / ReadFile / RemoveFile 指定文件名）：
// POSIX 权限 0600，Windows 受保护的私有 DACL 并经 winacl.CheckPrivateHandle 复核；读取方（G2d 的 CLI）用
// apistate.ReadFile(dir, admin.StateFileName)，任何非 nil 错误都不得尝试连接。[Server.Shutdown] 停机时删除它（只删自己写的那一份）。
// 它与内核的 api.json 是两个互不相干的文件：同一数据目录下网关与内核各管各的。
//
// # 语义要点
//
//   - CreatePairingCode：委托 auth.Pairing；网关已配对内核时返回 FailedPrecondition（单内核约束，须先 Unpair），ttl_seconds 超过 3600 返回 InvalidArgument。
//     配对码明文只出现在这条响应里，不进入日志与错误；
//   - Unpair：先作废未使用的配对码（等待在途 Pair 结束），再清空白名单，最后立即断开已建立的跨机连接（失联保护）；幂等，未配对时 was_paired 为 false；
//   - SetGuard：只允许调低，由 guard.Lower 裁决（放宽或不合法 InvalidArgument，持久化失败 Internal）；
//   - SetExecutionDisabled：持久化成功才返回成功，持久化失败返回 Internal 且开关保持原值；
//   - 内部错误只返回固定文案，不回显底层错误（可能含路径），详情只写本机日志。
//
// # 不在本包
//
// 监听 mTLS 跨机端口与转发（gateway/internal/server）、CLI 子命令与 serve 装配（gateway/cmd/duohelm-gateway，G2d；LastHeartbeat 回调来自 server.Safety.LastHeartbeat）、托管插件后端（gateway/internal/host，G2e）。
// 受 archtest R2 约束，本包不得导入 kernel/internal，所以安全模型是照搬而不是导入内核控制 API 的实现。
package admin
