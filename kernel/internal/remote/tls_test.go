package remote

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// logBuf 是并发安全的日志缓冲，用来断言热加载的日志。
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuf) count(sub string) int { return strings.Count(l.String(), sub) }

func newTestLogger() (*slog.Logger, *logBuf) {
	lb := &logBuf{}
	return slog.New(slog.NewTextHandler(lb, &slog.HandlerOptions{Level: slog.LevelInfo})), lb
}

func newTestClock() *fakeClock { return &fakeClock{t: time.Unix(0, startNs).UTC()} }

// selfSigned 生成一张自签的叶子证书（SAN 含 127.0.0.1 与 localhost），返回证书、私钥 PEM。
func selfSigned(t *testing.T, serial int64, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "test"},
		NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func validPair(t *testing.T, clk *fakeClock, serial int64) (certPEM, keyPEM []byte) {
	t.Helper()
	now := clk.Now()
	return selfSigned(t, serial, now.Add(-time.Hour), now.Add(30*24*time.Hour))
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

type filesEnv struct {
	clk             *fakeClock
	cert, key       string
	log             *logBuf
	tls             *TLS
	certPEM, keyPEM []byte
}

// newFilesEnv 在临时目录里放一对序列号为 1 的证书与私钥并构造 TLS（files 模式，回环监听）。
func newFilesEnv(t *testing.T) *filesEnv {
	t.Helper()
	e := &filesEnv{clk: newTestClock()}
	dir := t.TempDir()
	e.cert, e.key = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	e.certPEM, e.keyPEM = validPair(t, e.clk, 1)
	writeFile(t, e.cert, e.certPEM)
	writeFile(t, e.key, e.keyPEM)
	lg, lb := newTestLogger()
	e.log = lb
	tt, err := NewTLS(TLSOptions{
		ListenAddr: "0.0.0.0:8443", Mode: TLSFiles, CertPath: e.cert, KeyPath: e.key,
		ReloadInterval: time.Minute, Clock: e.clk, Logger: lg,
	})
	if err != nil {
		t.Fatalf("NewTLS: %v", err)
	}
	e.tls = tt
	return e
}

func (e *filesEnv) replace(t *testing.T, serial int64) []byte {
	t.Helper()
	c, k := validPair(t, e.clk, serial)
	writeFile(t, e.cert, c)
	writeFile(t, e.key, k)
	return c
}

func serialOf(t *testing.T, tt *TLS) int64 {
	t.Helper()
	c, err := tt.TLSConfig().GetCertificate(nil)
	if err != nil || c == nil || c.Leaf == nil {
		t.Fatalf("GetCertificate: %v %v", c, err)
	}
	return c.Leaf.SerialNumber.Int64()
}

// handshakeSerial 在 127.0.0.1:0 上用 cfg 起一个 TLS 监听，做一次真实握手并返回客户端看到的服务端证书序列号。
// pool 为客户端信任的根；客户端按注入时钟判定证书有效期。监听与接受 goroutine 在返回前全部退出。
func handshakeSerial(t *testing.T, cfg *tls.Config, pool *x509.CertPool, now time.Time, serverName string) (int64, error) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c.(*tls.Conn).Handshake()
		_ = c.Close()
	}()
	defer func() {
		_ = ln.Close()
		wg.Wait()
	}()
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	cc := tls.Client(conn, &tls.Config{RootCAs: pool, ServerName: serverName, Time: func() time.Time { return now }, MinVersion: tls.VersionTLS12})
	if err := cc.Handshake(); err != nil {
		return 0, err
	}
	return cc.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), nil
}

func poolOf(t *testing.T, certPEMs ...[]byte) *x509.CertPool {
	t.Helper()
	p := x509.NewCertPool()
	for _, c := range certPEMs {
		if !p.AppendCertsFromPEM(c) {
			t.Fatal("无法加入证书池")
		}
	}
	return p
}

// 证书文件被替换后，到达轮询间隔的下一次握手就用上新证书；间隔内不重新读盘；真实 TLS 握手同样生效。
func TestFilesHotReload(t *testing.T) {
	e := newFilesEnv(t)
	if got := serialOf(t, e.tls); got != 1 {
		t.Fatalf("初始序列号 %d，期望 1", got)
	}
	cert2 := e.replace(t, 2)
	e.clk.Advance(30 * time.Second) // 未到间隔
	if got := serialOf(t, e.tls); got != 1 {
		t.Fatalf("间隔内不应重新加载，序列号 %d", got)
	}
	e.clk.Advance(30 * time.Second) // 恰好到间隔
	if got := serialOf(t, e.tls); got != 2 {
		t.Fatalf("到间隔后应加载新证书，序列号 %d", got)
	}
	pool := poolOf(t, e.certPEM, cert2)
	got, err := handshakeSerial(t, e.tls.TLSConfig(), pool, e.clk.Now(), "127.0.0.1")
	if err != nil || got != 2 {
		t.Fatalf("握手序列号 %d，错误 %v；期望 2", got, err)
	}
	// 再换一次：已建立监听器的配置同样生效（GetCertificate 在每次握手时取证书）。
	cfg := e.tls.TLSConfig()
	cert3 := e.replace(t, 3)
	e.clk.Advance(time.Minute)
	got, err = handshakeSerial(t, cfg, poolOf(t, cert3), e.clk.Now(), "127.0.0.1")
	if err != nil || got != 3 {
		t.Fatalf("第二次热替换后握手序列号 %d，错误 %v；期望 3", got, err)
	}
	if n := e.log.count("远程 TLS 证书已生效"); n != 3 { // 初始、2、3
		t.Fatalf("应记录 3 条生效日志，实际 %d：\n%s", n, e.log.String())
	}
}

