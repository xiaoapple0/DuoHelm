-- 行情库的 K 线与复权因子。契约见 kernel/internal/marketdata/barstore 包注释与 docs/subsystems/marketdata.md，只经该包写入。
-- 全部是整数：价格单位 0.0001 元（_e4），复权因子单位 1e-8（_e8），成交量单位股 / 份。
-- start_ns 是 K 线开始时刻（Unix 纳秒），分钟线的交易日就是它在 +08:00 下的日期；trade_date、ex_date 是 YYYY-MM-DD。
-- STRICT 在库里挡住类型错误，CHECK 只兜底单列取值；高低价关系、是否整分钟、日期是否真实存在由 Go 在写入前和读出后校验。

CREATE TABLE bar_1m (
  symbol    TEXT    NOT NULL,   -- 统一证券代码，如 600000.SH
  start_ns  INTEGER NOT NULL,
  status    INTEGER NOT NULL CHECK (status IN (1, 2)),   -- 1 盘中自算，2 已校正
  open_e4   INTEGER NOT NULL,
  high_e4   INTEGER NOT NULL,
  low_e4    INTEGER NOT NULL CHECK (low_e4 > 0),
  close_e4  INTEGER NOT NULL,
  volume    INTEGER NOT NULL CHECK (volume >= 0),
  PRIMARY KEY (symbol, start_ns)
) STRICT, WITHOUT ROWID;

-- baostock 的 5 分钟历史线（不是由 1 分钟线合成的 5 分钟线）。
CREATE TABLE bar_5m_history (
  symbol    TEXT    NOT NULL,
  start_ns  INTEGER NOT NULL,
  open_e4   INTEGER NOT NULL,
  high_e4   INTEGER NOT NULL,
  low_e4    INTEGER NOT NULL CHECK (low_e4 > 0),
  close_e4  INTEGER NOT NULL,
  volume    INTEGER NOT NULL CHECK (volume >= 0),
  PRIMARY KEY (symbol, start_ns)
) STRICT, WITHOUT ROWID;

CREATE TABLE bar_1d (
  symbol      TEXT    NOT NULL,
  trade_date  TEXT    NOT NULL,
  open_e4     INTEGER NOT NULL,
  high_e4     INTEGER NOT NULL,
  low_e4      INTEGER NOT NULL CHECK (low_e4 > 0),
  close_e4    INTEGER NOT NULL,
  volume      INTEGER NOT NULL CHECK (volume >= 0),
  PRIMARY KEY (symbol, trade_date)
) STRICT, WITHOUT ROWID;

CREATE TABLE adjust_factor (
  symbol          TEXT    NOT NULL,
  ex_date         TEXT    NOT NULL,   -- 除权除息日，因子从这一天起生效
  back_factor_e8  INTEGER NOT NULL CHECK (back_factor_e8 > 0),   -- 累计后复权因子
  PRIMARY KEY (symbol, ex_date)
) STRICT, WITHOUT ROWID;
