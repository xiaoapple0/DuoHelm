package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// 本文件是探针自己的“发布方”：生成 Ed25519 密钥、写更新清单与签名、摆放制品，全部用标准库按文档化的文件格式实现
// （manifest.json / manifest.json.sig / 公钥文件，见 internal/update 与 duohelm-sign 的包注释），
// 不复用产品里的签名工具，所以“产品验签接受 / 拒绝”的结论独立于被测实现。
// 探针的镜像站不在发布物内置的更新源白名单里，所以“本地签名镜像站”是一个 --offline-dir 目录（不经网络，信任公钥由 --pubkey-file 给出）；
// 经网络的镜像（--manifest-url）只用来证明不在内置白名单里的更新源被拒绝（见 phases_update.go）。

const keyID = "probe-p8"

// signer 持有一对一次性的 Ed25519 密钥。私钥只在内存里，进程退出即销毁。
type signer struct {
	id   string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newSigner(id string) (*signer, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &signer{id: id, pub: pub, priv: priv}, nil
}

// pubFile 返回公钥文件内容：每行 "<key_id> <标准 Base64 的 32 字节公钥>"。
func (s *signer) pubFile() []byte {
	return []byte(s.id + " " + base64.StdEncoding.EncodeToString(s.pub) + "\n")
}

// sign 返回 manifest.json.sig 的字节：{"key_id": "...", "signature": "<标准 Base64 的 64 字节签名>"}，签名对象是清单的原样字节。
func (s *signer) sign(manifest []byte) []byte {
	sig := ed25519.Sign(s.priv, manifest)
	b, _ := json.Marshal(struct {
		KeyID     string `json:"key_id"`
		Signature string `json:"signature"`
	}{s.id, base64.StdEncoding.EncodeToString(sig)})
	return b
}

// artifactSpec 是清单里一个制品条目的内容。
type artifactSpec struct {
	File   string // 制品文件名（离线目录里的文件名，也是 url 的最后一段）
	SHA256 string
	Size   int64
	Format string // tar.gz 或 zip
}

type manifestSpec struct {
	Version     string
	MinFrom     string
	PublishedAt time.Time
	ExpiresAt   time.Time
	Artifact    artifactSpec
}

// buildManifest 生成 manifest.json 的字节。制品只有一条：本平台的 duohelm 组件、archive 渠道。
func buildManifest(m manifestSpec) ([]byte, error) {
	type art struct {
		OS        string `json:"os"`
		Arch      string `json:"arch"`
		Component string `json:"component"`
		Channel   string `json:"channel"`
		URL       string `json:"url"`
		SHA256    string `json:"sha256"`
		Size      int64  `json:"size"`
		Format    string `json:"format"`
	}
	doc := struct {
		SchemaVersion  int    `json:"schema_version"`
		Version        string `json:"version"`
		PublishedAt    string `json:"published_at"`
		ExpiresAt      string `json:"expires_at"`
		MinFromVersion string `json:"min_from_version"`
		Artifacts      []art  `json:"artifacts"`
	}{
		SchemaVersion: 1, Version: m.Version, MinFromVersion: m.MinFrom,
		PublishedAt: m.PublishedAt.UTC().Format(time.RFC3339), ExpiresAt: m.ExpiresAt.UTC().Format(time.RFC3339),
		Artifacts: []art{{
			OS: runtime.GOOS, Arch: runtime.GOARCH, Component: "duohelm", Channel: "archive",
			URL: "https://mirror.invalid/p8/" + m.Artifact.File, SHA256: m.Artifact.SHA256, Size: m.Artifact.Size, Format: m.Artifact.Format,
		}},
	}
	return json.MarshalIndent(doc, "", "  ")
}

// fileDigest 返回文件的 SHA-256（小写十六进制）与大小。
func fileDigest(path string) (sum string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// artifactFormat 由压缩包文件名得到清单里的 format。
func artifactFormat(path string) (string, error) {
	switch {
	case strings.HasSuffix(path, ".tar.gz"):
		return "tar.gz", nil
	case strings.HasSuffix(path, ".zip"):
		return "zip", nil
	}
	return "", fmt.Errorf("%s 不是 .tar.gz 或 .zip", filepath.Base(path))
}

// mirrorOptions 描述一个镜像目录的内容。篡改项在“签名之后”才应用，所以篡改后的文件仍带着原来的合法签名。
type mirrorOptions struct {
	Spec           manifestSpec
	Signer         *signer
	ArtifactSrc    string // 制品原件；复制（或硬链接）进镜像目录，文件名取 Spec.Artifact.File
	TamperBody     bool   // 翻转制品中间的 1 个字节（大小不变，清单里的 SHA-256 与签名保持不变）
	TamperManifest bool   // 签名后翻转清单里的 1 个字节
	TamperSig      bool   // 翻转签名里的 1 个 Base64 字符（保持 Base64 合法）
}

// writeMirror 在 dir（必须不存在）里写出 manifest.json、manifest.json.sig 与制品。
func writeMirror(dir string, o mirrorOptions) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	manifest, err := buildManifest(o.Spec)
	if err != nil {
		return err
	}
	sig := o.Signer.sign(manifest)
	if o.TamperManifest {
		manifest = flipByte(manifest, bytesIndexOf(manifest, `"version"`)+len(`"version": "`))
	}
	if o.TamperSig {
		sig = flipSigChar(sig)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json.sig"), sig, 0o644); err != nil {
		return err
	}
	dst := filepath.Join(dir, o.Spec.Artifact.File)
	if o.TamperBody {
		return copyTampered(o.ArtifactSrc, dst)
	}
	if err := os.Link(o.ArtifactSrc, dst); err == nil {
		return nil
	}
	return copyFile(o.ArtifactSrc, dst)
}

func bytesIndexOf(b []byte, sub string) int { return strings.Index(string(b), sub) }

// flipByte 返回把 b[i] 的最低位翻转后的副本（i 越界时翻转第 0 个字节）。
func flipByte(b []byte, i int) []byte {
	out := append([]byte(nil), b...)
	if i < 0 || i >= len(out) {
		i = 0
	}
	out[i] ^= 0x01
	return out
}

// flipSigChar 把签名 JSON 里 "signature" 值的第一个字符换成另一个合法的 Base64 字符，结果仍是规范的 64 字节 Base64。
func flipSigChar(sig []byte) []byte {
	s := string(sig)
	const marker = `"signature":"`
	i := strings.Index(s, marker)
	if i < 0 {
		return flipByte(sig, 0)
	}
	i += len(marker)
	c := s[i]
	repl := byte('B')
	if c == 'B' {
		repl = 'C'
	}
	return []byte(s[:i] + string(repl) + s[i+1:])
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// copyTampered 复制 src 到 dst，并翻转中间的 1 个字节。
func copyTampered(src, dst string) error {
	if err := copyFile(src, dst); err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	off := st.Size() / 2
	var b [1]byte
	if _, err := f.ReadAt(b[:], off); err != nil {
		return err
	}
	b[0] ^= 0x01
	_, err = f.WriteAt(b[:], off)
	return err
}
