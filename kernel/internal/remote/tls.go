package remote

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// DefaultReloadInterval 是证书轮询的默认间隔。
	DefaultReloadInterval = 30 * time.Second
	// maxCertFileBytes 是证书与私钥文件的大小上限；超过即拒绝读取，避免把一个巨大的文件整个读进内存。
	maxCertFileBytes = 1 << 20
	// clockSkew 是证书 NotBefore 允许的时钟偏差：签发时往前回拨，校验时容忍同样的幅度。
	clockSkew = 5 * time.Minute
)

// ErrNoCA 表示当前 TLS 模式没有内核自签 CA（只有 [TLSAutoCA] 有）。
var ErrNoCA = errors.New("remote: 当前 TLS 模式没有内核自签 CA")

// TLSOptions 是 [NewTLS] 的参数。
//
// 这里刻意没有任何布尔字段或名字含“明文 / 不安全 / 跳过 / 禁用”的字段：监听非回环地址时唯一的办法就是配置 TLS，
// 不存在绕开它的选项（guard_tls_test.go 机械检查这一点）。
type TLSOptions struct {
	// ListenAddr 是监听地址 host:port，只用来校验“非回环必须 TLS”以及把监听主机并入自签证书的 SAN。
	ListenAddr string
	// Mode 必须是 [TLSAutoCA] 或 [TLSFiles]；空值（没有 TLS 配置）不被接受。
	Mode TLSMode
	// CertPath、KeyPath 是 [TLSFiles] 模式下用户自有证书与私钥的绝对路径；[TLSAutoCA] 模式下必须为空。
	CertPath, KeyPath string
	// DataDir 是 [TLSAutoCA] 模式的数据目录（必须已存在）；CA 与服务端证书放在其下的私有子目录 [AutoCADirName]。
	DataDir string
	// Hosts 是并入自签服务端证书 SAN 的额外主机（IP 或 DNS 名，可带端口），通常取配置的 allowed_hosts。
	// 只对 [TLSAutoCA] 有意义。localhost、127.0.0.1、::1 与监听主机总是包含在内。
	Hosts []string
	// ReloadInterval 是轮询间隔；不大于 0 时取 [DefaultReloadInterval]。
	ReloadInterval time.Duration
	// Clock 取当前时间（轮询间隔判定、证书有效期校验与签发）；nil 时取 [SystemClock]。
	Clock Clock
	// Logger 记录热加载结果与失败；nil 时取 slog.Default()。日志只含证书路径与错误，不含私钥内容。
	Logger *slog.Logger
}

// TLS 持有当前生效的服务端证书，并经 [TLS.TLSConfig] 的 GetCertificate 交给 crypto/tls。并发安全。
//
// # 轮询模型
//
// 本包不启动任何 goroutine 或定时器（时间只经 [Clock] 注入）：每次 TLS 握手取证书时，若距上次检查已达
// ReloadInterval 就检查一次，所以证书文件替换后，下一次握手（最迟一个轮询间隔之后）就会用上新证书；
// 空闲时不读盘。也可以调用 [TLS.Reload] 立即检查一次（例如控制器收到变更通知时）。
//
//   - [TLSFiles]：每次检查读取证书与私钥文件，对全部内容取 SHA-256；内容与当前生效的证书相同就什么都不做，
//     不同则解析并校验（证书与私钥匹配、已生效且未过期），通过才替换。任何失败（文件缺失、读到半截内容、
//     证书与私钥不匹配、已过期）都保留旧证书并记一条错误日志；同样的错误不会每个间隔重复记录。
//   - [TLSAutoCA]：每次检查重新核对 CA 与服务端证书，服务端证书临近到期（30 天内）会用同一个 CA 重新签发。
type TLS struct {
	mode     TLSMode
	clock    Clock
	log      *slog.Logger
	interval time.Duration

	certPath, keyPath string // TLSFiles
	dataDir           string // TLSAutoCA
	sans              []san  // TLSAutoCA

	mu         sync.Mutex
	cert       *tls.Certificate
	lastCheck  time.Time
	loadedFP   string // TLSFiles：当前生效证书对应内容的哈希
	lastLogged string // 最近一次已记录的失败信息，用于去重
	caPEM      []byte // TLSAutoCA：CA 公钥证书 PEM
}

