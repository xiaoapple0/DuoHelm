package remote

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// ActionEnable 等是审计 action；每个写操作与它的审计在同一个写事务里提交。
	ActionEnable          = "remote.enable"
	ActionDisable         = "remote.disable"
	ActionPair            = "remote.pair"
	ActionRevoke          = "remote.revoke"
	ActionPasskeyRegister = "remote.passkey_register"
	// ActionPairLink 与 ActionConfirmCode 是本机生成一次性配对链接 / 二次验证确认码时写的审计 action（R3b，由本机 RemoteAdminService 的适配器写入）。
	// payload 只含设备名、角色、有效期等，绝不含链接与确认码本身。
	ActionPairLink    = "remote.pair_link"
	ActionConfirmCode = "remote.confirm_code"
	// ActionAuthLockout 是防暴力限速器触发临时锁定时写的审计 action（R1c），由 [Store.RecordLockout] 写入。
	ActionAuthLockout = "remote.auth_lockout"

	// DeviceIDLen 是 device_id 的长度：16 字节随机数的小写十六进制。
	DeviceIDLen = 32
	// TokenHashLen 是会话令牌哈希的长度：SHA-256 的小写十六进制。
	TokenHashLen = 64

	// 各文本字段的字节数上限。
	MaxNameBytes       = 64
	MaxClientBytes     = 64
	MaxRemoteAddrBytes = 128
	MaxAddrBytes       = 255
	MaxPathBytes       = 4096
	MaxHostBytes       = 253
	MaxAllowedHosts    = 32
	MaxRPIDBytes       = 255
	// MaxCredIDBytes 是 base64url（无填充）编码的凭据 ID 的上限：WebAuthn 凭据 ID 最长 1023 字节，编码后 1364 字符。
	MaxCredIDBytes = 1364
	// MaxPublicKeyBytes 是 COSE 公钥的字节数上限。
	MaxPublicKeyBytes = 1024
	// MaxSignCount 是 sign_count 的上限（WebAuthn 的 32 位无符号计数器）。
	MaxSignCount = math.MaxUint32
)

var (
	// ErrInvalid 表示参数不合规；没有发生任何读写。
	ErrInvalid = errors.New("remote: 参数不合规")
	// ErrCorrupt 表示表里的行不合法：状态未知，拒绝当作“没有”（Fail-Closed）。
	ErrCorrupt = errors.New("remote: 远程管理表里的行不合法")
	// ErrDeviceNotFound 表示没有该 device_id 的设备。
	ErrDeviceNotFound = errors.New("remote: 没有该设备")
	// ErrDeviceRevoked 表示设备已吊销，不能再为它登记 Passkey。
	ErrDeviceRevoked = errors.New("remote: 设备已吊销")
	// ErrRoleNotAllowed 表示设备角色不允许该操作（只有 admin 设备可以绑定 Passkey）。
	ErrRoleNotAllowed = errors.New("remote: 设备角色不允许该操作")
	// ErrTokenHashInUse 表示该会话令牌哈希已属于某台设备；会话令牌必须每台设备独立。
	ErrTokenHashInUse = errors.New("remote: 会话令牌哈希已被使用")
	// ErrPasskeyExists 表示该凭据 ID 已登记（含已失效的）；凭据 ID 全局唯一，不覆盖。
	ErrPasskeyExists = errors.New("remote: 该 Passkey 凭据已登记")
	// ErrPasskeyNotFound 表示没有该凭据 ID 的 Passkey。
	ErrPasskeyNotFound = errors.New("remote: 没有该 Passkey")
	// ErrPasskeyRevoked 表示该 Passkey 已失效（所属设备被吊销时一并失效）。
	ErrPasskeyRevoked = errors.New("remote: Passkey 已失效")
)

// Role 是设备角色。
type Role string

const (
	RoleReadonly Role = "readonly"
	RoleOps      Role = "ops"
	RoleAdmin    Role = "admin"
)

// Valid 报告 r 是否是三个已知角色之一。
func (r Role) Valid() bool { return r == RoleReadonly || r == RoleOps || r == RoleAdmin }

// TLSMode 是远程服务端证书的来源。
type TLSMode string

const (
	// TLSAutoCA 由内核生成自签 CA 并签发服务端证书（R1b）。
	TLSAutoCA TLSMode = "auto_ca"
	// TLSFiles 使用用户自有的证书与私钥文件（R1b，支持热加载）。
	TLSFiles TLSMode = "files"
)

// Settings 是远程管理配置。零值之外的默认配置见 [Store.GetSettings]：未启用。
type Settings struct {
	Enabled      bool
	ListenAddr   string // host:port；未启用时可为空
	TLSMode      TLSMode
	TLSCertPath  string   // TLSFiles 时的证书文件绝对路径；TLSAutoCA 时必须为空
	TLSKeyPath   string   // TLSFiles 时的私钥文件绝对路径（只存路径）；TLSAutoCA 时必须为空
	AllowedHosts []string // 允许的 Host 列表，小写；可为空
	UpdatedAtNs  int64    // 最近一次变更的 UTC 纳秒时间戳；从未变更时为 0
}

