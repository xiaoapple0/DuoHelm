// Package remote 是 DuoHelm 内核的远程网页管理（Issue #86）。本包目前含 R1a：远程管理配置与已配对设备、设备 Passkey 的
// 持久化存储 [Store]，以及 R1b：强制 TLS 层（[CheckListen]、[NewTLS]），以及 R1c：一次性配对、会话 Cookie、防暴力限速与角色权限矩阵（[Auth]、[Limiter]、[Authorize]），以及 R2a：请求安全中间件与远程审计上下文（[Security]、[AuditInfo]），以及 R2b-1：高危操作授权令牌与本机一次性确认码（[Reauth]），以及 R2b-2a：WebAuthn 数据解析与验签纯函数（[VerifyRegistration]、[VerifyAssertion]），以及 R2b-2b：Passkey 注册与断言流程（[Passkeys]、[CheckPasskeyOrigin]、[SignCountOK]），以及 R3a-1：HTTPS 服务封装与会话信息、远程解锁接口（[Server]）。启停由 kernel/cmd/duohelm 的热生效控制器负责（R3a-2，本包不含，因 R17 只允许 cmd 层同时依赖 api 与本包）。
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
// # 强制 TLS 层（R1b）
//
// [CheckListen] 是“非回环监听必须 TLS”的唯一判定点：回环只认 IP 字面量，localhost 与其他主机名、0.0.0.0、:: 都按非回环处理；
// 没有 TLS 配置（空 mode）只有回环地址放行。[TLSOptions] 里没有任何布尔字段或“跳过 / 明文”类选项，[NewTLS] 也不接受空 mode。
//
//   - [TLSFiles]：用户自有证书与私钥，按 [TLSOptions.ReloadInterval]（可注入时钟，默认 30 秒）轮询文件内容的 SHA-256，
//     变化后经 tls.Config.GetCertificate 热加载；失败（缺失、半截写入、不匹配、过期）保留旧证书并记错误日志。
//     本层不启动 goroutine 或定时器：轮询发生在握手取证书时，[TLS.Reload] 可立即检查。
//   - [TLSAutoCA]：数据目录下私有子目录 [AutoCADirName]（POSIX 0700 / Windows winacl）里首次生成自签 CA 与带 SAN 的服务端证书
//     （私钥文件 POSIX 0600 / Windows 受保护 DACL），之后复用同一个 CA；不会静默重建 CA。[TLS.CACertPEM] 与 [ReadCACert] 导出 CA 公钥 PEM。
//
// # 配对、会话与角色矩阵（R1c）
//
//   - [Pairings]：内存里的一次性配对令牌（不落盘、32 字节熵、默认 5 分钟、单次兑换，内存只存哈希）。[Auth.PairHandler] 的 GET / HEAD /pair/<token> 只渲染确认页、
//     绝不消费令牌（链接预览会自动 GET），POST 才兑换并签发会话 Cookie。
//   - [Auth.Authenticate]：HTTPS 下只认 __Host-duohelm_session，回环明文只认 duohelm_session（均 HttpOnly、SameSite=Strict、Path=/），回环同样须先配对；
//     每次认证查库，设备吊销后下一次请求即 [ErrUnauthenticated]；非 TLS 且本地地址不是回环的请求返回 [ErrInsecureTransport]。
//   - [Limiter]：按来源（IPv6 取 /64）与全局桶计失败，达到阈值临时锁定，触发时写 remote.auth_lockout 审计；时间全部经注入的 [Clock]。
//   - [Authorize]：按完整方法名的白名单、默认拒绝；急停 Halt 对所有角色开放，高危操作返回 requireReauth。
//
// # 请求安全中间件与审计上下文（R2a）
//
// [Security] 的校验顺序固定，前三步（[Security.Guard]）任一失败直接 HTTP 403、不带任何 CORS 头、不进入下游：
//
//  1. Host 必须是回环（127.0.0.0/8、::1、localhost）或 [SecurityOptions.AllowedHosts] 里的主机，防 DNS 重绑定；
//  2. noFramedAPI：/api/ 请求带 Origin: null、Sec-Fetch-Dest 为 iframe / frame（另含 embed / object）或 Sec-Fetch-Site 为 cross-site 一律拒绝；
//  3. /api/ 只收 POST，其他路径上除 GET / HEAD 外的方法同为修改类；修改类请求的 Origin 必须与 <scheme>://<Host> 严格相同，
//     没有 Origin 时只有 Sec-Fetch-Site 恰为 same-origin 才放行；
//  4. [Security.Authenticate]：设备 Cookie 认证（库里的哈希再做一次常量时间比对、核对未吊销），成功后经 [Store.TouchDevice]
//     节流更新 last_seen_ns（不写审计），并把 [AuditInfo] 放进 context。
//
// 本包不能导入 api（archtest R17），所以审计上下文经 [SecurityOptions.InjectAudit]（[AuditInjector]）由 daemon 的适配器注入控制 API：
// client = web、device_id、role、remote_addr，高危操作经 [Security.WithReauthCredID] 追加 reauth_cred_id。
//
// # 高危操作二次验证（R2b-1）
//
// [Reauth] 在内存里维护授权令牌与本机一次性确认码（不落盘、内存只存 SHA-256、单次使用、时间经 [Clock]、不写日志与审计）：
//
//   - 授权令牌：二次验证通过后签发（[Reauth.IssueToken]，路径 A 的 Passkey 流程用；[Reauth.RedeemConfirmCode] 内部为路径 B 签发），默认 60 秒，
//     绑定 device_id 与目标动作（[Authorize] 登记为 requireReauth 的完整方法名）。requireReauth 的方法必须经 [Reauth.Consume] 核验并消费，
//     设备或动作不符、过期、重用一律 [ErrReauthInvalid]，绑定不符时令牌同时作废。
//   - 本机确认码（路径 B）：[Reauth.CreateConfirmCode] 生成 8 位（40 位熵）、默认 2 分钟；[Reauth.RedeemConfirmCode] 单次核销换取授权令牌，
//     失败计入 [Limiter]（可与 [Auth.Limiter] 共用），锁定期间返回 [ErrLocked] 且不消费确认码。
//   - [ReauthToken] 与 [ConfirmCode] 的格式化与 slog 输出都是 [REDACTED]，错误文案不含输入。
//
// # WebAuthn 解析与验签原语（R2b-2a）
//
// cbor.go、cose.go、webauthn.go 是纯函数（不读时钟、不访问存储、不写日志与审计），自研最小实现（门禁 WEBAUTHN_LIB 取推荐方案），
// 无第三方依赖，只支持 attestation fmt = none、ES256（ECDSA P-256 + SHA-256）与不含扩展的 authenticatorData：
//
//   - 最小 CBOR 子集（cbor.go）：只认整数、byte string、text string 与 map；拒绝不定长、数组、tag、浮点与 simple value、重复键、
//     非整数或 text 的键、非法 UTF-8、超出 int64 的整数、超过 4 层的 map 嵌套、超过 32 项的 map、超过 [MaxCBORInputBytes] 的输入与尾部多余字节。
//   - [ParseCOSEKeyES256]：kty = 2、alg = -7、crv = 1、x / y 各 32 字节且点在曲线上，未知标签返回 [ErrWebAuthnUnsupported]。
//   - [ParseAuthData]、[ParseAttestationObject]：rpIdHash、UP / UV / BE / BS / AT / ED 标志、sign_count、attested credential data；
//     ED（扩展数据）与非 none 的 attestation 返回 [ErrWebAuthnUnsupported]；[AuthData.CheckRPID]、[AuthData.CheckFlags] 核对 rpIdHash 与 UP / UV。
//   - [VerifyClientData]：type / challenge / origin 逐字节核对，键不得重复且区分大小写，challenge 必须是规范的 base64url，拒绝 crossOrigin 与 topOrigin。
//   - [VerifyAssertionSignature]：对 authenticatorData || SHA-256(clientDataJSON) 做 DER 编码的 ECDSA P-256 验签；
//     [VerifyAssertion] 与 [VerifyRegistration] 把上述步骤按固定顺序串起来，供 [Passkeys] 的注册 / 断言流程直接调用。
//
// 所有拒绝都带哨兵：[ErrWebAuthnMalformed]、[ErrWebAuthnUnsupported]、[ErrWebAuthnMismatch]、[ErrWebAuthnFlags]、[ErrWebAuthnSignature]；
// 调用方参数不合规（空 RP ID / origin、挑战不足 16 字节）返回 [ErrInvalid]。挑战签发与过期、sign_count 规则、审计与授权令牌由 [Passkeys] 负责（R2b-2b）。
//
// # Passkey 注册与断言流程（R2b-2b）
//
// [Passkeys] 把上面的纯函数接成路径 A（二次验证用 Passkey），自己不接 HTTP，由 [Server]（R3a-1）解码请求后调用：
//
//   - 来源：[CheckPasskeyOrigin] 要求 HTTPS + 非 IP 域名；纯 IP（含 Tailscale / 局域网 IP）与明文 HTTP 返回 [*PasskeyUnavailableError]（[ErrPasskeyUnavailable]），
//     其 Hint 引导改用本机确认码（duohelm remote confirm-code）。
//   - 挑战：32 字节、按 (设备, 种类, 动作) 唯一、默认 2 分钟、时间经 [Clock]；完成请求不论成败都消耗挑战，所以过期与重放一律 [ErrPasskeyChallengeInvalid]。
//   - 注册：[Passkeys.BeginRegistration] / [Passkeys.FinishRegistration]，仅 admin 为自身设备绑定，只存公钥与 cred_id。
//   - 断言：[Passkeys.BeginAssertion] / [Passkeys.FinishAssertion]，凭据必须属于本设备与当前 RP ID，通过后经 [Reauth.IssueToken] 签发授权令牌。
//   - sign_count（[SignCountOK]、[Store.AdvancePasskeySignCount]）：存储值与收到值都为 0 放行（同步型 Passkey），否则收到值必须严格大于存储值；
//     回退同事务写 remote.security 审计并返回 [ErrSignCountRegression]。
//   - 失败计入 [Limiter] 并写 remote.security 审计（[Store.RecordSecurity]，不含挑战、签名与公钥）；设备吊销时 [Store.Revoke] 已同事务使其 Passkey 失效。
//
// # HTTPS 服务封装与远程自有接口（R3a-1）
//
// [Server] 把上面各层装配成一个 http.Handler 与 [Server.Serve]（先 [CheckListen]，TLS 模式非空时用 [NewTLS] 的配置包装监听器，ALPN 协商 h2 / http/1.1，h2 由单测断言）。
// 它不决定何时启停、不读写 remote_settings，也不创建 Store / Auth 等依赖，全部由 [ServerOptions] 注入（daemon 装配与热生效启停控制器在 kernel/cmd/duohelm 的 remoteController，R3a-2）：
//
//   - 路由：[Security.Guard] 包在整个路由外层（先于 ServeMux 的路径规范化重定向，//api/x、/api 等也先过 Host / Origin 校验）；/pair/ 交给 [Auth.PairHandler]（配对尚无会话）；/api/ 走 [Security.Authenticate]（认证）→ [Authorize] → 二次验证
//     → 去掉 /api 前缀后交给注入的 KernelService handler（R0，由调用方用 api.NewServiceHandler 构造，本包不 import api）；
//     其余路径是只读静态前端（web.Files()，仅 GET / HEAD，不列目录，/api 的任何大小写变体都不回退到前端）。
//   - 安全响应头：每个响应（含 403 / 404 / 405 与明文拒绝）都带严格 CSP（default-src 'self'，无内联脚本，frame-ancestors 'none'）、
//     nosniff、X-Frame-Options、no-referrer、COOP / CORP、Permissions-Policy 与 Cache-Control: no-store；静态文件为 no-cache；
//     HSTS 只在 HTTPS 且 Host 非回环时发送。非回环来源的明文 HTTP 请求一律 403（[Server] 自己再做一次传输检查，不只依赖监听检查）。
//   - 二次验证：[Authorize] 返回 requireReauth 时，从请求头 Duohelm-Reauth-Token 取令牌调用 [Reauth.Consume]（令牌绑定设备与完整方法名、单次有效）；
//     失败返回 403 且带 Duohelm-Reauth: required；该头在转发给内层 handler 前删除，成功的授权方式与凭据 ID 经 [Security.WithReauthGrant]
//     写入 [AuditInfo]（ReauthMethod / ReauthCredID），随 R0 写操作的审计带出。
//   - 远程自有接口（OwnServicePrefix = /duohelm.remote.v1/，JSON over POST，Origin 校验同 /api）共 7 个：GetSession（只读）、UnlockSecrets、
//     RedeemConfirmCode、Begin/FinishAssertion、Begin/FinishRegistration。它们只做会话信息、二次验证与密钥库解锁，
//     **没有**修改 remote_settings、启停远程、创建配对链接或改角色的接口（server_test.go 的 TestRemotePortHasNoConfigEndpoints 锁定路由集合）。
//   - GetSession：返回当前设备、角色、是否监听在非回环地址及风险提示、密钥库锁态与 Passkey 可用性；readonly / ops 只看到自己的设备，admin 看到全部未吊销设备
//     （不含 Cookie 哈希、公钥等敏感字段）。
//   - UnlockSecrets：admin + 二次验证（[MethodUnlockSecrets] 在 [Authorize] 里要求 reauth）。口令是请求体（application/octet-stream），
//     经 secrets.ReadPassphrase 流式读进 []byte 后交给 [SecretsUnlocker].Unlock，全程不转 string、不经 JSON；口令错误计入 Server 自有的独立 [Limiter]（不与配对、二次验证共用：二次验证成功会清零所在来源的失败计数），
//     成败都写 remote.security 审计（[ReasonSecretsUnlocked] / [ReasonSecretsUnlockFailed]，只含设备、角色与二次验证方式，不含口令）。
//     没有注入 SecretsUnlocker（密钥库不是延迟解锁模式）时返回 400 not_supported。
//   - 首次初始化：secrets.enc 不存在时，admin 经二次验证提交的第一个口令即成为该密钥库的口令（与本机 --secrets-passphrase-file 首次创建一致），
//     之后须提交同一口令。
//
// # 边界
//
// 本包的存储层只做存储与校验，不判断监听地址（由 [CheckListen] 判断）。[Server] 把角色裁决 [Authorize]、[Reauth] 与 [Passkeys] 接到 /api 与 HTTPS 服务，
// daemon 在 kernel/cmd/duohelm 装配它（R3a-2，仅当 remote_settings.enabled = 1 才监听）。写入不加进程内锁：所有写都经 WithWriteTx 串行，存在性与唯一性检查在写事务内完成。
// 时间只经可注入的 [Clock] 读取（guard_test.go 机械检查本包不直接使用系统时间）。
package remote
