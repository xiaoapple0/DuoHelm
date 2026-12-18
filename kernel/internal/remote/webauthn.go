package remote

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// WebAuthn 数据解析与验签原语（Issue #86 R2b-2a）。本文件全是纯函数：不读时钟、不访问存储、不写日志与审计，
// 挑战签发与过期、sign_count 规则、审计与授权令牌由 [Passkeys]（R2b-2b）负责。自研最小实现（门禁 WEBAUTHN_LIB 取推荐方案），只支持：
//
//   - attestation fmt = "none"（其他格式返回 [ErrWebAuthnUnsupported]；不验证 attestation 证书链）；
//   - 公钥算法 ES256（COSE alg -7，ECDSA P-256 + SHA-256，见 [ParseCOSEKeyES256]）；
//   - 不含扩展的 authenticatorData（ED 标志置位返回 [ErrWebAuthnUnsupported]，因为本实现没有为扩展数据准备的解码器，无法定位其边界）。
//
// 所有判定失败一律拒绝，不存在“解析失败视为通过”的路径；错误都带哨兵（[ErrWebAuthnMalformed]、[ErrWebAuthnUnsupported]、
// [ErrWebAuthnMismatch]、[ErrWebAuthnFlags]、[ErrWebAuthnSignature]），文案不回显输入内容。

var (
	// ErrWebAuthnMismatch 表示 rpIdHash、clientDataJSON 的 type / challenge / origin 与期望值不符。
	ErrWebAuthnMismatch = errors.New("remote: WebAuthn 数据与期望值不符")
	// ErrWebAuthnFlags 表示 authenticatorData 的标志位不满足要求（用户未在场 UP、要求 UV 而未验证、BS 置位但 BE 未置位）。
	ErrWebAuthnFlags = errors.New("remote: WebAuthn 标志位不满足要求")
	// ErrWebAuthnSignature 表示断言签名无效。
	ErrWebAuthnSignature = errors.New("remote: WebAuthn 签名无效")
)

const (
	// ClientDataTypeCreate 与 ClientDataTypeGet 是 clientDataJSON 的 type 取值（注册与断言）。
	ClientDataTypeCreate = "webauthn.create"
	ClientDataTypeGet    = "webauthn.get"

	// MaxClientDataBytes 是 clientDataJSON 的字节数上限；MaxAuthDataBytes 是 authenticatorData 的上限
	// （凭据 ID 最长 1023 字节 + 固定头 55 字节 + 一个 COSE 公钥，远小于它）；MaxSignatureBytes 是 DER 编码的 ECDSA P-256 签名上限。
	MaxClientDataBytes = 4 << 10
	MaxAuthDataBytes   = 2 << 10
	MaxSignatureBytes  = 72
	// MinChallengeBytes 是挑战的最小字节数（WebAuthn 要求至少 16 字节随机数）。
	MinChallengeBytes = 16
	// MaxCredentialIDBytes 是凭据 ID 原始字节数上限（WebAuthn 规定 1023）。
	MaxCredentialIDBytes = 1023

	authDataHeaderBytes = 37 // rpIdHash 32 + flags 1 + signCount 4
	aaguidBytes         = 16
)

// AuthFlags 是 authenticatorData 的标志字节。
type AuthFlags uint8

const (
	FlagUP AuthFlags = 0x01 // 用户在场
	FlagUV AuthFlags = 0x04 // 用户已验证（生物识别 / PIN）
	FlagBE AuthFlags = 0x08 // 凭据可备份（同步型 Passkey）
	FlagBS AuthFlags = 0x10 // 凭据当前已备份
	FlagAT AuthFlags = 0x40 // 含 attested credential data
	FlagED AuthFlags = 0x80 // 含扩展数据（本实现不支持）
)

// AttestedCredential 是注册时 authenticatorData 里的 attested credential data。CredID 与 PublicKeyCOSE 是复制出来的，可以持久化。
type AttestedCredential struct {
	AAGUID        [aaguidBytes]byte
	CredID        []byte
	PublicKeyCOSE []byte
	PublicKey     *ecdsa.PublicKey
}

// AuthData 是解析后的 authenticatorData。Attested 仅当 AT 标志置位时非 nil。
type AuthData struct {
	RPIDHash  [sha256.Size]byte
	Flags     AuthFlags
	SignCount uint32
	Attested  *AttestedCredential
}

