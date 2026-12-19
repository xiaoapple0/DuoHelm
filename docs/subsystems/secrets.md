# 密钥库（Secrets）

本参考文档描述内核的密钥库 `kernel/internal/secrets`（M2.6a / M2.6b）：统一的 `Store` 接口、可判别的错误类型、显式选择后端的 `Open`，以及两个后端——**口令加密文件后端**（`file`，M2.6a）与**系统密钥库后端**（`keyring`，M2.6b：Windows 凭据管理器 / Linux Secret Service / macOS 钥匙串）。`duohelm daemon` 按 `--secrets-backend` 打开它（M2.8b），但 daemon 自身不读写条目；目前仅 `kernel/internal/gatewayclient` 的 `PeerStore`（Issue #85 G1c）读写 `gw.key.<gateway_id>` 条目，并已由 daemon 装配（Issue #85 G3b-1：配对 / 解除配对经控制 API 触发），其余没有调用方。`file` 后端另可经 `--secrets-deferred-unlock` 以**锁定态**启动并稍后在内存中解锁（Issue #86 R2c，`LockedStore`，见“锁定态启动与内存解锁”一节）；远程解锁 HTTP 接口已由 `remote.Server` 落地（R3a-1，口令请求体经 `ReadPassphrase` 读入），daemon 已装配（R3a-2），前端解锁表单已由 R3c 落地。无桌面 Linux 的解锁方案已由探针 P10 实测并经 Maintainer 定案（见“无桌面 Linux 的解锁方案（P10 定案）”一小节）。本文只记录当前已落地的实现。

## 职责与边界

- **负责**：
  - 按固定 id 保存 / 读取 / 删除小段机密字节（API 密钥、令牌等），接口为 `Store{Set, Get, Delete}`；
  - id 与值的校验（见“重要约束”），两个后端统一口径；
  - 口令加密文件后端：`<数据目录>/secrets.enc`，Argon2id 从口令派生密钥，XChaCha20-Poly1305 逐条加密；
  - 口令文件（`Options.PassphraseFile`）的读取与尽力清零；
  - 系统密钥库后端：服务名固定 `DuoHelm`，三平台自写薄封装，每次调用带 5 秒超时，超时 / 不可达 / 被锁返回 `ErrUnavailable`（见“系统密钥库后端”一节）。
- **不负责**：
  - 数据目录的创建与私有权限（POSIX 为 `0700`，Windows 为受保护的私有 DACL）、单实例锁（属 [本地存储](storage.md)；调用方须在持有数据目录锁之后才 `Open`）；
  - 把密钥按清单注入插件进程、`permissions.secrets` 的运行期执行（Issue #36 非目标）；
  - 远程 / 交互式解锁入口与界面（远程解锁 HTTP 接口已由 Issue #86 R3a-1 的 `remote.Server` 落地，界面由 Issue #86 R3c 的 `web/` 远程模式前端落地（锁定提示与 admin 解锁表单，口令以原始字节上送并清零），daemon 装配由 Issue #86 R3a-2 的 `remoteController` 落地；本包只提供 `LockedStore.Unlock` 原语与 `ReadPassphrase` 流式读口令辅助，目前 `--secrets-backend file` 要么经 `--secrets-passphrase-file` 启动即解锁，要么经 `--secrets-deferred-unlock` 锁定启动、远程服务只在 `remote_settings.enabled = 1` 时由 daemon 监听，此时远程解锁接口（admin + 二次验证）是锁定态下提交口令的调用方；远程服务默认关闭，此时锁定态下没有任何提交口令的入口，daemon 保持锁定直到本机开启远程管理并由 admin 设备解锁，或重启后改用口令文件）；Windows 上 DACL 的设置与判定口径（属 `internal/winacl`，见下文“权限”）；
  - 配置存储：配置**不得**存放密钥，密钥走本包。
