# 远程网页管理（Remote Web）

本参考文档描述内核的**远程网页管理**（Issue #86，M4-2）：`duohelm daemon` 在本机显式开启后，经同一份零构建 `web/` 前端与同源 `/api`，让手机或另一台电脑的浏览器通过 HTTPS 查看状态、插件、任务与审计并一键急停；以及无桌面 Linux 重启后密钥库的锁定态启动与远程高危解锁。实现在 `kernel/internal/remote`（纯 Go、无 CGO）、`kernel/cmd/duohelm` 的装配层与 `web/` 的远程模式前端。**仍然没有任何业务功能**：不含日报业务内容与企业微信推送，只对新设备配对、高危操作与暴力失败超阈值写结构化 `remote.security` 审计与事件，供未来通知模块订阅。

各层的字段级细节（表结构、迁移、校验口径、逐项失败语义）已经写在包文档 [`kernel/internal/remote/doc.go`](../../kernel/internal/remote/doc.go) 与 [本地存储](storage.md) 的“远程管理存储”一节；本页是它们之上的**设计总览**：边界、安全不变量、决策与验证入口。两处冲突时以源码与包文档为准。

## 职责与边界

- **负责**：
  - 默认关闭、只能在本机开启 / 关闭 / 改地址 / 改证书 / 改设备角色的远程 HTTP(S) 服务；
  - 非回环地址强制 HTTPS（用户自有证书热加载，或内核生成自签 CA）；
  - 设备认证：本机生成的一次性配对链接换取设备 Cookie，**回环地址同样不免配对**；每台设备独立角色，随时吊销；
  - 请求防线：`Host` 白名单、`noFramedAPI`、`POST` + `Origin` 同源、按来源限速与临时锁定；
  - 高危操作二次验证：Passkey（WebAuthn）与本机一次性确认码两条路径，授权令牌绑定设备与动作且单次有效；
  - 远程审计元数据（`client = web`、`device_id`、`role`、`remote_addr`、`reauth_method`、`reauth_cred_id`）；
  - 密钥库锁定态下的远程高危解锁入口（口令只在内存中，见 [密钥库](secrets.md)）。
- **不负责**：
  - 远程桌面外壳与远程 CLI（mTLS 设备证书，属中期规划）；
  - 企业微信等真实消息推送（只预留 `remote.security` 事件钩子）；
  - 任何业务功能；
  - 控制 API 本身的方法语义（见 [控制 API](control-api.md)），远程端口只是把同一个 `KernelService` handler 放在角色裁决与请求防线之后；
  - 放宽“非回环必须 HTTPS”：代码与 CLI 参数里**没有**“允许明文 HTTP”的开关，也没有任何方式在远程端口上关闭 TLS。

## 单一真相源（Source of Truth）

| 内容 | 真相源 |
| --- | --- |
| 包总览、表与同事务审计、TLS、配对与会话、中间件、二次验证、WebAuthn、服务封装的逐层说明 | [`kernel/internal/remote/doc.go`](../../kernel/internal/remote/doc.go) |
| 配置、设备与 Passkey 的持久化（`remote_settings` / `remote_devices` / `remote_passkeys`）与单一写入口 `Store` | [`store.go`](../../kernel/internal/remote/store.go)、迁移 [`0060_remote.sql`](../../kernel/internal/store/migrations/0060_remote.sql) |
| 非回环必须 TLS 的唯一判定点 `CheckListen`；用户证书热加载与自签 CA | [`tlscheck.go`](../../kernel/internal/remote/tlscheck.go)、[`tls.go`](../../kernel/internal/remote/tls.go)、[`autoca.go`](../../kernel/internal/remote/autoca.go) |
| 一次性配对（`GET` 只渲染确认页、`POST` 才兑换）、Cookie 会话、限速 | [`pairing.go`](../../kernel/internal/remote/pairing.go)、[`pairhttp.go`](../../kernel/internal/remote/pairhttp.go)、[`session.go`](../../kernel/internal/remote/session.go)、[`ratelimit.go`](../../kernel/internal/remote/ratelimit.go) |
| 角色白名单 `Authorize`（默认拒绝，登记 `requireReauth`） | [`authz.go`](../../kernel/internal/remote/authz.go) |
| 请求安全中间件与远程审计上下文 | [`middleware.go`](../../kernel/internal/remote/middleware.go)、[`auditctx.go`](../../kernel/internal/remote/auditctx.go) |
| 授权令牌与本机确认码 | [`reauth.go`](../../kernel/internal/remote/reauth.go) |
| WebAuthn 解析与验签（自研最小实现：`none` attestation + ES256）与 Passkey 流程 | [`cbor.go`](../../kernel/internal/remote/cbor.go)、[`cose.go`](../../kernel/internal/remote/cose.go)、[`webauthn.go`](../../kernel/internal/remote/webauthn.go)、[`passkey.go`](../../kernel/internal/remote/passkey.go)、[`passkey_store.go`](../../kernel/internal/remote/passkey_store.go) |
| HTTPS 服务封装、静态前端与安全响应头、远程专用接口 | [`server.go`](../../kernel/internal/remote/server.go)、[`serverapi.go`](../../kernel/internal/remote/serverapi.go) |
| daemon 装配、热生效控制器（`Start` / `Stop` / `Reconfigure`）与审计注入 | [`kernel/cmd/duohelm/remotectl.go`](../../kernel/cmd/duohelm/remotectl.go)、[`daemon.go`](../../kernel/cmd/duohelm/daemon.go)（第 8 步） |
| 本机专用 `RemoteAdminService`（只挂回环控制 API）与适配器 | [`kernel/internal/api/remoteadmin.go`](../../kernel/internal/api/remoteadmin.go)、[`kernel/cmd/duohelm/remoteadmin.go`](../../kernel/cmd/duohelm/remoteadmin.go) |
| CLI `duohelm remote enable\|disable\|status\|pair\|devices\|confirm-code` | [`kernel/cli/remote.go`](../../kernel/cli/remote.go) |
| 前端远程模式（角色裁剪、风险横幅、设备与安全页、二次验证弹窗、密钥库解锁） | [`web/pages/remote.js`](../../web/pages/remote.js) |
| 密钥库锁定态与内存解锁原语 | [`kernel/internal/secrets/locked.go`](../../kernel/internal/secrets/locked.go) |
| 依赖方向守卫 R31、R32 | [`kernel/archtest/rules_test.go`](../../kernel/archtest/rules_test.go)（规则说明见 [`doc.go`](../../kernel/archtest/doc.go)） |
| 安全与可用性实测 | [探针 P10](../../probes/p10-remote-web/README.md)（仅手动工作流 [`probe-p10.yml`](../../.github/workflows/probe-p10.yml)） |

