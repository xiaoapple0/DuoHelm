# 插件进程托管引擎（Plugin Supervisor）

本参考文档描述内核如何把一个插件目录托管成“六状态机 + 受监督的进程”：清单与兼容判定、拉起前静态判定、本机 IPC 与鉴权、握手校验、Health 探活、退避重启、进程树清理、优雅停用与日志转发、内核其他模块按契约调用插件业务接口，以及把它们装配起来的 `duohelm daemon` 入口。它整合 `manifest`（清单与兼容判定）、`proctree`（进程树）、`pluginipc`（本机传输与会话 Token）与 `gen/go/duohelm/plugin/v1`（Lifecycle gRPC），只描述当前已落地的实现。

文档结构：先是职责与源码真相源，接着依次是清单（manifest）、本机 IPC 与鉴权（pluginipc）、进程树清理（proctree）三个构件各自的契约，然后是主运行时路径、超时与退避策略、状态转换、调用插件业务接口、daemon 装配与信号停机、包依赖方向（archtest R6–R8，R11），最后是约束、失败行为与验证命令。

## 职责与边界

- **负责**：
  - 单个插件的生命周期：`Start` / `Stop` / `Pause`，以及 `off / starting / active / paused / failed / incompatible` 六种状态的唯一权威；
  - 拉起前的静态判定，区分“契约不兼容”与“M1 临时的平台不兼容”；
  - 拉起插件环境（默认 `<插件目录>/.venv`，经 `Options.VenvDir` 可指向数据目录里的独立环境）内的 `python -m <entrypoint>`，经一次性会话 Token + 就绪文件完成 Handshake，并校验插件自报的 `plugin_id` / `plugin_version` / `contract_versions`；
  - active 期间的 Health 探活、连续失败重启，以及有界的各类 RPC 超时；
  - 永久错误与瞬态错误的分类、指数退避、稳定窗口、连续失败上限自动暂停；
  - 停用：Shutdown RPC → 超时后 `proctree.Terminate` 强杀整棵进程树 → 清理会话目录；
  - 并发消费插件 stdout / stderr，逐行脱敏会话 Token 后转发到 `log/slog`；
  - `Manager`：一组插件的批量启动 / 并发停用与单插件故障隔离；
  - 内核的其他模块按契约名取得业务连接（见“调用插件业务接口”）。
- **不负责**：
  - 创建或修复插件的环境：**`supervisor` 本身永远不创建环境**，环境里没有可用的解释器时，该插件直接进入 `failed`（默认 `.venv` 的原因里带 `uv sync --frozen` 提示；显式 `VenvDir` 的原因里提示 `duohelm plugin setup` 或 `--auto-setup-venv`），不重试。默认情况下 daemon 也不创建环境，必须由人在启动 daemon 之前准备好（`task py:sync-plugins` 只为仓库内的 `plugins/sim-echo` 准备）；Issue #87 P8.1b 起 daemon 可选带 `--auto-setup-venv`，在拉起每个插件前经根 `internal/pyenv` 在数据目录准备环境（见“daemon 装配与信号停机”），`duohelm plugin setup` 可在 daemon 之外一次性建好；
  - 依赖安装（`uv sync` 等）本身：引擎不内置安装逻辑。环境准备与拉起分离的边界是 `CommandBuilder`——它在进程拉起**之前**被调用，任何环境准备（包括由调用方注入的 `uv sync`）都应放在构建器内或 `Start` 之前，其耗时不计入握手时限；握手时钟从构建器返回、进程被拉起的那一刻才开始；默认构建器只检查环境目录（`LaunchSpec.VenvDir`，空则 `<插件目录>/.venv`）里的解释器是否存在（缺失为永久错误）；daemon 的 `--auto-setup-venv` 正是靠包装 `CommandBuilder` 在这个边界上做环境准备；
  - 业务调用的自动重试、限流、请求排队与默认超时，以及在多个提供同一契约的插件之间选择或自动切换；
  - 插件间通信、插件调用内核的反向通道、Ingress、工具注册与 M4 之后的 capability / 独立网关判定（M1 的平台不兼容只是临时语义）；
  - 持久化状态：状态只存在于内核进程内存，内核重启后从 `off` 开始。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 状态值、`Status` 字段语义、错误哨兵 | [`kernel/internal/supervisor/state.go`](../../kernel/internal/supervisor/state.go) |
| 选项、默认值、超时取值与退避序列 | [`kernel/internal/supervisor/options.go`](../../kernel/internal/supervisor/options.go) |
| `Start` / `Stop` / `Pause` 与静态判定 | [`kernel/internal/supervisor/supervisor.go`](../../kernel/internal/supervisor/supervisor.go) |
| 运行协程：拉起、握手、探活、退避、清理 | [`kernel/internal/supervisor/run.go`](../../kernel/internal/supervisor/run.go) |
| 握手身份与契约校验 | [`kernel/internal/supervisor/handshake.go`](../../kernel/internal/supervisor/handshake.go) |
| 默认命令构建（环境目录的解释器，`VenvDir` 空则 `.venv`） | [`kernel/internal/supervisor/launch.go`](../../kernel/internal/supervisor/launch.go) |
| stdout / stderr 转发与脱敏 | [`kernel/internal/supervisor/logpipe.go`](../../kernel/internal/supervisor/logpipe.go) |
| 多插件管理与按契约查找连接（`Conn` / `WaitConn`） | [`kernel/internal/supervisor/manager.go`](../../kernel/internal/supervisor/manager.go) |
| 业务连接 `PluginConn`：失效、方法与调用选项限制、错误脱敏、流包装 | [`kernel/internal/supervisor/conn.go`](../../kernel/internal/supervisor/conn.go) |
| 清单 Schema、校验与兼容判定（依赖） | [`kernel/internal/manifest`](../../kernel/internal/manifest)：Schema 与默认值见 [`manifest.go`](../../kernel/internal/manifest/manifest.go)，校验规则见 [`validate.go`](../../kernel/internal/manifest/validate.go)，网络端点见 [`network.go`](../../kernel/internal/manifest/network.go) |
| 进程树管理与已知边界（依赖） | [`internal/proctree`](../../internal/proctree)（Issue #85 G0b 起位于根 `internal/`，供网关托管真实插件进程复用）：包注释 [`proctree.go`](../../internal/proctree/proctree.go) 是各平台机制与已知边界的权威描述 |
| 本机传输、环境变量注入契约与会话 Token（依赖） | [`internal/pluginipc`](../../internal/pluginipc)（Issue #85 G0b 起位于根 `internal/`，供网关托管真实插件进程复用）：包注释 [`pluginipc.go`](../../internal/pluginipc/pluginipc.go) 是传输与安全边界的权威描述 |
| `duohelm daemon`：插件发现、装配与信号停机 | [`kernel/cmd/duohelm/daemon.go`](../../kernel/cmd/duohelm/daemon.go)、[`main.go`](../../kernel/cmd/duohelm/main.go) |
| 包依赖方向（R6–R8，R11） | [`kernel/archtest/rules_test.go`](../../kernel/archtest/rules_test.go) 的 `importRules`，规则说明见 [`kernel/archtest/doc.go`](../../kernel/archtest/doc.go) |

## 清单（manifest）

插件目录根下的 `duohelm.toml` 是插件的唯一声明，由 `manifest.Load` 读取并 fail-closed 校验：未知键（含大小写写错）、重复键、缺必填、空串、非法格式、超过 `MaxFileSize` 的文件一律报错并返回 nil 清单，拿到非 nil 清单就意味着通过了全部规则。M1 只实现下列四张表，`[gateway.guard]`、`[requires]`、`[ui]` 出现即按未知键拒绝。字段的精确规则以 `validate.go` 为准，下面只列语义：

