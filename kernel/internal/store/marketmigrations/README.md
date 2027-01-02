# 行情库迁移文件（marketmigrations）

本目录由 `kernel/internal/store` 用 `//go:embed marketmigrations` **整目录嵌入**，只属于行情库 `<数据目录>/marketdata.db`：`Store.OpenMarket` 按版本顺序应用全部未应用的迁移。主库 `duohelm.db` 的迁移在 [migrations/](../migrations/README.md)。

命名规则、“只增不改”、每个迁移一个写事务、高版本 Fail-Closed 等规则与主库相同，见 [migrations/README.md](../migrations/README.md) 的“命名规则”与“规则”两节；打开与失败行为见 [存储子系统](../../../../docs/subsystems/storage.md)。

## 编号分配（预先分配，避免并行 PR 冲突）

编号与主库互不相关，两边可以有相同的编号。文件名由实际落地的改动填写；本目录里的每个 `.sql` 文件名都必须写进下表（有测试检查）。

| 编号 | 文件 | 用途 |
| --- | --- | --- |
| `0010` | `0010_bars.sql`（已落地） | K 线与复权因子，所属包 `kernel/internal/marketdata/barstore` |
| `0020` | `0020_history_request_usage.sql`（已落地） | baostock 每日请求计数，所属包 `kernel/internal/marketdata/history` |
| `0030` | `0030_trading_calendar.sql`（已落地） | 交易日历，所属包 `kernel/internal/marketdata/calendar` |
| `0040` | `0040_index_constituents.sql`（已落地） | 沪深 300 成分股，所属包 `kernel/internal/marketdata/universe` |
| `0050` | `0050_history_update_progress.sql`（已落地） | 历史行情更新进度，所属包 `kernel/internal/marketdata/histupdate` |
