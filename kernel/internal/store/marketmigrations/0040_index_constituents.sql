-- 指数成分股的最近一份名单（目前只有沪深 300，index_code = 'CSI300'）。契约见 kernel/internal/marketdata/universe
-- 包注释，只经该包读写。不保存历史变动：每次成功取得后在一个写事务里整体替换。
-- index_snapshot 记来源给出的名单日期（YYYY-MM-DD）与取得时间；成分股与它不配套时读取方按损坏处理。

CREATE TABLE index_snapshot (
  index_code     TEXT    NOT NULL PRIMARY KEY,
  source_date    TEXT    NOT NULL,
  fetched_at_ns  INTEGER NOT NULL
) STRICT;

CREATE TABLE index_constituent (
  index_code  TEXT NOT NULL,
  symbol      TEXT NOT NULL,
  PRIMARY KEY (index_code, symbol)
) STRICT, WITHOUT ROWID;
