package remote

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestParseAuthDataAssertion(t *testing.T) {
	ad, err := ParseAuthData(buildAuthData("example.com", flagsUPUV|byte(FlagBE|FlagBS), 0x01020304, nil))
	if err != nil {
		t.Fatal(err)
	}
	if string(ad.RPIDHash[:]) != string(rpHash("example.com")) || ad.SignCount != 0x01020304 {
		t.Fatalf("解析结果不符: %+v", ad)
	}
	if !ad.UserPresent() || !ad.UserVerified() || !ad.BackupEligible() || ad.Attested != nil {
		t.Fatalf("标志位不符: %+v", ad)
	}
}

func TestParseAuthDataAttested(t *testing.T) {
	f := newWAFixture(t)
	aaguid := bytes.Repeat([]byte{0xAB}, 16)
	data := buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 7, buildAttested(aaguid, f.credID, f.cose))
	ad, err := ParseAuthData(data)
	if err != nil {
		t.Fatal(err)
	}
	c := ad.Attested
	if c == nil || !bytes.Equal(c.CredID, f.credID) || !bytes.Equal(c.PublicKeyCOSE, f.cose) || !bytes.Equal(c.AAGUID[:], aaguid) {
		t.Fatalf("attested credential data 不符: %+v", c)
	}
	if !c.PublicKey.Equal(&f.priv.PublicKey) {
		t.Fatal("公钥不符")
	}
	// 返回值是复制：改动输入不影响已解析结果。
	data[len(data)-1] ^= 0xff
	if !bytes.Equal(c.PublicKeyCOSE, f.cose) {
		t.Fatal("PublicKeyCOSE 应是复制而不是指向输入")
	}
}

func TestParseAuthDataRejects(t *testing.T) {
	f := newWAFixture(t)
	att := func(credID, cose []byte) []byte {
		return buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 1, buildAttested(f.aaguid, credID, cose))
	}
	longID := make([]byte, MaxCredentialIDBytes+1)
	bigAD := append(buildAuthData(f.rpID, flagsUPUV, 1, nil), make([]byte, MaxAuthDataBytes)...)
	cases := map[string]struct {
		in   []byte
		want error
	}{
		"空":                {nil, ErrWebAuthnMalformed},
		"头被截断（36 字节）":      {make([]byte, 36), ErrWebAuthnMalformed},
		"超长":               {bigAD, ErrWebAuthnMalformed},
		"未置位 AT 但有尾部":      {buildAuthData(f.rpID, flagsUPUV, 1, []byte{0}), ErrWebAuthnMalformed},
		"AT 置位但没有数据":       {buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 1, nil), ErrWebAuthnMalformed},
		"AT 数据缺 credID 长度": {buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 1, make([]byte, 17)), ErrWebAuthnMalformed},
		"凭据 ID 长度为 0":      {att(nil, f.cose), ErrWebAuthnMalformed},
		"凭据 ID 超过 1023":    {att(longID, f.cose), ErrWebAuthnMalformed},
		"凭据 ID 被截断":        {buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 1, append(buildAttested(f.aaguid, f.credID, nil)[:18], f.credID[:5]...)), ErrWebAuthnMalformed},
		"公钥缺失":             {att(f.credID, nil), ErrWebAuthnMalformed},
		"公钥被截断":            {att(f.credID, f.cose[:len(f.cose)-1]), ErrWebAuthnMalformed},
		"公钥后有多余字节":         {att(f.credID, append(append([]byte{}, f.cose...), 0)), ErrWebAuthnMalformed},
		"公钥是不定长 map":       {att(f.credID, append([]byte{0xbf}, f.cose[1:]...)), ErrWebAuthnMalformed},
		"公钥不是 ES256":       {att(f.credID, encMap(encInt(1), encInt(1), encInt(3), encInt(-8), encInt(-1), encInt(6), encInt(-2), encBytes(make([]byte, 32)))), ErrWebAuthnUnsupported},
		"ED 置位":            {buildAuthData(f.rpID, flagsUPUV|byte(FlagED), 1, encMap()), ErrWebAuthnUnsupported},
		"AT 与 ED 同时置位":     {buildAuthData(f.rpID, flagsUPUV|byte(FlagAT|FlagED), 1, buildAttested(f.aaguid, f.credID, f.cose)), ErrWebAuthnUnsupported},
		"BS 置位但 BE 未置位":    {buildAuthData(f.rpID, flagsUPUV|byte(FlagBS), 1, nil), ErrWebAuthnFlags},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseAuthData(c.in); !errors.Is(err, c.want) {
				t.Fatalf("err = %v，期望 %v", err, c.want)
			}
		})
	}
	// 真前缀逐一拒绝：截断绝不能被解成合法的 authenticatorData。
	full := att(f.credID, f.cose)
	for n := 0; n < len(full); n++ {
		if _, err := ParseAuthData(full[:n]); err == nil {
			t.Fatalf("截断到 %d/%d 字节不应通过", n, len(full))
		}
	}
}