// Device 是一台已配对的设备。不含会话令牌哈希：认证经 [Store.DeviceByTokenHash] 按哈希查设备。
type Device struct {
	DeviceID    string
	Name        string
	Role        Role
	CreatedAtNs int64
	LastSeenNs  int64
	RevokedAtNs int64 // 0 = 未吊销
}

// Revoked 报告设备是否已吊销。
func (d Device) Revoked() bool { return d.RevokedAtNs != 0 }

// Passkey 是设备绑定的 Passkey，只含公钥与凭据 ID。
type Passkey struct {
	CredID        string
	DeviceID      string
	PublicKeyCOSE []byte
	SignCount     int64
	RPID          string
	CreatedAtNs   int64
	RevokedAtNs   int64 // 0 = 有效
}

// Revoked 报告 Passkey 是否已失效。
func (p Passkey) Revoked() bool { return p.RevokedAtNs != 0 }

// Origin 描述一次写操作的发起方，写进审计。
type Origin struct {
	Actor      string // 审计 actor，如 "user"；由 audit 校验
	Client     string // 客户端类型，必填：cli / web ...
	RemoteAddr string // 远程来源地址，可空；本机 CLI 不填
}

// PairParams 是 [Store.Pair] 的参数。会话 Cookie 明文不经过本包：调用方先用 [SessionTokenHash] 哈希。
type PairParams struct {
	Name             string
	Role             Role
	SessionTokenHash string
}

// PasskeyParams 是 [Store.RegisterPasskey] 的参数。
type PasskeyParams struct {
	DeviceID      string
	CredID        string // base64url（无填充）
	PublicKeyCOSE []byte
	SignCount     int64
	RPID          string
}

// SessionTokenHash 返回会话令牌的 SHA-256 小写十六进制，即 remote_devices.session_token_hash 的值。
func SessionTokenHash(token []byte) string {
	sum := sha256.Sum256(token)
	return hex.EncodeToString(sum[:])
}

// Store 是远程管理配置与设备的持久化存储，用 [New] 构造，可被多个 goroutine 并发使用。
type Store struct {
	st    *store.Store
	log   *audit.Log
	clock Clock
	rand  io.Reader // device_id 的随机源；测试可替换
}

// New 构造绑定到 st 与 log 的 Store。clock 为 nil 时使用 [SystemClock]；st 与 log 不能为空。
// 表由 store 的迁移 0060_remote.sql 创建。
func New(st *store.Store, log *audit.Log, clock Clock) (*Store, error) {
	if st == nil || log == nil {
		return nil, errors.New("remote: New 的 store 与 audit.Log 不能为空")
	}
	if clock == nil {
		clock = SystemClock
	}
	return &Store{st: st, log: log, clock: clock, rand: rand.Reader}, nil
}

// nowNs 读取时钟并检查它能无损表示为正的 UTC 纳秒时间戳。
func (s *Store) nowNs() (int64, error) {
	now := s.clock.Now()
	ns := now.UnixNano()
	if !now.Equal(time.Unix(0, ns)) || ns <= 0 {
		return 0, errors.New("remote: 时钟时间超出纳秒时间戳可表示的范围")
	}
	return ns, nil
}

// ---- 配置 ----

// GetSettings 读出远程管理配置。表里没有行时返回默认配置（未启用、auto_ca）。行不合法返回 [ErrCorrupt]。
func (s *Store) GetSettings(ctx context.Context) (Settings, error) {
	v, _, err := loadSettings(ctx, s.st.DB())
	return v, err
}

