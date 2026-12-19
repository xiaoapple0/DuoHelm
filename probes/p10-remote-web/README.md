# p10-remote-web

探针 P10（[Issue #86](https://github.com/xiaoapple0/duohelm/issues/86)）：远程网页管理的安全与可用性实测。它拉起**真实的 `duohelm` 二进制**，经本机 CLI 启用远程管理、生成一次性配对链接、吊销设备，再用信任自签 CA 的 **HTTPS 客户端 + Cookie** 像浏览器一样访问远程端口，逐项判定访问控制是否按设计生效（实现在 `kernel/internal/remote`，本探针只通过命令行与 HTTPS 端口黑盒访问，不 import 它）。

本探针目前是 **R4a-1：框架、工作流与访问控制类检查**，覆盖：

- 第 1 项：未配对访问全部 401；
- 第 2 项：非回环监听拒绝明文 HTTP、非法 Host 403、`Origin: null` / `Sec-Fetch-Dest: iframe` / 跨站 403；
- 第 3 项：配对链接兑换一次后失效；
- 第 4 项：readonly 可查看与急停，但 `StartPlugin` / `StopPlugin` / `Resume` 被拒（403）；
- 第 5 项的 **Cookie 部分**：吊销设备后旧 Cookie 失效；
- 第 6 项：远程端口调不了开关 / 改地址 / 改角色接口（404 / 403）。

**不在本探针范围**：第 5 项的 Passkey 部分与第 7–10 项（二次验证、Passkey 软件认证器、长流、无桌面密钥库解锁）属后续子任务 R4a-2，此处以显式 `SKIP`（`c5.passkey`）标出，不会被当成通过；架构测试、决策记录与契约文档的回写属 R4b。

探针是手动运行的一次性程序：不进入默认 CI 与发布物，不访问外网（只用回环与本机网卡地址），不使用任何真实凭证；数据目录、用户目录与临时目录都在临时工作目录里（子进程环境被沙箱化，`HOME` / `APPDATA` / `XDG_*` / `TMP*` 全部指向工作目录）。配对令牌、会话 Cookie 与二次验证码是凭证：只在探针内存里使用，**不写进日志、报告或错误信息**。

## 目录结构

```text
main.go           入口：参数校验（非法输入退出码 2）、运行编排、结果表与 Markdown 摘要
phases.go         运行编排：拉起 daemon、启用远程管理、依次运行检查、非回环阶段（热切换监听到本机网卡 IP）
checks_access.go  第 1–4、6 项与第 5 项 Cookie 部分的判定
web.go            HTTPS 客户端（自签 CA、显式 Cookie、不跟随重定向）、Connect 流尾帧解析、明文 HTTP 探测
control.go        “本机一侧”的抽象 control 与基于 CLI（--json）的真实实现
daemon.go         拉起与停止 duohelm daemon（数据目录交给 daemon 自己创建）
exec.go           外部命令执行（超时、退出码）、沙箱环境
result.go         结果表（PASS / FAIL / INFO / SKIP）与 Markdown 输出
*_test.go         单元测试：fake_test.go 是按设计实现的“假内核”，带缺陷开关；e2e_test.go 需要 P10_DUOHELM_BIN
```

探针是独立模块 `github.com/xiaoapple0/duohelm/probes/p10-remote-web`：只用标准库，不 import 根模块、不进 `go.work`，`kernel/archtest` 的规则 R4 / R5 机械检查这一点。工作流见 [probe-p10.yml](../../.github/workflows/probe-p10.yml)（仅 `workflow_dispatch`）。

## 运行方法

### 方式一：手动触发工作流

工作流文件合入默认分支后，在 GitHub 的 Actions 页选择 “Probe P10 (manual)” → Run workflow（命令行：`gh workflow run probe-p10.yml`）。它在 `ubuntu-latest` 上依次：

1. `CGO_ENABLED=0 go build ./kernel/cmd/duohelm`；探针自己的 `gofmt` / `go vet` / `go test`（带 `P10_DUOHELM_BIN`，用真实二进制跑一遍）/ `go test -race` / 固定版本 `golangci-lint`；
2. 启动最小容器 `debian:12-slim`，建普通用户 `probe`，把 `duohelm` 与探针驱动拷进去；
3. 在容器里以 `probe` 身份运行 `p10 -strict`（容器的 `eth0` 提供非回环地址，没有它记 FAIL 而不是 SKIP）。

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

探针会让 daemon 短暂监听**本机网卡的非回环地址**（自签 HTTPS，访问仍需有效的设备 Cookie 或一次性配对链接），结束前执行 `duohelm remote disable`，随后停掉 daemon；daemon 与全部子进程在探针退出前退出。

### 参数

| 参数 | 默认 | 含义 |
|---|---|---|
| `-duohelm` | 必填 | 被测 `duohelm` 二进制路径 |
| `-work-dir` | 临时目录 | 给定时保留（含 `p10/daemon.log`）；默认运行结束后删除 |
| `-summary` | 无 | 把 Markdown 结果追加写到该文件（如 `$GITHUB_STEP_SUMMARY`） |
| `-strict` | 关 | 要求的环境（非回环网卡）缺失记 FAIL 而不是 SKIP |
| `-timeout` | `10m` | 整次运行的总时限 |

退出码：`0` 没有 FAIL（可有 INFO / SKIP）；`1` 至少一项 FAIL；`2` 参数错误（不运行任何检查）。

### 手动补充核对（真机浏览器，不由探针自动完成）

自动检查用 Go 的 HTTPS 客户端模拟浏览器的请求头，不能替代真浏览器。需要补充核对时：`duohelm remote enable --addr 127.0.0.1:<端口>` → `duohelm remote pair --role readonly --name <名字>`，在浏览器打开配对链接并点击确认，然后确认：能看到状态与急停按钮，**看不到**启动 / 停止 / 解除按钮可用；`duohelm remote devices revoke <设备 ID>` 后刷新页面回到配对失效提示页。真机核对结果记入下面的“实测结论”，不要在报告里贴任何链接或 Cookie。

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
| `c6.remote-admin-absent` / `c6.config-unchanged` | 远程端口（即使是 admin）调不了 `RemoteAdminService` 与开关 / 改地址 / 改角色接口（404 / 403），尝试之后配置、设备角色与吊销状态不变（本机核对） | 6 |

记录但不判定：`setup.daemon-stop`（`SIGTERM` 后有序退出；Windows 上为 `INFO`）、`setup.disable`（清理）、`c4.cleanup`。显式 `SKIP`：`c5.passkey`（属 R4a-2）。

判定口径：

- **读不出来不等于通过**：解析失败、请求没能发出、本机核对失败都是 FAIL，不是“空”或“相等”；
- **对照先行**：每个“被拒”的断言都有同一请求在正常头下得到 200 的对照（`c2.control`），避免把“客户端配错了”记成“服务端拒绝了”；
- **流式接口看流尾帧**：Connect 协议里流式 RPC 的错误装在流尾帧里、HTTP 状态是 200，所以 `WatchEvents` 的“被拒”要求 HTTP 401，或 200 且只有一个错误码为 `unauthenticated` 的流尾帧、没有任何数据帧；
- **限流**：同一来源 5 次失败即锁 15 分钟，探针把连续失败控制在 3 次以内，以免锁住自己。

## 实测结论

**尚未实测。** 本节在手动触发工作流 `probe-p10.yml`（或在真机上运行）之后，由人工回写：运行日期、平台与版本、镜像摘要、结果表与任何偏差。

开发过程中在 Windows 11 上对本分支构建的 `duohelm` 做过一次本地试跑（29 项 `PASS`、0 项 `FAIL`、`setup.daemon-stop` 为 `INFO`、`c5.passkey` 为 `SKIP`），那不是留档的实测：它没有在无桌面 Linux 容器里运行，不能作为本探针的结论。