func TestAuthDataCheckRPIDAndFlags(t *testing.T) {
	ad, err := ParseAuthData(buildAuthData("a.example.com", byte(FlagUP), 0, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := ad.CheckRPID("a.example.com"); err != nil {
		t.Fatalf("rpID 相同应通过: %v", err)
	}
	for _, other := range []string{"b.example.com", "A.example.com", "example.com", "a.example.com.", "a.example.com:8443"} {
		if err := ad.CheckRPID(other); !errors.Is(err, ErrWebAuthnMismatch) {
			t.Errorf("CheckRPID(%q) = %v，期望 ErrWebAuthnMismatch", other, err)
		}
	}
	if err := ad.CheckRPID(""); !errors.Is(err, ErrInvalid) {
		t.Errorf("空 rpID = %v，期望 ErrInvalid", err)
	}
	if err := ad.CheckFlags(false); err != nil {
		t.Errorf("UP 置位、不要求 UV 应通过: %v", err)
	}
	if err := ad.CheckFlags(true); !errors.Is(err, ErrWebAuthnFlags) {
		t.Errorf("要求 UV 而未置位 = %v", err)
	}
	noUP, err := ParseAuthData(buildAuthData("a.example.com", byte(FlagUV), 0, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := noUP.CheckFlags(false); !errors.Is(err, ErrWebAuthnFlags) {
		t.Errorf("UP 未置位 = %v", err)
	}
	if err := noUP.CheckFlags(true); !errors.Is(err, ErrWebAuthnFlags) {
		t.Errorf("UP 未置位（要求 UV）= %v", err)
	}
}

func TestParseAttestationObject(t *testing.T) {
	f := newWAFixture(t)
	good := f.registration(flagsUPUV, 5).AttestationObject
	ad, err := ParseAttestationObject(good)
	if err != nil || ad.Attested == nil || ad.SignCount != 5 {
		t.Fatalf("ParseAttestationObject = %+v, %v", ad, err)
	}
	authData := buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 1, buildAttested(f.aaguid, f.credID, f.cose))
	packedStmt := encMap(encText("alg"), encInt(-7), encText("sig"), encBytes([]byte{1, 2, 3}))
	cases := map[string]struct {
		in   []byte
		want error
	}{
		"fmt = packed":            {buildAttObj("packed", packedStmt, authData), ErrWebAuthnUnsupported},
		"fmt = tpm":               {buildAttObj("tpm", encMap(), authData), ErrWebAuthnUnsupported},
		"fmt = none 但 attStmt 非空": {buildAttObj("none", packedStmt, authData), ErrWebAuthnMalformed},
		"不是 map":                  {encBytes(authData), ErrWebAuthnMalformed},
		"缺少 authData":             {encMap(encText("fmt"), encText("none"), encText("attStmt"), encMap(), encText("x"), encInt(1)), ErrWebAuthnMalformed},
		"多出一项":                    {encMap(encText("fmt"), encText("none"), encText("attStmt"), encMap(), encText("authData"), encBytes(authData), encText("x"), encInt(1)), ErrWebAuthnMalformed},
		"authData 是 text":         {encMap(encText("fmt"), encText("none"), encText("attStmt"), encMap(), encText("authData"), encText("abc")), ErrWebAuthnMalformed},
		"fmt 是整数":                 {encMap(encText("fmt"), encInt(0), encText("attStmt"), encMap(), encText("authData"), encBytes(authData)), ErrWebAuthnMalformed},
		"attStmt 是 bytes":         {encMap(encText("fmt"), encText("none"), encText("attStmt"), encBytes(nil), encText("authData"), encBytes(authData)), ErrWebAuthnMalformed},
		"重复 fmt":                  {encMap(encText("fmt"), encText("none"), encText("fmt"), encText("packed"), encText("authData"), encBytes(authData)), ErrWebAuthnMalformed},
		"尾部多余字节":                  {append(append([]byte{}, good...), 0), ErrWebAuthnMalformed},
		"authData 内部畸形":           {buildAttObj("none", encMap(), authData[:40]), ErrWebAuthnMalformed},
		"超长":                      {encBytes(make([]byte, MaxCBORInputBytes)), ErrWebAuthnMalformed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseAttestationObject(c.in); !errors.Is(err, c.want) {
				t.Fatalf("err = %v，期望 %v", err, c.want)
			}
		})
	}
}

func TestVerifyClientData(t *testing.T) {
	ch := bytes.Repeat([]byte{0x11}, 32)
	enc := base64.RawURLEncoding.EncodeToString(ch)
	const origin = "https://h.example.ts.net"
	ok := func(typ string) []byte {
		return []byte(`{"type":"` + typ + `","challenge":"` + enc + `","origin":"` + origin + `","crossOrigin":false,"other_keys_can_be_added_here":"x"}`)
	}
	if err := VerifyClientData(ok(ClientDataTypeGet), ClientDataTypeGet, ch, origin); err != nil {
		t.Fatalf("合法 clientDataJSON 应通过: %v", err)
	}
	if err := VerifyClientData(ok(ClientDataTypeCreate), ClientDataTypeCreate, ch, origin); err != nil {
		t.Fatalf("合法注册 clientDataJSON 应通过: %v", err)
	}
	mk := func(s string) []byte { return []byte(s) }
	pre := `{"type":"webauthn.get","challenge":"` + enc + `","origin":"` + origin + `"`
	mismatch := map[string][]byte{
		"type 是注册":       ok(ClientDataTypeCreate),
		"type 不同大小写":     mk(strings.Replace(string(ok(ClientDataTypeGet)), "webauthn.get", "WebAuthn.get", 1)),
		"challenge 不同":   mk(`{"type":"webauthn.get","challenge":"` + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x12}, 32)) + `","origin":"` + origin + `"}`),
		"challenge 是前缀":  mk(`{"type":"webauthn.get","challenge":"` + enc[:20] + `","origin":"` + origin + `"}`),
		"origin 不同":      mk(`{"type":"webauthn.get","challenge":"` + enc + `","origin":"https://evil.example"}`),
		"origin 带尾斜杠":    mk(`{"type":"webauthn.get","challenge":"` + enc + `","origin":"` + origin + `/"}`),
		"origin 降级 http": mk(`{"type":"webauthn.get","challenge":"` + enc + `","origin":"http://h.example.ts.net"}`),
		"origin 大小写不同":   mk(`{"type":"webauthn.get","challenge":"` + enc + `","origin":"https://H.example.ts.net"}`),
		"crossOrigin 为真": mk(pre + `,"crossOrigin":true}`),
		"带 topOrigin":    mk(pre + `,"crossOrigin":false,"topOrigin":"https://x"}`),
	}
	for name, in := range mismatch {
		t.Run("mismatch/"+name, func(t *testing.T) {
			if err := VerifyClientData(in, ClientDataTypeGet, ch, origin); !errors.Is(err, ErrWebAuthnMismatch) {
				t.Fatalf("err = %v，期望 ErrWebAuthnMismatch", err)
			}
		})
	}
	malformed := map[string][]byte{
		"空":                    nil,
		"不是 JSON":              mk("not json"),
		"JSON 数组":              mk(`[]`),
		"JSON 字符串":             mk(`"x"`),
		"null":                 mk(`null`),
		"截断":                   mk(pre),
		"缺 type":               mk(`{"challenge":"` + enc + `","origin":"` + origin + `"}`),
		"缺 challenge":          mk(`{"type":"webauthn.get","origin":"` + origin + `"}`),
		"缺 origin":             mk(`{"type":"webauthn.get","challenge":"` + enc + `"}`),
		"键名大小写不同视为缺失":          mk(`{"Type":"webauthn.get","challenge":"` + enc + `","origin":"` + origin + `"}`),
		"type 是 null":          mk(`{"type":null,"challenge":"` + enc + `","origin":"` + origin + `"}`),
		"origin 是数字":           mk(`{"type":"webauthn.get","challenge":"` + enc + `","origin":1}`),
		"challenge 是数组":        mk(`{"type":"webauthn.get","challenge":["a"],"origin":"` + origin + `"}`),
		"重复 origin":            mk(pre + `,"origin":"https://evil.example"}`),
		"重复 type":              mk(`{"type":"webauthn.create","type":"webauthn.get","challenge":"` + enc + `","origin":"` + origin + `"}`),
		"重复未知键":                mk(pre + `,"x":1,"x":2}`),
		"尾部多余的 }":              mk(pre + `}}`),
		"尾部第二个对象":              mk(pre + `}{}`),
		"尾部垃圾":                 mk(pre + `}x`),
		"crossOrigin 不是布尔":     mk(pre + `,"crossOrigin":"false"}`),
		"challenge 含换行":        mk(`{"type":"webauthn.get","challenge":"` + enc[:10] + `\n` + enc[10:] + `","origin":"` + origin + `"}`),
		"challenge 含回车":        mk(`{"type":"webauthn.get","challenge":"` + enc[:10] + `\r` + enc[10:] + `","origin":"` + origin + `"}`),
		"challenge 带填充":        mk(`{"type":"webauthn.get","challenge":"` + enc + `=","origin":"` + origin + `"}`),
		"challenge 是标准 base64": mk(`{"type":"webauthn.get","challenge":"+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/+/","origin":"` + origin + `"}`),
		"challenge 末位非规范":      mk(`{"type":"webauthn.get","challenge":"` + enc[:len(enc)-1] + `B","origin":"` + origin + `"}`),
		"超长":                   mk(pre + `,"x":"` + strings.Repeat("a", MaxClientDataBytes) + `"}`),
	}
	for name, in := range malformed {
		t.Run("malformed/"+name, func(t *testing.T) {
			if err := VerifyClientData(in, ClientDataTypeGet, ch, origin); !errors.Is(err, ErrWebAuthnMalformed) {
				t.Fatalf("err = %v，期望 ErrWebAuthnMalformed", err)
			}
		})
	}
	// 调用方错误。
	valid := ok(ClientDataTypeGet)
	for name, fn := range map[string]func() error{
		"未知 type":  func() error { return VerifyClientData(valid, "webauthn.x", ch, origin) },
		"挑战太短":     func() error { return VerifyClientData(valid, ClientDataTypeGet, ch[:15], origin) },
		"空挑战":      func() error { return VerifyClientData(valid, ClientDataTypeGet, nil, origin) },
		"空 origin": func() error { return VerifyClientData(valid, ClientDataTypeGet, ch, "") },
	} {
		if err := fn(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v，期望 ErrInvalid", name, err)
		}
	}
}

