// Package gatewayclient 是内核侧的跨机网关客户端。本阶段（Issue #85 G1c）只落地已配对网关的持久化存储 [PeerStore]；
// mTLS 拨号、配对流程、心跳与重连属后续子任务（G3a-1、G3a-2）。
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
// 时间只经可注入的 [Clock] 读取（guard_test.go 机械检查本包不直接使用系统时间）。本包只依赖 store、audit、secrets
// 与根模块的 internal/gwcrypto（证书与指纹校验）。
package gatewayclient
