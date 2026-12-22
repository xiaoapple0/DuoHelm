package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 本文件覆盖 Issue #87 P8.2c 给 internal/update 新增的能力：离线下载（Downloader.LocalDir）、小文件下载（FetchBytes）、
// RootCAs 与 ParsePublicKeys。口径与网络下载一致：同一套 size / SHA-256 / 上限与失败清理。

func TestOfflineFileName(t *testing.T) {
	ok := map[string]string{
		"https://mirror.example/a/duohelm-1.2.3.tar.gz":        "duohelm-1.2.3.tar.gz",
		"https://mirror.example/duohelm.tar.gz?token=abc#frag": "duohelm.tar.gz",
		"https://127.0.0.1:9/x":                                "x",
	}
	for in, want := range ok {
		got, err := OfflineFileName(in)
		if err != nil || got != want {
			t.Errorf("OfflineFileName(%q) = %q, %v，期望 %q", in, got, err, want)
		}
	}
	bad := []string{
		"", "https://h", "https://h/", "https://h/a/", "https://h/..", "https://h/a/..", "https://h/.",
		"https://h/a%5Cb", "https://h/a%2Fb/..", "https://h/C:", "https://h/a%00b", "https://h/a%0Ab", "https://h/%7F", "://bad",
	}
	for _, in := range bad {
		if got, err := OfflineFileName(in); !errors.Is(err, ErrOfflineArtifact) {
			t.Errorf("OfflineFileName(%q) = %q, %v，应拒绝并返回 ErrOfflineArtifact", in, got, err)
		}
	}
}

func offlineDownloader(t *testing.T, body []byte, name string) (*Downloader, Artifact, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	art := Artifact{OS: "linux", Arch: "amd64", Component: "duohelm", Channel: ChannelArchive,
		URL: "https://mirror.example/" + name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body)), Format: "tar.gz"}
	return &Downloader{LocalDir: dir}, art, dir
}

func TestOfflineDownloadSuccessDoesNotUseNetwork(t *testing.T) {
	d, art, _ := offlineDownloader(t, payload, "duohelm.tar.gz")
	// 白名单为空：若误走网络会得到 egress.ErrNotAllowed。
	stage := t.TempDir()
	got, err := d.Download(context.Background(), art, stage)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(got.Path)
	if err != nil || !bytes.Equal(b, payload) || got.SHA256 != art.SHA256 || got.Size != int64(len(payload)) {
		t.Fatalf("暂存内容不符: err=%v size=%d", err, got.Size)
	}
	if n := entries(t, stage); len(n) != 1 {
		t.Fatalf("暂存目录应只有一个文件: %v", n)
	}
}

func TestOfflineDownloadRejectsTamperedAndCleans(t *testing.T) {
	d, art, dir := offlineDownloader(t, payload, "duohelm.tar.gz")
	tampered := append([]byte(nil), payload...)
	tampered[len(tampered)/2] ^= 0xff
	if err := os.WriteFile(filepath.Join(dir, "duohelm.tar.gz"), tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if _, err := d.Download(context.Background(), art, stage); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("应返回 ErrChecksumMismatch，实际 %v", err)
	}
	if n := entries(t, stage); len(n) != 0 {
		t.Fatalf("失败后暂存目录残留 %v", n)
	}
}

// 离线模式同样遵守 ctx：已取消时即使文件完整且摘要正确也不返回成功，偏短时不误报 ErrSizeMismatch。
func TestOfflineDownloadHonorsCanceledCtx(t *testing.T) {
	for _, n := range []int{len(payload), 1024} {
		d, art, dir := offlineDownloader(t, payload, "duohelm.tar.gz")
		if err := os.WriteFile(filepath.Join(dir, "duohelm.tar.gz"), payload[:n], 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		stage := t.TempDir()
		if got, err := d.Download(ctx, art, stage); got != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("文件 %d 字节: Download = %v, %v；期望 context.Canceled", n, got, err)
		}
		if left := entries(t, stage); len(left) != 0 {
			t.Errorf("文件 %d 字节: 暂存目录残留 %v", n, left)
		}
	}
}