func TestVerifyAssertionSignatureValidAndTampered(t *testing.T) {
	f := newWAFixture(t)
	in := f.assertion(flagsUPUV, 3)
	if err := VerifyAssertionSignature(&f.priv.PublicKey, in.AuthData, in.ClientDataJSON, in.Signature); err != nil {
		t.Fatalf("合法签名应通过: %v", err)
	}
	flip := func(b []byte, i int) []byte { c := bytes.Clone(b); c[i] ^= 0x01; return c }
	for i := range in.Signature {
		if err := VerifyAssertionSignature(&f.priv.PublicKey, in.AuthData, in.ClientDataJSON, flip(in.Signature, i)); err == nil {
			t.Fatalf("签名第 %d 字节被篡改后仍通过", i)
		}
	}
	for i := range in.AuthData {
		if err := VerifyAssertionSignature(&f.priv.PublicKey, flip(in.AuthData, i), in.ClientDataJSON, in.Signature); !errors.Is(err, ErrWebAuthnSignature) {
			t.Fatalf("authenticatorData 第 %d 字节被篡改: err = %v", i, err)
		}
	}
	for i := range in.ClientDataJSON {
		if err := VerifyAssertionSignature(&f.priv.PublicKey, in.AuthData, flip(in.ClientDataJSON, i), in.Signature); !errors.Is(err, ErrWebAuthnSignature) {
			t.Fatalf("clientDataJSON 第 %d 字节被篡改: err = %v", i, err)
		}
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyAssertionSignature(&other.PublicKey, in.AuthData, in.ClientDataJSON, in.Signature); !errors.Is(err, ErrWebAuthnSignature) {
		t.Fatalf("他人公钥 err = %v", err)
	}
	// 签名编码畸形：空、超长、尾部多余字节、被截断、原始 r||s（非 DER）。
	for name, sig := range map[string][]byte{
		"空":       nil,
		"超长":      make([]byte, MaxSignatureBytes+1),
		"尾部多余字节":  append(bytes.Clone(in.Signature), 0),
		"截断":      in.Signature[:len(in.Signature)-1],
		"原始 r||s": make([]byte, 64),
	} {
		err := VerifyAssertionSignature(&f.priv.PublicKey, in.AuthData, in.ClientDataJSON, sig)
		if err == nil {
			t.Errorf("%s: 不应通过", name)
		}
	}
	if err := VerifyAssertionSignature(nil, in.AuthData, in.ClientDataJSON, in.Signature); !errors.Is(err, ErrInvalid) {
		t.Errorf("nil 公钥 err = %v", err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyAssertionSignature(&p384.PublicKey, in.AuthData, in.ClientDataJSON, in.Signature); !errors.Is(err, ErrInvalid) {
		t.Errorf("P-384 公钥 err = %v", err)
	}
}

func TestVerifyAssertion(t *testing.T) {
	f := newWAFixture(t)
	ok := f.assertion(flagsUPUV, 9)
	ad, err := VerifyAssertion(ok)
	if err != nil {
		t.Fatalf("合法断言应通过: %v", err)
	}
	if ad.SignCount != 9 || !ad.UserVerified() {
		t.Fatalf("返回的 authenticatorData 不符: %+v", ad)
	}
	// 同步型 Passkey 的 sign_count = 0 同样通过本层（计数规则属 R2b-2b）。
	if _, err := VerifyAssertion(f.assertion(flagsUPUV|byte(FlagBE|FlagBS), 0)); err != nil {
		t.Fatalf("sign_count = 0 的断言应通过本层: %v", err)
	}
	resign := func(in AssertionInput) AssertionInput {
		in.Signature = f.sign(in.AuthData, in.ClientDataJSON)
		return in
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		mut  func(in *AssertionInput)
		want error
	}{
		"rpIdHash 不符（正确签名）": {func(in *AssertionInput) {
			in.AuthData = buildAuthData("evil.example", flagsUPUV, 9, nil)
			*in = resign(*in)
		}, ErrWebAuthnMismatch},
		"RPID 参数不同": {func(in *AssertionInput) { in.RPID = "other.example" }, ErrWebAuthnMismatch},
		"UP 未置位（正确签名）": {func(in *AssertionInput) {
			in.AuthData = buildAuthData(f.rpID, byte(FlagUV), 9, nil)
			*in = resign(*in)
		}, ErrWebAuthnFlags},
		"要求 UV 而未置位（正确签名）": {func(in *AssertionInput) {
			in.AuthData = buildAuthData(f.rpID, byte(FlagUP), 9, nil)
			*in = resign(*in)
		}, ErrWebAuthnFlags},
		"断言里带 attested data（正确签名）": {func(in *AssertionInput) {
			in.AuthData = buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 9, buildAttested(f.aaguid, f.credID, f.cose))
			*in = resign(*in)
		}, ErrWebAuthnMalformed},
		"type 是注册（正确签名）": {func(in *AssertionInput) {
			in.ClientDataJSON = buildClientData(ClientDataTypeCreate, f.challenge, f.origin)
			*in = resign(*in)
		}, ErrWebAuthnMismatch},
		"挑战不符（正确签名）": {func(in *AssertionInput) {
			in.ClientDataJSON = buildClientData(ClientDataTypeGet, bytes.Repeat([]byte{9}, 32), f.origin)
			*in = resign(*in)
		}, ErrWebAuthnMismatch},
		"origin 不符（正确签名）": {func(in *AssertionInput) {
			in.ClientDataJSON = buildClientData(ClientDataTypeGet, f.challenge, "https://evil.example")
			*in = resign(*in)
		}, ErrWebAuthnMismatch},
		"签名被篡改":                 {func(in *AssertionInput) { in.Signature = bytes.Clone(in.Signature); in.Signature[10] ^= 1 }, ErrWebAuthnSignature},
		"他人密钥签名":                {func(in *AssertionInput) { in.PublicKeyCOSE = coseKeyBytes(&other.PublicKey) }, ErrWebAuthnSignature},
		"签名为空":                  {func(in *AssertionInput) { in.Signature = nil }, ErrWebAuthnMalformed},
		"公钥为空":                  {func(in *AssertionInput) { in.PublicKeyCOSE = nil }, ErrWebAuthnMalformed},
		"authenticatorData 被截断": {func(in *AssertionInput) { in.AuthData = in.AuthData[:20] }, ErrWebAuthnMalformed},
		"clientDataJSON 被截断":    {func(in *AssertionInput) { in.ClientDataJSON = in.ClientDataJSON[:10] }, ErrWebAuthnMalformed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			in := f.assertion(flagsUPUV, 9)
			c.mut(&in)
			if _, err := VerifyAssertion(in); !errors.Is(err, c.want) {
				t.Fatalf("err = %v，期望 %v", err, c.want)
			}
		})
	}
	// 不要求 UV 时，UP 置位即可。
	in := f.assertion(byte(FlagUP), 1)
	in.RequireUV = false
	if _, err := VerifyAssertion(in); err != nil {
		t.Fatalf("不要求 UV 时仅 UP 应通过: %v", err)
	}
}

func TestVerifyRegistration(t *testing.T) {
	f := newWAFixture(t)
	in := f.registration(flagsUPUV|byte(FlagBE|FlagBS), 0)
	got, err := VerifyRegistration(in)
	if err != nil {
		t.Fatalf("合法注册应通过: %v", err)
	}
	if got.CredID != base64.RawURLEncoding.EncodeToString(f.credID) || !bytes.Equal(got.PublicKeyCOSE, f.cose) ||
		got.SignCount != 0 || !got.UserVerified || !got.BackupEligible {
		t.Fatalf("注册结果不符: %+v", got)
	}
	// 结果能直接用于 Store.RegisterPasskey 的字段校验与后续断言。
	if err := validateCredID(got.CredID); err != nil {
		t.Fatalf("CredID 不符合存储格式: %v", err)
	}
	if _, err := ParseCOSEKeyES256(got.PublicKeyCOSE); err != nil {
		t.Fatalf("保存的公钥应能再次解析: %v", err)
	}
	cases := map[string]struct {
		mut  func(in *RegistrationInput)
		want error
	}{
		"rpIdHash 不符": {func(in *RegistrationInput) { in.RPID = "other.example" }, ErrWebAuthnMismatch},
		"UP 未置位": {func(in *RegistrationInput) {
			in.AttestationObject = buildAttObj("none", encMap(), buildAuthData(f.rpID, byte(FlagUV|FlagAT), 0, buildAttested(f.aaguid, f.credID, f.cose)))
		}, ErrWebAuthnFlags},
		"要求 UV 而未置位": {func(in *RegistrationInput) {
			in.AttestationObject = buildAttObj("none", encMap(), buildAuthData(f.rpID, byte(FlagUP|FlagAT), 0, buildAttested(f.aaguid, f.credID, f.cose)))
		}, ErrWebAuthnFlags},
		"缺少 attested data": {func(in *RegistrationInput) {
			in.AttestationObject = buildAttObj("none", encMap(), buildAuthData(f.rpID, flagsUPUV, 0, nil))
		}, ErrWebAuthnMalformed},
		"fmt = packed": {func(in *RegistrationInput) {
			in.AttestationObject = buildAttObj("packed", encMap(), buildAuthData(f.rpID, flagsUPUV|byte(FlagAT), 0, buildAttested(f.aaguid, f.credID, f.cose)))
		}, ErrWebAuthnUnsupported},
		"type 是断言": {func(in *RegistrationInput) {
			in.ClientDataJSON = buildClientData(ClientDataTypeGet, f.challenge, f.origin)
		}, ErrWebAuthnMismatch},
		"挑战不符": {func(in *RegistrationInput) {
			in.ClientDataJSON = buildClientData(ClientDataTypeCreate, bytes.Repeat([]byte{7}, 32), f.origin)
		}, ErrWebAuthnMismatch},
		"origin 不符":              {func(in *RegistrationInput) { in.Origin = "https://evil.example" }, ErrWebAuthnMismatch},
		"attestation object 被截断": {func(in *RegistrationInput) { in.AttestationObject = in.AttestationObject[:30] }, ErrWebAuthnMalformed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			in := f.registration(flagsUPUV, 0)
			c.mut(&in)
			if _, err := VerifyRegistration(in); !errors.Is(err, c.want) {
				t.Fatalf("err = %v，期望 %v", err, c.want)
			}
		})
	}
	noUV := f.registration(byte(FlagUP), 0)
	noUV.RequireUV = false
	if _, err := VerifyRegistration(noUV); err != nil {
		t.Fatalf("不要求 UV 时仅 UP 应通过: %v", err)
	}
}

// 注册得到的公钥字节必须能直接用于之后的断言：覆盖“注册 → 存储 → 断言”两端口径一致。
func TestRegistrationKeyVerifiesLaterAssertion(t *testing.T) {
	f := newWAFixture(t)
	reg, err := VerifyRegistration(f.registration(flagsUPUV, 0))
	if err != nil {
		t.Fatal(err)
	}
	in := f.assertion(flagsUPUV, 1)
	in.PublicKeyCOSE = reg.PublicKeyCOSE
	if _, err := VerifyAssertion(in); err != nil {
		t.Fatalf("用注册保存的公钥验证断言: %v", err)
	}
}

func TestWebAuthnErrorsDoNotEchoInput(t *testing.T) {
	f := newWAFixture(t)
	marker := "ECHO-MARKER-9f3a"
	in := f.assertion(flagsUPUV, 1)
	in.ClientDataJSON = []byte(`{"type":"` + marker + `","challenge":"x","origin":"` + marker + `"}`)
	_, err := VerifyAssertion(in)
	if err == nil || strings.Contains(err.Error(), marker) {
		t.Fatalf("err = %v：应报错且不回显 clientDataJSON 内容", err)
	}
}
