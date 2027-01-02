# 本地存储（Storage）

本参考文档描述内核的本地持久化底座 `kernel/internal/store`：数据目录、主库与行情库两个 SQLite 文件（WAL，纯 Go 驱动）、写事务入口 `WithWriteTx` 与自研的最小迁移器。它只描述**当前已落地**的实现（M2.2a、M2.2b；审计日志的写入侧 M2.4a 与校验 / 链尾锚点 M2.4b 见“审计日志”一节；配置存储 M2.5 见文末“配置存储”一节）。

## 职责与边界

- **负责**：
  - 数据目录的初始化与安全校验，主库 `<数据目录>/duohelm.db` 与行情库 `<数据目录>/marketdata.db` 的打开与关闭；
  - 每个连接都生效的 PRAGMA，以及打开每个库时对它们的读回核对；
  - 每个库唯一的写入口 `Store.WithWriteTx` / `Market.WithWriteTx`（进程内串行 + 开始即取 SQLite 写锁 + 出错 / panic 回滚）与只读的 `DB()`；
  - 迁移器：嵌入的 `NNNN_<名称>.sql`（主库 `migrations/`、行情库 `marketmigrations/`）、每个库各自的 `schema_migrations` 版本表、按序前进、高版本 Fail-Closed。
  - 数据目录单实例锁：同一目录同一时刻只允许一个 `Store`，两个库共用这一把锁（见下文“单实例锁”）；
- **不负责**：
  - 行情业务表与行情读写逻辑：行情库的 K 线与复权因子表由 `kernel/internal/marketdata/barstore` 带迁移 `0010_bars.sql`，历史行情请求计数表 `history_request_usage` 由 `kernel/internal/marketdata/history` 带迁移 `0020_history_request_usage.sql`，交易日历表 `trading_calendar_day` / `trading_calendar_state` 由 `kernel/internal/marketdata/calendar` 带迁移 `0030_trading_calendar.sql`，沪深 300 成分股表 `index_snapshot` / `index_constituent` 由 `kernel/internal/marketdata/universe` 带迁移 `0040_index_constituents.sql`，历史行情更新进度表 `history_update_progress` 由 `kernel/internal/marketdata/histupdate` 带迁移 `0050_history_update_progress.sql`，表结构与读写规则见 [行情契约与基础类型](marketdata.md)；两个库之间的跨库事务（不用 `ATTACH`）；备份、清理、压缩或自动修复损坏的行情库；
  - 任何业务表：`store` 自身不建表（`schema_migrations` 除外）；审计、配置、调度、急停各自在自己的包里带迁移文件（审计的 `audit_log` 见“审计日志”一节，配置的 `config_kv` 见“配置存储”一节，急停的 `halt_state` 见 [halt.md](halt.md)，内核版本记录的 `kernel_run_version` 见末尾“内核版本记录”一节），编号见 [migrations/README.md](../../kernel/internal/store/migrations/README.md)；
  - 备份、降级迁移、跨进程并发写入（有意不支持：一个数据目录一个内核进程）。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约、PRAGMA、读写池设计、已知限制 | [`kernel/internal/store/store.go`](../../kernel/internal/store/store.go) 的包注释 |
| `Open` / `Close` / `DB()`、PRAGMA 读回核对、锁的获取与释放顺序 | [`kernel/internal/store/store.go`](../../kernel/internal/store/store.go) |
| 行情库（`MarketDBFileName`、`Market`、`OpenMarket`） | [`kernel/internal/store/market.go`](../../kernel/internal/store/market.go) |
| `WriteTx` 与 `WithWriteTx` | [`kernel/internal/store/tx.go`](../../kernel/internal/store/tx.go) |
| 数据目录创建与校验 | [`kernel/internal/store/datadir.go`](../../kernel/internal/store/datadir.go)、[`internal/winacl`](../../internal/winacl/winacl.go)（Windows DACL 的设置与校验口径）、[`perm_unix.go`](../../kernel/internal/store/perm_unix.go)、[`perm_windows.go`](../../kernel/internal/store/perm_windows.go) |
| 单实例锁（`ErrLocked`、锁文件校验） | [`kernel/internal/store/lock.go`](../../kernel/internal/store/lock.go)、[`lock_unix.go`](../../kernel/internal/store/lock_unix.go)、[`lock_windows.go`](../../kernel/internal/store/lock_windows.go) |
| 迁移器与错误哨兵 | [`kernel/internal/store/migrate.go`](../../kernel/internal/store/migrate.go) |
| 迁移文件命名与编号分配 | 主库 [`migrations/README.md`](../../kernel/internal/store/migrations/README.md)、行情库 [`marketmigrations/README.md`](../../kernel/internal/store/marketmigrations/README.md) |
| 审计表结构与触发器 | [`kernel/internal/store/migrations/0010_audit.sql`](../../kernel/internal/store/migrations/0010_audit.sql) |
| 审计日志的字段校验、脱敏、哈希定义与追加写入 | [`kernel/internal/audit/audit.go`](../../kernel/internal/audit/audit.go)（包注释与 `Append` / `AppendTx`）、[`payload.go`](../../kernel/internal/audit/payload.go)、[`hash.go`](../../kernel/internal/audit/hash.go) |
| 审计链校验（`Verify`、`VerifyError` 与原因常量）与链尾锚点（`Head`） | [`kernel/internal/audit/verify.go`](../../kernel/internal/audit/verify.go) |
| 审计分页只读读取（`List`、`ErrInvalidQuery`、`ErrCorruptRow`） | [`kernel/internal/audit/list.go`](../../kernel/internal/audit/list.go) |
| 配置表结构 | [`kernel/internal/store/migrations/0020_config.sql`](../../kernel/internal/store/migrations/0020_config.sql) |
| 配置存储的命名与值校验、`Get` / `Set` / `Delete` / `List`、同事务审计、`ErrNotFound` / `ErrInvalid` | [`kernel/internal/config/config.go`](../../kernel/internal/config/config.go)（包注释与全部实现）、[`guard_test.go`](../../kernel/internal/config/guard_test.go)（禁止复制正则与直接读系统时间） |

## 数据目录

- 由调用方传入**绝对路径**（由 `duohelm daemon --data-dir` 提供，省略时取下文的默认值）；相对路径与含 `?` 的路径被拒绝（驱动按第一个 `?` 切分 DSN）。
- 不存在则创建（上级目录一并创建）：POSIX 上新建目录显式 `chmod 0700`，不依赖 umask；Windows 上经 [`internal/winacl`](../../internal/winacl/winacl.go) 的 `SetPrivateDir` 用一次 `CreateDirectory` 创建并设置**受保护**（不继承父目录）的 DACL——当前用户与 `SYSTEM` 完全控制，带 `OBJECT_INHERIT_ACE | CONTAINER_INHERIT_ACE`，目录里随后创建的 `duohelm.db`、`marketdata.db`、`duohelm.lock` 等文件继承同样的 DACL，创建与设权之间没有窗口。**只有本次调用真的创建了目录才设权**：创建返回 `os.ErrExist`（并发创建者先建好了目录）时直接进入下面的已存在校验，不修改它的权限（POSIX 与 Windows 同口径）。
- 已存在时必须是普通目录——**符号链接与 Windows 的 NTFS 目录联接（Junction）一律拒绝**（`Lstat` 拒绝 `ModeSymlink` 与 `ModeIrregular`，与 `pluginipc` 私有目录同口径；Go 1.26 的 Windows 上联接只带 `ModeIrregular`、不带 `ModeDir`）；POSIX 上权限必须**恰为 `0700`**且属主是当前用户，更宽（或更窄）都返回 `ErrDataDir`，**不自动修改权限**。`Lstat` 返回“不存在”以外的错误（如上级不可搜索）表示状态未知，原样报错，不当作“不存在”去创建。
- 目录里有两个库文件：主库固定为 `duohelm.db`（配置、审计、调度等），行情库固定为 `marketdata.db`（数据量大、写入频繁的行情数据，与配置、审计分开存）；SQLite 在 WAL 模式下还会为每个库产生同名的 `-wal` 与 `-shm`，正常 `Close` 后消失。文件本身由 SQLite 以默认权限创建，隔离依赖 `0700` 的目录（Windows 上继承目录的私有 DACL）。
- **行情库不能随便删**：以后自行积累的细粒度历史行情只存在这个文件里，行情源未必补得回来，所以打开出错时只报错，不自动删除或重建。
- **Windows 的“仅本人可访问”**：`os.Chmod` 与 umask 不设置 NTFS DACL，所以 Windows 上改用 DACL 表达与 POSIX `0700` 等价的隔离，由 `winacl.CheckPrivateDir` 校验已存在的目录，过宽即返回 `ErrDataDir`（**不自动修改**，错误信息含过宽的 SID 与 `icacls` 修复指引）。口径：
  - 只看**实际生效**的 DACL（含继承来的 ACE），不要求 `SE_DACL_PROTECTED`，所以手工建在 `%AppData%` 下、只继承了本人 / `SYSTEM` / `Administrators` 权限的目录是合法的；
  - 白名单主体：当前用户、`SYSTEM`（`S-1-5-18`）、`Administrators`（`S-1-5-32-544`）；白名单之外主体的允许型 ACE 一律过宽，拒绝型 ACE 忽略，其他 ACE 类型（对象 ACE、回调 ACE 等）Fail-Closed 报错；带 `INHERIT_ONLY_ACE` 的 ACE 只有 `CREATOR OWNER`（`S-1-3-0`）豁免（`Users` 等主体的仅继承 ACE 会让之后新建的文件继承到它们的访问权，仍判过宽）；DACL 缺失或为 NULL 判过宽；所有者必须是当前用户或 `Administrators`；
  - 校验以 `FILE_FLAG_OPEN_REPARSE_POINT | FILE_FLAG_BACKUP_SEMANTICS` 打开目录本身，确认不是重解析点后对**同一个句柄**读取安全描述符，不跟随联接，也没有“先检查路径再按路径读权限”的窗口；
  - 已知边界：不处理 SACL；不检查访问掩码（白名单之外的主体只要有任一允许型 ACE 即过宽）。

  因此 Windows 上**预先存在**的数据目录（例如用户手工 `mkdir` 在继承了其他账户 ACE 的位置）可能被拒绝，需要按错误信息里的 `icacls` 指引收紧，或让内核自己创建。
- **`--data-dir` 的默认值与平台取舍**：省略 `--data-dir` 时，`duohelm daemon` 用 `<os.UserConfigDir()>/duohelm`（Windows 为 `%AppData%\duohelm`，macOS 为 `~/Library/Application Support/duohelm`，Linux 为 `$XDG_CONFIG_HOME/duohelm` 或 `~/.config/duohelm`），再转成绝对路径交给 `store.Open`。显式给出空白值是用法错误（与 `--runtime-dir` 一致）；取不到用户配置目录（`HOME` 等环境变量缺失）是运行期错误，**不退化到当前目录或临时目录**，提示用 `--data-dir` 指定。取舍：Go 标准库只有 `os.UserConfigDir`、没有跨平台的“用户数据目录”函数，三平台统一用它可以不引入依赖、不自写平台分支；代价是 Linux 上数据库落在 `~/.config` 而不是 XDG 规范建议的 `$XDG_DATA_HOME`（`~/.local/share`），需要时可用 `--data-dir` 指定。

## 主运行时路径

`Open(ctx, dataDir)`：

1. 校验 / 创建数据目录；
2. 取单实例锁（见下节），取不到立即失败，此时尚未触碰数据库文件；
3. 打开两个 `database/sql` 池，指向同一数据库文件：**写池**（最多 1 个连接）与**读池**（最多 8 个连接，每个连接带 `query_only=ON`）；
4. 在写连接上读回 `journal_mode=wal`、`foreign_keys=1`、`busy_timeout=5000`、`synchronous=2`（FULL）并核对，不一致即打开失败；
5. 迁移（见下）；
6. 返回 `Store`。任一步失败都会关闭已打开的句柄并释放锁。

`Open` **不**打开行情库，也不创建 `marketdata.db`。

`Store.OpenMarket(ctx)`：在已持有单实例锁的 `Store` 上打开行情库（不再取锁），按上面第 3–5 步用相同的 PRAGMA、连接数上限和版本检查打开 `marketdata.db`，迁移取 `marketmigrations/`。返回的 `*Market` 与 `*Store` 是两个类型（以 `*Store` 为参数的构造函数收不下行情库），没有公开的关闭方法。每个 `Store` 只能成功打开一次：重复调用返回错误且已打开的行情库不受影响；`Store` 关闭后调用返回 `ErrClosed`，不创建文件。

`Store.Close()` 依次：关闭行情库（等它的在途写事务结束）→ 关闭主库 → 释放目录锁。某一步出错不跳过后面的步骤，错误合并返回；重复调用返回同一结果。

`duohelm daemon` 在审计链校验通过之后、打开密钥库与写 `kernel.start` 之前调用 `OpenMarket`，失败即拒绝启动；停机时由最后的 `Close` 一起关闭。以后使用行情库的服务必须在 `Close` 之前停止。

## 单实例锁

同一数据目录同一时刻只允许一个内核进程打开（一把锁同时覆盖主库与行情库）：多个进程同时写同一个 WAL 库不是受支持的用法，审计哈希链（M2.4）的序号与链尾也只在“单写者”前提下成立。

