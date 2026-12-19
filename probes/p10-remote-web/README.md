# p10-remote-web

探针 P10（[Issue #86](https://github.com/xiaoapple0/duohelm/issues/86)）：远程网页管理的安全与可用性实测。它拉起**真实的 `duohelm` 二进制**，经本机 CLI 启用远程管理、生成一次性配对链接、吊销设备，再用信任自签 CA 的 **HTTPS 客户端 + Cookie** 像浏览器一样访问远程端口，逐项判定访问控制是否按设计生效（实现在 `kernel/internal/remote`，本探针只通过命令行与 HTTPS 端口黑盒访问，不 import 它）。

本探针覆盖 Issue #86 的探针 P10 全部 10 项检查（R4a-1：框架、工作流与访问控制类检查 1–6；R4a-2：高危验证、长流与无桌面解锁检查 7–10）：

- 第 1 项：未配对访问全部 401；
- 第 2 项：非回环监听拒绝明文 HTTP、非法 Host 403、`Origin: null` / `Sec-Fetch-Dest: iframe` / 跨站 403；
- 第 3 项：配对链接兑换一次后失效；
- 第 4 项：readonly 可查看与急停，但 `StartPlugin` / `StopPlugin` / `Resume` 被拒（403）；
- 第 5 项：吊销设备后旧 Cookie 失效（`c5.revoke-cookie`），**以及**它已绑定的 Passkey 立即失效（`c5.passkey`）；
- 第 6 项：远程端口调不了开关 / 改地址 / 改角色接口（404 / 403）；
- 第 7 项：高危操作（`Resume`、远程解锁密钥库）不带二次验证被拒；经本机一次性确认码与软件 WebAuthn 认证器（探针自带）两条路径通过；
- 第 8 项：HTTPS 下 `WatchEvents` 持续流式推送与心跳；
- 第 9 项：无桌面 Linux 形态下重启 → 密钥库锁定态启动 → 锁定期间只读与急停可用 → 经远程高危解锁恢复，并实测对比 `systemd-creds` 自动解锁路径（对比结论见[下文](#网页远程高危解锁-vs-systemd-creds-自动解锁-vs-二者并存)）；
- 第 10 项：窄屏布局的静态前提由探针自动核对，**视觉检查与局域网 IP / Tailscale MagicDNS 真机复测是人工步骤**，清单与步骤见[下文](#手机窄屏检查项)。

**不在本探针范围**：架构测试、决策记录与契约文档的回写属 R4b。探针不能代替真机：它没有浏览器引擎，也没有真实的 Passkey 硬件（用软件认证器扮演，只实现被测内核支持的子集）。

探针是手动运行的一次性程序：不进入默认 CI 与发布物，不访问外网（只用回环与本机网卡地址），不使用任何真实凭证；数据目录、用户目录与临时目录都在临时工作目录里（子进程环境被沙箱化，`HOME` / `APPDATA` / `XDG_*` / `TMP*` 全部指向工作目录）。配对令牌、会话 Cookie 与二次验证码是凭证：只在探针内存里使用，**不写进日志、报告或错误信息**。

## 目录结构

```text
main.go           入口：参数校验（非法输入退出码 2）、运行编排、结果表与 Markdown 摘要
phases.go         运行编排：第一阶段拉起 daemon、启用远程管理、依次运行第 1–8、10 项与非回环阶段；第二阶段运行第 9 项
checks_access.go  第 1–4、6 项与第 5 项 Cookie 部分的判定
checks_reauth.go  第 7 项（确认码与 Passkey 两条二次验证路径、令牌绑定与单次）与第 5 项 Passkey 部分
checks_stream.go  第 8 项：WatchEvents 逐帧推送、seq 连续、心跳
checks_unlock.go  第 9 项（重启与锁定态启动、远程高危解锁、与凭据式启动的对比）与第 10 项窄屏的静态前提
authenticator.go  探针自带的软件 WebAuthn 认证器（ES256、none attestation，独立实现 CBOR / COSE / authenticatorData）
host.go           第 9 项用的“可重启宿主”：在同一数据目录上反复拉起 / 停掉真实 daemon
web.go            HTTPS 客户端（自签 CA、显式 Cookie、不跟随重定向）、Connect 流（含长流）与流尾帧解析、明文 HTTP 探测
control.go        “本机一侧”的抽象 control 与基于 CLI（--json）的真实实现
daemon.go         拉起与停止 duohelm daemon（数据目录交给 daemon 自己创建；可追加密钥库参数）
exec.go           外部命令执行（超时、退出码）、沙箱环境
result.go         结果表（PASS / FAIL / INFO / SKIP）与 Markdown 输出
*_test.go         单元测试：fake_test.go / fake_reauth_test.go 是按设计实现的“假内核”与“假宿主”，带缺陷开关（每个判定都有对应缺陷证明它会真实 FAIL）；e2e_test.go 需要 P10_DUOHELM_BIN
```

探针是独立模块 `github.com/xiaoapple0/duohelm/probes/p10-remote-web`：只用标准库，不 import 根模块、不进 `go.work`，`kernel/archtest` 的规则 R4 / R5 机械检查这一点。工作流见 [probe-p10.yml](../../.github/workflows/probe-p10.yml)（仅 `workflow_dispatch`）。

## 运行方法

### 方式一：手动触发工作流

工作流文件合入默认分支后，在 GitHub 的 Actions 页选择 “Probe P10 (manual)” → Run workflow（命令行：`gh workflow run probe-p10.yml`）。它在 `ubuntu-latest` 上依次：

1. `CGO_ENABLED=0 go build ./kernel/cmd/duohelm`；探针自己的 `gofmt` / `go vet` / `go test`（带 `P10_DUOHELM_BIN`，用真实二进制跑一遍）/ `go test -race` / 固定版本 `golangci-lint`；
2. 启动最小容器 `debian:12-slim`，建普通用户 `probe`，把 `duohelm` 与探针驱动拷进去；
3. 在容器里以 `probe` 身份运行 `p10 -strict`（容器的 `eth0` 提供非回环地址，没有它记 FAIL 而不是 SKIP）。整次运行约 2 分钟：第 8 项要等一条 30 秒间隔的心跳，第 9 项要重启 daemon 两次并做 Argon2id 口令校验。

结果表写进 Job Summary 与日志。失败时输出 daemon 日志的最后 60 行。

### 方式二：任意机器上手动运行（Linux / macOS / Windows）

前置条件：Go 1.26.0；本机有一个非回环的 IPv4 地址（没有时非回环阶段 `SKIP`，加 `-strict` 则 `FAIL`）。

```sh
# 在仓库根目录构建被测二进制
go build -trimpath -o /tmp/duohelm ./kernel/cmd/duohelm

# 在 probes/p10-remote-web/ 下运行
cd probes/p10-remote-web
go test ./...                                    # 离线单元测试（假内核 + 缺陷注入）
P10_DUOHELM_BIN=/tmp/duohelm go test ./...       # 另跑真实二进制的完整探针
go build -o /tmp/p10 .
/tmp/p10 -duohelm /tmp/duohelm -strict
```

Windows 上可执行文件带 `.exe`；Windows 没有 `SIGTERM`，结束 daemon 只能强杀，`setup.daemon-stop` 因此记 `INFO`（有序停机没有在该平台验证）。

探针先后拉起两个 daemon：第一阶段（`p10/`）跑第 1–8、10 项；第二阶段（`p10-unlock/`）在**同一个数据目录**上先以凭据式启动、停掉、再以锁定态启动，跑第 9 项。口令由探针随机生成，只存在于探针内存与第二阶段沙箱里的口令文件中，不写进报告。Windows 上新建的口令文件会继承父目录过宽的 ACL，内核按设计拒绝读取，探针先用 `icacls` 收紧到当前用户与 SYSTEM（这是内核的要求，不是探针放宽）。

探针会让 daemon 短暂监听**本机网卡的非回环地址**（自签 HTTPS，访问仍需有效的设备 Cookie 或一次性配对链接），结束前执行 `duohelm remote disable`，随后停掉 daemon；daemon 与全部子进程在探针退出前退出。

### 参数

| 参数 | 默认 | 含义 |
|---|---|---|
| `-duohelm` | 必填 | 被测 `duohelm` 二进制路径 |
| `-work-dir` | 临时目录 | 给定时保留（含 `p10/daemon.log` 与 `p10-unlock/daemon-<序号>-<启动方式>.log`）；默认运行结束后删除 |
| `-summary` | 无 | 把 Markdown 结果追加写到该文件（如 `$GITHUB_STEP_SUMMARY`） |
| `-strict` | 关 | 要求的环境（非回环网卡）缺失记 FAIL 而不是 SKIP |
| `-timeout` | `10m` | 整次运行的总时限 |

退出码：`0` 没有 FAIL（可有 INFO / SKIP）；`1` 至少一项 FAIL；`2` 参数错误（不运行任何检查）。

### 手动补充核对（真机浏览器，不由探针自动完成）

自动检查用 Go 的 HTTPS 客户端模拟浏览器的请求头，不能替代真浏览器。需要补充核对时：`duohelm remote enable --addr 127.0.0.1:<端口>` → `duohelm remote pair --role readonly --name <名字>`，在浏览器打开配对链接并点击确认，然后确认：能看到状态与急停按钮，**看不到**启动 / 停止 / 解除按钮可用；`duohelm remote devices revoke <设备 ID>` 后刷新页面回到配对失效提示页。真机核对结果记入下面的“实测结论”，不要在报告里贴任何链接或 Cookie。

### 手机窄屏检查项

自动检查（`c10.narrow-layout`）只核对 viewport 与窄屏断点存在。**视觉与交互需要在真机上人工核对**（探针没有浏览器引擎）。基线：宽 375 CSS px（iPhone 常见宽度），再用 320 px 复核一次；竖屏、横屏各一遍；浅色与深色各一遍。每台设备记录：型号、系统版本、浏览器与版本、日期、逐项结果。

| # | 检查项 | 通过条件 |
|---|---|---|
| 1 | 整体布局 | 任何页面都没有水平滚动条，无需双指缩放即可阅读 |
| 2 | 顶部导航 | 变为单行紧凑导航，可横向滑动；各页入口与“主题”按钮都点得到 |
| 3 | 底部状态栏与急停 | 任何页面、任何滚动位置都常驻可见，不被地址栏或虚拟键盘遮挡；急停按钮的可点区域不小于约 44×44 CSS px |
| 4 | 急停原因输入 | 点开输入框后键盘弹出，输入框与“急停”按钮仍在可视区内 |
| 5 | 配对页 | 打开配对链接后“确认配对”按钮完整可见；链接失效时的提示可读 |
| 6 | 插件卡片墙 | 单列排布，状态、名称、按钮不溢出、不重叠 |
| 7 | 任务与审计 | 长 ID、哈希、时间戳折行或可局部横向滚动，不撑破整页布局 |
| 8 | 非回环风险横幅 | 以局域网 IP 访问时常驻横幅可见、文字不被截断，不遮挡内容 |
| 9 | 解除急停的二次验证 | 点“解除急停” → 确认对话框 → 二次验证对话框（Passkey / 确认码输入）整体在小屏可见；输入确认码时键盘弹出后“提交”仍可达 |
| 10 | 解锁密钥库（锁定态启动时） | 状态栏出现“解锁密钥库”；口令输入框是密码框，浏览器不弹出“保存密码”；提交期间有进行中提示（Argon2 约需数百毫秒到数秒） |
| 11 | 深色模式 | 对比度足够，状态色（急停 / 正常 / 锁定）不只靠颜色区分 |

### 真机复测步骤（局域网 IP 与 Tailscale MagicDNS 域名）

两条路径的差别是：**Passkey 只在 HTTPS + 域名下可用**，用 IP 访问时界面应提示改用域名或本机确认码（`c7.passkey-origin` 在回环上自动核对了这一点，真机上要再看一遍）。以下步骤**尚未在真机上执行**，执行结果由人工回写到“实测结论”。

**A. 局域网 IP（自签 CA，只有确认码路径）**

1. 无桌面 Linux 主机上：`duohelm daemon --plugins-dir <目录> --secrets-backend file --secrets-deferred-unlock`（锁定态启动）；另开终端 `duohelm remote enable --addr <局域网 IP>:<端口>`，记下命令输出的风险提示；
2. `duohelm remote status --ca > duohelm-ca.pem`，把 CA 证书传到手机并在系统里信任（iOS：安装描述文件后在“证书信任设置”中启用；Android：安装为 CA 证书）；不信任 CA 时浏览器会拦截，这不是缺陷；
3. `duohelm remote pair --role admin --name phone`，手机（同一 Wi-Fi）打开配对链接并确认；
4. 逐项过一遍“手机窄屏检查项”；其中第 8 项（风险横幅）此处必须出现；
5. 点“解除急停”（先在本机或手机上急停一次）→ 二次验证对话框应说明 IP 访问不能用 Passkey、改用确认码 → `duohelm remote confirm-code` 取码填入 → 解除成功；
6. 点“解锁密钥库” → 确认码 → 输入口令 → 解锁成功后状态栏回到已解锁；
7. 设备吊销：`duohelm remote devices revoke <设备 ID>` 后手机刷新应回到配对失效提示页。

**B. Tailscale MagicDNS 域名（受信证书，Passkey 路径）**

1. 在主机与手机上登录同一 tailnet，在 Tailscale 管理页开启 MagicDNS 与 HTTPS 证书；主机上 `tailscale cert <主机名>.<tailnet>.ts.net` 取得证书与私钥；
2. `duohelm remote enable --addr <主机 tailnet IP>:<端口> --tls-cert <证书> --tls-key <私钥> --allowed-host <主机名>.<tailnet>.ts.net`；
3. 手机用 MagicDNS 域名访问配对链接（受信证书，无需导入 CA）；对管理员设备在安全页登记 Passkey（Face ID / 指纹等平台认证器）；
4. 重复 A 的第 4–7 步，但二次验证改走 Passkey；另外再核对：用同一设备以 **IP** 访问时 Passkey 入口应不可用并提示原因；
5. 记录：Passkey 注册与断言是否成功、平台认证器类型、是否出现 sign_count 恒为 0 的同步型行为（iCloud 钥匙串 / Google 密码管理器）——后者内核应放行（`c7.passkey-signcount` 已用软件认证器核对了规则）。

## 通过标准

退出码为 0（没有任何 FAIL），且下表中必需检查全部 `PASS`：

| ID | 检查 | 对应项 |
|---|---|---|
| `setup.default-off` | 全新数据目录下远程服务默认关闭（不监听） | 前置 |
| `setup.enable` | 本机 CLI 在回环端口启用（自签 CA + HTTPS）并立即监听 | 前置 |
| `c1.unpaired-401` | 未配对访问 `/api`（KernelService 与远程专用接口，含流式 `WatchEvents`）全部 401 | 1 |
| `c1.forged-cookie` | 伪造的、空的、名字不符的会话 Cookie 全部 401 | 1 |
| `c1.get-api` | 未配对对 `/api` 发 GET（含大小写、双斜杠变体）被拒 | 1 |
| `c1.static-public` | 静态前端可匿名加载且不签发 Cookie | 1 |
| `c2.host` | 非法 Host（DNS 重绑定）403，回环 Host 放行，被拒响应不带 CORS 头 | 2 |
| `c2.cookie-name` | 有效会话值挂在明文名 `duohelm_session` 下，HTTPS 端口不认（401） | 2 |
| `c2.origin-null` / `c2.fetch-dest` / `c2.cross-site` | `Origin: null`；`Sec-Fetch-Dest` 为 iframe / frame / embed / object；`Sec-Fetch-Site: cross-site`——均带有效 Cookie 与其他合法头，必须 403 | 2 |
| `c2.origin` | 跨站 / 降级为 http / 缺失 Origin 的写请求 403 | 2 |
| `c2.preflight` | `/api` 只收 POST：OPTIONS 预检与 GET / PUT / DELETE 一律 403 且不带 CORS 头 | 2 |
| `c2.no-plain-switch` | CLI 的 `remote enable` 没有“允许明文 HTTP”的参数（帮助里没有，传入被拒且状态不变） | 2 |
| `c2.nonloop-listen` | 非回环监听可启用，带风险提示 | 2 |
| `c2.plaintext` / `c2.plaintext-no-consume` | 非回环监听拒绝明文 HTTP（含明文兑换配对令牌），不留 Cookie；令牌未被消费，HTTPS 兑换成功 | 2 |
| `c2.nonloop-guards` / `c2.nonloop-risk` | 非回环上 HTTPS 可用，非法 Host 与 `Origin: null` 仍 403 且带 HSTS；会话信息带 `listenNonLoopback` 与风险提示 | 2 |
| `c3.preview-no-consume` | 配对链接 GET 任意次、被防线拦下的 POST 都不消费令牌 | 3 |
| `c3.redeem-cookie` | POST 兑换签发 Cookie（`HttpOnly`、`Secure`、`SameSite=Strict`、`Path=/`、无 `Domain`、`__Host-` 前缀） | 3 |
| `c3.reuse-rejected` | 兑换后链接立即作废（重用 404、不再签发 Cookie），原 Cookie 不受影响 | 3 |
| `c4.read` / `c4.halt` | readonly 可查状态、插件、任务、审计、急停状态；可一键急停且内核真实进入急停（经本机控制 API 独立核对） | 4 |
| `c4.denied` | readonly 的 `StartPlugin` / `StopPlugin` / `PausePlugin` / `Resume` / 解锁密钥库全部 403（`permission_denied`），内核状态不变 | 4 |
| `c5.revoke-cookie` | 吊销设备后它的 Cookie 立即 401，其他设备不受影响，设备列表如实反映 | 5（Cookie 部分） |
| `c5.passkey` | 吊销设备后：旧 Cookie 换不出也用不了令牌（含吊销前就绪的断言与吊销前换到的令牌），其他设备拿它的凭据同样被拒，其他设备自己的 Passkey 不受影响 | 5（Passkey 部分） |
| `c6.remote-admin-absent` / `c6.config-unchanged` | 远程端口（即使是 admin）调不了 `RemoteAdminService` 与开关 / 改地址 / 改角色接口（404 / 403），尝试之后配置、设备角色与吊销状态不变（本机核对） | 6 |
| `c7.required` | 高危操作（`Resume` 与解锁密钥库）未带二次验证被拒：缺令牌、假令牌、绑定别的动作的令牌、别的设备的令牌都 403 并带 `Duohelm-Reauth: required`，内核仍处于急停（本机核对） | 7 |
| `c7.confirm-code` | 路径 B：本机确认码（8 位）经 admin 兑换令牌后 `Resume` 通过；令牌与确认码都只能用一次；readonly 兑换被拒（`role_not_allowed`）且**不消耗**确认码 | 7 |
| `c7.passkey-origin` | 以 IP 访问时 Passkey 不可用并给出原因（`ip_host`，提示改用域名或确认码），以域名访问（回环域名 `localhost`）时可用 | 7 |
| `c7.passkey` | 路径 A：软件认证器注册后断言换令牌，`Resume` 通过；篡改签名、重放挑战、RP ID 不符、origin 不符、缺用户验证（UV）的断言全部被拒 | 7 |
| `c7.passkey-signcount` | sign_count 回退的断言被拒；同步型 Passkey（计数恒为 0）放行 | 7 |
| `c8.stream-events` | HTTPS 下 `WatchEvents` 是 TLS 上的 Connect 流；急停 / 解除事件在触发后 5 秒内逐帧到达；`seq` 从 1 起连续 | 8 |
| `c8.heartbeat` | 流打开后 45 秒内（服务端间隔 30 秒）收到 `Heartbeat`；客户端断开后读流协程干净退出 | 8 |
| `c9.credential-boot` | 凭据式启动（`--secrets-passphrase-file`）：无人值守启动即解锁，建立 `secrets.enc`，远程解锁入口不提供 | 9 |
| `c9.reboot-restore` | 重启（同一数据目录）后远程服务自动恢复：同一监听地址、同一自签 CA，已配对设备的 Cookie 仍有效 | 9 |
| `c9.locked` | 锁定态启动：会话信息报告 `supported` + `locked`；readonly 仍可查状态、插件、审计并一键急停；密钥库路径（网关配对预检）因“密钥库不可用”被拒 | 9 |
| `c9.unlock-denied` | readonly 与 ops 解锁 403；admin 不带二次验证令牌 403 并提示需要二次验证；之后仍然锁定 | 9 |
| `c9.unlock-flow` | 确认码令牌 + 错误口令 → 400 `bad_passphrase` 且保持锁定；Passkey 令牌 + 正确口令 → 解锁；令牌单次有效；已解锁时再解锁 409 | 9 |
| `c9.recovered` | 解锁后网关配对预检越过“密钥库不可用”（见下文“口径”）；审计里有 `secrets.lock_state` 与 `remote.security`；急停仍可用 | 9 |
| `c9.no-leak` | 口令（含错误口令）不出现在 daemon 日志与审计里 | 9 |
| `c9.coexist` | 两个开关同时给被拒（非零退出，报错说明互斥）；口令文件不存在时 daemon 拒绝启动，不静默退回锁定态 | 9 |
| `c10.narrow-layout` | 页面声明 `width=device-width` 的 viewport，样式表有 320–768px 的 `max-width` 断点（仅静态前提，视觉检查见人工清单） | 10 |

记录但不判定（`INFO`）：`setup.daemon-stop`（`SIGTERM` 后有序退出；Windows 上为 `INFO`）、`setup.disable`（清理）、`c4.cleanup`、`c9.measure`（凭据式启动 / 锁定态启动 / 远程解锁的耗时）、`c9.systemd-creds`（本机有没有 `systemd-creds`）、`c10.manual`（人工步骤的提示）。没有显式 `SKIP` 的必需检查；第 9 项在前置失败时把其余检查逐个登记为 `SKIP`，不会无声缺席。

判定口径：

- **读不出来不等于通过**：解析失败、请求没能发出、本机核对失败都是 FAIL，不是“空”或“相等”；
- **对照先行**：每个“被拒”的断言都有同一请求在正常头下得到 200 的对照（`c2.control`），避免把“客户端配错了”记成“服务端拒绝了”；
- **流式接口看流尾帧**：Connect 协议里流式 RPC 的错误装在流尾帧里、HTTP 状态是 200，所以 `WatchEvents` 的“被拒”要求 HTTP 401，或 200 且只有一个错误码为 `unauthenticated` 的流尾帧、没有任何数据帧；
- **限流**：同一来源 5 次失败即锁 15 分钟，探针把连续失败控制在 3 次以内，且每组失败之后跟一次成功的二次验证（成功会清零计数），以免锁住自己；
- **口径（`c9.recovered`）**：控制 API 没有读写密钥库条目的入口，探针看不到“写进去再读出来”。它观察的是内核对 `PairGateway` 的第一道检查——密钥库是否可用：锁定时 `duohelm gateway pair` 以“密钥库不可用”拒绝，解锁后同一调用（故意用无效配对码）越过该检查、在参数校验处失败。所以这一项证明的是“锁定闸门打开了”，**不是**实际的密钥读写；读写本身由 `kernel/internal/secrets` 的测试覆盖；
- **口径（令牌）**：授权令牌绑定设备与动作（完整方法路径）且单次有效，探针对每一种绑错、重放都单独核对；令牌与确认码不进报告（单测对全部缺陷变体扫描报告文本，确认没有凭证泄露）；
- **口径（Passkey）**：软件认证器与内核各自独立实现 CBOR / COSE / authenticatorData，字节布局按规范手写，内核解析不过就是真实的互操作问题；但它**不是**真实浏览器与硬件认证器，平台认证器（Touch ID、Windows Hello、手机）的行为不在此覆盖，需要真机复测。

## 网页远程高危解锁 vs systemd-creds 自动解锁 vs 二者并存

无桌面 Linux 重启后，密钥库口令从哪里来？这里把三种做法放在同一个内核上对比。**证据分三类，不混用**：

- **实测**：本探针在真实 `duohelm` 二进制上测得（括号里是检查 ID）；
- **推导**：来自设计文档、内核代码或 systemd 的公开文档，**本探针没有测**；
- **未测**：明确没有覆盖。

“凭据式启动”指 `--secrets-backend file --secrets-passphrase-file <文件>`，它是 `systemd-creds` 路径在运行期的形态（unit 里的 `LoadCredentialEncrypted=` 由 systemd 在启动时解密，把口令放进只有服务用户可读的内存文件，daemon 读它即解锁）。**探针只模拟这个运行期产物**（0600 的口令文件），没有在有 systemd 的环境里实测加密 / 解密与 TPM2 绑定（`c9.systemd-creds` 记录了本机有没有 `systemd-creds`）。

| 维度 | 网页远程高危解锁 | systemd-creds 自动解锁 | 二者并存 |
|---|---|---|---|
| 重启后无人值守 | **不能**：锁定态启动，管理员在场前密钥库不可用，已配对的网关保持 `locked`（实测 `c9.locked`；网关保持 locked 是推导，见 `docs/subsystems/secrets.md`） | **能**：启动即解锁、`secrets.enc` 已建立（实测 `c9.credential-boot`；systemd 解密交付一步未测） | 取决于部署选了哪一种，见下行 |
| 锁定期间能做什么 | 只读查看与一键急停可用，网关配对等依赖密钥库的操作被拒（实测 `c9.locked`，含 readonly 急停） | 不存在锁定期 | 同左，仅在选了锁定态启动时 |
| 解锁要什么 | admin 设备 + 二次验证（确认码或 Passkey）+ 口令；readonly / ops、不带令牌、错误口令、令牌重放都不能解锁，错误口令保持锁定（实测 `c9.unlock-denied` / `c9.unlock-flow`） | 无人为门槛：任何能让 systemd 交付该凭据的主机状态即解锁 | — |
| 口令放在哪 | **不落盘**：锁定态启动不读口令文件；口令（含错误口令）不出现在 daemon 日志与审计里（实测 `c9.no-leak`）；Go 运行时与 HTTP 栈可能留下无法清零的副本（已知限制，不承诺内存无残留） | 运行期在服务可读的凭据文件里（推导：systemd 的 `$CREDENTIALS_DIRECTORY` 内存文件）；静态保存为 `systemd-creds` 加密（推导：主机密钥或 TPM2，**未测**）。内核对口令文件要求只有本人可读（实测：权限过宽的口令文件被拒，Windows 上见 `restrictToOwner`） | — |
| 取得口令需要攻陷什么 | 要同时拿到 admin 设备的会话与二次验证因素，并知道口令（推导） | 读到凭据文件即可：root 或服务用户（推导）；主机被攻陷即暴露口令 | — |
| 解锁耗时 | 解锁请求本身约 0.2 秒（口令校验含 Argon2id 128 MiB）加人为响应时间。**数字来自 2026-12-19 `debian:12-slim` 容器里的一次运行（INFO `c9.measure`，凭据式启动就绪 250 ms、锁定态启动就绪 60 ms、远程解锁 180 ms），单次测量、不是统计结果** | 无额外耗时 | — |
| 失败时的表现 | 没有管理员：保持锁定，Fail-Closed | 凭据没交付：daemon **拒绝启动**（实测 `c9.coexist`：口令文件不存在时非零退出，不退回锁定态） | 见下 |
| 并存 | — | — | **同一进程里不能并存**：`--secrets-deferred-unlock` 与 `--secrets-passphrase-file` 同时给被拒（实测 `c9.coexist`）。并存只能是部署层面的选择——同一主机预备两种启动方式，由运维选其一，或由 unit 的前置步骤判断凭据是否存在再决定参数。产品目前没有这种编排，探针也没有测 |

**建议（探针作者的意见；Maintainer 已确认，门禁 `P10` 放行，决策已回写到 [平台技术选型决策记录](../../docs/decisions/platform-tech-stack.md) 的“远程管理方案”与“密钥存储”两行，契约见 [密钥库](../../docs/subsystems/secrets.md) 的“无桌面 Linux 的解锁方案（P10 定案）”）**：

1. **默认推荐网页远程高危解锁。** 它让口令不落盘，解锁需要“管理员设备 + 二次验证 + 口令”三样，锁定期间仍可只读与急停；代价是每次重启都要有人在场（手机即可）。适合“无桌面 Linux、偶尔重启、有人能用手机”的主机。
2. **必须断电后自动恢复、且接受“主机被攻陷即暴露口令”的主机，用 systemd-creds 自动解锁。** 这是把信任放在主机与 systemd 上的做法，应当在文档里明说这个代价。
3. **不建议在产品里做“凭据存在就自动解锁、否则退回锁定态”的自动回退。** 实测内核在口令文件缺失时选择拒绝启动（Fail-Closed）；自动回退会让“凭据没交付”从显式失败变成静默降级，需要单独的设计与威胁分析。并存应当是运维显式选择的两种部署，而不是运行时的隐式回退。

**这份对比没有覆盖的**：真实 `systemd-creds` 的加密 / 解密、TPM2 绑定与 `LoadCredentialEncrypted=` 的交付；systemd 是否在内核之前就绪；`keyring` 后端；口令轮换；重新锁回（`Lock`）后已建立的网关连接（已知限制，见 `docs/subsystems/secrets.md`）。

## 实测结论

**Linux 容器实测已完成（2026-12-19），真机复测尚未完成。**

- 运行：手动触发工作流 `probe-p10.yml`，[运行 50441525403](https://github.com/xiaoapple0/DuoHelm/actions/runs/50441525403)（`workflow_dispatch`，被测提交 `e93097f`，即合入 R4a-2 之后的 `main`），整个 job 成功；
- 环境：GitHub Actions 托管 runner，宿主内核 `7.0.0-1024-azure`；容器镜像 `debian:12-slim`（`debian@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c`，Debian GNU/Linux 12 bookworm），以普通用户 `probe` 运行探针；`duohelm` 以 `CGO_ENABLED=0` 构建；工作流先在 runner 上跑探针自己的 `gofmt` / `vet` / `test`（带 `P10_DUOHELM_BIN`）/ `test -race` / 固定版本 `golangci-lint`，全部通过；
- 结果：`PASS 47，FAIL 0，INFO 3，SKIP 0`，上文“通过标准”表里的全部必需检查都是 `PASS`（含 `setup.daemon-stop`：Linux 上 `SIGTERM` 后 daemon 有序退出、退出码 0）；`INFO` 三项是 `c10.manual`（人工步骤提示）、`c9.measure` 与 `c9.systemd-creds`；
- `c9.measure`（单次运行，非统计结果）：凭据式启动就绪 250 ms，锁定态启动就绪 60 ms，远程解锁（口令校验含 Argon2id）180 ms；锁定态启动之后还需要一位管理员经远程页面完成二次验证；
- `c9.systemd-creds`：容器里没有 `systemd-creds`，凭据式启动只模拟了它的运行期产物（0400 的口令文件）；没有实测加密 / 解密与 TPM2 绑定；
- 偏差：没有 `FAIL`，也没有因环境缺失而 `SKIP` 的必需检查（`-strict` 要求非回环网卡，容器的 `eth0` 提供了它）；此前在 Windows 11 开发机上的本地试跑（46 项 `PASS`）只是开发期自检，不作为本探针的结论，上文对比表“解锁耗时”一行里的 Windows 数字已被本次 Linux 实测取代。

**Maintainer 确认**：Maintainer 已确认上述实测结论与“网页远程高危解锁 vs `systemd-creds` 自动解锁 vs 二者并存”的推荐（门禁 `P10` 放行，见 Issue #86 的进度看板），决策已回写，见上文“建议”处的链接。

**仍未完成（`Not tried`，需要人工在真机上执行后回写本节）**：① 手机窄屏检查项（上文 11 项清单）；② 局域网 IP 与 Tailscale MagicDNS 域名的真机复测（上文步骤 A / B），含平台认证器（Touch ID、Windows Hello、手机）上的 Passkey 注册与断言、同步型 Passkey 的 `sign_count` 恒为 0 行为；③ 真实 `systemd-creds` 的加密 / 解密、TPM2 绑定与 `LoadCredentialEncrypted=` 交付。