## 主运行时路径

1. **启用**：本机 `duohelm remote enable [--addr 127.0.0.1:8443] [--tls-cert … --tls-key …] [--allowed-host …]` 经回环控制 API 的 `RemoteAdminService` 到达 daemon，`remote.Store` 在同一事务里写 `remote_settings` 与 `remote.enable` 审计，再由 daemon 的 `remoteController.Reconfigure` **热生效**（启动 / 停止监听器、断开活跃长流，无需重启）。daemon 启动时 `remote_settings.enabled = 1` 才监听，默认不占任何端口；设置读不出来时绝不监听（Fail-Closed）。
2. **配对**：本机 `duohelm remote pair --role readonly|ops|admin --name <设备名> [--ttl 5m]` 生成一次性链接（令牌只在内存、只存哈希、默认 5 分钟、单次兑换）。浏览器 `GET /pair/<token>` 只渲染确认页、**不消费**令牌（聊天软件的链接预览会自动 GET），页内按钮 `POST` 才兑换并签发 32 字节随机会话 Cookie：HTTPS 下名为 `__Host-duohelm_session`（`Secure; HttpOnly; SameSite=Strict; Path=/`，不带 `Domain`），回环明文 HTTP（`ssh -L` 场景）为 `duohelm_session`（`HttpOnly; SameSite=Strict; Path=/`）。库里只存 Cookie 的 SHA-256。
3. **每个请求**：安全响应头与传输检查 → `Security.Guard`（`Host` 必须是回环或允许主机；`noFramedAPI`：`Origin: null`、`Sec-Fetch-Dest` 为 `iframe` / `frame`、`Sec-Fetch-Site: cross-site` 的 `/api` 请求一律 403；`/api/` 只收 `POST` 且 `Origin` 必须同源，均不带 CORS 头）→ Cookie 认证（每次查库，吊销后下一次请求即 401）→ 角色裁决 `Authorize`（未登记的方法对所有角色拒绝）→ 需要二次验证的方法校验 `Duohelm-Reauth-Token`（令牌用完即废并在进入下游前从请求头删除）→ 把审计元数据放进 `context` 交给 daemon 注入的 `KernelService` handler。
4. **高危操作二次验证**：路径 A 是 Passkey（WebAuthn），只在 HTTPS + **非 IP 域名**下可用，IP 访问返回 `ip_host` 并引导路径 B；路径 B 是本机 `duohelm remote confirm-code` 生成的 8 位一次性确认码（默认 2 分钟、单次，失败计入限速）。成功后签发 60 秒、绑定设备与完整方法路径、单次有效的授权令牌。`sign_count` 规则兼容同步型 Passkey：存储值与收到值都为 0 放行，否则必须严格递增，不满足拒绝并写 `remote.security` 审计。
5. **锁定态与远程解锁**：仅当显式同时给 `--secrets-backend file` 与 `--secrets-deferred-unlock`（且**不给** `--secrets-passphrase-file`）时，daemon 才以密钥库锁定态启动；只给 `--secrets-backend file` 而两者都不给、或两者同时给，均为用法错误、daemon 拒绝启动（`validateSecretsFlags`，与 [密钥库](secrets.md) 一致）。锁定态下：只读查看与急停可用，访问密钥库返回 `ErrLocked`。`admin` 设备经二次验证后调用远程专用接口 `UnlockSecrets`，口令以 `application/octet-stream` 流式读入 `[]byte`（不经 JSON 与 `string`）在内存中解锁；解锁后 daemon 转发 `secrets.lock_state` 事件，网关客户端自动连接。
6. **停用与停机**：`duohelm remote disable` 或停机时先取消流级 context 结束 `WatchEvents` 等长流，再关闭监听器与全部连接并丢弃内存状态（配对链接、授权令牌、确认码、Passkey 挑战、限速计数）；库里已配对设备及其 Cookie 不受影响，重新启用后继续有效，要让设备失效必须吊销它。

