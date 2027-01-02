-- A 股交易日历（上交所与深交所共用一份）。契约见 kernel/internal/marketdata/calendar 包注释，只经该包读写。
-- trading_calendar_day 逐日一行；trading_calendar_state 只有一行，记覆盖范围（含两端）和上次成功取数的时间。
-- 范围内一天不缺、没有范围外的行，否则读取方按损坏处理（全部日期未知）。

CREATE TABLE trading_calendar_day (
  day         TEXT    NOT NULL PRIMARY KEY,
  is_trading  INTEGER NOT NULL CHECK (is_trading IN (0, 1))
) STRICT, WITHOUT ROWID;

CREATE TABLE trading_calendar_state (
  id             INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
  first_day      TEXT    NOT NULL,
  last_day       TEXT    NOT NULL,
  updated_at_ns  INTEGER NOT NULL
) STRICT;
