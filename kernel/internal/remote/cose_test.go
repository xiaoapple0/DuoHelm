package remote

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"
)

// RFC 9052 / RFC 9053 示例使用的 P-256 公钥坐标（独立于本包生成的密钥，用作固定向量）。
const (
	rfcKeyX = "65eda5a12577c2bae829437fe338701a10aaa375e1bb5b5de108de439c08551d"
	rfcKeyY = "1e52ed75701163f7f9e40ddf9f341b3dc9ba860af7e0ca7ca7e9eecd0084d19c"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseCOSEKeyES256FixedVector(t *testing.T) {
	// a5 01 02 | 03 26 | 20 01 | 21 58 20 <x> | 22 58 20 <y>：kty=2, alg=-7, crv=1, x, y。
	raw := mustHex(t, "a5010203262001215820"+rfcKeyX+"225820"+rfcKeyY)
	pub, err := ParseCOSEKeyES256(raw)
	if err != nil {
		t.Fatalf("ParseCOSEKeyES256: %v", err)
	}
	px, py := pubXY(pub)
	if got := hex.EncodeToString(px); got != rfcKeyX {
		t.Fatalf("x = %s", got)
	}
	if got := hex.EncodeToString(py); got != rfcKeyY {
		t.Fatalf("y = %s", got)
	}
}

func TestParseCOSEKeyES256AcceptsGeneratedKeyAndKid(t *testing.T) {
	f := newWAFixture(t)
	pub, err := ParseCOSEKeyES256(f.cose)
	if err != nil {
		t.Fatal(err)
	}
	if !pub.Equal(&f.priv.PublicKey) {
		t.Fatal("解析出的公钥与原密钥不同")
	}
	x, y := pubXY(&f.priv.PublicKey)
	withKid := encMap(encInt(1), encInt(2), encInt(2), encBytes([]byte("kid")), encInt(3), encInt(-7), encInt(-1), encInt(1),
		encInt(-2), encBytes(x), encInt(-3), encBytes(y))
	if _, err := ParseCOSEKeyES256(withKid); err != nil {
		t.Fatalf("带 kid 的公钥应通过: %v", err)
	}
}

func TestParseCOSEKeyES256Rejects(t *testing.T) {
	x := mustHex(t, rfcKeyX)
	y := mustHex(t, rfcKeyY)
	key := func(kty, alg, crv int64, xb, yb []byte, extra ...[]byte) []byte {
		kv := [][]byte{encInt(1), encInt(kty), encInt(3), encInt(alg), encInt(-1), encInt(crv), encInt(-2), encBytes(xb), encInt(-3), encBytes(yb)}
		return encMap(append(kv, extra...)...)
	}
	offCurve := append([]byte{}, y...)
	offCurve[31] ^= 0x01
	good := key(2, -7, 1, x, y)

	malformed := map[string][]byte{
		"空":           {},
		"不是 map":      encInt(1),
		"x 缺失":        encMap(encInt(1), encInt(2), encInt(3), encInt(-7), encInt(-1), encInt(1), encInt(-3), encBytes(y)),
		"y 缺失":        encMap(encInt(1), encInt(2), encInt(3), encInt(-7), encInt(-1), encInt(1), encInt(-2), encBytes(x)),
		"kty 缺失":      encMap(encInt(3), encInt(-7), encInt(-1), encInt(1), encInt(-2), encBytes(x), encInt(-3), encBytes(y)),
		"x 太短":        key(2, -7, 1, x[:31], y),
		"y 太长":        key(2, -7, 1, x, append(append([]byte{}, y...), 0)),
		"x 是 text":    encMap(encInt(1), encInt(2), encInt(3), encInt(-7), encInt(-1), encInt(1), encInt(-2), encText(string(x)), encInt(-3), encBytes(y)),
		"alg 是 text":  encMap(encInt(1), encInt(2), encInt(3), encText("ES256"), encInt(-1), encInt(1), encInt(-2), encBytes(x), encInt(-3), encBytes(y)),
		"点不在曲线上":      key(2, -7, 1, x, offCurve),
		"全零点":         key(2, -7, 1, make([]byte, 32), make([]byte, 32)),
		"尾部多余字节":      append(append([]byte{}, good...), 0x00),
		"文本标签":        encMap(encText("kty"), encInt(2)),
		"重复 alg 标签":   encMap(encInt(1), encInt(2), encInt(3), encInt(-7), encInt(3), encInt(-7), encInt(-1), encInt(1), encInt(-2), encBytes(x), encInt(-3), encBytes(y)),
		"不定长 map 的公钥": append([]byte{0xbf}, good[1:]...),
		"超出存储上限的公钥":   encBytes(make([]byte, MaxPublicKeyBytes)),
	}
	for name, in := range malformed {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseCOSEKeyES256(in); !errors.Is(err, ErrWebAuthnMalformed) {
				t.Fatalf("err = %v，期望 ErrWebAuthnMalformed", err)
			}
		})
	}
	unsupported := map[string][]byte{
		"kty = OKP":    key(1, -7, 1, x, y),
		"alg = RS256":  key(2, -257, 1, x, y),
		"alg = EdDSA":  key(2, -8, 1, x, y),
		"crv = P-384":  key(2, -7, 2, x, y),
		"含 key_ops 标签": key(2, -7, 1, x, y, encInt(4), encBytes([]byte{1})),
		"含未知负标签":       key(2, -7, 1, x, y, encInt(-4), encBytes([]byte{1})),
	}
	for name, in := range unsupported {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseCOSEKeyES256(in); !errors.Is(err, ErrWebAuthnUnsupported) {
				t.Fatalf("err = %v，期望 ErrWebAuthnUnsupported", err)
			}
		})
	}
	if _, err := ParseCOSEKeyES256(good); err != nil {
		t.Fatalf("基准公钥应通过: %v", err)
	}
	// 每个真前缀都必须被拒绝。
	for n := 0; n < len(good); n++ {
		if _, err := ParseCOSEKeyES256(good[:n]); !errors.Is(err, ErrWebAuthnMalformed) {
			t.Fatalf("截断到 %d 字节 err = %v", n, err)
		}
	}
	if bytes.Equal(offCurve, y) {
		t.Fatal("夹具错误：offCurve 与 y 相同")
	}
}