func TestOfflineDownloadSizeAndLimit(t *testing.T) {
	d, art, dir := offlineDownloader(t, payload, "duohelm.tar.gz")
	// 文件比声明的短：ErrSizeMismatch。
	if err := os.WriteFile(filepath.Join(dir, "duohelm.tar.gz"), payload[:len(payload)-1], 0o644); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if _, err := d.Download(context.Background(), art, stage); !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("短文件应返回 ErrSizeMismatch，实际 %v", err)
	}
	// 文件比声明的长：读取在上限处中止，ErrDownloadTooLarge。
	if err := os.WriteFile(filepath.Join(dir, "duohelm.tar.gz"), append(append([]byte(nil), payload...), 'x'), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Download(context.Background(), art, stage); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("长文件应返回 ErrDownloadTooLarge，实际 %v", err)
	}
	// MaxBytes 小于声明大小：不读文件直接拒绝。
	d.MaxBytes = int64(len(payload)) - 1
	if _, err := d.Download(context.Background(), art, stage); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("MaxBytes 过小应返回 ErrDownloadTooLarge，实际 %v", err)
	}
	if n := entries(t, stage); len(n) != 0 {
		t.Fatalf("残留 %v", n)
	}
}

func TestOfflineDownloadRejectsUnusableFiles(t *testing.T) {
	d, art, dir := offlineDownloader(t, payload, "duohelm.tar.gz")
	stage := t.TempDir()
	// 缺文件。
	missing := art
	missing.URL = "https://mirror.example/nope.tar.gz"
	if _, err := d.Download(context.Background(), missing, stage); !errors.Is(err, ErrOfflineArtifact) {
		t.Fatalf("缺文件应返回 ErrOfflineArtifact，实际 %v", err)
	}
	// 目录冒充文件。
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	asDir := art
	asDir.URL = "https://mirror.example/adir"
	if _, err := d.Download(context.Background(), asDir, stage); !errors.Is(err, ErrOfflineArtifact) {
		t.Fatalf("目录应返回 ErrOfflineArtifact，实际 %v", err)
	}
	// 符号链接（内容正确也拒绝）；Windows 创建符号链接常需特权，不可用时跳过这一小段。
	if err := os.Symlink(filepath.Join(dir, "duohelm.tar.gz"), filepath.Join(dir, "link.tar.gz")); err == nil {
		link := art
		link.URL = "https://mirror.example/link.tar.gz"
		if _, err := d.Download(context.Background(), link, stage); !errors.Is(err, ErrOfflineArtifact) {
			t.Fatalf("符号链接应返回 ErrOfflineArtifact，实际 %v", err)
		}
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	// 离线目录本身不存在 / 不是目录。
	for _, bad := range []string{filepath.Join(dir, "absent"), filepath.Join(dir, "duohelm.tar.gz")} {
		dd := &Downloader{LocalDir: bad}
		if _, err := dd.Download(context.Background(), art, stage); !errors.Is(err, ErrOfflineArtifact) {
			t.Fatalf("离线目录 %q 非法应返回 ErrOfflineArtifact，实际 %v", bad, err)
		}
	}
	if n := entries(t, stage); len(n) != 0 {
		t.Fatalf("残留 %v", n)
	}
}

func TestFetchBytes(t *testing.T) {
	small := []byte("manifest-bytes")
	m := newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write(small)
		case "/big":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 1000))
		case "/chunked":
			f := w.(http.Flusher)
			for i := 0; i < 10; i++ {
				_, _ = w.Write(bytes.Repeat([]byte("y"), 100))
				f.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	d := m.downloader()
	ctx := context.Background()
	got, err := d.FetchBytes(ctx, m.srv.URL+"/ok", 1024)
	if err != nil || !bytes.Equal(got, small) {
		t.Fatalf("got=%q err=%v", got, err)
	}
	// 恰好等于上限放行，多一个字节拒绝。
	if _, err := d.FetchBytes(ctx, m.srv.URL+"/ok", int64(len(small))); err != nil {
		t.Fatalf("恰好等于上限应放行: %v", err)
	}
	if _, err := d.FetchBytes(ctx, m.srv.URL+"/ok", int64(len(small))-1); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("多一个字节应返回 ErrDownloadTooLarge，实际 %v", err)
	}
	// 声明了 Content-Length 的超限与未声明长度（chunked）的超限都要拒绝。
	if _, err := d.FetchBytes(ctx, m.srv.URL+"/big", 500); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("Content-Length 超限: %v", err)
	}
	if _, err := d.FetchBytes(ctx, m.srv.URL+"/chunked", 500); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("chunked 超限: %v", err)
	}
	if _, err := d.FetchBytes(ctx, m.srv.URL+"/missing", 1024); !errors.Is(err, ErrDownloadStatus) {
		t.Fatalf("404 应返回 ErrDownloadStatus，实际 %v", err)
	}
	for _, n := range []int64{0, -1} {
		if _, err := d.FetchBytes(ctx, m.srv.URL+"/ok", n); !errors.Is(err, ErrInvalidArtifact) {
			t.Fatalf("maxBytes=%d 应返回 ErrInvalidArtifact，实际 %v", n, err)
		}
	}
}