| 表 | 键 | 语义 |
| --- | --- | --- |
| `[plugin]` | `id`、`name`、`version` | 反向域名 ID、展示名、SemVer 版本；握手时插件自报的 `plugin_id` / `plugin_version` 必须与之相符 |
| | `kind`、`tier` | `infrastructure`（tier 1 或 2）或 `feature`（tier 2 或 3）；`feature` 不得声明 `secrets` 与 `network`，也不得 `gateway = true` |
| | `contracts` | 插件实现的契约及版本范围（如 `duohelm.plugin.v1 ^1.0`），拉起前与内核契约表比对 |
| | `runtime`、`entrypoint`、`requires-python` | M1 只允许 `python`；`entrypoint` 是受限的 Python 模块名（不是 shell 命令），内核以环境目录（默认 `<插件目录>/.venv`，见 `Options.VenvDir`）的解释器执行 `python -m <entrypoint>` |
| `[platform]` | `native`、`gateway` | 原生支持的平台（`windows` / `macos` / `linux`）与是否可由独立网关承载 |
| `[permissions]` | `network`、`secrets`、`config` | 声明式权限，见下文“Tier 2 白名单只做静态校验” |
| `[timeouts]` | `handshake_ms`、`health_ms`、`shutdown_ms` | 省略取默认，显式写 ≤ 0 或超过上限报错，取值见“超时与退避策略” |

**共享格式校验**：上述格式由 `manifest.ValidatePluginID`（`plugin.id`：反向域名 `^[a-z0-9]+(\.[a-z0-9-]+)+$`，不设长度上限）与 `manifest.ValidateIdentifier`（`permissions.secrets` / `permissions.config` 的单项：`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`，最长 128）导出，供其他包复用；两者都拒绝空串与末尾换行。正则在 `validate.go` 里只保留这一份，`Manifest.Validate` 与重复项检查都调用它们，其他包不得复制正则。重复项检测不属于单项校验，仍留在清单校验内。

**临时语义（M1）**：`platform.native` 不含当前平台一律判 `incompatible（platform）`，即使 `gateway = true`。这是 M1 的临时规则；M4 引入独立网关与 capability 后，“非原生平台但 `gateway = true`”将交由 capability 判定，届时本文与 `SupportsPlatform` 必须一并修改。

### Tier 2 白名单只做静态校验

`permissions.network` 声明插件需要访问的出站端点（`<scheme>://<host>:<port>`，scheme 限 `tcp` / `http` / `https` / `ws` / `wss`），`manifest` 只**静态校验**其格式：拒绝 userinfo、path、通配符、CIDR、未指定地址、带 zone 的 IPv6 与越界端口。M1 **不在运行期拦截**插件的实际出站连接，进程之外没有任何沙箱；因此这份声明目前既不是安全边界，也不能作为“插件只会访问这些地址”的保证。`secrets` 与 `config` 同样只校验标识符格式，内核尚不据此注入或限制任何内容。运行期出站拦截与权限执行属于后续里程碑，落地时本节必须同步修改。

## 本机 IPC 与鉴权（pluginipc）

内核是 gRPC Client，插件是 gRPC Server；M1 只有“内核 → 插件”这一个方向。传输与鉴权的完整契约和安全边界以 `pluginipc.go` 包注释为准，这里只记录监督器依赖的要点：

- **默认传输是回环 TCP**（探针 P1 的结论，已由 M1.6 落地）：插件绑定 `127.0.0.1:0`，把实际端口写入就绪文件；UDS 是已实测的备选，经 `Options.Transport` 选择。传输是明文，不提供机密性与对端身份认证。
- **每次拉起创建一次性会话**：私有目录（POSIX 权限 0700；Windows 上创建时一步设置受保护的 DACL，只有当前用户与 `SYSTEM` 可访问、对子对象可继承，UDS 文件与就绪文件靠继承获得同样的隔离，校验实际生效的 DACL 只允许当前用户、`SYSTEM` 与 `Administrators`，过宽返回 `ErrUnsafeDir`，不自动修改；判定口径见 [`internal/winacl`](../../internal/winacl/winacl.go)）、`crypto/rand` 生成的 256-bit 会话 Token 与就绪文件路径，经环境变量 `DUOHELM_PLUGIN_TRANSPORT`、`DUOHELM_PLUGIN_ENDPOINT`、`DUOHELM_READY_FILE`、`DUOHELM_SESSION_TOKEN` 注入插件。每次重启都轮换 Token，旧 Token 随即作废。
- **鉴权完全依赖会话 Token**：回环端口同机任何进程都能连，插件侧拦截器拒绝缺失或错误的 Token（`UNAUTHENTICATED`），内核侧握手被它拒绝按永久错误处理。端点在拨号前经严格校验（TCP 必须严格是 `127.0.0.1:<端口>`），校验失败不会发出任何数据，包括 Token。
- **Token 不落日志与错误**：见下文“重要约束”。服务端被强杀后 socket 与就绪文件会残留，内核在每次运行结束时关闭会话以删除整个私有目录，不依赖插件清理。

## 进程树清理（proctree）

监督器只经 `proctree.Start` / `Terminate` / `Wait` 拉起与收尾插件，各平台机制与保证范围以 `proctree.go` 包注释为准：Windows 用 Job Object（`KILL_ON_JOB_CLOSE`，不设 `BREAKAWAY_OK`），Linux / macOS 用独立进程组加由内核自身二进制重入的 watchdog，内核崩溃或被强杀后由它们清理整树。

Windows 上读写 Job 信息只能经 `setJobInfo` / `queryJobInfo`：它们在系统调用期间用 `runtime.Pinner` 固定缓冲区。直接把栈变量地址转成 `uintptr` 传给 `x/sys/windows` 时，栈增长会让系统读写旧栈，查询返回成功但结果全零，`Terminate` 可能据此误判 Job 已清空（Issue #175）。`internal/proctree/guard_test.go` 禁止该包在这两个封装之外直接使用 `x/sys/windows` 的 `SetInformationJobObject` / `QueryInformationJobObject`，并检查封装固定的就是传入的缓冲区；经 `LazyProc.Call` 的调用不在检查范围内。

**已知边界**（不夸大保证；细节与证据见包注释与 `probes/p2-process-tree`）：

- POSIX 的进程组是协作式边界：插件的子孙主动 `setsid()` / `setpgid(0, 0)` 脱离进程组后，正常停用和内核被强杀后都无法清理它们；保护依赖“子孙不得脱离进程组”的 SDK 约定。Windows 的 Job 不受此限。
- POSIX 存在一个极窄的 arm 窗口（内核恰好在插件 fork 之后、watchdog 武装之前崩溃，树会残留）；pgid 理论上可能被无关进程组复用，实现只在进程组仍有成员时才发信号。
- Windows 没有可靠的“只通知整树”的优雅信号：优雅退出只靠应用层 Shutdown RPC，之后（或超时）`TerminateJobObject` 立即清理子孙，孙进程得不到优雅退出的机会。
- Windows 上 venv 的 `python.exe` 是转发器，`Status.LauncherPID` 不等于插件里 `os.getpid()`，两层都在同一个 Job 内统一回收。
- 本机制不是沙箱：不限制网络、文件与资源。

## 主运行时路径

