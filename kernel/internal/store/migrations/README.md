# 迁移文件（migrations）

本目录由 `kernel/internal/store` 用 `//go:embed migrations` **整目录嵌入**，启动时 `store.Open` 按版本顺序应用全部未应用的迁移。契约与失败行为见 [存储子系统](../../../../docs/subsystems/storage.md)。

本目录只属于主库 `duohelm.db`；行情表放到行情库的 [marketmigrations/](../marketmigrations/README.md)。

## 命名规则

- 文件名严格为 `NNNN_<名称>.sql`：四位数字版本号（`0001`–`9999`，`0000` 不允许）、下划线、名称（小写字母、数字、下划线），扩展名小写 `.sql`。
- 版本号必须唯一，按数字升序应用，**不要求连续**。
- 迁移器只加载扩展名为 `.sql`（不区分大小写）的条目，`README.md` 等其他文件被忽略；但凡扩展名是 `.sql` 的条目，名称不合规、版本重复、是目录或内容为空，`Open` 一律报错，不会被静默跳过。
- 不要用 `.gitkeep`：以 `.` 或 `_` 开头的文件不会被嵌入；本 `README.md` 同时保证目录里始终有可嵌入的文件。

## 编号分配（预先分配，避免并行 PR 冲突）

| 编号 | 文件 | 所属包 |
| --- | --- | --- |
| — | （`store` 自身不建业务表） | `kernel/internal/store` |
| `0010` | `0010_audit.sql`（已落地） | `audit`（M2.4a） |
| `0020` | `0020_config.sql`（已落地） | `config`（M2.5） |
| `0030` | `0030_scheduler.sql`（已落地） | `scheduler`（M2.7b） |
| `0040` | `0040_halt.sql`（已落地） | `halt`（M3.1） |
| `0050` | `0050_gateway.sql`（已落地） | `gatewayclient`（Issue #85 G1c） |
| `0060` | `0060_remote.sql`（已落地） | `remote`（Issue #86 R1a） |
| `0070` | `0070_run_version.sql`（已落地） | `runver`（Issue #87 P8.2c） |

## 规则

- **迁移只增不改**：已合入 `main` 的迁移文件禁止修改或改名（迁移器会拒绝“同版本名称不同”的数据库）；需要调整时新增更大编号的迁移。
- 每个迁移在**一个写事务**里执行：任何一条语句失败，整个迁移回滚、不记入 `schema_migrations`，`Open` 返回错误，后续迁移不再执行。
- 因此迁移文件里**不要写** `BEGIN` / `COMMIT` / `ROLLBACK`；`PRAGMA foreign_keys` 在事务内是空操作，`VACUUM` 不能在事务内执行——需要它们的变更必须另行设计，不能写进迁移文件。
- 数据库里存在本程序不认识的更高版本（被更新版本迁移过）时，`Open` 拒绝打开（Fail-Closed，不做降级）。