- 依赖方向：只依赖 `kernel/internal/manifest`（复用 `ValidateIdentifier`）、`golang.org/x/crypto`（`argon2`、`chacha20poly1305`），以及系统密钥库后端的平台依赖：Windows 的 `golang.org/x/sys/windows`、Linux 的 `github.com/godbus/dbus/v5`（M2.6b 新增，纯 Go，无 CGO）；macOS 只用标准库 `os/exec`。其 `archtest` 依赖方向规则是 R9（不依赖 `supervisor`、`proctree`、`pluginipc`）、R11（运行时层与清单层不得反向依赖它）与 R14（不得依赖 `audit`、`config`、`scheduler`），见 [本地存储](storage.md) 的“包依赖方向”一节。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约（后端必须显式选择、id / 值约束、已知限制、敏感值不落日志） | [`kernel/internal/secrets/secrets.go`](../../kernel/internal/secrets/secrets.go) 的包注释 |
| `Store`、`Options`、`Backend`、错误哨兵、`MaxValueSize` / `MaxIDLen`、id 与值校验、`Open` | [`kernel/internal/secrets/secrets.go`](../../kernel/internal/secrets/secrets.go) |
| 文件格式、`kdf` 常量与上下限、`checkAAD`、`Open` 流程、原子写、`fileStore` | [`kernel/internal/secrets/file.go`](../../kernel/internal/secrets/file.go) |
| 系统密钥库后端的统一外壳：`KeyringService`、`DefaultKeyringTimeout`、每次调用的超时 / 取消 / 错误分类、`Close` | [`kernel/internal/secrets/keyring.go`](../../kernel/internal/secrets/keyring.go) |
| 平台后端：Windows、Linux、macOS（`security -i` 封装在无构建标签的 `keyring_security.go`，经 `keyring_darwin.go` 启用）、其他平台 | [`keyring_windows.go`](../../kernel/internal/secrets/keyring_windows.go)、[`keyring_linux.go`](../../kernel/internal/secrets/keyring_linux.go)、[`keyring_security.go`](../../kernel/internal/secrets/keyring_security.go)、[`keyring_darwin.go`](../../kernel/internal/secrets/keyring_darwin.go)、[`keyring_other.go`](../../kernel/internal/secrets/keyring_other.go) |
| 手动测试（`//go:build realkeyring`） | [`keyring_realkeyring_test.go`](../../kernel/internal/secrets/keyring_realkeyring_test.go)、[`keyring_darwin_realkeyring_test.go`](../../kernel/internal/secrets/keyring_darwin_realkeyring_test.go) |
| 口令文件读取（只去末尾一个换行、大小上限、清零）、`ReadPassphrase`（流式读口令，不去换行）、`MaxPassphraseSize` | [`kernel/internal/secrets/passphrase.go`](../../kernel/internal/secrets/passphrase.go) |
| 锁定态启动与内存解锁：`ErrLocked`、`ErrAlreadyUnlocked`、`LockedStore`（`OpenLocked` / `Status` / `Unlock` / `Lock` / `Close`）、`TopicLockState`、`LockStateEvent` | [`kernel/internal/secrets/locked.go`](../../kernel/internal/secrets/locked.go) |
| daemon 装配：`--secrets-deferred-unlock`、`secrets.lock_state` 审计与事件、网关解锁转发 | [`kernel/cmd/duohelm/daemon.go`](../../kernel/cmd/duohelm/daemon.go)、[`kernel/cmd/duohelm/secretslock.go`](../../kernel/cmd/duohelm/secretslock.go) |
| 权限规则（POSIX 不宽于 `0600`；Windows 实际生效的 DACL 仅本人可访问） | [`kernel/internal/secrets/perm.go`](../../kernel/internal/secrets/perm.go)；平台部分 [`perm_unix.go`](../../kernel/internal/secrets/perm_unix.go) / [`perm_windows.go`](../../kernel/internal/secrets/perm_windows.go)；Windows 的判定口径与错误信息见 [`internal/winacl`](../../internal/winacl/winacl.go) |
| id 格式（上游） | `manifest.ValidateIdentifier`（见 [插件进程托管引擎](plugin-supervisor.md) 的清单一节），本包不复制正则 |

## 主运行时路径

1. `Open(ctx, Options{Backend, DataDir, PassphraseFile})`：`Backend` 必须显式给出——空值、未知值返回 `ErrInvalidArgument`；`keyring` 先做一次带超时的可达性探测（失败返回 `ErrUnavailable`）；**不存在“系统密钥库不可用就静默退回文件”**。
2. 文件后端：`DataDir` 必须是已存在的绝对路径目录 → 读取口令文件（先打开再对**同一句柄**检查类型与权限，POSIX 上不得宽于 `0600`、Windows 上 DACL 必须仅本人可访问；去掉末尾**一个** `\n` 或 `\r\n`，其余字节原样；去掉后为空报错；上限 8192 字节）→ `Lstat` `secrets.enc`：
   - 明确“不存在”→ **创建**：随机 32 字节盐，用新建参数派生密钥，**立即写入 `check` 块**（即使没有任何条目），原子写盘；
   - 存在 → **加载**：必须是普通文件（符号链接与目录一律拒绝，`Lstat` 与打开后的句柄须是同一个文件）且权限仅本人可访问（POSIX 不宽于 `0600`，Windows 的 DACL 判定见下文“权限”；同样对打开后的句柄校验）→ 文件大小不得超过 16 MiB（`maxSecretsFileSize`，读取带上限）→ 严格解析 JSON → 校验 `version` / `alg` / `kdf` 上下限、`check` 块的 nonce / 密文长度与每个条目 key 是否为合法 id（**都在运行 Argon2 之前**，失败 `ErrCorrupted`）→ 派生密钥并认证 `check`（失败 `ErrBadPassphrase`）→ 解密并认证**全部条目**（任何一条失败即 `ErrCorrupted`，不返回部分数据，明文立即清零）；
   - `Lstat` 返回“不存在”以外的错误表示状态未知，原样报错，**不会**当作“不存在”去创建或覆盖。
3. `Set` / `Delete`：校验 id 与值 → 取锁 → 复制条目表并修改 → **先原子写盘**（同目录临时文件 + `fsync` + 原子重命名，POSIX 上再尽力 `fsync` 目录）→ 成功后才替换内存状态。写失败时内存与磁盘都保持旧状态。`Get`：校验 id → 取锁 → 对该条目再次认证并解密，失败 `ErrCorrupted`。
4. `Close`（`io.Closer`，两个后端都实现）：文件后端尽力清零内存里的派生密钥；之后所有操作返回 `ErrClosed`，幂等。系统密钥库里的条目不受 `Close` 影响。
5. `keyring` 后端：`Set` / `Get` / `Delete` 先校验 id 与值（与文件后端同一口径，且在调用后端之前），再在带 5 秒超时的上下文里调用平台后端（见下一节）。