1. `Start`：`manifest.Load` → `SupportsPlatform` → `CheckCompatibility`，三者任一失败都在**拉起进程之前**落到终态并返回包装了 `ErrNotStarted` 的错误；通过后进入 `starting` 并启动运行协程，立即返回。
2. 每次尝试（`attempt`）：创建 `pluginipc.Session`（轮换的一次性 Token）→ `CommandBuilder` 构建命令（默认 `cmd.Dir=pluginDir`，环境目录 `VenvDir`（空则 `.venv`）的 python `-m <entrypoint>`；子进程环境经 `pluginipc.InterpreterEnv` 强制 `PYTHONUNBUFFERED=1`、`PYTHONUTF8=1` 与 `PYTHONDONTWRITEBYTECODE=1`，后者让安装目录保持只读、不破坏 macOS `.app` 签名封印，Issue #151 U0，与网关 host 共用同一处）→ `proctree.Start`（以 `context.Background()` 启动，使 `Stop` 能先走优雅关闭）→ 并发消费两条管道 → 等待就绪文件 → 建连 → `Handshake` 并校验。握手时限从 `CommandBuilder` 返回、进程拉起之后起算（环境准备不计入），覆盖就绪等待、建连与 RPC。
3. 握手通过进入 `active`（业务连接与该状态在同一次持锁更新里写入）：按 `HealthInterval` 周期 `Health`，连续 `HealthFailureThreshold` 次失败或进程退出即结束本次运行；持续 active 满 `StableWindow` 后连续失败计数清零。
4. 结束一次运行：探活循环一返回（停用、进程退出、探活失败或 panic）就**先让业务连接失效，再做任何清理**，顺序是 连接失效 → Shutdown RPC（仅优雅停用）→ `Terminate` → 关闭底层连接 → 收尽日志与关闭会话。Shutdown RPC 仅当已握手且为优雅停用时发送；超时或不适用则 `Terminate` 强杀进程树；等待进程退出、关闭连接、在 `DrainTimeout` 内收尽日志协程、关闭会话。失效必须排在 Shutdown RPC 之前：Python SDK 在宽限期内等进行中的调用结束，挂着推送流时每次停用都会等满宽限期。
5. 瞬态失败（拉起失败、握手超时、运行期崩溃、探活失败）计入连续失败并退避重启；达到 `MaxConsecutiveFailures` 转 `paused`（`AutoPaused=true`）。永久错误直接转 `failed`。`Stop` / `Pause` 在任何阶段（含退避等待）立即取消并等待运行协程退出。

## 超时与退避策略

默认值与取值上限的真相源是 [`options.go`](../../kernel/internal/supervisor/options.go) 与 [`manifest.go`](../../kernel/internal/manifest/manifest.go)，下面是它们的语义摘要：

| 项 | 取值 | 说明 |
| --- | --- | --- |
| 握手时限 | 清单 `handshake_ms`，默认 5s，上限 30s | 从 `CommandBuilder` 返回、进程被拉起起算，覆盖就绪文件等待、建连与 Handshake RPC；环境准备不计入。超时是瞬态错误，计入连续失败并退避重试 |
| Health 探活 | 间隔 5s；单次超时取清单 `health_ms`（默认 2s，上限 10s）；连续 3 次失败视为不健康并重启 | 非连续的失败不触发重启 |
| 停用时限 | 清单 `shutdown_ms`，默认 5s，上限 30s | Shutdown RPC 与优雅等待的上限；超时或失败不阻止强杀整棵进程树 |
| 退避 | 1s 起每次翻倍，上限 30s | 两次尝试之间的等待也算 `starting`（`InBackoff = true`）；`Stop` / `Pause` 可随时打断 |
| 稳定窗口 | 60s | 持续 `active` 满窗口后连续失败计数清零 |
| 连续失败上限 | 5 次 | 达到上限转 `paused`（`AutoPaused = true`），等待人工 `Start` |
| 日志收尾 | `DrainTimeout` 2s | 进程树清理后等待 stdout / stderr 读取协程退出的上限 |

瞬态错误（拉起失败、握手超时、运行期崩溃、探活失败）退避重试；永久错误（见“状态转换”末尾的清单）不重试，直接 `failed`。`daemon` 不覆盖这些默认值（它只经 `KernelVersion` 等选项装配），测试经 `Options` 缩短时限。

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

永久错误包括：构建器报错或返回 nil 命令、命令预设了 Stdin / Stdout / Stderr / SysProcAttr、环境目录的解释器缺失、可执行文件不存在或无权限、握手返回的 `plugin_id` / `plugin_version` / 契约与清单不符、握手被 `UNAUTHENTICATED` 拒绝、supervisor 内部 panic。

### 状态变化回调（`Options.OnStateChange`）

`Options.OnStateChange func(pluginID string, from, to State, reason string)` 是可选的订阅点，把上表的每一次状态转换交给调用方（`duohelm daemon` 在其中接事件总线与审计，见“daemon 装配与信号停机”；supervisor 本身不依赖它们）。为空时行为与没有这个选项完全一致。真相源是 [`options.go`](../../kernel/internal/supervisor/options.go) 的字段注释与 [`supervisor.go`](../../kernel/internal/supervisor/supervisor.go) 的 `update` / `notify`。

- **只在状态值真正变化后触发**：所有状态变化都经同一个 `update`，`from` 是变化前的状态、`to` 是变化后的状态，`reason` 是变化后的 `Status.Reason`（已脱敏并限长，不含会话 Token）。同一状态内的字段更新不触发：退避中的 starting → starting（`InBackoff`、`BackoffDelay`）、`LauncherPID`、稳定窗口到期清零连续失败计数都没有回调；初始的 `off` 不算一次变化，所以新建的 Supervisor 在第一次 `Start` 之前没有任何回调。
- **`pluginID` 取变化后的 `Status.PluginID`**：清单读取或解析失败时（`Start` 里的 `reject(StateFailed, …)` 路径）清单没有 ID，`pluginID` 是**空串**，`to` 是 `failed`；此后清单修复、再次 `Start` 的 `failed → starting` 起 `pluginID` 即为清单里的 ID。平台 / 契约不兼容已读出清单，`pluginID` 非空。回调**不另传插件目录**：每个 Supervisor 只托管一个 `PluginDir`，调用方在构造时就知道它，用闭包捕获即可。
- **锁与调用线程**：回调**不持有保护状态的 `mu`**，因此回调里可以安全调用 `Status` / `WaitFor`。但它是同步调用的：`Start` / `Stop` / `Pause` 触发的变化在它们持有的 `ctl` 之下、运行协程触发的变化（握手通过转 active、崩溃重启、转 failed / paused）在运行协程里，而 `Stop` / `Pause` 会等待运行协程退出。所以回调必须快速返回（需要耗时处理就只把事件交给自己的队列），**不得调用 `Start` / `Stop` / `Pause`**（会死锁），也不得调用会等待状态变化的 `Manager.WaitConn`（不阻塞的 `Manager.Conn` 可以）。
- **串行且有序**：同一个 Supervisor 的回调不会并发，也不会乱序，`from` 恒等于上一次回调的 `to`（所有状态变化要么在 `ctl` 之下发生，要么发生在 `ctl` 持有者正在等待的运行协程里，同一时刻只有一个写入者）。不同 Supervisor 之间互不保证顺序。
- **panic 隔离**：回调的 panic 在 `notify` 里被捕获并记一条错误日志，不影响状态机、插件托管与其他插件；运行协程内部 panic 转 failed 的恢复路径里回调再 panic 也不会让进程崩溃。