- **锁文件与机制**：`<数据目录>/duohelm.lock`，在打开的文件句柄上取**排他、非阻塞**的操作系统文件锁——POSIX 用 `golang.org/x/sys/unix.Flock(LOCK_EX|LOCK_NB)`，Windows 用 `golang.org/x/sys/windows.LockFileEx(LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY)`（锁文件起始 1 字节）。不使用 `fcntl` 记录锁（同进程内不互斥，且任一句柄关闭就会丢锁）。锁文件里不写入任何内容，是否被占用只由操作系统的锁决定。
- **时机**：`Open` 在数据目录校验通过之后、打开数据库之前取锁，所以被拒绝的进程不会创建 `-wal` / `-shm`，也不会执行迁移；`Close` 在两个库的连接池都关闭**之后**才释放锁；`Open` 在取锁之后的任何一步失败，都会先关闭已打开的句柄再释放锁。
- **同进程也互斥**：flock 属于“打开文件描述”、`LockFileEx` 属于“文件句柄”，同一进程里对同一目录第二次 `Open` 同样得到 `ErrLocked`。
- **取不到锁立即失败**：确认锁被别人持有时返回 `ErrLocked`（“数据目录已被另一个 duohelm 进程使用”），不等待、不重试。取锁遇到的**其他**错误（文件系统不支持文件锁、权限等）表示状态未知，原样报错，既不冒充“已被占用”，也不退化为“不加锁继续打开”。
- **崩溃与强杀**：进程退出（含被强杀、崩溃）时操作系统关闭句柄并释放锁，不需要清理残留。锁文件在释放后**有意保留**、不删除：删除会与“另一个进程刚打开旧文件、尚未加锁”的窗口竞态，使两个进程各锁一个不同的文件。
- **句柄不被子进程继承**：锁文件由 `os.OpenFile` 打开（POSIX 上带 `O_CLOEXEC`，Windows 上句柄不可继承），内核启动的插件子进程不会因继承句柄而在内核退出后继续持锁。
- **锁文件必须是普通文件**：用 `Lstat` 检查，符号链接、目录等返回 `ErrDataDir`（与数据目录拒绝符号链接同口径）；`Lstat` 返回“不存在”以外的错误同样原样报错。
- **范围限制**：它只防止两个 duohelm 进程同时使用同一个数据目录。NFS 等不可靠支持文件锁的网络文件系统不在支持范围内（取锁失败时按上一条报错，不会静默放行）；它不防御有意绕过 duohelm、直接打开 `duohelm.db` 或 `marketdata.db` 的外部程序。

## 写事务约定

以下约定对 `Market` 的 `WithWriteTx` / `DB()` 同样适用。

- **所有写入必须经 `WithWriteTx(ctx, fn)`**；`DB()` 只用于读（读池的 `query_only` 使经它写入被 SQLite 拒绝）。**不提供普通 `WithTx`**：DEFERRED 事务里先读后写，会在 WAL 读快照上算出重复序号，或升级写锁时返回 `SQLITE_BUSY`。
- 契约：
  1. 同一 `Store` 的写事务在进程内串行（信号量，等待期间尊重 `ctx` 取消）；
  2. 事务**在开始时就取得 SQLite 写锁**（显式 `BEGIN IMMEDIATE`）；
  3. `fn` 返回 `nil` 才提交；`fn` 返回错误或 panic 都回滚（panic 回滚后继续向上抛）；`fn` 返回后若 `ctx` 已结束，宁可回滚也不提交；
  4. `WriteTx` 只能由 `WithWriteTx` 构造，只提供 `ExecContext` / `QueryContext` / `QueryRowContext`，不暴露 `Commit` / `Rollback`；`fn` 返回后再使用它得到 `sql.ErrConnDone`。下游需要“在调用方事务里写”的接口（如 `audit.AppendTx`）一律以 `*store.WriteTx` 为参数，而不是裸 `*sql.Tx`。
- **不可重入**：在 `fn` 里再调用 `WithWriteTx` 或 `Close` 会等待自己（`WithWriteTx` 在 `ctx` 取消时返回，`Close` 会一直等待）。需要在同一事务里完成的多步写入，应通过 `*WriteTx` 传递，而不是各自开事务。
- **两个库的写事务各自独立，没有跨库原子性**：一个库的写事务未结束时另一个库仍可写入。**不得在一个库的写事务里再开另一个库的写事务**（两处按相反顺序嵌套会死锁），也不得在任一库的写事务里调用 `Store.Close` 或 `Store.OpenMarket`。
- **`WriteTx` 类型两个库相同**：不得把 `Market.WithWriteTx` 给出的 `*WriteTx` 传给 `audit.AppendTx` 等主库接口——编译器挡不住，运行时会因行情库没有对应的表而失败并回滚；需要审计时在行情事务结束后另开主库事务。
- **加锁顺序**固定为：`Store` 的互斥锁（只用于 `OpenMarket` 与 `Close`，读写路径不取它，所以行情迁移较慢时不影响主库读写）→ 单个库的关闭锁 → 该库的写信号量。
- 实现上写事务不用 `database/sql` 的 `Tx`，而是固定一个 `*sql.Conn` 手动 `BEGIN IMMEDIATE` / `COMMIT` / `ROLLBACK`：`COMMIT` 或 `ROLLBACK` 失败时连接会被整个丢弃，不会让还开着事务的连接回到池里。`COMMIT` 不受 `ctx` 取消打断（否则无法判断它是否已生效）。
- 读者与写者在 WAL 下互不阻塞；读池的读取看到的是已提交的快照。

## 迁移规则与编号分配

- 两个库各有迁移目录与版本表：主库 `kernel/internal/store/migrations/`，行情库 `kernel/internal/store/marketmigrations/`（`//go:embed marketmigrations`）。**编号互不相关**，两边可以有相同的编号；行情库编号预先分配在 [marketmigrations/README.md](../../kernel/internal/store/marketmigrations/README.md)（`0010` K 线与复权因子、`0020` baostock 每日请求计数、`0030` 交易日历、`0040` 沪深 300 成分股、`0050` 历史行情更新进度）。已落地的是 `0040_index_constituents.sql`（`universe`，指数快照与成分股两张表，见 [行情契约与基础类型](marketdata.md)）、 `0020_history_request_usage.sql`（`history`，每日请求次数）、`0010_bars.sql`（`barstore`，四张表见 [行情契约与基础类型](marketdata.md)）、`0030_trading_calendar.sql`（`calendar`，两张表）与 `0050_history_update_progress.sql`（`histupdate`，更新进度表）。两个目录里的每个 `.sql` 文件名都必须登记在同目录 `README.md`（有测试检查）。以下规则两个库相同。
- 主库迁移文件在 `kernel/internal/store/migrations/`，命名 `NNNN_<名称>.sql`（四位数字 `0001`–`9999`、名称为小写字母 / 数字 / 下划线），用 `//go:embed migrations` **整目录嵌入**（不是 `migrations/*.sql`：没有匹配文件时编译失败；目录里放 `README.md` 保证始终有可嵌入文件，不要用 `.gitkeep`，以 `.` 或 `_` 开头的文件不会被嵌入）。
- 迁移器只加载扩展名为 `.sql`（不区分大小写）的条目，`README.md` 等其他文件被忽略；**凡扩展名是 `.sql` 的条目**，文件名不合规、版本重复、版本为 `0000`、是目录或内容为空，`Open` 一律报错（`ErrInvalidMigration`），不会因拼错大小写之类被静默忽略。版本严格唯一、按数字升序应用，不要求连续。
- 版本表 `schema_migrations(version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at_ns INTEGER NOT NULL)` 由迁移器自己创建。
- **每个迁移一个写事务**：任何一条语句失败，整个迁移回滚、不记入版本表，`Open` 返回错误（带迁移名），后续迁移不再执行。因此迁移文件里不要写 `BEGIN` / `COMMIT` / `ROLLBACK`；`PRAGMA foreign_keys` 在事务内是空操作，`VACUUM` 不能在事务内执行。
- 编号预先分配（避免并行 PR 冲突）：`store` 不建业务表；`audit` 用 `0010_audit.sql`，`config` 用 `0020_config.sql`，`scheduler` 用 `0030_scheduler.sql`，`halt` 用 `0040_halt.sql`，`gatewayclient` 用 `0050_gateway.sql`，`remote` 用 `0060_remote.sql`，`runver` 用 `0070_run_version.sql`（七者均已落地；`sched_task` / `sched_run` 的契约见 [scheduler.md](scheduler.md)，`halt_state` 的契约见 [halt.md](halt.md)，`gateway_peers` 见下文“已配对网关存储”一节，`remote_*` 三张表见末尾“远程管理存储”一节，`kernel_run_version` 见末尾“内核版本记录”一节）。**迁移只增不改**：已合入 `main` 的迁移文件禁止修改或改名，需要调整时新增更大编号的迁移。
- 编号预先分配意味着合入顺序不一定递增：低于数据库已应用最高版本、但尚未应用的迁移**同样会被应用**（按版本升序）。

## 状态转换

迁移器对每个库的判定（在应用任何迁移**之前**完成）：

| 数据库里已应用的版本 | 结果 |
| --- | --- |
| 都在本程序迁移集中且名称一致 | 应用其余未应用的迁移 |
| 存在比本程序已知最高版本更高的版本（被更新版本的内核迁移过） | 拒绝打开，`ErrSchemaTooNew`（Fail-Closed，不做降级，不应用任何迁移） |
| 存在本程序迁移集里没有的较低版本 | 拒绝打开，`ErrMigrationConflict` |
| 同一版本的名称与本程序不同 | 拒绝打开，`ErrMigrationConflict`（迁移禁止改名） |

## 重要约束

- **纯 Go、无 CGO**：驱动是 `modernc.org/sqlite`，禁止引入 `mattn/go-sqlite3` 等 CGO 驱动；`CGO_ENABLED=0 go build ./kernel/... ./gateway/...` 必须在三平台通过。全仓只有 `kernel/internal/store` 可以直接导入该驱动，由 `archtest` 规则 R15 机械锁定（见下文“包依赖方向”）。
- **读取、解析或校验失败意味着“未知”**：PRAGMA 读不回、`Lstat` 非“不存在”错误、迁移集无法解析都使 `Open` 失败，而不是退回默认值。
- **敏感值不落日志**：本包错误信息只含路径、迁移名与版本号，不含 SQL 参数值。
- 测试全部经 `internal/testsandbox` 在私有目录运行，不触碰真实用户数据目录。

## 失败与兼容行为

- `OpenMarket` 的错误都带 `marketdata.db`，`errors.Is` 仍能认出 `ErrClosed`、`ErrInvalidMigration`、`ErrSchemaTooNew`、`ErrMigrationConflict`。失败时行情库的句柄全部关闭，主库照常可用、锁仍持有，解决原因后可再次调用。版本过高、迁移改名或缺失时不应用任何迁移；文件不是有效的 SQLite 时返回错误，**不删除、不重建、不覆盖**；把主库文件误拷成 `marketdata.db` 会因迁移版本对不上而拒绝打开。
- **版本回退**：没有行情库功能的旧版本内核忽略 `marketdata.db`；应用过 `0010_bars.sql` 之后，退回到只认识较低行情版本的内核会被拒绝启动，与主库规则相同。
- `Open` 失败返回的哨兵错误：`ErrLocked`（数据目录已被占用）、`ErrDataDir`、`ErrInvalidMigration`、`ErrSchemaTooNew`、`ErrMigrationConflict`；`Close` 之后的 `WithWriteTx` 返回 `ErrClosed`。
- 迁移失败的错误带迁移名并包装底层 SQLite 错误；失败的迁移已整体回滚。
- `Close` 可重复调用，会等待两个库的在途写事务结束。

## 包依赖方向（archtest R9–R15）

M2 本地基础设施层（`store`、`audit`、`config`、`secrets`、`eventbus`、`scheduler`）的单向依赖由 [`kernel/archtest`](../../kernel/archtest) 机械锁定（规则表见 [`rules_test.go`](../../kernel/archtest/rules_test.go) 的 `importRules`，说明见 [`doc.go`](../../kernel/archtest/doc.go)；每条规则都有只触发它自己的反例）。`/...` 范围包含子包，如 `scheduler/civil`；“依赖”含传递依赖与来源包自己的测试文件，R15 与 R12 的第二组检查例外（只看直接 import）。

| 规则 | 约束 |
| --- | --- |
| R9 | 基础设施层六个包不得依赖插件运行时层 `supervisor`、`proctree`、`pluginipc` |
| R10 | `eventbus` 是叶子包，不得依赖任何 `kernel/internal` 包（它必须保持单个包：它的子包依赖 `eventbus` 本身也会被判为违规） |
| R11 | **反向禁止**：`supervisor`、`proctree`、`pluginipc`、`manifest` 不得依赖任何基础设施包；`supervisor` 与事件总线、审计的连接只在 daemon（`kernel/cmd/duohelm`）里经 `OnStateChange` 回调完成 |
| R12 | `store` 是最底层，不得依赖 `audit`、`config`、`secrets`、`eventbus`、`scheduler`（含传递依赖），也不得**直接**导入 `kernel/` 下除自身以外的任何包（含测试文件；将来新增的行情包同样被覆盖） |
| R13 | `audit` 只依赖 `store`，不得依赖 `config`、`secrets`、`scheduler`、`eventbus` |
| R14 | `secrets` 不得依赖 `audit`、`config`、`scheduler` |
| R15 | 只有 `kernel/internal/store`（精确匹配，不含子包）可以**直接**导入 `modernc.org/sqlite`（含 `/lib` 等子路径）；其他包经 `store` 间接使用是合法的。来源是整个根模块，所以新增的顶层目录同样受约束 |

允许的方向：`audit` → `store`；`config`、`scheduler` → `store`、`audit`；`config`、`secrets`、`scheduler` → `manifest`（只用它导出的校验函数）；`scheduler` → `eventbus`。

R15 是规则表的一行（目标写成 `ext:modernc.org/sqlite/...`，来源写成 `...` 表示整个根模块），不是独立的静态扫描测试。它只检查 import：`sql.Open("sqlite", ...)` 按驱动名打开、没有 import，不在检查范围内；也不检查 `go.mod` 里是否 require 该模块。

## 验证命令

```sh
go test ./kernel/internal/store/ -count=1
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
CGO_ENABLED=1 go test -race ./kernel/internal/store/   # Linux / macOS
task lint
task test
```

