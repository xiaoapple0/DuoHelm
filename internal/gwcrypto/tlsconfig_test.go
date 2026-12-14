package gwcrypto

import (
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"strings"
	"testing"
	"time"
)

// mutualPair 返回一对互相固定的服务端与客户端身份，时钟都在 epoch。
type peers struct {
	srvID, cliID     Identity
	srvCert, cliCert tls.Certificate
}

func newPeers(t *testing.T) peers {
	t.Helper()
	clock := newClock(epoch)
	var p peers
	p.srvID, p.srvCert = newIdentity(t, "gateway", 0, clock)
	p.cliID, p.cliCert = newIdentity(t, "kernel", 0, clock)
	return p
}

func allow(fps ...string) func() []string { return func() []string { return fps } }

func clientCfg(t *testing.T, cert tls.Certificate, serverFP string, opts ...Option) *tls.Config {
	t.Helper()
	cfg, err := NewPinnedClientTLSConfig(cert, serverFP, append([]Option{WithClock(newClock(epoch))}, opts...)...)
	if err != nil {
		t.Fatalf("NewPinnedClientTLSConfig: %v", err)
	}
	return cfg
}

func serverCfg(t *testing.T, cert tls.Certificate, allowed func() []string, opts ...Option) *tls.Config {
	t.Helper()
	cfg, err := NewPinnedServerTLSConfig(cert, allowed, append([]Option{WithClock(newClock(epoch))}, opts...)...)
	if err != nil {
		t.Fatalf("NewPinnedServerTLSConfig: %v", err)
	}
	return cfg
}

func flipHex(s string, i int) string {
	b := []byte(s)
	if b[i] == '0' {
		b[i] = '1'
	} else {
		b[i] = '0'
	}
	return string(b)
}

func TestPinnedMutualHandshakeSucceeds(t *testing.T) {
	p := newPeers(t)
	res := connect(t,
		clientCfg(t, p.cliCert, p.srvID.Fingerprint),
		serverCfg(t, p.srvCert, allow(p.cliID.Fingerprint)))
	if !res.ok() {
		t.Fatalf("双方指纹匹配应握手成功: client=%v server=%v", res.clientErr, res.serverErr)
	}
	if res.clientVersion != tls.VersionTLS13 || res.serverState.Version != tls.VersionTLS13 {
		t.Errorf("必须协商 TLS 1.3: client=%#x server=%#x", res.clientVersion, res.serverState.Version)
	}
	auth := ClientAuthFromState(res.serverState, allow(p.cliID.Fingerprint))
	if !auth.Presented || !auth.Paired || auth.Fingerprint != p.cliID.Fingerprint || auth.Certificate == nil {
		t.Errorf("PeerAuth = %+v", auth)
	}
}

func TestConfigsEnforceTLS13AndBypassSystemRoots(t *testing.T) {
	p := newPeers(t)
	c := clientCfg(t, p.cliCert, p.srvID.Fingerprint)
	s := serverCfg(t, p.srvCert, allow(p.cliID.Fingerprint))
	for name, cfg := range map[string]*tls.Config{"client": c, "server": s} {
		if cfg.MinVersion != tls.VersionTLS13 {
			t.Errorf("%s: MinVersion = %#x", name, cfg.MinVersion)
		}
		if cfg.VerifyPeerCertificate == nil || cfg.VerifyConnection == nil {
			t.Errorf("%s: 必须设置指纹校验回调", name)
		}
		if cfg.RootCAs != nil || cfg.ClientCAs != nil {
			t.Errorf("%s: 不得配置根证书池", name)
		}
	}
	if !c.InsecureSkipVerify {
		t.Error("客户端必须关闭系统链校验并改用指纹固定")
	}
	if s.ClientAuth != tls.RequireAnyClientCert || !s.SessionTicketsDisabled {
		t.Errorf("默认服务端模式应要求客户端证书且禁用会话票据: %v", s.ClientAuth)
	}
}

// 篡改期望服务端指纹的 1 个字符：客户端必须拒绝连接。
func TestClientRejectsTamperedServerFingerprint(t *testing.T) {
	p := newPeers(t)
	for _, i := range []int{0, 17, 31, 63} {
		res := connect(t,
			clientCfg(t, p.cliCert, flipHex(p.srvID.Fingerprint, i)),
			serverCfg(t, p.srvCert, allow(p.cliID.Fingerprint)))
		if res.ok() {
			t.Fatalf("篡改第 %d 位指纹后仍握手成功", i)
		}
		if !errors.Is(res.clientErr, ErrFingerprintMismatch) {
			t.Errorf("第 %d 位：客户端错误应匹配 ErrFingerprintMismatch: %v", i, res.clientErr)
		}
	}
}