// 内容不变（哪怕重写、mtime 变化）不重新安装证书，也不产生日志；Reload 不受间隔限制。
func TestFilesReloadForceAndUnchanged(t *testing.T) {
	e := newFilesEnv(t)
	base := e.log.count("远程 TLS 证书已生效")
	if base != 1 {
		t.Fatalf("初始应记录 1 条生效日志，实际 %d：%s", base, e.log.String())
	}
	writeFile(t, e.cert, e.certPEM) // 内容相同，只是 mtime 变了
	e.clk.Advance(time.Hour)
	_ = serialOf(t, e.tls)
	if n := e.log.count("远程 TLS 证书已生效"); n != base {
		t.Fatalf("内容未变不应再记生效日志：%d", n)
	}
	e.replace(t, 5)
	if err := e.tls.Reload(); err != nil { // 同一时刻，没有推进时钟
		t.Fatalf("Reload: %v", err)
	}
	if got := serialOf(t, e.tls); got != 5 {
		t.Fatalf("Reload 后序列号 %d，期望 5", got)
	}
}

// 替换成损坏的文件时保留旧证书、记错误日志（同样的错误不重复记）；修复后恢复热加载；日志不含私钥内容。
func TestFilesCorruptKeepsOldCert(t *testing.T) {
	e := newFilesEnv(t)
	pool := poolOf(t, e.certPEM)

	bad := []struct {
		name  string
		apply func()
	}{
		{"证书内容是垃圾", func() { writeFile(t, e.cert, []byte("garbage, not pem")) }},
		{"证书被截断", func() { writeFile(t, e.cert, e.certPEM[:len(e.certPEM)/2]) }},
		{"私钥被清空", func() { writeFile(t, e.key, nil) }},
		{"证书与私钥不匹配", func() {
			c, _ := validPair(t, e.clk, 9)
			writeFile(t, e.cert, c) // 新证书配旧私钥
			writeFile(t, e.key, e.keyPEM)
		}},
		{"证书文件缺失", func() {
			if err := os.Remove(e.cert); err != nil {
				t.Fatal(err)
			}
		}},
		{"新证书已过期", func() {
			now := e.clk.Now()
			c, k := selfSigned(t, 10, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
			writeFile(t, e.cert, c)
			writeFile(t, e.key, k)
		}},
		{"新证书尚未生效", func() {
			now := e.clk.Now()
			c, k := selfSigned(t, 11, now.Add(48*time.Hour), now.Add(72*time.Hour))
			writeFile(t, e.cert, c)
			writeFile(t, e.key, k)
		}},
	}
	for _, b := range bad {
		b.apply()
		e.clk.Advance(time.Minute)
		if got := serialOf(t, e.tls); got != 1 {
			t.Fatalf("%s：序列号 %d，应保留旧证书（1）", b.name, got)
		}
		got, err := handshakeSerial(t, e.tls.TLSConfig(), pool, e.clk.Now(), "127.0.0.1")
		if err != nil || got != 1 {
			t.Fatalf("%s：握手序列号 %d，错误 %v；旧证书应继续服务", b.name, got, err)
		}
		if err := e.tls.Reload(); err == nil {
			t.Fatalf("%s：Reload 应返回错误", b.name)
		}
		// 写回初始的原始字节：内容与当前生效的证书一致，Reload 成功并重置错误日志的去重状态。
		writeFile(t, e.cert, e.certPEM)
		writeFile(t, e.key, e.keyPEM)
		if err := e.tls.Reload(); err != nil {
			t.Fatalf("%s：恢复原文件后 Reload: %v", b.name, err)
		}
	}
	if n := e.log.count("远程 TLS 证书加载失败"); n != len(bad) {
		t.Fatalf("应为每种损坏记 1 条错误日志，共 %d 条，实际 %d：\n%s", len(bad), n, e.log.String())
	}
	if strings.Contains(e.log.String(), "PRIVATE KEY") || strings.Contains(e.log.String(), pemBody(e.keyPEM)) {
		t.Fatalf("日志不得包含私钥内容：\n%s", e.log.String())
	}
	if !strings.Contains(e.log.String(), e.cert) {
		t.Fatalf("错误日志应包含证书路径：\n%s", e.log.String())
	}
	// 损坏之后文件修好：新证书热加载成功。
	e.replace(t, 7)
	e.clk.Advance(time.Minute)
	if got := serialOf(t, e.tls); got != 7 {
		t.Fatalf("修复后序列号 %d，期望 7", got)
	}
}

// pemBody 返回 PEM 第一行 base64 正文，用来断言日志里没有私钥内容。
func pemBody(p []byte) string { return strings.Split(string(p), "\n")[1] }

// 同一份损坏内容持续存在时，每个间隔都重新尝试，但同样的错误只记一次。
func TestFilesRepeatedFailureLoggedOnce(t *testing.T) {
	e := newFilesEnv(t)
	writeFile(t, e.cert, []byte("garbage"))
	for range 5 {
		e.clk.Advance(time.Minute)
		if got := serialOf(t, e.tls); got != 1 {
			t.Fatalf("序列号 %d", got)
		}
	}
	if n := e.log.count("远程 TLS 证书加载失败"); n != 1 {
		t.Fatalf("同样的错误应只记 1 条，实际 %d", n)
	}
}

// 首次加载失败（没有旧证书可保留）必须让 NewTLS 返回错误。
func TestFilesInitialLoadFailure(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "a.crt"), filepath.Join(dir, "a.key")
	opts := TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: TLSFiles, CertPath: cert, KeyPath: key, Clock: newTestClock()}
	if _, err := NewTLS(opts); err == nil {
		t.Fatal("证书文件缺失时 NewTLS 应失败")
	}
	writeFile(t, cert, []byte("garbage"))
	writeFile(t, key, []byte("garbage"))
	if _, err := NewTLS(opts); err == nil {
		t.Fatal("证书内容损坏时 NewTLS 应失败")
	}
}