行情库的测试覆盖：与主库是两个独立文件且可用相同迁移编号、`Open` 不创建 `marketdata.db`、提交 / 回滚 / `DB()` 只读、逐连接 PRAGMA、两个库的写事务互不阻塞、版本过高 / 改名 / 缺失 / 误拷主库文件时拒开且不应用迁移、迁移失败与文件损坏后主库可用且锁仍持有、重复打开与关闭后打开、`Close` 等行情库在途写事务提交后才放锁、内嵌迁移集不含主库的表、迁移文件登记检查；daemon 层另测打开与关闭、版本过高时拒绝启动且不写审计。

主库与底座的测试覆盖：单实例锁（同进程二次 `Open` 被拒且不影响已打开的 `Store`；测试二进制自身作辅助子进程持锁时本进程被拒，子进程正常退出与被强杀后都可重新 `Open`；`Close` 与 `Open` 中途失败后锁已释放且锁文件保留；锁文件是目录 / 符号链接（含悬空链接）被拒）；数据目录创建 / 拒绝（相对路径、含 `?`、普通文件、符号链接；POSIX 上的权限过宽、过窄、属主不符、状态未知）；多连接下 PRAGMA 逐个读回（读池与写池各同时持有 4 个连接）；`DB()` 只读；`WithWriteTx` 提交、出错回滚、panic 回滚并继续向上抛、`fn` 返回后不可再用、开始即取写锁（另一连接此时 `BEGIN IMMEDIATE` 必须得到 `SQLITE_BUSY`）、进程内互斥（写池多连接且 `busy_timeout=0` 时第二个写事务只会因 `ctx` 超时返回）、并发写加并发读无 `SQLITE_BUSY` 且无重复值；迁移器用 `fstest.MapFS` 注入迁移集（按序应用与记录、多语句迁移、忽略非 `.sql` 文件、非法迁移集一律报错、中途失败回滚并停止、高版本 / 未知版本 / 改名拒开、迟到的较低版本被应用、迁移内外键生效）。

## 审计日志（M2.4a：表结构、哈希、脱敏与追加写入；M2.4b：链校验与链尾锚点）

`kernel/internal/audit` 在 `store` 之上实现只追加的审计哈希链：`audit_log` 表里每条记录带上一条的哈希。本节描述 M2.4a 的写入侧与 M2.4b 的 `Verify` / `Head`。`audit` 不依赖 `config`、`secrets`、`scheduler`、`eventbus` 与插件运行时层。

### 表结构（迁移 `0010_audit.sql`）

```sql
CREATE TABLE audit_log (
  seq        INTEGER PRIMARY KEY,   -- 从 1 开始，严格 +1 递增
  ts_ns      INTEGER NOT NULL,      -- UTC 纳秒时间戳
  actor      TEXT    NOT NULL,
  action     TEXT    NOT NULL,
  payload    BLOB    NOT NULL,      -- 规范化、脱敏后的 JSON 字节，原样参与哈希
  prev_hash  BLOB    NOT NULL,      -- 32 字节
  hash       BLOB    NOT NULL       -- 32 字节
);
```

三个触发器（纵深防御，**不能**防止直接改写数据库文件，也不拦截 `DROP TRIGGER` / `DROP TABLE`；直接改写**单行**内容会被 `Verify` 发现，但从某行起一致重算整段后缀则连 `Verify` 也发现不了，见“已知边界”）：

- `audit_log_no_update`：任何 `UPDATE` 以 `RAISE(ABORT, 'audit_log is append-only')` 拒绝；
- `audit_log_no_delete`：任何 `DELETE` 同样拒绝；
- `audit_log_no_overwrite`：对已存在 `seq` 的 `INSERT` 同样拒绝。它堵住 `INSERT OR REPLACE` / `REPLACE INTO`：SQLite 默认（`recursive_triggers` 关闭）不为这种隐式删除旧行触发 `DELETE` 触发器，只靠前两个触发器会被绕过（有回归测试）。

### 字段约定

- `actor`：非空、不超过 256 字节、合法 UTF-8 且不含控制字符（含 NUL、换行与 C1 控制字符）。M2 只会写入 `kernel` 与 `plugin:<插件 id>`；M3 起控制 API 写操作（插件启停暂停、急停与解除、停用列表）以 `user` 为 actor，客户端类型记在 payload 的 `client` 里（见 [控制 API](control-api.md)、[全局急停](halt.md)）。
- `action`：点分小写标识（每段以小写 ASCII 字母开头，其后只含小写字母、数字与下划线；不允许空段），不超过 256 字节，如 `kernel.start`、`config.change`、`plugin.state`、`scheduler.task.upsert`。
- 时间戳：`ts_ns` 是可注入 `Clock` 的 Unix 纳秒（UTC），在写事务内取得写锁之后读取；时钟值超出 int64 纳秒可表示范围时拒绝写入。`audit` 的非测试代码不得直接使用系统时间（`guard_test.go` 机械检查）。
- 不合规字段返回 `ErrInvalidEntry`，没有记录落库，也不消耗 `seq`。

### payload 处理（固定三步）

调用方传入 `map[string]any`（`nil` 与空 map 都规范化为 `{}`）：

1. **规范化**：先 `json.Marshal`，再用开启 `UseNumber()` 的 `json.Decoder` 解码成只含 `map[string]any`、`[]any`、`string`、`json.Number`、`bool`、`nil` 的新值。不能用默认解码：`float64` 会让超过 2^53 的 int64（如纳秒时间戳 `1<<62 + 1`）丢精度。无法序列化的值（channel、函数等）返回 `ErrInvalidEntry`；错误信息不含任何 payload 值（自定义 `MarshalJSON` 的错误文本也不回显，只报类型）。
2. **脱敏**：在这份**副本**上递归处理（含数组里的 map，数组嵌套数组同样）：键名**不区分大小写**包含 `secret`、`token`、`password`、`passphrase`、`credential`、`private_key` 之一的键，其值（不论是字符串、数字、map 还是数组）整体替换为字符串 `"[REDACTED]"`。调用方传入的 map 不会被修改。只按键名脱敏，不检查值内容。
3. **序列化**：再次 `json.Marshal`（`encoding/json` 对 map 的键按字节序排序，输出确定），结果超过 64 KiB（65536 字节，恰好 65536 接受）返回 `ErrPayloadTooLarge`（同时满足 `errors.Is(err, ErrInvalidEntry)`）。上限按**规范化脱敏之后**的字节计。

> 调用方注意：脱敏按键名子串匹配，**非敏感字段不要起含上述子串的键名**。例如密钥库后端名用 `keyring_backend`，不要用 `secrets_backend`，否则它会被替换成 `"[REDACTED]"`。

### 哈希定义（`duohelm.audit.v1`，逐字节）

- 第一条记录的 `prev_hash` 为 32 个零字节；之后每条的 `prev_hash` 等于上一条的 `hash`。
- `hash = SHA-256( "duohelm.audit.v1" ‖ 0x00 ‖ u64be(seq) ‖ i64be(ts_ns) ‖ u32be(len(actor)) ‖ actor ‖ u32be(len(action)) ‖ action ‖ u32be(len(payload)) ‖ payload ‖ prev_hash )`，其中 `‖` 是字节拼接，`u64be` / `i64be` / `u32be` 是大端定长整数（`i64be` 为补码），字符串按 UTF-8 字节。
- 校验时使用数据库里存储的 `payload` 原始字节，**不重新序列化**。
- 固定向量测试（`TestComputeHashVectors`、`TestAppendReproducesHashVectors`）锁定该定义；向量由与实现无关的独立实现（Node.js `crypto`）算出，覆盖首条全零 `prev_hash`、非 ASCII `actor`、大于 2^53 的数字与负时间戳。格式要变就换新的版本前缀，不得改动 `v1` 的字节定义。

### 写入与并发

- `Log.Append(ctx, Entry)` 经 `store.WithWriteTx` 开自己的写事务；`Log.AppendTx(ctx, tx *store.WriteTx, Entry)` 在调用方的写事务里写入，供 M2.5、M2.7b 的“业务写入与审计同事务提交”使用。参数类型是 `*store.WriteTx`，所以只能在 `WithWriteTx` 里调用；外层事务回滚（返回错误或 panic）时审计记录一并回滚，不留记录，也不破坏链（`seq` 不会被消耗）。`AppendTx` 返回的 `Record` 只有在外层事务提交后才算已落库。
- `seq` 与 `prev_hash` 在**写事务内**读取链尾（`ORDER BY seq DESC LIMIT 1`）后计算；没有记录时从 `seq = 1` 与全零 `prev_hash` 开始。链尾读取失败或链尾不可信（`seq < 1`、`hash` 不是 32 字节）返回错误（`ErrCorruptTail`），**绝不当作空链**去续写。
- 并发安全完全依赖 `store.WithWriteTx`（进程内互斥 + 开始即取写锁），`audit` 不另设锁；并发 `Append` / `AppendTx`（含会回滚的事务）加并发读者的测试证明：无重复 `seq`、无 `SQLITE_BUSY`、链完整、读者的每个快照都是 `1..n` 的连续前缀。

### 链校验与链尾锚点（M2.4b）

`Log.Verify(ctx) (VerifyResult, error)` 在**读池的一个快照**里从头**流式**校验整条链（不整表载入内存；并发写入不会让它看到半条链，也不阻塞写者），用数据库里存储的原始字节逐行检查，**顺序固定**：

1. **seq**：必须等于期望值（从 1 起严格 +1）→ 否则 `ReasonSeqGap`；
2. **列类型**：`ts_ns` 必须是整数，`actor` / `action` / `payload` / `prev_hash` / `hash` 必须是 TEXT 或 BLOB（同样的字节无论怎样存储哈希输入都相同；`NULL` 或别的类型无法按哈希定义校验）→ 否则 `ReasonMalformedRow`；
3. **prev_hash**：必须等于上一行的 `hash`（第一行为 32 个零字节）→ 否则 `ReasonPrevHashMismatch`；
4. **hash**：必须等于用该行 `seq`、`ts_ns`、`actor`、`action`、`payload` 原始字节与 `prev_hash` 重算的结果 → 否则 `ReasonHashMismatch`。

遇到第一个问题即停止。顺序固定使同一种篡改总是报告同一个原因：缺一行会同时让下一行的 `prev_hash` 对不上，所以 seq 检查在前；改 `prev_hash` 也会让该行 `hash` 不符，所以 `prev_hash` 在 `hash` 之前。`ts_ns` 不做单调性检查（系统时钟可以回拨）。

- **返回值**：通过时返回 `VerifyResult{Records, HeadSeq, HeadHash}`（空链为 `0, 0, 32 个零字节`）。发现问题时返回 `*VerifyError{Seq, ExpectedSeq, Reason}`，`errors.Is(err, ErrChainInvalid)` 成立、用 `errors.As` 取细节，此时 `VerifyResult` 是**零值**，不得当作锚点。错误文案只含 seq 与原因，不回显任何列的值。
- **`Seq` 的口径**：出错那一行**存储的** seq。`ReasonSeqGap` 时它是第一个“不在期望位置上”的行：删除中间的第 3 行报 `Seq=4, ExpectedSeq=3`，删除首行报 `Seq=2, ExpectedSeq=1`，把链尾 seq 5 改成 9 报 `Seq=9, ExpectedSeq=5`；其余原因 `ExpectedSeq == Seq`。
- **读取失败不是“通过”**：查询、`Scan`、`rows.Err()` 失败或 `ctx` 被取消（含流式读取中途）都返回普通错误（不满足 `ErrChainInvalid`），绝不拿着部分计数报成功。
- `Log.Head(ctx) (seq, hash, err)`：读取当前链尾，作为可由外部保存与比对的锚点；空链返回 `(0, 32 个零字节)`。它**不校验整条链**（开销与链长无关），与追加路径共用同一个链尾读取：链尾不可信（`seq < 1` 或 `hash` 不是 32 字节）返回 `ErrCorruptTail`，读取失败返回错误，绝不当作空链。需要“已校验”的锚点时使用 `Verify` 返回的链尾；无并发写入时两者一致。
- `Log.List(ctx, afterSeq, limit, descending) ([]Record, error)`（M3.2b，供控制 API 的 `ListAudit`）：只读分页，在读池的一个快照里完成，不写库、**不校验链**（校验用 `Verify`）。`descending = false` 返回 `seq > afterSeq` 的最早 `limit` 条（`seq` 升序，`afterSeq = 0` 从链头开始）；`descending = true` 忽略 `afterSeq`，返回链尾最新的 `limit` 条（`seq` 降序）。`afterSeq` 为负或 `limit < 1` 返回 `ErrInvalidQuery`（不截断，上限由调用方决定）；没有记录返回空切片；读到列类型不符或 `prev_hash` / `hash` 长度不是 32 字节的行返回 `ErrCorruptRow`（不跳过该行、不当作没有记录）；`ctx` 取消返回 ctx 错误，不把部分结果当作完整一页。

### 已知边界

- **库内哈希链无法发现“末尾若干条被整体删除”**：删除后剩下的前缀仍是一条合法的链，`Verify` 照常通过，只有把此前保存的链尾锚点（`Head` 的 `seq` 与 `hash`）与当前链尾比对才能发现。同理，哈希不含密钥，能改写数据库文件的人从某行起把其后的**整段后缀一致地重算**，库内同样发现不了，也要靠外部锚点比对（改写**单行**并重算该行自己的 `hash` 则会在下一行因 `prev_hash` 对不上被发现）。这两种情形都有测试固定（`TestVerifyKnownBoundaryTruncationAndSuffixRewrite`），M2 只提供 `Head`，锚点的导出与保存属后续里程碑。
- 触发器只是纵深防御，见上；它们不防直接改写数据库文件，也不拦截 `DROP TRIGGER` / `DROP TABLE`。直接改写**单行**内容、删除头部或中间的行、破坏 `seq` 连续性都会被 `Verify` 发现，但对上一条所述的整段后缀重算无能为力。
- 本包的写入口只有 `WithWriteTx`；`audit_log` 不应被本包之外的代码写入。

