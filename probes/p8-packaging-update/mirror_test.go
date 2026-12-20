package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testSpec(t *testing.T, art string) manifestSpec {
	t.Helper()
	sum, size, err := fileDigest(art)
	if err != nil {
		t.Fatal(err)
	}
	return manifestSpec{
		Version: "1.1.0", MinFrom: "1.0.0",
		PublishedAt: time.Unix(1_700_000_000, 0), ExpiresAt: time.Unix(1_800_000_000, 0),
		Artifact: artifactSpec{File: filepath.Base(art), SHA256: sum, Size: size, Format: "tar.gz"},
	}
}

// 用标准库独立验证探针的签名格式：签名对象是清单原样字节。
func verifyMirror(t *testing.T, dir string, pub ed25519.PublicKey) bool {
	t.Helper()
	mf, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	sb, err := os.ReadFile(filepath.Join(dir, "manifest.json.sig"))
	if err != nil {
		t.Fatal(err)
	}
	var sig struct {
		KeyID     string `json:"key_id"`
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(sb, &sig); err != nil {
		t.Fatalf("签名文件不是 JSON：%v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil || len(raw) != ed25519.SignatureSize {
		t.Fatalf("签名必须是规范的 64 字节标准 Base64：%v len=%d", err, len(raw))
	}
	return ed25519.Verify(pub, mf, raw)
}

func TestWriteMirrorSignatureAndTampering(t *testing.T) {
	root := t.TempDir()
	art := writeTarGz(t, root, "duohelm-1.1.0.tar.gz", []fileSpec{{Name: "pkg/duohelm", Body: strings.Repeat("payload", 100)}})
	s, err := newSigner(keyID)
	if err != nil {
		t.Fatal(err)
	}
	base := mirrorOptions{Spec: testSpec(t, art), Signer: s, ArtifactSrc: art}

	cases := []struct {
		name     string
		mut      func(*mirrorOptions)
		sigValid bool
		bodySame bool
	}{
		{"clean", func(*mirrorOptions) {}, true, true},
		{"tamper-body", func(o *mirrorOptions) { o.TamperBody = true }, true, false},
		{"tamper-manifest", func(o *mirrorOptions) { o.TamperManifest = true }, false, true},
		{"tamper-sig", func(o *mirrorOptions) { o.TamperSig = true }, false, true},
	}
	orig, err := os.ReadFile(art)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		o := base
		c.mut(&o)
		dir := filepath.Join(root, "m-"+c.name)
		if err := writeMirror(dir, o); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := verifyMirror(t, dir, s.pub); got != c.sigValid {
			t.Errorf("%s: 签名验证=%v，期望 %v", c.name, got, c.sigValid)
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.Base(art)))
		if err != nil {
			t.Fatal(err)
		}
		same := string(b) == string(orig)
		if same != c.bodySame || len(b) != len(orig) {
			t.Errorf("%s: 制品相同=%v（期望 %v），大小 %d/%d", c.name, same, c.bodySame, len(b), len(orig))
		}
	}
	// 篡改制品不得改动原件（镜像目录里是硬链接时尤其要注意）。
	after, _ := os.ReadFile(art)
	if string(after) != string(orig) {
		t.Fatal("篡改制品时改动了原件")
	}
	// 清单本身内容正确：版本、min_from、本平台条目。
	mf, _ := os.ReadFile(filepath.Join(root, "m-clean", "manifest.json"))
	var doc struct {
		Version   string `json:"version"`
		MinFrom   string `json:"min_from_version"`
		Artifacts []struct {
			Component, Channel, SHA256 string
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(mf, &doc); err != nil || doc.Version != "1.1.0" || doc.MinFrom != "1.0.0" ||
		len(doc.Artifacts) != 1 || doc.Artifacts[0].Component != "duohelm" || doc.Artifacts[0].Channel != "archive" ||
		doc.Artifacts[0].SHA256 != base.Spec.Artifact.SHA256 {
		t.Fatalf("清单内容不对：%+v %v", doc, err)
	}
	// 目录已存在时拒绝（不覆盖他人内容）。
	if err := writeMirror(filepath.Join(root, "m-clean"), base); err == nil {
		t.Error("目标目录已存在应报错")
	}
}

func TestPubFileFormat(t *testing.T) {
	s, err := newSigner("k1")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(string(s.pubFile()))
	if len(f) != 2 || f[0] != "k1" {
		t.Fatalf("公钥文件格式不对：%q", s.pubFile())
	}
	raw, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil || len(raw) != ed25519.PublicKeySize {
		t.Fatalf("公钥必须是 32 字节标准 Base64：%v %d", err, len(raw))
	}
}

func TestFlipHelpers(t *testing.T) {
	if got := flipByte([]byte{0x10, 0x20}, 1); got[0] != 0x10 || got[1] != 0x21 {
		t.Errorf("flipByte：%x", got)
	}
	in := []byte{1, 2}
	_ = flipByte(in, 0)
	if in[0] != 1 {
		t.Error("flipByte 不得改动输入")
	}
	if got := flipByte([]byte{1}, 99); got[0] != 0 {
		t.Errorf("越界应翻转第 0 个字节：%x", got)
	}
	for _, first := range []string{"A", "B"} {
		sig := []byte(`{"key_id":"k","signature":"` + first + `AAAA="}`)
		got := flipSigChar(sig)
		if string(got) == string(sig) || len(got) != len(sig) {
			t.Errorf("flipSigChar(%s) 没有改变签名或改变了长度：%s", first, got)
		}
		if !json.Valid(got) {
			t.Errorf("结果不是合法 JSON：%s", got)
		}
	}
}

func TestArtifactFormatAndDigest(t *testing.T) {
	for in, want := range map[string]string{"a.tar.gz": "tar.gz", "a.zip": "zip"} {
		if got, err := artifactFormat(in); err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
	if _, err := artifactFormat("a.7z"); err == nil || func() bool { _, e := artifactFormat("A.ZIP"); return e == nil }() {
		t.Error("不支持的后缀应报错")
	}
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, size, err := fileDigest(p)
	if err != nil || size != 3 || sum != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("%s %d %v", sum, size, err)
	}
}