## 角色矩阵（`authz.go` 白名单、默认拒绝）

| 角色 | 允许 |
| --- | --- |
| `readonly` | 查看状态、插件、任务与运行记录、审计与校验、急停状态、网关列表、自选名单（`ListWatchlist`）、事件流（`WatchEvents`）、本设备信息；**一键急停 `Halt`** |
| `ops` | `readonly` + `StartPlugin` / `StopPlugin` / `PausePlugin`、修改自选名单 `UpdateWatchlist`（不需要二次验证：只影响取哪些行情，不涉及交易，且可以改回来） |
| `admin` | `ops` + 高危操作，**每项都须先通过二次验证**：`Resume`（解除急停）、`PairGateway` / `UnpairGateway`、`UnlockSecrets`（解锁密钥库） |

**`Shutdown`（有序停机，Issue #87 P8.0）是本机专用方法，不在角色表里**：它登记在 `authz.go` 的 `localOnly`，`Authorize` 对任何角色（含 `admin` 与已通过二次验证）恒拒绝，远程 HTTP 返回 403，二次验证提示头也不带——远程设备不能让内核停机，因为停机后没有任何远程手段再把它拉起。远程端口复用的 `NewServiceHandler` 另有第二道门（没有注入停机控制器，恒 `PermissionDenied`）。

急停对所有已认证角色开放：它只会让系统更安全，门槛最低。完整设备列表只对 `admin` 可见，`readonly` / `ops` 只能看到自己这台设备。`authz_test.go` 遍历 `KernelService` 描述符，要求每个方法在 `rules`（角色表）或 `localOnly`（本机专用）二者之一有明确结论：新增 RPC 未登记时测试失败，登记前对远程设备一律不可用。

## 重要约束

- **默认关闭，只有本机能改**：远程端口只挂 `KernelService` 与 [`serverapi.go`](../../kernel/internal/remote/serverapi.go) 里登记的远程专用接口（会话信息、确认码兑换、Passkey 注册与断言、解锁密钥库）；`RemoteAdminService` 只挂在回环控制 API 上，远程端口访问它的路径返回 404。没有任何远程接口能修改 `remote_settings`、开关远程、生成配对链接或修改设备角色，已配对设备被盗也无法借此提权或扩大暴露面。
- **回环也要配对**；监听 `0.0.0.0` 或公网地址时，CLI 与网页持续显示风险提示（会话信息带 `listenNonLoopback`，前端据此显示常驻横幅，daemon 周期性记录风险日志）。
- **密钥只写不读**：任何远程界面与 API 都不得读出密钥明文；口令、配对令牌、Cookie 明文与确认码不进日志、审计、错误信息或 `--json` 输出（配对命令只把一次性链接输出给本机调用方 stdout）。
- **时间全部可注入**：链接过期、Cookie 过期、暴力锁定窗口、确认码与授权令牌过期、Passkey 挑战过期都经注入的 `Clock`，非测试代码不得直接读取系统时间。
- **依赖方向（`archtest` R31、R32）**：
  - R31：除 `kernel/cmd/duohelm` 与包自身外，任何包（含测试文件、客户端 `kernel/cli` / `kernel/tui` / `kernel/client` 与 `gateway`）不得直接导入 `kernel/internal/remote`。它与 R17、R27 同型，远程服务只在 daemon 里汇合；目标目录消失由 `TestRemoteRuleTargetExists` 判失败。
  - R32：`remote` 只依赖 `store`、`audit`、`secrets`、`web`、生成契约与根 `internal` 的辅助包（`winacl`、`testsandbox`），不得直接依赖 `api`、`halt`、`gatewayclient`、`config`、`scheduler`、`eventbus`、`manifest`、`supervisor`、`proctree`、`pluginipc` 与客户端层。`remote` 自己定义小接口，由 daemon 写适配器接入，所以不会为了复用控制 API 而导入 `api`（R17）。R32 是黑名单，不含将来新增的包，由评审把关（与 R18 同型）。