### 验证命令

```sh
go test ./kernel/internal/audit/ -count=1
CGO_ENABLED=1 go test -race ./kernel/internal/audit/   # Linux / macOS
```

测试覆盖：哈希固定向量与“每个字段都参与哈希”；`Append` 端到端复现向量并核对落库行；触发器拒绝 `UPDATE` / `DELETE` / `INSERT OR REPLACE`；脱敏（嵌套 map、数组内的 map、六个子串、大小写、值为 map 的敏感键、`keyring_backend` 不被误伤）；入参 map 不被修改；`int64(1<<62 + 1)` 精度保留；字段与大小边界；`MarshalJSON` 错误不泄露；`AppendTx` 提交、外层错误与 panic 回滚后不留记录且链接续；业务写入与审计的原子性；链尾损坏拒绝续写；并发 `Append` / `AppendTx` 加并发读与并发 `Verify`（写入期间每次校验都通过、链尾不回退，结束后记录数与链尾和落库内容、`Head` 一致）。

`Verify` / `Head`（M2.4b）：空链与正常链（`Verify` 链尾等于 `Head`，并与独立实现的校验循环交叉确认）；分别篡改 `payload`、`actor`、`action`、`ts_ns`、`hash`、`prev_hash`（含长度不对、首条非全零）与列类型被改写，以及删除中间 / 首行、链尾 `seq` 跳号、首行 `seq` 为负、多处篡改时只报最小 `seq`，均断言精确的 `Seq`、`ExpectedSeq` 与原因，且 `VerifyResult` 为零值；改写单行并重算该行 `hash` 在下一行被发现；错误文案不回显列的值；已知边界（末尾截断、整段后缀一致重算时 `Verify` 通过而 `Head` 与旧锚点不同）；链尾损坏时 `Head` 返回 `ErrCorruptTail`；调用前与流式读取中途取消 `ctx` 都返回普通错误。

## 配置存储（M2.5：config_kv 与同事务审计）

`kernel/internal/config` 在 `store` 与 `audit` 之上提供按命名空间分组的 JSON 键值配置，每次变更与一条审计记录在**同一个写事务**里提交。它依赖 `store`、`audit` 与 `manifest`（只用 `manifest` 导出的校验函数），不依赖 `secrets`、`scheduler`、`eventbus` 与插件运行时层；目前的调用方是 daemon：`kernel` 命名空间下的 `plugins.disabled`（停用插件列表，M3.3）由启动时读取、并经控制 API 的 `StopPlugin` / `StartPlugin` 以 `actor = user` 写入；`marketdata.watchlist`（自选名单，升序、去重的 JSON 字符串数组，见 [行情契约与基础类型](marketdata.md) 的“名单”）只经 `kernel/internal/marketdata/universe` 读写，经控制 API 的 `UpdateWatchlist` 以 `actor = user` 写入。其余键与插件命名空间尚无调用方。

> **严禁在配置存储里存放密钥。** 值以明文保存在 `duohelm.db` 里，会随数据库文件被备份与拷贝。密钥、口令、令牌、私钥一律走密钥库（`secrets`，M2.6），不得写入配置。审计只记值的 SHA-256 摘要而不记原值，是避免误存的敏感配置再被复制进审计日志的兜底，不是许可；本包无法也不尝试识别值是否敏感。

### 表结构（迁移 `0020_config.sql`）

```sql
CREATE TABLE config_kv (
  namespace      TEXT    NOT NULL,   -- "kernel" 或插件 id
  key            TEXT    NOT NULL,   -- manifest.ValidateIdentifier 的格式
  value          BLOB    NOT NULL,   -- 合法 JSON 的原始字节，不超过 64 KiB
  updated_at_ns  INTEGER NOT NULL,   -- UTC 纳秒时间戳
  PRIMARY KEY (namespace, key)
);
```

### 命名与值约定

- `namespace`：字面量 `kernel`，或经 `manifest.ValidatePluginID` 校验的插件 id（`kernel` 不满足插件 id 的“至少两段”格式，两类命名空间不冲突）。
- `key`：经 `manifest.ValidateIdentifier` 校验（与清单 `permissions.config` 单项的口径一致，最长 128 字节）。**格式只以 `manifest` 为唯一真相源，不复制正则**；`guard_test.go` 禁止本包的非测试代码导入 `regexp`。
- `value`：必须是合法 JSON（`encoding/json.Valid`，空串不合法；`null` 与标量合法），不超过 **64 KiB**（恰好 65536 字节可写，多 1 字节拒绝）；按调用方给出的原始字节原样保存与返回，不重新格式化。校验失败的错误文案不回显值。

### 接口与错误

| 操作 | 行为 |
| --- | --- |
| `Get(ctx, ns, key)` | 返回 JSON 原始字节的副本；不存在返回 `ErrNotFound` |
| `Set(ctx, actor, ns, key, value)` | 新建或覆盖；对相同的值再次 `Set` 同样写审计并更新 `updated_at_ns` |
| `Delete(ctx, actor, ns, key)` | 删除；目标不存在返回 `ErrNotFound`（没有变更，不写审计） |
| `List(ctx, ns)` | 命名空间下的全部条目，按 `key` 的字节序排序；没有条目时返回空切片 |

参数不合规（`namespace` / `key` / `value`）返回满足 `errors.Is(err, ErrInvalid)` 的错误，没有发生任何读写。读取失败一律是错误，绝不当作“不存在”或“空”。`updated_at_ns` 经可注入的 `audit.Clock` 在写事务内读取（`nil` 时用 `audit.SystemClock`），本包不直接读系统时间。

### 同事务审计

`Set` / `Delete` 在同一个 `store.WithWriteTx` 里依次：读取旧值 → 写 `config_kv` → 调用 `audit.AppendTx`。**任一步失败（含审计失败、非法 `actor`）整个事务回滚，配置与审计都不落库**，也不消耗审计 `seq`。审计记录：

- `action = "config.change"`，`actor` 由调用方传入（`kernel`、`plugin:<插件 id>`，按审计日志的字段约定校验）；
- `payload` **只含**五个字段：`namespace`、`key`、`op`（`"set"` 或 `"delete"`）、`old_sha256`、`new_sha256`。两个摘要是值原始字节的 SHA-256 小写十六进制；首次 `Set`（没有旧值）时 `old_sha256` 为 `null`，`delete` 时 `new_sha256` 为 `null`。**不记原值**。这五个键名都不含审计脱敏的敏感子串，不会被替换成 `"[REDACTED]"`。

### 已知限制

- 不识别敏感值、不限制键的数量、不做 JSON 语义或模式校验；单个值 ≤ 64 KiB。
- `config_kv` 只应经 `config` 包写入（写入口是 `WithWriteTx`）；直接改写数据库文件不会留下审计，也不会被 `audit.Verify` 发现（它只校验审计链本身）。

### 验证命令

```sh
go test ./kernel/internal/config/ -count=1
CGO_ENABLED=1 go test -race ./kernel/internal/config/   # Linux / macOS
```

测试覆盖：命名空间与键的格式正反例（含空串、大小写、末尾换行、超长 129 字节、非 ASCII，对 `Get` / `Set` / `Delete` 全部拒绝且不落配置与审计）；值的合法与非法 JSON、恰好 64 KiB 与超 1 字节、值原样返回且调用方改切片不影响存储、错误文案不回显值；覆盖、命名空间隔离、`updated_at_ns` 取自假时钟；`List` 按字节序排序与命名空间隔离；`Delete` 不存在返回 `ErrNotFound` 且不写审计；审计 `payload` 逐字节比对（含首次 `Set`、覆盖、`delete`、插件 actor，且不含原值）；**审计失败的原子性**（在 `audit_log` 上建 `BEFORE INSERT` 触发器注入真实失败，`Set` 新键 / 覆盖与 `Delete` 后配置与审计都未变化，移除触发器后同样操作成功且链无空洞）与非法 `actor` 回滚；多次 `Set` / `Delete` 后 `audit.Verify` 通过且记录数吻合；并发写加并发读后配置与审计一致；读取失败（表被删）不被当作“不存在”；`config_kv` 的列定义与迁移版本。

## 已配对网关存储（Issue #85 G1c：gateway_peers 与 PeerStore）

`kernel/internal/gatewayclient` 的 `PeerStore` 在 `store`、`audit` 与 `secrets` 之上持久化“内核已配对的跨机网关”（迁移 `0050_gateway.sql`）。同一个包里的 `Manager`（Issue #85 G3a-1，见下文“网关客户端骨架与配对流程”一节）在它之上提供配对、mTLS 建连、常驻心跳与 Fail-Closed 重连对账（G3a-2）；daemon 已在 G3b-1 装配它（`kernel/cmd/duohelm/gateway.go`；控制 API 的网关 RPC 见 [控制 API](control-api.md) 的“跨机网关（Issue #85 G3b-1）”）。

- **表 `gateway_peers`**：`gateway_id`（主键，网关生成，服务端叶证书指纹前 16 字节的小写十六进制，32 字符）、`name`、`addr`（`host:port`）、`server_fingerprint`（固定的服务端叶证书 SHA-256 指纹）、`client_cert_pem`（内核客户端叶证书，公开信息）、`client_fingerprint`、`secret_key_id`（密钥库里私钥条目的 id，恒为 `gw.key.<gateway_id>`）、`enabled`（`CHECK IN (0, 1)`）、`paired_at_ns`。**私钥绝不进表、审计、日志或错误信息**：它只存入 `secrets`。
- **`SavePeer`**：校验输入（含证书与私钥是否匹配，指纹由证书算出）→ 先写私钥 → 在同一个 `WithWriteTx` 里写表与 `gateway.pair` 审计；事务失败则回滚删除刚写入的私钥（确认表里没有该行才删；删除失败返回 `ErrKeyCleanup`）。同一 `gateway_id` 已存在返回 `ErrPeerExists`，不覆盖已有私钥。
- **`DeletePeer`**：同一写事务里删表并写 `gateway.unpair` 审计，提交后删私钥（不受调用方 ctx 取消影响；条目已缺失不算错误，其他失败返回 `ErrKeyCleanup`，此时网关已解除配对）。
- **`ListPeers` / `GetPeer` / `LoadClientCert`**：读取按动态类型严格校验整行（指纹规范、证书与指纹一致、`secret_key_id` 恰为 `gw.key.<gateway_id>`），不合法返回 `ErrCorruptPeer`，不当作“没有”；`LoadClientCert` 用表里的证书与密钥库里的私钥组装 `tls.Certificate`，二者不匹配同样是 `ErrCorruptPeer`。
- **Fail-Closed**：密钥库不可用（`NewPeerStore` 收到 nil，对应 `--secrets-backend none`）时，`SavePeer`、`DeletePeer`、`LoadClientCert` 返回 `ErrSecretsUnavailable`，不写表、不写审计、不读私钥；`ListPeers` / `GetPeer` 只读公开信息，不受影响。
- **审计**：`gateway.pair` payload 含 `gateway_id`、`name`、`addr`、`server_fingerprint`、`client_fingerprint`；`gateway.unpair` 含前四项；都不含私钥与私钥条目 id。
- 真相源：[`kernel/internal/gatewayclient/store.go`](../../kernel/internal/gatewayclient/store.go)、[`doc.go`](../../kernel/internal/gatewayclient/doc.go)、[`0050_gateway.sql`](../../kernel/internal/store/migrations/0050_gateway.sql)；测试 [`store_test.go`](../../kernel/internal/gatewayclient/store_test.go) 与 `guard_test.go`（非测试代码不得直接读取系统时间）。`archtest` 对该包的依赖方向规则：R24 限定谁能导入 `internal/egress`，R26 固定它的依赖面，R27 限定只有 `kernel/cmd/duohelm` 可以直接导入它，R28 禁止内核任何包依赖 `gateway`（见 [跨机网关](gateway.md)）。

### 网关客户端骨架与配对流程（Issue #85 G3a-1）

- **状态**：`locked`（密钥库不可用，不连接）、`offline`、`reconciling`（已建连、未完成对账与急停同步，仍拒绝转发）、`online`。只有 `online` 时 `Client.Conn` 返回连接，其余返回满足 `errors.Is(err, ErrGatewayOffline)` 的错误（`locked` 另满足 `ErrSecretsUnavailable`）。建连成功后先处于 `reconciling`，由常驻会话完成心跳与对账后才切到 `online`（见下文“常驻心跳、Fail-Closed 与重连对账”）。
- **出站**：所有拨号只经 `internal/egress`，白名单 = 已启用的 `gateway_peers.addr` ∪ 正在进行的 `Pair` 目标，每次拨号重新求值（解除配对 / 禁用立即生效，读表失败只保留 `Pair` 目标）；gRPC 用 `passthrough:///` 目标与 `grpc.WithNoProxy()`。
- **`Manager.Pair`**：本地校验全部先于任何联网与密钥生成（密钥库可用、名称与地址合法、配对码可解析、给定的完整指纹必须匹配配对码内嵌前缀，失败不联网）；握手用 `gwcrypto.NewPairingClientTLSConfig` 强制服务端指纹前缀（冒名服务端收不到配对码）；响应里的 `server_cert_fingerprint` 必须等于握手所见证书、`gateway_id` 必须是该指纹前 16 字节；通过后经 `PeerStore.SavePeer` 持久化（审计 actor 为 `user`，配对码与私钥不进审计、日志与错误）。网关已消耗配对码但内核持久化失败时返回 `ErrPairingPersist`，须在网关本机 `unpair` 后重配。非回环且非私网（`100.64.0.0/10`、`fc00::/7` 视为虚拟内网）地址在结果里附跨公网风险提示。
- **已配对网关建连**：服务端叶证书指纹固定为配对时记录的值；建连后用受保护的 `GetGatewayStatus` 确认网关接受了内核证书且 `gateway_id` 一致。
- **锁定态**：`NewManager` 不带密钥库时所有网关为 `locked`；`Manager.Unlock` / `WatchUnlock` 接收解锁通知后转为 `offline` 并自动启动连接；daemon 以 `--secrets-deferred-unlock` 启动时，订阅 `secrets.lock_state` 事件并在解锁时调用 `Manager.Unlock`（Issue #86 R2c，见 [密钥库](secrets.md)；重新锁回不会断开已在线的连接）。
- 真相源：[`manager.go`](../../kernel/internal/gatewayclient/manager.go)、[`pair.go`](../../kernel/internal/gatewayclient/pair.go)、[`dial.go`](../../kernel/internal/gatewayclient/dial.go)、[`state.go`](../../kernel/internal/gatewayclient/state.go)；测试 [`manager_test.go`](../../kernel/internal/gatewayclient/manager_test.go) 与 [`fakegw_test.go`](../../kernel/internal/gatewayclient/fakegw_test.go)（内核测试不能导入 `gateway/internal/...`，用基于 `gwcrypto` 与生成契约的最小假网关）。

