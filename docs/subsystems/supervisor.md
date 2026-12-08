# 插件进程托管引擎（Plugin Supervisor）

本参考文档描述内核如何把一个插件目录托管成“六状态机 + 受监督的进程”：拉起前静态判定、握手校验、Health 探活、退避重启、优雅停用与日志转发。它整合 `manifest`（清单与兼容判定）、`proctree`（进程树）、`pluginipc`（本机传输与会话 Token）与 `gen/go/duohelm/plugin/v1`（Lifecycle gRPC），只描述当前已落地的实现。

## 职责与边界

- **负责**：
  - 单个插件的生命周期：`Start` / `Stop` / `Pause`，以及 `off / starting / active / paused / failed / incompatible` 六种状态的唯一权威；
  - 拉起前的静态判定，区分“契约不兼容”与“M1 临时的平台不兼容”；
  - 拉起 `.venv` 内的 `python -m <entrypoint>`，经一次性会话 Token + 就绪文件完成 Handshake，并校验插件自报的 `plugin_id` / `plugin_version` / `contract_versions`；
  - active 期间的 Health 探活、连续失败重启，以及有界的各类 RPC 超时；
  - 永久错误与瞬态错误的分类、指数退避、稳定窗口、连续失败上限自动暂停；
  - 停用：Shutdown RPC → 超时后 `proctree.Terminate` 强杀整棵进程树 → 清理会话目录；
  - 并发消费插件 stdout / stderr，逐行脱敏会话 Token 后转发到 `log/slog`；
  - `Manager`：一组插件的批量启动 / 并发停用与单插件故障隔离。
- **不负责**：
  - 依赖安装（`uv sync` 等）本身：引擎不内置安装逻辑。环境准备与拉起分离的边界是 `CommandBuilder`——它在进程拉起**之前**被调用，任何环境准备（包括由调用方注入的 `uv sync`）都应放在构建器内或 `Start` 之前，其耗时不计入握手时限；握手时钟从构建器返回、进程被拉起的那一刻才开始；默认构建器只检查 `.venv` 解释器是否存在（缺失为永久错误，提示先执行 `uv sync`）；
  - 插件间通信、Ingress、工具注册与 M4 之后的 capability / 独立网关判定（M1 的平台不兼容只是临时语义）；
  - 持久化状态：状态只存在于内核进程内存，内核重启后从 `off` 开始。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 状态值、`Status` 字段语义、错误哨兵 | [`kernel/internal/supervisor/state.go`](../../kernel/internal/supervisor/state.go) |
| 选项、默认值、超时取值与退避序列 | [`kernel/internal/supervisor/options.go`](../../kernel/internal/supervisor/options.go) |
| `Start` / `Stop` / `Pause` 与静态判定 | [`kernel/internal/supervisor/supervisor.go`](../../kernel/internal/supervisor/supervisor.go) |
| 运行协程：拉起、握手、探活、退避、清理 | [`kernel/internal/supervisor/run.go`](../../kernel/internal/supervisor/run.go) |
| 握手身份与契约校验 | [`kernel/internal/supervisor/handshake.go`](../../kernel/internal/supervisor/handshake.go) |
| 默认命令构建（`.venv` 解释器） | [`kernel/internal/supervisor/launch.go`](../../kernel/internal/supervisor/launch.go) |
| stdout / stderr 转发与脱敏 | [`kernel/internal/supervisor/logpipe.go`](../../kernel/internal/supervisor/logpipe.go) |
| 多插件管理 | [`kernel/internal/supervisor/manager.go`](../../kernel/internal/supervisor/manager.go) |
| 清单与兼容判定（依赖） | [`kernel/internal/manifest`](../../kernel/internal/manifest) |
| 进程树终止（依赖） | [`kernel/internal/proctree`](../../kernel/internal/proctree) |
| 本机传输与会话 Token（依赖） | [`kernel/internal/pluginipc`](../../kernel/internal/pluginipc) |

## 主运行时路径

1. `Start`：`manifest.Load` → `SupportsPlatform` → `CheckCompatibility`，三者任一失败都在**拉起进程之前**落到终态并返回包装了 `ErrNotStarted` 的错误；通过后进入 `starting` 并启动运行协程，立即返回。
2. 每次尝试（`attempt`）：创建 `pluginipc.Session`（轮换的一次性 Token）→ `CommandBuilder` 构建命令（默认 `cmd.Dir=pluginDir`，`.venv` 的 python `-m <entrypoint>`）→ `proctree.Start`（以 `context.Background()` 启动，使 `Stop` 能先走优雅关闭）→ 并发消费两条管道 → 等待就绪文件 → 建连 → `Handshake` 并校验。握手时限从 `CommandBuilder` 返回、进程拉起之后起算（环境准备不计入），覆盖就绪等待、建连与 RPC。
3. 握手通过进入 `active`：按 `HealthInterval` 周期 `Health`，连续 `HealthFailureThreshold` 次失败或进程退出即结束本次运行；持续 active 满 `StableWindow` 后连续失败计数清零。
4. 结束一次运行（`finish`）：仅当已握手且为优雅停用时发 Shutdown RPC；超时或不适用则 `Terminate` 强杀进程树；等待进程退出、关闭连接、在 `DrainTimeout` 内收尽日志协程、关闭会话。
5. 瞬态失败（拉起失败、握手超时、运行期崩溃、探活失败）计入连续失败并退避重启；达到 `MaxConsecutiveFailures` 转 `paused`（`AutoPaused=true`）。永久错误直接转 `failed`。`Stop` / `Pause` 在任何阶段（含退避等待）立即取消并等待运行协程退出。