本回调属于 M2.8a：supervisor 内没有事件总线与审计的调用，那两者只在 `kernel/cmd/duohelm` 里通过它接入（M2.8b，见下一节）。

## 调用插件业务接口

内核的其他模块经 `Manager` 按契约名（如 `duohelm.echo.v1`）取得连接，直接交给生成的 gRPC 客户端使用。非测试使用方是 daemon 装配的三个：历史行情入口（经 `Conn` 取 `duohelm.marketdata.history.v1` 的连接，入口的调用方是交易日历、名单服务与历史更新）、盘中行情服务与当天 K 线补缺（二者都经 `WaitConn` 取 `duohelm.marketdata.realtime.v1` 的连接：前者打开订阅流，后者查询当天 1 分钟线），见 [行情契约与基础类型](marketdata.md)。真相源是 [`manager.go`](../../kernel/internal/supervisor/manager.go) 与 [`conn.go`](../../kernel/internal/supervisor/conn.go)。

```go
func (m *Manager) Conn(contract string) (*PluginConn, error)                           // 立即返回
func (m *Manager) WaitConn(ctx context.Context, contract string) (*PluginConn, error) // 等到可用或 ctx 结束

func (c *PluginConn) PluginID() string      // 清单 ID，不是 Manager 里的登记名
func (c *PluginConn) Done() <-chan struct{} // 失效时关闭
func (c *PluginConn) Err() error            // 有效时 nil，失效后 ErrPluginUnavailable
```

**哪些插件算已启用**：状态是 `starting`（含退避）或 `active`，并且本次启动所用清单声明了该契约。`off` / `paused` / `failed` / `incompatible` 不参与；握手时插件多报的契约不算。两个已启用插件声明同一契约就算冲突，即使只有一个是 `active`（否则一个插件短暂重启时调用方会被悄悄切到另一个）；已经取得的连接不因后来的冲突失效。

**错误**（均可用 `errors.Is` 判断）：

| 错误 | 含义 | `WaitConn` 的处理 |
| --- | --- | --- |
| `ErrNoProvider` | 没有已启用的插件提供该契约 | 继续等 |
| `ErrPluginUnavailable` | 插件已启用但此刻不能用（启动中、退避中、正在停用或重启），也用于已失效的旧连接 | 继续等 |
| `ErrAmbiguousProvider` | 多个已启用插件声明同一契约，文本按登记名排序列出 | 立即返回 |
| `ErrContractNotCallable` | 契约名为空或是 `duohelm.plugin.v1`；或经连接调用了不属于该契约的方法 | 立即返回 |

`WaitConn` 因 ctx 结束返回时，错误同时满足 `ctx.Err()` 与最后一次的不可用原因；ctx 已结束时不返回连接。它不得在 `OnStateChange` 里调用。

**连接的生效与失效**：一个 `PluginConn` 绑定一次拉起和一份契约。插件停用、重启或崩溃被发现后连接永久失效，进行中的请求与流随之结束；新的连接用 `WaitConn` 取。失效不改 `Status`、不触发 `OnStateChange`。

**调用限制**：

- 方法名必须是 `/<契约名>.<服务名>/<方法名>`（服务名与方法名不含点），所以业务连接调不了插件的 `Shutdown`。
- 只接受这几种 `grpc.CallOption`：`StaticMethod`、`Header`、`Trailer`、`MaxCallRecvMsgSize`、`MaxCallSendMsgSize`、`WaitForReady`。其他（含 nil 和自定义类型）在发请求前以 `InvalidArgument` 拒绝，文本只写类型名。带回调的选项里，`OnFinish` 会拿到未脱敏的底层错误，`PerRPCCredentials` 会拿到带 Token 的请求 ctx；用白名单使 grpc 新增的选项默认被拒绝。
- 不设默认超时，不自动重试（上层要按请求次数限流）。

**流**：`Context()` 返回的是调用方 ctx 加上连接有效期约束的那条 ctx，**不是底层流的 ctx**，所以出站元数据里没有鉴权头，调用方自己放的元数据仍在。流在读到结束或错误（含 `Header` / `SendMsg` 返回的非 `io.EOF` 错误）、非服务端流的唯一响应读完、调用方取消 ctx、连接失效时释放资源，之后这条 ctx 处于已取消状态。`SendMsg` 返回 `io.EOF` 时不释放，仍要靠 `RecvMsg` 取真实错误。

**错误转换与脱敏**：一元调用和流的方法返回错误前统一按会话 Token 脱敏并限长 1024 字节，重建为同错误码的 status 错误，原错误链与 status details 不透传（需要结构化信息的契约应放在响应消息里）；`io.EOF` 原样返回。连接失效、调用方 ctx 仍有效且错误码为 `Canceled` / `Unavailable` 时，错误满足 `errors.Is(err, ErrPluginUnavailable)` 且错误码是 `Unavailable`；调用方自己取消或超时保持 `Canceled` / `DeadlineExceeded`。

**调用方约定**：

- **响应消息和响应元数据原样透传、不脱敏**。插件如果主动回显 Token，这里不拦截，调用方不得把它们整条写入日志。
- 进程刚崩溃、托管层还没发现时，调用得到普通的 `Unavailable`，此时 `Done` 尚未关闭，`Conn` 可能仍返回同一条连接。收到 `Unavailable` 后应先等 `Done` 或自己的退避时间，再调用 `WaitConn`，不能立即循环重试。
- Python SDK 默认只有 16 个工作线程，每条长推送流一直占用一个，Health 也要用；契约和插件要控制同时存在的长流数量。

## 网关侧的最小插件宿主（gateway/internal/host，Issue #85 G2e）

独立网关（`duohelm-gateway serve --plugin-dir <插件目录>`）需要在没有内核的主机上托管真实插件进程。`kernel/internal/supervisor` 与 `kernel/internal/manifest` 受 archtest R2 约束网关不得导入，所以网关复用的只是已下沉到根 `internal/` 的两个原语（`pluginipc`、`proctree`），宿主本身是 [`gateway/internal/host`](../../gateway/internal/host) 里一份**最小实现**，不是 supervisor 的复制：