### 常驻心跳、Fail-Closed 与重连对账（Issue #85 G3a-2）

- **常驻会话**：`Manager.Start` / `Unlock` 为每个已启用且未 `locked` 的网关启动一个 goroutine（`session.go`，Start 立即返回，可重复调用以纳入新配对的网关）；`Manager.Close` / `Client.Close` 取消并等待它们退出，已 Close 的 Client 不再被拉起，拨号期间被 Close 的连接不会挂载。
- **上线条件**：建连 → 建立 `Heartbeat` 流并立即发 `seq=1` 的 Ping → 收到第一条 Pong（协议要求同步必须在心跳流建立之后）→ 发 `SyncSafetyState`（`halted` 为发送瞬间的 `ManagerConfig.HaltState()`，`reconcile_nonce` 为 16 字节随机数的十六进制）→ 响应的 nonce 原样回显、安全快照存在、网关确认的 `halted` 与所发一致、`isolated=false` 才转 `online`；任一项不满足都不上线并退避重连。确认必须是“最新”的：同步在途期间急停状态变化（收到 `HaltChanged` 通知，或网关确认的 `halted` 已不等于内核当前 `HaltState()`）时这次确认已过期，先补推最新状态并保持 `reconciling`，最新状态被确认后才转 `online`（online 之后的同类变化同样补推）。对账期间 `reconciling` 仍拒绝转发，心跳超时在对账期间同样生效。
- **Fail-Closed**：心跳间隔默认 5 秒、超时默认 15 秒（`HeartbeatTimeout` 必须大于 `HeartbeatInterval`，均可配置）。超过超时没有任何合法 Pong、流断开、Pong 的 `seq` 为 0 / 未严格递增 / 大于已发出的最大 seq、Pong 缺少安全状态或 `isolated=true`、任何一次同步失败或未被确认，一律置 `offline`（先改状态并发布事件，再关闭连接取消在途调用），`Client.Conn` 立即返回 `ErrGatewayOffline`。`Ping` 与 `Send` 在独立 goroutine 里，Send 卡住不影响超时判定。
- **指数退避**：`ReconnectInitial`（默认 1s）起每次失败翻倍，上限 `ReconnectMax`（默认 30s，不得小于初值），一次会话到达 `online` 后重置；等待用注入的 `Timers`。没有抖动（单内核对单网关，不存在惊群）。
- **急停同步**：daemon 在急停 / 解除后调用 `Manager.HaltChanged`（`HaltState` 必填，不接受 nil，绝不默认“未急停”），每个已建连网关的会话重读急停状态并推送 `SyncSafetyState`（通知被合并；推送进行中再次变化会在其后补推）；推送失败按失联处理。Pong 回报的 `halted` 与内核当前不一致时同样重新同步。离线网关不推送，重连对账时带当时的急停状态。`execution_disabled`（网关本地开关）只是网关的信息，不影响内核侧状态。
- **事件**：状态每次变化（`Previous` ≠ `State`）在事件总线发布 `gateway.state`，Payload 为按值的 `StateEvent{GatewayID, State, Previous, Reason}`；在状态变化的同一临界区内发布，顺序与状态一致；`Reason` 不含配对码、私钥与证书内容。登记在 [eventbus.md](eventbus.md) 的 Topic 清单。
- **时间可注入**：心跳节拍、超时与退避只经 `Timers` / `Clock`（`clock.go` 是唯一允许直接用 `time` 定时器的文件，由 `guard_test.go` 机械检查）；测试用与假时钟联动的假定时器推进，不靠 sleep。
- 真相源：[`session.go`](../../kernel/internal/gatewayclient/session.go)、[`event.go`](../../kernel/internal/gatewayclient/event.go)、[`clock.go`](../../kernel/internal/gatewayclient/clock.go)、[`manager.go`](../../kernel/internal/gatewayclient/manager.go)、[`doc.go`](../../kernel/internal/gatewayclient/doc.go)；测试 [`session_test.go`](../../kernel/internal/gatewayclient/session_test.go)（真实 mTLS + gRPC 的假网关，覆盖断流 / 静默断网 Fail-Closed、未核对前拒收、对账恢复、急停全量推送、可注入时钟下的退避序列与协议违规）。
- 真实 `duohelm` 与真实 `duohelm-gateway`（进程内模拟回声后端）两个独立进程的端到端（配对 → 在线 → 急停同步 → 停网关 Fail-Closed → 重启重连）由 G3b-2 的 `kernel/cmd/duohelm/e2e_gateway_test.go` 覆盖；该测试只经命令行观察网关的安全状态，不经 `EchoService` 实际转发调用（那是探针 P6，G4a）。尚未覆盖：托管真实 `sim-echo` 子进程的后端（G2e）与三平台探针 P6（G4a）；daemon 装配、`HaltChanged` 的调用接线与控制 API 事件映射已由 G3b-1 落地并经 `kernel/cmd/duohelm/gateway_test.go`（真实 daemon 对假 mTLS 网关）覆盖。

## 远程管理存储（Issue #86 R1a：remote_settings、remote_devices、remote_passkeys 与 remote.Store）

`kernel/internal/remote` 的 `Store` 在 `store` 与 `audit` 之上持久化“远程网页管理”的配置、已配对设备与设备 Passkey（迁移 `0060_remote.sql`）。目前有存储层（R1a）、强制 TLS 层（R1b，见下文“强制 TLS 层”要点）、一次性配对、Cookie 会话、防暴力限速和角色权限矩阵（R1c，见下文“配对、会话与角色矩阵”要点）与请求安全中间件及远程审计上下文（R2a，见下文“请求安全中间件”要点）、高危操作授权令牌与本机一次性确认码（R2b-1，见下文“高危操作二次验证”要点）与 WebAuthn 数据解析与验签纯函数（R2b-2a，见下文“WebAuthn 解析与验签原语”要点）：Passkey 注册 / 断言流程与授权令牌签发（R2b-2b，见下文“Passkey 注册与断言流程”要点），HTTPS 服务封装、会话信息与远程解锁接口（R3a-1，见下文“HTTPS 服务封装与远程自有接口”要点）已在同一个包里落地；daemon 装配与热生效启停控制器（R3a-2）在 `kernel/cmd/duohelm`（见下文“daemon 装配与热生效控制器”要点）。

- **表 `remote_settings`**：至多一行（`id` 固定为 1，`CHECK (id = 1)`）；没有这一行视为默认配置——未启用。字段：`enabled`（`CHECK IN (0, 1)`，默认 0）、`listen_addr`（`host:port`，未启用时可为空串）、`tls_mode`（`auto_ca` / `files`）、`tls_cert_path` / `tls_key_path`（`files` 模式的绝对路径，只存路径不存私钥；`auto_ca` 模式必须为空）、`allowed_hosts_json`（小写、不重复、至多 32 项的 JSON 字符串数组）、`updated_at_ns`。
- **表 `remote_devices`**：`device_id`（主键，16 字节随机数的小写十六进制）、`name`、`role`（`CHECK IN ('readonly', 'ops', 'admin')`）、`session_token_hash`（会话 Cookie 的 SHA-256 小写十六进制，`CHECK (length = 64)` 加唯一索引，**只存哈希，Cookie 明文不进库、审计与日志**）、`created_at_ns`、`last_seen_ns`、`revoked_at_ns`（非空即立即失效；行永不删除）。
- **表 `remote_passkeys`**：`cred_id`（主键，base64url 无填充）、`device_id`（外键引用 `remote_devices`）、`public_key_cose`（BLOB）、`sign_count`（`CHECK >= 0`，Go 侧限 32 位无符号）、`rp_id`、`created_at_ns`、`revoked_at_ns`。只存公钥与凭据 ID。
- **写操作与同事务审计**：`Enable` / `Disable` / `Pair` / `Revoke` / `RegisterPasskey` 都只经 `store.WithWriteTx`，在同一个写事务里写表并经 `audit.AppendTx` 写审计（action 依次为 `remote.enable` / `remote.disable` / `remote.pair` / `remote.revoke` / `remote.passkey_register`）；审计写入失败整个事务回滚，表不变。`Revoke` 在同一事务里把该设备全部有效 Passkey 一并标记失效（审计 payload 含 `passkeys_revoked`）。payload 固定含 `client`，来源地址非空时含 `remote_addr`；不含会话令牌哈希与 Passkey 公钥。
- **幂等与边界**：`Disable` 在本来就未启用（含没有行）时、`Revoke` 在设备已吊销时都是空操作，不写库、不写审计；`Enable` 在已启用时再次调用即修改配置，同样写审计。`Disable` 只读 `enabled` 一列，配置损坏时也必须能关闭。`RegisterPasskey` 要求设备存在、未吊销且是 `admin`。监听地址是否回环、非回环是否必须 TLS 由 `CheckListen` 判断（R1b，见下），一次性配对令牌与角色矩阵由 R1c 的 `Auth` / `Authorize` 判断，存储层 `Store` 不判断。
- **强制 TLS 层（R1b）**：`CheckListen(addr, mode)` 是“非回环必须 TLS”的唯一判定点：回环只认 IP 字面量（`127.0.0.0/8`、`::1`，含映射形式），`localhost` 与其他主机名、`0.0.0.0`、`::` 都按非回环处理；`mode` 为 `auto_ca` / `files` 时任何地址放行（回环同样可用 HTTPS），`mode` 为空（没有 TLS 配置）只有回环地址放行，非回环返回同时满足 `ErrTLSRequired` 与 `ErrInvalid` 的错误，未知取值返回 `ErrInvalid`。`TLSOptions` 没有任何布尔字段或“跳过 / 明文 / 不安全”类字段（`tlscheck_test.go` 机械检查字段名与类型，并禁止非测试源码出现 `InsecureSkipVerify` 与 `ListenAndServe`；它只检查标识符，不分析数据流），`NewTLS` 不接受空 `mode`。`TLS.TLSConfig()` 经 `GetCertificate` 取证书（最低 TLS 1.2），**不启动 goroutine 或定时器**：每次握手取证书时若距上次检查已达轮询间隔（默认 30 秒，可注入时钟）就检查一次，`Reload()` 可立即检查。`files` 模式读取证书与私钥全文取 SHA-256，内容变化才解析并校验（证书与私钥匹配、已生效、未过期）后替换；任何失败（缺失、半截写入、不匹配、过期）保留旧证书并记一条错误日志（同样的错误不重复记，日志不含私钥内容），首次加载失败让 `NewTLS` 报错；`files` 模式不校验用户私钥文件的权限（可能是只读共享的 root 属主文件）。`auto_ca` 模式在数据目录（必须已存在）下建私有子目录 `remote-tls`（POSIX `0700` 且属主为当前用户、Windows 经 `winacl.SetPrivateDir` 的受保护 DACL；已存在但过宽、属主不对或是符号链接时拒绝，不自动修改），首次生成 ECDSA P-256 的 CA（10 年，`MaxPathLen = 0`）与服务端证书（1 年，SAN 含 `localhost`、`127.0.0.1`、`::1`、监听主机、`allowed_hosts`），`ca.key` / `server.key` 等文件 POSIX `0600`、Windows 按句柄校验 DACL；之后复用同一 CA，服务端证书的 SAN 与期望不同、不能被 CA 验证、损坏、私钥权限过宽或 30 天内到期时用同一 CA 重签（含运行中的轮询续签）。**不会静默重建 CA**：`ca.pem` 存在而 `ca.key` 缺失 / 损坏 / 不匹配或 CA 已过期都报错并提示删除子目录后重新信任；`TLS.CACertPEM()` 与 `ReadCACert(dataDir)`（服务未运行时读取，不校验有效期）导出 CA 公钥 PEM。已知边界：`localhost` 不算回环；运行中不会因 `allowed_hosts` 变化重签（改配置须重建 `TLS`，属 R3a-2 的热生效）；用户私钥的 Fail-Closed 只覆盖本包生成的文件。
- **Fail-Closed**：读取按动态类型严格校验整行（角色、哈希格式、时间戳为正、Host 列表为字符串数组、`files` 模式路径等），不合法返回 `ErrCorrupt`，绝不当作“没有”或默认值；写入前对新值使用同一套校验。
- **配对、会话与角色矩阵（R1c）**：
  - **一次性配对令牌**（`pairing.go`）：只在内存维护（不落盘，重启全部失效），32 字节 `crypto/rand` 熵（43 个 base64url 字符），内存里只存 SHA-256；默认 5 分钟有效（上限 1 小时，可注入时钟，恰到期即无效），至多同时 64 个未兑换。`Peek` 只读检查、绝不消费；`consume` 原子删除，并发兑换同一令牌至多一个成功。格式、不存在、已过期、已使用对外不可区分（`ErrPairInvalid`）；格式检查逐字节核对字符集（标准库 base64 会静默忽略 `\r` / `\n`）。
  - **`/pair/<token>`**（`pairhttp.go`，`Auth.PairHandler()` 挂在 `/pair/`）：`GET` / `HEAD` 只渲染确认页（设备名与角色，令牌不出现在页面正文，响应带 `no-store`、`no-referrer`、禁止嵌入的头），不消费令牌，防聊天软件链接预览提前用掉它；`POST` 才兑换：消费令牌、生成 32 字节随机会话令牌、经 `Store.Pair` 同事务写库与 `remote.pair` 审计（actor `user`、client `web`、remote_addr 只含 IP），成功 303 到 `/`。令牌先消费后写库，写库失败令牌已作废须重新生成。路径格式不对 404 且不计失败；令牌无效 404 并按来源计一次失败（`GET` 探测同样计）；其他方法 405。
  - **会话 Cookie**：HTTPS 下名为 `__Host-duohelm_session`（`Secure; HttpOnly; SameSite=Strict; Path=/`，无 `Domain`）；回环明文 HTTP 名为 `duohelm_session`（`HttpOnly; SameSite=Strict; Path=/`，无 `Secure`）。认证只认当前传输对应的那个名字，同名 Cookie 出现多个一律拒绝；库里只有会话令牌的 SHA-256（`Store.DeviceByTokenHash`），**回环访问同样必须先配对**。每次认证都查库，所以吊销下一次请求即 401；会话自配对时刻起算 `SessionTTL`（默认 30 天，注入时钟，库里没有过期列）后失效。非 TLS 且本地监听地址不是回环（或取不到本地地址）的明文请求一律拒绝（`ErrInsecureTransport`，配对页 403），是对 `CheckListen` 的纵深防御。读库失败 / 行不合法返回非 `ErrUnauthenticated` 的错误（调用方按 500），绝不当作已认证或未认证。
  - **防暴力限速**（`ratelimit.go`）：按来源 + 全局桶，窗口 5 分钟内同一来源失败 5 次、全局失败 50 次即临时锁定 15 分钟（注入时钟），锁定期间 429 + `Retry-After`、有效令牌不被消费、失败不累计也不续期，到期自动恢复；成功兑换清掉该来源的失败计数（不清全局桶）。来源键：IPv4 取地址（IPv4-mapped 先还原），IPv6 取所在 /64，无法解析的落入共享 `unknown` 桶，追踪来源数超 4096 后新来源共用 `overflow` 桶。每次锁定在锁定生效后写 `remote.auth_lockout` 审计（actor `system`、client `web`，payload 含 `scope`（`ip` / `global`）、`source`、`failures`、`window_ns`、`lockout_ns`、`locked_until_ns`，不含任何令牌；审计失败只记日志，不撤销锁定）。普通 Cookie 认证失败不计入限速（256 位熵不可猜，计入只会让攻击者借全局桶锁死已配对设备）。
  - **角色裁决**（`authz.go`）：`Authorize(role, method) (allowed, requireReauth)` 白名单、默认拒绝，method 是完整 Procedure 名（精确匹配）。`readonly`：`GetStatus` / `ListPlugins` / `ListTasks` / `ListTaskRuns` / `ListAudit` / `VerifyAudit` / `GetHalt` / `WatchEvents` / `ListGateways` 与 **`Halt`（急停对所有角色开放）**；`ops` 增 `StartPlugin` / `StopPlugin` / `PausePlugin`；`admin` 增 `Resume` / `PairGateway` / `UnpairGateway` 与远程解锁密钥库（`MethodUnlockSecrets`，`Server` 的 `UnlockSecrets` 处理器），这四项 `requireReauth = true`，其余为 false。`Shutdown`（Issue #87 P8.0）是本机专用方法，登记在 `localOnly` 而不在角色表，对任何角色恒 `(false, false)`；未登记的方法与未知角色一律 `(false, false)`；`authz_test.go` 遍历 `KernelService` 描述符的全部方法，对照独立手写的期望矩阵逐角色断言，新增方法未登记、或表里留有已不存在的方法都会失败。
  - 边界：`Authorize` 由 R3a-1 的 `Server` 接到 `/api` 与远程自有接口（见下文）；本层不接受来自反向代理的转发头，来源只取 `RemoteAddr`。
