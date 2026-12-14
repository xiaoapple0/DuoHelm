package gatewayclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// ActionPair 与 ActionUnpair 是审计 action。
	ActionPair   = "gateway.pair"
	ActionUnpair = "gateway.unpair"

	// KeyIDPrefix 是客户端私钥在密钥库里的条目 id 前缀：条目 id 为 KeyIDPrefix + gateway_id（见 [KeyID]）。
	KeyIDPrefix = "gw.key."

	// GatewayIDLen 是 gateway_id 的长度：服务端叶证书 SHA-256 指纹前 16 字节的小写十六进制。
	GatewayIDLen = 32

	// MaxNameBytes 与 MaxAddrBytes 是显示名与地址的字节数上限。
	MaxNameBytes = 64
	MaxAddrBytes = 255

	// cleanupTimeout 是回滚清理（读表确认、删私钥）的时限；清理不受调用方 ctx 取消影响。
	cleanupTimeout = 10 * time.Second
)

var (
	// ErrInvalid 表示参数不合规；没有发生任何读写（密钥库与表都未改动）。
	ErrInvalid = errors.New("gatewayclient: 参数不合规")
	// ErrSecretsUnavailable 表示没有可用的密钥库：配对、解除配对与读取客户端证书都需要它（Fail-Closed）。
	ErrSecretsUnavailable = errors.New("gatewayclient: 密钥库不可用：配对或连接已配对网关需要密钥库，请先以 --secrets-backend keyring 或 file 启动 daemon")
	// ErrPeerNotFound 表示没有该 gateway_id 的已配对网关。
	ErrPeerNotFound = errors.New("gatewayclient: 没有该已配对网关")
	// ErrPeerExists 表示该 gateway_id 已配对；须先解除配对，不覆盖已有私钥。
	ErrPeerExists = errors.New("gatewayclient: 该网关已配对，请先解除配对")
	// ErrCorruptPeer 表示 gateway_peers 里的行不合法，或与密钥库里的私钥不匹配：状态未知，拒绝当作“没有”（Fail-Closed）。
	ErrCorruptPeer = errors.New("gatewayclient: gateway_peers 的行不合法")
	// ErrKeyCleanup 表示表与审计已提交，但随后删除（或回滚删除）密钥库里的私钥条目失败，残留条目无人引用。
	ErrKeyCleanup = errors.New("gatewayclient: 私钥条目清理失败")
)

// Peer 是一个已配对的网关。不含私钥：私钥只存在于密钥库的 [Peer.SecretKeyID] 条目里。
type Peer struct {
	GatewayID         string // 32 位小写十六进制
	Name              string
	Addr              string // host:port
	ServerFingerprint string // 固定的服务端叶证书指纹（64 位小写十六进制）
	ClientCertPEM     string // 内核的客户端叶证书（公开信息）
	ClientFingerprint string // 客户端叶证书指纹（64 位小写十六进制）
	SecretKeyID       string // 密钥库里客户端私钥条目的 id，恒为 KeyIDPrefix + GatewayID
	Enabled           bool
	PairedAtNs        int64 // 配对完成的 UTC 纳秒时间戳
}

// NewPeer 是 [PeerStore.SavePeer] 的输入。ClientKey 是客户端叶证书对应的 PKCS#8 PEM 私钥，只写入密钥库。
// 客户端指纹由证书算出，不接受调用方给定；新配对的网关恒为启用。
type NewPeer struct {
	GatewayID         string
	Name              string
	Addr              string
	ServerFingerprint string // 接受 gwcrypto.ParseFingerprint 的两种写法，存储前规范化
	ClientCertPEM     []byte
	ClientKey         gwcrypto.PrivateKeyPEM
}

// KeyID 返回 gatewayID 对应的私钥在密钥库里的条目 id。
func KeyID(gatewayID string) string { return KeyIDPrefix + gatewayID }

// PeerStore 是已配对网关的持久化存储，用 [NewPeerStore] 构造，可被多个 goroutine 并发使用。
type PeerStore struct {
	st    *store.Store
	log   *audit.Log
	sec   secrets.Store // 可为 nil：见 [ErrSecretsUnavailable]
	clock Clock

	mu sync.Mutex // 串行化 SavePeer / DeletePeer（含密钥库写入、写事务与清理）
}

