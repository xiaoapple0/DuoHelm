package gwcrypto

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// fakeClock 是固定时间的假时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock(t time.Time) *fakeClock { return &fakeClock{t: t} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

var epoch = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// newIdentity 以 clock 为准生成身份并转成 tls.Certificate。
func newIdentity(t *testing.T, cn string, validFor time.Duration, clock Clock) (Identity, tls.Certificate) {
	t.Helper()
	id, err := GenerateIdentity(cn, validFor, clock)
	if err != nil {
		t.Fatalf("GenerateIdentity: %v", err)
	}
	cert, err := id.TLSCertificate()
	if err != nil {
		t.Fatalf("TLSCertificate: %v", err)
	}
	return id, cert
}

// certSpec 描述手工构造的（可能不合规的）自签证书。
type certSpec struct {
	notBefore, notAfter time.Time
	ekus                []x509.ExtKeyUsage
	curve               elliptic.Curve // 默认 P-256
}

// mkCert 构造自签叶证书，用来覆盖 GenerateIdentity 不会产出的坏证书。
func mkCert(t *testing.T, s certSpec) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	curve := s.curve
	if curve == nil {
		curve = elliptic.P256()
	}
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "hand-made"},
		NotBefore:             s.notBefore,
		NotAfter:              s.notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           s.ekus,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: crypto.Signer(key), Leaf: parsed}, parsed
}

// connResult 是一次回环握手加一次往返的结果。握手后的往返用来暴露 TLS 1.3 里“客户端握手已完成、
// 服务端随后才拒绝”的情形，所以判定连接成功必须同时看两端。
type connResult struct {
	clientErr, serverErr error
	serverState          tls.ConnectionState
	clientVersion        uint16
}

func (r connResult) ok() bool { return r.clientErr == nil && r.serverErr == nil }

// connect 在 127.0.0.1:0 上用给定配置做一次完整的 TLS 握手与单字节往返。
func connect(t *testing.T, clientCfg, serverCfg *tls.Config) connResult {
	t.Helper()
	sb := testsandbox.New(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	var res connResult
	serverDone := make(chan struct{})
	sb.Go("tls-server", func(ctx context.Context) {
		defer close(serverDone)
		raw, err := ln.Accept()
		if err != nil {
			res.serverErr = err
			return
		}
		defer func() { _ = raw.Close() }()
		_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
		conn := tls.Server(raw, serverCfg)
		if err := conn.Handshake(); err != nil {
			res.serverErr = err
			return
		}
		res.serverState = conn.ConnectionState()
		buf := make([]byte, 1)
		if _, err := conn.Read(buf); err != nil {
			res.serverErr = err
			return
		}
		_, res.serverErr = conn.Write(buf)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := netguard.DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	conn := tls.Client(raw, clientCfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		res.clientErr = err
	} else {
		res.clientVersion = conn.ConnectionState().Version
		if _, err := conn.Write([]byte{'x'}); err != nil {
			res.clientErr = err
		} else if _, err := conn.Read(make([]byte, 1)); err != nil {
			res.clientErr = err
		}
	}
	_ = raw.Close() // 让服务端协程在握手失败时也能退出
	<-serverDone
	return res
}
