-- 全局急停状态（M3.1）。契约见 kernel/internal/halt 包注释与 docs/subsystems/halt.md。
-- halt_state 只经 halt 包写入：它在同一个写事务里同时写 audit_log（kernel.halt / kernel.resume）。
-- 表里至多一行（id 固定为 1）；没有这一行视为从未急停。该行始终记录最近一次状态变化（急停或解除）。
CREATE TABLE halt_state (
  id         INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
  halted     INTEGER NOT NULL CHECK (halted IN (0, 1)),          -- 1 = 急停中
  since_ns   INTEGER NOT NULL,                                    -- 最近一次状态变化的 UTC 纳秒时间戳
  reason     TEXT    NOT NULL DEFAULT '',                         -- 最近一次变化的原因（可空串）
  by_client  TEXT    NOT NULL                                     -- 发起方客户端类型（cli / tui / kernel ...）
);