// NewPeerStore 构造 PeerStore。st 与 log 不能为空；sec 为 nil 表示没有密钥库（daemon 以 --secrets-backend none 启动）：
// 此时 ListPeers 与 GetPeer 仍可用，SavePeer、DeletePeer 与 LoadClientCert 返回 [ErrSecretsUnavailable]。clock 为 nil 时使用 [SystemClock]。
// 表由 store 的迁移 0050_gateway.sql 创建。
func NewPeerStore(st *store.Store, log *audit.Log, sec secrets.Store, clock Clock) (*PeerStore, error) {
	if st == nil || log == nil {
		return nil, errors.New("gatewayclient: NewPeerStore 的 store 与 audit.Log 不能为空")
	}
	if clock == nil {
		clock = SystemClock
	}
	return &PeerStore{st: st, log: log, sec: sec, clock: clock}, nil
}

// SavePeer 保存一个新配对的网关（恒为启用）并返回它。步骤：校验输入（含证书与私钥是否匹配）→ 先把私钥写入密钥库 →
// 在同一个写事务里写 gateway_peers 与 gateway.pair 审计；事务失败则删除刚写入的私钥。actor 是审计的操作者。
// 同一 gateway_id 已存在返回 [ErrPeerExists]，不改动已有私钥。审计 payload 不含私钥与私钥条目 id。
// actor 由 audit 在写事务内校验（本包不复制它的规则以免口径分叉）：非法 actor 会先写入再回滚删除私钥，不留孤儿私钥。
func (s *PeerStore) SavePeer(ctx context.Context, actor string, np NewPeer) (Peer, error) {
	if s.sec == nil {
		return Peer{}, ErrSecretsUnavailable
	}
	key := bytes.Clone(np.ClientKey.Bytes()) // Bytes 不复制：清零的必须是副本，不能动调用方的私钥
	defer clear(key)
	p, err := s.prepare(np, key)
	if err != nil {
		return Peer{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	switch _, err := s.getPeer(ctx, s.st.DB(), p.GatewayID); {
	case err == nil:
		return Peer{}, ErrPeerExists
	case !errors.Is(err, ErrPeerNotFound):
		return Peer{}, err
	}

	if err := s.sec.Set(ctx, p.SecretKeyID, key); err != nil {
		// 超时类失败无法确认是否已写入：此刻没有任何表行引用该条目，尽力删除。
		return Peer{}, errors.Join(fmt.Errorf("gatewayclient: 写入客户端私钥: %w", err), s.rollbackKey(ctx, p.GatewayID))
	}
	if err := s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO gateway_peers (gateway_id, name, addr, server_fingerprint, client_cert_pem, client_fingerprint, secret_key_id, enabled, paired_at_ns)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			p.GatewayID, p.Name, p.Addr, p.ServerFingerprint, p.ClientCertPEM, p.ClientFingerprint, p.SecretKeyID, p.PairedAtNs); err != nil {
			return fmt.Errorf("gatewayclient: 写入 gateway_peers: %w", err)
		}
		if _, err := s.log.AppendTx(ctx, tx, audit.Entry{
			Actor: actor, Action: ActionPair, Payload: map[string]any{
				"gateway_id": p.GatewayID, "name": p.Name, "addr": p.Addr,
				"server_fingerprint": p.ServerFingerprint, "client_fingerprint": p.ClientFingerprint,
			},
		}); err != nil {
			return fmt.Errorf("gatewayclient: 写审计: %w", err)
		}
		return nil
	}); err != nil {
		return Peer{}, errors.Join(err, s.rollbackKey(ctx, p.GatewayID))
	}
	return p, nil
}

// rollbackKey 在写事务失败后删除刚写入的私钥条目。它先确认该网关确实没有表行（ErrPeerNotFound）：提交结果无法确认
// （读取失败）或行已存在时保留条目——误删已提交网关的私钥比留下一个无人引用的条目更糟。清理不受调用方 ctx 取消影响。
// 返回 nil 表示没有残留。
func (s *PeerStore) rollbackKey(ctx context.Context, gatewayID string) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if _, err := s.getPeer(cctx, s.st.DB(), gatewayID); !errors.Is(err, ErrPeerNotFound) {
		return fmt.Errorf("%w: 无法确认网关记录未提交，已保留条目 %s", ErrKeyCleanup, KeyID(gatewayID))
	}
	if err := s.sec.Delete(cctx, KeyID(gatewayID)); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return fmt.Errorf("%w: 删除条目 %s: %w", ErrKeyCleanup, KeyID(gatewayID), err)
	}
	return nil
}

