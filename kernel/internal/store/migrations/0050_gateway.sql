-- 内核已配对的跨机网关（Issue #85 G1c）。契约见 kernel/internal/gatewayclient 包注释。
-- gateway_peers 只经 gatewayclient.PeerStore 写入：它在同一个写事务里同时写 audit_log（gateway.pair / gateway.unpair）。
-- 客户端私钥绝不进本表：secret_key_id 只是密钥库（secrets）里私钥条目的 id（gw.key.<gateway_id>）。
CREATE TABLE gateway_peers (
  gateway_id         TEXT    NOT NULL PRIMARY KEY,                -- 网关生成：服务端叶证书指纹前 16 字节的小写十六进制（32 字符）
  name               TEXT    NOT NULL,                            -- 用户给这个网关起的显示名
  addr               TEXT    NOT NULL,                            -- 网关地址 host:port（内核主动连接它）
  server_fingerprint TEXT    NOT NULL,                            -- 固定的服务端叶证书 SHA-256 指纹（64 位小写十六进制）
  client_cert_pem    TEXT    NOT NULL,                            -- 内核的客户端叶证书 PEM（公开信息）
  client_fingerprint TEXT    NOT NULL,                            -- 客户端叶证书 SHA-256 指纹（64 位小写十六进制）
  secret_key_id      TEXT    NOT NULL,                            -- 密钥库里客户端私钥条目的 id
  enabled            INTEGER NOT NULL CHECK (enabled IN (0, 1)),  -- 1 = 允许内核连接该网关
  paired_at_ns       INTEGER NOT NULL                             -- 配对完成的 UTC 纳秒时间戳
);