## 系统密钥库后端（`keyring`，M2.6b）

选型依据是探针 P3（[probes/p3-secret-store/README.md](../../probes/p3-secret-store/README.md)）的实测与 Maintainer 2026-12-09 的确认：三平台都用内核自写的薄封装，**不用** `99designs/keyring`（macOS 后端需要 CGO），**不直接依赖** `zalando/go-keyring`（macOS 上条目名含反斜杠或单引号会出错、值上限 3003 字节、钥匙串被锁时挂起）。决策记录见 [平台技术选型决策记录](../decisions/platform-tech-stack.md) 的“密钥存储”行。

| 平台 | 实现 | 说明 |
| --- | --- | --- |
| Windows | `golang.org/x/sys/windows` 调 `advapi32` 的 `CredWriteW` / `CredReadW` / `CredDeleteW`（GENERIC 凭据，`CRED_PERSIST_LOCAL_MACHINE`） | `TargetName` 为 `DuoHelm:<id>`；同步系统调用，不响应 ctx，超时由外壳在外层处理；值上限 2560 字节就是凭据管理器的上限 |
| Linux | `github.com/godbus/dbus/v5` 直接说 Secret Service 协议（`plain` 会话，默认集合） | 每次操作新建一条私有会话总线连接、用完即关；条目属性 `service=DuoHelm`、`account=<id>`；总线地址只取 `DBUS_SESSION_BUS_ADDRESS`，其次 `$XDG_RUNTIME_DIR/bus` 与 `/run/user/<uid>/bus`，**不会 autolaunch**（不起 `dbus-launch`；地址为 `autolaunch:` 时按未设置处理）；地址按 D-Bus 规范原样交给 `dbus.Dial`（环境变量由同一用户控制，与所有 D-Bus 客户端一致，如 `unixexec:` 地址会运行其中指定的程序）；没有会话总线（无图形会话的服务器、容器）时快速返回 `ErrUnavailable`；被锁集合的交互 Prompt 有界等待（受同一个 5 秒截止时间约束），超时后尽力 `Dismiss`；等待期间总线连接断开（信号通道被关闭）按失败返回、归为 `ErrUnavailable`，不会 panic |
| macOS | `/usr/bin/security`（`-i`） | **Set**：整条 `add-generic-password -U` 命令经**标准输入**送入，值是 `duohelm-b64:` 前缀加标准 base64，进程命令行恒为 `security -i`；**Get** / **Delete**：命令行只含服务名与 id（都不是机密），Get 的值从标准输出读取。id 与 base64 字母表都不含需要转义的字符，所以没有引号转义问题。超时或取消时杀掉 `security` 子进程并等待回收 |
| 其他平台 | 无 | 选择 `keyring` 返回 `ErrUnavailable`，请显式选择 `file` |

- **统一外壳**（`keyring.go`，三平台共用，可用假后端离线测试）：
  - 服务名固定 `DuoHelm`；条目 id 与值的约束同文件后端（小写 id、≤128 字节；值 ≤2560 字节）。
  - **每一次调用都带超时**（默认 `DefaultKeyringTimeout` = 5 秒，含 `Open` 的可达性探测）：超时、总线不可达、被锁、需要交互授权、被拒绝、`security` 非零退出等，一律返回 `ErrUnavailable`（带底层原因，不含密钥值），**不会挂起**。即使平台调用本身不响应 ctx（如 Windows 的同步系统调用），外壳也会在超时点返回，被放弃的调用在后台继续到它自己返回为止（Windows 上占一个 goroutine 与一个系统线程），其结果被丢弃并清零。
  - **超时后这次写入或删除是否已生效是未知的**：调用方不应假定未生效，需要时先 `Get` 再决定。**被放弃的调用还可能在之后才完成，并覆盖更晚的写入**：例如 Windows 的同步系统调用在超时后继续运行，或 Linux 的 Secret Service 服务端在客户端放弃后仍执行 `CreateItem`，于是“超时的旧 `Set`”可能晚于随后成功的新 `Set` 落盘。只有 macOS 不受此影响（超时即杀掉子进程）。需要确定结果的调用方应在超时后 `Get` 核对，且不要对同一 id 并发重试写入。
  - 调用方自己的 `ctx` 取消 / 超时返回 ctx 的错误（`context.Canceled` / `DeadlineExceeded`），**不是** `ErrUnavailable`。
  - 条目不存在返回 `ErrNotFound`（Windows `ERROR_NOT_FOUND`、Linux `SearchItems` 无结果、macOS 退出码 44）；格式不是本包写入的（macOS 上缺 `duohelm-b64:` 前缀或 base64 非法）、或读到的值超过 2560 字节返回 `ErrCorrupted`。
  - 零长度值被允许：Windows / Linux 原样保存；macOS 因为带前缀而非空。
  - **没有“静默退回文件”**：`keyring` 不可用就是 `ErrUnavailable`，由调用方（`duohelm daemon` 的 `--secrets-backend` 参数）决定是否改用 `file`。