// 篡改服务端白名单里的 1 个字符：服务端必须拒绝该客户端。
func TestServerRejectsTamperedClientFingerprint(t *testing.T) {
	p := newPeers(t)
	res := connect(t,
		clientCfg(t, p.cliCert, p.srvID.Fingerprint),
		serverCfg(t, p.srvCert, allow(flipHex(p.cliID.Fingerprint, 5))))
	if res.ok() {
		t.Fatal("白名单指纹被改 1 位后仍握手成功")
	}
	if !errors.Is(res.serverErr, ErrFingerprintMismatch) {
		t.Errorf("服务端错误应匹配 ErrFingerprintMismatch: %v", res.serverErr)
	}
}

// 自签但未固定的服务端（另一个身份）被拒绝，即使它的证书本身完全合法。
func TestClientRejectsUnpinnedSelfSignedServer(t *testing.T) {
	p := newPeers(t)
	_, impostor := newIdentity(t, "impostor", 0, newClock(epoch))
	res := connect(t,
		clientCfg(t, p.cliCert, p.srvID.Fingerprint),
		serverCfg(t, impostor, allow(p.cliID.Fingerprint)))
	if res.ok() || !errors.Is(res.clientErr, ErrFingerprintMismatch) {
		t.Fatalf("未固定的服务端应被拒绝: ok=%v err=%v", res.ok(), res.clientErr)
	}
}

func TestClientRejectsExpiredAndNotYetValidServer(t *testing.T) {
	p := newPeers(t)
	// 用 5 年期的服务端、10 年期的客户端：时钟在 5 年后，客户端自己的证书仍有效，服务端证书已过期。
	short, shortCert := newIdentity(t, "short", 5*365*24*time.Hour, newClock(epoch))
	c2 := newClock(epoch.Add(5*365*24*time.Hour + time.Hour))
	cli2, err := NewPinnedClientTLSConfig(p.cliCert, short.Fingerprint, WithClock(c2))
	if err != nil {
		t.Fatal(err)
	}
	srv2 := serverCfg(t, shortCert, allow(p.cliID.Fingerprint))
	res := connect(t, cli2, srv2)
	if res.ok() || !errors.Is(res.clientErr, ErrCertExpired) {
		t.Fatalf("过期的服务端证书应被拒绝（指纹即使匹配）: ok=%v err=%v", res.ok(), res.clientErr)
	}

	// 服务端证书尚未生效：客户端时钟早于 NotBefore。
	future, futureCert := newIdentity(t, "future", time.Hour, newClock(epoch.Add(48*time.Hour)))
	cli3, err := NewPinnedClientTLSConfig(p.cliCert, future.Fingerprint, WithClock(newClock(epoch)))
	if err != nil {
		t.Fatal(err)
	}
	srv3, err := NewPinnedServerTLSConfig(futureCert, allow(p.cliID.Fingerprint), WithClock(newClock(epoch.Add(48*time.Hour))))
	if err != nil {
		t.Fatal(err)
	}
	res = connect(t, cli3, srv3)
	if res.ok() || !errors.Is(res.clientErr, ErrCertNotYetValid) {
		t.Fatalf("尚未生效的服务端证书应被拒绝: ok=%v err=%v", res.ok(), res.clientErr)
	}
}

func TestServerRejectsExpiredPinnedClient(t *testing.T) {
	p := newPeers(t)
	// 客户端证书只有 1 小时有效期，服务端时钟在 2 小时后；服务端自己的证书仍有效。
	cli, cliCert := newIdentity(t, "short-client", time.Hour, newClock(epoch))
	cliCfg := clientCfg(t, cliCert, p.srvID.Fingerprint)
	srv, err := NewPinnedServerTLSConfig(p.srvCert, allow(cli.Fingerprint), WithClock(newClock(epoch.Add(2*time.Hour))))
	if err != nil {
		t.Fatal(err)
	}
	res := connect(t, cliCfg, srv)
	if res.ok() || !errors.Is(res.serverErr, ErrCertExpired) {
		t.Fatalf("指纹命中但已过期的客户端证书必须被拒绝: ok=%v err=%v", res.ok(), res.serverErr)
	}
}