// Enable 启用远程管理并写入 in 描述的配置（in.Enabled 被忽略），返回写入后的配置。已启用时再次调用即修改配置，同样写审计。
// 校验见 [ErrInvalid]：ListenAddr 必须是 host:port；TLSFiles 要求两个绝对路径，TLSAutoCA 要求两者为空；
// AllowedHosts 至多 [MaxAllowedHosts] 项，统一转小写并拒绝重复。回环与 TLS 约束由 [CheckListen] 判断（R1b），本方法不判断；但 TLSMode 必须是 auto_ca 或 files，所以存下来的配置总是带 TLS。
// 在同一个写事务里写 remote_settings 与 remote.enable 审计。
func (s *Store) Enable(ctx context.Context, o Origin, in Settings) (Settings, error) {
	if err := validateOrigin(o); err != nil {
		return Settings{}, err
	}
	next := in
	next.Enabled = true
	next.AllowedHosts = normalizeHosts(in.AllowedHosts)
	if err := validateSettings(next); err != nil {
		return Settings{}, err
	}
	hostsJSON, err := json.Marshal(next.AllowedHosts)
	if err != nil {
		return Settings{}, fmt.Errorf("remote: 序列化 allowed_hosts: %w", err)
	}
	ns, err := s.nowNs()
	if err != nil {
		return Settings{}, err
	}
	next.UpdatedAtNs = ns
	err = s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		prev, _, err := loadSettings(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO remote_settings (id, enabled, listen_addr, tls_mode, tls_cert_path, tls_key_path, allowed_hosts_json, updated_at_ns)
			 VALUES (1, 1, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET enabled = 1, listen_addr = excluded.listen_addr, tls_mode = excluded.tls_mode,
			   tls_cert_path = excluded.tls_cert_path, tls_key_path = excluded.tls_key_path,
			   allowed_hosts_json = excluded.allowed_hosts_json, updated_at_ns = excluded.updated_at_ns`,
			next.ListenAddr, string(next.TLSMode), next.TLSCertPath, next.TLSKeyPath, string(hostsJSON), ns); err != nil {
			return fmt.Errorf("remote: 写入 remote_settings: %w", err)
		}
		return s.appendAudit(ctx, tx, o, ActionEnable, map[string]any{
			"listen_addr": next.ListenAddr, "tls_mode": string(next.TLSMode),
			"tls_cert_path": next.TLSCertPath, "tls_key_path": next.TLSKeyPath,
			"allowed_hosts": next.AllowedHosts, "was_enabled": prev.Enabled,
		})
	})
	if err != nil {
		return Settings{}, err
	}
	return next, nil
}

// Disable 关闭远程管理并保留其余配置（关闭后的配置用 [Store.GetSettings] 读取）。本来就未启用（含没有行）时是幂等空操作：不写库、不写审计。
// 关闭只读 enabled 一列，不要求其余列合法：配置损坏时也必须能关掉远程管理（读取方 Fail-Closed 不会启用它）。
func (s *Store) Disable(ctx context.Context, o Origin) error {
	if err := validateOrigin(o); err != nil {
		return err
	}
	ns, err := s.nowNs()
	if err != nil {
		return err
	}
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		var enabled sql.NullInt64
		switch err := tx.QueryRowContext(ctx, `SELECT enabled FROM remote_settings WHERE id = 1`).Scan(&enabled); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("remote: 读取 remote_settings: %w", err)
		case enabled.Valid && enabled.Int64 == 0:
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE remote_settings SET enabled = 0, updated_at_ns = ? WHERE id = 1`, ns); err != nil {
			return fmt.Errorf("remote: 写入 remote_settings: %w", err)
		}
		return s.appendAudit(ctx, tx, o, ActionDisable, nil)
	})
}

// ---- 设备 ----

// Pair 登记一台新设备并返回它（LastSeenNs 初始等于 CreatedAtNs）。参数不合规返回 [ErrInvalid]；会话令牌哈希已被某台设备使用返回
// [ErrTokenHashInUse]。在同一个写事务里写 remote_devices 与 remote.pair 审计（payload 含 device_id、name、role，不含令牌哈希）。
func (s *Store) Pair(ctx context.Context, o Origin, p PairParams) (Device, error) {
	if err := validateOrigin(o); err != nil {
		return Device{}, err
	}
	if err := validateText("name", p.Name, MaxNameBytes, false); err != nil {
		return Device{}, err
	}
	if !p.Role.Valid() {
		return Device{}, fmt.Errorf("%w: 未知角色 %q", ErrInvalid, string(p.Role))
	}
	if !validHex(p.SessionTokenHash, TokenHashLen) {
		return Device{}, fmt.Errorf("%w: 会话令牌哈希必须是 %d 位小写十六进制", ErrInvalid, TokenHashLen)
	}
	ns, err := s.nowNs()
	if err != nil {
		return Device{}, err
	}
	var raw [DeviceIDLen / 2]byte
	if _, err := io.ReadFull(s.rand, raw[:]); err != nil {
		return Device{}, fmt.Errorf("remote: 生成 device_id: %w", err)
	}
	d := Device{DeviceID: hex.EncodeToString(raw[:]), Name: p.Name, Role: p.Role, CreatedAtNs: ns, LastSeenNs: ns}
	err = s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		var one int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM remote_devices WHERE session_token_hash = ?`, p.SessionTokenHash).Scan(&one); {
		case err == nil:
			return ErrTokenHashInUse
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("remote: 读取 remote_devices: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO remote_devices (device_id, name, role, session_token_hash, created_at_ns, last_seen_ns, revoked_at_ns)
			 VALUES (?, ?, ?, ?, ?, ?, NULL)`,
			d.DeviceID, d.Name, string(d.Role), p.SessionTokenHash, ns, ns); err != nil {
			return fmt.Errorf("remote: 写入 remote_devices: %w", err)
		}
		return s.appendAudit(ctx, tx, o, ActionPair, map[string]any{
			"device_id": d.DeviceID, "name": d.Name, "role": string(d.Role),
		})
	})
	if err != nil {
		return Device{}, err
	}
	return d, nil
}

// GetDevice 读出一台设备（含已吊销的）。device_id 格式不合规返回 [ErrInvalid]，不存在返回 [ErrDeviceNotFound]。
func (s *Store) GetDevice(ctx context.Context, deviceID string) (Device, error) {
	if !validHex(deviceID, DeviceIDLen) {
		return Device{}, fmt.Errorf("%w: device_id 必须是 %d 位小写十六进制", ErrInvalid, DeviceIDLen)
	}
	d, found, err := loadDevice(ctx, s.st.DB(), deviceID)
	if err != nil {
		return Device{}, err
	}
	if !found {
		return Device{}, ErrDeviceNotFound
	}
	return d, nil
}

