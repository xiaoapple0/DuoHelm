package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
)

// 本文件是探针内的软件 WebAuthn 认证器：在没有浏览器与硬件密钥的环境里扮演“用户的 Passkey”，让探针能走完
// 路径 A（Passkey）的注册与断言。它只实现被测内核支持的子集——ES256（ECDSA P-256 + SHA-256）、attestation fmt = none、
// 不带扩展——并且和被测内核**各自独立**实现 CBOR / COSE / authenticatorData 的编码：探针不 import 内核代码，
// 所以这里的字节布局是按 WebAuthn 规范手写的，内核解析不过就是真实的互操作问题。
//
// 私钥只在探针内存里，用完即弃；凭据 ID、签名、挑战都不是机密，但授权令牌是，它们不经过这个文件。

// WebAuthn 的标志位（authenticatorData 的第 33 字节）。
const (
	flagUP byte = 0x01 // 用户在场
	flagUV byte = 0x04 // 用户已验证
	flagAT byte = 0x40 // 带 attested credential data
)

// softAuthenticator 是一把软件 Passkey。signCount 是下一次断言要上报的计数；fixedZero 为真时恒报 0（模拟 iCloud 钥匙串、
// Google 密码管理器这类同步型 Passkey）。
type softAuthenticator struct {
	key       *ecdsa.PrivateKey
	credID    []byte
	signCount uint32
	fixedZero bool
	flags     byte // 断言用的标志位，默认 UP|UV；测试与缺陷构造可以改
}

func newSoftAuthenticator() (*softAuthenticator, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	return &softAuthenticator{key: key, credID: id, flags: flagUP | flagUV}, nil
}

// credIDText 是凭据 ID 的 base64url（无填充）文本，与远程接口里的 credId 同形。
func (a *softAuthenticator) credIDText() string {
	return base64.RawURLEncoding.EncodeToString(a.credID)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// cborHead 写一个 CBOR 头：major 是主类型（0..7），n 是参数；只用到最短编码。
func cborHead(major byte, n int) []byte {
	m := major << 5
	switch {
	case n < 24:
		return []byte{m | byte(n)}
	case n < 256:
		return []byte{m | 24, byte(n)}
	default:
		return []byte{m | 25, byte(n >> 8), byte(n)}
	}
}

func cborText(s string) []byte  { return append(cborHead(3, len(s)), s...) }
func cborBytes(b []byte) []byte { return append(cborHead(2, len(b)), b...) }

// coseKey 返回 ES256 公钥的 COSE_Key：{1: 2 (EC2), 3: -7 (ES256), -1: 1 (P-256), -2: x, -3: y}。
func (a *softAuthenticator) coseKey() []byte {
	raw, err := a.key.PublicKey.Bytes() // 未压缩点：0x04 ‖ X(32) ‖ Y(32)
	if err != nil || len(raw) != 65 {
		panic("P-256 公钥编码失败") // 自己生成的合法密钥，不会失败
	}
	x, y := raw[1:33], raw[33:65]
	out := []byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01}
	out = append(out, 0x21)
	out = append(out, cborBytes(x)...)
	out = append(out, 0x22)
	out = append(out, cborBytes(y)...)
	return out
}

func rpIDHash(rpID string) []byte {
	h := sha256.Sum256([]byte(rpID))
	return h[:]
}

// clientDataJSON 按浏览器的形态生成 clientDataJSON：type、challenge、origin、crossOrigin。
func clientDataJSON(typ string, challenge []byte, origin string) []byte {
	b, err := json.Marshal(struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}{typ, b64(challenge), origin, false})
	if err != nil {
		panic(err) // 固定结构体，不会失败
	}
	return b
}

// register 生成注册响应：attestation object（fmt = none）与 clientDataJSON。rpID 与 origin 由调用方给定，
// 这样探针也能构造“RP ID 不符”“origin 不符”的坏响应。
func (a *softAuthenticator) register(rpID, origin string, challenge []byte) (attestationObject, cdj []byte) {
	auth := append([]byte{}, rpIDHash(rpID)...)
	auth = append(auth, flagUP|flagUV|flagAT)
	auth = binary.BigEndian.AppendUint32(auth, 0) // 注册时的计数恒为 0
	auth = append(auth, make([]byte, 16)...)      // AAGUID 全零（none attestation 的软件认证器）
	auth = binary.BigEndian.AppendUint16(auth, uint16(len(a.credID)))
	auth = append(auth, a.credID...)
	auth = append(auth, a.coseKey()...)

	ao := []byte{0xa3}
	ao = append(ao, cborText("fmt")...)
	ao = append(ao, cborText("none")...)
	ao = append(ao, cborText("attStmt")...)
	ao = append(ao, 0xa0)
	ao = append(ao, cborText("authData")...)
	ao = append(ao, cborBytes(auth)...)
	return ao, clientDataJSON("webauthn.create", challenge, origin)
}

// assertion 是一次断言的响应三件套（与 FinishAssertion 请求体里的字段一一对应）。
type assertion struct {
	AuthData, ClientData, Signature []byte
}

// assert 为挑战生成断言：authenticatorData = SHA-256(rpID) ‖ 标志 ‖ 计数，签名覆盖 authenticatorData ‖ SHA-256(clientDataJSON)。
// 每次调用后计数加一（fixedZero 时不变）。
func (a *softAuthenticator) assert(rpID, origin string, challenge []byte) assertion {
	auth := append([]byte{}, rpIDHash(rpID)...)
	auth = append(auth, a.flags)
	count := a.signCount
	if a.fixedZero {
		count = 0
	} else {
		a.signCount++
	}
	auth = binary.BigEndian.AppendUint32(auth, count)
	cdj := clientDataJSON("webauthn.get", challenge, origin)
	return assertion{AuthData: auth, ClientData: cdj, Signature: a.sign(auth, cdj)}
}

// sign 对 authData ‖ SHA-256(cdj) 做 ECDSA P-256 + SHA-256，输出 DER。
func (a *softAuthenticator) sign(authData, cdj []byte) []byte {
	cdh := sha256.Sum256(cdj)
	digest := sha256.Sum256(append(append([]byte{}, authData...), cdh[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		panic(err) // 使用系统随机源与合法私钥，失败意味着系统不可用
	}
	return sig
}

// decodeChallenge 把接口返回的 base64url（无填充）挑战还原成字节；不是合法 base64url 返回错误。
func decodeChallenge(s string) ([]byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) == 0 {
		return nil, errors.New("挑战不是合法的 base64url 文本")
	}
	return b, nil
}
