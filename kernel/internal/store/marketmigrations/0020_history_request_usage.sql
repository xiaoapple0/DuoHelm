-- 历史行情每天用掉的请求次数，用来在达到 baostock 每日上限前停止。契约见 kernel/internal/marketdata/history 包注释，只经该包写入。
-- day 是北京日期 YYYY-MM-DD；used 是当天已用次数，含尚未结算的预留。旧行保留。

CREATE TABLE history_request_usage (
  day   TEXT    NOT NULL PRIMARY KEY,
  used  INTEGER NOT NULL CHECK (used >= 0)
) STRICT, WITHOUT ROWID;
