# p2-process-tree

探针 P2（[Issue #20](https://github.com/xiaoapple0/duohelm/issues/20) M1.2）：内核（父进程）拉起插件（子进程）、插件又拉起孙进程时，怎样在 Windows、macOS、Linux 三平台上保证“内核正常停用、崩溃、被强杀之后，整棵进程树都没有残留”？

被比较的方案：

- **Windows：Job Object**。`CREATE_SUSPENDED` 创建插件 → `AssignProcessToJobObject`（`KILL_ON_JOB_CLOSE`，不设 `BREAKAWAY_OK`）→ `ResumeThread`。
- **Linux / macOS 方案 A：proctree 轻量 watchdog**。插件放进独立进程组；一个独立的 watchdog 进程持有控制管道的读端，内核崩溃或被强杀时管道 EOF，watchdog 对整个进程组 `kill(-pgid, SIGKILL)`；正常停用时内核**先 disarm、等 watchdog 静默退出、再关管道**，防止 pgid 被复用后误杀。
- **Linux / macOS 方案 B：SDK 监看父管道**。插件（SDK）自己读 stdin（既是 Shutdown 通道，也是“父进程活着”的心跳），读到 EOF 就对自己的进程组 `kill`；只记录边界，不作为首选。

探针是手动运行的一次性程序：不进入默认 CI 与发布物，不使用任何凭证，全程只在临时目录里读写，不联网；每个用例拉起的所有进程（含刻意脱离进程组的孙进程）在用例结束前被无条件清理。同一个可执行文件按环境变量 `P2_ROLE` 重入，分别扮演 kernel / plugin / 孙进程 / watchdog（`go test` 的测试二进制经 `TestMain` 同理重入，测试里不启动 `go` 子进程）。

> 说明：真实的 gRPC `Shutdown` RPC 要到 M1.6 才有。探针用“向插件 stdin 写一行 `shutdown`”代替它，只用来验证“应用层先请求退出，超时再整树强杀”的**停用序列**；真正的契约（RPC 形状、超时参数）不是本探针要定的，见 M1.5 / M1.6。

## 运行方法

前置条件：Go（版本见 [go.mod](go.mod)，与根模块一致，无 CGO）；场景 5 另需 [uv](https://docs.astral.sh/uv/)（实测 0.13.9）与一个已安装的 Python ≥ 3.10（实测 3.12）。探针以 `--offline`、`UV_PYTHON_DOWNLOADS=never` 运行 uv，uv 缓存放在临时目录，不读写用户目录。所有命令在 `probes/p2-process-tree/` 下运行；探针是独立 Go 模块，根目录的 `go test ./...` 与 `golangci-lint` 不会扫描它。

```sh
go run .                          # 全部场景（场景 6 只在 Windows 有意义，其他平台标注“未运行”）
go run . -scenarios 1,2,3         # 只跑部分场景
go run . -case S3-sigkill         # 只跑 ID 含该子串的用例（调试）
go run . -uv uv -python <解释器>   # 场景 5：指定 uv 可执行文件与 `uv venv --python` 的基础解释器
go run . -require 1,2,3,5 -summary result.md   # 必需场景必须各有 PASS，否则非 0 退出；同时写出 Markdown 结果表
```

退出码：`0` 通过，`1` 有 `FAIL` 或必需场景没有任何 `PASS`，`2` 参数错误（`-scenarios` / `-require` 只接受 1–6，空项、重复、拼写错误都是参数错误；`-require` 必须是 `-scenarios` 的子集）。

测试（单元测试 + 端到端用例，纯本地、离线）：

```sh
go test ./...                                  # 单元测试 + 当前平台的全部端到端用例（约 10–20 秒）
P2_UV=uv go test ./...                         # 同上，并运行场景 5（Python / uv run）的端到端用例
go test -short ./...                           # 只跑单元测试，跳过会拉起进程树的用例
```

三平台手动实测：在 GitHub Actions 里手动触发 [`Probe P2 (manual)`](../../.github/workflows/probe-p2.yml)（仅 `workflow_dispatch`，没有 `push` / `pull_request` 触发器），它在 `ubuntu-latest`、`windows-latest`、`macos-latest` 上运行测试与探针，结果写入 Job Summary。

提交前的静态检查（根目录的任务不覆盖探针模块，需在本目录单独运行，并分别用 `GOOS=linux|darwin|windows` 各跑一遍，因为平台相关文件带构建标签；`golangci-lint` 版本取自根 `Taskfile.yml` 的 `GOLANGCI_LINT_VERSION`）：

```sh
gofmt -l .
go vet ./...
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...
```

### 探针做了什么

进程树：`harness`（测试主控）→ `kernel`（被测“内核”，独立进程，因为场景 2、3 要杀它而 harness 还得活着检查残留）→ `plugin`（“插件”）→ `grandchild`（普通孙进程）+ `stubborn`（忽略 SIGTERM / CTRL_BREAK、只记录收到，只有强杀才能结束它）。

每个用例都在独立临时目录里：kernel 就绪、harness 登记完全部 pid（Windows 上先打开进程句柄，避免 PID 复用）并发出“开始”信号之后，才执行动作（停用 / panic / `os.Exit` / 被强杀）；动作完成后给 **2 秒宽限**，期满仍存活的已登记进程就是残留。判定为：

- `PASS`：残留集合与期望一致（期望零残留，或对照用例里期望出现特定残留），且附加断言（日志内容）全部满足；
- `FAIL`：多出预期之外的残留、期望的残留没出现、附加断言不满足，或 kernel 没按时就绪 / 退出；
- `INFO`：只记录数据（例如 CTRL_BREAK 的行为、各层进程是否还在），不判定。

“对照”用例证明测试有能力发现问题：没有清理机制（`none`）时必须能看到残留；Job 延后才加入（`job-late`）必须能看到逃逸窗口；watchdog 控制管道写端泄漏给插件、或停用时不 disarm 就关管道，必须能看到对应的坏结果；Job 设了 `BREAKAWAY_OK` 时孙进程必须能逃出。这些对照用例与选型机制的用例一起跑，任何一边失灵都会变红。

## 通过标准

1. **场景 1（正常停用）**：应用层 `Shutdown`（探针里为 stdin 一行 `shutdown`）→ 超时仍未退出则强杀 → 2 秒宽限后，插件与所有孙进程**零残留**；插件卡死不响应时，超时后同样强杀整树。方案 A 另需：停用后 watchdog 静默退出（日志含 `disarmed`、不含 `fire`），**不向原 pgid 发任何信号**。
2. **场景 2（内核崩溃：未捕获 panic、`os.Exit(1)`）** 与 **场景 3（内核被强杀：SIGKILL / `TerminateProcess`）**：选型机制下 2 秒宽限后零残留；无机制的对照组必须能观察到残留（否则说明测试测不出问题）。
3. **场景 4（POSIX 孙进程自行 `setsid()` / `setpgid(0,0)` 脱离进程组；Windows 孙进程尝试 `CREATE_BREAKAWAY_FROM_JOB`）**：这是反例，通过标准是**如实记录边界**：POSIX 上脱离者必须被观察到仍然存活（证明进程组方案不覆盖它）；Windows 上未设 `BREAKAWAY_OK` 时脱离必须被拒绝、设了则必须能逃出。
4. **场景 5（`.venv` 里的 python 直接启动 vs `uv run` 链路）**：选型机制下正常停用与父进程被强杀都零残留；记录各层进程的 PID 关系、信号是否抵达脚本、只处理直接子进程时哪些层会残留（`INFO`）。
5. **场景 6（Windows：内核已在外层 Job 里时的嵌套 Job，及对“桌面外壳拉起常驻 `duohelm daemon`”的影响）**：内核已在无 `BREAKAWAY_OK` 的外层 Job 里时，内层 Job 的创建与 `AssignProcessToJobObject` 仍然成功、被杀后整树零残留；外层 Job 的 `BREAKAWAY_OK` / `SILENT_BREAKAWAY_OK` 对 daemon 存活的影响如实记录。
6. 每个用例结束时所有已登记进程都已被清理（`go test` 里断言），探针结束时没有残留进程与临时目录。
7. `go test ./kernel/archtest/...` 通过（R4、R5：探针模块独立、README 三个二级标题齐全且有内容）。

## 实测结论

> 结论状态：**Windows、Linux、macOS 三平台都已实测**（Windows 在本地开发机与 GitHub Actions 上各跑一次；Linux、macOS 只在 GitHub Actions 托管 runner 上跑）。每个平台的探针（`go run .`，场景 1–5 全部用例，Windows 另含场景 6）与 `go test` 全部 `PASS`、退出码 0。“选型结论”是本探针的结论，**须经 Maintainer 确认后才回写** [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md)（本 PR 只更新该文档里“目前有哪些探针”的描述，不改任何选型行）。

### 实测环境

| 平台 | 环境 | Go | Python / uv |
| --- | --- | --- | --- |
| Windows（本地） | Windows 11 Pro 10.0.26300，amd64，harness 不在 Job 里 | 1.26.7 | uv 0.13.9；uv 管理的 CPython 3.12.16 |
| Windows（CI） | `windows-latest`，amd64，**harness 自己已在 runner 的 Job 里** | 1.26.0 | uv 0.13.9；Python 3.12.10 |
| Linux（CI） | `ubuntu-latest`，amd64 | 1.26.0 | uv 0.13.9；Python 3.12.16 |
| macOS（CI） | `macos-latest`，arm64 | 1.26.0 | uv 0.13.9；Python 3.12.10 |

CI 数据来自 [运行 47741069678](https://github.com/xiaoapple0/DuoHelm/actions/runs/47741069678)（提交 `371371d`）。新工作流 `probe-p2.yml` 因为只有 `workflow_dispatch` 触发器、在默认分支上还不存在，GitHub 不允许在合入前手动触发它（HTTP 404），所以这次运行是在分支上**临时把已登记的 `probe-p1.yml` 的内容换成本探针的同一份 job** 后触发的，该临时改动不在最终 PR 里。合入后应触发 `Probe P2 (manual)` 复核一次。该次运行之后探针代码只有 lint 清理（删除 Windows 上未用到的桩与字段、报错文案小写）。**最终代码**在三平台的复跑见 [运行 47745209166](https://github.com/xiaoapple0/DuoHelm/actions/runs/47745209166)（提交 `f44dc0b`，与本 PR 的最终树相比只多出临时替换的 `probe-p1.yml`）：Linux、macOS、Windows 三个 job 全部成功（`go test` 与 `go run . -require ...` 均通过）。

### 场景 1：正常停用

| 平台 | 序列（实测） | 结果 |
| --- | --- | --- |
| Windows + Job | 写 `shutdown` → 插件在 20–30 ms 内退出 → `TerminateJobObject` 清掉仍在 Job 里的孙进程（`active=2`） | 零残留；插件卡死时 1 s 超时后 `TerminateJobObject`（`active=3`），零残留 |
| Windows 无机制（对照） | 同上，但不建 Job | 插件退出后 `grandchild`、`stubborn` **残留** |
| Linux / macOS | 写 `shutdown` → 等 1 s → `SIGTERM` 整组 → 500 ms → `SIGKILL` 整组（`stubborn` 记录到 `terminated` 并忽略它） | 零残留；总耗时约 528–540 ms，主要是给 `stubborn` 的 500 ms 宽限 |

**`CTRL_BREAK_EVENT` 兜底（Windows，仅记录，`INFO`）**：

- 要求插件以 `CREATE_NEW_PROCESS_GROUP` 创建，并且内核与插件共享一个控制台。内核有控制台（探针里为 `CREATE_NO_WINDOW` 的隐藏控制台）时，`GenerateConsoleCtrlEvent` 成功，插件在 100 ms 内收到并优雅退出；但事件发给的是**整个进程组**，所以连孙进程 `stubborn` 也收到了（它忽略后仍需 Job 强杀）——它不是“只礼貌通知插件”。
- 内核**没有控制台**（`DETACHED_PROCESS`，类似桌面外壳拉起的后台 daemon）时 `GenerateConsoleCtrlEvent` 直接失败（`The handle is invalid.`），插件没退出，只能等超时由 Job 强杀。
- 结论：**应用层 `Shutdown` RPC 是主路径**；`CTRL_BREAK_EVENT` 只能作为有控制台时的可选兜底，不能依赖。两种情形下最终都是 `TerminateJobObject` 保证零残留。

### 场景 2、3：内核崩溃与被强杀

2 秒宽限后仍存活的进程（Linux、macOS、Windows 的数据一致；`panic` / `os.Exit(1)` 与强杀结果相同）：

| 机制 | 内核崩溃 / 被强杀 | 插件先被杀、再杀内核 | 插件卡死（不读 stdin）、再杀内核 |
| --- | --- | --- | --- |
| 无机制（对照） | `plugin`、`grandchild`、`stubborn` 全部残留 | `grandchild`、`stubborn` 残留 | 全部残留 |
| Windows Job（`CREATE_SUSPENDED` 先建后放） | **零残留** | **零残留** | 未单独测（Job 与插件是否存活无关） |
| Windows Job 延后加入（对照，先启动、过一会儿才 Assign） | `grandchild`、`stubborn` **残留**（逃出了加入前的窗口） | 未测 | 未测 |
| POSIX 方案 A（watchdog） | **零残留** | **零残留** | **零残留** |
| POSIX 方案 B（SDK 监看管道） | 零残留 | `grandchild`、`stubborn` **残留** | **全部残留** |

- **Windows**：内核被 `TerminateProcess` 或崩溃时，OS 关闭内核持有的 Job 句柄（该句柄不可继承，除内核外没有任何进程持有），`KILL_ON_JOB_CLOSE` 杀光整个 Job，不需要任何额外进程。`CREATE_SUSPENDED` 让插件在加入 Job 之前一条指令都没执行，所以它拉起的孙进程一定在 Job 里；“延后加入”的对照证明这个窗口真实存在。`os/exec` 不暴露主线程句柄，探针用线程快照（`CreateToolhelp32Snapshot`）找到挂起进程的唯一线程再 `ResumeThread`；快照要遍历全系统线程，且安全软件向新进程注入线程时“唯一线程”的假设可能不成立（探针里会报错而不是误恢复）。M1.5 的生产实现应改为直接调用 `windows.CreateProcess`，从 `PROCESS_INFORMATION.Thread` 拿到主线程句柄再 `ResumeThread`，既不依赖全局枚举，也避开该边界。
- **方案 B 的边界**（已实测）：监看逻辑住在插件里，所以只在“插件还活着且事件循环没卡死”时有效。插件被先杀、或卡住时，内核再被杀，孙进程无人清理；而且它要求**每一种语言的每个插件**都正确实现（非 SDK 的第三方插件拿不到保护）。
- **方案 A 的对照**：控制管道写端泄漏给插件（没设 `O_CLOEXEC`）时，内核被强杀后 EOF 永远不会到达，`watchdog` 自己与整棵树一起残留，所以**写端必须 `O_CLOEXEC` 且只在内核持有**；停用时不 disarm 就关管道，watchdog 会对原 pgid 发 `SIGKILL`（日志里能看到 `fire pgid=`），正常路径下 disarm 后 watchdog 静默退出（日志只有 `armed`、`disarmed`）。
- **意外发现（Linux、macOS 一致，仅记录）**：插件被 `SIGSTOP` 后再杀内核，插件所在进程组变成孤儿进程组且含已停止成员，内核按 POSIX 规则向全组发 `SIGHUP` + `SIGCONT`，连无机制的对照组里大部分进程也被清掉了；只有显式捕获 `SIGHUP` 的 `stubborn` 活了下来。所以这个“卡住”场景**不能**当作方案 B 的边界用例（改用“插件不读 stdin”的卡死），也**不能**把孤儿进程组规则当作清理机制：它只在成员被停止时才触发，且依赖孙进程不处理 `SIGHUP`。
- **方案 A 的已知窗口（未实测，只记录）**：内核恰好在“插件 fork 之后、arm 消息写入管道之前”崩溃时 watchdog 还没武装，管道 EOF 视为“未武装”，它直接退出（退出码 4）而不杀任何进程——此时插件树会残留。缓解方向：先 arm 再 `exec` 插件（需要中间启动器），或让内核启动序列把这一步做成原子步骤；M1.5 落地时需决定是否值得。另外内核崩溃路径上若整个进程组已先于 watchdog 退出，`kill(-pgid)` 对一个已被回收、理论上可能被复用的 pgid 发信号的窗口极小，但未量化；探针里 pgid ≤ 1 一律拒绝武装（`kill(-1, SIGKILL)` 会杀死当前用户的所有进程）。

### 场景 4：脱离进程组的孙进程（边界）

- **POSIX（Linux、macOS 一致）**：孙进程自行调用 `setsid()` 或 `setpgid(0, 0)` 后，方案 A 的 watchdog 在内核被强杀时确实 `fire` 了，正常停用时的 `SIGTERM`/`SIGKILL` 整组也发了，但脱离者**依然存活**；方案 B 同样。进程组是协作式的边界，**无法约束主动脱离的后代**。可能的加强手段（均未实现、未测）：Linux 的 cgroup、`PR_SET_CHILD_SUBREAPER` 加遍历后代（它只是让孤儿后代过继给“最近的 subreaper”而不是 PID 1；内核自己被 `SIGKILL` 时 subreaper 身份随之消失，后代仍会过继给 PID 1，没有谁来清理，所以解决不了场景 2、3；它只有在存在一个比内核更长寿的看护进程时才有用，那就等价于方案 A 的 watchdog）、`PR_SET_PDEATHSIG`（只对直接子进程、且受创建线程退出影响）；macOS 没有等价的内核机制。结论：靠 SDK 约定“插件不得主动脱离进程组”，并在文档里写明这是已知边界。
- **Windows**：孙进程尝试 `CREATE_BREAKAWAY_FROM_JOB`，Job 未设 `BREAKAWAY_OK` 时被拒绝（`Access is denied.`）；`DETACHED_PROCESS` 虽然成功，但 Job 与控制台无关，仍被一并清理，零残留。对照：Job 设了 `BREAKAWAY_OK` 时孙进程能逃出并残留。所以 Job **不要**设 `BREAKAWAY_OK`。

### 场景 5：`.venv` 直启 vs `uv run`

每个平台都跑了两种启动器：`<venv>/bin/python plugin_stub.py`（Windows 为 `.venv\Scripts\python.exe`）与 `uv run --offline --no-sync python plugin_stub.py`。脚本再拉起一个孙进程 `pygrand`。

| 平台 | 直启的进程层级 | `uv run` 的进程层级 | 选型机制下停用 / 内核被强杀 | 无机制强杀（对照） |
| --- | --- | --- | --- | --- |
| Linux | kernel → python（直接子进程 = 脚本进程） | kernel → uv → python | 零残留 | `direct`、`py`、`pygrand` 全部残留 |
| macOS | 同 Linux | 同 Linux | 零残留 | 同上 |
| Windows | kernel → `python.exe`（venv 启动器）→ `python.exe`（真实解释器），**直接子进程 ≠ 脚本进程** | kernel → `uv.exe` → `python.exe`（启动器）→ `python.exe` | 零残留 | 同上 |

- 只向直接子进程发礼貌终止信号（POSIX `SIGTERM`；Windows `CTRL_BREAK_EVENT`）：脚本都收到了（`uv run` 会把 `SIGTERM` 转发给 python），但孙进程 `pygrand` 仍然存活，**直到内核强杀或 watchdog / Job 清理**；所以停用必须作用于整个进程组 / 整个 Job，不能只信号直接子进程。
- 只强杀直接子进程：POSIX 上 `uv run` 时 `py`、`pygrand` 都残留（`SIGKILL` 无法被 uv 转发），直启时 `pygrand` 残留；Windows 上 `py` / `pygrand` 同样残留（直启：`pygrand`；`uv run`：`py`、`pygrand`）。
- **Windows 的 venv 启动器是单独一层进程**：`direct`（被登记的直接子进程）不是真正运行脚本的进程，所以用 `os.getpid()` 与 `direct` 比较不能得出“信号会不会抵达脚本”，必须以 Job 为准。Python 在 Windows 上只在字节码边界处理 `SIGBREAK`，脚本里阻塞在 stdin 读上会推迟信号处理，探针里把 stdin 读取放进后台线程。
- 结论：`uv run` 多一层 `uv` 进程但不改变“按进程组 / Job 清理”的结论；M1.7 的 SDK 启动器应优先直启 `.venv` 里的解释器（少一层、PID 更直接），`uv run` 只在需要 uv 解析环境时使用。两种启动方式下，进程组与 Job 都能覆盖整条链路。

### 场景 6：Windows 嵌套 Job 与桌面外壳拉起 daemon

- GitHub Actions 的 `windows-latest` runner 本身就把 harness 放在一个 Job 里（探针记录 `harness 已在 Job 内=yes`），内核在其中创建并 Assign 内层 Job 全部成功（Windows 8+ 的嵌套 Job）；本地开发机上 harness 不在 Job 里，探针另用显式的外层 Job 复现，同样成功。**内核已在外层 Job 里不影响用 Job 管理插件树**，内核被杀后整树零残留（`S6-nested/kill-kernel`）。
- 外层 Job（模拟桌面外壳或 CI runner 管理的 Job）被关闭时，**普通方式**由内核拉起的常驻 daemon 随外层 Job 一起被杀（`close-outer+daemon-normal`）。
- 外层 Job 未设 `BREAKAWAY_OK` 时，daemon 想用 `CREATE_BREAKAWAY_FROM_JOB` 脱离会被拒绝（`Access is denied.`）；外层 Job 设了 `BREAKAWAY_OK`，或设了 `SILENT_BREAKAWAY_OK`（此时连普通方式拉起的子进程都不算外层 Job 成员）时，daemon 在外层 Job 关闭后存活。
- 对 M3 / P7（桌面外壳拉起独立常驻 `duohelm daemon`）的含义：
  1. **内核不能把自己放进插件的 Job**：Job 只装插件进程；内核或 daemon 自己进了 `KILL_ON_JOB_CLOSE` 的 Job，就会随之被杀。探针里的内核只创建 Job 并放入插件，不放自己。
  2. 桌面外壳**不要**把 daemon 放进自己的 `KILL_ON_JOB_CLOSE` Job；若必须让 daemon 比外壳活得更久，需要外壳的 Job 带 `BREAKAWAY_OK` 或 `SILENT_BREAKAWAY_OK`，否则 `CREATE_BREAKAWAY_FROM_JOB` 会被拒绝，**不能依赖**它一定成功，要有失败回退；
  3. 外壳从 CI、安装器或其他会把子进程包进 Job 的环境启动时，daemon 的寿命由那个外层 Job 决定，探针无法也不应绕过它。

### 选型结论（暂定，待 Maintainer 确认）

> 后续（补注，探针实测记录本身不变）：本选型已由 Maintainer 合入的 M1.5（PR #30，`kernel/internal/proctree`）落地并经 M1.7 的 supervisor 使用，契约见 [插件进程托管引擎](../../docs/subsystems/plugin-supervisor.md)。

| 平台 | 选型 | 理由 |
| --- | --- | --- |
| Windows | **Job Object**：`CREATE_SUSPENDED` → `AssignProcessToJobObject`（`KILL_ON_JOB_CLOSE`，不设 `BREAKAWAY_OK`，句柄不可继承）→ `ResumeThread`；正常停用先应用层 `Shutdown`，超时则 `TerminateJobObject` | 内核崩溃 / 被强杀 / 插件先死 / 插件卡死都零残留；不需要额外进程；嵌套 Job 在 runner 与外层 Job 里都可用；不 Assign 就有逃逸窗口（对照已证实），所以必须先挂起后放入 |
| Linux、macOS | **方案 A：proctree watchdog**；插件独立进程组；停用时 `Shutdown` → `SIGTERM` 整组 → 宽限 → `SIGKILL` 整组，并按“先 disarm、等 watchdog 静默退出、再关管道”收尾；管道写端 `O_CLOEXEC` 且只在内核持有，pgid ≤ 1 拒绝武装 | 不依赖插件存活与实现，插件先死 / 卡死 / 非 SDK 插件都零残留；方案 B 在这几种情况下都有残留 |
| Linux、macOS 方案 B | 不作为首选；可作为 SDK 里的**额外**兜底（成本低、与 A 不冲突） | 只在插件活着且事件循环正常时有效 |
| 共同 | `CTRL_BREAK_EVENT` 不作为主路径；`setsid()` / `setpgid()` 脱离者是已知边界，靠 SDK 约定与文档说明 | 见上文场景 1、4 |

### 没有覆盖的内容（诚实披露）

- **平台与版本**：Linux 只测了 `ubuntu-latest`（amd64），macOS 只测了 `macos-latest`（arm64），没有测 Intel Mac、其他发行版或旧版本；Windows 只测了 Windows 11 本地机与 `windows-latest`，没有测 Windows 10。
- **未用真实桌面外壳**：场景 6 用 harness 创建的外层 Job 模拟桌面外壳，没有用真实的 Electron / Tauri 外壳、`explorer.exe` 双击或安装器验证。
- **方案 A 的 arm 窗口与 pgid 复用**（见场景 2、3）只做了分析，没有构造并发注入；`PR_SET_PDEATHSIG`、cgroup、子收割者（subreaper）未采用也未实测。
- **`Shutdown` 用 stdin 代替**：没有经过真实 gRPC 通道；超时参数（1 s / 500 ms）是探针固定值，不是 M1.5 的契约。
- **没有长时间 / 压力测试**：没有重复运行统计失败率，也没有大量孙进程、僵尸进程回收或 PID 回绕的测试；Linux / macOS 的“零残留”判定把僵尸进程视为已退出。
- **POSIX 的“红”只能在 CI 上观察**：本地开发机是 Windows，POSIX 机制不能在本地破坏后重跑。Windows 上的手破（去掉 `KILL_ON_JOB_CLOSE`，14 个用例变红）在本地完成；POSIX 的手破是在分支上临时破坏 watchdog 后经 CI 完成的：把“武装后遇到 EOF 向 `-pgid` 发 `SIGKILL`”这一行去掉（[运行 47744848638](https://github.com/xiaoapple0/DuoHelm/actions/runs/47744848638)），Linux 与 macOS 上 `S2-panic|exit/watchdog`、`S3-sigkill/watchdog`、`S3b`、`S3c`、`S4-*-sigkill/watchdog`、`S5-*-sigkill/watchdog` 全部真实 `FAIL`；再叠加去掉停用时的 `D` 消息（不 disarm，[运行 47744914218](https://github.com/xiaoapple0/DuoHelm/actions/runs/47744914218)），`S1-graceful/watchdog` 与 `S1-disarm-observe/watchdog` 也变红（日志只有 `armed`、`fire`，没有 `disarmed`，`disarm=timeout`）。破坏提交都已丢弃，不在 PR 里。