// UserPresent 报告 UP 标志；UserVerified 报告 UV 标志。
func (a AuthData) UserPresent() bool  { return a.Flags&FlagUP != 0 }
func (a AuthData) UserVerified() bool { return a.Flags&FlagUV != 0 }

// BackupEligible 报告 BE 标志（同步型 Passkey 为真，此类凭据的 sign_count 通常恒为 0）。
func (a AuthData) BackupEligible() bool { return a.Flags&FlagBE != 0 }

// ParseAuthData 解析 authenticatorData。固定头 37 字节（rpIdHash、flags、大端 signCount）；AT 置位时其后必须是完整的
// attested credential data（AAGUID 16 字节、大端 2 字节凭据 ID 长度 1–1023、凭据 ID、ES256 的 COSE 公钥），并且恰好到数据末尾。
// AT 未置位时头之后不能有任何字节；ED 置位返回 [ErrWebAuthnUnsupported]。保留位（bit 1 与 bit 5）不影响本实现的任何判定，被忽略。
func ParseAuthData(data []byte) (AuthData, error) {
	var a AuthData
	if len(data) > MaxAuthDataBytes {
		return a, fmt.Errorf("%w: authenticatorData %d 字节超过上限 %d", ErrWebAuthnMalformed, len(data), MaxAuthDataBytes)
	}
	if len(data) < authDataHeaderBytes {
		return a, fmt.Errorf("%w: authenticatorData 只有 %d 字节，至少 %d", ErrWebAuthnMalformed, len(data), authDataHeaderBytes)
	}
	copy(a.RPIDHash[:], data[:sha256.Size])
	a.Flags = AuthFlags(data[32])
	a.SignCount = binary.BigEndian.Uint32(data[33:37])
	if a.Flags&FlagED != 0 {
		return AuthData{}, fmt.Errorf("%w: authenticatorData 含扩展数据", ErrWebAuthnUnsupported)
	}
	if a.Flags&FlagBS != 0 && a.Flags&FlagBE == 0 {
		return AuthData{}, fmt.Errorf("%w: BS 置位但 BE 未置位", ErrWebAuthnFlags)
	}
	rest := data[authDataHeaderBytes:]
	if a.Flags&FlagAT == 0 {
		if len(rest) != 0 {
			return AuthData{}, fmt.Errorf("%w: authenticatorData 在未置位 AT 时尾部有 %d 个多余字节", ErrWebAuthnMalformed, len(rest))
		}
		return a, nil
	}
	cred, err := parseAttestedCredential(rest)
	if err != nil {
		return AuthData{}, err
	}
	a.Attested = cred
	return a, nil
}

func parseAttestedCredential(rest []byte) (*AttestedCredential, error) {
	if len(rest) < aaguidBytes+2 {
		return nil, fmt.Errorf("%w: attested credential data 被截断", ErrWebAuthnMalformed)
	}
	c := &AttestedCredential{}
	copy(c.AAGUID[:], rest[:aaguidBytes])
	idLen := int(binary.BigEndian.Uint16(rest[aaguidBytes : aaguidBytes+2]))
	if idLen == 0 || idLen > MaxCredentialIDBytes {
		return nil, fmt.Errorf("%w: 凭据 ID 长度 %d，必须在 1 到 %d 之间", ErrWebAuthnMalformed, idLen, MaxCredentialIDBytes)
	}
	rest = rest[aaguidBytes+2:]
	if len(rest) < idLen {
		return nil, fmt.Errorf("%w: 凭据 ID 被截断", ErrWebAuthnMalformed)
	}
	c.CredID = bytes.Clone(rest[:idLen])
	rest = rest[idLen:]
	it, n, err := decodeCBORPrefix(rest)
	if err != nil {
		return nil, err
	}
	if n > MaxPublicKeyBytes {
		return nil, fmt.Errorf("%w: COSE 公钥 %d 字节超过上限 %d", ErrWebAuthnMalformed, n, MaxPublicKeyBytes)
	}
	if c.PublicKey, err = coseKeyES256(it); err != nil {
		return nil, err
	}
	if n != len(rest) {
		return nil, fmt.Errorf("%w: attested credential data 尾部有 %d 个多余字节", ErrWebAuthnMalformed, len(rest)-n)
	}
	c.PublicKeyCOSE = bytes.Clone(rest[:n])
	return c, nil
}