- **失败语义**：读取或解析失败是“未知”而不是“空 / 无 / 相等”：配置损坏时绝不监听，但本机仍能 `disable`；设备行不合法返回 `ErrCorrupt`，绝不当作“没有”。

## 决策记录与 P10 实测结论

决策已确认，记录在 [平台技术选型决策记录](../decisions/platform-tech-stack.md) 的“远程管理方案”与“密钥存储”两行。

- **远程管理方案（已定，已落地）**：默认关闭、仅本机开启；非回环强制 HTTPS 且不留明文开关；本机一次性配对链接换取 `__Host-` 设备 Cookie；`readonly` / `ops` / `admin` 三级白名单角色，急停对所有角色开放；高危操作二次验证走 Passkey（域名 + HTTPS）或本机一次性确认码；WebAuthn 采用自研最小实现（只支持 `none` attestation 与 ES256）。
- **无桌面 Linux 密钥库解锁（已定，已落地）**：**默认推荐网页远程高危解锁**（`--secrets-deferred-unlock` 锁定态启动，口令不落盘，解锁需要“admin 设备 + 二次验证 + 口令”，锁定期间仍可只读与急停，代价是每次重启都要有人在场）；**必须断电后自动恢复、且接受“主机被攻陷即暴露口令”的主机**，用 `systemd-creds` 交付的口令文件配合 `--secrets-passphrase-file` 自动解锁，部署文档须明说这个代价；**不做**“凭据存在就自动解锁、否则退回锁定态”的运行时自动回退（口令文件缺失时内核拒绝启动是 Fail-Closed，自动回退会把显式失败变成静默降级，需要单独的威胁分析）。两种做法在同一进程里不能并存（`--secrets-deferred-unlock` 与 `--secrets-passphrase-file` 同时给被拒），并存只能是运维显式选择的两种部署。
- **实测依据**：手动工作流 `probe-p10.yml` 于 2026-12-19 在 `ubuntu-latest` 上的 `debian:12-slim` 容器（镜像摘要 `sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c`，Debian 12，普通用户）运行：[运行 50441525403](https://github.com/xiaoapple0/DuoHelm/actions/runs/50441525403)，被测提交 `e93097f`，`PASS 47、FAIL 0、INFO 3、SKIP 0`。耗时（INFO，单次运行）：凭据式启动就绪约 250 ms、锁定态启动就绪约 60 ms、远程解锁（含 Argon2id）约 180 ms。逐项检查与口径见探针 README。
- **未覆盖（如实披露）**：真实 `systemd-creds` 的加密 / 解密、TPM2 绑定与 `LoadCredentialEncrypted=` 交付（容器里没有 `systemd-creds`，探针只模拟其运行期产物——0600 的口令文件）；真实浏览器与硬件 / 平台认证器（Touch ID、Windows Hello、手机）上的 Passkey；手机窄屏视觉检查与局域网 IP / Tailscale MagicDNS 真机复测（探针 README 里的人工清单）；`keyring` 后端；口令轮换；重新锁回后已建立的网关连接（已知限制）。

## 已知限制

- 口令清零是**尽力而为**：Go 运行时、HTTP 栈与 JSON 解码可能留下无法清零的口令副本，所以远程解锁接口以流式读入 `[]byte`、不经 `string`，但**不承诺**“内存中无残留”。详见 [密钥库](secrets.md)。
- 重新锁回（`Lock`）不会断开已建立的网关连接：新的私钥读取返回 `ErrLocked`，重连 Fail-Closed，已在线会话保持。
- `secrets.lock_state` 事件目前只在内核事件总线上，尚未经控制 API 转发给客户端。
- 非回环监听使用自签 CA 时，设备必须手动信任 CA（`duohelm remote status --ca` 导出）；Passkey 在 IP 访问时不可用。
- 探针没有浏览器引擎：它用 Go HTTPS 客户端模拟浏览器的请求头，不能替代真机核对。

## 验证命令

```sh
go test ./kernel/internal/remote/... ./kernel/cmd/duohelm/...   # 包单测、守卫与端到端（e2e_remote_test.go）
go test ./kernel/archtest/...                                   # R31、R32 与全部依赖方向规则
task web:test                                                # 前端远程模式的 node:test 单测（node --test "web/lib/*.test.mjs" "web/pages/*.test.mjs"）
node scripts/check-repo-guards.mjs                              # 文档索引与链接守卫
```

探针 P10 的运行方法、检查表与真机复测清单见 [探针 README](../../probes/p10-remote-web/README.md)。