- **复用的契约不变**：会话私有目录、一次性会话 Token、环境变量注入、就绪文件、回环 TCP 与 Token 鉴权拦截器（见上文“本机 IPC 与鉴权”）；`proctree` 的进程树清理与已知边界（见“进程树清理”）。宿主以 `cmd.Dir = 插件目录` 拉起 `<插件目录>/.venv` 内的解释器 `python -m <entrypoint>`（子进程环境与 supervisor 共用 `pluginipc.InterpreterEnv`，含 `PYTHONDONTWRITEBYTECODE=1`），`.venv` 必须由人预先 `uv sync --frozen` 准备好，缺失返回 `host.ErrVenvMissing`（提示准备命令），不创建环境、不联网。
- **清单只解析所需字段**：`plugin.id` / `version` / `runtime`（只允许 `python`）/ `entrypoint`（与 `manifest` 同一受限模块名格式，不得是命令行参数）/ `contracts`（只支持 `^M.m` 范围）；缺失或非法一律拒绝，清单必须是不超过 1 MiB 的普通文件（符号链接被拒绝）。宿主不读取的键（`permissions`、`timeouts` 等）被忽略，其完整校验仍属内核清单层，网关侧不对其作任何承诺；宿主也不做平台兼容判定。
- **握手校验同口径**：`plugin_id`、`plugin_version` 必须与清单逐字相等，`contract_version` 必须是主生命周期契约，清单声明的每份契约都必须被网关登记（目前 `duohelm.plugin.v1` 与 `duohelm.echo.v1`，均 1.0）且插件报告的版本大版本相符、次版本不低于需求；握手后还要一次就绪的 Health 才算启动成功。启动失败（任一环节）返回的错误已脱敏 Token，且没有进程、会话目录或连接残留。
- **与 supervisor 的差异**：没有六状态机、退避重启与自动暂停——`Host` 只有 Starting / Active / Failed / Stopped；运行期进程退出或连续 3 次 Health 失败转 Failed 并回收进程树，之后 `Conn` 返回错误（转发层对内核只报告固定的 `Unavailable`），**不自动重启**，恢复需重启网关。停机顺序同 supervisor：Shutdown RPC → `proctree.Terminate` 强杀整棵树 → 关闭连接 → 收尽日志 → 删除会话目录。
- **强杀网关**：网关进程被强杀时没有收尾代码可跑，插件进程树靠 `proctree` 的 OS 机制回收（Windows Job Object 随句柄关闭、POSIX watchdog 在管道 EOF 后杀整个进程组），保证范围与已知边界同上文，宿主不夸大；会话私有目录因此会残留在运行时目录里（里面的 Token 随插件进程一同失效，下次启动不复用）。
- **验证**：`gateway/internal/host` 的单测用 Go 测试二进制重入的替身插件覆盖握手错配、崩溃、探活失败、Shutdown 被忽略、孙进程回收与 Token 脱敏；真实 `plugins/sim-echo` 的 Echo / EchoStream 与“强杀网关后无残留插件进程”在 `e2e_simecho_test.go`，经 mTLS 的整条链路在 `gateway/cmd/duohelm-gateway/serve_host_test.go`（需要先 `task py:sync-plugins`，缺 `.venv` 时测试失败而不是跳过）。

## daemon 装配与信号停机

`duohelm daemon --plugins-dir <目录> [--runtime-dir <目录>] [--data-dir <目录>] [--secrets-backend none|keyring|file] [--secrets-passphrase-file <路径> | --secrets-deferred-unlock] [--api=false] [--auto-setup-venv [--uv-bin <路径>] [--wheel-dir <目录>] [--python-dir <目录>] [--offline-venv]]` 把上面的构件与 M2 的本地基础设施（`store`、`audit`、`secrets`、`eventbus`、`scheduler`）装配起来，M3.3 起还装配全局急停与控制 API（装配顺序、`plugins.disabled`、`--api=false` 与停机顺序见 [控制 API](control-api.md) 的“daemon 中的装配（M3.3）”，下面的启动顺序是 M2 的基线，M3.3 在其中插入 `halt.Open`、停用列表读取与最后的控制 API）；M3.4a 起命令行入口由 `kernel/cli`（cobra）解析，`daemon` 的参数解析与行为保持不变（见 [CLI 与 TUI](cli-tui.md)），`duohelm --version` 的行为不变；`duohelm tui` 自 M3.5a 起由 `kernel/cmd/duohelm` 注入 `kernel/tui.Run`。装配与停机逻辑的真相源是 [`daemon.go`](../../kernel/cmd/duohelm/daemon.go) 的 `runDaemon`，`plugin.state` 的落地在 [`pluginstate.go`](../../kernel/cmd/duohelm/pluginstate.go)。

- **参数**：`--plugins-dir` 必填；`--runtime-dir` 可选，省略取系统临时目录；`--data-dir` 可选，省略取 `<os.UserConfigDir()>/duohelm`（取舍见 [storage.md](storage.md) 的“数据目录”）。`--runtime-dir` 与 `--data-dir` 显式给空白值都是用法错误。`--secrets-backend` 取 `none`（默认，M2 没有任何消费者，默认不触碰系统密钥库）、`keyring` 或 `file`（区分大小写，空值与未知值是用法错误）；`file` 必须同时给非空白的 `--secrets-passphrase-file`，密钥文件是 `<数据目录>/secrets.enc`；`none` / `keyring` 下给了口令文件也是用法错误（不静默忽略）。`--secrets-deferred-unlock`（Issue #86 R2c）让 `file` 后端以锁定态启动、不读口令文件，只在 `--secrets-backend file` 且没有 `--secrets-passphrase-file` 时允许，其余组合（含 `file` 两者都不给、两者同时给）都是用法错误；`kernel.start` 审计带 `keyring_locked` / `keyring_deferred_unlock`，锁态变化写 `secrets.lock_state` 审计并发布同名事件，契约见 [密钥库](secrets.md) 的“锁定态启动与内存解锁”。未知参数、多余的位置参数、缺 `--plugins-dir` 同为用法错误（退出码 2，stdout 为空）；目录不存在或不是目录是运行期错误（退出码 1）。插件目录与 runtime 目录转成绝对路径，因为插件以 `cmd.Dir = 插件目录` 拉起，相对路径会被再解析一次。
- **插件发现**：`--plugins-dir` 的**直接子目录**（符号链接按目标判断），名字以 `.` 开头的跳过；含 `duohelm.toml` 的才是插件（按 `Lstat` 判断“存在”：符号链接清单，包括悬空链接，也算存在，由 `manifest.Load` 拒绝后让该插件进入 `failed`，不被当作非插件目录静默跳过），没有清单的子目录记一条警告后忽略，读取清单状态失败（权限等）是启动错误，不当作“没有”。两个目录声明了同一个插件 ID 是启动错误（状态、配置与密钥都按 ID 区分，二义性必须在启动前拒绝）。清单本身损坏**不**在发现阶段拒绝：该插件在 `Start` 时进入 `failed`，不影响其他插件。目录为空时记警告并空转，直到收到停止信号。Manager 以目录名登记插件（目录内唯一，且清单损坏的插件也有稳定名字）。目录与发现的校验发生在打开数据目录**之前**：这类错误不会创建数据目录或写任何审计。
- **启动顺序**（任一步失败：打印明确错误、释放已获取的资源、非零退出码退出）：
  1. `store.Open`：数据目录、单实例锁与迁移；同一数据目录的第二个实例在这里得到 `store.ErrLocked`，进程退出码为 4（`apistate.ExitDataDirLocked`，其他运行期失败仍是 1）；
  2. `audit.Verify`：链校验失败即**拒绝启动**（Fail-Closed），错误文本带第一个出错的 `seq`，也满足 `errors.Is(err, audit.ErrChainInvalid)`；
     链校验通过后接着经 `store.OpenMarket` 打开行情库 `marketdata.db` 并迁移：失败同样拒绝启动，错误带 `marketdata.db`，此时**还没有写 `kernel.start`**（见 [本地存储](storage.md)）；
  3. 按 `--secrets-backend` 打开密钥库（`none` 跳过，daemon 不读取任何条目）：口令错误、文件损坏、系统密钥库不可用都在这里失败，此时**还没有写 `kernel.start`**；
  4. 先经 `runver.Record` 比较上次启动的版本（Issue #87 P8.2c，契约见 [storage.md](storage.md) 的“内核版本记录”）：第一次启动只记录，版本变化时在同一写事务里更新记录并写审计 `kernel.updated`（payload 含 `from_version`、`to_version`），记录行损坏或审计写入失败都使启动失败；然后写审计 `kernel.start`（actor `kernel`）：`payload` 含 `version`（内核版本）、`schema_version`（数据库已应用的最高迁移版本，读取失败即启动失败，不当作 0）、`keyring_backend`（`none` / `keyring` / `file`；键名刻意不含 `secret` 等脱敏子串，值是后端名本身而不是 `[REDACTED]`）；
  5. 创建事件总线与唯一的历史行情入口（`history.Client`，见 [行情契约与基础类型](marketdata.md)），打开名单服务（`universe.Open`，只读本地；自选名单的配置值不合法或行情库读取失败即拒绝启动），打开交易日历（`calendar.Open`，只读本地行情库、不联网，见 [行情契约与基础类型](marketdata.md) 的“交易日历”），创建历史行情更新任务、注册它的 handler 并用 `scheduler.Store.Ensure` 登记（见 [行情契约与基础类型](marketdata.md) 的“历史更新任务”），启动调度器（日历为上述交易日历；M2 用默认 `Gate`，M3.3 起为急停控制器）；
  6. 启动插件托管（`Manager.StartAll`；个别插件启动失败只记日志，不致命），之后启动交易日历的更新协程（`calendar.Start`，内容变化时调用 `Engine.Reload`）与名单服务的成分股刷新协程（`universe.Start`），以及盘中行情服务（`intraday.Service.Start`，只启动协程、不等行情）与当天 K 线补缺（`backfill.Service.Start`，只启动协程）。
