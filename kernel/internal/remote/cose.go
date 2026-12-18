package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"errors"
	"fmt"
)

// ErrWebAuthnUnsupported 表示数据本身合法，但用了本实现不支持的特性：非 ES256 的公钥、非 none 的 attestation、authenticatorData 扩展。
// 调用方应把它当作“拒绝”，不要降级处理。
var ErrWebAuthnUnsupported = errors.New("remote: 不支持的 WebAuthn 特性")

// COSE 密钥参数标签（RFC 9052 / RFC 9053）与本实现唯一接受的取值。
const (
	coseLabelKty int64 = 1
	coseLabelKid int64 = 2
	coseLabelAlg int64 = 3
	coseLabelCrv int64 = -1
	coseLabelX   int64 = -2
	coseLabelY   int64 = -3

	coseKtyEC2   int64 = 2
	coseAlgES256 int64 = -7
	coseCrvP256  int64 = 1

	p256CoordBytes = 32
)

// ParseCOSEKeyES256 解析 COSE_Key 格式的 ES256（ECDSA P-256 + SHA-256）公钥，data 必须恰好是一个 COSE_Key。
//
// 要求 kty = 2（EC2）、alg = -7（ES256）、crv = 1（P-256），x 与 y 恰为 32 字节，且 (x, y) 在曲线上（经 ecdsa.ParseUncompressedPublicKey 校验，
// 拒绝无穷远点与不在曲线上的点）。标签只允许上述五个与可选的 kid（2）；其他标签（含 key_ops、Base IV）一律按不支持处理。
// 缺字段、类型不符、重复键、算法或曲线不符返回 [ErrWebAuthnMalformed] / [ErrWebAuthnUnsupported]，不存在“退化为空公钥”的路径。
func ParseCOSEKeyES256(data []byte) (*ecdsa.PublicKey, error) {
	if len(data) == 0 || len(data) > MaxPublicKeyBytes {
		return nil, fmt.Errorf("%w: COSE 公钥长度 %d，必须在 1 到 %d 之间", ErrWebAuthnMalformed, len(data), MaxPublicKeyBytes)
	}
	it, err := decodeCBOR(data)
	if err != nil {
		return nil, err
	}
	return coseKeyES256(it)
}

func coseKeyES256(it cborItem) (*ecdsa.PublicKey, error) {
	if it.kind != cborMap {
		return nil, fmt.Errorf("%w: COSE 公钥必须是 map", ErrWebAuthnMalformed)
	}
	for _, p := range it.m {
		if p.key.kind != cborInt {
			return nil, fmt.Errorf("%w: COSE 公钥的标签必须是整数", ErrWebAuthnMalformed)
		}
		switch p.key.i {
		case coseLabelKty, coseLabelKid, coseLabelAlg, coseLabelCrv, coseLabelX, coseLabelY:
		default:
			return nil, fmt.Errorf("%w: COSE 公钥含未知标签 %d", ErrWebAuthnUnsupported, p.key.i)
		}
	}
	for _, c := range []struct {
		label int64
		want  int64
		name  string
	}{
		{coseLabelKty, coseKtyEC2, "kty"},
		{coseLabelAlg, coseAlgES256, "alg"},
		{coseLabelCrv, coseCrvP256, "crv"},
	} {
		v, ok := it.get(intKey(c.label))
		if !ok || v.kind != cborInt {
			return nil, fmt.Errorf("%w: COSE 公钥缺少整数字段 %s", ErrWebAuthnMalformed, c.name)
		}
		if v.i != c.want {
			return nil, fmt.Errorf("%w: COSE 公钥的 %s = %d，只支持 %d", ErrWebAuthnUnsupported, c.name, v.i, c.want)
		}
	}
	x, err := coseCoord(it, coseLabelX, "x")
	if err != nil {
		return nil, err
	}
	y, err := coseCoord(it, coseLabelY, "y")
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 0, 1+2*p256CoordBytes)
	raw = append(raw, 0x04)
	raw = append(raw, x...)
	raw = append(raw, y...)
	// ParseUncompressedPublicKey 会校验点在曲线上且不是无穷远点（Go 1.26 起不再提倡直接构造 ecdsa.PublicKey 的 X / Y 字段）。
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
	if err != nil {
		return nil, fmt.Errorf("%w: COSE 公钥不是 P-256 曲线上的有效点", ErrWebAuthnMalformed)
	}
	return pub, nil
}

func coseCoord(it cborItem, label int64, name string) ([]byte, error) {
	v, ok := it.get(intKey(label))
	if !ok || v.kind != cborBytes {
		return nil, fmt.Errorf("%w: COSE 公钥缺少 byte string 字段 %s", ErrWebAuthnMalformed, name)
	}
	if len(v.b) != p256CoordBytes {
		return nil, fmt.Errorf("%w: COSE 公钥的 %s 长度 %d，必须是 %d", ErrWebAuthnMalformed, name, len(v.b), p256CoordBytes)
	}
	return v.b, nil
}
