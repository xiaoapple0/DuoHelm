# p7-desktop-shell

探针 P7（[Issue #61](https://github.com/xiaoapple0/duohelm/issues/61)）：桌面外壳按“**Wails v3（Go）+ 系统 WebView + 原生 HTML / CSS / JS 零构建前端**”实现，能否撑起一个常驻托盘、与内核进程解耦的交易工具外壳。Issue 把探针拆成三个 PR，**本目录有 P7a、P7b 与 P7c**：

| 子任务 | 内容 | 状态 |
|---|---|---|
| **P7a** | 探针骨架、模拟内核 `mock-daemon`（状态文件 + 一元 `GetStatus`）、外壳最小窗口与托盘、**验证项 7.1 进程关系**、手动工作流 [`probe-p7.yml`](../../.github/workflows/probe-p7.yml) | 已合入（#64） |
| **P7b** | `mock-daemon` 的服务端流 `WatchEvents` 与断线调试接口；外壳的同源 `/api` 代理（注入 Token、剥 `Origin`、逐帧 flush、内核崩溃后自动拉起并热切换目标）；Windows 的回环服务备选方案；零构建的 Connect 客户端；**验证项 7.2 同源代理与长流**；工作流里的缩短版长流回归 | 已合入（#65） |
| **P7c** | 验证项 **7.3 打包形态**（方案乙实产：Windows NSIS、macOS DMG、Linux deb 与 AppImage，三个发行版容器里安装运行）、**7.4 资源占用**（阈值与口径实测前写定；三平台正式内存口径含 macOS Physical Footprint；冷启动；关窗销毁 WebView 与只隐藏的对照）、推荐结论 | 本 PR |

本探针**不修改** [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md)：结论须经 Maintainer 确认后再回写“客户端形态：桌面外壳”行。探针是手动运行的一次性程序：不进入默认 CI 与发布物，不访问外网（模拟内核只监听 `127.0.0.1`），不使用任何真实凭证，不读写真实用户数据目录（外壳与内核都只接受显式传入的 `--state-dir`，WebView2 的用户数据目录也放在其中）。

## 目录结构

```text
cmd/mock-daemon/        模拟内核入口（纯 Go，无 CGO）
cmd/shell/              Wails v3 外壳：窗口、托盘、关窗驻留托盘、单实例、拉起 mock-daemon
cmd/check71/            验证项 7.1 的自动化检查程序（用真实构建出的外壳与内核逐条验证，输出结果表）
cmd/check72/            验证项 7.2 的自动化检查程序（长流 + 定时注入断流 / 崩溃 + 内存采样，逐条判定并输出结果表）
cmd/check74/            验证项 7.4 的实测程序（冷启动、空闲内存、关窗驻留托盘内存、安装包大小，与实测前写定的阈值逐项比较）
packaging/              验证项 7.3 的打包与安装验证脚本（windows/ NSIS、macos/ DMG、linux/ deb + AppImage + 容器矩阵、common.sh、icon.png.b64）
internal/apistate/      api.json 的原子读写与严格校验
internal/connectwire/   Connect 流式分帧（1 字节标志 + 4 字节大端长度 + JSON）的编码与严格解码，Go 侧共用
internal/mockdaemon/    模拟内核：回环随机端口、Token、epoch、GetStatus、WatchEvents 服务端流（环形缓冲 + afterSeq 续推）、
                        断流调试接口、--crash-after、Host / Origin / Authorization 校验
internal/memsample/     外壳进程树的内存采样（Windows 私有工作集 / Linux PSS / macOS Physical Footprint），按进程拆分
internal/shellcore/     外壳里与 GUI 无关的部分：探测 / 拉起内核（含各平台脱离手段）、同源 /api 反向代理、回环服务备选方案、
                        页面观察结果上报、事件日志；可用普通 go test 测试
internal/winjob/        仅 Windows：自建带 / 不带 BREAKAWAY_OK 的对照 Job Object
web/                    零构建前端：index.html + 原生 ES 模块（connect.js 分帧与重连、watch.js 事件统计、app.js 页面、check.* 跨源探测），
                        经 //go:embed 打进外壳；node:test 离线测试（web/*.test.mjs）
```

## 版本选择

- **Wails v3 固定为 `v3.1.0`**（`go.mod` 里 `github.com/wailsapp/wails/v3 v3.1.0`）。Issue 要求“选当时最新的 v3 预发布版本”，实际核对 Go 模块代理（2026-12-11）：v3 已发布**正式版** `v3.1.0`（2026-11-01），比全部 `v3.0.0-beta.*`（最新 beta.34）都新；更新的只有每日构建 `v3.2.0-nightly.20261205`。本探针取**最新的带标签正式版**，不取 nightly（nightly 是 main 上的自动快照，不稳定、也没有在其他项目里验证过）。这与 Issue 字面的“预发布”不同，**请 Maintainer 在评审时确认**；若要改用 nightly，只需改 `go.mod` 的版本号并重跑工作流（已验证 `go get` 这两个版本都不会抬高 `go 1.26.0`）。
- `go` 版本与根 `go.mod` 一致（`go 1.26.0`），CI 里 `setup-go` 只装 1.26.0（`GOTOOLCHAIN=local`），三平台已用它构建通过。Wails v3.1.0 自己的 `go.mod` 带 `toolchain go1.26.10`，但依赖模块的 `toolchain` 行不起作用，不影响。
- 探针是独立模块 `github.com/xiaoapple0/duohelm/probes/p7-desktop-shell`：不 import 根模块、不进 `go.work`，`kernel/archtest` 的规则 R4 / R5 机械检查这一点。

## 运行方法

前置条件：Go（版本见 [go.mod](go.mod)）；所有命令都在本目录下运行。外壳需要系统 WebView：Windows 需要 WebView2 运行时（Windows 11 自带）；macOS 用系统 WKWebView；Linux 见下一节。

### Linux 构建依赖（实测清单）

Wails v3.1.0 在 Linux 上**默认是 GTK4 + WebKitGTK 6.0**；`-tags gtk3` 才选 GTK3 + WebKit2GTK 4.1（模块里的 release_notes.md 写“GTK3 栈保留到 v3.1”，v3.1.0 里仍可用）。本探针按 Issue 约定用 GTK3，**Linux 上所有 `go` 命令都要带 `-tags gtk3`**（工作流用 `GOFLAGS=-tags=gtk3`）：

```sh
sudo apt-get install -y pkg-config libwebkit2gtk-4.1-dev libgtk-3-dev libayatana-appindicator3-dev xvfb dbus dbus-x11
export GOFLAGS=-tags=gtk3
```

CI 实测环境（`ubuntu-latest` = Ubuntu 26.04.1）里装到的是 WebKit2GTK 2.52.6、GTK 3.24.52。Ubuntu 22.04 / Debian 12 的安装与运行由 P7c 的 7.3 在容器里验证（见“验证项 7.3 结果”）。Wails v3.1.0 另有实验性的 **purego 后端**（`-tags purego`，`CGO_ENABLED=0` 也能构建 Linux 外壳，运行时 `dlopen` GTK / WebKit），这会改变“外壳必须 CGO”的前提，P7a、P7b、P7c 都没有评估（P7c 的打包与运行验证用的是 `-tags gtk3` 的 CGO 构建）。

### 构建与手动运行

```sh
CGO_ENABLED=0 go build -o mock-daemon ./cmd/mock-daemon        # 纯 Go（Windows 加 .exe，下同）
go build -o shell ./cmd/shell                                   # Windows 上同样可 CGO_ENABLED=0；macOS / Linux 需要 CGO

mkdir state                                                     # 状态目录必须显式指定，探针不使用默认路径
./mock-daemon --state-dir state --max-lifetime 10m              # 单独运行模拟内核（--max-lifetime 到期自退，防残留）
./shell --state-dir state --daemon-bin ./mock-daemon            # 运行外壳：没有内核时由它拉起
```

外壳参数：`--state-dir`、`--daemon-bin`（默认取外壳同目录下的 `mock-daemon`）；`--close-mode destroy|hide`（关窗驻留托盘的做法：`destroy` 销毁窗口与 WebView、点托盘时重建，默认；`hide` 只隐藏窗口）；`--close-window-after <时长>`（到时走与点击关闭按钮相同的路径关窗；7.4 内存测量用）；`--instance-id`（单实例标识，默认 `com.duohelm.probe.p7shell`；自动化检查用独立值，避免与真实运行的外壳冲突）；`--quit-after <时长>`（到时自行正常退出，自动化检查用）；`--proxy-mode auto|wails|loopback`（页面与 `/api` 的承载方式：`auto` 在 Windows 上用 `loopback`、其余平台用 `wails`，原因见“验证项 7.2”）；`--page-report <时长>`（页面每隔多久把观察结果上报给外壳并写入事件日志，0 为不上报，自动化检查用）；`--daemon-arg=<参数>`（可重复，追加给每次拉起的 `mock-daemon`，如 `--daemon-arg=--interval=1s`）。`mock-daemon` 参数：`--state-dir`（必填）、`--max-lifetime`、`--interval`（`WatchEvents` 每隔多久推一条，默认 1s，不得小于 10ms）、`--ring-size`（环形缓冲保留条数，默认 65536）、`--crash-after`（到时 `os.Exit(1)`，不清理状态文件，模拟内核崩溃）。外壳在 `--state-dir` 下写 `shell-events.jsonl`（JSON Lines 事件日志：拉起方式、复用、残留状态文件、第二实例转交等）与 `mock-daemon.log`。

### 自动化检查（验证项 7.1）

```sh
go build -o check71 ./cmd/check71
./check71 --shell-bin ./shell --daemon-bin ./mock-daemon --work-dir "$(mktemp -d)" --summary result.md
# Linux 需要 D-Bus 会话（单实例走 D-Bus）与 X 显示，整个检查放进同一次会话里：
dbus-run-session -- xvfb-run -a ./check71 --shell-bin ./shell --daemon-bin ./mock-daemon --work-dir "$(mktemp -d)"
```

检查程序在 `--work-dir` 下给每个场景建独立的 state-dir 与单实例标识，结束时回收自己拉起的全部外壳与内核并核对外壳与内核进程无残留（WebView 辅助进程不在判定范围，见“没有覆盖的内容”），**有任何 `FAIL` 退出码即非 0**。它会真的弹出窗口与托盘图标，几秒后关闭。

### 自动化检查（验证项 7.2）

```sh
go build -o check72 ./cmd/check72
./check72 --shell-bin ./shell --daemon-bin ./mock-daemon --work-dir "$(mktemp -d)" --summary result.md \
  --duration 20m --interval 1s --drop-every 2m --crash-after 7m --sample-every 1m
# Linux 同样放进 dbus-run-session + xvfb-run；--proxy-mode wails|loopback 指定承载方式（默认 auto）；
# --record-only 把 FAIL 降为 INFO（只用来记录 Windows 上 Wails 缓冲流式响应这类已知发现）。
```

检查程序拉起真实外壳（窗口里加载页面，页面里的 Connect 客户端经同源 `/api/` 订阅 `WatchEvents`），每 `--drop-every` 向模拟内核的调试接口 `POST /debug/drop-streams` 注入一次“同实例断流”，模拟内核每个实例存活 `--crash-after` 后 `os.Exit(1)` 崩溃（外壳每次拉起内核都带这个参数），每 `--sample-every` 采一次外壳进程树的内存。页面每 5 秒把统计与“JS 能读到的全部内容”上报给外壳（写入 `shell-events.jsonl`），检查程序读这些上报与事件日志来判定。检查程序本身**从不读取页面状态以外的内部状态**（不调用模拟内核的统计接口来替页面“作证”）。

长流的整日验证（Issue 要求 ≥ 5.5 小时）：触发工作流时把 `stream_duration` 设为 `330m`（单个 job 的上限是 360 分钟）；在自己的机器上跑则直接给 `--duration 330m --sample-every 5m`。

### 打包与安装验证（验证项 7.3，方案乙）

脚本在 [packaging/](packaging/)，由工作流的 7.3 步骤调用，也可以在对应平台上手动运行（都用 bash，Windows 用 Git Bash）：

| 平台 | 产物 | 构建 | 安装 / 运行 / 卸载验证 |
|---|---|---|---|
| Windows | NSIS 安装包 `DuoHelmProbeP7-Setup.exe` | `makensis -DSHELL=… -DDAEMON=… -DOUTFILE=… packaging/windows/installer.nsi`（NSIS 3.x；Git Bash 里要设 `MSYS2_ARG_CONV_EXCL='*'`，否则 Windows 路径被改写） | `packaging/windows/verify-nsis.sh <安装包> <安装目录>`：静默安装（`/S /D=`）→ 校验文件与“应用和功能”卸载项 → 运行安装后的外壳 → 静默卸载 → 校验清理 |
| macOS | DMG `DuoHelmProbeP7.dmg`（内含 `.app` 与 Applications 链接） | `packaging/macos/build-dmg.sh <shell> <mock-daemon> <输出.dmg>` | `packaging/macos/verify-dmg.sh <dmg> <安装目录>`：挂载 → 拷出 `.app` → 卸载镜像 → 运行 → 记录 `codesign` / `spctl` → 删除 |
| Linux | deb 与 AppImage | `packaging/linux/docker-matrix.sh`：在 `ubuntu:22.04` 容器里构建外壳并打包（glibc 取三个目标里最老的），产物原样拿到 22.04 / 24.04 / Debian 12 容器里验证 | `packaging/linux/in-container.sh`（由上面的脚本在每个容器里运行）：`apt-get install` deb（依赖由 apt 解析）→ `dbus-run-session` + `xvfb-run` 下运行并核对 X 窗口树里有主窗口 → `apt-get remove` → 运行 AppImage（容器无 FUSE，用 `APPIMAGE_EXTRACT_AND_RUN=1`） |

“运行验证”（`packaging/common.sh` 的 `verify_launch`）对每种安装后的外壳断言三件事：① 首屏就绪——页面在真实 WebView 里加载，首次 `GetStatus` 的结果显示在页面上后向外壳上报 `first-screen` 事件（与 7.4 冷启动的终点是同一个信号）；② Linux 上 `xwininfo -root -tree`（在 `LC_ALL=C.UTF-8` 下，匹配标题里的 ASCII 部分 `P7`）里有主窗口；③ 强杀外壳后外壳拉起的内核仍存活。外壳的 `--daemon-bin` 默认取外壳同目录下的 `mock-daemon`（安装包里两者同目录）。容器里 WebKitGTK 的沙箱需要用户命名空间，容器默认不给，所以验证时设 `WEBKIT_DISABLE_SANDBOX_THIS_IS_DANGEROUS=1`（以及无 GPU 的 `WEBKIT_DISABLE_COMPOSITING_MODE=1`、`WEBKIT_DISABLE_DMABUF_RENDERER=1`），**这只是验证环境的设置，正式安装不能这样做**。

### 自动化检查（验证项 7.4）

```sh
go build -o check74 ./cmd/check74
./check74 --shell-bin ./shell --daemon-bin ./mock-daemon --work-dir "$(mktemp -d)" --summary result.md \
  --package DuoHelmProbeP7-Setup.exe   # --package 可重复；Linux 同样放进 dbus-run-session + xvfb-run
```

依次测：冷启动（内核已运行 / 需外壳拉起内核各 1 次首次启动 + `--runs` 次，默认 5）、窗口打开的空闲内存、关窗销毁 WebView 后的内存、关窗只隐藏窗口后的内存，再与下一节写定的阈值逐项比较。外壳的 `--close-mode destroy|hide` 决定关窗做法（默认 `destroy`），`--close-window-after <时长>` 到时走与点击关闭按钮相同的路径关窗（`window.Close()` → `WindowClosing` 钩子）。**超过阈值（`OVER`）只记录、不使退出码非 0**——这是要写进结论的发现，不是工具故障；没有测成（`ERROR`）一律使退出码非 0，`--enforce` 才让 `OVER` 也非 0。

### 测试与静态检查

```sh
go test -count=1 ./...                    # 单元测试：纯离线；测试二进制自我重入扮演内核与假外壳，不启动 go 子进程
gofmt -l .
go vet ./...
node --test "web/*.test.mjs"           # 前端 Connect 客户端的离线测试（必须写 glob：Node 22 把目录参数当模块路径，只有更新的 Node 才会递归查找）
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run --config ../../.golangci.yml ./...   # 版本同 Taskfile.yml 的 GOLANGCI_LINT_VERSION
```

外壳依赖 CGO 与平台库，所以 `go vet` 与 `golangci-lint` 要在三个平台上分别运行——工作流里就是这样做的。本机只有一个平台时，对不含 Wails 的包可以交叉检查（先用 `GOBIN=… go install …golangci-lint@v2.15.0` 装出二进制，再 `GOOS=linux|darwin|windows golangci-lint run --config ../../.golangci.yml ./internal/... ./cmd/mock-daemon/... ./cmd/check71/...`），因为 `*_unix*` / `*_windows*` 文件只在对应目标下才会被检查。

### 三平台手动实测（GitHub Actions）

手动触发 [`Probe P7 (manual)`](../../.github/workflows/probe-p7.yml)（只有 `workflow_dispatch`，没有 `push` / `pull_request` 触发器）。三个平台依次：`gofmt`、单元测试、`go vet`、`go test -race`（Linux / macOS）、固定版本 `golangci-lint`、前端 `node --test "web/*.test.mjs"`、构建（`mock-daemon` 用 `CGO_ENABLED=0`）、`check71`、7.2 的三次运行（一次 3 分钟对照 + 一次主运行，见下）、核对无残留进程；结果表写进 Job Summary。P7c 起工作流多了两个布尔输入：`run_71_72`（7.1 / 7.2）与 `run_73_74`（7.3 打包与安装验证、7.4 资源占用），默认都开，重跑其中一部分时可以关掉另一部分（如 `gh workflow run probe-p7.yml --ref <分支> -f run_71_72=false` 只跑 7.3 / 7.4）。7.3 / 7.4 的步骤接在构建之后：Windows 装 NSIS 打包并静默安装验证；macOS 打 DMG 并挂载安装验证；Linux 经 `docker-matrix.sh` 在 Ubuntu 22.04 容器里构建并打 deb / AppImage，再在三个发行版容器里验证；最后三个平台各跑一次 `check74`。工作流现已在 `main` 上，用 `gh workflow run probe-p7.yml --ref <分支> [-f stream_duration=330m]` 直接触发（P7a 合入前采用的是 Issue 允许的“一次性分支覆盖 `probe-p1.yml`”做法，现已不需要）。`stream_duration` 默认 `20m`（缩短版长流回归：每 2 分钟注入一次同实例断流、每 7 分钟崩溃一次、每分钟采样内存），经环境变量传入并先按 `^[1-9][0-9]{0,3}[mh]$` 严格校验，范围 1–345 分钟（job 上限 360 分钟）；≥ 2 小时的运行按 Issue 每 5 分钟采样一次。

### 手动项（无法在 runner 上自动化）

下面两项涉及真实桌面交互，`check71` 不覆盖，需要在真机上手动做并回写“实测结论”：

1. **托盘交互**：运行外壳 → 托盘出现图标，右键（或 macOS 点击）菜单有“显示窗口”“退出外壳”；点窗口的关闭按钮后窗口消失但托盘与进程仍在（驻留托盘；默认销毁 WebView 窗口，`--close-mode hide` 则只隐藏）；点“显示窗口”窗口重新出现（销毁模式下是重建）；点“退出外壳”进程退出，**内核继续运行**（再用 `curl` 或 `check71` 的同款请求确认）。
2. **窗口激活**：外壳已运行时，再次执行同一条启动命令：第二个进程立刻退出（退出码 3），已运行外壳的窗口被唤到前台（窗口被关闭驻留托盘时，会重新显示）。`check71` 只能断言“转交事件已送达、第二实例以专用退出码退出”，不能断言窗口真的到了前台。

## 通过标准

P7a 的“通过”要求下列各项成立（`check71` 里每项对应一行，`FAIL` 使退出码非 0）：

| 编号 | 条件 |
|---|---|
| 7.1-1 | **单实例**：同一单实例标识下启动第二个外壳，它在 30 秒内以退出码 3 退出，第一个外壳仍在运行并记录到“第二实例转交”事件，且全程只拉起过 1 次内核 |
| 7.1-2a | **正常退出**：外壳（`--quit-after`）以退出码 0 退出后，内核仍可连接 |
| 7.1-2b | **强杀**：外壳被强杀（POSIX `SIGKILL`；Windows `TerminateProcess`，与 `taskkill /F` 同效）后，内核仍可连接 |
| 7.1-3 | **Windows Job Object**：检查程序自己构造两个对照 Job（都带 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`，一个带、一个不带 `BREAKAWAY_OK`），以“挂起创建 → 加入 Job → 确认已在 Job 内 → 恢复”放入真实外壳，等外壳拉起内核后关闭 Job 句柄。**带 `BREAKAWAY_OK`**：内核不在 Job 内、关闭 Job 后仍存活（`PASS`）。**不带**：breakaway 被系统拒绝，外壳退回不带标志的拉起，内核留在 Job 内、随 Job 回收——这是预期的对照结果，记 `INFO`；若关闭 Job 后外壳没有被回收，说明对照无效，判 `FAIL` |
| 7.1-4a | **POSIX setsid**：内核是新会话的首进程（`sid == pgid == pid`），且 `sid` 不等于外壳的 `sid` |
| 7.1-4b | **SIGHUP**：对外壳所在进程组发 `SIGHUP`（模拟终端挂断）后，内核仍可连接；若外壳忽略了 `SIGHUP` 则只记 `INFO`（不能证明什么） |
| 7.1-5a | **重开不重复拉起**：外壳强杀后重新启动，记录到“复用”事件，内核 pid 与 epoch 不变，累计只拉起过 1 次 |
| 7.1-5b | **残留状态文件**：内核被强杀（`api.json` 残留）后启动外壳，识别为残留并拉起新内核（新 epoch、新 pid），累计拉起 2 次 |
| 7.1-cleanup | 检查结束时，拉起过的全部外壳与内核都已退出 |

P7b 的“通过”要求下列各项成立（`check72` 里每项对应一行，`FAIL` 使退出码非 0）：

| 编号 | 条件 |
|---|---|
| 7.2-1a | **流持续送达页面**：页面累计收到的事件数不少于“运行时长 ÷ `--interval`”的 80%（排除“只收到几条、统计好看”）；页面的末状态只记录、不判定（最后一次注入的中断可能恰好发生在结束前，那时页面正处于重连中） |
| 7.2-1b | **不缓冲**：实时事件（不含重连后补发的）从内核打时间戳到页面收到的延迟 P95 ≤ 500 ms |
| 7.2-1c | **逐条到达**：每条实时事件都在下一条发出之前到达页面（延迟小于 `--interval`），违反次数为 0——若代理或 WebView 把流攒到结束才交付，这一项必然失败 |
| 7.2-2 | **JS 读不到 Token**：页面每次上报都检查了 DOM、`document.cookie`、`localStorage` / `sessionStorage`、`performance` 资源记录、响应头与响应体，任何一处出现 Token（含外壳见过的所有历史 Token）即失败 |
| 7.2-3 | **页面直接跨源 fetch 内核被拒**：页面里的隐藏 iframe 带 `Authorization` / JSON 内容类型直连内核地址，必须被浏览器拒绝（预检失败）；“简单请求”（`no-cors`）能发出但响应是不透明的（读不到），也算“被拒读”。内核一侧另有 `Origin` 非空一律 403，二者互为补强。页面必须拿到合法的被测地址（`127.0.0.1:<端口>`）才算测过：地址为空 / 不合法时 `fetch` 在发出之前就会因 URL 非法抛 `TypeError`，与“被拒”无法区分，所以页面一律上报 `blocked=false`，检查程序也要求上报里带合法的 `kernelAddr`，否则判 `FAIL` |
| 7.2-4a | **同实例中断自动续推**：注入的断流（`POST /debug/drop-streams`，不发结束帧、连接直接中止）后页面自动重连（1s–30s 指数退避），用 `afterSeq` 续推，**序号缺口为 0** |
| 7.2-4b | **实例崩溃恢复**：`--crash-after` 崩溃后，外壳经代理的请求失败发现、重新拉起内核并热切换代理目标，页面自动恢复；**记为新实例**（`epoch` 变化、`seq` 从 1 重新开始，不算缺口），从中断到收到新实例首条事件 ≤ 35 秒 |
| 7.2-5 | **内存**：外壳进程树合计的采样峰值 ≤ 200 MB；总时长 ≥ 2 小时（且每个窗口至少 3 个样本）时，末小时均值 ≤ 第二个半小时均值的 120%，不足则记 `INFO`“趋势判定未做”，**不是通过** |
| 7.2-cleanup | 检查结束时，拉起过的全部外壳与内核都已退出 |

`mock-daemon` 本身的通过标准（单元测试覆盖）：`Host` 不等于实际绑定的 `127.0.0.1:<端口>`、带 `Origin`（含空值）、缺失 / 错误 / 重复的 `Authorization` 一律拒绝；`api.json` 缺失字段、未知字段、多余内容、非回环地址、`epoch` 超出 JS 安全整数范围都按“损坏”报错，不能与“文件不存在”混淆。

### 7.3 打包形态：通过条件与阈值

Issue 的实产基准是方案乙（2026-12-11 经 Maintainer 确认）。每个平台的每种产物都要**实际产出、安装、运行、卸载**，表里记录大小、依赖的系统包、安装与卸载步骤和遇到的问题：

| 编号 | 条件 |
|---|---|
| 7.3-1 | Windows：NSIS 安装包产出，静默安装后文件与卸载项齐全，安装后的外壳首屏就绪且强杀后内核存活，静默卸载后文件与卸载项清理干净；MSI 能用 Wails v3 自带工具产出则一并记录，不能则写明 |
| 7.3-2 | macOS：DMG 产出，挂载 → 拷出 `.app` → 卸载镜像后运行 `.app` 里的外壳，首屏就绪且强杀后内核存活；删除 `.app` 即卸载 |
| 7.3-3 | Linux：在 Ubuntu 22.04、Ubuntu 24.04、Debian 12 三个容器里都能 `apt-get install` deb（依赖由 apt 解析）、`xvfb-run` 下显示主窗口且首屏就绪、卸载无残留，AppImage 同样能运行；Fedora 能做则做，不做写明 |
| 7.3-4 | 某平台方案乙不可行时，记录原因并对该平台改用方案甲实产（方案甲只写文字对比，见“实测结论”） |

签名、公证、自动更新只记录需要什么（P8 前置清单见“实测结论”），不在探针里实现。

### 7.4 阈值与测量口径（实测前写定）

下面的阈值与口径取自 Issue 的建议值，**在任何 7.4 实测之前写定**（本节随工具一起在实测之前提交）；实测值超出时如实写“超出”并分析原因与可接受性，不回头改阈值。“MB”按 MiB（2^20 字节）计。

| 编号 | 指标 | 阈值 | 比较方式 |
|---|---|---|---|
| 7.4-1 | 外壳安装包大小（不含 Python 运行时与插件） | ≤ 30 MB | 每个安装包文件各自与阈值比较 |
| 7.4-2 | 外壳空闲内存：窗口打开、一条 `WatchEvents` 流保持中 | ≤ 200 MB | 窗口首屏就绪后稳定 30 秒，每 2 秒采样 1 次共 5 次，取合计的中位数 |
| 7.4-3 | 外壳内存：关窗驻留托盘（默认做法：**销毁 WebView 窗口**，只留 Go 主进程与托盘） | ≤ 100 MB | 关窗后稳定 30 秒，同上采样 |
| 7.4-3h | 对照：关窗只隐藏窗口的内存 | 不设阈值 | 只记录与销毁做法的差异，作为正式实现的依据 |
| 7.4-4 | 冷启动到首屏：**内核已运行**时，从外壳进程启动到首屏渲染完成且首次 `GetStatus` 的结果显示在页面上 | 中位数 ≤ 2 秒 | 第 1 次启动（含 WebView 用户数据初始化）单独记录、不计入；之后 5 次取中位数 |
| 7.4-4s | 冷启动到首屏：**需要外壳先拉起 `mock-daemon`** | 只记录 | 每次先结束内核并删除 `api.json`，同样 5 次取中位数 |
| 7.4-5 | `mock-daemon` 空闲内存 | 只记录 | 它不代表真实内核 |

**统一的内存口径**（外壳进程**及其全部 WebView 子进程**按进程树汇总；外壳拉起的 `mock-daemon` 在进程表里是外壳的子进程，但内核不属于外壳，**从合计里剔除**、单独记 7.4-5，表里按进程列出每个进程的占用）：

| 平台 | 指标 | 说明 |
|---|---|---|
| Windows | Private Working Set（`PROCESS_MEMORY_COUNTERS_EX2.PrivateWorkingSetSize`） | 与任务管理器“内存”列同口径；`msedgewebview2.exe` 是外壳的后代进程 |
| macOS | Physical Footprint（`footprint -p <pid>`，Activity Monitor“内存”列同口径） | WKWebView 的 WebContent / Networking / GPU 进程是 launchd 管理的 XPC 服务，不在外壳进程树里，只能按进程名（`com.apple.WebKit.*`）归入，只适合干净的机器 / runner；`footprint` 取不到时按进程退回 `ps` 的 RSS 并在指标名里注明 |
| Linux | PSS（`/proc/<pid>/smaps_rollup` 的 `Pss`） | WebKitGTK 的辅助进程是外壳的子进程；`smaps_rollup` 不可用时退回 RSS 并注明 |

冷启动的起点是测量程序在 `exec` 外壳**之前**记下的挂钟时刻，终点是外壳收到页面“首屏就绪”通知时写进 `shell-events.jsonl` 的 `first-screen` 事件时间戳（同一台机器，时钟一致）。页面的就绪条件：首次 `GetStatus` 的结果已写进 DOM，且之后经过两次 `requestAnimationFrame`（至少完成一次绘制）才通知。Windows 的 Wails 窗口默认带 WebView2 用户数据目录初始化，所以第 1 次启动单独记录。

### 接口与状态文件约定

- `api.json`（POSIX `0600`，临时文件写完刷盘后重命名，原子）：`{"addr":"127.0.0.1:<端口>","token":"<64 位十六进制 = 32 字节>","pid":<pid>,"epoch":<实例号>}`。`epoch` 是 1..2^53-1 的随机整数（JSON 数字，保证 JS 能精确表示；这是探针的简化，正式契约按 protobuf JSON 的 64 位整数处理）。内核正常退出时只在文件仍属于自己（`epoch` 相同）时才删除它。
- `POST /duohelm.kernel.v1.KernelService/GetStatus`，`Content-Type: application/json`，请求体必须是 JSON 对象（`{}`）；返回 `{"version":"probe","epoch":…,"uptimeMs":…}`。校验顺序固定：`Host`（403）→ `Origin`（403）→ `Authorization`（401）→ 路径（404）→ 方法（405）→ `Content-Type`（415）→ 请求体（400）。错误响应是 Connect 风格的 `{"code":…,"message":…}`，不回显 Token。
- 外壳判断内核状态的口径：状态文件指向的内核 `GetStatus` 成功 → 复用；**连接被拒**（端口上没有任何进程监听）→ 残留，拉起新内核；其他任何失败（超时、非 200、响应不合规、`epoch` 不符）→ **状态未知**，报错、**不拉起第二个**；状态文件损坏 → 先备份移走（`api.json.corrupt-<时间戳>`）再拉起。

## 实测结论

### 实测环境

| 项 | Windows（本机） | Windows（CI） | macOS（CI） | Linux（CI） |
|---|---|---|---|---|
| 系统 | Windows 11 Pro 10.0.26300 | `windows-latest`（Windows Server 2025，image win25-vs2026 20261129.326.1） | `macos-latest`（macOS 26.7.2，arm64，image 20261130.0538.1） | `ubuntu-latest`（Ubuntu 26.04.1 LTS，image ubuntu26 20261129.15.1） |
| WebView | WebView2 158.0.4370.61 | WebView2 158.0.4370.61（runner 预装） | WKWebView（系统） | WebKit2GTK 2.52.6 / GTK 3.24.52（`-tags gtk3`） |
| Go | 1.26.7 | 1.26.0 | 1.26.0 | 1.26.0 |
| Wails v3 | v3.1.0 | v3.1.0 | v3.1.0 | v3.1.0 |
| 外壳构建 | `CGO_ENABLED=0` | `CGO_ENABLED=0` | CGO | CGO，`-tags gtk3` |

构建产物大小（P7b 时的记录；P7c 的安装包阈值与结果见“验证项 7.4 结果”）：`mock-daemon` 约 8.9 MB（三平台，`CGO_ENABLED=0`）；外壳 Windows 约 17.0 MB、macOS（arm64）约 15.5 MB、Linux 约 16.5 MB。

### 验证项 7.1 结果

CI 数据来自 [运行 48774153955](https://github.com/xiaoapple0/duohelm/actions/runs/48774153955)（一次性分支，本 PR 提交的代码 + 工作流覆盖，三个平台全部成功）；Windows 本机数据是同一份代码在开发机上跑 `check71` 的结果。

| 编号 | Windows（本机） | Windows（CI） | macOS（CI） | Linux（CI） |
|---|---|---|---|---|
| 7.1-1 单实例 | PASS | PASS | PASS | PASS |
| 7.1-2a 正常退出后内核存活 | PASS | PASS | PASS | PASS |
| 7.1-2b 强杀后内核存活 | PASS | PASS | PASS | PASS |
| 7.1-3 带 `BREAKAWAY_OK` 的 Job | PASS：内核不在对照 Job 内，关闭后存活（CI 上“内核在任何 Job 内=true”：仍在 runner 的外层 Job 里，见“没有覆盖的内容”） | PASS（同左） | 不适用 | 不适用 |
| 7.1-3 不带 `BREAKAWAY_OK` 的 Job | INFO：breakaway 被拒，回退拉起，内核在 Job 内、随 Job 回收 | INFO（同左） | 不适用 | 不适用 |
| 7.1-4a setsid 新会话 | 不适用 | 不适用 | PASS（内核 sid=pgid=pid=5093，外壳 sid=1） | PASS（内核 sid=pgid=pid=16617，外壳 sid=1962） |
| 7.1-4b 进程组 SIGHUP | 不适用 | 不适用 | PASS（外壳因 SIGHUP 退出，内核存活） | PASS（同左） |
| 7.1-5a 重开不重复拉起 | PASS | PASS | PASS | PASS |
| 7.1-5b 残留状态文件重新拉起 | PASS | PASS（拉起方式见下） | PASS（`posix:setsid`） | PASS（`posix:setsid`） |
| 7.1-cleanup 无残留 | PASS | PASS | PASS | PASS |
| 手动项（托盘交互、窗口激活） | **未实测**：没有人工操作桌面，见“没有覆盖的内容” | 未实测 | 未实测 | 未实测 |

7.1 的自动化部分在三个平台上全部通过；唯一不是 `PASS` 的两项是 Windows 的对照 Job 结果，它们本来就是对“无法脱离时的表现”的记录（见下）。

### 验证项 7.2 结果

数据来源：CI 为 [运行 48920725410](https://github.com/xiaoapple0/duohelm/actions/runs/48920725410)（本 PR 分支 `ed2aad9`，三个平台各一次 3 分钟对照 + 一次 20 分钟主运行）；Windows 本机是同一份代码在开发机上的 3 分钟运行（本机二进制构建于 `7.2-mode` 行格式修复之前，仅影响该行多一个“；”）。3 分钟对照运行：每 30 秒注入一次断流、实例每 70–90 秒崩溃；20 分钟主运行（`--proxy-mode auto`）：每 2 分钟注入一次断流、每 7 分钟崩溃一次、每分钟采样内存。**这是“缩短版长流回归”，不是 Issue 要求的 ≥ 5.5 小时真机长流，见“没有覆盖的内容”。**

| 编号 | Windows 本机（3m，loopback） | Windows 本机（3m，wails） | Windows CI（3m wails / 20m auto=loopback） | macOS CI（3m loopback / 20m auto=wails） | Linux CI（3m loopback / 20m auto=wails） |
|---|---|---|---|---|---|
| 页面源 | `http://127.0.0.1:<随机端口>` | `http://wails.localhost` | 同左 / 同左 | `http://127.0.0.1:<端口>` / `wails://localhost` | 同左 / 同左 |
| 7.2-1a 流持续送达 | PASS（176） | PASS（175，但见下“1a 不能单独说明不缓冲”） | PASS（178）/ PASS（1202） | PASS（177）/ PASS（1198） | PASS（182）/ PASS（1203） |
| 7.2-1b 延迟 P95 ≤ 500 ms | PASS（3.6 ms） | **不通过**，记 INFO：P95 26900 ms、最大 28988 ms | INFO：P95 27964 ms / PASS（0.9 ms） | PASS（3.5 ms）/ PASS（1.9 ms，最大 258.8 ms） | PASS（0.6 ms）/ PASS（0.6 ms） |
| 7.2-1c 逐条到达 | PASS（违反 0） | **不通过**，记 INFO：违反 161 次 | INFO：违反 168 次 / PASS（0） | PASS / PASS | PASS / PASS |
| 7.2-2 JS 读不到 Token | PASS（37 次上报） | PASS（37） | PASS（38）/ PASS（242） | PASS（37）/ PASS（241） | PASS（38）/ PASS（242） |
| 7.2-3 跨源 fetch 被拒 | PASS | PASS | PASS / PASS | PASS / PASS | PASS / PASS |
| 7.2-4a 同实例中断无缺口 | PASS（缺口 0） | PASS（0） | PASS（0）/ PASS（0） | PASS（0）/ PASS（0） | PASS（0）/ PASS（0） |
| 7.2-4b 崩溃恢复 ≤ 35 s | PASS（3.1 s） | PASS（20.1 s） | PASS（30.0 s，被缓冲拖慢）/ PASS（3.0 s） | PASS（3.0 s）/ PASS（3.0 s） | PASS（2.9 s）/ PASS（3.0 s） |
| 7.2-5 峰值 ≤ 200 MB | PASS（73.8 MB，私有工作集） | PASS（70.3 MB） | PASS（67.0 MB）/ PASS（68.3 MB） | PASS（199.3 MB，RSS，见下）/ PASS（194.0 MB） | **FAIL**（358.2 MB，PSS）/ **FAIL**（363.9 MB） |
| 7.2-5 末小时趋势 | 未判定 | 未判定 | 未判定 | 未判定 | 未判定 |
| 7.2-cleanup | PASS | PASS | PASS | PASS | PASS |

结论（只对上表的实测范围成立）：

- **Windows 上经 Wails 资源处理器的流式响应被缓冲，不能用**：延迟按一次缓冲周期（约 30 秒，即流被攒到连接结束）计，且重复复现（本机、CI 各一次）；改用回环 HTTP 服务后延迟降到毫秒级，7.2 全部通过。**这是本探针最重要的发现**，机制与源码依据见“同源代理的实现与取舍”。
- **1a 不能单独说明不缓冲**：Windows wails 模式下页面累计收到的事件数照样达标（175 / 178 条），因为缓冲的流在每次断开时才一次性交付；只有 1b（延迟）与 1c（逐条到达）能发现它。这也是 1c 存在的原因。
- **7.2-3 旧记录的有效性**：上表的 7.2-3 数据产生于“被测地址必须合法”的校验加入之前（当时页面不上报被测地址）。每一条记录里的 `simple-no-cors` 都是 `rejected=false、type=opaque、status=0`——这种不透明响应只会在请求真的发到了内核地址时出现（空地址拼出的 `http:///…` 会直接抛 `TypeError`），所以这些 PASS 不是空地址造成的假通过；新版本则把被测地址写进上报并由检查程序校验，本地 3 分钟运行记录为 `127.0.0.1:51000`。**已补测**：P7c 在加入 7.3 / 7.4 与关窗销毁模式后又完整重跑了 7.1 / 7.2（[运行 48933396955](https://github.com/xiaoapple0/duohelm/actions/runs/48933396955)，3 分钟对照 + 20 分钟主运行）：三个平台的 7.2-3 都带着合法的被测地址（如 `127.0.0.1:49617`）上报并判 PASS；Windows 与 macOS 两个 job 全部成功，Linux 的 7.1 与 7.2 除 7.2-5 外全部 PASS，7.2-5 仍是已知的内存 FAIL（3 分钟 346.3 MB、20 分钟 371.5 MB，PSS，4 个进程，与上表 358–364 MB 同量级）。Windows 的 3 分钟 wails 对照里 7.2-1b 仍是 `--record-only` 记录的 P95 27933 ms（缓冲），回环模式的 20 分钟主运行 P95 0.5 ms。
- macOS 与 Linux 上 wails 模式（20 分钟主运行，页面源 `wails://localhost`）流式响应不缓冲，P95 约 2 ms 与 0.6 ms；两个平台的回环模式（3 分钟对照）同样通过。
- **Linux 7.2-5 内存 FAIL，原样记录、未放宽门槛**：外壳进程树合计 PSS 峰值 358.2 MB（3 分钟）与 363.9 MB（20 分钟）、中位数约 347–355 MB（4 个进程），明显高于 Issue 的 200 MB 上限。CI 环境是 `xvfb-run`（无 GPU，软件渲染）下的 WebKitGTK，各进程的占用**没有按进程拆分记录**，因此无法说明这部分有多少是软件渲染造成的、真实桌面是否更低（`Not covered`）；它同样**不构成**“Wails 不可用”的结论，只说明在这个环境下不满足 200 MB。样本是 3 分钟与 20 分钟，不足以判断是否随时间增长（20 个样本中位数 347.0 MB、峰值 363.9 MB，没有做趋势统计）。P7c 的 7.4 已按进程拆分复测（345.3 MB，见“验证项 7.4 结果”），真机复测仍未做。
- **macOS 内存用 `ps` 的 RSS 近似，会重复计入共享页，数值偏高**：峰值 199.3 MB / 194.0 MB 紧贴 200 MB 上限，通过只是勉强，正式口径（Physical Footprint）在 P7c 的 7.4 里测得 69.0 MB（见“验证项 7.4 结果”）。
- **7.2-4b 的“新实例”次数以页面为准**：macOS 3 分钟对照里外壳拉起内核 3 次（即崩溃恢复 2 次）、页面只观察到 1 次新实例（`epoch` 变化）；判定规则允许页面次数在“拉起次数 − 2”到“拉起次数 − 1”之间（相邻两次崩溃都落在页面重连窗口内时，两次换实例会被合并成一次观察），并要求至少 1 次且每次恢复都 ≤ 35 秒。该次到底是合并观察还是漏记**没有进一步取证**（`Not covered`）；其余各次均为 2 次。

### 同源代理的实现与取舍（验证项 7.2）

- **用的 Wails API**：`application.Options.Assets.Handler`（`AssetOptions{Handler: mux}`，自定义请求 / 资源处理），`mux` 把 `/api/` 交给 `shellcore.Proxy`、`/probe/` 交给探针接口、其余交给 `application.BundledAssetFileServer(web.Files)`。页面的源是实测值：Windows 为 `http://wails.localhost`；macOS / Linux 的 wails 模式为 `wails://localhost`（见“验证项 7.2 结果”的“页面源”一行）。前端只请求相对路径 `/api/…`，不使用 Wails 的 Go 绑定与事件。
- **代理行为**（`internal/shellcore/proxy.go`）：每次转发前从内存读取当前目标（地址、Token）；丢弃页面带来的 `Origin` / `Referer` / `Cookie` / `Authorization` / `Sec-Fetch-*`，注入 `Authorization: Bearer <Token>`；`Host` 改为内核绑定的回环地址；`FlushInterval: -1` 逐帧转发；目标不合规（非回环地址、无 Token）不发送；错误响应不回显地址与 Token。两种恢复路径：① 转发失败（连接被拒 / 中断）时，在同一把锁内检查并按需重新拉起内核、读取新的 `api.json`、替换内存目标，并把**该请求重试一次**（仅限请求体可重放的请求），页面无需刷新；② 内核返回 401 / 403（Token 变了，如被别人重启过）时，只重新读取状态并替换目标，**当次请求不重试**、原样返回 401 / 403，由页面的下一次请求（重连）使用新目标。多个请求同时失败只会拉起一个内核。
- **Wails v3.1.0 在 Windows 上缓冲流式响应（已验证，是阻断项）**：`internal/assetserver/webview/responsewriter_windows.go` 把响应写进 `bytes.Buffer`，到 `Finish()` 才交给 WebView2，且刻意不实现 `http.Flusher`（源码注释写明 “a streaming response cannot work on Windows today, independently of anything WebView2 does”）。实测见“验证项 7.2 结果”：本机与 CI 的 Windows wails 模式延迟都在 27–29 秒量级。macOS / Linux 的写入层把数据直接交给 WebKit，CI 的 wails 模式 20 分钟实测不缓冲（P95 1.9 ms / 0.6 ms）。
- **绕过方案：回环 HTTP 服务**（`internal/shellcore/loopback.go`，`--proxy-mode loopback`；`auto` 在 Windows 上选它）。外壳在 `127.0.0.1:<随机端口>` 上承载页面与 `/api/`，窗口直接打开它。安全约束，每个请求（含静态页面）都要通过：① `Host` 必须等于实际绑定的 `127.0.0.1:<端口>`（防 DNS 重绑定）；② `Origin` 缺失或等于自己的源，否则 403；③ `Sec-Fetch-Site` 存在时必须是 `same-origin`——例外只有带一次性钥匙的入口请求与已持 Cookie 的顶层导航（`Sec-Fetch-Mode=navigate` 且 `Sec-Fetch-Site=none`，WebView 自己发起的导航实测就是这样）；④ 必须带会话 Cookie（`HttpOnly`、`SameSite=Strict`），Cookie 只能由一次性随机 URL（60 秒有效、用后即焚、32 字节随机）换取，换取后重定向到 `/`，钥匙不留在地址栏。取舍：本机其他进程仍能连上这个端口，但没有 Cookie 一律 403；本机其他浏览器页面无法跨源读写（`Sec-Fetch-Site`、`Origin`、`SameSite=Strict`、没有 CORS 头）；Cookie 值只在外壳进程内存里，不落盘；代价是页面源不再是 Wails 的内置源，窗口与代理多了一个本机监听端口。**用它绕过成功不构成改用 Tauri 2 的理由**（Issue 约定）；Tauri 2 在 Windows 上是否同样缓冲**未验证**。
- **前端 Connect 客户端**（`web/connect.js`、`web/watch.js`）：一元调用 `fetch` + JSON；服务端流 `fetch` + `ReadableStream`，请求消息与响应都按 Connect 分帧（1 字节标志 + 4 字节大端长度 + JSON），增量解析，压缩 / 未知标志 / 超长帧抛错，没有结束帧就断开按“unavailable”处理并重连。重连：1 秒起、翻倍、上限 30 秒，收到首条事件后归零；每次重连先 `GetStatus` 取 `epoch`：未变则带 `{epoch, afterSeq: 最近 seq}` 续推，序号不连续计缺口；变了则不带 `afterSeq` 重新订阅，计为“新实例”（`seq` 从 1 重来不算缺口）。延迟统计只算实时事件（`replay=false`），补发的积压事件本来就带旧时间戳。
- **JS 读不到 Token 的检查方法**：页面每 5 秒把“JS 能读到的全部字符串”（DOM、`document.cookie`、`localStorage` / `sessionStorage`、资源加载记录、`GetStatus` 的响应头与响应体）连同统计一起 `POST /probe/report`；外壳（持有 Token 的一侧）逐个检查它见过的所有 Token 是否出现在里面。会话 Cookie 是 `HttpOnly`，JS 本来就读不到。
- **跨源被拒的检查方法**：页面内嵌一个没有 CSP 的 iframe（`check.html`，主页面的 `connect-src 'self'` 会在网络层之前就拦下，测不到浏览器同源策略这一层），直接 `fetch("http://127.0.0.1:<内核端口>/…")`（地址来自 `/probe/info`；内核可能还在拉起，外壳先 `Ensure` 再回答，页面还会轮询等到地址合法，等不到就如实上报“没有测成”）：带 JSON 内容类型 / `Authorization` 的请求必须因预检失败而被拒；`no-cors` 的简单请求能发出但响应不透明、读不到。内核一侧另有“带 `Origin` 一律 403、不开放 CORS”。

### 外壳拉起内核的进程脱离方式

- **POSIX（macOS / Linux）**：`SysProcAttr{Setsid: true}`——内核成为新会话的首进程，脱离外壳的进程组与控制终端，标准输入输出重定向到 `mock-daemon.log`。实测：内核 `sid == pgid == pid`，且与外壳不同会话；外壳所在进程组收到 `SIGHUP` 后内核不受影响。**手破复现**：去掉 `Setsid` 后，Linux 与 macOS 上 `TestDaemonRunsInNewSession`、`TestDaemonSurvivesShellDeathAndSIGHUP/进程组收到_SIGHUP` 真实 `FAIL`（运行 [48770578487](https://github.com/xiaoapple0/duohelm/actions/runs/48770578487)，Linux 报 `内核应是新会话的首进程：pid=9303 sid=2158 pgid=2158`）。注意只发 `SIGKILL` 的子用例在去掉 `Setsid` 后依然通过——强杀外壳本来就不波及子进程，只有 `SIGHUP` 才区分得出有没有脱离进程组。
- **Windows**：依次尝试 ① `DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB`；② 若返回 `ERROR_ACCESS_DENIED`（外壳所在 Job 不允许 breakaway），退回不带 `CREATE_BREAKAWAY_FROM_JOB` 的 ①，并在事件日志里记录实际手段（`method`）。实测对照：
  - 外壳在**带 `BREAKAWAY_OK`** 的 Job 里：手段 ① 成功，内核不在 Job 内，Job 关闭后存活；
  - 外壳在**不带 `BREAKAWAY_OK`** 的 Job 里：手段 ① 被拒，退回 ②，内核留在 Job 内，Job 关闭（`KILL_ON_JOB_CLOSE`）后被一并回收。这同时是对照组：证明 Job 确实会回收子进程，所以“带 `BREAKAWAY_OK` 时存活”不是空跑通过；
  - **GitHub 的 `windows-latest` runner 本身就把工作流进程放在一个 Job 里**（`check71` 记录 `已在宿主 Job 内=true`），其中外壳按“手段 ①”拉内核被拒、退回了 ②（7.1-5b 的 `method` 是 `windows:detached+newgroup(fallback,no-breakaway)`）；本机开发环境不在 Job 里，直接走 ①。这再次说明**不能依赖宿主碰巧把外壳放进了什么 Job**，也是 `check71` 自建两个对照 Job 的原因。
  - 不允许 breakaway 时无法脱离的**应对**（与 [p2-process-tree](../p2-process-tree/README.md) 场景 6 的结论一致）：不要把内核放进外壳自己的 `KILL_ON_JOB_CLOSE` Job；外壳被别人的 Job 管着时内核寿命由那个 Job 决定，正式实现应当在检测到回退时提示用户，或改由系统服务 / 计划任务启动内核。

### 发现的问题与对正式实现的约束

1. **单实例标识在 Linux 上必须是合法的 D-Bus 名字**：Wails 把 `UniqueID` 当 D-Bus 名字用，每个 `.` 分隔的元素必须以字母或下划线开头。探针第一次 CI 运行（[48768941557](https://github.com/xiaoapple0/duohelm/actions/runs/48768941557)）里，检查程序用了纯数字 pid 作元素，Linux 上外壳启动即报 `UniqueID … has an element starting with a digit ("16891"), which D-Bus does not allow` 并退出，Windows / macOS 同一代码全部通过——这是只有在 Linux CI 上才会暴露的平台差异，已用 `TestInstanceIDIsValidDBusName` 锁住。
2. **Wails v3.1.0 的 Linux 默认是 GTK4 / WebKitGTK 6.0**，不是 Issue 假设的 WebKit2GTK 4.1；要 GTK3 必须带 `-tags gtk3`，且官方说明 GTK3 的保留期只到 v3.1。P7c 的打包与运行验证选了 GTK3 路径（`-tags gtk3`，Ubuntu 22.04 / 24.04 与 Debian 12 都有 `libwebkit2gtk-4.1-0`）；GTK4 路径（各发行版是否提供 `libwebkitgtk-6.0`）与 purego 无 CGO 路径**仍未评估**，正式实现升级 Wails 前必须重新验证。
3. **WebView2 的用户数据目录默认在 `%APPDATA%\<exe 名>`**（真实用户目录）。探针用 `Windows.WebviewUserDataPath` 重定向到 `--state-dir`；正式实现要有明确的数据目录策略。
4. **Windows 向已关闭的回环端口发起连接，要约 2 秒才返回“连接被拒”**（SYN 重试）。判断“内核已不存在”的探测超时必须明显大于它（探针用 5 秒），否则“连接被拒”会被误判成“超时 = 状态未知”，残留状态文件永远不会被识别。同时 Windows 上 `errors.Is(err, syscall.ECONNREFUSED)` 不成立（Go 自造的编号），必须匹配 `WSAECONNREFUSED`（10061）。**手破复现**：只认 `syscall.ECONNREFUSED` 时 `TestEnsureRespawnsOnStaleStateFile` 真实 `FAIL`：`内核状态未知（不拉起第二个）: … connectex: No connection could be made because the target machine actively refused it.`
5. **`application.New` 在第二个实例里会直接 `os.Exit(ExitCode)`**：单实例的第二个进程不会走到后面的任何代码，所以“拉起内核”必须放在 `ApplicationStarted` 之后，否则第二个实例会先去探测甚至拉起内核。
6. **关窗驻留托盘**：`RegisterHook(events.Common.WindowClosing, …)` 里 `e.Cancel()` + `Hide()` 可行；真正退出（托盘“退出外壳”、`app.Quit()`）时必须先置“正在退出”标志，让钩子放行，否则会被自己取消。P7a 只实现“隐藏窗口”；P7c 加上了“销毁 WebView 窗口”（`--close-mode destroy`，默认）与对照（`hide`）：钩子里不 `Cancel`，让窗口真正关闭；Windows 与 Linux 必须设 `DisableQuitOnLastWindowClosed: true`，否则最后一个窗口销毁后应用随之退出；托盘点击 / 单实例转交时重新创建窗口。内存对照见“验证项 7.4 结果”。
7. 外壳只信任“连接被拒”这一种证据来判定内核已死；超时、非 200、响应不合规一律是“状态未知”，不拉起第二个内核（`TestEnsureDoesNotSpawnWhenStateUnknown`）。
8. **Wails v3.1.0 在 Windows 上缓冲流式响应，经 Wails 资源处理器的 `/api` 代理无法承载服务端流**（阻断项，已实测并读源码核对，见“同源代理的实现与取舍”）：必须改用回环 HTTP 服务承载页面与 `/api/`，并为它补一整套访问控制（`Host` / `Origin` / `Sec-Fetch-Site` / 一次性钥匙换 `HttpOnly` + `SameSite=Strict` 会话 Cookie）。macOS 与 Linux 不受影响。
9. **Linux 的外壳进程树内存（PSS）在 CI 的 `xvfb-run` 环境里是 358–364 MB，超过 Issue 的 200 MB 上限**（7.2-5 `FAIL`，原样记录、未放宽门槛）；macOS 的 RSS 近似值 194–199 MB 紧贴上限。P7c 的 7.4 已按正式口径（Windows 私有工作集、Linux PSS 按进程拆分、macOS Physical Footprint）复测：Linux 空闲仍是 345.3 MB、销毁 WebView 后 172.3 MB，超出原阈值（见“验证项 7.4 结果”），真机复测仍未做。
10. **“累计收到的事件数”不能证明不缓冲**：缓冲的流在断开时一次性交付全部事件，计数照样达标。判定“不缓冲”必须看每条事件的到达延迟与“在下一条发出前到达”（7.2-1b / 1c）。
11. **崩溃恢复靠“请求失败时才发现”**：外壳没有独立的内核存活探测，页面的重连请求经代理失败（连接被拒或 401 / 403）才触发重新拉起；多个请求同时失败只会拉起一个内核（`revive(gen)` 按代际去重，拉起之间至少间隔 500 ms）。正式实现若需要在页面不活跃时也保持内核存活，要另做探活。

### P7c 的实测环境与数据来源

7.3 与 7.4 的首轮数据来自 [运行 48932342443](https://github.com/xiaoapple0/duohelm/actions/runs/48932342443)（本 PR 分支，`run_71_72=false`、`run_73_74=true`，三个平台各一个 job，全部成功）；审核修复后又重跑了一次 7.3 / 7.4（[运行 48937240795](https://github.com/xiaoapple0/duohelm/actions/runs/48937240795)，三平台全部成功），复测值见“超阈值项的分析”。下表与正文默认引用首轮，两轮不同处已逐项注明。**每个数字都是一次 CI 运行里的单次测量**（7.4 的冷启动与内存各自取 5 次的中位数，但只跑了一轮工作流），runner 是共享虚拟机，没有在真机上复测。

| 项 | Windows（CI） | macOS（CI） | Linux（CI） |
|---|---|---|---|
| 系统 | `windows-latest`（Windows Server 2025，image win25-vs2026 20261207.335.1） | `macos-latest`（macOS 26.7.3，arm64，image 20261207.0551.1） | 7.4 在 `ubuntu-latest` 宿主上测（Ubuntu 26.04.1 LTS，image ubuntu26 20261129.15.1）；7.3 在 `ubuntu:22.04`、`ubuntu:24.04`、`debian:12` 三个容器里验证（外壳在 22.04 容器里构建） |
| WebView | WebView2（runner 预装，本次运行没有单独记录版本） | WKWebView（系统） | WebKit2GTK 2.52.6 / GTK 3.24.52（宿主，`-tags gtk3`）；容器里是各发行版自带的 `libwebkit2gtk-4.1-0` |
| Go / Wails v3 | 1.26.0 / v3.1.0 | 1.26.0 / v3.1.0 | 1.26.0 / v3.1.0 |
| 外壳大小（未打包） | 17.4 MB | 未记录 | 16.8 MB |

### 验证项 7.3 结果（打包形态，方案乙）

| 平台 | 产物 | 大小 | 安装 / 运行 / 卸载 | 依赖的系统组件 |
|---|---|---|---|---|
| Windows | NSIS 安装包 `DuoHelmProbeP7-Setup.exe` | 12.0 MB | 静默安装（`/S`）→ 文件与“应用和功能”卸载项齐全 → 安装后的外壳首屏就绪、强杀后内核存活 → 静默卸载后文件与卸载项都清干净：**PASS** | WebView2 运行时（runner 预装；安装包**没有**捆绑引导程序，见 P8 清单） |
| Windows | MSI | 未产出 | Wails v3.1.0 的 `tool package` 覆盖 deb / rpm / archlinux / dmg，Windows 只有 MSIX，**没有 MSI**；第三方工具（如 WiX）未评估（`Not tried`） | — |
| macOS | DMG `DuoHelmProbeP7.dmg` | 13.8 MB | 挂载 → 拷出 `.app` → 卸载镜像 → 运行 `.app` 里的外壳首屏就绪、强杀后内核存活 → 删除 `.app` 即卸载（探针不写 LaunchAgent）：**PASS** | 系统 WebKit |
| Linux | deb `duohelm-probe-p7_0.0.1_amd64.deb` | 12.0 MB | `ubuntu:22.04`、`ubuntu:24.04`、`debian:12` 三个容器里 `apt-get install` 成功（依赖由 apt 解析）、`dbus-run-session` + `xvfb-run` 下首屏就绪且 X 窗口树里有主窗口、强杀外壳后内核存活、`apt-get remove` 后 `/opt` 与 `/usr/bin` 无残留：**三个发行版全部 PASS** | `Depends: libwebkit2gtk-4.1-0, libgtk-3-0 \| libgtk-3-0t64, libayatana-appindicator3-1` |
| Linux | AppImage `DuoHelmProbeP7-x86_64.AppImage` | 13.5 MB | 三个容器里 `--appimage-extract-and-run` 运行，首屏就绪、窗口树里有主窗口、强杀后内核存活：**PASS**（见下“AppImage 的验证口径”） | 与 deb 相同：**不捆绑 WebKitGTK / GTK**（13.5 MB 即外壳加内核） |
| Linux | Fedora / rpm | 未做 | 本 PR 没有 Fedora 容器与 rpm 打包（`Not tried`） | — |

四种安装包（NSIS、DMG、deb、AppImage）都不超过 30 MB 阈值（7.4-1 全部 PASS）。**没有哪个平台需要退回方案甲。**

**7.3 里发现并修掉的问题**（都在 [运行 48930501784](https://github.com/xiaoapple0/duohelm/actions/runs/48930501784)、[48931319342](https://github.com/xiaoapple0/duohelm/actions/runs/48931319342) 上先取得真实 `FAIL` 再修复）：

1. **NSIS 卸载后“应用和功能”里的卸载项残留**：安装包与卸载程序必须都先 `SetRegView 64`（卸载程序是独立的 32 位 NSIS 进程，默认写 / 删 32 位注册表视图，`un.onInit` 里要单独设）；静默卸载要同步等待时必须用 `uninstall.exe /S _?=<安装目录>`（否则卸载程序会把自己复制到临时目录后立即返回，调用方以为卸完了）。Git Bash 里调用 `makensis` 还要设 `MSYS2_ARG_CONV_EXCL='*'` 并用 `cygpath -w` 传路径，否则 `/D…` 之类的参数被当成路径改写（报 “no files found”）。
2. **macOS 自带的 BSD `install` 没有 `-D`**，`install -D` 退出码 71；改成 `mkdir -p` + `install -m755`。
3. **Linux 构建 AppImage 的 `appimagetool` 依赖 `file` 命令**，构建容器里没有就失败；构建失败还不能拖垮其余发行版的验证（改为记录 `AppImage 构建 | FAIL` 后继续）。
4. **macOS 自带 bash 3.2 把紧跟在 `$变量` 后面的全角字符当成变量名的一部分**（`$spid）` 报 `spid�: unbound variable`），脚本提前退出、内核没被清理，残留的 `mock-daemon` 又让工作流的“核对无残留进程”失败；变量统一加了花括号。
5. **Linux 容器里 `xwininfo` 找不到中文窗口标题**：容器的 locale 是 POSIX，标题被转义输出，所有发行版的窗口树检查都误判失败；改在 `LC_ALL=C.UTF-8` 下查并匹配标题里的 ASCII 部分 `P7`。

**AppImage 的验证口径与限制**：容器没有 FUSE，所以用 `--appimage-extract-and-run`（`APPIMAGE_EXTRACT_AND_RUN=1`）运行，没有走“挂载 SquashFS”的正常路径；每个容器里 AppImage 的验证都发生在 deb 已经装过 WebKitGTK **之后**，所以它只证明“在已装 WebKitGTK 4.1 的系统上能运行”，**不证明自包含**；由 AppImage 的运行时挂载点（FUSE 正常路径）里拉起内核、挂载点随外壳退出被卸载后内核能否继续存活，**没有验证**（`Not covered`），正式实现不要让内核二进制只存在于 AppImage 的挂载目录里。

**依赖清单的口径**：deb 的 `Depends` 与 apt 实际装入的包以上表为准。工作流还用 `ldd` → `dpkg -S` 列出外壳实际链接的系统库所属的包（`deps.md`），三个发行版的结果只有 libc 等基础库、Ubuntu 24.04 为空，**没有列出 GTK / WebKit**；原因没有查（可能是运行时按名加载，也可能是 `dpkg -S` 在合并 `/usr` 的路径上没命中），这份清单**不能当作依赖清单使用**（`Not covered`）。

**WebKitGTK 在容器里的运行设置**：容器默认不给用户命名空间，WebKitGTK 的沙箱起不来，验证时设了 `WEBKIT_DISABLE_SANDBOX_THIS_IS_DANGEROUS=1`、`WEBKIT_DISABLE_COMPOSITING_MODE=1`、`WEBKIT_DISABLE_DMABUF_RENDERER=1`；这些只用于容器验证，**正式安装不得带**。真实桌面会话（带 GPU、带沙箱、带窗口管理器）下的行为没有测（`Not covered`）。

**macOS 签名状态（只记录）**：产物只有 Go 链接器附带的临时（ad-hoc）签名，`codesign -dv` 显示 `flags=0x20002(adhoc,linker-signed)`；`spctl --assess` 拒绝（`code has no resources but signature indicates they must be present`），这是未签名 / 未公证的预期结果，属 P8。

### 验证项 7.4 结果（资源占用）

阈值与口径见“7.4 阈值与测量口径（实测前写定）”，实测后没有改动。内存是外壳进程及其全部 WebView 子进程的合计（`mock-daemon` 单独记录、不计入）；“OVER”表示实测值高于阈值，是发现，不是工具故障。

| 编号 | 指标（阈值） | Windows（Private Working Set） | macOS（Physical Footprint） | Linux（PSS） |
|---|---|---|---|---|
| 7.4-1 | 安装包 ≤ 30 MB | 12.0 MB，PASS | 13.8 MB，PASS | deb 12.0 MB、AppImage 13.5 MB，PASS |
| 7.4-2 | 窗口打开、事件流保持中的空闲 ≤ 200 MB | 70.5 MB（7 个进程），PASS | 69.0 MB（5 个进程），PASS | **345.3 MB（3 个进程），OVER** |
| 7.4-3 | 关窗销毁 WebView、驻留托盘 ≤ 100 MB | 6.8 MB（1 个进程），PASS | 59.8 MB（3 个进程），PASS | **172.3 MB（2 个进程），OVER** |
| 7.4-3h | 对照：关窗只隐藏窗口（只记录） | 64.9 MB（7 个进程）；销毁少 58.1 MB（90%） | 59.0 MB（3 个进程）；销毁多 0.8 MB（无收益） | 338.6 MB（3 个进程）；销毁少 166.3 MB（49%） |
| 7.4-4 | 冷启动到首屏 GetStatus，内核已运行，中位数 ≤ 2 s | 0.64 s，PASS | 1.59 s，PASS（**复测 2.15 s，OVER**，见下） | 0.38 s，PASS |
| 7.4-4s | 同上，需外壳拉起内核（只记录） | 0.62 s | 1.61 s | 0.38 s |
| 7.4-4f | 第 1 次启动（含 WebView 用户数据初始化，只记录） | 0.69 s | 1.65 s | 2.30 s |
| 7.4-5 | `mock-daemon` 空闲内存（只记录） | 2.1 MB | 4.4 MB（复测值；首轮的 47.5 MB 混入了外壳的 WebKit XPC 进程，已更正，见下） | 7.0 MB |

按进程拆分（取自 7.4 汇总里的 `<details>`）：

- **Windows**：空闲时 `msedgewebview2.exe` 6 个进程合计约 64 MB（最大两个 24.7 / 19.5 MB），`shell.exe` 6.7 MB；销毁 WebView 后只剩 `shell.exe` 6.8 MB，WebView2 的全部进程都退出了；只隐藏则 WebView2 仍在（64.9 MB）。
- **macOS**：空闲时 5 个进程，最大的是 `shell` 26.0 MB 与两个 `com.apple.WebKit.WebContent`（21.0 / 12.0 MB，其余进程更小）；**销毁窗口后 `WebContent` 与 `Networking` 两个 XPC 服务进程仍在**（28.0 + 5.8 MB，30 秒稳定期后），所以销毁与隐藏的合计几乎相同（59.8 与 59.0 MB）。XPC 服务由 launchd 管理，外壳销毁 WKWebView 后系统何时回收它们不受外壳控制。
- **Linux**：空闲时 `WebKitWebProcess` 206.9 MB、`shell` 102.8 MB、`WebKitNetworkProcess` 35.6 MB；销毁窗口后 `WebKitWebProcess` 退出，剩 `shell` 131.3 MB 与 `WebKitNetworkProcess` 41.0 MB。

**超阈值项的分析（不放宽阈值）**：

- **Linux 空闲 345.3 MB（> 200 MB）与托盘驻留 172.3 MB（> 100 MB）**：与 7.2-5 的 358–364 MB 一致，是可复现的。外壳进程自己的 PSS 就有 100–130 MB（GTK 3、WebKitGTK、Mesa 等共享库的映射按比例摊入 PSS），`WebKitWebProcess` 又是 200 MB 量级；销毁 WebView 把总量砍掉约一半，但剩下的外壳进程加 `WebKitNetworkProcess` 仍然高于 100 MB。CI 的 `xvfb-run` 是无 GPU 的软件渲染，是否推高了这些数字、真实桌面是否更低，**没有对照实验**（`Not covered`）；PSS 对共享库的摊算方式也意味着同时有别的 GTK 程序在运行时数字会变小。结论只对“xvfb 下的 Wails v3 + WebKitGTK 4.1”成立：**按 Issue 的原阈值，Linux 不满足 200 MB / 100 MB，需要 Maintainer 决定是把 Linux 阈值放宽（并以真机为准复测），还是在正式实现里把“托盘驻留”做成不含 GTK 的独立极小进程**——后者**没有尝试**（`Not tried`）。
- **macOS 销毁 WebView 没有收益（59.8 vs 59.0 MB）**：WebKit 的 XPC 服务在窗口销毁后 30 秒内没被回收。macOS 的总量本身低于 100 MB 阈值，所以通过，但**不能把“销毁 WebView 能释放内存”当作三平台通用结论**；是否会在更长时间后回收未观察（`Not covered`）。
- **macOS 冷启动在 2 s 阈值上下波动，不能认为稳定满足**：首轮 1.59 s（PASS），[复测运行 48937240795](https://github.com/xiaoapple0/duohelm/actions/runs/48937240795) 是 **2.15 s（OVER，5 次：2.15 / 2.44 / 2.46 / 2.13 / 2.09 s）**，调试期间还有一次约 2.05 s。三次都在同一类 `macos-latest` 共享虚拟机上，抖动明显；结论只能写“macOS 冷启动约 1.6–2.2 s，在阈值两侧”，需要真机复测，阈值没有改动。
- **7.4-5 的 macOS `mock-daemon` 数值已更正**：首轮记的 47.5 MB 是 `memsample.Tree` 在外壳仍运行时把全部 `com.apple.WebKit.*` 进程并进了内核（审核发现）；改用只算真实进程树的 `memsample.TreeOnly` 后复测为 4.4 MB（Windows 2.2 MB、Linux 6.8 MB 同量级）。外壳进程树的度量（7.4-2 / 7.4-3 / 7.2-5）本来就要并入 WebView 进程，不受影响。
- **复测（运行 48937240795，同一份代码加上审核修复，三平台全部成功）与首轮的对照**：Windows 空闲 65.6 MB、驻留 6.9 MB（隐藏 65.3 MB）、冷启动 0.52 s；macOS 空闲 54.8 MB、驻留 58.8 MB（隐藏 59.9 MB，销毁仍无收益）、冷启动 2.15 s（OVER）；Linux 空闲 346.4 MB（OVER）、驻留 171.7 MB（OVER）、冷启动 0.32 s，三个发行版的 7.3 全部 PASS。macOS 空闲 54.8 MB 与首轮 69.0 MB 差 14 MB（首轮 5 个进程、复测 3 个），说明 macOS 的 WebKit XPC 进程数与内存在不同运行间有明显波动；其余数字与首轮一致到几个百分点。
- **Linux 第 1 次启动 2.30 s**（只记录）：包含 WebKitGTK 首次初始化；之后 5 次只有 0.37–0.38 s。

### 三平台 7.1–7.4 对比与推荐结论

| 验证项 | Windows | macOS | Linux |
|---|---|---|---|
| 7.1 进程关系（自动化部分） | PASS | PASS | PASS |
| 7.2 同源代理与长流 | **经 Wails 资源处理器的流式响应被缓冲（阻断）；改用回环 HTTP 服务后 PASS** | PASS（wails 模式不缓冲） | 功能 PASS；**内存 FAIL（358–364 MB）** |
| 7.3 打包形态（方案乙） | PASS（NSIS；无 MSI） | PASS（DMG；未签名 / 未公证） | PASS（deb + AppImage × 三个发行版） |
| 7.4 资源占用 | 全部 PASS | 内存 PASS（销毁无收益）；**冷启动 1.59 s（首轮 PASS）/ 2.15 s（复测 OVER）** | 安装包与冷启动 PASS；**空闲与托盘驻留内存 OVER** |
| 手动项（托盘交互、窗口激活）、真机长流 | 未实测 | 未实测 | 未实测 |

**推荐：采用 Wails v3 作为桌面外壳**，带下面三个前提；如果 Maintainer 不接受任一前提，再按 Issue 约定的规则评估 Tauri 2（**本探针没有验证 Tauri 2**，也没有证据表明它在 Windows 上不缓冲或在 Linux 上更省内存）：

1. **Windows 用回环 HTTP 服务承载页面与 `/api/`**（`--proxy-mode auto` 在 Windows 上已选它）：Wails v3.1.0 在 Windows 上缓冲流式响应，是 Wails 集成层的缺陷而不是 WebView2 的限制；回环服务有一整套访问控制（`Host` / `Origin` / `Sec-Fetch-Site` / 一次性钥匙换 `HttpOnly` + `SameSite=Strict` 会话 Cookie，详见“同源代理的实现与取舍”），7.2 的 Windows 数据、7.3 的安装后运行与 7.4 的 Windows 测量用的都是默认的 `auto`，即这条路径。按 Issue 的规则，**这个绕过成功不构成改用 Tauri 2 的理由**。
2. **Linux 的内存阈值需要 Maintainer 在真机数据出来之后拍板**（见上“超阈值项的分析”）：Wails v3 + WebKitGTK 在 xvfb 下 7.2-5 与 7.4 两次独立测量都超过 200 MB，销毁 WebView 后仍超过 100 MB。
3. **Linux 只支持 GTK3 / WebKitGTK 4.1 路径**（`-tags gtk3`）：Wails v3.1.0 默认是 GTK4 / WebKitGTK 6.0，官方说明 GTK3 的保留期只到 v3.1；GTK4 路径（各发行版是否提供 `libwebkitgtk-6.0`）和无 CGO 的 purego 路径**都没有评估**（`Not tried`），正式实现要在升级 Wails 前重新验证。

**建议的打包方案**：沿用方案乙——Windows NSIS（MSI 视需要另评估）、macOS DMG、Linux deb（优先）+ AppImage（辅助）。**Linux 最低系统要求**（本 PR 实测覆盖）：Ubuntu 22.04 及以上、Debian 12 及以上，且能安装 `libwebkit2gtk-4.1-0`（GTK3）与 `libayatana-appindicator3-1`；外壳要在最老的目标发行版（22.04，glibc 最老）上构建，产物才能在 24.04 与 Debian 12 上运行；容器验证覆盖这三个发行版，真实桌面（含 GNOME / KDE 的托盘支持）没有测。

**方案甲（轻量）与方案乙（完整）的文字对比**（方案甲没有实产）：

| | 方案甲：轻量 | 方案乙：完整（本探针实产） |
|---|---|---|
| Windows | 免安装 exe：下载即用，但没有卸载项、没有开始菜单与开机自启入口、WebView2 缺失时无处引导安装、升级要用户手工替换 | NSIS 安装包：安装目录、“应用和功能”卸载项、静默安装 / 卸载（便于自动更新与企业部署），安装包 12.0 MB |
| macOS | DMG | DMG（两个方案一样），公证与签名是共同的前置 |
| Linux | 安装脚本 + 系统 WebKitGTK 4.1，不出系统包：脚本维护简单，但没有包管理器的依赖解析与卸载、升级靠脚本自己写 | deb（依赖由 apt 解析、可干净卸载、可走 apt 仓库升级）+ AppImage（免安装、但本探针的 AppImage 不捆绑 WebKitGTK，依赖仍在系统上），产物 12.0 / 13.5 MB |
| 维护成本 | 产物少、脚本少，但“安装 / 卸载 / 升级”要自己造，且各平台行为不一致 | 每个平台一套打包脚本与验证（本探针的 `packaging/` 约 400 行脚本），但直接得到操作系统认可的安装 / 卸载 / 升级路径，与项目的分发规划一致 |

**P8 前置清单（签名、公证、更新）**——本探针只记录需要什么，没有实现：

- **Windows**：代码签名证书（OV / EV，影响 SmartScreen）；WebView2 运行时的分发策略（Evergreen 引导程序在线安装 / 离线独立安装包，当前安装包**没有捆绑**）；MSI 是否需要（Wails v3.1.0 只有 MSIX，需第三方工具）；自动更新如何在替换外壳时不误杀与外壳解耦的内核（内核脱离外壳存活是设计目标，更新器要有“先停内核再替换”的步骤）。
- **macOS**：Apple Developer ID 证书、hardened runtime 与 entitlements（WKWebView 与回环网络访问）、`notarytool` 公证与 `stapler` 装订、DMG 本身也要签名；外壳与随附的内核二进制都要签名；更新框架（如 Sparkle）未评估。
- **Linux**：deb 的 apt 仓库与 GPG 签名；AppImage 的更新机制（AppImageUpdate / zsync）与签名；Flatpak / Snap 未评估；各发行版的 WebKitGTK 版本差异需要持续的发行版矩阵验证。

**本结论须经 Maintainer 确认**：确认后再回写 [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md) 的“客户端形态：桌面外壳”一行，并据此另开桌面外壳实现 Issue。本 PR 不修改该决策文档。

### 没有覆盖的内容（诚实披露）

- **手动项（托盘交互、窗口激活）未实测**：没有人工操作任何平台的桌面。`check71` 只断言“第二实例以退出码 3 退出、第一个实例收到转交事件（其回调会调用 `Show` / `Restore` / `Focus`）”，不能证明窗口真的到了前台、托盘菜单项真的可点；Linux 的托盘依赖 `StatusNotifierWatcher`，裸 `dbus-run-session` 里没有，托盘图标在该环境下是否出现**未验证**（外壳启动与 7.1 不受影响）。
- **`SIGHUP` 只是近似模拟**：向进程组发 `SIGHUP` 不等于控制终端真的挂断；没有用伪终端（pty）做真正的终端关闭。
- **`taskkill /F` 没有字面运行**：用 `TerminateProcess`（Go 的 `Process.Kill`），与 `taskkill /F` 终止进程的方式相同；Windows 任务管理器“结束任务”的路径未单独验证。
- **macOS 的 WebKit 数据目录**（`~/Library/WebKit`、`~/Library/Caches`）没有重定向到临时目录（改 `HOME` 可能影响 WKWebView）；只在一次性 runner 上运行，开发机上手动运行会写这些目录。Linux 的 `XDG_*_HOME` 由 `check71` 重定向到工作目录。
- **Issue 要求的 ≥ 5.5 小时真机长流、系统睡眠 / 唤醒后的恢复未实测**：本 PR 只在 CI runner 与开发机上跑了 20 分钟的缩短版（外加 3 分钟对照），手动触发工作流把 `stream_duration` 设为 `330m` 即可跑长版，但**没有跑过**；因此 7.2-5“末小时 ≤ 第二个半小时均值的 120%”的趋势判定在所有记录里都是“未做”，不是通过；每 5 分钟采样的口径只在 ≥ 2 小时的运行里使用。睡眠 / 唤醒需要真机人工操作，CI 无法覆盖。
- **回环服务方案的实测范围**：Windows 的 20 分钟主运行与 3 分钟对照（本机、CI）、macOS / Linux 的 3 分钟对照；没有在真实的“本机恶意程序”场景下做渗透测试，访问控制的正确性依据单元测试（逐项破坏每道守卫后测试真实 `FAIL`）；Tauri 2 在 Windows 上是否也缓冲流式响应**未验证**。
- **Linux 的 7.2-5 内存 `FAIL` 与 macOS 的 RSS 近似**见“验证项 7.2 结果”；7.4 的内存只在 `ubuntu-latest` 宿主（Ubuntu 26.04）上测，Ubuntu 22.04 / Debian 12 容器里只验证了安装、显窗与卸载，没有测内存。
- Windows 本机的 `-race`（无 cgo 工具链；Linux / macOS 由工作流跑）、Fedora / rpm、MSI、签名 / 公证 / 自动更新、GTK4 路径与 purego 路径均**未做**；真机（带 GPU、窗口管理器与真实托盘）上的 7.3 / 7.4 复测未做，7.3 / 7.4 的所有数据都是 CI runner 与容器里的单次运行。
- **WebView 辅助进程是否残留未判定**：外壳被强杀后 `WebKitWebProcess` / `WebKitNetworkProcess` / `msedgewebview2.exe` 是否留下，工作流只在“核对无残留进程”步骤里列出供人工查看，不判失败（它们无法按二进制路径限定归属）。“无残留”的口径仅指外壳与内核进程。
- **嵌套 Job**：CI 上检查程序本身就在 runner 的外层 Job 里，7.1-3 的对照只证明内核脱离了对照用的内层 Job；“内核在任何 Job 内”的实测值记在 7.1-3 的 detail 里，不能读成“脱离了所有 Job”。
- 本 PR 的探针代码（不含测试）约 1500 行，远超 Issue 建议的“约 500 行”：模拟内核、外壳、拉起 / 脱离逻辑、Windows Job 对照、`check71` 检查程序是 P7a 范围内相互依赖的整体，且 `check71` 本身占约 580 行。已在 PR 描述里说明，请 Maintainer 决定是否需要再拆。
- P7b 在 P7a 之上又新增约 2300 行非测试代码（含 Go、前端 JS / HTML 与工作流，不含测试与文档），仍远超 Issue 建议的“约 500 行”：流式模拟内核、同源代理、回环服务、前端 Connect 客户端、`check72` 判定程序与进程树内存采样互相依赖，且回环服务是对 Windows 缓冲问题的必要绕过。请 Maintainer 决定是否需要再拆（例如把 `check72` 与 `memsample` 单独拆出）。
- P7c 在 P7a、P7b 之上又新增约 1260 行非测试内容（Go 约 700 行：`check74` 测量与判定程序、`memsample` 的 macOS Physical Footprint、外壳的关窗销毁 / 隐藏模式与首屏就绪信号；打包与验证脚本约 400 行；工作流约 85 行；前端 12 行），仍远超 Issue 建议的“约 500 行”。三平台的安装包构建 / 安装验证脚本与 `check74` 是 7.3 / 7.4 的必要组成，且结论依赖它们互相印证。已在 PR 描述里说明，请 Maintainer 决定是否需要再拆。
- **P7c 的 7.3 / 7.4 数据都是 CI runner 与容器里的单次运行**（见“P7c 的实测环境与数据来源”），没有真机、没有多轮重复；Linux 内存与 macOS 冷启动两项靠近或超过阈值，结论对“runner 的抖动”敏感。Linux 的 7.4 在宿主（Ubuntu 26.04）上测，不是在 22.04 / Debian 12 容器里测。
