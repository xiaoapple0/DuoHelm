package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func TestIdentityCreatedOnceAndStableAcrossReopen(t *testing.T) {
	s, dir := newStore(t)
	clock := fixedClock{time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	first, err := s.LoadOrCreateIdentity(DefaultCommonName, clock)
	if err != nil {
		t.Fatal(err)
	}
	if first.Fingerprint == "" || len(first.GatewayID) != 32 || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(first.GatewayID) {
		t.Fatalf("Fingerprint/GatewayID 不合规: %v", first)
	}
	if first.GatewayID != first.Fingerprint[:32] {
		t.Errorf("gateway_id 应是指纹前 16 字节的小写十六进制: %s vs %s", first.GatewayID, first.Fingerprint)
	}
	if want := clock.t.Add(gwcrypto.DefaultValidity).Truncate(time.Second); !first.NotAfter.Equal(want) {
		t.Errorf("默认有效期应为 10 年且取自注入时钟: %v want %v", first.NotAfter, want)
	}
	re, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := re.LoadOrCreateIdentity(DefaultCommonName, clock)
	if err != nil {
		t.Fatal(err)
	}
	if second.Fingerprint != first.Fingerprint || !bytes.Equal(second.CertPEM, first.CertPEM) {
		t.Error("重开后必须复用同一份身份，指纹不得变化")
	}
	// 身份必须真的能用于 mTLS 服务端配置。
	if _, err := gwcrypto.NewPinnedServerTLSConfig(second.Certificate, func() []string { return nil }, gwcrypto.WithClock(clock)); err != nil {
		t.Errorf("持久化的身份应可用于服务端 TLS: %v", err)
	}
}

func TestIdentityNeverRegeneratedWhenCorrupt(t *testing.T) {
	s, dir := newStore(t)
	id, err := s.LoadOrCreateIdentity(DefaultCommonName, nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc identityDoc
	if err := json.Unmarshal([]byte(readRaw(t, dir, identityFile)), &doc); err != nil {
		t.Fatal(err)
	}
	other, err := gwcrypto.GenerateIdentity("other", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	enc := func(d identityDoc) string { b, _ := json.Marshal(d); return string(b) }
	mut := func(f func(*identityDoc)) string { d := doc; f(&d); return enc(d) }
	cases := map[string]string{
		"乱码":         "garbage",
		"空文件":        "",
		"版本不认识":      mut(func(d *identityDoc) { d.Version = 2 }),
		"证书与私钥不匹配":   mut(func(d *identityDoc) { d.KeyPEM = string(other.Key.Bytes()) }),
		"叶证书不是该CA签发": mut(func(d *identityDoc) { d.CACertPEM = string(other.CACertPEM) }),
		"CA 被换成叶证书":  mut(func(d *identityDoc) { d.CACertPEM = d.CertPEM }),
		"私钥为空":       mut(func(d *identityDoc) { d.KeyPEM = "" }),
		"证书有多余内容":    mut(func(d *identityDoc) { d.CertPEM += "trailing" }),
		"缺字段":        `{"version":1,"cert_pem":"x"}`,
		"未知字段":       strings.Replace(enc(doc), `"version":1`, `"version":1,"extra":1`, 1),
	}
	for name, content := range cases {
		writeRaw(t, dir, identityFile, content)
		re, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		_, err = re.LoadOrCreateIdentity(DefaultCommonName, nil)
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: 应返回 ErrCorrupt（不得静默重新生成而改变指纹），得到 %v", name, err)
		}
		if got := readRaw(t, dir, identityFile); got != content {
			t.Errorf("%s: 损坏的身份文件不得被覆盖", name)
		}
		if err != nil && (strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), string(id.CertPEM))) {
			t.Errorf("%s: 错误文本不得含密钥或证书内容", name)
		}
	}
}

func TestIdentityNeverLeaksPrivateKey(t *testing.T) {
	s, dir := newStore(t)
	id, err := s.LoadOrCreateIdentity(DefaultCommonName, nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc identityDoc
	if err := json.Unmarshal([]byte(readRaw(t, dir, identityFile)), &doc); err != nil {
		t.Fatal(err)
	}
	keyBody := strings.Join(strings.Split(strings.TrimSpace(doc.KeyPEM), "\n")[1:3], "")
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("id", "identity", id)
	for _, out := range []string{
		fmt.Sprint(id), fmt.Sprintf("%v", id), fmt.Sprintf("%+v", id), fmt.Sprintf("%#v", id), fmt.Sprintf("%s", id), buf.String(), //nolint:gosimple // 覆盖 %s 动词
	} {
		if strings.Contains(out, "PRIVATE KEY") || strings.Contains(out, keyBody[:20]) {
			t.Errorf("格式化输出含私钥: %.200s", out)
		}
		if !strings.Contains(out, id.Fingerprint) {
			t.Errorf("输出应含指纹以便诊断: %.200s", out)
		}
	}
}

func TestGatewayID(t *testing.T) {
	id, err := GatewayID(strings.ToUpper(fpA))
	if err != nil || id != fpA[:32] {
		t.Errorf("GatewayID = %q, %v", id, err)
	}
	for _, bad := range []string{"", "abc", fpA[:63], fpA + "0", strings.Repeat("g", 64)} {
		if _, err := GatewayID(bad); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
}