// CheckRPID 核对 rpIdHash 等于 SHA-256(rpID)。rpID 为空返回 [ErrInvalid]（调用方错误），不符返回 [ErrWebAuthnMismatch]。
func (a AuthData) CheckRPID(rpID string) error {
	if rpID == "" {
		return fmt.Errorf("%w: rpID 不能为空", ErrInvalid)
	}
	want := sha256.Sum256([]byte(rpID))
	if subtle.ConstantTimeCompare(a.RPIDHash[:], want[:]) != 1 {
		return fmt.Errorf("%w: rpIdHash 与 RP ID 不符", ErrWebAuthnMismatch)
	}
	return nil
}

// CheckFlags 要求 UP 置位；requireUV 为真时还要求 UV 置位。
func (a AuthData) CheckFlags(requireUV bool) error {
	if !a.UserPresent() {
		return fmt.Errorf("%w: 用户未在场（UP 未置位）", ErrWebAuthnFlags)
	}
	if requireUV && !a.UserVerified() {
		return fmt.Errorf("%w: 要求用户验证但 UV 未置位", ErrWebAuthnFlags)
	}
	return nil
}

// ParseAttestationObject 解析 attestation object 并返回其中的 authenticatorData：CBOR map 恰有 fmt、attStmt、authData 三个 text 键；fmt 必须是 "none"
// （否则 [ErrWebAuthnUnsupported]），attStmt 必须是空 map，authData 交给 [ParseAuthData]。
func ParseAttestationObject(data []byte) (AuthData, error) {
	it, err := decodeCBOR(data)
	if err != nil {
		return AuthData{}, err
	}
	if it.kind != cborMap || len(it.m) != 3 {
		return AuthData{}, fmt.Errorf("%w: attestation object 必须是恰有 fmt / attStmt / authData 三项的 map", ErrWebAuthnMalformed)
	}
	format, ok1 := it.get(textKey("fmt"))
	stmt, ok2 := it.get(textKey("attStmt"))
	auth, ok3 := it.get(textKey("authData"))
	if !ok1 || !ok2 || !ok3 || format.kind != cborText || stmt.kind != cborMap || auth.kind != cborBytes {
		return AuthData{}, fmt.Errorf("%w: attestation object 的字段缺失或类型不符", ErrWebAuthnMalformed)
	}
	if format.s != "none" {
		return AuthData{}, fmt.Errorf("%w: 只支持 attestation fmt = none", ErrWebAuthnUnsupported)
	}
	if len(stmt.m) != 0 {
		return AuthData{}, fmt.Errorf("%w: fmt = none 时 attStmt 必须为空", ErrWebAuthnMalformed)
	}
	return ParseAuthData(auth.b)
}

// VerifyClientData 校验 clientDataJSON：恰为一个 JSON 对象（无尾部内容）、键不重复（区分大小写）、type 等于 wantType、
// challenge（base64url 无填充，且必须是规范编码，不容忍换行与多余填充位）与 wantChallenge 相等、origin 与 wantOrigin 逐字节相同、
// crossOrigin 不为 true、没有 topOrigin。其他未知键被忽略（浏览器可能增加字段）。
// wantType 必须是 [ClientDataTypeCreate] 或 [ClientDataTypeGet]，wantChallenge 至少 [MinChallengeBytes] 字节，wantOrigin 非空，
// 否则返回 [ErrInvalid]（调用方错误，没有读取 raw）。
func VerifyClientData(raw []byte, wantType string, wantChallenge []byte, wantOrigin string) error {
	if wantType != ClientDataTypeCreate && wantType != ClientDataTypeGet {
		return fmt.Errorf("%w: 未知的 clientData type", ErrInvalid)
	}
	if len(wantChallenge) < MinChallengeBytes {
		return fmt.Errorf("%w: 挑战必须至少 %d 字节", ErrInvalid, MinChallengeBytes)
	}
	if wantOrigin == "" {
		return fmt.Errorf("%w: origin 不能为空", ErrInvalid)
	}
	cd, err := parseClientData(raw)
	if err != nil {
		return err
	}
	if cd.typ != wantType {
		return fmt.Errorf("%w: clientData type 不符", ErrWebAuthnMismatch)
	}
	got, err := base64.RawURLEncoding.DecodeString(cd.challenge)
	if err != nil || base64.RawURLEncoding.EncodeToString(got) != cd.challenge {
		return fmt.Errorf("%w: challenge 不是规范的 base64url（无填充）", ErrWebAuthnMalformed)
	}
	if subtle.ConstantTimeCompare(got, wantChallenge) != 1 {
		return fmt.Errorf("%w: challenge 不符", ErrWebAuthnMismatch)
	}
	if cd.origin != wantOrigin {
		return fmt.Errorf("%w: origin 不符", ErrWebAuthnMismatch)
	}
	if cd.crossOrigin {
		return fmt.Errorf("%w: 不接受 crossOrigin 请求", ErrWebAuthnMismatch)
	}
	if cd.hasTopOrigin {
		return fmt.Errorf("%w: 不接受带 topOrigin 的请求", ErrWebAuthnMismatch)
	}
	return nil
}