// DeviceByTokenHash 按会话令牌哈希（[SessionTokenHash] 的结果）查设备，供 Cookie 认证使用；含已吊销的设备，由调用方检查 [Device.Revoked]。
// 哈希格式不合规返回 [ErrInvalid]，没有该哈希的设备返回 [ErrDeviceNotFound]，行不合法返回 [ErrCorrupt]（绝不当作“没有”）。
func (s *Store) DeviceByTokenHash(ctx context.Context, tokenHash string) (Device, error) {
	d, _, err := s.lookupByTokenHash(ctx, tokenHash)
	return d, err
}

// lookupByTokenHash 与 [Store.DeviceByTokenHash] 相同，另返回库里存的哈希，供 [Auth.Authenticate] 再做一次常量时间比对。
func (s *Store) lookupByTokenHash(ctx context.Context, tokenHash string) (Device, string, error) {
	if !validHex(tokenHash, TokenHashLen) {
		return Device{}, "", fmt.Errorf("%w: 会话令牌哈希必须是 %d 位小写十六进制", ErrInvalid, TokenHashLen)
	}
	rows, err := s.st.DB().QueryContext(ctx, deviceSelect+` WHERE session_token_hash = ?`, tokenHash)
	if err != nil {
		return Device{}, "", fmt.Errorf("remote: 读取 remote_devices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Device{}, "", fmt.Errorf("remote: 读取 remote_devices: %w", err)
		}
		return Device{}, "", ErrDeviceNotFound
	}
	return scanDeviceHash(rows)
}

// TouchDevice 把设备的 last_seen_ns 更新为当前时间，但至少相隔 minInterval 才写一次（节流）：距上次已不足 minInterval、设备已吊销或不存在时
// 是空操作，返回 false。它是认证中间件在每个已认证请求上调用的，所以不写审计（高频、不是状态变更；last_seen_ns 只是给管理员看的“最近活动”），
// 节流判定在 UPDATE 的 WHERE 里完成，并发的多个请求至多一个真的写入。minInterval 不能为负。
func (s *Store) TouchDevice(ctx context.Context, deviceID string, minInterval time.Duration) (bool, error) {
	if !validHex(deviceID, DeviceIDLen) {
		return false, fmt.Errorf("%w: device_id 必须是 %d 位小写十六进制", ErrInvalid, DeviceIDLen)
	}
	if minInterval < 0 {
		return false, fmt.Errorf("%w: 节流间隔不能为负", ErrInvalid)
	}
	ns, err := s.nowNs()
	if err != nil {
		return false, err
	}
	var touched bool
	err = s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE remote_devices SET last_seen_ns = ? WHERE device_id = ? AND revoked_at_ns IS NULL AND last_seen_ns <= ? AND last_seen_ns < ?`,
			ns, deviceID, ns-int64(minInterval), ns)
		if err != nil {
			return fmt.Errorf("remote: 更新 last_seen_ns: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("remote: 更新 last_seen_ns: %w", err)
		}
		touched = n > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return touched, nil
}

// RecordLockout 写一条 remote.auth_lockout 审计（actor 为 system，client 为 web）。payload 只含限速范围、来源桶、失败次数与锁定时长，
// 不含任何令牌或 Cookie。它不属于某个状态变更的事务，所以直接 Append；失败由调用方记日志，不影响锁定本身（锁定在内存里，先于审计生效）。
func (s *Store) RecordLockout(ctx context.Context, ev LockoutEvent) error {
	_, err := s.log.Append(ctx, audit.Entry{Actor: "system", Action: ActionAuthLockout, Payload: map[string]any{
		"client": "web", "scope": ev.Scope, "source": ev.Source, "failures": ev.Failures,
		"window_ns": int64(ev.Window), "lockout_ns": int64(ev.Duration), "locked_until_ns": ev.Until.UnixNano(),
	}})
	if err != nil {
		return fmt.Errorf("remote: 写审计: %w", err)
	}
	return nil
}

// ListDevices 按配对时间（再按 device_id）升序列出设备；includeRevoked 为假时不含已吊销的。没有设备时返回空切片。
func (s *Store) ListDevices(ctx context.Context, includeRevoked bool) ([]Device, error) {
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT device_id, name, role, session_token_hash, created_at_ns, last_seen_ns, revoked_at_ns
		 FROM remote_devices ORDER BY created_at_ns, device_id`)
	if err != nil {
		return nil, fmt.Errorf("remote: 读取 remote_devices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Device{}
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		if includeRevoked || !d.Revoked() {
			out = append(out, d)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("remote: 读取 remote_devices: %w", err)
	}
	return out, nil
}

// Revoke 立即吊销设备，并在同一个写事务里把它的全部有效 Passkey 一并标记失效，写 remote.revoke 审计
// （payload 含 device_id、role 与失效的 Passkey 数 passkeys_revoked）。返回吊销后的设备。
// 设备不存在返回 [ErrDeviceNotFound]；已吊销时幂等返回现状，不写库、不写审计。
func (s *Store) Revoke(ctx context.Context, o Origin, deviceID string) (Device, error) {
	if err := validateOrigin(o); err != nil {
		return Device{}, err
	}
	if !validHex(deviceID, DeviceIDLen) {
		return Device{}, fmt.Errorf("%w: device_id 必须是 %d 位小写十六进制", ErrInvalid, DeviceIDLen)
	}
	ns, err := s.nowNs()
	if err != nil {
		return Device{}, err
	}
	var out Device
	err = s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		d, found, err := loadDevice(ctx, tx, deviceID)
		if err != nil {
			return err
		}
		if !found {
			return ErrDeviceNotFound
		}
		out = d
		if d.Revoked() {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE remote_devices SET revoked_at_ns = ? WHERE device_id = ?`, ns, deviceID); err != nil {
			return fmt.Errorf("remote: 写入 remote_devices: %w", err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE remote_passkeys SET revoked_at_ns = ? WHERE device_id = ? AND revoked_at_ns IS NULL`, ns, deviceID)
		if err != nil {
			return fmt.Errorf("remote: 写入 remote_passkeys: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("remote: 读取失效的 Passkey 数: %w", err)
		}
		out.RevokedAtNs = ns
		return s.appendAudit(ctx, tx, o, ActionRevoke, map[string]any{
			"device_id": deviceID, "role": string(d.Role), "passkeys_revoked": n,
		})
	})
	if err != nil {
		return Device{}, err
	}
	return out, nil
}

