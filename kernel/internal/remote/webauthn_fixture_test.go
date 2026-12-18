package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"
)

// 本文件是 WebAuthn 测试的夹具：一个独立于被测解码器的最小 CBOR 编码器，加上构造 authenticatorData / attestation object /
// clientDataJSON / 签名的辅助函数。全部离线，密钥由测试现场生成。

func cborHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n <= 0xff:
		return []byte{major<<5 | 24, byte(n)}
	case n <= 0xffff:
		return []byte{major<<5 | 25, byte(n >> 8), byte(n)}
	default:
		b := make([]byte, 5)
		b[0] = major<<5 | 26
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b
	}
}

func encInt(v int64) []byte {
	if v >= 0 {
		return cborHead(0, uint64(v))
	}
	return cborHead(1, uint64(-1-v))
}
func encBytes(b []byte) []byte { return append(cborHead(2, uint64(len(b))), b...) }
func encText(s string) []byte  { return append(cborHead(3, uint64(len(s))), s...) }

// encMap 按给定顺序编码键值对（不排序、不去重，便于构造重复键等畸形输入）。
func encMap(kv ...[]byte) []byte {
	out := cborHead(5, uint64(len(kv)/2))
	for _, p := range kv {
		out = append(out, p...)
	}
	return out
}

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// pubXY 取出公钥的 x / y 坐标（各 32 字节）。ecdsa.PublicKey 的 X / Y 字段自 Go 1.26 起已弃用，经 Bytes() 读取。
func pubXY(pub *ecdsa.PublicKey) (x, y []byte) {
	raw, err := pub.Bytes()
	if err != nil || len(raw) != 65 {
		panic("pubXY: 无法编码公钥")
	}
	return raw[1:33], raw[33:]
}

func coseKeyBytes(pub *ecdsa.PublicKey) []byte {
	x, y := pubXY(pub)
	return encMap(
		encInt(1), encInt(2),
		encInt(3), encInt(-7),
		encInt(-1), encInt(1),
		encInt(-2), encBytes(x),
		encInt(-3), encBytes(y),
	)
}

func rpHash(rpID string) []byte { h := sha256.Sum256([]byte(rpID)); return h[:] }

func buildAuthData(rpID string, flags byte, signCount uint32, tail []byte) []byte {
	out := append([]byte{}, rpHash(rpID)...)
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, signCount)
	return append(out, tail...)
}

func buildAttested(aaguid []byte, credID, cose []byte) []byte {
	out := append([]byte{}, aaguid...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(credID)))
	out = append(out, credID...)
	return append(out, cose...)
}

func buildAttObj(format string, attStmt, authData []byte) []byte {
	return encMap(encText("fmt"), encText(format), encText("attStmt"), attStmt, encText("authData"), encBytes(authData))
}

func buildClientData(typ string, challenge []byte, origin string) []byte {
	b, err := json.Marshal(map[string]any{
		"type": typ, "challenge": base64.RawURLEncoding.EncodeToString(challenge), "origin": origin, "crossOrigin": false,
	})
	if err != nil {
		panic(err)
	}
	return b
}

type waFixture struct {
	t         *testing.T
	priv      *ecdsa.PrivateKey
	cose      []byte
	rpID      string
	origin    string
	challenge []byte
	credID    []byte
	aaguid    []byte
}

func newWAFixture(t *testing.T) *waFixture {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ch := make([]byte, 32)
	if _, err := rand.Read(ch); err != nil {
		t.Fatal(err)
	}
	cred := make([]byte, 32)
	if _, err := rand.Read(cred); err != nil {
		t.Fatal(err)
	}
	return &waFixture{
		t: t, priv: priv, cose: coseKeyBytes(&priv.PublicKey), rpID: "duohelm.example.ts.net",
		origin: "https://duohelm.example.ts.net:8443", challenge: ch, credID: cred, aaguid: make([]byte, 16),
	}
}

// registration 返回一份合法的注册输入。
func (f *waFixture) registration(flags byte, signCount uint32) RegistrationInput {
	ad := buildAuthData(f.rpID, flags|byte(FlagAT), signCount, buildAttested(f.aaguid, f.credID, f.cose))
	return RegistrationInput{
		RPID: f.rpID, Origin: f.origin, Challenge: f.challenge, RequireUV: true,
		AttestationObject: buildAttObj("none", encMap(), ad),
		ClientDataJSON:    buildClientData(ClientDataTypeCreate, f.challenge, f.origin),
	}
}

// assertion 返回一份合法的断言输入（签名由夹具私钥产生）。
func (f *waFixture) assertion(flags byte, signCount uint32) AssertionInput {
	ad := buildAuthData(f.rpID, flags, signCount, nil)
	cd := buildClientData(ClientDataTypeGet, f.challenge, f.origin)
	return AssertionInput{
		PublicKeyCOSE: f.cose, RPID: f.rpID, Origin: f.origin, Challenge: f.challenge, RequireUV: true,
		AuthData: ad, ClientDataJSON: cd, Signature: f.sign(ad, cd),
	}
}

func (f *waFixture) sign(authData, cd []byte) []byte {
	f.t.Helper()
	h := sha256.Sum256(cd)
	d := sha256.Sum256(append(append([]byte{}, authData...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, f.priv, d[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return sig
}

const flagsUPUV = byte(FlagUP | FlagUV)