- **macOS 的两个实测发现**（CI 的 macOS 26 arm64 runner、临时钥匙串）：
  - `security -i` 在命令失败时进程**退出码仍为 0**（例如写入不存在的钥匙串）。所以 `Set` 在 `-i` 成功退出后**读回校验**（多一次 `find-generic-password`，仍在同一个 5 秒预算内）：读回不到或与写入不一致都返回 `ErrUnavailable`，不会在没写进去时返回成功。因此 macOS 上一次 `Set` 是两次 `security` 子进程调用。
  - 钥匙串被锁时，`find-generic-password` 与 `add-generic-password` 会一直等授权对话框（无 UI 时永远不会出现），外壳在超时点杀掉子进程并返回 `ErrUnavailable`；而 `delete-generic-password` **不需要解锁**，被锁时 `Delete` 照常成功。
- **手动验收**（`//go:build realkeyring`，不进默认 `go test ./...` 与 CI；运行方法见测试文件头与下方“验证命令”）。已实测的结果（2026-12-09；Windows 为开发机与 `windows-latest`，Linux / macOS 为一次性 CI runner 的临时 Secret Service / 临时钥匙串，由提交前的一次性临时分支运行，**不是** PR 的常规 CI）：

  | 平台 | 环境 | 结果 |
  | --- | --- | --- |
  | Windows | Windows 11 开发机、GitHub `windows-latest` runner | `TestRealKeyring*` 全部通过（读写删、覆盖、零长度、128 字节 id + 2560 字节值、ctx 取消、`Close`） |
  | Linux | GitHub `ubuntu-latest`，`dbus-run-session` + gnome-keyring（login 集合） | 同上全部通过 |
  | macOS | GitHub `macos-latest`（macOS 26 arm64），`security create-keychain` 的临时钥匙串 | 同上全部通过，并且：被锁时 `Get` / `Set` 在 2 秒超时内返回 `ErrUnavailable` 且无残留 `security` 子进程；128 字节 id + 2560 字节值写入并逐字节读回；`Set` 的 `security` 命令行恒为 `-i`、`ps` 采样期间进程命令行不含值；写入不存在的钥匙串报错 |

  **没有测**：真实桌面会话里的解锁 / 授权弹窗、Touch ID、KWallet / KeePassXC 等其他 Secret Service 实现、macOS 登录钥匙串首次访问、Linux 被锁集合的 Prompt 路径；macOS 命令行泄漏的 `ps` 采样只是佐证，保证来自 `Set` 的命令行恒为 `-i`（代码与默认测试钉住）；macOS 上 `Delete` 被锁时仍成功是实测现象，不是文档化的系统保证。

## 锁定态启动与内存解锁（`LockedStore`，Issue #86 R2c）

无桌面 Linux 重启后没有人在场提供口令文件时，daemon 可以带 `--secrets-backend file --secrets-deferred-unlock`（且**不给** `--secrets-passphrase-file`）以锁定态启动，管理员稍后在内存中提交口令解锁。口令从不落盘、不进日志与审计。

