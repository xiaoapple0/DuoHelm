package gwcrypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"
	"time"
)

func TestGenerateIdentity(t *testing.T) {
	clock := newClock(epoch)
	id, err := GenerateIdentity("duohelm-gateway", 0, clock)
	if err != nil {
		t.Fatal(err)
	}

	leaf, err := ParseCertificatePEM(id.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ParseCertificatePEM(id.CACertPEM)
	if err != nil {
		t.Fatal(err)
	}

	// 有效期：默认 10 年，NotBefore 回拨，CA 与叶证书同时到期，且使用注入的时钟。
	wantAfter := epoch.Add(DefaultValidity)
	if !leaf.NotAfter.Equal(wantAfter) || !ca.NotAfter.Equal(wantAfter) || !id.NotAfter.Equal(wantAfter) {
		t.Errorf("NotAfter leaf=%v ca=%v id=%v，want %v", leaf.NotAfter, ca.NotAfter, id.NotAfter, wantAfter)
	}
	if !leaf.NotBefore.Equal(epoch.Add(-ClockSkewAllowance)) || !id.NotBefore.Equal(leaf.NotBefore) {
		t.Errorf("NotBefore = %v", leaf.NotBefore)
	}
	if DefaultValidity != 10*365*24*time.Hour {
		t.Errorf("默认有效期应为 10 年: %v", DefaultValidity)
	}

	// 叶证书：非 CA、同时含 ServerAuth 与 ClientAuth、ECDSA P-256。
	if leaf.IsCA || !ca.IsCA || !ca.MaxPathLenZero {
		t.Errorf("CA 标志错误 leaf.IsCA=%v ca.IsCA=%v", leaf.IsCA, ca.IsCA)
	}
	var server, client bool
	for _, u := range leaf.ExtKeyUsage {
		server = server || u == x509.ExtKeyUsageServerAuth
		client = client || u == x509.ExtKeyUsageClientAuth
	}
	if !server || !client {
		t.Errorf("叶证书 ExtKeyUsage 应含 ServerAuth 与 ClientAuth: %v", leaf.ExtKeyUsage)
	}
	for name, c := range map[string]*x509.Certificate{"leaf": leaf, "ca": ca} {
		pub, ok := c.PublicKey.(*ecdsa.PublicKey)
		if !ok || pub.Curve != elliptic.P256() {
			t.Errorf("%s 公钥不是 ECDSA P-256", name)
		}
	}
	if leaf.Subject.CommonName != "duohelm-gateway" || ca.Subject.CommonName != "duohelm-gateway CA" {
		t.Errorf("CommonName leaf=%q ca=%q", leaf.Subject.CommonName, ca.Subject.CommonName)
	}

	// 叶证书确实由 CA 签发（在两种用途下都能验证），并且指纹一致。
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: epoch, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
			t.Errorf("CA 签发的叶证书应通过验证（用途 %v）: %v", usage, err)
		}
	}
	if id.Fingerprint != CertFingerprintSHA256(leaf) {
		t.Errorf("Fingerprint 与叶证书不一致")
	}
	if leaf.SerialNumber.Sign() <= 0 || leaf.SerialNumber.Cmp(ca.SerialNumber) == 0 {
		t.Errorf("序列号应为正且 CA 与叶证书不同")
	}

	// 私钥：PKCS#8 PEM、≤ 2560 字节、与叶证书匹配。
	if len(id.Key.Bytes()) > MaxPrivateKeyPEMSize || MaxPrivateKeyPEMSize != 2560 {
		t.Errorf("私钥 PEM %d 字节，上限 %d", len(id.Key.Bytes()), MaxPrivateKeyPEMSize)
	}
	block, rest := pem.Decode(id.Key.Bytes())
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 {
		t.Fatalf("私钥应是单个 PKCS#8 PEM 块: %v", block)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() || !key.PublicKey.Equal(leaf.PublicKey) {
		t.Errorf("私钥不是与叶证书匹配的 ECDSA P-256")
	}
}

func TestGenerateIdentityUniqueAndInjectedValidity(t *testing.T) {
	clock := newClock(epoch)
	a, err := GenerateIdentity("a", 24*time.Hour, clock)
	if err != nil {
		t.Fatal(err)
	}
	b, err := GenerateIdentity("a", 24*time.Hour, clock)
	if err != nil {
		t.Fatal(err)
	}
	if a.Fingerprint == b.Fingerprint || string(a.Key.Bytes()) == string(b.Key.Bytes()) {
		t.Fatal("两次生成不应得到相同的身份")
	}
	if !a.NotAfter.Equal(epoch.Add(24 * time.Hour)) {
		t.Errorf("NotAfter = %v", a.NotAfter)
	}
	// nil 时钟使用系统时间。
	c, err := GenerateIdentity("a", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(c.NotAfter); d < 50*time.Minute || d > 70*time.Minute {
		t.Errorf("nil 时钟应取系统时间，NotAfter 距今 %v", d)
	}
}

func TestGenerateIdentityRejectsBadArguments(t *testing.T) {
	cases := []struct {
		name string
		cn   string
		dur  time.Duration
	}{
		{"空 CommonName", "", time.Hour},
		{"过长 CommonName", strings.Repeat("a", MaxCommonNameLen+1), time.Hour},
		{"含换行", "a\nb", time.Hour},
		{"含 NUL", "a\x00b", time.Hour},
		{"非法 UTF-8", "a\xffb", time.Hour},
		{"负有效期", "ok", -time.Hour},
		{"超过上限的有效期", "ok", MaxValidity + time.Second},
	}
	for _, c := range cases {
		if id, err := GenerateIdentity(c.cn, c.dur, newClock(epoch)); err == nil {
			t.Errorf("%s: 应拒绝，得到 %v", c.name, id.Fingerprint)
		}
	}
	if _, err := GenerateIdentity(strings.Repeat("a", MaxCommonNameLen), MaxValidity, newClock(epoch)); err != nil {
		t.Errorf("边界值应通过: %v", err)
	}
}

func TestLoadKeyPair(t *testing.T) {
	a, _ := newIdentity(t, "a", 0, newClock(epoch))
	b, _ := newIdentity(t, "b", 0, newClock(epoch))

	cert, err := LoadKeyPair(a.CertPEM, a.Key.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if cert.Leaf == nil || CertFingerprintSHA256(cert.Leaf) != a.Fingerprint {
		t.Error("Leaf 应已填充且与身份指纹一致")
	}

	bad := map[string]struct{ cert, key []byte }{
		"证书与私钥不匹配": {a.CertPEM, b.Key.Bytes()},
		"私钥是证书":    {a.CertPEM, a.CertPEM},
		"空私钥":      {a.CertPEM, nil},
		"空证书":      {nil, a.Key.Bytes()},
		"两个证书":     {append(append([]byte{}, a.CertPEM...), a.CACertPEM...), a.Key.Bytes()},
	}
	for name, c := range bad {
		_, err := LoadKeyPair(c.cert, c.key)
		if err == nil {
			t.Errorf("%s: 应拒绝", name)
			continue
		}
		if strings.Contains(err.Error(), string(a.Key.Bytes())) || strings.Contains(err.Error(), string(b.Key.Bytes())) {
			t.Errorf("%s: 错误文本含私钥", name)
		}
	}
}
