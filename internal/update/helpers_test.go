package update

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// testNow 是所有用例的固定“当前时间”，位于 validManifest 的有效期内。
var testNow = time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)

// testKey 由固定种子派生，用例结果可复现，不触碰系统随机源之外的任何状态。
func testKey(name string) (ed25519.PublicKey, ed25519.PrivateKey) {
	seed := sha256.Sum256([]byte("duohelm-update-test-" + name))
	priv := ed25519.NewKeyFromSeed(seed[:])
	return priv.Public().(ed25519.PublicKey), priv
}

const goodSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func artifactJSON(os, arch, comp, channel, format string) string {
	return fmt.Sprintf(`{"os":%q,"arch":%q,"component":%q,"channel":%q,"url":"http://127.0.0.1:8080/%s-%s-%s.%s","sha256":%q,"size":1234,"format":%q}`,
		os, arch, comp, channel, comp, os, arch, format, goodSHA, format)
}

// validManifest 返回一份合法清单：版本 1.2.0，要求当前版本至少 1.0.0，有效期 2027-01-01 .. 2027-02-01。
func validManifest() string {
	return `{
  "schema_version": 1,
  "version": "1.2.0",
  "published_at": "2027-01-01T00:00:00Z",
  "expires_at": "2027-02-01T00:00:00Z",
  "min_from_version": "1.0.0",
  "artifacts": [` + artifactJSON("linux", "amd64", "duohelm", "archive", "tar.gz") + `,` +
		artifactJSON("windows", "amd64", "duohelm", "nsis", "exe") + `]
}`
}

// signWith 用 name 对应的私钥以 keyID 对 manifest 签名，返回 manifest.json.sig 的字节。
func signWith(t testing.TB, name, keyID string, manifest []byte) []byte {
	t.Helper()
	_, priv := testKey(name)
	sig, err := MarshalSignature(keyID, ed25519.Sign(priv, manifest))
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func newVerifier(t testing.TB, now time.Time, keys ...string) *Verifier {
	t.Helper()
	m := map[string]ed25519.PublicKey{}
	for _, k := range keys {
		pub, _ := testKey(k)
		m[k] = pub
	}
	ts, err := NewTrustSet(m)
	if err != nil {
		t.Fatal(err)
	}
	return &Verifier{Trust: ts, Now: func() time.Time { return now }}
}

// signed 返回 manifest 与以 "release" 密钥签的签名。
func signed(t testing.TB, manifest string) ([]byte, []byte) {
	t.Helper()
	b := []byte(manifest)
	return b, signWith(t, "release", "release", b)
}

// mutateManifest 把合法清单解为通用 map、交给 f 改动后重新序列化。仅用于构造用例输入，被测代码不使用它。
func mutateManifest(t testing.TB, f func(m map[string]any)) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(validManifest()), &m); err != nil {
		t.Fatal(err)
	}
	f(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func replaceOnce(t testing.TB, s, old, repl string) string {
	t.Helper()
	if strings.Count(s, old) != 1 {
		t.Fatalf("测试输入里 %q 出现 %d 次，期望恰好 1 次", old, strings.Count(s, old))
	}
	return strings.Replace(s, old, repl, 1)
}