- **创建**：`OpenLocked(LockedOptions{DataDir, OnStateChange})` 只校验数据目录（绝对路径且存在），**不读口令文件、不碰 `secrets.enc`**（它不存在也不创建）。后端固定为 `file`。
- **锁定态**：`Get` / `Set` / `Delete` 一律返回 `ErrLocked`，**先于**参数校验（非法 id 也得到 `ErrLocked`）；`Status()` 返回 `(BackendFile, locked)`。
- **`Unlock(ctx, passphrase []byte)`**：接管口令并在返回前**无论成败都尽力清零**它（含参数非法、ctx 已取消、已解锁、已关闭的路径），调用方不得再使用该切片。空口令或超过 `MaxPassphraseSize`（8192 字节）返回 `ErrInvalidArgument`；错口令返回 `ErrBadPassphrase` 且**保持锁定**；`secrets.enc` 损坏 / 权限过宽等同 `Open`（`ErrCorrupted` / `ErrInsecurePermissions`，文件不被覆盖）；已解锁返回 `ErrAlreadyUnlocked`；已关闭返回 `ErrClosed`。成功后内部持有一个与 `Open` 完全同一口径的文件后端（共用 `openFileWithPass`）。**`secrets.enc` 不存在时 `Unlock` 会像 `Open` 一样创建它，提交的第一个口令即成为密钥库口令**（R3a-1 的远程解锁接口允许首次初始化：admin 经二次验证提交的第一个口令即成为密钥库口令，口令经 `ReadPassphrase` 流式读入，见 [本地存储](storage.md) “HTTPS 服务封装与远程自有接口”）。
- **`Lock()`**：清零派生密钥并回到锁定态，会等进行中的读写完成；已锁定时是无操作。之后可再次 `Unlock`，数据不丢。
- **`Close()`**：之后一切返回 `ErrClosed`，幂等，**不触发**回调；`Status` 对已关闭的库报告锁定。
- **并发**：`Unlock` 由独立的互斥锁串行化，Argon2（秒级）期间**不持有**保护读写的状态锁，所以 `Status` / `Get` / `Lock` 不被拖住（锁定态 `Get` 立即返回 `ErrLocked`）；并发的第二个 `Unlock` 排队，前一个成功后得到 `ErrAlreadyUnlocked`；Argon2 期间 `Close` 会让进行中的 `Unlock` 返回 `ErrClosed` 并丢弃已派生的密钥。读写在读锁内委托给内部文件后端，所以 `Lock` / `Close` 不会与进行中的读写撞上被清零的密钥。
- **锁态变化回调**（`OnStateChange(locked bool)`）：只在锁态**真正变化**后调用（解锁成功 → `false`、从解锁态锁回 → `true`）；失败的解锁、重复 `Lock`、`Close` 都不触发。回调与状态变化**同序**且串行（同一时刻至多一个，慢回调会拖住后续的 `Unlock` / `Lock`，不影响读写）；回调里可以调 `Status`，**不得**调 `Unlock` / `Lock` / `Close`（会死锁）。`TopicLockState = "secrets.lock_state"` 与 `LockStateEvent{Locked}` 是事件契约，本包不依赖 `eventbus`。
- **`ReadPassphrase(r io.Reader)`**：给远程接口把请求体直接流式读进一块固定大小的 `[]byte`（不经 `string`、不增长缓冲区），**不去掉**末尾换行（与口令文件不同：远程输入的每个字节都是口令），空或超过 8192 字节返回 `ErrInvalidArgument`，失败路径先清零。
- **daemon 装配**：`--secrets-deferred-unlock` 只在 `--secrets-backend file` 且**没有** `--secrets-passphrase-file` 时允许（`none` / `keyring` 下给它、与口令文件同时给、`file` 两者都不给都是用法错误，`runDaemon` 对直接构造的配置同样校验；显式给空白口令文件也算“给了”）。密钥库在第 3 步以锁定态创建（不读口令文件），`kernel.start` 审计带 `keyring_locked: true` 与 `keyring_deferred_unlock: true`（键名刻意避开 `secret` / `passphrase` 子串：审计会按键名把值脱敏成 `[REDACTED]`），并记一条明确的锁定态启动日志。锁态变化回调在事件总线与审计就绪后才接上：每次变化写一条 `secrets.lock_state` 审计（actor `kernel`，payload 只有 `{"locked": bool}`；**谁**触发的解锁由提交口令的远程接口自己写审计）并发布 `secrets.lock_state` 事件（Payload 为按值的 `secrets.LockStateEvent`）；审计写入失败只记日志、不撤销已发生的状态变化，事件仍发布。写 `kernel.stop` 之前清除回调（等进行中的回调写完），所以 `kernel.stop` 之后不会再有 `secrets.lock_state` 审计。
- **网关客户端**：锁定态启动时 `gatewayclient.Manager` 不拿到密钥库（`Secrets == nil`），全部网关为 `locked` 且不连接；daemon 订阅 `secrets.lock_state`，收到解锁事件后调用 `Manager.Unlock(ctx, lockedStore)`，网关转为 `offline` 并自动连接。
- **已知限制**：
  - 清零是尽力而为：Go 运行时、HTTP 栈与 JSON 解码可能留下无法清零的口令副本，所以远程入口须用 `ReadPassphrase` 流式读入 `[]byte`、不经 `string`；本包**不承诺**“内存中无残留”。
  - **重新锁回不会断开已建立的网关连接**：`gatewayclient.Manager` 没有“重新锁定”入口，锁回后新的私钥读取返回 `ErrLocked`，重连 Fail-Closed，但已在线的会话保持（R3a-2 的热生效控制器只管远程服务的启停，不处理网关连接，评估后保持不变）。
  - `Unlock` 的 Argon2 不可中途取消，`ctx` 只在开始前检查。
  - `secrets.lock_state` 事件目前只在内核事件总线上，尚未经控制 API 转发给客户端。

### 无桌面 Linux 的解锁方案（P10 定案）

无桌面 Linux 重启后，密钥库口令从哪里来，已由探针 [P10](../../probes/p10-remote-web/README.md) 在同一个内核上实测对比，并经 Maintainer 确认（门禁 `P10`），决策记录见 [平台技术选型决策记录](../decisions/platform-tech-stack.md) 的“密钥存储”一行：

- **默认推荐：网页远程高危解锁**（`--secrets-backend file --secrets-deferred-unlock`，不给口令文件）。锁定态启动：口令不落盘，锁定期间只读查看与一键急停仍可用，依赖密钥库的操作（如网关配对）被拒、已配对网关保持 `locked`；解锁需要“`admin` 设备 + 二次验证（Passkey 或本机确认码）+ 口令”，`readonly` / `ops`、不带授权令牌、错误口令都不能解锁。代价是每次重启都要有人在场（手机即可）。
- **必须断电后自动恢复、且接受“主机被攻陷即暴露口令”的主机**：用 `systemd-creds` 交付口令文件，配合 `--secrets-passphrase-file` 无人值守解锁。信任放在主机与 systemd 上：能读到凭据文件的 root 或服务用户即可取得口令，部署文档须明说这个代价。探针只模拟了它的运行期产物（0600 的口令文件），**没有**实测 `systemd-creds` 的加密 / 解密、TPM2 绑定与 `LoadCredentialEncrypted=` 交付。
- **不做运行时自动回退**：不实现“口令文件存在就自动解锁，否则退回锁定态”。口令文件缺失时内核拒绝启动是 Fail-Closed，自动回退会把“凭据没交付”从显式失败变成静默降级。`--secrets-deferred-unlock` 与 `--secrets-passphrase-file` 在同一进程里同时给被拒；“并存”只能是运维显式选择的两种部署。