type clientData struct {
	typ, challenge, origin string
	crossOrigin            bool
	hasTopOrigin           bool
}

// parseClientData 用 json.Decoder 的 Token 流逐键扫描：encoding/json 的结构体解码对重复键取末值、键名不区分大小写，
// 这两点都会让“校验的值”与“浏览器实际签名的值”分叉，所以不用它。
func parseClientData(raw []byte) (clientData, error) {
	var cd clientData
	if len(raw) == 0 || len(raw) > MaxClientDataBytes {
		return cd, fmt.Errorf("%w: clientDataJSON 长度 %d，必须在 1 到 %d 之间", ErrWebAuthnMalformed, len(raw), MaxClientDataBytes)
	}
	bad := func(why string) (clientData, error) {
		return clientData{}, fmt.Errorf("%w: clientDataJSON %s", ErrWebAuthnMalformed, why)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return bad("不是 JSON 对象")
	}
	seen := map[string]bool{}
	have := map[string]bool{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return bad("无法解析")
		}
		key, ok := kt.(string)
		if !ok {
			return bad("无法解析")
		}
		if seen[key] {
			return bad("含重复键")
		}
		seen[key] = true
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return bad("无法解析")
		}
		switch key {
		case "type", "challenge", "origin":
			var s string
			if len(val) == 0 || val[0] != '"' || json.Unmarshal(val, &s) != nil {
				return bad("的 " + key + " 不是字符串")
			}
			have[key] = true
			switch key {
			case "type":
				cd.typ = s
			case "challenge":
				cd.challenge = s
			default:
				cd.origin = s
			}
		case "crossOrigin":
			switch string(val) {
			case "true":
				cd.crossOrigin = true
			case "false":
			default:
				return bad("的 crossOrigin 不是布尔值")
			}
		case "topOrigin":
			cd.hasTopOrigin = true
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return bad("无法解析")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return bad("尾部有多余内容")
	}
	if !have["type"] || !have["challenge"] || !have["origin"] {
		return bad("缺少 type / challenge / origin")
	}
	return cd, nil
}

// VerifyAssertionSignature 校验断言签名：被签名的消息是 authenticatorData || SHA-256(clientDataJSON)，签名是 DER 编码的
// ECDSA P-256 + SHA-256。pub 必须是 P-256 公钥；签名为空、超过 [MaxSignatureBytes] 或不是严格 DER 一律拒绝。
func VerifyAssertionSignature(pub *ecdsa.PublicKey, authData, clientDataJSON, sig []byte) error {
	if pub == nil || pub.Curve != elliptic.P256() {
		return fmt.Errorf("%w: 公钥不是 P-256 公钥", ErrInvalid)
	}
	if len(sig) == 0 || len(sig) > MaxSignatureBytes {
		return fmt.Errorf("%w: 签名长度 %d，必须在 1 到 %d 之间", ErrWebAuthnMalformed, len(sig), MaxSignatureBytes)
	}
	cdHash := sha256.Sum256(clientDataJSON)
	msg := make([]byte, 0, len(authData)+len(cdHash))
	msg = append(msg, authData...)
	msg = append(msg, cdHash[:]...)
	digest := sha256.Sum256(msg)
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		return ErrWebAuthnSignature
	}
	return nil
}

