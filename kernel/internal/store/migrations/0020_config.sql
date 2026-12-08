-- 配置存储（M2.5）：按命名空间分组的键值表。命名空间 / 键 / 值的约定见 kernel/internal/config 包注释与 docs/subsystems/storage.md。
-- 严禁在此存放密钥、口令等敏感值（密钥走 secrets）。写入只经 config 包：它在同一个写事务里同时写 audit_log。
CREATE TABLE config_kv (
  namespace      TEXT    NOT NULL,   -- "kernel" 或插件 id
  key            TEXT    NOT NULL,   -- manifest.ValidateIdentifier 的格式
  value          BLOB    NOT NULL,   -- 合法 JSON 的原始字节，不超过 64 KiB
  updated_at_ns  INTEGER NOT NULL,   -- UTC 纳秒时间戳
  PRIMARY KEY (namespace, key)
);