## 状态转换

| 当前 | 事件 | 之后 |
| --- | --- | --- |
| off / paused / failed / incompatible | `Start` 静态判定通过 | starting（连续失败计数清零） |
| off / paused / failed / incompatible | `Start` 清单损坏 | failed |
| off / paused / failed / incompatible | `Start` 平台或契约不满足 | incompatible（`Incompatible` 为 `platform` / `contract`） |
| starting / active | `Start` | 返回 `ErrAlreadyRunning`，状态不变 |
| starting | 握手通过 | active |
| starting | 瞬态失败（计数未达上限） | starting（`InBackoff=true`，退避后重试，Token 重新生成） |
| starting | 永久错误 | failed |
| active | 进程崩溃 / 连续探活失败 | starting（退避后重启） |
| starting / active | 连续失败达上限 | paused（`AutoPaused=true`） |
| starting / active | `Pause` | paused（`AutoPaused=false`） |
| 任意 | `Stop` | off |
| 任意 | 停用时进程树清理失败 | failed，`Stop` / `Pause` 返回错误；进程树句柄保留，可重试 |
| failed（清理未完成） | `Start` | 先重试清理；仍失败则拒绝拉起（`ErrNotStarted`），不会在旧进程树存活时拉起第二个实例 |

永久错误包括：构建器报错或返回 nil 命令、命令预设了 Stdin / Stdout / Stderr / SysProcAttr、`.venv` 解释器缺失、可执行文件不存在或无权限、握手返回的 `plugin_id` / `plugin_version` / 契约与清单不符、握手被 `UNAUTHENTICATED` 拒绝、supervisor 内部 panic。

## 重要约束

- **契约不兼容 ≠ 平台不兼容**：`Status.Incompatible` 区分二者。平台不兼容是 M1 临时语义，M4 引入独立网关与 capability 后，“非原生平台但 `gateway=true`”将交由 capability 判定，届时需同步修改本文档。
- **不假设 Windows 启动器 PID 等于插件 `os.getpid()`**：venv 的 `python.exe` 是转发器，`Status.LauncherPID` 只是内核直接拉起的子进程。
- **Token 不落日志**：会话 Token 仅经环境变量传给插件；转发的每行输出先脱敏再截断（含跨截断边界的前缀），状态与错误文本不含 Token。每次重启重新生成 Token。插件可控的文本（Health `status_message`、gRPC 错误、Shutdown 错误、握手字段、就绪文件错误）进入日志与 `Status.Reason` 前统一整串脱敏并限制在 1024 字节内（UTF-8 字符边界截断并带截断标记）；被净化的错误保持原始错误链，永久错误 / 停用判定不受影响。
- **日志读取有界**：单行上限 `LogLineMax`（默认 64KB），超长部分截断并继续消费到行尾；按 UTF-8 字符边界截断，不产生非法序列。stdout 与 stderr 各由独立协程并发读取，避免管道写满导致插件阻塞。
- **并发模型**：`ctl` 互斥串行化 `Start` / `Stop` / `Pause`；`mu` 保护状态且不跨阻塞 I/O 持有；每次拉起创建的协程都在清理步骤中被等待，`Stop` 返回时无协程残留。
- **故障隔离**：每个插件有独立 `Supervisor`、会话与协程；运行协程内的 panic 被捕获并转为该插件的 `failed`，不影响其他插件。
- **校验 fail-closed**：握手响应缺字段、版本不可解析或契约缺失都视为不匹配，不当作“空”或“兼容”。

## 失败与兼容行为

- 默认参数：Health 间隔 5s、探活超时取清单值（默认 2s）、连续 3 次失败重启；退避 1s→2s→4s→…，上限 30s；稳定窗口 60s；连续 5 次失败转 `paused`。三个生命周期超时取清单声明且不超过 `manifest.Max*MS`。
- 负数选项在 `New` 阶段报错，不被静默改成默认值。
- 停用时 Shutdown RPC 超时或失败不阻止强杀（有测试覆盖）；`Terminate` 失败时保留 `failed` 状态与错误，**并保留进程树句柄**：再次 `Stop` / `Start` 会真正重试终止，成功后才转 `off` / 继续拉起（经未导出的 `Options.startProc` 注入失败，有测试覆盖）。
- 构造命令（`CommandBuilder`，可能耗时）期间被停用：构造器返回后不创建会话、不拉起进程；`LaunchSpec.Ctx` 在 `Stop` 时取消，供构造器提前放弃。
- `New` 会克隆 `Options.KernelContracts`，调用方之后修改自己的表不影响已创建的 Supervisor。
- 契约不兼容与平台不兼容都在拉起之前判定，不会产生任何子进程或会话目录。
- 仅 Linux / macOS 在 CI 上运行 `-race`；Windows 暂不运行（见仓库验证约定）。

## 验证命令

```sh
go test ./kernel/internal/supervisor/ -count=1
CGO_ENABLED=1 go test -race ./kernel/internal/supervisor/   # Linux / macOS
task lint
task test
```

测试以 `TestHelperProcess` 重入自身作为轻量 mock 插件（经 `CommandBuilder` 注入），全部离线、在 `internal/testsandbox` 沙箱内运行，覆盖六种状态、永久错误不重试、退避中 `Stop`、稳定窗口重置、并发 `StopAll`、双管道不死锁、Token 脱敏（含 Health / RPC / 握手等插件可控文本）、`Terminate` 失败后的 `Stop` / `Start` 重试、构造命令期间 `Stop` 不拉起、非连续 Health 失败不重启与 `KernelContracts` 克隆。
