package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestVerifyAcceptsValidSignature(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m, sig := signed(t, validManifest())
	id, err := v.Trust.Verify(m, sig)
	if err != nil || id != "release" {
		t.Fatalf("Verify = %q, %v", id, err)
	}
}

// 篡改清单任意 1 字节都必须在验签阶段被拒：对每个字节位置分别翻转最低位与翻转全部位。
func TestVerifyRejectsAnySingleByteTamper(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m, sig := signed(t, validManifest())
	for i := range m {
		for _, mask := range []byte{0x01, 0xff} {
			tampered := append([]byte(nil), m...)
			tampered[i] ^= mask
			if _, err := v.Trust.Verify(tampered, sig); !errors.Is(err, ErrBadSignature) {
				t.Fatalf("第 %d 字节异或 %#x 后 Verify 返回 %v，期望 ErrBadSignature", i, mask, err)
			}
			if _, err := v.Open(tampered, sig); err == nil {
				t.Fatalf("第 %d 字节异或 %#x 后 Open 没有拒绝", i, mask)
			}
		}
	}
	// 追加与截断同样被拒。
	if _, err := v.Open(append(append([]byte(nil), m...), '\n'), sig); !errors.Is(err, ErrBadSignature) {
		t.Errorf("追加换行后应 ErrBadSignature，实际 %v", err)
	}
	if _, err := v.Open(m[:len(m)-1], sig); !errors.Is(err, ErrBadSignature) {
		t.Errorf("截断后应 ErrBadSignature，实际 %v", err)
	}
}

func TestVerifyRejectsTamperedSignatureBytes(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m, _ := signed(t, validManifest())
	_, priv := testKey("release")
	raw := ed25519.Sign(priv, m)
	for i := range raw {
		bad := append([]byte(nil), raw...)
		bad[i] ^= 0x01
		sigFile, err := MarshalSignature("release", bad)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Open(m, sigFile); !errors.Is(err, ErrBadSignature) {
			t.Fatalf("签名第 %d 字节被改后应 ErrBadSignature，实际 %v", i, err)
		}
	}
}

func TestVerifyRejectsUnknownKeyID(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m := []byte(validManifest())
	// 合法签名，但 key_id 不在信任集：必须是 ErrUnknownKey，而不是被当作验签失败或放行。
	sig := signWith(t, "release", "attacker", m)
	if _, err := v.Open(m, sig); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("未知 key_id 应 ErrUnknownKey，实际 %v", err)
	}
	// 用信任集之外的私钥签、声明已知 key_id：签名不匹配。
	sig = signWith(t, "attacker", "release", m)
	if _, err := v.Open(m, sig); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("私钥不匹配应 ErrBadSignature，实际 %v", err)
	}
}

// 密钥轮换：信任集同时含新旧公钥，任一把签的清单都通过；被移出信任集的旧钥签的清单被拒。
func TestMultiKeyTrustSetRotation(t *testing.T) {
	m := []byte(validManifest())
	both := newVerifier(t, testNow, "old", "new")
	for _, k := range []string{"old", "new"} {
		if _, err := both.Open(m, signWith(t, k, k, m)); err != nil {
			t.Errorf("信任集含 %s 时应通过：%v", k, err)
		}
	}
	onlyNew := newVerifier(t, testNow, "new")
	if _, err := onlyNew.Open(m, signWith(t, "old", "old", m)); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("旧钥被移出后应 ErrUnknownKey，实际 %v", err)
	}
	// key_id 与公钥必须一一对应：用 new 的私钥却声明 old 的 key_id 被拒。
	if _, err := both.Open(m, signWith(t, "new", "old", m)); !errors.Is(err, ErrBadSignature) {
		t.Errorf("key_id 与私钥不对应应 ErrBadSignature，实际 %v", err)
	}
}