- **默认不自动创建环境**：不带 `--auto-setup-venv` 时 daemon 不执行 `uv sync`，只用插件目录里人预先准备好的 `.venv`，缺环境的插件直接 `failed`（见“职责与边界”），其余插件照常运行，daemon 也不因此退出。这是默认值，M1–M3 的离线端到端行为不变。
- **`--auto-setup-venv`（Issue #87 P8.1b，默认关闭）**：真相源是 [`venvsetup.go`](../../kernel/cmd/duohelm/venvsetup.go)。`--uv-bin <路径>`（省略时依次找 `duohelm` 同目录随附的 `uv`、`PATH`）、`--wheel-dir <目录>`（本地 wheel，必须是已存在的目录，否则启动前即报运行期错误、不创建数据目录）、`--offline-venv`（uv 以 `--offline --no-index` 运行）只在开启它时有意义，单独给出、或显式给空白值都是用法错误（不静默忽略）。开启后 daemon **不在启动阶段同步建环境**（`uv sync` 可能耗时数分钟，会推迟控制 API 就绪），而是包装每个插件的 `CommandBuilder`：每次拉起尝试在构造命令前调用 `pyenv.EnsureEnv`（环境放 `<数据目录>/venvs/<plugin_id>-<uv.lock 哈希前 12 位>`，该环境属于另一份程序时末尾加内置 Python 目录的哈希；程序目录移动或内置 Python 换版本后自动重建，见 [打包、uv 引导与自动更新](packaging-update.md)；插件目录不写任何文件），成功后把环境目录经 `LaunchSpec.VenvDir` 交给默认构造器。因此：用户停用（`plugins.disabled`）的插件不会建环境；耗时的同步发生在该插件自己的运行协程里（状态是 `starting`），不计入握手时限，`Stop` / `Pause` 经 `LaunchSpec.Ctx` 取消它；已就绪的环境由完成标记幂等跳过，崩溃退避重启不会反复同步；失败（找不到 `uv`、缺 `uv.lock`、`uv` 非零退出、超时）是永久错误，该插件进入 `failed` 且原因以“自动准备插件环境”开头并带 uv 的输出尾部，**只影响它自己**，人修好后再 `start` 会重新准备。uv 定位成功后缓存、失败不缓存。`duohelm plugin setup`（见 [CLI 与 TUI](cli-tui.md)）使用同一环境目录口径，可在 daemon 之外预先建好。已知边界：跨进程（daemon 与 CLI 同时准备同一插件）没有文件锁，见 [`internal/pyenv`](../../internal/pyenv/pyenv.go) 包注释；**随包内置 Python（Issue #87 P8.3a-1，门禁 PY_RUNTIME）**：`--python-dir <目录>`（同样只在开启 `--auto-setup-venv` 时有意义，必须是已存在的目录，显式给空白值是用法错误）把随包内置的 python-build-standalone 目录交给 `pyenv.Options.PythonDir`，并同时设置 `Options.ManagedPythonOnly`：此时 `pyenv` 要求 `PythonDir` 非空且存在，并向 uv 追加 `UV_PYTHON_DOWNLOADS=never` 与 `UV_PYTHON_PREFERENCE=only-managed`（离线模式本来就追加前者），uv 因此只用该目录里的受管 Python，不使用系统 Python、不联网下载；省略 `--python-dir` 时 `PythonDir` 仍取 pyenv 默认值 `<数据目录>/python`（可联网下载）。`pyenv` 会剔除继承来的 `UV_*`，所以内置 Python 必须经这个显式参数传入，不能靠环境变量。`duohelm plugin setup --python-dir` 口径相同。随包布局与构建见 [packaging/README.md](../../packaging/README.md)；环境准备、随包 uv 与内置 Python、`PKG_DEPS` 与 `PY_RUNTIME` 门禁的定案、更新与三平台实测结论统一见 [打包、uv 引导与自动更新](packaging-update.md)。
- **`plugin.state`：事件与审计**：daemon 为每个插件目录构造 `OnStateChange` 闭包，捕获目录名 `filepath.Base(PluginDir)`。每次状态变化先写审计 `plugin.state`、再向事件总线发布 `plugin.state`（Payload 为 `PluginStateEvent`）：`pluginID` 非空时 audit `actor = "plugin:<id>"`，**为空（清单读不出）时 `actor = "kernel"`**；两种情况的审计 `payload` 都含 `plugin_id`（可为空串）、`plugin_dir`（目录名）、`from`、`to`、`reason`。回调约定不得做阻塞 I/O，而写审计是带 fsync 的 SQLite 写事务，所以回调只把事件放进一个无界、先进先出的内存队列（`push` 不阻塞、不丢弃），由一个后台协程依次“写审计 → 发布事件”，因此同一插件的审计与事件顺序与回调顺序一致。写审计失败只记错误日志（不影响插件托管），事件照常发布。队列在停用全部插件之后排空并关闭，保证每条 `plugin.state` 审计都先于 `kernel.stop`。
- **信号停机**（Issue #87 P8.0 起另有控制 API 的 `Shutdown` RPC：它取消同一个 daemon 上下文，走完全相同的停机路径，覆盖 Windows 上 `DETACHED_PROCESS` 拉起、收不到信号的 daemon，见 [控制 API](control-api.md) 的“有序停机”）：`SIGINT` / `SIGTERM` 经 `signal.NotifyContext` 转成上下文取消（Windows 上 Ctrl+C / Ctrl+Break 对应 `os.Interrupt`，控制台关闭、注销与关机事件对应 `SIGTERM`）。取消后按相反顺序停机：先关闭当天 K 线补缺（取消进行中的查询，必须早于停用插件）、盘中行情服务（写入已走完的 K 线，必须早于停用插件）、历史行情更新任务（取消正在进行的运行并等它返回）、交易日历服务（取消取数并等更新协程退出）与名单服务（取消取数并等刷新协程退出）、再关闭历史行情入口（取消进行中的历史行情调用并等它结束），然后 `Manager.StopAll` **并发**停用全部插件（总耗时取决于最慢的一个，每个插件依次经 Shutdown RPC → 超时后强杀整棵进程树 → 清理会话目录）→ 排空 `plugin.state` 队列 → `scheduler.Stop` → 关闭事件总线 → 写审计 `kernel.stop`（`payload.reason` 为 `shutdown`）→ 关闭密钥库 → 关闭 `store`（依次关闭行情库、主库，再释放单实例锁）。停机时 ctx 已被取消，收尾写入与 `scheduler.Stop` 用脱离取消的上下文：`scheduler.Stop` 与 `kernel.stop` 共用一个 30 秒的上限，这 30 秒在**插件停用（`StopAll`，单个插件的 Shutdown 时限本身就可达 30 秒）与 `plugin.state` 队列排空都结束之后**才开始计时，慢停的插件不会耗尽它（`TestDaemonShutdownBudgetStartsAfterPluginsStopped` 锁定）；每条 `plugin.state` 审计单独限时 10 秒（超时只记错误日志、继续处理下一条），所以排空的最坏耗时是“排队条数 × 10 秒”，正常情况下是几次本地 SQLite 写入。某一步失败**不跳过后面的步骤**，错误合并后返回（退出码 1）；信号处理在 `run` 返回前一直保持注册，停机过程中再来的信号只是重复取消，不会打断有序停用。
- **启动中途失败**：`kernel.start` 已写入之后的失败（如创建 Supervisor 出错）走同一套收尾，并以 `payload.reason = "startup_failed"` 写 `kernel.stop`；`kernel.start` 之前的失败不写 `kernel.start` / `kernel.stop`（版本变化时先于 `kernel.start` 写入的 `kernel.updated` 已提交，之后若 `kernel.start` 写入失败，这条审计会留在链上而没有对应的 `kernel.stop`，下次启动不再重复写它）。所有失败路径都关闭 `store`，数据目录的锁随之释放。
- **进程树只经 supervisor**：`kernel/cmd/duohelm` 不直接依赖 `proctree`；`proctree` 的 watchdog 重入由链接进二进制的 `init` 钩子完成。
- **未覆盖**：内核被强杀（SIGKILL / `TerminateProcess`）时没有优雅停机，也不会写 `kernel.stop`，由 `proctree` 的 Job / watchdog 清理进程树、操作系统释放锁；Windows 无法向自身进程发送真实信号，因此信号到上下文取消的映射只在 Linux / macOS 的测试里用真实信号覆盖，Windows 的停机路径经注入的上下文覆盖；真实系统密钥库（`--secrets-backend keyring`）不在默认测试里触碰，daemon 层只用注入的打开函数验证“后端映射、不可用时拒绝启动、停机时关闭”。