- **请求安全中间件（R2a）**（`middleware.go`、`auditctx.go`）：`Security` 由 `NewSecurity(SecurityOptions)` 构造；`Guard`（前三步，不要 Cookie，供 `/pair/` 等入口使用）、`Authenticate`（第四步）与把二者串起来的 `Handler`。校验顺序固定，前三步任一失败直接 **HTTP 403**、响应不带任何 `Access-Control-*` 头、不进入下游，原因只写日志（日志的 `path` 字段对 `/pair/<token>` 脱敏为 `/pair/[REDACTED]`：被拒绝时一次性配对令牌尚未消费仍然有效，判断同样先 `path.Clean` 再小写，`/./pair/`、`//pair/`、`/PAIR/` 与百分号编码变体都命中；非配对路径原样记录）：
  1. **`Host` 白名单**（防 DNS 重绑定）：回环 IP 字面量（含 IPv4-mapped）与 `localhost` 恒允许，其余必须命中 `SecurityOptions.AllowedHosts()`（每个请求读取一次，供热生效）；列表项不带端口时匹配任意端口、带端口时端口须相同；空、含非法字符、带 userinfo、尾点、裸 IPv6、端口非法（`0`、超 65535、前导零、`+`）的 `Host` 一律拒绝；回环端口不核对（`ssh -L` 转发端口可以与监听端口不同）。
  2. **`noFramedAPI`**：路径（先 `path.Clean` 再小写，`/./api`、`//api`、`/API` 都按 API 处理）属 `/api` 时，任一 `Origin` 取值为 `null`、任一 `Sec-Fetch-Dest` 为 `iframe` / `frame`（另含 `embed` / `object`）、任一 `Sec-Fetch-Site` 为 `cross-site`，一律 403（头值不区分大小写，多值逐个检查）。
  3. **`POST` 与同源 `Origin`**：`/api` 只接受 `POST`（`GET` / `PUT` / `OPTIONS` 预检都是 403，所以不存在 CORS 放行）；其他路径上除 `GET` / `HEAD` 以外的方法同样视为修改类（含 `POST /pair/<token>`，防跨站配对）。修改类请求必须**恰好一个** `Origin` 且与 `<scheme>://<小写 Host>` 严格相同（TLS 为 `https`，回环明文为 `http`；带路径、不同端口、子域、降级为 `http` 都不同源）；缺少 `Origin` 时只有 `Sec-Fetch-Site` 恰为 `same-origin` 才放行（`same-site`、`none`、缺失都拒绝）。口径比 Issue 原文“缺失 `Origin` 的跨站写请求拒绝”更严：无法证明同源就拒绝。
  4. **设备 Cookie**（`Authenticate`）：经 `Auth.Authenticate` 按哈希查设备，再对库里的哈希与请求哈希做一次 `subtle.ConstantTimeCompare`（纵深防御），核对未吊销与未过期；没有有效会话 401（Connect 客户端收到 `unauthenticated`）、非回环明文 403、读库失败 500，绝不放行。认证成功后 `Store.TouchDevice` 节流更新 `last_seen_ns`（默认至少间隔 1 分钟，节流判定在 `UPDATE` 的 `WHERE` 里，已吊销设备不会被更新；它不写审计——高频且不是状态变更；写失败只记日志）。
- **远程审计上下文（R2a）**：认证成功后构造 `AuditInfo{Client: "web", DeviceID, Role, RemoteAddr, ReauthCredID}`（`RemoteAddr` 只取 `RemoteAddr` 的 IP、无端口，无法解析时为空，不信任 `X-Forwarded-For`），放进请求 context（`AuditInfoFrom`、`DeviceFrom`），并调用 `SecurityOptions.InjectAudit`。本包因 `archtest` R17 不能导入 `api`，所以注入由 daemon 提供适配器完成（`api.WithAuditMeta(api.WithClient(ctx, info.Client), info.Meta())`），`api` 与 `halt` 写出的审计就带上 `client`、`device_id`、`role`、`remote_addr`；`Meta()` 的键名不含会被审计脱敏的子串。`reauth_cred_id` 只在二次验证层校验授权令牌通过后经 `Security.WithReauthCredID(ctx, credID)` 追加（再次调用注入钩子；没有 `AuditInfo` 的 context 或空 cred_id 原样返回）。中间件不包装 `http.ResponseWriter`，流式响应的 `Flusher` 不受影响。`ReauthMethod`（`passkey` / `confirm_code`）经 `Security.WithReauthGrant(ctx, grant)` 与 `reauth_cred_id` 一并追加，`Meta()` 带出 `reauth_method`（`WithReauthCredID` 是只带凭据 ID 的旧入口，保留）。已知边界：`Security` 本身不判断角色与二次验证，由 R3a-1 的 `Server` 在它之后串接 `Authorize` 与 `Reauth.Consume`；`Security` 的调用方只有 `Server`，尚无 daemon 装配（属 R3a-2）。
- **高危操作二次验证（R2b-1）**（`reauth.go`）：`Reauth`（`NewReauth(clock, limiter)`，`limiter` 通常是 `Auth.Limiter()`，使配对与二次验证共用同一组来源桶与全局桶；传 nil 用私有默认限速器）在内存里维护授权令牌与本机确认码，都不落盘（重启即失效）、内存只存 SHA-256、单次使用、时间只经注入时钟；不写审计也不写日志（令牌签发 / 确认码生成的审计由 R2b-2b（`Passkeys`）与 R3b 负责，锁定审计沿用 `remote.auth_lockout`）。
  - **授权令牌**：二次验证通过后签发 32 字节熵（43 字符 base64url）的令牌，默认 60 秒（`IssueToken` 的 ttl 上限 5 分钟），绑定 `device_id`（32 位小写十六进制）与**目标动作**（`Authorize` 登记为 `requireReauth` 的完整方法名，没有登记或不是高危的方法，含对所有角色开放的急停，签发返回 `ErrInvalid`；`reauth_test.go` 遍历规则表断言“恰好高危方法可签发”）。`requireReauth` 的方法在放行前必须 `Consume(token, deviceID, action)`：令牌格式不对、不存在、过期（恰在到期时刻即失效）、已使用、设备或动作不符一律 `ErrReauthInvalid`，彼此对外不可区分；令牌存在但绑定不符时同样被作废，不能拿同一枚令牌依次试探别的动作；并发消费至多一个成功。同一 (设备, 动作) 再次签发使上一枚未用令牌作废，有效令牌最多 256 个（`ErrTooManyReauthTokens`）。`ReauthGrant` 带二次验证路径（`passkey` / `confirm_code`，审计的 `reauth_method`）与路径 A 的 `CredID`（交给 `Security.WithReauthCredID`）。
  - **本机一次性确认码（路径 B）**：`CreateConfirmCode(ttl)` 供本机 RemoteAdminService（R3b）生成 8 位确认码（Crockford Base32 字符集 32 个字符，40 位熵，默认 2 分钟、上限 10 分钟，同时有效最多 8 个，`ErrTooManyConfirmCodes`）。远程端经 `RedeemConfirmCode(code, remoteAddr, deviceID, action)` 核销换取绑定该设备与动作的授权令牌：先校验绑定参数（非法返回 `ErrInvalid`，不碰确认码也不计失败），再查限速（来源或全局被锁定返回 `ErrLocked`，确认码不被消费也不计失败）；格式不对、不存在、过期、已使用返回 `ErrConfirmCodeInvalid`（不可区分）并计一次失败；成功时确认码作废（单次，并发核销至多一个成功）并清掉该来源的失败计数，令牌数已满时返回错误且确认码保留。输入容忍手抄的小写、空格与连字符，不做 `O`→`0` 之类的混淆字符映射。
  - **不泄露**：`ReauthToken` 与 `ConfirmCode` 的格式化（`%v` / `%+v` / `%#v` / `%s`）与 `slog` 输出都是 `[REDACTED]`，所有错误都是不含输入的固定文案；`reauth_test.go` 对全部失败路径与格式化 / JSON 日志输出断言不含明文。