// NewTLS 的参数校验：非回环无 TLS 模式被拒、空模式一律被拒、路径不合规被拒。
func TestNewTLSRejects(t *testing.T) {
	dir := t.TempDir()
	clk := newTestClock()
	cases := []struct {
		name    string
		o       TLSOptions
		tlsReq  bool
		invalid bool
	}{
		{"非回环明文", TLSOptions{ListenAddr: "0.0.0.0:8443", Clock: clk}, true, true},
		{"局域网明文", TLSOptions{ListenAddr: "192.168.1.5:8443", Clock: clk}, true, true},
		{"回环也必须给 TLS 模式", TLSOptions{ListenAddr: "127.0.0.1:8443", Clock: clk}, true, true},
		{"未知模式", TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: "plain", Clock: clk}, false, true},
		{"files 缺证书路径", TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: TLSFiles, KeyPath: filepath.Join(dir, "k"), Clock: clk}, false, true},
		{"files 用相对路径", TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: TLSFiles, CertPath: "c", KeyPath: "k", Clock: clk}, false, true},
		{"auto_ca 带路径", TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: TLSAutoCA, DataDir: dir, CertPath: filepath.Join(dir, "c"), Clock: clk}, false, true},
		{"auto_ca 缺数据目录", TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: TLSAutoCA, Clock: clk}, false, true},
		{"监听地址不合规", TLSOptions{ListenAddr: "nonsense", Mode: TLSAutoCA, DataDir: dir, Clock: clk}, false, true},
		{"auto_ca 的主机不合规", TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: TLSAutoCA, DataDir: dir, Hosts: []string{"*.example.com"}, Clock: clk}, false, true},
	}
	for _, c := range cases {
		_, err := NewTLS(c.o)
		if err == nil {
			t.Errorf("%s：应被拒绝", c.name)
			continue
		}
		if errors.Is(err, ErrTLSRequired) != c.tlsReq || errors.Is(err, ErrInvalid) != c.invalid {
			t.Errorf("%s：错误分类不符（ErrTLSRequired=%v ErrInvalid=%v）：%v",
				c.name, errors.Is(err, ErrTLSRequired), errors.Is(err, ErrInvalid), err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, AutoCADirName)); err == nil {
		t.Error("参数被拒绝时不应在数据目录里创建任何东西")
	}
}

// 并发握手取证书与证书文件被反复替换同时进行：任何时刻拿到的都是完整可用的证书（序列号属于已写入的集合），
// 并发安全由 CI 的 -race 任务检查。写盘被读到半截时只会解析失败并保留旧证书。
func TestFilesConcurrentGetCertificate(t *testing.T) {
	e := newFilesEnv(t)
	cfg := e.tls.TLSConfig()
	pairs := make([][2][]byte, 4)
	for i := range pairs {
		c, k := validPair(t, e.clk, int64(100+i))
		pairs[i] = [2][]byte{c, k}
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 8)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				c, err := cfg.GetCertificate(nil)
				if err != nil || c == nil || c.Leaf == nil {
					errs <- errors.New("GetCertificate 返回了不可用的证书")
					return
				}
				if s := c.Leaf.SerialNumber.Int64(); s != 1 && (s < 100 || s > 103) {
					errs <- errors.New("得到了不属于任何已写入证书的序列号")
					return
				}
			}
		}()
	}
	for i := range 40 {
		p := pairs[i%len(pairs)]
		writeFile(t, e.key, p[1])
		writeFile(t, e.cert, p[0])
		e.clk.Advance(time.Minute)
		_ = e.tls.Reload()
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
}
