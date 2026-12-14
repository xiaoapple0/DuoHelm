// Package gwcrypto 是跨机网关两端（内核的网关客户端与独立的 duohelm-gateway）共用的密码学原语：
// 自签 CA 与端实体证书、SHA-256 证书指纹固定的 mTLS 配置，以及一次性配对码。
//
// 范围：
//   - 纯 Go 标准库（crypto/ecdsa、crypto/x509、crypto/tls、crypto/sha256、crypto/subtle），无 CGO、无第三方依赖；
//     受 archtest R3 约束，不得导入 kernel 或 gateway。
//   - 只提供原语：不读写磁盘、不做网络监听或拨号、不持有配对会话状态。
//     私钥与证书的持久化、配对码的有效期与防暴力锁定、gRPC 拦截器由调用方实现。
//
// 安全约定：
//   - 身份由叶证书的 SHA-256 指纹固定决定，不使用系统根证书池，不校验主机名；强制 TLS 1.3；指纹比较是常量时间的。
//   - 任何校验失败（空或非法指纹、证书过期或未生效、用途或密钥类型不符、指纹不匹配）都是拒绝，不存在放行的兜底。
//   - 私钥与配对码是敏感值：类型自带 String / Format / slog / MarshalText 屏蔽，错误文本不回显输入；
//     只有显式调用 [PrivateKeyPEM.Bytes] 与 [PairingCode.Reveal] 才得到明文。
//   - 证书有效期默认 10 年。固定的是叶证书指纹，过期后只能重新配对；到期前 30 天的告警由使用方发布，续期流程不在本包。
package gwcrypto
