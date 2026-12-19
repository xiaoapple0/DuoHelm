package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/update"
	"github.com/xiaoapple0/duohelm/internal/updatecli"
)

// 本文件是 duohelm update 端到端测试（Issue #87 P8.2c）的夹具：进程内的 HTTPS 签名镜像站（httptest，只监听 127.0.0.1）、
// 签名清单与更新包生成、archive 渠道的安装目录。全部离线，不碰真实配置，不启动任何常驻子进程。

// updNow 是注入的“当前时间”，位于夹具清单的有效期内。
var updNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// fakeBinaryPrefix 是“假二进制”的内容前缀：fakeRunner 读取被替换后的文件，据此回答 --version。
const fakeBinaryPrefix = "FAKE-DUOHELM "

// fakeRunner 是只理解 `<exe> --version` 的 update.Runner：读取 exe 当前的内容，内容是假二进制才报版本。
// 它让“新二进制 --version 生效”断言的是磁盘上实际就位的文件，而不是预设的返回值。
type fakeRunner struct {
	mu   sync.Mutex
	cmds []update.Command
}

func (r *fakeRunner) Run(_ context.Context, cmd update.Command) ([]byte, error) {
	r.mu.Lock()
	r.cmds = append(r.cmds, cmd)
	r.mu.Unlock()
	if len(cmd.Args) != 1 || cmd.Args[0] != "--version" {
		return nil, fmt.Errorf("fakeRunner 只支持 --version，收到 %v", cmd.Args)
	}
	b, err := os.ReadFile(cmd.Path)
	if err != nil {
		return nil, err
	}
	s := string(b)
	if !strings.HasPrefix(s, fakeBinaryPrefix) {
		return nil, errors.New("不是假二进制")
	}
	return []byte("duohelm " + strings.TrimSpace(strings.TrimPrefix(s, fakeBinaryPrefix)) + "\n"), nil
}

// updFixture 是一次更新场景：镜像站、签名密钥、安装目录与当前版本。
type updFixture struct {
	t       *testing.T
	current string
	srv     *httptest.Server
	pub     ed25519.PublicKey
	priv    ed25519.PrivateKey
	dir     string // 安装目录
	exe     string // 被替换的可执行文件
	runner  update.Runner

	mu    sync.Mutex
	files map[string][]byte // 镜像站路径 → 内容
	hits  map[string]int
}

func exeFileName() string {
	if runtime.GOOS == "windows" {
		return "duohelm.exe"
	}
	return "duohelm"
}

func newUpdFixture(t *testing.T, current string) *updFixture {
	t.Helper()
	f := &updFixture{t: t, current: current, files: map[string][]byte{}, hits: map[string]int{}, runner: &fakeRunner{}}
	f.pub, f.priv, _ = ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{7}, 64)))
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		body, ok := f.files[r.URL.Path]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(f.srv.Close)
	f.dir = t.TempDir()
	f.exe = filepath.Join(f.dir, exeFileName())
	if err := os.WriteFile(f.exe, []byte(fakeBinaryPrefix+current+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, update.ChannelMarkerName), []byte(update.ChannelArchive+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *updFixture) addr() string        { return strings.TrimPrefix(f.srv.URL, "https://") }
func (f *updFixture) manifestURL() string { return f.srv.URL + "/manifest.json" }
func (f *updFixture) hitCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}
func (f *updFixture) totalHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.hits {
		n += c
	}
	return n
}

// tarGz 打包一个只含 name 的 .tar.gz。
func tarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// release 描述一次发布：目标版本、新二进制内容，以及可选的篡改。
type release struct {
	version    string
	binary     []byte // 空表示假二进制 "FAKE-DUOHELM <version>"
	expiresAt  string // 空表示 2027-03-01T00:00:00Z
	minFrom    string // 空表示 1.0.0
	signWith   ed25519.PrivateKey
	keyID      string
	tamperBody bool // 发布之后把包体改一个字节（长度不变），清单里的 sha256 仍是原包的
}

// publish 在镜像站上放置签名清单与更新包，返回更新包的 SHA-256。
func (f *updFixture) publish(r release) (artifactSHA string, manifest, sig, pkg []byte) {
	f.t.Helper()
	bin := r.binary
	if bin == nil {
		bin = []byte(fakeBinaryPrefix + r.version + "\n")
	}
	pkg = tarGz(f.t, exeFileName(), bin)
	sum := sha256.Sum256(pkg)
	artifactSHA = hex.EncodeToString(sum[:])
	if r.expiresAt == "" {
		r.expiresAt = "2027-03-01T00:00:00Z"
	}
	if r.minFrom == "" {
		r.minFrom = "1.0.0"
	}
	if r.signWith == nil {
		r.signWith = f.priv
	}
	if r.keyID == "" {
		r.keyID = "release"
	}
	artPath := "/duohelm-" + r.version + ".tar.gz"
	manifest = []byte(fmt.Sprintf(`{
  "schema_version": 1,
  "version": %q,
  "published_at": "2026-12-01T00:00:00Z",
  "expires_at": %q,
  "min_from_version": %q,
  "artifacts": [{"os":"linux","arch":"amd64","component":"duohelm","channel":"archive","url":%q,"sha256":%q,"size":%d,"format":"tar.gz"}]
}`, r.version, r.expiresAt, r.minFrom, f.srv.URL+artPath, artifactSHA, len(pkg)))
	sig, err := update.MarshalSignature(r.keyID, ed25519.Sign(r.signWith, manifest))
	if err != nil {
		f.t.Fatal(err)
	}
	served := pkg
	if r.tamperBody {
		served = append([]byte(nil), pkg...)
		served[len(served)/2] ^= 0xff
	}
	f.mu.Lock()
	f.files["/manifest.json"] = manifest
	f.files["/manifest.json.sig"] = sig
	f.files[artPath] = served
	f.mu.Unlock()
	return artifactSHA, manifest, sig, pkg
}

// updateEnv 返回指向本夹具的 Env：只允许这个镜像、信任其自签证书与夹具公钥、渠道判定走真实的 DetectChannel。
func (f *updFixture) env() Env {
	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())
	return Env{
		Version: f.current,
		Clock:   timerClock{fixedClock{updNow}},
		Update: updatecli.Env{
			Sources:   []string{f.addr()},
			RootCAs:   pool,
			TrustKeys: map[string]ed25519.PublicKey{"release": f.pub},
			OS:        "linux", Arch: "amd64",
			Detect:    func() (update.Detection, error) { return update.DetectChannel(f.exe) },
			Installer: update.InstallerOptions{Runner: f.runner},
			Now:       func() time.Time { return updNow },
		},
	}
}

// exeContent 返回被替换的可执行文件当前内容。
func (f *updFixture) exeContent() string {
	f.t.Helper()
	b, err := os.ReadFile(f.exe)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

// assertInstallDirClean 断言安装目录里只有主二进制与渠道标记：没有 .bak、.new 与残留的暂存目录。
func (f *updFixture) assertInstallDirClean() {
	f.t.Helper()
	es, err := os.ReadDir(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	if len(names) != 2 {
		f.t.Errorf("安装目录应只剩 %s 与 %s，实际 %v", exeFileName(), update.ChannelMarkerName, names)
	}
}