// ---- Passkey ----

// RegisterPasskey 为设备登记一个 Passkey。设备必须存在（[ErrDeviceNotFound]）、未吊销（[ErrDeviceRevoked]）且是 admin
// （[ErrRoleNotAllowed]）；凭据 ID 已存在（含已失效的）返回 [ErrPasskeyExists]。在同一个写事务里写 remote_passkeys 与
// remote.passkey_register 审计（payload 含 device_id、role、cred_id、rp_id，不含公钥）。
func (s *Store) RegisterPasskey(ctx context.Context, o Origin, p PasskeyParams) (Passkey, error) {
	if err := validateOrigin(o); err != nil {
		return Passkey{}, err
	}
	if !validHex(p.DeviceID, DeviceIDLen) {
		return Passkey{}, fmt.Errorf("%w: device_id 必须是 %d 位小写十六进制", ErrInvalid, DeviceIDLen)
	}
	if err := validateCredID(p.CredID); err != nil {
		return Passkey{}, err
	}
	if n := len(p.PublicKeyCOSE); n == 0 || n > MaxPublicKeyBytes {
		return Passkey{}, fmt.Errorf("%w: 公钥长度 %d，必须在 1 到 %d 字节之间", ErrInvalid, n, MaxPublicKeyBytes)
	}
	if p.SignCount < 0 || p.SignCount > MaxSignCount {
		return Passkey{}, fmt.Errorf("%w: sign_count %d 超出 0 到 %d", ErrInvalid, p.SignCount, int64(MaxSignCount))
	}
	if err := validateText("rp_id", p.RPID, MaxRPIDBytes, false); err != nil {
		return Passkey{}, err
	}
	ns, err := s.nowNs()
	if err != nil {
		return Passkey{}, err
	}
	pk := Passkey{
		CredID: p.CredID, DeviceID: p.DeviceID, PublicKeyCOSE: append([]byte(nil), p.PublicKeyCOSE...),
		SignCount: p.SignCount, RPID: p.RPID, CreatedAtNs: ns,
	}
	err = s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		d, found, err := loadDevice(ctx, tx, p.DeviceID)
		if err != nil {
			return err
		}
		switch {
		case !found:
			return ErrDeviceNotFound
		case d.Revoked():
			return ErrDeviceRevoked
		case d.Role != RoleAdmin:
			return ErrRoleNotAllowed
		}
		var one int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM remote_passkeys WHERE cred_id = ?`, p.CredID).Scan(&one); {
		case err == nil:
			return ErrPasskeyExists
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO remote_passkeys (cred_id, device_id, public_key_cose, sign_count, rp_id, created_at_ns, revoked_at_ns)
			 VALUES (?, ?, ?, ?, ?, ?, NULL)`,
			pk.CredID, pk.DeviceID, pk.PublicKeyCOSE, pk.SignCount, pk.RPID, ns); err != nil {
			return fmt.Errorf("remote: 写入 remote_passkeys: %w", err)
		}
		return s.appendAudit(ctx, tx, o, ActionPasskeyRegister, map[string]any{
			"device_id": pk.DeviceID, "role": string(d.Role), "cred_id": pk.CredID, "rp_id": pk.RPID,
		})
	})
	if err != nil {
		return Passkey{}, err
	}
	return pk, nil
}

