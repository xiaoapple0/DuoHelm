-- 远程网页管理（Issue #86 R1a）。契约见 kernel/internal/remote 包注释与 docs/subsystems/storage.md。
-- 三张表只经 remote.Store 写入：每个写操作在同一个写事务里同时写 audit_log
-- （remote.enable / remote.disable / remote.pair / remote.revoke / remote.passkey_register）。
-- 密钥与口令绝不进这些表：只存会话令牌的 SHA-256 哈希与 Passkey 公钥，不存 Cookie 明文，也不存任何私钥。

-- 远程管理配置。至多一行（id 固定为 1）；没有这一行视为默认配置：未启用。
CREATE TABLE remote_settings (
  id                 INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
  enabled            INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),              -- 1 = 已在本机开启远程管理
  listen_addr        TEXT    NOT NULL DEFAULT '',                                        -- host:port；未启用时可为空串
  tls_mode           TEXT    NOT NULL DEFAULT 'auto_ca' CHECK (tls_mode IN ('auto_ca', 'files')),
  tls_cert_path      TEXT    NOT NULL DEFAULT '',                                        -- tls_mode = files 时的证书文件绝对路径
  tls_key_path       TEXT    NOT NULL DEFAULT '',                                        -- tls_mode = files 时的私钥文件绝对路径（只存路径，不存私钥）
  allowed_hosts_json TEXT    NOT NULL DEFAULT '[]',                                      -- 允许的 Host 列表（JSON 字符串数组）
  updated_at_ns      INTEGER NOT NULL DEFAULT 0                                          -- 最近一次变更的 UTC 纳秒时间戳
);

-- 已配对的远程设备。revoked_at_ns 非空即立即失效（行永不删除，保留审计关联）。
CREATE TABLE remote_devices (
  device_id          TEXT    NOT NULL PRIMARY KEY,                                       -- 32 位小写十六进制随机串
  name               TEXT    NOT NULL,                                                   -- 用户给设备起的显示名
  role               TEXT    NOT NULL CHECK (role IN ('readonly', 'ops', 'admin')),
  session_token_hash TEXT    NOT NULL CHECK (length(session_token_hash) = 64),           -- 会话 Cookie 的 SHA-256（64 位小写十六进制），不存明文
  created_at_ns      INTEGER NOT NULL,
  last_seen_ns       INTEGER NOT NULL,
  revoked_at_ns      INTEGER                                                             -- 非空 = 已吊销
);
CREATE UNIQUE INDEX idx_remote_devices_token_hash ON remote_devices (session_token_hash);

-- 设备绑定的 Passkey（WebAuthn）。只存公钥与凭据 ID；设备被吊销时同事务把它的全部 Passkey 一并标记失效。
CREATE TABLE remote_passkeys (
  cred_id         TEXT    NOT NULL PRIMARY KEY,                                          -- 凭据 ID（base64url，无填充）
  device_id       TEXT    NOT NULL REFERENCES remote_devices (device_id),
  public_key_cose BLOB    NOT NULL,                                                      -- COSE 公钥
  sign_count      INTEGER NOT NULL CHECK (sign_count >= 0),
  rp_id           TEXT    NOT NULL,
  created_at_ns   INTEGER NOT NULL,
  revoked_at_ns   INTEGER                                                                -- 非空 = 已失效
);
CREATE INDEX idx_remote_passkeys_device ON remote_passkeys (device_id);
