# p1-local-ipc

探针 P1（[Issue #20](https://github.com/xiaoapple0/duohelm/issues/20) M1.1）：内核（Go gRPC 客户端）与 Python `grpcio` 服务端在本机怎样通信，才能在 Windows、macOS、Linux 三平台上都满足“带会话 Token 鉴权、一元与双向流无丢帧、退出后无残留”？

候选方案：

- **候选 A（UDS，已实测，暂未采用）**：Unix Domain Socket（UDS）。
- **候选 B（回环 TCP，暂定三平台统一采用）**：`127.0.0.1:0` 随机端口回环 TCP + 就绪文件把实际端口交回 Go。
- **候选 C（仅评估）**：父子进程 `stdin`/`stdout` 管道承载分帧 Protobuf，见下文“候选 C 评估”。

探针是手动运行的一次性程序：不进入默认 CI 与发布物，不读写任何真实凭证（会话 Token 每次运行由 `crypto/rand` 随机生成，只经环境变量交给子进程，从不打印）。通信契约本身不是探针要验证的对象，所以 Go 与 Python 两侧都直接使用 Protobuf 知名类型 `google.protobuf.StringValue` 与手写的 gRPC 方法名（`/duohelm.probe.v1.Echo/Unary`、`/duohelm.probe.v1.Echo/Bidi`），不引入代码生成。

## 运行方法

前置条件：Go（版本见 [go.mod](go.mod)，与根模块一致）、Python ≥ 3.10（实测用 3.12）。所有命令都在 `probes/p1-local-ipc/` 下运行；探针是独立 Go 模块，根目录的 `go test ./...` 与 `golangci-lint` 不会扫描它，需要在本目录单独运行。

1. 建立独立虚拟环境并安装固定版本的依赖（`grpcio`、`protobuf` 版本固定在 [requirements.txt](requirements.txt)）。以下二选一：

   ```sh
   # 标准库 venv（三平台通用；Windows 的解释器在 .venv\Scripts\python.exe）
   python -m venv .venv
   .venv/bin/python -m pip install -r requirements.txt            # macOS / Linux
   .venv\Scripts\python.exe -m pip install -r requirements.txt    # Windows

   # 或使用 uv（本仓库的插件运行时选型，见 docs/decisions/platform-tech-stack.md）
   uv venv --python 3.12 .venv
   uv pip install --python .venv/bin/python -r requirements.txt   # Windows 换成 .venv\Scripts\python.exe
   ```

2. 运行探针（默认验证候选 A 与候选 B，Windows 的解释器路径由 `-python` 指定，默认值已按平台选择 `.venv` 里的解释器）：

   ```sh
   go run .                                  # 候选 A（UDS）与候选 B（回环 TCP）
   go run . -transport uds                   # 只验证候选 A
   go run . -require uds,tcp                 # 两个候选都必须 PASS，否则非 0 退出（POSIX 实测用）
   go run . -summary result.md               # 同时把 Markdown 结果表写到文件
   ```

   探针以退出码表达结论：`0` 通过，`1` 未通过，`2` 参数错误。参数在运行任何候选之前校验：`-transport` 与 `-require` 只能是 `uds` / `tcp`（拼写错误、重复、空项都是参数错误，不会被静默忽略），`-require` 必须是 `-transport` 的子集，`-timeout` 必须大于 0。判定函数的单元测试（纯逻辑，不启动子进程、不联网）：`go test ./...`；端到端也可以经 `P1_PYTHON=<解释器路径> go test -run EndToEnd -v .` 运行（未设置 `P1_PYTHON` 时跳过）。

3. 三平台手动实测（可选）：在 GitHub Actions 里手动触发 [`Probe P1 (manual)`](../../.github/workflows/probe-p1.yml) 工作流（仅 `workflow_dispatch`，没有 `push` / `pull_request` 触发器），它在 `ubuntu-latest`、`windows-latest`、`macos-latest` 上运行上述步骤，并把结果写入 Job Summary。

4. 提交前的静态检查（根目录的任务不覆盖探针模块，需在本目录单独运行；`golangci-lint` 的版本取自根 `Taskfile.yml` 的 `GOLANGCI_LINT_VERSION`）：

   ```sh
   gofmt -l .
   go vet ./...
   go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...
   ```

### 探针做了什么

1. Go 创建 `0700` 私有目录（`os.MkdirTemp`），生成 32 字节随机 Token，经环境变量 `DUOHELM_PLUGIN_TRANSPORT` / `DUOHELM_PLUGIN_ENDPOINT` / `DUOHELM_READY_FILE` / `DUOHELM_SESSION_TOKEN`（变量名与 M1.6 规格一致）启动 [server.py](server.py)；
2. Python 在绑定前 `umask(0o077)`，监听 UDS 或 `127.0.0.1:0`（`bind` 以 `0777 & ~umask` 创建 socket，即 `0700`，所以 POSIX 上在绑定成功后再**显式 `chmod 0600`**，不依赖 umask 得到 `0600`），把实际端点写入临时文件后 `os.replace` 原子落盘为就绪文件；服务端对坏配置 fail-closed（空 Token、非 `127.0.0.1:0` 的 TCP 端点、未知传输都以非 0 退出且不写就绪文件，metadata 里出现多个 `authorization` 条目一律拒绝）；**仅 UDS** 绑定失败（例如某平台不支持 `unix:`）时以退出码 3 和 `P1-UNSUPPORTED:` 标记退出，探针据此把“不支持”与“崩溃”区分开——只有“退出码恰为 3 且带标记”才算 `UNSUPPORTED`，TCP 绑定失败与其他任何提前退出都是 `FAIL`；
3. Go 校验就绪文件端点（UDS 必须严格等于分配路径；TCP 必须严格是 `127.0.0.1:<1..65535>`），在 POSIX 上校验目录 `0700`、非符号链接、属主为当前用户、socket 为 `0600`。**任何一项校验失败，探针立即记 `FAIL` 并停止该候选：不拨号、不发送会话 Token**；TCP 拨号函数自身还会再校验一次端点（第二道防线）；
4. Go 以 `passthrough:///p1` 为目标、自定义 `ContextDialer` 拨号（不触发 `dns` resolver，也避开 gRPC 对 `unix:///C:/...` 路径的 URL 解析歧义），客户端拦截器（一元与流式都覆盖）附加 `authorization: Bearer <token>`；
5. 依次验证：无 Token / 错误 Token 的一元与双向流调用；正确 Token 的一元调用、256 KiB 大消息和 50 条消息的有序双向流（发完 `CloseSend`，收到 EOF 为有序关闭）；
6. 关闭子进程的 `stdin`（三平台一致的关闭信号，Windows 没有 SIGTERM），Python 优雅停止并清理，Go 检查退出码为 0、socket 文件与私有目录无残留、端点不再可连接；超时则强杀，任何提前返回路径都会回收子进程并删除私有目录；
7. 额外只记录观察（`INFO`，不影响通过与否）：关闭显式 `unlink` 后 `grpcio` 自身是否清理 socket；服务端被强杀（模拟崩溃）后 socket 是否残留。

## 通过标准

候选 A / 候选 B 各自在某个平台上“通过”，必须同时满足下列全部条件（探针对每一项输出 `PASS` / `FAIL`，任何一项 `FAIL` 即该候选未通过、退出码为 1）：

1. 不带 Token 与带错误 Token 的**一元调用与双向流**都以 `UNAUTHENTICATED` 被拒绝（判定的是状态码，调用成功或其他状态码都算失败）；
2. 正确 Token 的一元调用（含 256 KiB 大消息）往返正确，双向流发送 ≥ 20 条消息（探针默认 50 条）后收到**同样数量、同样顺序、同样内容**的回显并以 EOF 有序关闭；
3. 就绪文件端点合规（UDS：等于分配路径；TCP：严格 `127.0.0.1:<1..65535>`）；POSIX 上目录 `0700`、socket `0600`、属主为当前用户；
4. 关闭 `stdin` 后服务端在 15 秒内以退出码 0 退出，退出后 socket 文件不存在、私有目录为空、端点不可再连接，且探针结束时没有残留子进程与临时目录。

候选整体结论为 `PASS`、`FAIL` 或 `UNSUPPORTED`（服务端明确报告该传输在本平台无法监听，仅用于判断候选 A 在 Windows 上是否可用）。探针整体通过的条件：没有任何候选 `FAIL`，且至少一个候选 `PASS`；`-require` 列出的每个候选都必须已运行且 `PASS`（没运行、`UNSUPPORTED`、`FAIL` 都不算）。

候选 C 不跑代码，只做文字评估；方案选型的通过条件是：为每个平台至少有一个候选 `PASS`，并且推荐结论经 Maintainer 确认。

## 实测结论

> 结论状态：**Windows、Linux、macOS 三平台均已实测**（Windows 为本地开发机与 CI `windows-latest`；Linux、macOS 为 CI 托管 runner，运行见下方）。以下“推荐方案”为**暂定**，须经 Maintainer 确认后，才回写 [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md) 的“本地插件通信”行；本 PR 不修改该决策行。

### 实测环境与结果

| 平台 | OS | Go | Python | grpcio | protobuf | 候选 A（UDS） | 候选 B（回环 TCP） |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Windows（本地） | Windows 11 Pro 10.0.26300（本地开发机，amd64） | 1.26.7 | 3.12.16（uv 管理的 CPython） | 1.86.0 | 7.36.2 | **PASS** | **PASS** |
| Windows（CI） | Windows Server 2025 10.0.26100（`windows-latest`，amd64） | 1.26.0 | 3.12.10 | 1.86.0 | 7.36.2 | **PASS** | **PASS** |
| Linux（CI） | Linux 7.0.0 azure，glibc 2.43（`ubuntu-latest`，amd64） | 1.26.0 | 3.12.16 | 1.86.0 | 7.36.2 | **PASS** | **PASS** |
| macOS（CI） | macOS 26.7.2（`macos-latest`，arm64） | 1.26.0 | 3.12.10 | 1.86.0 | 7.36.2 | **PASS** | **PASS** |

Windows 上两个候选的全部检查项（含无 Token / 错误 Token 的一元与双向流均为 `UNAUTHENTICATED`、50 条消息有序双向流、256 KiB 大消息、退出后无残留、子进程与临时目录均已回收）都是 `PASS`，运行命令 `go run .`（退出码 0）。

CI 手动运行 [47790299127](https://github.com/xiaoapple0/DuoHelm/actions/runs/47790299127)（`probe-p1.yml`，`workflow_dispatch`，提交 `45b5178`）三平台全部成功：Linux 与 macOS 各 26 项检查、Windows CI 24 项检查，均为 `PASS`，无 `FAIL`。两者的差别是 Linux 与 macOS 独有的两项 POSIX 检查（UDS 的私有目录 `0700`、socket `0600` 与属主，TCP 的私有目录 `0700` 与属主），Windows 不计入。

Windows 上的观察：

- **`grpcio` 1.86.0 原生支持在 Windows 上监听 `unix:<盘符路径>`**（`add_insecure_port("unix:C:\\...\\s.sock")` 返回非 0），Go 用 `net.Dialer` 的 `unix` 网络连接成功。这一结论在本机 Windows 11 与 CI 的 Windows Server 2025 上（`grpcio` 1.86.0）均已验证；Win10 1803+ 与更旧的 `grpcio` 版本未实测。
- Windows 上 `os.Chmod` 与 `umask` 不设置 NTFS DACL，探针不校验 POSIX 权限位，只确认文件存在；Windows 上 UDS 的访问控制依赖用户私有的 `%TEMP%` 目录与会话 Token，**没有 POSIX 下 `0700`/`0600` 提供的额外隔离**，也没有 `SO_PEERCRED` 这类对端身份校验。
- 优雅停止时 `grpcio` 自身会清理 socket 文件（关闭显式 `unlink` 后仍无残留）；服务端被强杀后 socket 文件**会残留**——内核（M1.6/M1.7）必须自己删除私有目录，不能依赖服务端清理。

### 候选 C 评估（stdio 管道，仅作兜底，未实现）

定位：只有在 UDS 与回环 TCP 都遇到不可绕过的阻断（例如某个受限环境同时禁止这两种 socket）时才启用，所以不阻塞 M1.3 并行推进，探针也不运行代码，只做文字评估。

- **工程成本高**：需要自研帧格式（长度前缀 + Protobuf）、请求/响应与流的多路复用、取消与超时、背压；`grpcio` 与 Go gRPC 的现成能力（拦截器、元数据鉴权、状态码、Buf 生成的存根）都不能直接复用，M1.6 规格的“一元 + 双向流 + 反向 `PluginHost` 通道”要在自研层重做。
- **生态兼容性差**：插件进程里任何向 `stdout` 打印的库（含第三方库的 `print`）都会污染帧流，必须在 SDK 里重定向 `stdout` 并占用专用文件描述符；Windows 上还要保证管道为二进制模式（避免 `\r\n` 转换）；单管道上并发调用会相互阻塞（队头阻塞）。
- **优点**：没有 socket 文件、端口与残留清理问题，生命周期天然与父子进程绑定（父进程退出即 EOF），不涉及防火墙提示。
- **结论**：本探针中至少有一个 socket 候选在 Windows 上通过，因此**不启用候选 C**；它保留为“两种 socket 都不可用”时的最后兜底，届时再单独立项实现。

### 暂定推荐（三平台统一采用回环 TCP，待 Maintainer 确认）

> 后续（补注，探针实测记录本身不变）：本推荐已由 Maintainer 合入的 M1.6（PR #31，`kernel/internal/pluginipc`，TCP 为默认传输）落地，决策记录见 [平台技术选型决策](../../docs/decisions/platform-tech-stack.md)。

- **三平台统一使用候选 B**（`127.0.0.1:0` 回环 TCP + 会话 Token + 就绪文件）。理由：三平台均已通过全部检查；只需维护一套传输与端点交换实现；不依赖 Windows 最低版本（UDS 需要 Windows 10 1803+）。
- 统一采用 TCP 的代价，须在 M1.6 中落实为约束：
  - 同机任何进程都能连接回环端口，鉴权完全依赖会话 Token。Token 每次会话随机生成，只经环境变量等私有渠道交给子进程，不得写入日志或命令行。
  - 服务端只能绑定 `127.0.0.1`，不得绑定 `0.0.0.0`，否则端口会暴露到局域网，并可能触发防火墙提示。
  - 就绪文件及其所在目录必须是用户私有的。内核只在服务端写入就绪文件之后才读取端口，退出时删除就绪文件，避免旧端口被其他进程占用后被误连；每次连接都要通过 Token 校验。
  - 浏览器中的网页理论上可以尝试访问 localhost 端口（例如经 DNS rebinding），UDS 不存在这一途径。探针未测试此场景；M1.6 须确认未鉴权请求在任何情况下都不会进入业务逻辑。
- 三平台结果已齐全，但仍须 Maintainer 确认后，才回写 [platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md) 的“本地插件通信”行；本 PR 不修改该决策行。拍板并回写后，M1.6 的门禁 P1 才可以放行。

### 备选方案记录：候选 A（UDS，已实测，暂未采用）

- **实测**：三平台候选 A 全部检查项通过。Linux、macOS 额外通过 POSIX 的 `0700`/`0600` 与属主校验。
- **前提**：Linux、macOS 原生支持。Windows 需要 Windows 10 1803（build 17134）及以上；Windows 7、8.1 与 Win10 1803 之前的版本不支持。Windows 上的实测只覆盖 Windows 11 与 Windows Server 2025，Win10 1803+ 未实测。
- **优点**：不占用 TCP 端口，不走回环网络栈；Linux、macOS 上可用文件权限位与 `SO_PEERCRED` / `LOCAL_PEERCRED` 做双重防线（探针只校验了权限位，未实现对端身份校验）；不需要端口交换。
- **缺点**：Windows 上没有权限位与对端校验，只能依赖 `%TEMP%` 私有目录与会话 Token；服务端被强杀后 socket 文件会残留，内核必须自行删除私有目录；Unix 下路径长度受限（约 108 字节）。
- **何时改用**：若安全评审认为同机回环端口的风险不可接受，并且 Maintainer 确认最低支持 Windows 10 1803+，可改用候选 A。改用前须补上 Linux、macOS 的对端身份校验，并补测 Windows 10 1803+。