func TestParseSignatureStrictness(t *testing.T) {
	_, priv := testKey("release")
	good := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte("x")))
	cases := map[string]string{
		"空文件":           ``,
		"不是 JSON":       `release ` + good,
		"缺 signature":   `{"key_id":"release"}`,
		"缺 key_id":      `{"signature":"` + good + `"}`,
		"null":          `{"key_id":null,"signature":"` + good + `"}`,
		"键名大小写不符":       `{"Key_ID":"release","signature":"` + good + `"}`,
		"重复键取末值":        `{"key_id":"attacker","key_id":"release","signature":"` + good + `"}`,
		"多余键":           `{"key_id":"release","signature":"` + good + `","note":"x"}`,
		"尾随内容":          `{"key_id":"release","signature":"` + good + `"}{}`,
		"key_id 非法字符":   `{"key_id":"a b","signature":"` + good + `"}`,
		"key_id 为空":     `{"key_id":"","signature":"` + good + `"}`,
		"key_id 过长":     `{"key_id":"` + strings.Repeat("a", 65) + `","signature":"` + good + `"}`,
		"签名含换行":         `{"key_id":"release","signature":"` + good[:10] + `\n` + good[10:] + `"}`,
		"签名含回车":         `{"key_id":"release","signature":"` + good[:10] + `\r` + good[10:] + `"}`,
		"URL 安全 Base64": `{"key_id":"release","signature":"` + strings.NewReplacer("+", "-", "/", "_").Replace(good) + `"}`,
		"签名过短":          `{"key_id":"release","signature":"` + base64.StdEncoding.EncodeToString(make([]byte, 63)) + `"}`,
		"签名过长":          `{"key_id":"release","signature":"` + base64.StdEncoding.EncodeToString(make([]byte, 65)) + `"}`,
		"签名不是字符串":       `{"key_id":"release","signature":5}`,
		"顶层是数组":         `[]`,
	}
	for name, raw := range cases {
		if _, err := ParseSignature([]byte(raw)); !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("%s：期望 ErrInvalidSignature，实际 %v", name, err)
		}
	}
	// 基准：同样的输入去掉缺陷后能解析，说明上面的拒绝不是因为输入整体坏掉。
	s, err := ParseSignature([]byte(`{"key_id":"release","signature":"` + good + `"}`))
	if err != nil || s.KeyID != "release" || len(s.Sig) != ed25519.SignatureSize {
		t.Fatalf("基准签名应通过：%+v %v", s, err)
	}
}

func TestVerifyRejectsOversizedAndEmptyManifest(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	big := make([]byte, MaxManifestSize+1)
	sig := signWith(t, "release", "release", big)
	if _, err := v.Open(big, sig); !errors.Is(err, ErrInvalidManifest) {
		t.Errorf("超限清单应 ErrInvalidManifest，实际 %v", err)
	}
	if _, err := v.Open(nil, sig); !errors.Is(err, ErrInvalidManifest) {
		t.Errorf("空清单应 ErrInvalidManifest，实际 %v", err)
	}
	if _, err := v.Open([]byte(validManifest()), append(make([]byte, 0), strings.Repeat(" ", MaxManifestSize+1)...)); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("超大签名文件应 ErrInvalidSignature，实际 %v", err)
	}
}

func TestNewTrustSetValidation(t *testing.T) {
	pub, _ := testKey("release")
	if _, err := NewTrustSet(nil); err == nil {
		t.Error("空信任集应被拒绝")
	}
	if _, err := NewTrustSet(map[string]ed25519.PublicKey{"bad id": pub}); err == nil {
		t.Error("非法 key_id 应被拒绝")
	}
	if _, err := NewTrustSet(map[string]ed25519.PublicKey{"release": pub[:31]}); err == nil {
		t.Error("长度不对的公钥应被拒绝")
	}
	if _, err := NewTrustSet(map[string]ed25519.PublicKey{"release": nil}); err == nil {
		t.Error("nil 公钥应被拒绝")
	}
	// 信任集复制了入参：事后修改调用方的切片不得影响已建好的信任集。
	mine := append(ed25519.PublicKey(nil), pub...)
	ts, err := NewTrustSet(map[string]ed25519.PublicKey{"release": mine})
	if err != nil {
		t.Fatal(err)
	}
	for i := range mine {
		mine[i] ^= 0xff
	}
	m, sig := signed(t, validManifest())
	if _, err := ts.Verify(m, sig); err != nil {
		t.Errorf("入参被改后信任集仍应可用：%v", err)
	}
	if ids := ts.KeyIDs(); len(ids) != 1 || ids[0] != "release" {
		t.Errorf("KeyIDs = %v", ids)
	}
}

func TestParsePublicKey(t *testing.T) {
	pub, _ := testKey("release")
	b64 := base64.StdEncoding.EncodeToString(pub)
	got, err := ParsePublicKey(b64)
	if err != nil || !pub.Equal(got) {
		t.Fatalf("ParsePublicKey: %v", err)
	}
	for name, s := range map[string]string{"空": "", "换行": b64[:8] + "\n" + b64[8:], "尾随换行": b64 + "\n",
		"过短": base64.StdEncoding.EncodeToString(pub[:31]), "URL 安全": strings.NewReplacer("+", "-", "/", "_").Replace(base64.StdEncoding.EncodeToString(append([]byte{0xfb, 0xff}, pub[2:]...)))} {
		if _, err := ParsePublicKey(s); err == nil {
			t.Errorf("%s：应被拒绝", name)
		}
	}
}