## 包依赖方向（archtest R6–R8，R11）

运行时层的单向依赖由 [`kernel/archtest`](../../kernel/archtest) 机械锁定（每条规则都有会真正失败的反例测试，规则表见 `rules_test.go` 的 `importRules`）：

| 规则 | 约束 |
| --- | --- |
| R6 | `manifest` 不得（直接或间接）依赖 `supervisor`、`internal/proctree`、`internal/pluginipc`：清单解析层不得依赖运行时层 |
| R7 | `internal/proctree` 与 `internal/pluginipc` 互不依赖，且都不得依赖 `supervisor`：两个底层原语只在 `supervisor` 汇合。下沉到根 `internal/` 后它们同时受 R3（根 `internal` 不得依赖 `kernel`、`gateway`）约束，R7 对 `supervisor` 方向的约束与 R3 重叠，保留以便规则表仍逐项写明运行时层边界 |
| R8 | 除 `supervisor`（及 `internal/proctree` 自己）外，`kernel/internal` 与根 `internal` 下的包不得**直接**依赖 `proctree`：进程树管理统一收口在 `supervisor`（`proctree` 下沉到根 `internal` 后，来源范围随之纳入根 `internal`，保持“除 `supervisor` 外无人可直接依赖”的不变量；`gateway` 托管真实插件需要直接使用它——目前唯一的调用方是 `gateway/internal/host`（Issue #85 G2e，网关侧最小插件宿主：只解析清单所需字段，不复制 supervisor 的六状态机与退避重启），其约束由 R29 与 R30 给出：网关内只有 `gateway/internal/host` 可以直接依赖 `proctree` 与 `pluginipc`，见 [跨机网关](gateway.md)）。只检查直接 import，经 `supervisor` 间接依赖是合法的；`kernel/cmd` 不在 R8 范围内 |
| R11 | `supervisor`、`internal/proctree`、`internal/pluginipc`、`manifest` 不得依赖任何 M2 基础设施包（`store`、`audit`、`config`、`secrets`、`eventbus`、`scheduler`）：`supervisor` 与事件总线、审计的连接只在 daemon（`kernel/cmd/duohelm`）里经 `OnStateChange` 回调完成。基础设施层自身的方向（R9、R10、R12–R15）见 [本地存储](storage.md) 的“包依赖方向”一节 |

## 重要约束

- **契约不兼容 ≠ 平台不兼容**：`Status.Incompatible` 区分二者。平台不兼容是 M1 临时语义（见“清单”一节）。
- **不假设 Windows 启动器 PID 等于插件 `os.getpid()`**：venv 的 `python.exe` 是转发器，`Status.LauncherPID` 只是内核直接拉起的子进程。
- **Token 不落日志**：会话 Token 仅经环境变量传给插件；转发的每行输出先脱敏再截断（含跨截断边界的前缀），状态与错误文本不含 Token。每次重启重新生成 Token。插件可控的文本（Health `status_message`、gRPC 错误、Shutdown 错误、握手字段、就绪文件错误）进入日志与 `Status.Reason` 前统一整串脱敏并限制在 1024 字节内（UTF-8 字符边界截断并带截断标记）；被净化的错误保持原始错误链，永久错误 / 停用判定不受影响。交给调用方的对象（`PluginConn`、流包装及它们返回的错误）另有规则：调用方可能把它们整个打印出来，而 `fmt` 用反射展开未导出字段、不调用字段的方法，所以它们**不得用字符串、字节切片等可展开的字段保存 Token 或由它拼成的文本，也不得引用含明文 `secret` 的 `instance`**；只持有捕获了 `pluginipc.Token` 的脱敏闭包，错误对象只保存已脱敏文本、错误码和固定错误值。也不要用自定义 `Format` / `LogValue` 代替这条规则（打印外层结构体的未导出字段时它们不会被调用）。
- **日志读取有界**：单行上限 `LogLineMax`（默认 64KB），超长部分截断并继续消费到行尾；按 UTF-8 字符边界截断，不产生非法序列。stdout 与 stderr 各由独立协程并发读取，避免管道写满导致插件阻塞。
- **并发模型**：`ctl` 互斥串行化 `Start` / `Stop` / `Pause`；`mu` 保护状态、本次启动声明的契约与当前业务连接，且不跨阻塞 I/O 持有；`Manager.mu` 与 `Supervisor.mu` 不同时持有；连接失效时先在 `mu` 内摘下连接并唤醒等待者，释放后再取消它的 context；`WaitConn` 每轮在一次持锁内同时读出各插件的状态、契约、连接与变化通道再等待，不新增常驻协程；每次拉起创建的协程都在清理步骤中被等待，`Stop` 返回时无协程残留。`OnStateChange` 在释放 `mu` 之后同步调用（`ctl` 可能仍被持有），所以回调须快速返回且不得调用 `Start` / `Stop` / `Pause`，见“状态转换”一节。
- **故障隔离**：每个插件有独立 `Supervisor`、会话与协程；运行协程内的 panic 被捕获并转为该插件的 `failed`，不影响其他插件。
- **校验 fail-closed**：握手响应缺字段、版本不可解析或契约缺失都视为不匹配，不当作“空”或“兼容”。

## 失败与兼容行为