- **WebAuthn 解析与验签原语（R2b-2a）**（`cbor.go`、`cose.go`、`webauthn.go`）：纯函数，不读时钟、不访问存储、不写日志与审计；门禁 `WEBAUTHN_LIB` 取 Issue 推荐的“自研最小实现”，不引入第三方依赖，所以没有新增 `archtest` 依赖规则。只支持 attestation `fmt = none`、ES256（ECDSA P-256 + SHA-256）与不含扩展的 authenticatorData。
  - **最小 CBOR 子集**：只认整数、byte string、text string 与 map（键只能是整数或 text）；拒绝不定长与保留的 additional info、数组、tag、浮点与 simple value、map 重复键、非法 UTF-8、超出 int64 的整数、超过 4 层的 map 嵌套、超过 32 项的 map、超过 16 KiB 的输入与尾部多余字节（含多余的 `}` / `]`）；声明长度先与剩余输入比较再取切片，不按声明长度分配内存。整数不要求最短编码（不同解码器不会因此读出不同的值）。
  - **COSE 与 authenticatorData**：`ParseCOSEKeyES256` 要求 kty = 2、alg = -7、crv = 1、x / y 恰 32 字节且经 `crypto/ecdh` 校验在曲线上，标签只允许这五个与 kid；`ParseAuthData` 解析 rpIdHash、标志位、大端 sign_count 与 attested credential data（凭据 ID 1–1023 字节、公钥必须恰好到数据末尾），ED（扩展）置位与 BS 置位而 BE 未置位拒绝，保留位被忽略；`ParseAttestationObject` 要求恰有 fmt / attStmt / authData 三项、fmt 为 none 且 attStmt 为空。
  - **clientDataJSON 与验签**：`VerifyClientData` 用 `json.Decoder` 的 Token 流逐键扫描（`encoding/json` 结构体解码会让重复键取末值、键名不区分大小写），重复键、类型不符、尾部多余内容都拒绝；challenge 必须是规范的 base64url（解码后重新编码须逐字节相同，因为标准库 `Strict()` 会忽略 `\r` / `\n`），与期望挑战常量时间比较；origin 逐字节相同，拒绝 `crossOrigin: true` 与 `topOrigin`。`VerifyAssertionSignature` 对 `authenticatorData || SHA-256(clientDataJSON)` 做 DER 编码的 ECDSA 验签（签名最长 72 字节）。`VerifyAssertion`（clientData → authenticatorData → rpIdHash → UP / UV → 验签）与 `VerifyRegistration`（clientData → attestation object → rpIdHash → UP / UV，返回可直接交给 `Store.RegisterPasskey` 的 base64url 凭据 ID 与原始 COSE 公钥）把步骤按固定顺序串起来，供 R2b-2b 的 `Passkeys` 调用。
  - **错误与不泄露**：拒绝都带哨兵 `ErrWebAuthnMalformed` / `ErrWebAuthnUnsupported` / `ErrWebAuthnMismatch` / `ErrWebAuthnFlags` / `ErrWebAuthnSignature`，文案只含位置与类别、不回显输入；调用方参数不合规（空 RP ID 或 origin、挑战不足 16 字节、非 P-256 公钥）返回 `ErrInvalid`。
  - **已知边界**：不验证 attestation 证书链（none 没有可验的东西）；不判断挑战是否过期或被重放，也不处理 sign_count 规则与 `remote.security` 审计（这些由 R2b-2b 的 `Passkeys` 与 `Store.AdvancePasskeySignCount` 负责）；ED 置位的 authenticatorData 一律拒绝，因为没有为扩展数据准备的解码器；测试向量由独立的最小 CBOR 编码器与现场生成的密钥构造，COSE 公钥另含 RFC 9052 示例坐标，没有来自真实认证器的抓包报文。
- **Passkey 注册与断言流程（R2b-2b）**（`passkey.go`、`passkey_store.go`）：`Passkeys`（`NewPasskeys(store, reauth, clock, opts)`，限速器默认与 `Reauth` 共用）在 R2b-2a 的纯函数之上组成路径 A，自己不接 HTTP，由 R3a-1 的 `Server` 解码请求后调用；只调用方法不读时钟之外的环境，挑战只在内存（重启即失效）。
  - **来源校验**：`CheckPasskeyOrigin(secure, host)` 要求请求经 TLS 且 `Host` 是非 IP 域名，RP ID 取小写主机名（无端口）、origin 取 `https://<小写 Host>`；明文 HTTP、IPv4 / IPv6 字面量（含 Tailscale `100.x.y.z` 与局域网 IP）、浏览器按 IPv4 解析的 `127.1` / `0x7f.1` / 末标签全数字的写法、不合法的 Host 一律返回 `*PasskeyUnavailableError`（`errors.Is(err, ErrPasskeyUnavailable)`，`Code` 为 `insecure_transport` / `ip_host` / `invalid_host`，`Hint` 指向本机 `duohelm remote confirm-code`）。四个流程方法都在签发或消耗挑战之前做这一步（完成类方法之前只先做 `device_id` 格式与来源锁定检查），所以纯 IP 访问不会签发挑战也不会消耗挑战。
  - **挑战**：32 字节随机数，按 (设备, 种类, 动作) 唯一（再次签发替换旧的）、默认 2 分钟（上限 10 分钟，恰在到期时刻即失效，时间经注入时钟）、同时最多 256 个（`ErrTooManyPasskeyChallenges`）。完成请求一开始就消耗挑战，不论后续校验成败：过期、重放、失败后重试都得到 `ErrPasskeyChallengeInvalid`（不可区分）；挑战还记录签发时的 RP ID 与 origin，完成时来源不同同样视为无效。挑战来自服务端状态而不是请求体，响应里的 `challenge` 只与它比对。
  - **注册**：`BeginRegistration` / `FinishRegistration` 只允许已认证且未吊销的 **admin** 设备为自身登记（设备角色与吊销状态每次重新读库；`device_id` 取自认证结果而非请求字段），要求 UP 与 UV，只存 COSE 公钥、`cred_id`、初始 `sign_count` 与 `rp_id`（经 `Store.RegisterPasskey`，写 `remote.passkey_register`）。已登记的凭据进 `ExcludeCredIDs`，重复登记返回 `ErrPasskeyExists`，并与其他注册失败一样计入限速、写 `remote.security` 审计（`passkey_registration_rejected`，含 `cred_id`），因为当前只支持 none attestation，调用方可构造任意凭据 ID 探测已登记者；`FinishRegistration` 的 `device_id` 格式不合法在限速与挑战之前返回 `ErrInvalid`（不写审计），`NewPasskeys` 在构造时校验 `TokenTTL` 在 `[0, MaxReauthTokenTTL]` 内。
  - **断言**：`BeginAssertion(req, action)` 的 `action` 必须是 `Authorize` 登记为 `requireReauth` 的方法，设备角色须允许它，且设备在当前域名下必须有有效 Passkey（否则 `ErrNoPasskey`，引导走确认码）；`FinishAssertion` 依次核对来源锁定 → 来源 → 挑战 → 设备（未吊销、角色）→ 凭据（存在、未失效、**属于本设备**、`rp_id` 等于当前 RP ID）→ `VerifyAssertion`（要求 UP 与 UV）→ sign_count → `Reauth.IssueToken(device, action, passkey, cred_id)`，令牌绑定设备与动作，路径 A 的 `ReauthGrant.CredID` 即这里的 `cred_id`。
  - **`sign_count` 规则**（`SignCountOK`、`Store.AdvancePasskeySignCount`）：存储值与收到值都为 0（iCloud 钥匙串、Google 密码管理器等同步型 Passkey 始终为 0）放行且不写库；否则收到值必须**严格大于**存储值并更新。读取、判定与更新在同一个写事务里，并发提交同一响应至多一个成功。回退（含相等、以及非零后回到 0）拒绝，在**同一事务**写一条 `remote.security` 审计（`reason = sign_count_regression`，含 `device_id`、`cred_id`、`stored`、`received`、`client`、`remote_addr`）后返回 `ErrSignCountRegression`；存储层另独立拒绝已失效的 Passkey 与已吊销设备的 Passkey（`ErrPasskeyRevoked` / `ErrDeviceRevoked`），作为 `Revoke` 同事务失效之外的纵深防御。
  - **失败与审计**：挑战无效、注册数据不通过、重复登记已有凭据、凭据 / 签名 / 数据不通过都计入限速器（来源与全局桶）并写 `remote.security` 审计（`Store.RecordSecurity`，`reason` 为 `passkey_challenge_invalid` / `passkey_registration_rejected` / `passkey_assertion_rejected`，含 `device_id` 与动作，凭据 ID 仅在格式合法时记录，**不含**挑战、签名、clientDataJSON 与公钥）；来源被锁定返回 `ErrLocked` 且挑战不被消耗；成功清掉该来源的失败计数。校验不通过返回 `ErrPasskeyInvalid`，同时满足底层的 `ErrWebAuthn*` 哨兵（凭据不存在 / 不属于本设备 / 已失效这类情形只有 `ErrPasskeyInvalid`，不可区分）。
  - **已知边界**：绑定 Passkey 只要求 admin 会话（Issue 规格如此，不要求事先通过二次验证），所以持有被盗 admin Cookie 的人能为自己登记一个 Passkey 并以此绕开本机确认码，R3a-1 的 `Server` 保持 Issue 规格（`BeginRegistration` / `FinishRegistration` 不要求授权令牌，只由 `Passkeys` 校验 admin），R3c 评估后结论是网页端不伪造服务端没有的约束：前端“绑定 Passkey”按钮只对 admin 开放，也不额外弹二次验证（要加必须先改服务端契约，前端只做体验层裁剪）；`rp_id` 与 origin 均由请求 `Host` 推出，不信任转发头，依赖 R2a 的 `Host` 白名单先行；不验证 attestation，所以无法按认证器型号限制 Passkey。调用方是 R3a-1 的 `Server`，daemon 装配见下文 R3a-2，浏览器端调用方是 R3c 的“设备与安全”页（`web/pages/remote.js`）。
- **HTTPS 服务封装与远程自有接口（R3a-1）**（`server.go`、`serverapi.go`）：`Server`（`NewServer(ServerOptions)`）把 `Security`、`Auth`、`Reauth`、`Passkeys` 与调用方注入的 R0 KernelService handler 装配成一个 `http.Handler` 与 `Serve(ln)`（先 `CheckListen`，有 TLS 配置时用 `TLS.TLSConfig()` 包装监听器；`http.Server.TLSConfig` 为空时 net/http 仍为 `Serve` 配置 h2，`TestServeAndShutdown` 用 `ForceAttemptHTTP2` 客户端断言 HTTPS 下协商到 HTTP/2）；它不读写 `remote_settings`、不决定启停（启停由 `kernel/cmd/duohelm` 的 `remoteController` 负责，见下一条），也因 `archtest` R17 不导入 `api`（handler 与路径由调用方注入，路径不得与 `OwnServicePrefix` 重叠）。
  - **路由**：`Security.Guard`（Host / 防嵌入 / POST + Origin）包在整个 `ServeMux` 外层，先于它的路径规范化重定向（`/api`、`//api/x`、`/./pair/x` 不会绕过校验得到 301 / 307）；`/pair/` → `Auth.PairHandler`；`/api/` → `Security.Authenticate`（Cookie）→ `Authorize`（拒绝 403 `permission_denied`）→ 需要二次验证的方法用请求头 `Duohelm-Reauth-Token` 经 `Reauth.Consume(token, device, 完整方法名)` 核验（失败 403 并带 `Duohelm-Reauth: required`）→ 删除该头 → `Security.WithReauthGrant` 把授权方式写进审计上下文 → `http.StripPrefix("/api")` 交给注入的 handler；`/api/` 下既不属注入 handler 也不属自有接口的路径返回 404（用 `CodeNotFound`，Connect 的 `Unimplemented` 会变成 501）；其余路径是 `web.Files()` 的只读静态前端（仅 `GET` / `HEAD`，目录不列出，`/api` 的大小写变体不回退到前端）。
  - **安全响应头**：外层中间件给**每个**响应（含 403 / 404 / 405 与明文拒绝）设置 `Content-Security-Policy`（`default-src 'self'`、`script-src 'self'`、`object-src 'none'`、`base-uri 'none'`、`form-action 'none'`、`frame-ancestors 'none'`，无内联脚本与 `unsafe-*`）、`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`、`Cross-Origin-Opener-Policy` / `Cross-Origin-Resource-Policy`、`Permissions-Policy` 与 `Cache-Control: no-store`（静态文件改为 `no-cache`；`http.FileServer` 在错误响应上会删除 `Cache-Control`，所以静态 404 不保证带它）；`Strict-Transport-Security` 只在 TLS 且 `Host` 非回环时发送。非 TLS 且来源非回环的请求在 `Server` 里再拒绝一次（403），是对 `CheckListen` 的纵深防御。
  - **远程自有接口**（前缀 `/duohelm.remote.v1/`，在 `/api` 之下，共 7 个，都只收 POST；除下述例外外是 `application/json`，请求体上限 64 KiB、不接受未知字段与尾部内容；`GetSession` 与 `BeginRegistration` 不读请求体、不校验 Content-Type，`UnlockSecrets` 用 `application/octet-stream`）：`GetSession`（只读，所有角色）、`UnlockSecrets`、`RedeemConfirmCode`、`BeginAssertion` / `FinishAssertion`、`BeginRegistration` / `FinishRegistration`。**没有**修改 `remote_settings`、启停远程、创建配对链接或修改角色的接口，这些仍只经本机 RemoteAdminService（R3b）；`TestRemotePortHasNoConfigEndpoints` 同时锁定自有路由集合与“配置类名字”黑名单。除 `UnlockSecrets` 外自有接口不进 `rules` 表（`authz_test` 固定其规模），其权限由 `Server` 的处理器与 `Passkeys` 的 admin 校验承担。
  - **`GetSession`**：返回当前设备（名称、角色）、各设备列表（readonly / ops 只有自己，admin 为全部未吊销设备并标出当前设备；不含 Cookie 哈希与 Passkey 公钥）、`listenNonLoopback` 与风险提示（按 `Serve` 记录的实际监听地址，未监听时按 `remote_settings` 的 `listen_addr`，两者都取不到时按有风险，所以 Fail-Closed 地多提示）、密钥库 `secrets{supported, locked, backend}` 与 Passkey 可用性（`CheckPasskeyOrigin` 的结果与引导）。
  - **`UnlockSecrets`**：`Authorize` 要求 admin + 二次验证。请求体是 `application/octet-stream` 的口令原文，经 `secrets.ReadPassphrase` 直接读进固定大小 `[]byte` 并交给 `SecretsUnlocker.Unlock`（接管并清零），**不转 string、不经 JSON、不进日志 / 审计 / 错误**；检查限速（锁定返回 429 + `Retry-After`，口令不被读取）；口令错误（400 `bad_passphrase`）计入 `Server` 自有的独立 `Limiter`（时钟与 `remote.auth_lockout` 审计沿用 `Auth`；不与配对、二次验证共用，因为二次验证成功会清零所在来源的失败计数，共用会让单来源阈值永远到不了），已解锁 409、口令为空或过长 400、已关闭 503；成败都经 `Store.RecordSecurity` 写 `remote.security`（reason `secrets_unlocked` / `secrets_unlock_failed`，payload 只含设备、角色与二次验证方式 / 凭据 ID）。未注入 `SecretsUnlocker`（密钥库不是延迟解锁模式）返回 400 `not_supported`。首次初始化：`secrets.enc` 不存在时，admin 经二次验证提交的第一个口令成为该密钥库口令（`LockedStore.Unlock` 与 `Open` 一致创建），所以远程可以完成首次初始化。
  - **已知边界**：Go 的 HTTP 栈与 TLS 层可能在 `[]byte` 之外留下口令副本（`Unlock` 的清零是尽力而为）；`RedeemConfirmCode` 与断言接口的失败与配对共用 `Auth` 的 `Limiter`，口令错误用 `Server` 自有的 `Limiter`（均按来源与全局，不按设备）；daemon 装配、启停控制器与进程级 e2e 已由 R3a-2 落地；本机管理接口（RemoteAdminService）已由 R3b 落地（见下文“本机管理适配器（R3b）”），前端页面仍属 R3c。
