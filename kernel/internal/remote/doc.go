// Package remote 是 DuoHelm 内核的远程网页管理（Issue #86）。本包目前只含 R1a：远程管理配置与已配对设备、设备 Passkey 的
// 持久化存储 [Store]（TLS、配对会话、中间件、二次验证与 HTTPS 服务由后续子任务在本包内增加）。
//
// # 表与单一写入口
//
// 三张表由迁移 0060_remote.sql 创建，本包是唯一写它们的地方：
//
//   - remote_settings：至多一行（id 固定为 1），记录是否启用、监听地址、TLS 模式与证书路径、允许的 Host 列表。
//     没有这一行视为默认配置：未启用。
//   - remote_devices：已配对设备。角色 role 只能是 readonly / ops / admin（表上有 CHECK），只存会话 Cookie 的 SHA-256 哈希
//     （session_token_hash，唯一索引，供认证按哈希查设备），绝不存 Cookie 明文；revoked_at_ns 非空即立即失效，行永不删除。
//   - remote_passkeys：设备绑定的 Passkey，只存凭据 ID 与 COSE 公钥、sign_count 与 rp_id，关联 device_id（外键）。
//
// # 同事务审计
//
// 所有写操作都在同一个 store.WithWriteTx 写事务里完成表写入与 audit.AppendTx，审计失败则整个写入回滚，不会出现
// “状态变了没有审计，或有审计状态没变”：
//
//	remote.enable            [Store.Enable]           写入配置并启用（已启用时再次调用即修改配置，同样写审计）
//	remote.disable           [Store.Disable]          关闭；本来就未启用时是幂等空操作，不写库、不写审计
//	remote.pair              [Store.Pair]             登记一台新设备（调用方已把会话 Cookie 哈希好，明文不经过本包）
//	remote.revoke            [Store.Revoke]           吊销设备，并在同一事务里把它的全部 Passkey 一并标记失效；已吊销时幂等空操作
//	remote.passkey_register  [Store.RegisterPasskey]  为 admin 设备登记 Passkey（只存公钥与凭据 ID）
//
// 审计 payload 固定含 client，调用方给出非空 remote_addr 时另含 remote_addr；各操作再带自己的字段（设备 id、角色、配置、凭据 id 等）。
// payload 里的键名不得含 audit 会脱敏的子串（secret / token / password / passphrase / credential / private_key），
// 所以不写会话令牌哈希，也不写 Passkey 公钥。调用方给出的字段与控制器自己的字段同名时，以控制器的为准。
//
// # 失败语义（Fail-Closed）
//
// 读取到不合法的行（列类型不符、角色未知、哈希不是 64 位小写十六进制、时间戳非正、Host 列表不是字符串数组等）返回满足
// errors.Is(err, [ErrCorrupt]) 的错误，绝不当作“没有”。写入前对新值使用与读取同一套校验，保证写进去的行下次一定读得出来。
// 参数不合规返回满足 errors.Is(err, [ErrInvalid]) 的错误，没有发生任何读写。
//
// # 边界
//
// 本包只做存储与校验：监听地址是否回环、非回环是否必须 TLS 属 R1b，一次性配对令牌、Cookie 签发与角色权限矩阵属 R1c，
// 本包不判断。写入不加进程内锁：所有写都经 WithWriteTx 串行，存在性与唯一性检查在写事务内完成。
// 时间只经可注入的 [Clock] 读取（guard_test.go 机械检查本包不直接使用系统时间）。
package remote