func TestPeerWithWrongExtKeyUsageOrKeyTypeRejected(t *testing.T) {
	p := newPeers(t)
	nb, na := epoch.Add(-time.Hour), epoch.Add(time.Hour)

	// 只有 ServerAuth 的证书不能当客户端证书（即使被固定）。
	serverOnlyCert, _ := mkCert(t, certSpec{notBefore: nb, notAfter: na, ekus: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	// 构造客户端配置本身就应因自己的证书用途不符而失败。
	if _, err := NewPinnedClientTLSConfig(serverOnlyCert, p.srvID.Fingerprint, WithClock(newClock(epoch))); !errors.Is(err, ErrCertUnsuitable) {
		t.Errorf("只有 ServerAuth 的证书不能做客户端证书: %v", err)
	}

	// 没有任何 ExtKeyUsage 的证书同样不可用。
	noEKUCert, _ := mkCert(t, certSpec{notBefore: nb, notAfter: na})
	if _, err := NewPinnedClientTLSConfig(noEKUCert, p.srvID.Fingerprint, WithClock(newClock(epoch))); !errors.Is(err, ErrCertUnsuitable) {
		t.Errorf("没有 ExtKeyUsage 的证书应被拒绝: %v", err)
	}

	// P-384 密钥不是 ECDSA P-256。
	p384Cert, _ := mkCert(t, certSpec{notBefore: nb, notAfter: na, curve: elliptic.P384(),
		ekus: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}})
	if _, err := NewPinnedServerTLSConfig(p384Cert, allow(), WithClock(newClock(epoch))); !errors.Is(err, ErrCertUnsuitable) {
		t.Errorf("P-384 证书应被拒绝: %v", err)
	}

	// 握手路径：被固定的服务端证书若只有 ClientAuth 用途，客户端拒绝。
	clientOnlyCert, clientOnly := mkCert(t, certSpec{notBefore: nb, notAfter: na, ekus: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	srv, err := NewPinnedServerTLSConfig(clientOnlyCert, allow(p.cliID.Fingerprint), WithClock(newClock(epoch)))
	if !errors.Is(err, ErrCertUnsuitable) {
		t.Fatalf("服务端构造也应拒绝只有 ClientAuth 的证书: %v (srv=%v)", err, srv != nil)
	}
	// 绕过构造检查，直接用 crypto/tls 让该证书充当服务端，验证客户端握手回调自身也会拒绝。
	raw := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{clientOnlyCert}}
	res := connect(t, clientCfg(t, p.cliCert, CertFingerprintSHA256(clientOnly)), raw)
	if res.ok() || !errors.Is(res.clientErr, ErrCertUnsuitable) {
		t.Errorf("服务端证书用途不含 ServerAuth 时客户端应拒绝: ok=%v err=%v", res.ok(), res.clientErr)
	}
}

func TestClientRefusesLowerTLSVersions(t *testing.T) {
	p := newPeers(t)
	srv := serverCfg(t, p.srvCert, allow(p.cliID.Fingerprint))
	cli := clientCfg(t, p.cliCert, p.srvID.Fingerprint)
	cli.MaxVersion = tls.VersionTLS12
	if res := connect(t, cli, srv); res.ok() {
		t.Fatal("客户端被限制为 TLS 1.2 时应握手失败（服务端必须强制 TLS 1.3）")
	}
}

func TestServerStrictModeRequiresPinnedClientCert(t *testing.T) {
	p := newPeers(t)
	_, stranger := newIdentity(t, "stranger", 0, newClock(epoch))

	cases := []struct {
		name    string
		cli     *tls.Config
		allowed func() []string
	}{
		{"未出示客户端证书", &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}, allow(p.cliID.Fingerprint)},
		{"出示了未固定的证书", clientCfg(t, stranger, p.srvID.Fingerprint), allow(p.cliID.Fingerprint)},
		{"白名单为空", clientCfg(t, p.cliCert, p.srvID.Fingerprint), allow()},
		{"白名单为 nil 切片", clientCfg(t, p.cliCert, p.srvID.Fingerprint), func() []string { return nil }},
		{"白名单只有非法条目", clientCfg(t, p.cliCert, p.srvID.Fingerprint), allow("", "xyz", strings.Repeat("g", 64))},
	}
	for _, c := range cases {
		res := connect(t, c.cli, serverCfg(t, p.srvCert, c.allowed))
		if res.ok() {
			t.Errorf("%s: 严格模式必须拒绝", c.name)
		}
	}
	// 对照：命中白名单则通过。
	if res := connect(t, clientCfg(t, p.cliCert, p.srvID.Fingerprint), serverCfg(t, p.srvCert, allow(p.cliID.Fingerprint))); !res.ok() {
		t.Fatalf("对照组应通过: %v %v", res.clientErr, res.serverErr)
	}
}

func TestServerAllowNoClientCertMode(t *testing.T) {
	p := newPeers(t)
	_, stranger := newIdentity(t, "stranger", 0, newClock(epoch))
	pairing := false
	srv := func(allowed func() []string) *tls.Config {
		return serverCfg(t, p.srvCert, allowed, AllowNoClientCert(), WithPairingSession(func() bool { return pairing }))
	}
	if cfg := srv(allow()); cfg.ClientAuth != tls.RequestClientCert {
		t.Fatalf("可选模式应使用 RequestClientCert: %v", cfg.ClientAuth)
	}

	t.Run("未出示证书：TLS 放行但不算已配对", func(t *testing.T) {
		cli := &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}
		res := connect(t, cli, srv(allow(p.cliID.Fingerprint)))
		if !res.ok() {
			t.Fatalf("可选模式应放行无证书连接: %v %v", res.clientErr, res.serverErr)
		}
		auth := ClientAuthFromState(res.serverState, allow(p.cliID.Fingerprint))
		if auth.Presented || auth.Paired || auth.Certificate != nil || auth.Fingerprint != "" {
			t.Errorf("无证书连接的 PeerAuth = %+v", auth)
		}
	})

	t.Run("命中白名单：已配对", func(t *testing.T) {
		res := connect(t, clientCfg(t, p.cliCert, p.srvID.Fingerprint), srv(allow(p.cliID.Fingerprint)))
		if !res.ok() {
			t.Fatalf("白名单内的客户端应通过: %v %v", res.clientErr, res.serverErr)
		}
		auth := ClientAuthFromState(res.serverState, allow(p.cliID.Fingerprint))
		if !auth.Presented || !auth.Paired || auth.Fingerprint != p.cliID.Fingerprint {
			t.Errorf("PeerAuth = %+v", auth)
		}
		// 解除配对后，同一条已建立连接在下一次调用起不再是“已配对”。
		if revoked := ClientAuthFromState(res.serverState, allow()); !revoked.Presented || revoked.Paired {
			t.Errorf("白名单撤销后 PeerAuth = %+v", revoked)
		}
		if nilAllowed := ClientAuthFromState(res.serverState, nil); nilAllowed.Paired {
			t.Error("allowed 为 nil 时必须 fail closed")
		}
	})

	t.Run("未固定证书且无配对会话：拒绝", func(t *testing.T) {
		pairing = false
		res := connect(t, clientCfg(t, stranger, p.srvID.Fingerprint), srv(allow(p.cliID.Fingerprint)))
		if res.ok() || !errors.Is(res.serverErr, ErrFingerprintMismatch) {
			t.Fatalf("没有有效配对会话时未固定证书必须被拒: ok=%v err=%v", res.ok(), res.serverErr)
		}
	})

	t.Run("未固定证书且处于配对会话：放行但不算已配对", func(t *testing.T) {
		pairing = true
		defer func() { pairing = false }()
		res := connect(t, clientCfg(t, stranger, p.srvID.Fingerprint), srv(allow(p.cliID.Fingerprint)))
		if !res.ok() {
			t.Fatalf("配对会话内待配对证书应能完成握手: %v %v", res.clientErr, res.serverErr)
		}
		auth := ClientAuthFromState(res.serverState, allow(p.cliID.Fingerprint))
		if !auth.Presented || auth.Paired || auth.Certificate == nil {
			t.Errorf("待配对证书的 PeerAuth = %+v", auth)
		}
	})

	t.Run("配对会话内过期证书仍被拒绝", func(t *testing.T) {
		pairing = true
		defer func() { pairing = false }()
		_, expired := newIdentity(t, "expired", time.Hour, newClock(epoch.Add(-48*time.Hour)))
		// 先在证书有效期内构造客户端配置，再把时钟拨到当前：客户端不拒绝服务端，只有服务端会拒绝这张过期证书。
		cliClock := newClock(epoch.Add(-48*time.Hour + 30*time.Minute))
		cli, err := NewPinnedClientTLSConfig(expired, p.srvID.Fingerprint, WithClock(cliClock))
		if err != nil {
			t.Fatal(err)
		}
		cliClock.Set(epoch)
		res := connect(t, cli, srv(allow()))
		if res.ok() || !errors.Is(res.serverErr, ErrCertExpired) {
			t.Fatalf("过期证书即使在配对会话内也必须被拒: ok=%v err=%v", res.ok(), res.serverErr)
		}
	})

	t.Run("不带 WithPairingSession 时未固定证书一律拒绝", func(t *testing.T) {
		cfg := serverCfg(t, p.srvCert, allow(p.cliID.Fingerprint), AllowNoClientCert())
		res := connect(t, clientCfg(t, stranger, p.srvID.Fingerprint), cfg)
		if res.ok() {
			t.Fatal("没有配对会话回调时未固定证书必须被拒")
		}
	})
}

