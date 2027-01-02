-- 历史行情更新进度：每只证券的每类数据一行。契约见 kernel/internal/marketdata/histupdate 包注释，只经该包读写。
-- kind：1 日线，2 5 分钟线，3 复权因子。from_day、through_day 是 YYYY-MM-DD。
-- 没有行表示从没确认过。CHECK 只兜底单列取值；日期是否真实存在、from_day 是否晚于 through_day 由 Go 在读写时校验。

CREATE TABLE history_update_progress (
  symbol       TEXT    NOT NULL,
  kind         INTEGER NOT NULL CHECK (kind IN (1, 2, 3)),
  from_day     TEXT    NOT NULL,   -- 首次取数的开始日，之后不变
  through_day  TEXT    NOT NULL,   -- K 线：确认到哪一天；复权因子：最近一次按哪个 target 查过全部历史
  PRIMARY KEY (symbol, kind)
) STRICT, WITHOUT ROWID;
