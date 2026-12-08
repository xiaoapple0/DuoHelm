-- 审计日志（M2.4a）：只追加的哈希链。字段约定与哈希定义见 docs/subsystems/storage.md 与 kernel/internal/audit 包注释。
CREATE TABLE audit_log (
  seq        INTEGER PRIMARY KEY,   -- 从 1 开始，严格 +1 递增（由 audit 包在写事务内保证）
  ts_ns      INTEGER NOT NULL,      -- UTC 纳秒时间戳
  actor      TEXT    NOT NULL,
  action     TEXT    NOT NULL,
  payload    BLOB    NOT NULL,      -- 规范化后的 JSON 字节，原样参与哈希
  prev_hash  BLOB    NOT NULL,      -- 32 字节
  hash       BLOB    NOT NULL       -- 32 字节
);

-- 纵深防御：拒绝任何 UPDATE / DELETE。它不能防止直接改写数据库文件，后者由哈希链发现。
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
BEGIN
  SELECT RAISE(ABORT, 'audit_log is append-only');
END;

CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log
BEGIN
  SELECT RAISE(ABORT, 'audit_log is append-only');
END;

-- INSERT OR REPLACE 在冲突时会删除旧行，而 SQLite 默认（recursive_triggers 关闭）不为这种隐式删除触发
-- DELETE 触发器，等于绕过上面的保护；所以对已存在的 seq 的插入一律拒绝（REPLACE 的 BEFORE INSERT 先于冲突解决触发）。
CREATE TRIGGER audit_log_no_overwrite BEFORE INSERT ON audit_log
WHEN EXISTS (SELECT 1 FROM audit_log WHERE seq = NEW.seq)
BEGIN
  SELECT RAISE(ABORT, 'audit_log is append-only');
END;