// GetPasskey 读出一个 Passkey（含已失效的）。凭据 ID 不合规返回 [ErrInvalid]，不存在返回 [ErrPasskeyNotFound]。
func (s *Store) GetPasskey(ctx context.Context, credID string) (Passkey, error) {
	if err := validateCredID(credID); err != nil {
		return Passkey{}, err
	}
	rows, err := s.st.DB().QueryContext(ctx, passkeySelect+` WHERE cred_id = ?`, credID)
	if err != nil {
		return Passkey{}, fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Passkey{}, fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
		}
		return Passkey{}, ErrPasskeyNotFound
	}
	return scanPasskey(rows)
}

// ListPasskeys 按登记时间（再按 cred_id）升序列出设备的 Passkey；includeRevoked 为假时不含已失效的。没有时返回空切片。
func (s *Store) ListPasskeys(ctx context.Context, deviceID string, includeRevoked bool) ([]Passkey, error) {
	if !validHex(deviceID, DeviceIDLen) {
		return nil, fmt.Errorf("%w: device_id 必须是 %d 位小写十六进制", ErrInvalid, DeviceIDLen)
	}
	rows, err := s.st.DB().QueryContext(ctx, passkeySelect+` WHERE device_id = ? ORDER BY created_at_ns, cred_id`, deviceID)
	if err != nil {
		return nil, fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Passkey{}
	for rows.Next() {
		pk, err := scanPasskey(rows)
		if err != nil {
			return nil, err
		}
		if includeRevoked || !pk.Revoked() {
			out = append(out, pk)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
	}
	return out, nil
}

// ---- 审计 ----

// appendAudit 在 tx 里写一条审计。payload 里 client 与 remote_addr 由 Origin 给出，最后写入，同名键以它们为准。
func (s *Store) appendAudit(ctx context.Context, tx *store.WriteTx, o Origin, action string, fields map[string]any) error {
	payload := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		payload[k] = v
	}
	payload["client"] = o.Client
	if o.RemoteAddr != "" {
		payload["remote_addr"] = o.RemoteAddr
	}
	if _, err := s.log.AppendTx(ctx, tx, audit.Entry{Actor: o.Actor, Action: action, Payload: payload}); err != nil {
		return fmt.Errorf("remote: 写审计: %w", err)
	}
	return nil
}

// ---- 校验 ----

func validateOrigin(o Origin) error {
	if err := validateText("client", o.Client, MaxClientBytes, false); err != nil {
		return err
	}
	return validateText("remote_addr", o.RemoteAddr, MaxRemoteAddrBytes, true)
}

func validateText(name, s string, max int, allowEmpty bool) error {
	if s == "" && !allowEmpty {
		return fmt.Errorf("%w: %s 不能为空", ErrInvalid, name)
	}
	if len(s) > max {
		return fmt.Errorf("%w: %s %d 字节，超过上限 %d", ErrInvalid, name, len(s), max)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s 不是合法 UTF-8", ErrInvalid, name)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s 含控制字符", ErrInvalid, name)
		}
	}
	return nil
}

// validHex 报告 s 是否恰为 n 位小写十六进制。
func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validateCredID(id string) error {
	if id == "" || len(id) > MaxCredIDBytes {
		return fmt.Errorf("%w: cred_id 长度 %d，必须在 1 到 %d 之间", ErrInvalid, len(id), MaxCredIDBytes)
	}
	for i := 0; i < len(id); i++ {
		if !isBase64URLByte(id[i]) {
			return fmt.Errorf("%w: cred_id 必须是 base64url（无填充）字符", ErrInvalid)
		}
	}
	return nil
}

func isBase64URLByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

func normalizeHosts(in []string) []string {
	out := make([]string, 0, len(in))
	for _, h := range in {
		out = append(out, strings.ToLower(h))
	}
	return out
}

// validateSettings 是写（[Store.Enable]）与读（[Store.GetSettings]）共用的配置校验：写进去的配置下次一定读得出来。
// 已启用时 ListenAddr 必填；未启用时可为空，非空则同样要合法。AllowedHosts 必须已是小写且不重复。
func validateSettings(s Settings) error {
	if s.ListenAddr != "" || s.Enabled {
		if err := validateListenAddr(s.ListenAddr); err != nil {
			return err
		}
	}
	switch s.TLSMode {
	case TLSAutoCA:
		if s.TLSCertPath != "" || s.TLSKeyPath != "" {
			return fmt.Errorf("%w: tls_mode = auto_ca 时证书与私钥路径必须为空", ErrInvalid)
		}
	case TLSFiles:
		for _, f := range []struct{ name, path string }{{"tls_cert_path", s.TLSCertPath}, {"tls_key_path", s.TLSKeyPath}} {
			if err := validateText(f.name, f.path, MaxPathBytes, false); err != nil {
				return err
			}
			if !filepath.IsAbs(f.path) {
				return fmt.Errorf("%w: %s 必须是绝对路径", ErrInvalid, f.name)
			}
		}
	default:
		return fmt.Errorf("%w: 未知 tls_mode %q", ErrInvalid, string(s.TLSMode))
	}
	if len(s.AllowedHosts) > MaxAllowedHosts {
		return fmt.Errorf("%w: allowed_hosts 有 %d 项，超过上限 %d", ErrInvalid, len(s.AllowedHosts), MaxAllowedHosts)
	}
	seen := make(map[string]bool, len(s.AllowedHosts))
	for _, h := range s.AllowedHosts {
		if err := validateText("allowed_hosts 项", h, MaxHostBytes, false); err != nil {
			return err
		}
		if h != strings.ToLower(h) || strings.ContainsFunc(h, func(r rune) bool { return unicode.IsSpace(r) || r == '/' || r == '\\' }) {
			return fmt.Errorf("%w: allowed_hosts 项 %q 必须是不含空白与斜杠的小写主机名", ErrInvalid, h)
		}
		if seen[h] {
			return fmt.Errorf("%w: allowed_hosts 项 %q 重复", ErrInvalid, h)
		}
		seen[h] = true
	}
	return nil
}

