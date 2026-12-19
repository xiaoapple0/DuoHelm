-- 上次运行的内核版本（Issue #87 P8.2c）。契约见 kernel/internal/runver 包注释与 docs/subsystems/storage.md。
-- 只经 runver 写入：daemon 启动时把当前版本与这里记录的版本比较，版本变化就在同一个写事务里更新本表并写 kernel.updated 审计。
-- 表里至多一行（id 固定为 1）；没有这一行表示这个数据目录从未记录过版本（全新安装，或由不记录版本的旧版本升级而来）。
CREATE TABLE kernel_run_version (
  id      INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
  version TEXT    NOT NULL CHECK (length(version) BETWEEN 1 AND 64)   -- 上次启动时的 -ldflags 版本串（开发构建为 dev）
);