func TestFetchBytesHonoursAllowlistAndHTTPS(t *testing.T) {
	m := newMirror(t, bodyHandler([]byte("x")))
	other := newMirror(t, bodyHandler([]byte("x")))
	before := m.hits.Load()
	if _, err := other.downloader().FetchBytes(context.Background(), m.srv.URL+"/ok", 10); err == nil {
		t.Fatal("白名单外的目标应被拒绝")
	}
	if _, err := (&Downloader{}).FetchBytes(context.Background(), m.srv.URL+"/ok", 10); err == nil {
		t.Fatal("空白名单应拒绝一切")
	}
	if m.hits.Load() != before {
		t.Fatalf("被拒绝的请求不得到达镜像: %d", m.hits.Load()-before)
	}
	// 错误不泄露 URL 的路径与查询。
	_, err := other.downloader().FetchBytes(context.Background(), m.srv.URL+"/secret-path?token=abc", 10)
	if err == nil || strings.Contains(err.Error(), "secret-path") || strings.Contains(err.Error(), "token=abc") {
		t.Fatalf("错误不得含路径与查询: %v", err)
	}
}

// RootCAs 只换“信任哪些证书”：不给时自签镜像被拒；给了才放行，白名单仍然生效。
func TestDownloaderRootCAs(t *testing.T) {
	m := newMirror(t, bodyHandler([]byte("hello")))
	without := &Downloader{Sources: []string{m.addr}}
	if _, err := without.FetchBytes(context.Background(), m.srv.URL+"/ok", 10); err == nil {
		t.Fatal("系统根证书不信任自签镜像，应失败")
	}
	pool := x509.NewCertPool()
	pool.AddCert(m.srv.Certificate())
	with := &Downloader{Sources: []string{m.addr}, RootCAs: pool}
	got, err := with.FetchBytes(context.Background(), m.srv.URL+"/ok", 10)
	if err != nil || string(got) != "hello" {
		t.Fatalf("got=%q err=%v", got, err)
	}
	notListed := &Downloader{Sources: []string{"127.0.0.1:1"}, RootCAs: pool}
	if _, err := notListed.FetchBytes(context.Background(), m.srv.URL+"/ok", 10); err == nil {
		t.Fatal("RootCAs 不得放宽白名单")
	}
}

func TestParsePublicKeys(t *testing.T) {
	pubA, _, _ := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{1}, 64)))
	pubB, _, _ := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{2}, 64)))
	a, b := base64.StdEncoding.EncodeToString(pubA), base64.StdEncoding.EncodeToString(pubB)

	keys, err := ParsePublicKeys([]byte("# 注释\n\nrelease-1 " + a + "\r\n  release-2   " + b + "  \n"))
	if err != nil || len(keys) != 2 || !keys["release-1"].Equal(pubA) || !keys["release-2"].Equal(pubB) {
		t.Fatalf("keys=%v err=%v", keys, err)
	}
	bad := map[string]string{
		"空文件":         "",
		"只有注释":        "# x\n",
		"缺公钥":         "release\n",
		"多余字段":        "release " + a + " extra\n",
		"key_id 非法":   "Bad/Id " + a + "\n",
		"key_id 重复":   "release " + a + "\nrelease " + b + "\n",
		"公钥不是 base64": "release !!!\n",
		"公钥长度不对":      "release " + base64.StdEncoding.EncodeToString([]byte("short")) + "\n",
		"一行坏整份拒绝":     "ok " + a + "\nbroken\n",
	}
	for name, in := range bad {
		if got, err := ParsePublicKeys([]byte(in)); err == nil {
			t.Errorf("%s: 应拒绝，实际 %v", name, got)
		}
	}
}