// NewTLS 校验 o 并完成首次加载。首次加载失败（没有旧证书可保留）直接返回错误，不会带着“没有证书”的状态启动。
//
// 参数不合规返回满足 errors.Is(err, [ErrInvalid]) 的错误；监听地址非回环却没有 TLS 模式时同时满足
// errors.Is(err, [ErrTLSRequired])。
func NewTLS(o TLSOptions) (*TLS, error) {
	if err := CheckListen(o.ListenAddr, o.Mode); err != nil {
		return nil, err
	}
	if o.Mode == "" {
		return nil, fmt.Errorf("%w: %w：NewTLS 必须配置 tls_mode", ErrInvalid, ErrTLSRequired)
	}
	t := &TLS{
		mode: o.Mode, clock: o.Clock, log: o.Logger, interval: o.ReloadInterval,
		certPath: o.CertPath, keyPath: o.KeyPath, dataDir: o.DataDir,
	}
	if t.clock == nil {
		t.clock = SystemClock
	}
	if t.log == nil {
		t.log = slog.Default()
	}
	if t.interval <= 0 {
		t.interval = DefaultReloadInterval
	}
	switch o.Mode {
	case TLSFiles:
		for _, f := range []struct{ name, path string }{{"证书", o.CertPath}, {"私钥", o.KeyPath}} {
			if f.path == "" || !filepath.IsAbs(f.path) {
				return nil, fmt.Errorf("%w: tls_mode = files 时%s路径必须是绝对路径", ErrInvalid, f.name)
			}
		}
	case TLSAutoCA:
		if o.CertPath != "" || o.KeyPath != "" {
			return nil, fmt.Errorf("%w: tls_mode = auto_ca 时证书与私钥路径必须为空", ErrInvalid)
		}
		if o.DataDir == "" {
			return nil, fmt.Errorf("%w: tls_mode = auto_ca 时必须给出数据目录", ErrInvalid)
		}
		sans, err := buildSANs(o.ListenAddr, o.Hosts)
		if err != nil {
			return nil, err
		}
		t.sans = sans
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// 首次加载失败由返回值报告，不再重复写日志（也不污染调用方的日志）。
	logger := t.log
	t.log = slog.New(slog.DiscardHandler)
	err := t.checkLocked(true)
	t.log = logger
	if err != nil {
		return nil, fmt.Errorf("remote: 加载 TLS 证书: %w", err)
	}
	t.lastLogged = ""
	t.logInstalled(t.cert)
	return t, nil
}

// TLSConfig 返回可交给 http.Server 或 tls.NewListener 的配置：证书经 GetCertificate 取得，所以热加载对已有的
// 监听器直接生效。最低 TLS 1.2，不含任何跳过校验的字段。
func (t *TLS) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		NextProtos:     []string{"h2", "http/1.1"},
		GetCertificate: t.getCertificate,
	}
}

func (t *TLS) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.checkLocked(false) // 失败已记日志并保留旧证书
	return t.cert, nil
}

// Reload 立即检查一次证书（不受轮询间隔限制）。失败时返回错误并保留旧证书（同样的错误已按去重规则记入日志）。
func (t *TLS) Reload() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.checkLocked(true)
}