- **daemon 装配与热生效控制器（R3a-2）**（`kernel/cmd/duohelm/remotectl.go`、`daemon.go` 第 8 步）：`remoteController` 持有 `remote.Store` 与一次“运行”的内存状态（`Auth` / `Reauth` / `Passkeys` / `TLS` / `Server` 与该次运行专属的长流 context），`remote` 包本身不依赖 `api`（R17），所以装配只能在 `kernel/cmd/duohelm`：本机 `api.Serve` 与远程共用同一份 `api.HandlerOptions`（数据来源与执行方）与**同一把** `PluginLock`，远程另用自己的 `StreamContext`，`remoteAuditInjector` 把设备信息（`api.WithClient(web)` + `api.WithAuditMeta`）注入控制 API 的审计。
  - **默认关闭**：只有 `remote_settings.enabled = 1` 才监听，没有该行、`enabled = 0` 都不监听、不占端口；读到不合法的行（`remote.ErrCorrupt`）按“未知”处理，不监听（Fail-Closed）。daemon 启动时调用 `Start`，失败（端口被占用、证书文件无效、配置行损坏）只记错误日志、远程保持关闭，**不让 daemon 退出**；`--api=false` 不影响远程按配置启动（二者互相独立）。
  - **热生效**：`Reconfigure` 按 `remote_settings` 的最新值收敛——`enabled = 0` → 停止；已启用而未在运行 → 启动；监听地址、TLS 模式、证书路径或允许的 Host 变化 → 先停旧监听再起新监听；没有变化则保留现有监听与全部会话（只对 `files` 模式触发一次证书重载）。“停止”的顺序是：取消该次运行的长流 context（`WatchEvents` 等长流随之结束）→ 停止风险日志循环 → `Server.Shutdown`（超过 `StopTimeout`，默认 10 秒，则强制 `Close`）→ 等监听协程退出，所以关闭后旧会话立刻不可用；`auto_ca` 的 CA 目录与已配对设备（`remote_devices`）是持久的，重新启用后沿用同一 CA、设备 Cookie 仍有效，而配对令牌、确认码、授权令牌、限速计数是内存状态，随每次运行重置。任何一步失败都保持“已停止”并记录 `LastError`，不留半启动的监听；`Serve` 异常退出（监听器 Accept 失败）后，“是否运行中”在 `Status`、`Start`、`Reconfigure`、`CreatePairing`、`CreateConfirmCode`、`CACertPEM` 共用 `runningLocked()` 一个口径：`Status().Running` 为 false 并带原因，后三者返回 `errRemoteNotRunning`（不再为死监听器签发配对链接或确认码），`Start` 先清理残留实例再按配置启动，风险日志循环随 `Serve` 退出而结束；控制器不会自动重启它，需 `Start` / `Reconfigure`；`Close` 之后拒绝任何启动 / 重配（`errRemoteClosed`）。控制器的方法目前只被测试与后续的 RemoteAdminService（R3b）调用，本 PR 没有任何网络接口能改 `remote_settings`。
  - **监听与 Host**：控制器把实际监听的主机自动并入允许的 Host 列表（配置的 `allowed_hosts` 再叠加）；非回环监听（`nonLoopbackAddr` 对解析失败的地址按“非回环”处理）每个 `RiskLogInterval`（默认 10 分钟、可注入）写一条持久化风险日志（地址、TLS 模式），回环监听不写。
  - **停机**：`runDaemon` 的收尾最先调用 `Close`（先取消远程长流与会话、再停监听），然后才关闭本机控制 API、网关与存储，所以远程请求不会在存储关闭后还在写审计。
  - **验证**：`remotectl_test.go`（控制器：默认不监听、启停热切换且停止耗时有界并取消长流、改监听地址、未变化保留会话、端口占用 / 证书无效 / 行损坏保持停止、`Close` 后拒绝、风险日志）与 `e2e_remote_test.go`（真实 `runDaemon` + 真实 HTTPS 监听 `127.0.0.1` + 自签 CA：默认不监听、未配对 401、`readonly` / `ops` / `admin` 跨角色权限矩阵、`Resume` 与远程解锁密钥库需二次验证且令牌单次且绑定动作、审计带设备元数据且不含口令 / 令牌、热启停与改地址、停机关闭远程长流、启动失败 daemon 仍可用）。
  - **已知边界**：`gateway.pair` / `gateway.unpair` 审计由网关客户端在持久化事务里写，仍不带远程 `device_id`（R3a-2 评估后保持不变，需改 `gatewayclient` 的签名，留待后续）；运行中重新锁回密钥库不会断开已建立的网关连接（同 `secrets.md` 的已知限制，本 PR 不改）；`Reconfigure` 只由本机进程内调用（R3b 起经本机 `RemoteAdminService` 的 `Enable` / `Disable`），没有 Passkey 流程的 daemon 级 e2e（Passkey 逻辑由 `remote` 包的单测覆盖）；非回环地址的真实绑定没有测试（`CheckListen` / `nonLoopbackAddr` 的单测覆盖判定）。
- **本机管理适配器（R3b）**（[`kernel/cmd/duohelm/remoteadmin.go`](../../kernel/cmd/duohelm/remoteadmin.go)）：`remoteAdminAdapter` 用 `remote.Store`（配置与设备的唯一真相源）与 `remoteController`（监听器热生效）实现 `api.RemoteAdminController`，服务本机 `RemoteAdminService`（契约与错误映射见 [控制 API](control-api.md)）。`Enable` 先由证书参数推导 TLS 模式（只有 `auto_ca` / `files`，没有明文模式）、再 `store.Enable` 校验并落库（同事务写 `remote.enable`）、最后 `Reconfigure` 收敛监听器，第三步失败返回 `ErrRemoteApplyFailed`（配置已保存、监听器保持停止）；`Status` 的配置读自库、运行态读自控制器，读取失败返回错误而不是“未启用”；`RevokeDevice` 用 `GetDevice` 判定“是否本次新吊销”，再 `store.Revoke`（同事务吊销设备并失效其 Passkey、写 `remote.revoke`），既有 Cookie 的下一次请求即 401。新增审计 `remote.pair_link`（`ActionPairLink`）与 `remote.confirm_code`（`ActionConfirmCode`）：只写设备名、角色、有效期与客户端类型，**不写链接 / 确认码 / 令牌**，且先写审计再交出凭证。
- **网页前端（R3c）**：`web/` 里的远程模式前端是上述远程自有接口的唯一浏览器端调用方（`GetSession` 探测模式与角色、`UnlockSecrets`、确认码核销与 Passkey 流程），不新增任何服务端接口；未配对页、角色裁剪、二次验证弹窗、“设备与安全”页、密钥库锁定提示与远程解锁、375px 布局的设计与安全约束见 [桌面外壳与主壳前端](desktop-shell.md) 的“远程模式”一节。
- 真相源：[`kernel/internal/remote/store.go`](../../kernel/internal/remote/store.go)、[`reauth.go`](../../kernel/internal/remote/reauth.go)、[`cbor.go`](../../kernel/internal/remote/cbor.go)、[`cose.go`](../../kernel/internal/remote/cose.go)、[`webauthn.go`](../../kernel/internal/remote/webauthn.go)、[`passkey.go`](../../kernel/internal/remote/passkey.go)、[`passkey_store.go`](../../kernel/internal/remote/passkey_store.go)、[`tlscheck.go`](../../kernel/internal/remote/tlscheck.go)、[`tls.go`](../../kernel/internal/remote/tls.go)、[`autoca.go`](../../kernel/internal/remote/autoca.go)、[`pairing.go`](../../kernel/internal/remote/pairing.go)、[`pairhttp.go`](../../kernel/internal/remote/pairhttp.go)、[`session.go`](../../kernel/internal/remote/session.go)、[`middleware.go`](../../kernel/internal/remote/middleware.go)、[`auditctx.go`](../../kernel/internal/remote/auditctx.go)、[`ratelimit.go`](../../kernel/internal/remote/ratelimit.go)、[`authz.go`](../../kernel/internal/remote/authz.go)、[`server.go`](../../kernel/internal/remote/server.go)、[`serverapi.go`](../../kernel/internal/remote/serverapi.go)、[`doc.go`](../../kernel/internal/remote/doc.go)、[`kernel/cmd/duohelm/remotectl.go`](../../kernel/cmd/duohelm/remotectl.go)（R3a-2 控制器）、[`kernel/cmd/duohelm/remoteadmin.go`](../../kernel/cmd/duohelm/remoteadmin.go)（R3b 本机管理适配器）、[`daemon.go`](../../kernel/cmd/duohelm/daemon.go)（第 8 步装配）、[`0060_remote.sql`](../../kernel/internal/store/migrations/0060_remote.sql)；测试 [`store_test.go`](../../kernel/internal/remote/store_test.go)、`tls_test.go`、`autoca_test.go`、`tlscheck_test.go`、`authz_test.go`、`middleware_test.go`、`pairing_test.go`、`ratelimit_test.go`、`session_test.go`、`reauth_test.go`、`cbor_test.go`、`cose_test.go`、`webauthn_test.go`、`passkey_test.go`、`passkey_store_test.go`、`server_test.go`、`guard_test.go`，以及 `kernel/cmd/duohelm` 的 `remotectl_test.go` 与 `e2e_remote_test.go`（非测试代码不得直接读取系统时间）。依赖边界由 `archtest` R31（只有 `kernel/cmd/duohelm` 与包自身可以直接导入 `remote`，客户端与网关不得导入）与 R32（`remote` 只依赖 `store`、`audit`、`secrets`、`web`、生成契约与根 `internal` 辅助包，不得依赖 `api`、`halt`、`gatewayclient`、`config`、`scheduler`、`eventbus`、`manifest`、`supervisor`、`proctree`、`pluginipc` 与客户端层）锁定，R17 同时禁止它导入 `api` / `halt`；设计总览见 [远程网页管理](remote-web.md)。

## 内核版本记录（Issue #87 P8.2c：kernel_run_version 与 runver）

`kernel/internal/runver` 在 `store` 与 `audit` 之上记住“上一次启动的内核版本”，让更新之后第一次启动的新版本 daemon 能写一条 `kernel.updated` 审计（`duohelm update apply` 自己不写任何审计，CLI 不持有数据库，受 R1 约束）。

- **表结构（迁移 `0070_run_version.sql`）**：单行表 `kernel_run_version(id INTEGER PRIMARY KEY CHECK (id = 1), version TEXT NOT NULL CHECK (length(version) BETWEEN 1 AND 64))`。
- **`Record(ctx, st, log, actor, version)`**：daemon 启动时在 `kernel.start` 之前调用，整个比较与写入在同一个 `WithWriteTx` 里：没有记录 → 插入、**不写审计**（第一次启动）；与记录相同 → 什么都不写；不同（含降级与 `dev`）→ 更新记录并经 `audit.AppendTx` 写明文 `kernel.updated`（`actor` 为内核，payload 为 `{from_version, to_version}`）。审计写入失败时整个事务回滚，记录保持旧值，下次启动仍会补写。`kernel.updated` 先于 `kernel.start`，所以它失败时内核尚未宣告启动，失败路径不需要补 `kernel.stop`。
- **Fail-Closed**：版本不合规（空、超过 64 字节、含控制字符）返回 `ErrInvalidVersion`；表里的行损坏（`version` 不是文本、含控制字符、长度越界、行数不是 0 或 1、`id` 不是 1）返回 `ErrCorrupt`，**不当作“没有记录”重新写入**，daemon 拒绝启动。
- **与停机审计的分工**：`duohelm update apply` 在内核运行时经 `RequestShutdown` 带 `update_to_version` 与 `artifact_sha256`，由 daemon 写 `kernel.shutdown`（见 [控制 API](control-api.md) 的“有序停机”）；新版本启动后由本节的 `kernel.updated` 补上“从哪个版本到哪个版本”。两条审计不共享事务，也没有互相引用。
- **已知边界**：从没有 `0070` 的旧版本升级上来的第一次启动只记录版本、不写 `kernel.updated`（此前没有“上一次版本”可比）；内核没有运行时 `update apply` 不写 `kernel.shutdown`（没有 daemon 可写），`kernel.updated` 是唯一的更新审计；`runver` 的依赖方向由 `archtest` R37 锁定（只依赖标准库、`store`、`audit` 与 `testsandbox`，且只有 `kernel/cmd/duohelm` 与自身能导入它，见 [打包、uv 引导与自动更新](packaging-update.md)）。
- **验证**：`kernel/internal/runver/runver_test.go`（首次记录不写审计、同版本不写、变化写审计、降级与 `dev`、审计失败回滚、损坏行与非法版本 Fail-Closed、迁移已登记）与 `kernel/cmd/duohelm/daemon_assembly_test.go` 的 `TestDaemonWritesKernelUpdatedWhenVersionChanges` / `TestDaemonRefusesToStartOnCorruptRunVersion`（真实 `runDaemon` 三次启动的审计序列）。
- 真相源：[`kernel/internal/runver/runver.go`](../../kernel/internal/runver/runver.go)、[`0070_run_version.sql`](../../kernel/internal/store/migrations/0070_run_version.sql)、[`daemon.go`](../../kernel/cmd/duohelm/daemon.go)（第 4 步装配）。