// DeletePeer 解除与网关的配对：在写事务里删除 gateway_peers 行并写 gateway.unpair 审计，提交后删除密钥库里的私钥条目。
// 没有该网关返回 [ErrPeerNotFound]；行不合法返回 [ErrCorruptPeer]（不删除）。提交后删私钥失败时返回满足
// errors.Is(err, [ErrKeyCleanup]) 的错误：网关已解除配对。
func (s *PeerStore) DeletePeer(ctx context.Context, actor, gatewayID string) error {
	if s.sec == nil {
		return ErrSecretsUnavailable
	}
	if err := validateGatewayID(gatewayID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		p, err := s.getPeer(ctx, tx, gatewayID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gateway_peers WHERE gateway_id = ?`, gatewayID); err != nil {
			return fmt.Errorf("gatewayclient: 删除 gateway_peers: %w", err)
		}
		if _, err := s.log.AppendTx(ctx, tx, audit.Entry{
			Actor: actor, Action: ActionUnpair, Payload: map[string]any{
				"gateway_id": p.GatewayID, "name": p.Name, "addr": p.Addr, "server_fingerprint": p.ServerFingerprint,
			},
		}); err != nil {
			return fmt.Errorf("gatewayclient: 写审计: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	// 提交后清理：不受调用方 ctx 取消影响，否则取消会把“已解除配对”变成残留私钥。
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := s.sec.Delete(cctx, KeyID(gatewayID)); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return fmt.Errorf("%w: 网关已解除配对，删除条目 %s: %w", ErrKeyCleanup, KeyID(gatewayID), err)
	}
	return nil
}

// GetPeer 返回一个已配对网关；不存在返回 [ErrPeerNotFound]，行不合法返回 [ErrCorruptPeer]。
func (s *PeerStore) GetPeer(ctx context.Context, gatewayID string) (Peer, error) {
	if err := validateGatewayID(gatewayID); err != nil {
		return Peer{}, err
	}
	return s.getPeer(ctx, s.st.DB(), gatewayID)
}

// ListPeers 按配对时间（再按 gateway_id）升序返回全部已配对网关。任何一行不合法都返回 [ErrCorruptPeer]，不返回部分结果。
func (s *PeerStore) ListPeers(ctx context.Context) ([]Peer, error) {
	rows, err := s.st.DB().QueryContext(ctx, selectPeers+` ORDER BY paired_at_ns, gateway_id`)
	if err != nil {
		return nil, fmt.Errorf("gatewayclient: 读取 gateway_peers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Peer
	for rows.Next() {
		p, err := decodeRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewayclient: 读取 gateway_peers: %w", err)
	}
	return out, nil
}

// LoadClientCert 从表读出客户端证书、从密钥库读出私钥，组装可交给 gwcrypto.NewPinnedClientTLSConfig 的 tls.Certificate。
// 没有密钥库返回 [ErrSecretsUnavailable]；密钥库里没有私钥（secrets.ErrNotFound）、证书与私钥不匹配或证书与记录的指纹不一致
// 都是错误，绝不返回部分结果。不检查 Enabled，由调用方决定是否连接。
func (s *PeerStore) LoadClientCert(ctx context.Context, gatewayID string) (tls.Certificate, error) {
	if s.sec == nil {
		return tls.Certificate{}, ErrSecretsUnavailable
	}
	if err := validateGatewayID(gatewayID); err != nil {
		return tls.Certificate{}, err
	}
	p, err := s.getPeer(ctx, s.st.DB(), gatewayID)
	if err != nil {
		return tls.Certificate{}, err
	}
	key, err := s.sec.Get(ctx, p.SecretKeyID)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("gatewayclient: 读取客户端私钥: %w", err)
	}
	defer clear(key)
	cert, err := gwcrypto.LoadKeyPair([]byte(p.ClientCertPEM), key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%w: 客户端证书与密钥库里的私钥不匹配: %w", ErrCorruptPeer, err)
	}
	return cert, nil
}

// prepare 校验输入并构造要写入的 [Peer]。key 是 np.ClientKey 的明文拷贝，校验与错误信息都不回显它。
func (s *PeerStore) prepare(np NewPeer, key []byte) (Peer, error) {
	if err := validateGatewayID(np.GatewayID); err != nil {
		return Peer{}, err
	}
	if err := validateName(np.Name); err != nil {
		return Peer{}, err
	}
	if err := validateAddr(np.Addr); err != nil {
		return Peer{}, err
	}
	srvFP, err := gwcrypto.ParseFingerprint(np.ServerFingerprint)
	if err != nil {
		return Peer{}, fmt.Errorf("%w: server_fingerprint: %w", ErrInvalid, err)
	}
	leaf, err := gwcrypto.ParseCertificatePEM(np.ClientCertPEM)
	if err != nil {
		return Peer{}, fmt.Errorf("%w: client_cert_pem: %w", ErrInvalid, err)
	}
	if len(key) == 0 || len(key) > secrets.MaxValueSize {
		return Peer{}, fmt.Errorf("%w: 客户端私钥长度须为 1–%d 字节", ErrInvalid, secrets.MaxValueSize)
	}
	if _, err := gwcrypto.LoadKeyPair(np.ClientCertPEM, key); err != nil {
		return Peer{}, fmt.Errorf("%w: 客户端证书与私钥不匹配: %w", ErrInvalid, err)
	}
	now := s.clock.Now()
	ns := now.UnixNano()
	if !now.Equal(time.Unix(0, ns)) || ns <= 0 {
		return Peer{}, errors.New("gatewayclient: 时钟时间超出纳秒时间戳可表示的范围")
	}
	return Peer{
		GatewayID: np.GatewayID, Name: np.Name, Addr: np.Addr, ServerFingerprint: srvFP,
		ClientCertPEM: string(np.ClientCertPEM), ClientFingerprint: gwcrypto.CertFingerprintSHA256(leaf),
		SecretKeyID: KeyID(np.GatewayID), Enabled: true, PairedAtNs: ns,
	}, nil
}

const selectPeers = `SELECT gateway_id, name, addr, server_fingerprint, client_cert_pem, client_fingerprint, secret_key_id, enabled, paired_at_ns FROM gateway_peers`

// rowQuerier 由 *sql.DB（读池）与 *store.WriteTx（写事务）共同满足，使读取使用同一个口径。
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *PeerStore) getPeer(ctx context.Context, q rowQuerier, gatewayID string) (Peer, error) {
	row := q.QueryRowContext(ctx, selectPeers+` WHERE gateway_id = ?`, gatewayID)
	p, err := decodeRow(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Peer{}, ErrPeerNotFound
	}
	return p, err
}

// decodeRow 读取并校验一行。列类型在 SQLite 里是弱类型，所以按动态类型严格检查，而不是依赖 Scan 的宽松转换。
// 读取失败（含 sql.ErrNoRows）原样返回，其余不合法的行返回 [ErrCorruptPeer]。
func decodeRow(scan func(dest ...any) error) (Peer, error) {
	var gid, name, addr, srvFP, certPEM, cliFP, keyID, enabled, paired any
	if err := scan(&gid, &name, &addr, &srvFP, &certPEM, &cliFP, &keyID, &enabled, &paired); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Peer{}, err
		}
		return Peer{}, fmt.Errorf("gatewayclient: 读取 gateway_peers: %w", err)
	}
	strs := [7]string{}
	for i, v := range []any{gid, name, addr, srvFP, certPEM, cliFP, keyID} {
		str, ok := v.(string)
		if !ok {
			return Peer{}, fmt.Errorf("%w: 第 %d 列类型不符", ErrCorruptPeer, i+1)
		}
		strs[i] = str
	}
	en, ok1 := enabled.(int64)
	ns, ok2 := paired.(int64)
	if !ok1 || !ok2 {
		return Peer{}, fmt.Errorf("%w: enabled 或 paired_at_ns 的列类型不符", ErrCorruptPeer)
	}
	if en != 0 && en != 1 {
		return Peer{}, fmt.Errorf("%w: enabled = %d，只允许 0 或 1", ErrCorruptPeer, en)
	}
	p := Peer{
		GatewayID: strs[0], Name: strs[1], Addr: strs[2], ServerFingerprint: strs[3], ClientCertPEM: strs[4],
		ClientFingerprint: strs[5], SecretKeyID: strs[6], Enabled: en == 1, PairedAtNs: ns,
	}
	if err := validateRow(p); err != nil {
		return Peer{}, fmt.Errorf("%w: %w", ErrCorruptPeer, err)
	}
	return p, nil
}

// validateRow 是读取时的整行校验：与写入同口径，并要求证书与指纹一致、私钥条目 id 恰为 [KeyID]
// （条目 id 来自数据库内容，不得被篡改成指向其他密钥）。
func validateRow(p Peer) error {
	if err := validateGatewayID(p.GatewayID); err != nil {
		return err
	}
	if err := validateName(p.Name); err != nil {
		return err
	}
	if err := validateAddr(p.Addr); err != nil {
		return err
	}
	// 固定顺序（不遍历 map），同一行有多处不合法时报错内容确定。
	for _, f := range [...]struct{ name, fp string }{{"server_fingerprint", p.ServerFingerprint}, {"client_fingerprint", p.ClientFingerprint}} {
		canon, err := gwcrypto.ParseFingerprint(f.fp)
		if err != nil || canon != f.fp {
			return fmt.Errorf("%s 不是规范的 SHA-256 指纹", f.name)
		}
	}
	leaf, err := gwcrypto.ParseCertificatePEM([]byte(p.ClientCertPEM))
	if err != nil {
		return fmt.Errorf("client_cert_pem: %w", err)
	}
	if gwcrypto.CertFingerprintSHA256(leaf) != p.ClientFingerprint {
		return errors.New("client_fingerprint 与 client_cert_pem 不一致")
	}
	if p.SecretKeyID != KeyID(p.GatewayID) {
		return fmt.Errorf("secret_key_id 必须是 %s<gateway_id>", KeyIDPrefix)
	}
	if p.PairedAtNs <= 0 {
		return fmt.Errorf("paired_at_ns = %d，必须为正", p.PairedAtNs)
	}
	return nil
}

func validateGatewayID(id string) error {
	if len(id) != GatewayIDLen {
		return fmt.Errorf("%w: gateway_id 必须是 %d 位小写十六进制", ErrInvalid, GatewayIDLen)
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("%w: gateway_id 必须是 %d 位小写十六进制", ErrInvalid, GatewayIDLen)
		}
	}
	return nil
}

func validateName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: name 不能为空", ErrInvalid)
	}
	return validateText("name", name, MaxNameBytes)
}

// validateAddr 要求 host:port：host 非空，port 是 1–65535 的纯十进制数字（不接受 "+80"、前导空白、前导零等 Atoi 会放过的写法）。
// 本包不判断地址是否回环或私网，那由 [Manager.Pair] 给出风险提示。
func validateAddr(addr string) error {
	if err := validateText("addr", addr, MaxAddrBytes); err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" || len(port) > 5 {
		return fmt.Errorf("%w: addr 必须是 host:port", ErrInvalid)
	}
	if port[0] == '0' { // 前导零（含 "0"）：规范写法不带，避免与按 host:port 精确匹配的出站白名单口径分歧
		return fmt.Errorf("%w: addr 的端口必须是 1-65535 的十进制数字且不带前导零", ErrInvalid)
	}
	n := 0
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return fmt.Errorf("%w: addr 的端口必须是 1-65535 的十进制数字", ErrInvalid)
		}
		n = n*10 + int(port[i]-'0')
	}
	if n < 1 || n > 65535 {
		return fmt.Errorf("%w: addr 的端口必须是 1-65535 的十进制数字", ErrInvalid)
	}
	for _, r := range host {
		if unicode.IsSpace(r) {
			return fmt.Errorf("%w: addr 的主机部分含空白", ErrInvalid)
		}
	}
	return nil
}

func validateText(field, s string, max int) error {
	if len(s) > max {
		return fmt.Errorf("%w: %s %d 字节，超过上限 %d", ErrInvalid, field, len(s), max)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s 不是合法 UTF-8", ErrInvalid, field)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s 含控制字符", ErrInvalid, field)
		}
	}
	return nil
}
