# p6-gateway-sim

探针 P6 模拟版（[Issue #85](https://github.com/xiaoapple0/duohelm/issues/85) 的 G4a）：**跨机网关协议层**在三平台上是否按设计工作——真实编译的 `duohelm`（内核 daemon + CLI）、`duohelm-gateway` 与由网关**真实托管**的 `plugins/sim-echo`，经一个进程内 TCP 代理（模拟 50ms 往返延迟、网络彻底断开与恢复）通信时，配对、mTLS 指纹固定、双向心跳、断线 Fail-Closed、失联保护、重连对账与急停同步是否都成立。结论用来决定 [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md) 里“跨机网关协议”一行能否从“暂定，待 P6 验证（模拟版）”转为“已定”；三平台实测全部通过、经 Maintainer 确认后，该行已转为“已定（模拟版已落地）”（见下文“实测结论”）。

探针 PR 自身没有修改该决策行：实测结论经 Maintainer 确认后，由后续 PR（G4b）回写，决策行现已更新。探针是手动运行的一次性程序：不进入默认 CI 与发布物，不访问外网（只有准备 `sim-echo` 的 `.venv` 时 `uv sync` 会联网下载锁定的依赖），不使用任何凭证；子进程的用户目录与临时目录都重定向到探针的工作目录，不读写宿主的真实配置与密钥库。

**GW_HOSTING 选了方案 (a)**：网关通过 `duohelm-gateway serve --plugin-dir plugins/sim-echo` 真实托管 Python 的 `sim-echo` 子进程（不是网关进程内的模拟回声后端）。探针在拉起网关时核对托管插件的 `plugin_id` 必须是 `cn.duohelm.sim.echo` 且 `ACTIVE`，进程内后端（`cn.duohelm.sim.echo.inproc`）不能顶替。

## 参与的进程与连接拓扑

```text
真实 duohelm daemon ──mTLS──▶ 代理 A（50ms）──▶ gwA（duohelm-gateway + sim-echo）     场景 1、4、5、6 的真实内核链路
探针“假内核”        ──mTLS──▶ 代理 B（50ms）──▶ gwB（duohelm-gateway + sim-echo）     场景 1、2、3、4、5 的转发链路
探针“假内核”        ──mTLS──────────────────▶ gwC（duohelm-gateway + sim-echo）     场景 6 的本地开关、限额与急停
```

为什么需要“假内核”：`duohelm daemon` 不提供经网关调用 `Echo` 的入口（网关托管的插件按设计不进入内核插件列表，只经 `gatewayclient` 与本探针调用），而一个网关同时只配对一个内核。所以“真实内核一侧”的行为（配对、online / offline、重连、急停下发）用**真实 `duohelm` 二进制**经它的 CLI（`gateway list`、`halt`、`resume`）观察，“经网关调用 Echo、积压请求、本地限额”由探针自己扮演内核完成：它与真实内核用同一份根模块 `internal/gwcrypto` 与 `gen/go` 协议代码配对、固定服务端指纹、发心跳、同步安全状态。代理 A、B 的单向延迟各为一半，所以每次往返恰好多出 `-latency`（默认 50ms）。

## 目录结构

```text
main.go            入口：参数校验（非法输入退出码 2）、七个场景编排、结果表与 Markdown 摘要
probe.go           探针状态：拉起真实 daemon 与三个网关、进程记录、会话与代理的收尾
harness.go         网关 / daemon 的命令行封装、status --json 与 gateway list --json 的解析、等待与构建
scenarios12.go     场景 1（配对）与场景 2（篡改证书 / 错误指纹）
scenarios345.go    场景 3（Echo 与时延）、场景 4（断网）、场景 5（恢复）
scenarios67.go     场景 6（本地开关 / 限额 / 急停）与场景 7（无残留进程）
kernel.go          探针“假内核”：配对、固定指纹的 mTLS、心跳流、SyncSafetyState、Echo
impostor.go        冒名服务端（出示另一张证书）的握手拒绝判定
proxy.go           进程内 TCP 代理：延迟、Cut（彻底断网）、Restore
procs*.go          子进程、隔离环境、进程快照（POSIX 用 ps，Windows 用 PowerShell CIM）与残留判定
result.go          结果表与总判定（场景没有任何 PASS 判定也算失败）
perm_*.go          口令文件目录的私有权限（POSIX 0700，Windows 受保护 DACL）
*_test.go          离线单元测试；main_test.go 的 TestEndToEnd 需要 P6_E2E=1
```

探针是独立模块 `github.com/xiaoapple0/duohelm/probes/p6-gateway-sim`：用 `replace github.com/xiaoapple0/duohelm => ../..` 复用根模块的 `gen/go`、`internal/gwcrypto` 与 `internal/winacl`（Go 的 `internal` 规则按导入路径判定，探针的模块路径在根模块路径之下，允许导入），不进 `go.work`，不被任何生产包依赖；`kernel/archtest` 的规则 R4 / R5 机械检查这一点。工作流见 [probe-p6.yml](../../.github/workflows/probe-p6.yml)（仅 `workflow_dispatch`）。

## 运行方法

前置条件：Go 1.26.0；`uv`（版本见根 `Taskfile.yml` 的 `UV_VERSION`）；在仓库根目录先按锁文件准备 `sim-echo` 的 `.venv`（缺失时探针退出码 2 并给出这条命令，**不会**悄悄退回进程内模拟后端）：

```sh
uv sync --frozen --directory plugins/sim-echo      # 即 task py:sync-plugins
```

### 方式一：手动触发工作流（推荐，三平台）

工作流文件合入默认分支后，在 GitHub 的 Actions 页选择 “Probe P6 (manual)” → Run workflow（命令行：`gh workflow run probe-p6.yml`）。它在 `ubuntu-latest`、`windows-latest`、`macos-latest` 上各跑一遍：按 `Taskfile.yml` 固定的版本安装 `uv` 并 `uv sync --frozen`；以 `CGO_ENABLED=0` 构建 `duohelm` 与 `duohelm-gateway`；探针自己的 `gofmt` / `go vet` / `go test`（Linux、macOS 另跑 `-race`）与固定版本 `golangci-lint`；最后运行探针，结果表写进 Job Summary 与日志。失败时把各进程日志的末尾打到日志里。

### 方式二：本机手动运行

```sh
# 在 probes/p6-gateway-sim/ 下（默认从当前目录向上找根模块，并在工作目录里构建两个二进制）
cd probes/p6-gateway-sim
go test ./...                       # 离线单元测试
P6_E2E=1 go test -run EndToEnd -v ./...   # 一键跑完整七个场景（含构建不到 1 分钟）
go run .                            # 同上，直接输出结果表；退出码 0 通过、1 有 FAIL、2 参数或前置条件不满足

# 使用已编译的二进制、保留工作目录（日志与各进程数据目录）、改延迟：
CGO_ENABLED=0 go build -o /tmp/duohelm ../../kernel/cmd/duohelm
CGO_ENABLED=0 go build -o /tmp/duohelm-gateway ../../gateway/cmd/duohelm-gateway
go run . -duohelm /tmp/duohelm -gateway /tmp/duohelm-gateway -latency 50ms -keep -work-dir /tmp/p6-work -summary /tmp/p6-summary.md
```

参数：`-repo`（仓库根，默认自动查找）、`-duohelm` / `-gateway`（已编译二进制，省略则构建）、`-plugin-dir`（默认 `<repo>/plugins/sim-echo`）、`-work-dir`（须不存在或为空；默认在 `/tmp`（Windows 为系统临时目录）下新建，POSIX 不用过长的 `$TMPDIR`，避免 Unix 套接字路径超限）、`-keep`、`-latency`（0 到 2s，代理模拟的额外往返时延，默认 50ms）、`-summary`。

## 通过标准

整体通过 ⇔ 退出码 0 ⇔ **七个场景每个都至少有一条 PASS 判定，并且没有任何 FAIL**。场景没有任何判定（被前面的场景中断、从未执行、什么都没测到）一律判 FAIL，只有 INFO 不算通过。逐项判定如下（括号里是判定编号）：

1. **一次性配对，重用被拒**：真实 `duohelm` 经 50ms 代理用配对码配对成功，网关标识与网关自己报告的一致（1.1）；配对后内核 `online`、网关已配对且已解除失联保护（1.2）；同一配对码再配对退出码为 1、错误里不含配对码、网关配对不变（1.3）；假内核配对 gwB 成功（1.4）；网关本机 `unpair` 后重用已消耗的配对码仍被拒（握手阶段拒绝或 `PermissionDenied`），网关保持未配对（1.5）——先 `unpair` 是为了区分“配对码已消耗”与“网关已配对”两种拒绝原因。
2. **篡改被 mTLS 拒绝**：真实 `duohelm` 给出被篡改的服务端指纹，配对在联网前就被拒且配对码未被消耗（2.1）；假内核固定了错误的服务端指纹，握手被客户端拒绝（2.2）；未配对的陌生客户端证书，`GetGatewayStatus` 与 `Echo` 都被拒（2.3）；篡改已配对客户端证书（同私钥、DER 末字节翻转、指纹改变）被网关拒（2.4）；冒名服务端（出示另一张证书）被按固定指纹拒绝，且服务端观察到握手被客户端中止（2.5）；攻击之后合法客户端仍可正常调用，网关配对不变（2.6）。
3. **经网关调用 sim-echo 与时延**：经代理建立心跳并同步后失联保护解除（3.1）；一元 `Echo` ×8 经代理与直连各自全部成功，回显一致且 `pid` 有效（3.2）；记录经代理与直连的往返时延中位数（3.3，INFO）；**代理中位数比直连基线至少多 `-latency` 的 80% 且小于 5s**，证明模拟延迟确实作用在路径上（3.4）；双向流 `EchoStream` ×5 条往返成功并以 EOF 正常关闭（3.5），且每条消息的往返中位数不低于 `-latency` 的 80%（3.6）。
4. **断网 Fail-Closed**（代理 `Cut`：关闭全部连接并拒绝新连接，不杀任何进程）：断网后 **15s 内**，真实内核 `gateway list` 报 `offline`（4.1）、gwA 进入失联保护 `isolated=true`（4.2）、假内核的心跳流断开并停止派发（4.3）、gwB 进入失联保护（4.4）；失联保护期间假内核绕过代理直连 gwB 发 5 个新 `Echo`，**全部被拒（`Unavailable`）**（4.5），且网关侧计数 `rejections.isolated` 随之增加（4.6）；**积压请求**：断网期间在原连接上带 `WaitForReady` 排队的 6 个 `Echo` 没有一个送达或返回（4.7），恢复网络、连接重建的瞬间它们一起到达仍在失联保护中的 gwB（此时假内核还没有重建心跳与对账），全部被网关以 `Unavailable` 拒收，`rejections.isolated` 增加至少 6（4.8，在场景 5 恢复网络之后收集）。
5. **恢复网络**：断网期间在真实内核上 `duohelm halt` 成功（5.1）；恢复后真实内核**自动**重连并对账，gwA 失联保护解除，且断网期间下达的急停已同步到网关（`halted=true`）（5.2）；`duohelm resume --yes` 后 gwA 解除急停（5.3）；假内核重建心跳但尚未同步时网关仍拒绝转发（5.4），`SyncSafetyState` 对账后转发恢复（5.5）。
6. **本地开关、限额与急停**：`duohelm-gateway disable-execution` 后转发被拒（`FailedPrecondition`）、status 显示开启并计数（6.1），`enable-execution` 后恢复（6.2）；内核急停同步到网关后转发被拒（6.3），解除后恢复（6.4）；真实 `duohelm halt` 同步到 gwA，网关进入急停态且连接保持在线（6.5），`resume` 后解除（6.6）；`guard --max-per-minute <已放行次数 + 3>` 后额度内 3 次放行、之后的调用被拒（`PermissionDenied`）并计数（6.7）。
7. **无残留进程**：停机前确实观察到了 `duohelm`、三个 `duohelm-gateway` 与它们托管的 `sim-echo`（至少 3 个命令行含 `duohelm_sim_echo` 的进程、至少 7 个被记录的进程、`sim-echo` 上报过 `pid`），防止“什么都没测到”（7.1）；POSIX 上 `SIGTERM` 后四个进程都在 15s 内有序退出、不需要强杀（7.2；Windows 没有可发给控制台进程的优雅信号，探针直接强杀并记为 INFO，插件进程树由网关的 Job 对象回收）；等待至多 30s 后，进程快照里（`pid` 与命令行都相同才算同一个进程，避免 `pid` 复用误报）已没有任何被记录的进程（7.3）。

### 探针自身的校验（Red-before-Green）

探针的判定逻辑自己有离线单元测试（代理的延迟 / `Cut` / `Restore`、结果与总判定的 fail-closed、进程快照解析与残留判定、`status --json` 的 `uint64` 字符串解析、真实 sim-echo 就绪判定等）。把被测环节故意破坏后，探针必须真实报 FAIL（提交 body 记录了这几次手破复现）：代理不加延迟 → 3.4、3.6 FAIL；`Cut` 变成空操作 → 4.1–4.8 全部 FAIL；停机时漏停一个网关 → 7.3 FAIL。

### 局限（探针不覆盖什么）

- 断网用“关闭连接”模拟，两端几乎立刻察觉；没有模拟“静默丢包 / 黑洞”（不发 RST 也不转发，靠 15s 心跳超时发现）。心跳超时的状态机由 `gateway/internal/server` 与 `kernel/internal/gatewayclient` 的单元测试（可注入时钟）覆盖。
- 真实内核一侧的“拒发新请求”不能直接观察（`ErrGatewayOffline` 只存在于进程内），探针以 `gateway list` 报 `offline` 作为证据。
- 所有连接都经 `127.0.0.1`：回环测试通过**不能**证明跨机可用，非回环目标由 `internal/egress` 的单测（注入底层拨号）覆盖。
- 不覆盖真实 QMT 等业务插件装入网关（属后续业务阶段）。

## 实测结论

**三平台实测全部通过，Maintainer 已确认（门禁 `P6` 已放行）。** 2026-12-18，手动触发 [probe-p6.yml](../../.github/workflows/probe-p6.yml)（[工作流运行 50194361254](https://github.com/xiaoapple0/DuoHelm/actions/runs/50194361254)，提交 `7c1251f`，`-latency 50ms`，Go 1.26.0，uv 0.13.9，`CGO_ENABLED=0`，网关真实托管 `sim-echo`，即方案 (a)）：`ubuntu-latest`（linux/amd64）、`macos-latest`（darwin/arm64）与 `windows-latest`（windows/amd64）三个任务全部成功，七个场景各自总判定均为 PASS、没有任何 FAIL；探针自身的 `gofmt` / `go vet` / `go test` 与固定版本 `golangci-lint` 在三个任务里同样通过。

各平台的实测数值（摘自工作流日志里的结果表，单位 ms 的数值是单次运行的读数，不是统计量）：

| 项 | linux/amd64 | darwin/arm64 | windows/amd64 |
| --- | --- | --- | --- |
| 判定（场景 1–7） | 全部 PASS | 全部 PASS | 全部 PASS（7.2 为 INFO，见下） |
| 配对后内核 `online` 且网关解除失联保护（1.2，经 50ms 代理） | 434ms | 492ms | 291ms |
| 一元 `Echo` 往返中位数：经 50ms 代理 / 直连基线（3.3） | 52ms / 1ms | 53ms / 1ms | 52ms / 1ms |
| 双向流每条消息往返中位数 / 最大（3.6） | 51ms / 52ms | 53ms / 79ms | 52ms / 52ms |
| 断网后真实内核报 `offline`（4.1）/ 网关进入失联保护（4.2） | 7ms / 6ms | 20ms / 12ms | 29ms / 29ms |
| 断网期间 5 个新请求与 6 个积压请求被网关拒收（4.5、4.8；`rejections.isolated` 0 → 5 → 11） | 全部 `Unavailable` | 全部 `Unavailable` | 全部 `Unavailable` |
| 恢复网络后真实内核自动重连、对账并收到断网期间的急停（5.2） | 1913ms | 1906ms | 1762ms |
| `SIGTERM` 后 `duohelm` 与三个 `duohelm-gateway` 有序退出（7.2） | PASS | PASS | INFO：Windows 没有可发给控制台进程的优雅信号，探针直接强杀 |
| 停机后残留进程检查（7.3） | 9ms 内无残留 | 23ms 内无残留 | 491ms 内无残留（`sim-echo` 的 Python 启动器与真实解释器两层都已消失） |

结论：

- 配对、一次性配对码重用被拒、篡改的客户端 / 服务端证书与错误指纹被 mTLS 拒绝（配对码在被拒时不被消耗）、经网关调用真实 `sim-echo`（一元与双向流）在三平台上都按设计工作，模拟的 50ms 延迟确实作用在路径上（代理比直连多约 51 到 53ms）。
- 断网（代理关闭全部连接但不杀进程）后，内核侧 Fail-Closed 与网关侧失联保护都在毫秒级触发，远小于 15s 上限；失联保护期间的新请求与网络恢复瞬间到达的积压请求全部被网关拒收；恢复网络后内核自动 mTLS 重连、完成状态同步，断网期间下达的急停随之下发到网关，对账完成前网关仍拒绝转发。
- 本地 `disable-execution`、兜底频次限额与内核 `duohelm halt` 同步都能阻断网关转发；结束时三平台都没有残留的 `duohelm`、`duohelm-gateway` 与 `sim-echo` 进程（POSIX 上 `SIGTERM` 有序停机无需强杀）。
- 不覆盖的内容见上文“局限”：断网用关闭连接模拟（没有静默丢包 / 黑洞）、所有连接都经 `127.0.0.1`（非回环出站由 `internal/egress` 的单测覆盖）、真实 QMT 等业务插件装入网关属后续业务阶段。

开发机预跑记录（早于三平台实测，仅作留档）：2026-12-18，Windows 11 专业版（10.0.26300），Go 1.26.7，uv 0.13.9，`-latency 50ms`：七个场景共 38 项 PASS、0 项 FAIL，探针运行约 23 秒（二进制已编译时）。
