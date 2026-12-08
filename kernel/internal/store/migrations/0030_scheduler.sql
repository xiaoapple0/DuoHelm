-- 调度任务与运行记录（M2.7b）。契约见 kernel/internal/scheduler 包注释与 docs/subsystems/scheduler.md。
-- sched_task 只经 scheduler 包写入：它在同一个写事务里同时写 audit_log（scheduler.task.upsert / scheduler.task.delete）。
CREATE TABLE sched_task (
  id             TEXT    NOT NULL PRIMARY KEY,                        -- manifest.ValidateIdentifier 的格式
  spec           BLOB    NOT NULL,                                    -- 任务规格 JSON（不含 id 与 enabled，二者只在列里存一份）
  enabled        INTEGER NOT NULL CHECK (enabled IN (0, 1)),
  updated_at_ns  INTEGER NOT NULL                                     -- UTC 纳秒时间戳
);

-- 运行记录。不设外键：删除任务保留其历史运行记录（审计与排查用）。
CREATE TABLE sched_run (
  run_id            TEXT    NOT NULL PRIMARY KEY,                     -- 128 位随机数的十六进制（由运行引擎生成）
  task_id           TEXT    NOT NULL,
  scheduled_for_ns  INTEGER NOT NULL,                                 -- 本应触发的时刻，UTC 纳秒时间戳
  started_at_ns     INTEGER,
  finished_at_ns    INTEGER,
  status            TEXT    NOT NULL CHECK (status IN ('running', 'succeeded', 'failed', 'skipped', 'missed')),
  reason            TEXT    NOT NULL DEFAULT '',
  UNIQUE (task_id, scheduled_for_ns)                                  -- 同一次触发只记一条，保证不重复执行
);