func TestConstructorsFailClosed(t *testing.T) {
	p := newPeers(t)
	clock := WithClock(newClock(epoch))
	fp := p.srvID.Fingerprint

	for name, in := range map[string]string{"空": "", "过短": fp[:10], "非十六进制": strings.Repeat("z", 64)} {
		if _, err := NewPinnedClientTLSConfig(p.cliCert, in, clock); !errors.Is(err, ErrInvalidFingerprint) {
			t.Errorf("期望指纹%s: 应返回 ErrInvalidFingerprint: %v", name, err)
		}
	}
	if _, err := NewPinnedClientTLSConfig(p.cliCert, fp, clock, AllowNoClientCert()); err == nil {
		t.Error("客户端不应接受 AllowNoClientCert")
	}
	if _, err := NewPinnedClientTLSConfig(p.cliCert, fp, clock, WithPairingSession(func() bool { return true })); err == nil {
		t.Error("客户端不应接受 WithPairingSession")
	}
	if _, err := NewPinnedServerTLSConfig(p.srvCert, nil, clock); err == nil {
		t.Error("allowedClientFingerprints 为 nil 应报错")
	}
	if _, err := NewPinnedServerTLSConfig(p.srvCert, allow(), clock, WithPairingSession(func() bool { return true })); err == nil {
		t.Error("WithPairingSession 没有 AllowNoClientCert 应报错")
	}
	if _, err := NewPinnedServerTLSConfig(tls.Certificate{}, allow(), clock); !errors.Is(err, ErrCertUnsuitable) {
		t.Errorf("空证书应报错: %v", err)
	}

	// 私钥与证书不匹配（手工拼装的 tls.Certificate）。
	mismatched := p.cliCert
	mismatched.PrivateKey = p.srvCert.PrivateKey
	if _, err := NewPinnedClientTLSConfig(mismatched, fp, clock); !errors.Is(err, ErrCertUnsuitable) {
		t.Errorf("私钥不匹配应报错: %v", err)
	}
	noKey := p.cliCert
	noKey.PrivateKey = nil
	if _, err := NewPinnedServerTLSConfig(noKey, allow(), clock); !errors.Is(err, ErrCertUnsuitable) {
		t.Errorf("缺私钥应报错: %v", err)
	}

	// 自己的证书已过期。
	expired := WithClock(newClock(p.cliID.NotAfter.Add(time.Second)))
	if _, err := NewPinnedClientTLSConfig(p.cliCert, fp, expired); !errors.Is(err, ErrCertExpired) {
		t.Errorf("过期的客户端证书应报错: %v", err)
	}
	if _, err := NewPinnedServerTLSConfig(p.srvCert, allow(), expired); !errors.Is(err, ErrCertExpired) {
		t.Errorf("过期的服务端证书应报错: %v", err)
	}
}

func TestClientAuthFromStateEmpty(t *testing.T) {
	if a := ClientAuthFromState(tls.ConnectionState{}, allow("x")); a.Presented || a.Paired {
		t.Errorf("空状态 = %+v", a)
	}
	if a := ClientAuthFromState(tls.ConnectionState{PeerCertificates: []*x509.Certificate{nil}}, allow("x")); a.Presented || a.Paired {
		t.Errorf("nil 证书 = %+v", a)
	}
	if a := ClientAuthFromState(tls.ConnectionState{PeerCertificates: []*x509.Certificate{{}}}, allow("")); a.Paired {
		t.Errorf("没有 DER 的证书不能被视为已配对 = %+v", a)
	}
}