func validateListenAddr(addr string) error {
	if err := validateText("listen_addr", addr, MaxAddrBytes, false); err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: listen_addr 必须是 host:port: %v", ErrInvalid, err)
	}
	if host == "" || strings.ContainsFunc(host, unicode.IsSpace) {
		return fmt.Errorf("%w: listen_addr 的主机部分不能为空或含空白", ErrInvalid)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return fmt.Errorf("%w: listen_addr 的端口 %q 必须是 1 到 65535 的十进制数", ErrInvalid, port)
	}
	return nil
}

// ---- 读取与解码（列类型在 SQLite 里是弱类型，按动态类型严格检查，而不是依赖 Scan 的宽松转换）----

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type scanner interface{ Scan(dest ...any) error }

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, a...))
}

// loadSettings 读取并校验 remote_settings；表里没有行时返回默认配置与 found = false。
func loadSettings(ctx context.Context, q queryer) (Settings, bool, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, enabled, listen_addr, tls_mode, tls_cert_path, tls_key_path, allowed_hosts_json, updated_at_ns FROM remote_settings`)
	if err != nil {
		return Settings{}, false, fmt.Errorf("remote: 读取 remote_settings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := Settings{TLSMode: TLSAutoCA, AllowedHosts: []string{}}
	n := 0
	for rows.Next() {
		var id, enabled, addr, mode, cert, key, hosts, updated any
		if err := rows.Scan(&id, &enabled, &addr, &mode, &cert, &key, &hosts, &updated); err != nil {
			return Settings{}, false, fmt.Errorf("remote: 读取 remote_settings: %w", err)
		}
		n++
		s, err := decodeSettings(id, enabled, addr, mode, cert, key, hosts, updated)
		if err != nil {
			return Settings{}, false, err
		}
		out = s
	}
	if err := rows.Err(); err != nil {
		return Settings{}, false, fmt.Errorf("remote: 读取 remote_settings: %w", err)
	}
	if n > 1 {
		return Settings{}, false, corrupt("remote_settings 有 %d 行，至多允许 1 行", n)
	}
	return out, n == 1, nil
}

func decodeSettings(id, enabled, addr, mode, cert, key, hosts, updated any) (Settings, error) {
	i, ok1 := id.(int64)
	e, ok2 := enabled.(int64)
	a, ok3 := addr.(string)
	m, ok4 := mode.(string)
	c, ok5 := cert.(string)
	k, ok6 := key.(string)
	h, ok7 := hosts.(string)
	u, ok8 := updated.(int64)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return Settings{}, corrupt("remote_settings 的列类型不符")
	}
	if i != 1 {
		return Settings{}, corrupt("remote_settings 的 id = %d，只允许 1", i)
	}
	if e != 0 && e != 1 {
		return Settings{}, corrupt("remote_settings 的 enabled = %d，只允许 0 或 1", e)
	}
	if u < 0 {
		return Settings{}, corrupt("remote_settings 的 updated_at_ns = %d 为负", u)
	}
	if !strings.HasPrefix(h, "[") {
		return Settings{}, corrupt("remote_settings 的 allowed_hosts_json 不是 JSON 数组")
	}
	var list []string
	if err := json.Unmarshal([]byte(h), &list); err != nil {
		return Settings{}, corrupt("remote_settings 的 allowed_hosts_json 不是字符串数组: %v", err)
	}
	if list == nil {
		list = []string{}
	}
	s := Settings{
		Enabled: e == 1, ListenAddr: a, TLSMode: TLSMode(m), TLSCertPath: c, TLSKeyPath: k,
		AllowedHosts: list, UpdatedAtNs: u,
	}
	if err := validateSettings(s); err != nil {
		return Settings{}, fmt.Errorf("%w: remote_settings: %w", ErrCorrupt, err)
	}
	return s, nil
}

const deviceSelect = `SELECT device_id, name, role, session_token_hash, created_at_ns, last_seen_ns, revoked_at_ns FROM remote_devices`

func loadDevice(ctx context.Context, q queryer, deviceID string) (Device, bool, error) {
	rows, err := q.QueryContext(ctx, deviceSelect+` WHERE device_id = ?`, deviceID)
	if err != nil {
		return Device{}, false, fmt.Errorf("remote: 读取 remote_devices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Device{}, false, fmt.Errorf("remote: 读取 remote_devices: %w", err)
		}
		return Device{}, false, nil
	}
	d, err := scanDevice(rows)
	if err != nil {
		return Device{}, false, err
	}
	return d, true, nil
}

func scanDevice(r scanner) (Device, error) {
	d, _, err := scanDeviceHash(r)
	return d, err
}

// scanDeviceHash 同 scanDevice，另返回 session_token_hash 列（已校验为 64 位小写十六进制）。
func scanDeviceHash(r scanner) (Device, string, error) {
	var id, name, role, hash, created, seen, revoked any
	if err := r.Scan(&id, &name, &role, &hash, &created, &seen, &revoked); err != nil {
		return Device{}, "", fmt.Errorf("remote: 读取 remote_devices: %w", err)
	}
	did, ok1 := id.(string)
	nm, ok2 := name.(string)
	rl, ok3 := role.(string)
	h, ok4 := hash.(string)
	c, ok5 := created.(int64)
	l, ok6 := seen.(int64)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return Device{}, "", corrupt("remote_devices 的列类型不符")
	}
	d := Device{DeviceID: did, Name: nm, Role: Role(rl), CreatedAtNs: c, LastSeenNs: l}
	if !validHex(did, DeviceIDLen) {
		return Device{}, "", corrupt("remote_devices 的 device_id %q 不合法", did)
	}
	if !d.Role.Valid() {
		return Device{}, "", corrupt("remote_devices %s 的 role %q 未知", did, rl)
	}
	if !validHex(h, TokenHashLen) {
		return Device{}, "", corrupt("remote_devices %s 的 session_token_hash 不是 %d 位小写十六进制", did, TokenHashLen)
	}
	if err := validateText("name", nm, MaxNameBytes, false); err != nil {
		return Device{}, "", fmt.Errorf("%w: remote_devices %s: %w", ErrCorrupt, did, err)
	}
	if c <= 0 || l <= 0 {
		return Device{}, "", corrupt("remote_devices %s 的时间戳必须为正", did)
	}
	rv, err := decodeRevoked(revoked)
	if err != nil {
		return Device{}, "", fmt.Errorf("%w: remote_devices %s: %w", ErrCorrupt, did, err)
	}
	d.RevokedAtNs = rv
	return d, h, nil
}

const passkeySelect = `SELECT cred_id, device_id, public_key_cose, sign_count, rp_id, created_at_ns, revoked_at_ns FROM remote_passkeys`

func scanPasskey(r scanner) (Passkey, error) {
	var cred, dev, pub, sc, rp, created, revoked any
	if err := r.Scan(&cred, &dev, &pub, &sc, &rp, &created, &revoked); err != nil {
		return Passkey{}, fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
	}
	cid, ok1 := cred.(string)
	did, ok2 := dev.(string)
	pk, ok3 := pub.([]byte)
	n, ok4 := sc.(int64)
	rpid, ok5 := rp.(string)
	c, ok6 := created.(int64)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return Passkey{}, corrupt("remote_passkeys 的列类型不符")
	}
	if err := validateCredID(cid); err != nil {
		return Passkey{}, fmt.Errorf("%w: remote_passkeys: %w", ErrCorrupt, err)
	}
	if !validHex(did, DeviceIDLen) {
		return Passkey{}, corrupt("remote_passkeys %s 的 device_id 不合法", cid)
	}
	if len(pk) == 0 || len(pk) > MaxPublicKeyBytes {
		return Passkey{}, corrupt("remote_passkeys %s 的公钥长度 %d 不合法", cid, len(pk))
	}
	if n < 0 || n > MaxSignCount {
		return Passkey{}, corrupt("remote_passkeys %s 的 sign_count = %d 越界", cid, n)
	}
	if err := validateText("rp_id", rpid, MaxRPIDBytes, false); err != nil {
		return Passkey{}, fmt.Errorf("%w: remote_passkeys %s: %w", ErrCorrupt, cid, err)
	}
	if c <= 0 {
		return Passkey{}, corrupt("remote_passkeys %s 的 created_at_ns 必须为正", cid)
	}
	rv, err := decodeRevoked(revoked)
	if err != nil {
		return Passkey{}, fmt.Errorf("%w: remote_passkeys %s: %w", ErrCorrupt, cid, err)
	}
	return Passkey{
		CredID: cid, DeviceID: did, PublicKeyCOSE: append([]byte(nil), pk...), SignCount: n, RPID: rpid,
		CreatedAtNs: c, RevokedAtNs: rv,
	}, nil
}

// decodeRevoked 解码可空的 revoked_at_ns：NULL 为 0（未吊销），否则必须是正整数。
func decodeRevoked(v any) (int64, error) {
	switch x := v.(type) {
	case nil:
		return 0, nil
	case int64:
		if x <= 0 {
			return 0, fmt.Errorf("revoked_at_ns = %d 必须为正", x)
		}
		return x, nil
	default:
		return 0, errors.New("revoked_at_ns 列类型不符")
	}
}