// AssertionInput 是 [VerifyAssertion] 的输入。PublicKeyCOSE 是注册时保存的 COSE 公钥；Challenge 是服务端为本次断言签发的原始挑战字节。
type AssertionInput struct {
	PublicKeyCOSE  []byte
	RPID           string
	Origin         string
	Challenge      []byte
	RequireUV      bool
	AuthData       []byte
	ClientDataJSON []byte
	Signature      []byte
}

// VerifyAssertion 依次校验 clientDataJSON（type = webauthn.get、challenge、origin）、authenticatorData（可解析、不含 attested
// credential data、rpIdHash、UP / UV）、签名，全部通过才返回解析后的 authenticatorData（调用方据其 SignCount 执行 sign_count 规则）。
// 本函数不判断挑战是否过期或被重放，也不处理 sign_count（由 [Passkeys] 负责）。
func VerifyAssertion(in AssertionInput) (AuthData, error) {
	if err := VerifyClientData(in.ClientDataJSON, ClientDataTypeGet, in.Challenge, in.Origin); err != nil {
		return AuthData{}, err
	}
	ad, err := ParseAuthData(in.AuthData)
	if err != nil {
		return AuthData{}, err
	}
	if ad.Attested != nil {
		return AuthData{}, fmt.Errorf("%w: 断言的 authenticatorData 不应含 attested credential data", ErrWebAuthnMalformed)
	}
	if err := ad.CheckRPID(in.RPID); err != nil {
		return AuthData{}, err
	}
	if err := ad.CheckFlags(in.RequireUV); err != nil {
		return AuthData{}, err
	}
	pub, err := ParseCOSEKeyES256(in.PublicKeyCOSE)
	if err != nil {
		return AuthData{}, err
	}
	if err := VerifyAssertionSignature(pub, in.AuthData, in.ClientDataJSON, in.Signature); err != nil {
		return AuthData{}, err
	}
	return ad, nil
}

// RegistrationInput 是 [VerifyRegistration] 的输入。
type RegistrationInput struct {
	RPID              string
	Origin            string
	Challenge         []byte
	RequireUV         bool
	AttestationObject []byte
	ClientDataJSON    []byte
}

// RegisteredCredential 是注册校验通过后可以持久化的凭据信息。CredID 是 base64url（无填充）编码，符合 [Store.RegisterPasskey]
// 的 cred_id 格式；PublicKeyCOSE 是认证器给出的原始 COSE_Key 字节。
type RegisteredCredential struct {
	CredID         string
	PublicKeyCOSE  []byte
	SignCount      uint32
	AAGUID         [aaguidBytes]byte
	UserVerified   bool
	BackupEligible bool
}

// VerifyRegistration 校验注册响应：clientDataJSON（type = webauthn.create、challenge、origin）、attestation object（fmt = none）、
// rpIdHash、UP / UV，并要求带有 attested credential data（ES256 公钥）。none attestation 没有签名可验。
func VerifyRegistration(in RegistrationInput) (RegisteredCredential, error) {
	if err := VerifyClientData(in.ClientDataJSON, ClientDataTypeCreate, in.Challenge, in.Origin); err != nil {
		return RegisteredCredential{}, err
	}
	ao, err := ParseAttestationObject(in.AttestationObject)
	if err != nil {
		return RegisteredCredential{}, err
	}
	ad := ao
	if ad.Attested == nil {
		return RegisteredCredential{}, fmt.Errorf("%w: 注册的 authenticatorData 缺少 attested credential data", ErrWebAuthnMalformed)
	}
	if err := ad.CheckRPID(in.RPID); err != nil {
		return RegisteredCredential{}, err
	}
	if err := ad.CheckFlags(in.RequireUV); err != nil {
		return RegisteredCredential{}, err
	}
	return RegisteredCredential{
		CredID:         base64.RawURLEncoding.EncodeToString(ad.Attested.CredID),
		PublicKeyCOSE:  ad.Attested.PublicKeyCOSE,
		SignCount:      ad.SignCount,
		AAGUID:         ad.Attested.AAGUID,
		UserVerified:   ad.UserVerified(),
		BackupEligible: ad.BackupEligible(),
	}, nil
}