- 默认参数：Health 间隔 5s、探活超时取清单值（默认 2s）、连续 3 次失败重启；退避 1s→2s→4s→…，上限 30s；稳定窗口 60s；连续 5 次失败转 `paused`。三个生命周期超时取清单声明且不超过 `manifest.Max*MS`。
- 插件停用或重启时业务连接立即失效；插件不响应取消时仍可能等满 Shutdown 时限，之后由强杀兜底。插件崩溃到托管层发现之间有短暂窗口，业务调用只得到普通的 `Unavailable`。
- 负数选项在 `New` 阶段报错，不被静默改成默认值。
- 停用时 Shutdown RPC 超时或失败不阻止强杀（有测试覆盖）；`Terminate` 失败时保留 `failed` 状态与错误，**并保留进程树句柄**：再次 `Stop` / `Start` 会真正重试终止，成功后才转 `off` / 继续拉起（经未导出的 `Options.startProc` 注入失败，有测试覆盖）。
- **依赖边界（`archtest` R34，Issue #87 P8.4b）**：根模块内只有 `kernel/cli`、`kernel/cmd/duohelm`、`gateway/cmd/duohelm-gateway` 能导入 `internal/pyenv`，`supervisor` 及其余内部包都不能（独立模块 `desktop/` 不在根模块扫描内，由 `desktop_test.go` 的 `desktopRules` 单独禁止），所以“`supervisor` 永远不创建环境”由机械规则而非约定保证；环境准备只能经 `CommandBuilder` 边界由 daemon 装配层注入。`pyenv` 自身只依赖标准库、`go-toml` 与 `internal/testsandbox`（R33）。网关宿主 `duohelm-gateway` 目前没有接入 `pyenv`，要求 `--plugin-dir` 里已有 `.venv`。
- `Options.VenvDir` 空表示 `<插件目录>/.venv`（M1 起的原有行为）；纯空白在 `New` 阶段报错（fail closed），相对路径在拉起前转成绝对路径；显式 `VenvDir` 缺解释器**不会**回退到插件目录的 `.venv`（环境与插件目录分离时，旧位置的解释器不得被悄悄选中）。
- 构造命令（`CommandBuilder`，可能耗时）期间被停用：构造器返回后不创建会话、不拉起进程；`LaunchSpec.Ctx` 在 `Stop` 时取消，供构造器提前放弃。
- `New` 会克隆 `Options.KernelContracts`，调用方之后修改自己的表不影响已创建的 Supervisor。
- 契约不兼容与平台不兼容都在拉起之前判定，不会产生任何子进程或会话目录。
- 仅 Linux / macOS 在 CI 上运行 `-race`；Windows 暂不运行（见仓库验证约定）。

## 验证命令

```sh
go test ./kernel/internal/supervisor/ ./internal/pluginipc/ ./internal/proctree/ -count=1
go test ./kernel/cmd/... ./kernel/archtest/... -count=1
CGO_ENABLED=1 go test -race ./kernel/internal/supervisor/ ./internal/pluginipc/ ./internal/proctree/   # Linux / macOS
task lint
task test
```

测试以 `TestHelperProcess` 重入自身作为轻量 mock 插件（经 `CommandBuilder` 注入），全部离线、在 `internal/testsandbox` 沙箱内运行，覆盖六种状态、永久错误不重试、退避中 `Stop`、稳定窗口重置、并发 `StopAll`、双管道不死锁、Token 脱敏（含 Health / RPC / 握手等插件可控文本）、`Terminate` 失败后的 `Stop` / `Start` 重试、构造命令期间 `Stop` 不拉起、非连续 Health 失败不重启与 `KernelContracts` 克隆；`OnStateChange` 的测试（`onstatechange_test.go`）覆盖转换序列与连续的 `from` / `to` 链、同状态更新不触发、回调内调用 `Status` / `WaitFor` 不被内部锁阻塞（带超时，违反约定时以断言失败收场）、回调 panic 不影响 active / Stop / 永久错误 / 内部 panic 恢复，以及损坏清单时 `pluginID` 为空串且 `to = failed`。

业务连接的测试（`conn_test.go`，模拟插件另注册 Echo 服务）覆盖按契约调用、各种不可用原因、冲突、停用与崩溃后失效（`TestStopRevokesConnBeforeShutdown` 锁定失效先于 Shutdown RPC）、`WaitConn`、方法与调用选项限制、错误脱敏、流 `Context()` 不含 Token、直接打印对象不含 Token、调用方取消、流资源释放与长流下的探活；真实 SDK 的 `TestSimEchoBusinessConn` 在 `e2e_simecho_test.go`，用停用耗时确认没有等满宽限期。

supervisor 的 `VenvDir` 测试（`venvdir_test.go`）覆盖默认构造器改用 `VenvDir` 内的解释器（旧 `.venv` 里的干扰解释器不被选中）、缺解释器的永久错误与提示、相对路径转绝对、纯空白被拒绝与 `Options.VenvDir` 原样交给构造器（`LaunchSpec.VenvDir`）。

daemon 的 `--auto-setup-venv` 测试（`daemon_venv_test.go`）用测试二进制重入的假 `uv`：参数组合的用法错误表、直接构造配置同样被拒、坏 `--wheel-dir` 在任何副作用前失败、健康插件得到数据目录里的独立环境而坏插件（uv 失败 / 缺 `uv.lock`）只让自己 `failed`、停用的插件不建环境、插件目录零写入、离线与 `--find-links` 参数原样交给 uv、`--python-dir` 经 `ManagedPythonOnly` 让 uv 只用内置 Python 且永不下载（`TestDaemonAutoSetupVenvBundledPython`，不给时保持原行为，目录不存在在启动前即被拒绝）、环境就绪后再次 `Start` 幂等、修好后重试成功、找不到 uv 时各插件独立 `failed`、随附 uv 优先于 PATH，以及同步进行中 `Stop` 经 `LaunchSpec.Ctx` 及时取消且不留半成品环境。

daemon 的测试在 `kernel/cmd/duohelm`，全部在 `testsandbox` 下运行、不联网：参数与目录错误（含新参数的用法错误表）、插件发现（隐藏目录 / 无清单 / 重复 ID）、缺 `.venv` 直接 `failed` 且默认不自动创建、空插件目录空转，以及用真实的 `plugins/sim-echo` 验证取消上下文后全部插件转 `off` 且插件进程已消失（`.venv` 缺失时失败而不是跳过，先执行 `task py:sync-plugins`）；Linux / macOS 另有向本进程发送真实 SIGINT / SIGTERM 的映射测试。装配的端到端测试（`daemon_assembly_test.go`，审计一律在 `runDaemon` 返回后才读取）覆盖：数据目录与数据库创建、默认数据目录落在 `os.UserConfigDir()/duohelm`、审计依次为 `kernel.start` / `plugin.state`（sim-echo，`actor = plugin:<id>`、`from` / `to` 链连续）/ `kernel.stop` 且 `Verify` 通过、同一数据目录第二个实例被 `ErrLocked` 拒绝、篡改 `seq = 2` 后拒绝启动并报告该 `seq` 且不新增记录、损坏清单插件审计为 `actor = "kernel"` + `plugin_dir` + `to = "failed"`、`file` 后端错误口令非零退出且没有新增 `kernel.start`、`keyring_backend` 不被脱敏、`none` 不打开密钥库、`kernel.start` 之后启动失败仍写 `kernel.stop`，以及 `plugin.state` 队列（先进先出、关闭后丢弃、空 `pluginID` 的 `actor`）的单元测试。archtest 的 R6–R8 各有违规反例与合法依赖的正向对照。