// CACertPEM 返回自签 CA 的公钥证书 PEM，供用户导入到浏览器 / 系统信任库。只有 [TLSAutoCA] 有 CA，
// 其他模式返回 [ErrNoCA]。返回的是副本。
func (t *TLS) CACertPEM() ([]byte, error) {
	if t.mode != TLSAutoCA {
		return nil, ErrNoCA
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return bytes.Clone(t.caPEM), nil
}

// checkLocked 在到期（或 force）时检查并替换证书；调用方持有 t.mu。
func (t *TLS) checkLocked(force bool) error {
	now := t.clock.Now()
	if !force && !t.lastCheck.IsZero() {
		if d := now.Sub(t.lastCheck); d >= 0 && d < t.interval {
			return nil
		}
	}
	t.lastCheck = now
	var err error
	switch t.mode {
	case TLSFiles:
		err = t.loadFilesLocked(now)
	case TLSAutoCA:
		err = t.loadAutoCALocked(now)
	default:
		err = fmt.Errorf("%w: 未知 tls_mode %q", ErrInvalid, string(t.mode))
	}
	if err != nil {
		if msg := err.Error(); msg != t.lastLogged {
			t.lastLogged = msg
			t.log.Error("远程 TLS 证书加载失败，继续使用旧证书（若有）",
				"tls_mode", string(t.mode), "cert_path", t.certPath, "key_path", t.keyPath, "err", err)
		}
		return err
	}
	t.lastLogged = ""
	return nil
}

// install 把新证书设为生效证书；证书变化时记一条信息日志。
func (t *TLS) install(c *tls.Certificate) {
	changed := t.cert == nil || !bytes.Equal(t.cert.Certificate[0], c.Certificate[0])
	t.cert = c
	if changed {
		t.logInstalled(c)
	}
}

func (t *TLS) logInstalled(c *tls.Certificate) {
	if c.Leaf == nil {
		return
	}
	t.log.Info("远程 TLS 证书已生效", "tls_mode", string(t.mode),
		"serial", c.Leaf.SerialNumber.Text(16), "not_after", c.Leaf.NotAfter.UTC().Format(time.RFC3339))
}

func (t *TLS) loadFilesLocked(now time.Time) error {
	certPEM, err := readBounded(t.certPath)
	if err != nil {
		return fmt.Errorf("读取证书文件: %w", err)
	}
	keyPEM, err := readBounded(t.keyPath)
	if err != nil {
		return fmt.Errorf("读取私钥文件: %w", err)
	}
	fp := fingerprint(certPEM, keyPEM)
	if t.cert != nil && fp == t.loadedFP {
		return nil // 内容没有变化
	}
	c, err := parsePair(certPEM, keyPEM, now)
	if err != nil {
		return err
	}
	t.loadedFP = fp
	t.install(c)
	return nil
}

// fingerprint 对证书与私钥的全部内容取 SHA-256；各段带长度前缀，避免边界移动产生相同的输入。
func fingerprint(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:", len(p))
		_, _ = h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// parsePair 解析并校验一对证书与私钥：二者匹配，叶子证书在 now 时已生效（容忍 [clockSkew]）且未过期。
func parsePair(certPEM, keyPEM []byte, now time.Time) (*tls.Certificate, error) {
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("证书与私钥无法加载或不匹配: %w", err)
	}
	if c.Leaf == nil {
		if c.Leaf, err = x509.ParseCertificate(c.Certificate[0]); err != nil {
			return nil, fmt.Errorf("解析证书: %w", err)
		}
	}
	if now.Add(clockSkew).Before(c.Leaf.NotBefore) {
		return nil, fmt.Errorf("证书尚未生效（NotBefore %s）", c.Leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	if !now.Before(c.Leaf.NotAfter) {
		return nil, fmt.Errorf("证书已过期（NotAfter %s）", c.Leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	return &c, nil
}

// readBounded 读取不超过 [maxCertFileBytes] 的普通文件。
func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readBoundedFile(f, path)
}

func readBoundedFile(f *os.File, path string) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 不是普通文件", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCertFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCertFileBytes {
		return nil, fmt.Errorf("%s 超过 %d 字节上限", path, maxCertFileBytes)
	}
	return data, nil
}
