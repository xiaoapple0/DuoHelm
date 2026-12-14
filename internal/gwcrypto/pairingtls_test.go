package gwcrypto

import (
	"crypto/tls"
	"errors"
	"testing"
)

func pairingCfg(t *testing.T, cert tls.Certificate, code PairingCode, fullFP string) *tls.Config {
	t.Helper()
	cfg, err := NewPairingClientTLSConfig(cert, code, fullFP, WithClock(newClock(epoch)))
	if err != nil {
		t.Fatalf("NewPairingClientTLSConfig: %v", err)
	}
	return cfg
}

func TestPairingClientTLSConfigPinsServerByCodePrefix(t *testing.T) {
	p := newPeers(t)
	_, impostorCert := newIdentity(t, "impostor-srv", 0, newClock(epoch))
	code, err := GeneratePairingCode(p.srvID.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	// 服务端允许任何出示证书的客户端（配对会话期间）。
	srv := func(cert tls.Certificate) *tls.Config {
		return serverCfg(t, cert, allow(), AllowNoClientCert(), WithPairingSession(func() bool { return true }))
	}

	t.Run("前缀一致且只有配对码：握手成功并固定为 TLS 1.3", func(t *testing.T) {
		res := connect(t, pairingCfg(t, p.cliCert, code, ""), srv(p.srvCert))
		if !res.ok() {
			t.Fatalf("前缀一致应握手成功: client=%v server=%v", res.clientErr, res.serverErr)
		}
		if res.clientVersion != tls.VersionTLS13 {
			t.Errorf("必须协商 TLS 1.3: %#x", res.clientVersion)
		}
	})
	t.Run("前缀一致且完整指纹一致：成功", func(t *testing.T) {
		if res := connect(t, pairingCfg(t, p.cliCert, code, p.srvID.Fingerprint), srv(p.srvCert)); !res.ok() {
			t.Fatalf("完整指纹一致应成功: %v %v", res.clientErr, res.serverErr)
		}
	})
	t.Run("冒名服务端（前缀不符）被拒绝", func(t *testing.T) {
		res := connect(t, pairingCfg(t, p.cliCert, code, ""), srv(impostorCert))
		if res.ok() || !errors.Is(res.clientErr, ErrFingerprintMismatch) {
			t.Fatalf("冒名服务端必须被拒绝并报 ErrFingerprintMismatch: client=%v server=%v", res.clientErr, res.serverErr)
		}
	})
}

func TestPairingClientTLSConfigRejectsBadInputs(t *testing.T) {
	p := newPeers(t)
	code, err := GeneratePairingCode(p.srvID.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	other := newPeers(t)
	cases := []struct {
		name string
		code PairingCode
		fp   string
		cert tls.Certificate
	}{
		{"零值配对码", PairingCode{}, "", p.cliCert},
		{"完整指纹非法", code, "xyz", p.cliCert},
		{"完整指纹与配对码前缀不一致", code, other.srvID.Fingerprint, p.cliCert},
		{"客户端证书缺私钥", code, "", tls.Certificate{Certificate: p.cliCert.Certificate}},
	}
	for _, c := range cases {
		if cfg, err := NewPairingClientTLSConfig(c.cert, c.code, c.fp); err == nil || cfg != nil {
			t.Errorf("%s: 应返回错误且不返回配置, got cfg=%v err=%v", c.name, cfg != nil, err)
		}
	}
	if _, err := NewPairingClientTLSConfig(p.cliCert, code, "", AllowNoClientCert()); err == nil {
		t.Error("服务端选项不得用于客户端")
	}
}

func TestPairingClientTLSConfigFullFingerprintMismatchRejectedAtHandshake(t *testing.T) {
	// 前缀相同、完整指纹不同的服务端：用同一前缀的配对码但另给了不同的完整指纹时，构造即失败；
	// 这里验证握手路径对“完整指纹被篡改 1 字节”同样拒绝（前缀之外的字节只由完整指纹约束）。
	p := newPeers(t)
	code, err := GeneratePairingCode(p.srvID.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	tampered := p.srvID.Fingerprint[:20] + flipHex(p.srvID.Fingerprint, 40)[20:] // 前缀（前 20 个十六进制字符）不变
	res := connect(t, pairingCfg(t, p.cliCert, code, tampered), serverCfg(t, p.srvCert, allow(), AllowNoClientCert(), WithPairingSession(func() bool { return true })))
	if res.ok() || !errors.Is(res.clientErr, ErrFingerprintMismatch) {
		t.Fatalf("前缀之外被篡改的完整指纹必须在握手时被拒绝: client=%v server=%v", res.clientErr, res.serverErr)
	}
}