实测（2026-12-19，GitHub Actions `debian:12-slim` 容器，普通用户，[运行 50441525403](https://github.com/xiaoapple0/DuoHelm/actions/runs/50441525403)，47 项必需检查全部 PASS）覆盖：凭据式启动无人值守即解锁、重启后远程服务与已配对设备恢复、锁定态启动的只读与急停、未授权解锁被拒、确认码 + 错误口令保持锁定、Passkey 令牌 + 正确口令解锁且令牌单次有效、解锁后网关配对预检越过“密钥库不可用”（**不是**实际的密钥读写，读写由本包的测试覆盖）、口令（含错误口令）不出现在 daemon 日志与审计里。耗时（INFO，单次运行）：凭据式启动就绪约 250 ms、锁定态启动就绪约 60 ms、远程解锁含 Argon2id 约 180 ms。

**口令只在内存中，且清零是尽力而为**：本包清零自己持有的 `[]byte` 口令与派生密钥；远程入口用 `ReadPassphrase` 流式读入 `[]byte`、不经 `string`，但 Go 运行时、HTTP 栈与 JSON 解码仍可能留下无法清零的副本，所以**不承诺**“内存中无残留”。**锁定态的含义**：锁定只表示本进程内存里没有派生密钥，不表示磁盘上的 `secrets.enc` 被保护得更好（它始终是 Argon2id + XChaCha20-Poly1305 加密文件）；`Lock()` 重新锁回后新的密钥读取返回 `ErrLocked`，但不会断开已建立的网关连接（见上文已知限制）。

## 状态转换

`Store`：`open` →（`Close`）→ `closed`，不可逆。`LockedStore`：`locked` ⇄（`Unlock` / `Lock`）⇄ `unlocked`，任一状态经 `Close` 进入不可逆的 `closed`。`secrets.enc`：`不存在` →（首次 `Open`）→ `仅含 check 块的空库` →（`Set` / `Delete`）→ `含条目`；文件只经“临时文件 + 原子重命名”整体替换，不存在半写状态。损坏的文件**永远不会被自动覆盖或重建**。

## 重要约束

- **后端显式选择**：`Backend` 只能是 `keyring` 或 `file`。文件后端需要口令，静默切换会让用户以为密钥在系统密钥库里。
- **id**：先经 `manifest.ValidateIdentifier`，再限定为小写 `^[a-z0-9_][a-z0-9_.-]*$`、长度 1–`MaxIDLen`（128）字节。含大写或超长返回 `ErrInvalidArgument`，**不做小写化**，也不做“只差大小写”的冲突检测（那需要列举已有条目，有竞态）。这样两个后端行为一致，并避开 Windows 凭据名不区分大小写、macOS `security -i` 处理 `\` 与 `'` 出错的问题。
- **值**：最长 `MaxValueSize`（2560）字节（Windows 凭据管理器的上限，两个后端统一）；零长度值被允许。
- **新建参数（P3 门禁结论，Maintainer 2026-12-09 确认）**：Argon2id `memory_kib = 131072`（128 MiB）、`time = 3`、`threads = 4`，盐 32 字节随机，派生 32 字节密钥；`TestProductionConstants` 钉住这些值，改动需要新的决策。
- **`kdf` 上下限**（打开时检查，运行 Argon2 之前）：`time` 1–10；`memory_kib` 65536–1048576（64 MiB–1 GiB）；`threads` 1–16；`salt` 16–64 字节；`version` 必须为 1，`alg` 必须为 `argon2id`。越界返回 `ErrCorrupted`，防止被篡改成超大参数造成资源耗尽。
- **文件格式**：JSON，`{"version":1,"kdf":{"alg","salt","time","memory_kib","threads"},"check":{"nonce","ciphertext"},"entries":{"<id>":{"nonce","ciphertext"}}}`（字节字段为标准 base64）。解析是严格的：未知字段、类型不符（含数值溢出）、非法 base64、JSON 之后的多余内容一律 `ErrCorrupted`。
- **条目加密**：XChaCha20-Poly1305，随机 24 字节 nonce，**AAD 为条目 id 的 UTF-8 字节**，所以把一条密文挪到另一个 id 下（互换或复制）认证失败。
- **校验块 `check`**：明文固定为 `duohelm.secrets.check.v1`，AAD 由代码按固定顺序拼出（不从文件重新序列化）：`"duohelm.secrets.v1" ‖ 0x00 ‖ u32be(version) ‖ u32be(len(alg)) ‖ alg ‖ u32be(len(salt)) ‖ salt ‖ u32be(time) ‖ u32be(memory_kib) ‖ u32be(threads)`；`TestCheckAADGolden` 用手写的字节向量锁定它。它在首次创建时就写入，所以**空库也能发现错误口令**。
- **口令错误与 `kdf` 被篡改无法区分**：口令错误，与“`kdf` 在合法上下限内被篡改”（改了 `salt`、合法范围内的 `time` 等，或 `check` 块自身的密文被篡改）在密码学上无法区分，一律返回 `ErrBadPassphrase`；`version` / `alg` 不符、参数越界、JSON 结构或 nonce 长度异常已在前一步返回 `ErrCorrupted`。nonce 长度错误返回 `ErrCorrupted` 而不会 panic（`chacha20poly1305.Open` 对错误长度的 nonce 会 panic，所以先检查长度）。
- **权限**：POSIX 上 `secrets.enc` 与口令文件的权限不得含任何组 / 其他用户位（`0600` 与更窄的 `0400` 通过；`0640`、`0604`、`0644` 拒绝），不会自动修改；规则是平台无关的纯函数 `checkPrivateMode`，可在任何平台单测。新建与改写的 `secrets.enc` 由 `CreateTemp` 创建，POSIX 上是 `0600`，不依赖 umask。
- **Windows 的“仅本人可访问”**：`os.Chmod` 与 umask 不设置 NTFS DACL，所以 Windows 上改看 NTFS DACL：`checkPrivateFile` 对**已打开的句柄**调用 `winacl.CheckPrivateHandle`（`GetSecurityInfo` 同一个句柄，与 POSIX 一样先打开后校验、无 TOCTOU、符号链接校验的是目标），口径与 [本地存储](storage.md) 的数据目录一致：只看实际生效的 DACL（含继承来的 ACE），只允许当前用户、`SYSTEM` 与 `Administrators`，未知 ACE 类型 Fail-Closed，所有者必须是当前用户或 `Administrators`。过宽返回 `ErrInsecurePermissions`（同时满足 `errors.Is(err, winacl.ErrInsecure)`），**不自动修改**，错误信息含过宽的 SID、真实文件路径与文件的 `icacls` 修复指引（不带目录才有的 `(OI)(CI)`）；读不到安全描述符、遇到无法解析的 ACE 类型等“无法确认”的情况同样按拒绝处理并返回 `ErrInsecurePermissions`。`secrets.enc` 靠数据目录（`store` 创建并设置受保护的私有 DACL）的继承获得同样的权限；写入前先校验临时文件，数据目录的 DACL 过宽时拒绝写入，不会先把密文落到过宽的文件里。
- **敏感值不落日志 / 错误 / panic**：密钥值、口令、派生密钥不出现在任何输出里。包自身不写日志，`guard_test.go` 机械禁止非测试代码导入 `log` / `log/slog`、调用 `fmt.Print*` 或引入 `regexp`；`TestSentinelNeverLeaks` 用长而独特的哨兵值断言错误文本、捕获的日志与落盘文件（含 base64、十六进制形式）都不含它。
- **并发**：同一个 `Store` 内的方法受互斥锁保护，可并发调用；**不**做进程间保护，同一数据目录同一时刻只允许一个内核进程打开（单实例锁属 `store`）。
- **清零是尽力而为**：口令读取缓冲区与派生密钥在用完 / `Close` 时清零（macOS 的 `Set` 把含 base64 值的 stdin 命令行缓冲区与编码缓冲区在返回时清零，缓冲区预留足够容量以避免写入中重新分配留下旧副本；`TestSecuritySetZeroesCommandLine` 钉住这一点），但 Go 的垃圾回收可能已复制过缓冲区；`Get` 返回的切片归调用方所有。

## 失败与兼容行为

| 条件 | 结果 |
| --- | --- |
| id 不合法（含大写 / 超长 / 空串 / 非法字符）、值超过 2560 字节、写入会使 `secrets.enc` 超过 16 MiB、`Backend` 为空或未知、`DataDir` 非绝对路径 / 不是目录、缺 `PassphraseFile`、口令为空或过大 | `ErrInvalidArgument` |
| 口令文件或（已存在的）`secrets.enc` 不是仅本人可访问（POSIX 上权限宽于 `0600`；Windows 上实际生效的 DACL 允许了当前用户、`SYSTEM`、`Administrators` 之外的主体，或无法确认） | `ErrInsecurePermissions`，不运行 Argon2，不改文件；Windows 上写入时发现数据目录过宽同样返回它，且不留下临时文件 |
| `LockedStore` 锁定态下 `Get` / `Set` / `Delete`（先于参数校验） | `ErrLocked` |
| `LockedStore.Unlock`：已解锁 | `ErrAlreadyUnlocked`（口令仍被清零） |
| `LockedStore.Unlock`：口令为空 / 超过 8192 字节 | `ErrInvalidArgument`（口令仍被清零，保持锁定） |
| 条目不存在（`Get` / `Delete`） | `ErrNotFound` |
| `keyring` 后端：超时（默认 5 秒）、会话总线不可达（Linux）、密钥库被锁 / 需要交互授权 / 被拒绝、`security` 非零退出或写后读回校验失败（macOS）、本平台没有该后端 | `ErrUnavailable`（超时后写入 / 删除是否生效未知） |
| `keyring` 后端读到的条目不是本包写入的格式（macOS）或值超过 2560 字节 | `ErrCorrupted` |
| 口令错误（含空库）、`kdf` 在合法范围内被篡改、`check` 块被篡改 | `ErrBadPassphrase` |
| `version` / `alg` 不符、`kdf` 越界、JSON 异常、nonce / 密文长度异常、条目 key 不是合法 id、文件超过 16 MiB、条目认证失败（含跨 id 挪用）、`secrets.enc` 是符号链接或目录 | `ErrCorrupted`（越界与结构异常发生在 Argon2 之前） |
| 写盘失败 | 返回错误，内存与磁盘保持旧状态；临时文件被清理 |
| `Close` 之后的调用 | `ErrClosed` |
| `ctx` 已取消 | 返回 `ctx.Err()`，不改文件（`keyring` 后端同样返回调用方 ctx 的错误，不是 `ErrUnavailable`） |

- **格式兼容**：`version` 固定为 1，遇到其他版本一律 `ErrCorrupted`（高版本 Fail-Closed，不尝试降级读取）。以后改变格式须新增版本并写迁移说明。
- **已知限制**：
  - **Windows 口令文件的位置**：口令文件由用户自己创建，本包只校验、不设置它的 DACL（也不自动修改）；放在继承了 `Users` 等过宽 ACE 的目录里（如部分机器上的 `%TEMP%`、`C:` 根下新建的目录）会被拒绝，按错误信息里的 `icacls` 指引修复，或把它放进一个只给本人的目录。校验不检查访问掩码：白名单之外的主体只要有任一允许型 ACE 即判过宽；不处理 SACL（审计 ACE）。
  - **系统密钥库后端**：不提供跨进程互斥（同一条目的并发 `Set` 以后写者为准）；Linux 的 `plain` 会话让值在会话总线上明文传输（会话总线只对同一用户开放，与 go-keyring / 99designs 一致）；macOS 一次 `Set` 要起两个子进程，约几十到一百毫秒；Windows 凭据名不区分大小写（id 已限定小写，所以不会互相覆盖）。
  - 创建路径不是“独占创建”：`Lstat` 与重命名之间若有另一个进程抢先创建同名文件会被覆盖，因此依赖数据目录单实例锁。
  - 内存清零是尽力而为（见上）；`Argon2` 计算本身不可中途取消，`ctx` 只在开始前检查。

## 验证命令

```sh
go test ./kernel/internal/secrets/...        # 默认测试（含 LockedStore 的并发解锁 / 错口令 / 锁回 / 回调顺序用例）：离线，覆盖文件后端与 keyring 的假后端 / 假 security / 假总线，不触碰真实系统密钥库
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
GOOS=linux  go vet ./kernel/internal/secrets/   # 平台后缀文件的交叉检查
GOOS=darwin go vet ./kernel/internal/secrets/
GOOS=linux  go vet -tags realkeyring ./kernel/internal/secrets/   # 手动测试文件的交叉检查（darwin 同理）
node scripts/check-repo-guards.mjs           # 校验本文已登记到 docs/subsystems/README.md

# 手动：读写真实系统密钥库（只写 DuoHelm 服务下 duohelm-realkeyring- 开头的测试条目并在结束时删除），不进 CI
go test -tags realkeyring -count=1 -v -run 'TestReal' ./kernel/internal/secrets/
```

前置条件与 macOS 的锁定测试（只能对专门建的临时钥匙串，绝不要指向登录钥匙串）见 [keyring_realkeyring_test.go](../../kernel/internal/secrets/keyring_realkeyring_test.go) 与 [keyring_darwin_realkeyring_test.go](../../kernel/internal/secrets/keyring_darwin_realkeyring_test.go) 的文件头。

测试里大多数用例经内部入口 `openFile` 注入快速 `kdf`（内存 64 KiB）与 Argon2 调用计数，避免每次 `Open` 都做 128 MiB 计算；`TestOpenRealKDFParams` 是唯一走真实参数与生产上下限的用例。默认测试里 macOS 后端的命令构造、退出码映射、超时杀子进程用“测试二进制自己充当假 `security`”（`TestMain` 再执行）在任意平台离线验证；Linux 后端的“连不上总线 / 总线不应答”用沙箱里的假 socket 验证，Prompt 等待里“信号通道被关闭 / 收到 nil / ctx 到期”的分支由纯函数 `awaitCompleted` 配普通 channel 验证；`guard_test.go` 的 `TestDefaultTestsNeverTouchRealKeyring` 机械禁止默认测试引用生产 keyring 入口与平台后端标识符（`BackendKeyring`、`productionKeyringDeps`、`newPlatformKeyring`、`windowsKeyring`、`linuxKeyring`、`securityBin`、`procCred*`）以及 `"keyring"`、`"/usr/bin/security"` 字符串字面量，并要求 `realkeyring` 必须是 `//go:build` 的必需条件（只认 `package` 之前、独立成行且不是包文档的 `//` 注释，用 `go/parser` 取出、`go/build/constraint` 解析；`/* */` 块、`package` 之后与原始字符串里的 `//go:build` 行不算约束；`!realkeyring`、`realkeyring || x` 与无法解析的约束都判失败）且只出现在 `*_realkeyring_test.go` 里。
