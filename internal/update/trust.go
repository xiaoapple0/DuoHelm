package update

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var keyIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var signatureKeys = map[string]map[string]bool{"": {"key_id": true, "signature": true}}

// ValidKeyID 报告 id 是否是合法的 key_id（1..64 个字符，首字符为字母或数字，其余为字母、数字、点、下划线、连字符）。
func ValidKeyID(id string) bool { return keyIDRe.MatchString(id) }

// Signature 是 manifest.json.sig 的内容：{"key_id": "...", "signature": "<标准 Base64 的 64 字节 Ed25519 签名>"}。
type Signature struct {
	KeyID string
	Sig   []byte
}

// MarshalSignature 生成 manifest.json.sig 的字节（供签名工具与测试使用）。
func MarshalSignature(keyID string, sig []byte) ([]byte, error) {
	if !ValidKeyID(keyID) {
		return nil, fmt.Errorf("key_id %q 不合法", keyID)
	}
	if len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("签名长度必须是 %d 字节，实际为 %d", ed25519.SignatureSize, len(sig))
	}
	return json.Marshal(struct {
		KeyID     string `json:"key_id"`
		Signature string `json:"signature"`
	}{keyID, base64.StdEncoding.EncodeToString(sig)})
}

// ParseSignature 严格解析 manifest.json.sig：键名逐字节匹配、无重复与多余键、key_id 合法，
// 签名必须是规范的标准 Base64（标准库解码器会静默忽略 \r 与 \n，所以解码后重新编码逐字节比对）且恰为 64 字节。
// 失败包装 [ErrInvalidSignature]。
func ParseSignature(raw []byte) (Signature, error) {
	s, err := parseSignature(raw)
	if err != nil {
		return Signature{}, fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	return s, nil
}

func parseSignature(raw []byte) (Signature, error) {
	if len(raw) > MaxManifestSize {
		return Signature{}, errors.New("签名文件过大")
	}
	if err := checkStrictKeys(raw, signatureKeys); err != nil {
		return Signature{}, err
	}
	var w struct {
		KeyID     *string `json:"key_id"`
		Signature *string `json:"signature"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return Signature{}, err
	}
	if w.KeyID == nil || w.Signature == nil {
		return Signature{}, errors.New("缺少 key_id 或 signature")
	}
	if !ValidKeyID(*w.KeyID) {
		return Signature{}, fmt.Errorf("key_id %q 不合法", *w.KeyID)
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(*w.Signature)
	if err != nil || base64.StdEncoding.EncodeToString(sig) != *w.Signature {
		return Signature{}, errors.New("signature 不是规范的标准 Base64")
	}
	if len(sig) != ed25519.SignatureSize {
		return Signature{}, fmt.Errorf("signature 解码后必须是 %d 字节，实际为 %d", ed25519.SignatureSize, len(sig))
	}
	return Signature{KeyID: *w.KeyID, Sig: sig}, nil
}

// TrustSet 是内置的多公钥信任集（key_id → 公钥），便于密钥轮换：新旧公钥可以同时在集合里。
// 创建后不可变，可并发使用。
type TrustSet struct {
	keys map[string]ed25519.PublicKey
}

// NewTrustSet 复制并校验公钥集合：不得为空，key_id 必须合法，公钥必须恰为 32 字节。
func NewTrustSet(keys map[string]ed25519.PublicKey) (*TrustSet, error) {
	if len(keys) == 0 {
		return nil, errors.New("信任集不得为空")
	}
	t := &TrustSet{keys: make(map[string]ed25519.PublicKey, len(keys))}
	for id, k := range keys {
		if !ValidKeyID(id) {
			return nil, fmt.Errorf("key_id %q 不合法", id)
		}
		if len(k) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("公钥 %q 长度必须是 %d 字节，实际为 %d", id, ed25519.PublicKeySize, len(k))
		}
		t.keys[id] = append(ed25519.PublicKey(nil), k...)
	}
	return t, nil
}

// ParsePublicKey 解析规范的标准 Base64 编码的 32 字节 Ed25519 公钥。
func ParsePublicKey(b64 string) (ed25519.PublicKey, error) {
	k, err := base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil || base64.StdEncoding.EncodeToString(k) != b64 {
		return nil, errors.New("公钥不是规范的标准 Base64")
	}
	if len(k) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("公钥解码后必须是 %d 字节，实际为 %d", ed25519.PublicKeySize, len(k))
	}
	return ed25519.PublicKey(k), nil
}

// KeyIDs 返回信任集里全部 key_id（升序）。
func (t *TrustSet) KeyIDs() []string {
	ids := make([]string, 0, len(t.keys))
	for id := range t.keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Verify 用 sigRaw 声明的 key_id 对应的公钥，对 manifestRaw 的原样字节验签，返回通过验签的 key_id。
// 大小超限、签名文件非法、key_id 不在信任集（[ErrUnknownKey]）、签名不匹配（[ErrBadSignature]）一律拒绝。
func (t *TrustSet) Verify(manifestRaw, sigRaw []byte) (string, error) {
	if len(manifestRaw) == 0 || len(manifestRaw) > MaxManifestSize {
		return "", fmt.Errorf("%w: 清单大小 %d 不在 1..%d 字节之间", ErrInvalidManifest, len(manifestRaw), MaxManifestSize)
	}
	sig, err := ParseSignature(sigRaw)
	if err != nil {
		return "", err
	}
	pub, ok := t.keys[sig.KeyID]
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownKey, sig.KeyID)
	}
	if !ed25519.Verify(pub, manifestRaw, sig.Sig) {
		return "", fmt.Errorf("%w: key_id %q", ErrBadSignature, sig.KeyID)
	}
	return sig.KeyID, nil
}

// ParsePublicKeys 解析公钥文件（duohelm-sign genkey 生成的 <key_id>.pub，可多个文件拼接以便密钥轮换）：
// 每个非空、非 # 注释的行是 "<key_id> <标准 Base64 的 32 字节公钥>"，key_id 合法且不得重复，至少要有一个公钥。
// 任何一行不合规整份文件拒绝，不做部分接受。
func ParsePublicKeys(data []byte) (map[string]ed25519.PublicKey, error) {
	keys := map[string]ed25519.PublicKey{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("第 %d 行应为 \"<key_id> <Base64 公钥>\"", n)
		}
		if !ValidKeyID(f[0]) {
			return nil, fmt.Errorf("第 %d 行的 key_id %q 不合法", n, f[0])
		}
		if _, dup := keys[f[0]]; dup {
			return nil, fmt.Errorf("第 %d 行的 key_id %q 重复", n, f[0])
		}
		pub, err := ParsePublicKey(f[1])
		if err != nil {
			return nil, fmt.Errorf("第 %d 行: %w", n, err)
		}
		keys[f[0]] = pub
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errors.New("没有任何公钥")
	}
	return keys, nil
}
