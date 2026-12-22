package update

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/egress"
)

// mirror 是只监听 127.0.0.1 的模拟镜像站（自签 TLS），并统计收到的请求数：
// “被拒绝的下载不会向镜像发出任何请求”靠 hits 断言。
type mirror struct {
	srv  *httptest.Server
	hits atomic.Int32
	addr string // host:port
}

func newMirror(t *testing.T, h http.Handler) *mirror {
	t.Helper()
	m := &mirror{}
	m.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.hits.Add(1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(m.srv.Close)
	m.addr = strings.TrimPrefix(m.srv.URL, "https://")
	return m
}

func bodyHandler(body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
}

// downloader 返回只允许本镜像、并信任其自签证书的 Downloader。
func (m *mirror) downloader() *Downloader {
	tr := m.srv.Client().Transport.(*http.Transport)
	return &Downloader{Sources: []string{m.addr}, tlsConfig: tr.TLSClientConfig.Clone()}
}

func (m *mirror) artifact(body []byte, path string) Artifact {
	sum := sha256.Sum256(body)
	return Artifact{OS: "linux", Arch: "amd64", Component: "duohelm", Channel: ChannelArchive,
		URL: m.srv.URL + path, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body)), Format: "tar.gz"}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

var payload = bytes.Repeat([]byte("duohelm-release-bytes\n"), 4096)

func TestDownloadSuccessStreamsToStagingAndVerifies(t *testing.T) {
	m := newMirror(t, bodyHandler(payload))
	dir := t.TempDir()
	art := m.artifact(payload, "/duohelm.tar.gz")
	got, err := m.downloader().Download(context.Background(), art, dir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(got.Path) != dir {
		t.Fatalf("临时文件必须在暂存目录内（同分区），实际 %s", got.Path)
	}
	data, err := os.ReadFile(got.Path)
	if err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("文件内容与服务端不一致 err=%v", err)
	}
	if got.SHA256 != art.SHA256 || got.Size != int64(len(payload)) {
		t.Fatalf("返回值不符：%+v", got)
	}
	if n := entries(t, dir); len(n) != 1 {
		t.Fatalf("暂存目录里应只有一个文件，实际 %v", n)
	}
}

func TestDownloadChecksumMismatchDeletesTempFile(t *testing.T) {
	tampered := bytes.Repeat([]byte("X"), len(payload)) // 与声明同长、内容不同
	m := newMirror(t, bodyHandler(tampered))
	dir := t.TempDir()
	art := m.artifact(payload, "/duohelm.tar.gz")
	_, err := m.downloader().Download(context.Background(), art, dir)
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("应返回 ErrChecksumMismatch，实际 %v", err)
	}
	if n := entries(t, dir); len(n) != 0 {
		t.Fatalf("摘要不符必须删除临时文件，残留 %v", n)
	}
}

func TestDownloadShortBodyIsSizeMismatchAndCleaned(t *testing.T) {
	m := newMirror(t, bodyHandler(payload[:len(payload)/2]))
	dir := t.TempDir()
	_, err := m.downloader().Download(context.Background(), m.artifact(payload, "/x"), dir)
	if !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("应返回 ErrSizeMismatch，实际 %v", err)
	}
	if n := entries(t, dir); len(n) != 0 {
		t.Fatalf("残留 %v", n)
	}
}

// 服务端用无限流喂数据（不声明 Content-Length）：必须在上限处中止，而不是读到连接被关。
func TestDownloadAbortsWhenBodyExceedsLimit(t *testing.T) {
	var written atomic.Int64
	m := newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := bytes.Repeat([]byte("A"), 8<<10)
		for r.Context().Err() == nil {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}))
	dir := t.TempDir()
	art := m.artifact(payload, "/endless") // 声明 len(payload) 字节
	done := make(chan error, 1)
	go func() {
		_, err := m.downloader().Download(context.Background(), art, dir)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDownloadTooLarge) {
			t.Fatalf("应返回 ErrDownloadTooLarge，实际 %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("无限流没有被上限中止")
	}
	if n := entries(t, dir); len(n) != 0 {
		t.Fatalf("超限必须删除临时文件，残留 %v", n)
	}
}

func TestDownloadRejectsDeclaredContentLengthOverLimit(t *testing.T) {
	big := bytes.Repeat([]byte("B"), len(payload)*2)
	m := newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(big))) // 显式声明，否则大响应走分块传输
		_, _ = w.Write(big)
	}))
	dir := t.TempDir()
	_, err := m.downloader().Download(context.Background(), m.artifact(payload, "/x"), dir)
	if !errors.Is(err, ErrDownloadTooLarge) || !strings.Contains(err.Error(), "Content-Length") {
		t.Fatalf("应因声明的 Content-Length 超限在读取正文前拒绝，实际 %v", err)
	}
	if n := entries(t, dir); len(n) != 0 {
		t.Fatalf("残留 %v", n)
	}
}

func TestDownloadMaxBytesCapsManifestDeclaredSize(t *testing.T) {
	m := newMirror(t, bodyHandler(payload))
	d := m.downloader()
	d.MaxBytes = int64(len(payload)) - 1 // 清单声明的 size 超过调用方的绝对上限
	_, err := d.Download(context.Background(), m.artifact(payload, "/x"), t.TempDir())
	if !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("清单声明超过 MaxBytes 应拒绝，实际 %v", err)
	}
	if m.hits.Load() != 0 {
		t.Fatal("声明值超限应在发出请求之前拒绝")
	}
	d.MaxBytes = -1
	if _, err := d.Download(context.Background(), m.artifact(payload, "/x"), t.TempDir()); !errors.Is(err, ErrInvalidArtifact) {
		t.Fatalf("负的 MaxBytes 应拒绝，实际 %v", err)
	}
}

func TestDownloadNon200IsRejectedAndNothingLeft(t *testing.T) {
	m := newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	dir := t.TempDir()
	_, err := m.downloader().Download(context.Background(), m.artifact(payload, "/x"), dir)
	if !errors.Is(err, ErrDownloadStatus) {
		t.Fatalf("应返回 ErrDownloadStatus，实际 %v", err)
	}
	if n := entries(t, dir); len(n) != 0 {
		t.Fatalf("残留 %v", n)
	}
}

// 不在白名单内的镜像：egress 在拨号前拒绝，镜像一个请求也收不到；零值 Downloader 拒绝一切。
func TestDownloadSourceNotInAllowlistNeverDials(t *testing.T) {
	m := newMirror(t, bodyHandler(payload))
	other := newMirror(t, bodyHandler(payload))
	d := other.downloader() // 白名单只有 other，下载目标是 m
	dir := t.TempDir()
	_, err := d.Download(context.Background(), m.artifact(payload, "/x"), dir)
	if !errors.Is(err, egress.ErrNotAllowed) {
		t.Fatalf("应返回 egress.ErrNotAllowed，实际 %v", err)
	}
	if m.hits.Load() != 0 {
		t.Fatalf("白名单外的镜像收到了 %d 个请求", m.hits.Load())
	}
	if _, err := (&Downloader{}).Download(context.Background(), m.artifact(payload, "/x"), dir); !errors.Is(err, egress.ErrNotAllowed) {
		t.Fatalf("零值 Downloader（空白名单）应拒绝一切，实际 %v", err)
	}
	if m.hits.Load() != 0 || len(entries(t, dir)) != 0 {
		t.Fatal("空白名单也不得发出请求或留下文件")
	}
}

// 白名单项只匹配精确的 host:port：同主机的另一个端口不放行。
func TestDownloadAllowlistIsExactHostPort(t *testing.T) {
	m := newMirror(t, bodyHandler(payload))
	d := m.downloader()
	host := strings.Split(m.addr, ":")[0]
	d.Sources = []string{host + ":1"}
	if _, err := d.Download(context.Background(), m.artifact(payload, "/x"), t.TempDir()); !errors.Is(err, egress.ErrNotAllowed) {
		t.Fatalf("同主机不同端口应拒绝，实际 %v", err)
	}
	if m.hits.Load() != 0 {
		t.Fatal("不应发出请求")
	}
}

// 强制 HTTPS：即使在白名单内，明文 http 也在拨号前拒绝。
func TestDownloadRefusesPlaintextHTTP(t *testing.T) {
	var hits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(plain.Close)
	art := Artifact{URL: plain.URL + "/x", SHA256: strings.Repeat("a", 64), Size: int64(len(payload))}
	d := &Downloader{Sources: []string{strings.TrimPrefix(plain.URL, "http://")}}
	dir := t.TempDir()
	_, err := d.Download(context.Background(), art, dir)
	if !errors.Is(err, egress.ErrPlaintext) {
		t.Fatalf("应返回 egress.ErrPlaintext，实际 %v", err)
	}
	if hits.Load() != 0 || len(entries(t, dir)) != 0 {
		t.Fatalf("明文请求不得发出：hits=%d", hits.Load())
	}
}

// 重定向到白名单之外的镜像：第二跳在拨号前被拒绝。
func TestDownloadRedirectToNonAllowlistedHostRefused(t *testing.T) {
	evil := newMirror(t, bodyHandler(payload))
	m := newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.srv.URL+"/x", http.StatusFound)
	}))
	dir := t.TempDir()
	_, err := m.downloader().Download(context.Background(), m.artifact(payload, "/x"), dir)
	if !errors.Is(err, egress.ErrNotAllowed) {
		t.Fatalf("应返回 egress.ErrNotAllowed，实际 %v", err)
	}
	if evil.hits.Load() != 0 {
		t.Fatal("重定向目标不在白名单，不得收到请求")
	}
	if len(entries(t, dir)) != 0 {
		t.Fatal("残留文件")
	}
}

func TestDownloadRedirectLoopIsBounded(t *testing.T) {
	var m *mirror
	m = newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, m.srv.URL+"/loop", http.StatusFound)
	}))
	_, err := m.downloader().Download(context.Background(), m.artifact(payload, "/loop"), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "重定向") {
		t.Fatalf("重定向环应在上限处报错，实际 %v", err)
	}
	if got := m.hits.Load(); got > maxRedirects+1 {
		t.Fatalf("重定向次数 %d 超过上限 %d", got, maxRedirects)
	}
}

// 传输层不读代理环境变量（egress 保证 Proxy 为 nil）。回环目标会被 net/http 的环境代理规则豁免，
// 所以这里直接断言传输配置，而不是靠“代理没被连接”这种在回环上恒真的间接证据。
func TestDownloaderTransportNeverUsesProxy(t *testing.T) {
	d := &Downloader{Sources: []string{"updates.example.com:443"}}
	tr, ok := d.client().Transport.(*egress.Transport)
	if !ok {
		t.Fatalf("下载必须经 egress.Transport，实际 %T", d.client().Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("传输不得设置 Proxy")
	}
	if !tr.DisableCompression {
		t.Fatal("必须禁用自动解压")
	}
}

// 服务端带 Content-Encoding: gzip 提供 .tar.gz：摘要对线上原样字节成立，不能被自动解压改写。
func TestDownloadDoesNotAutoDecompress(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(payload)
	_ = zw.Close()
	gz := buf.Bytes()
	m := newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gz)
	}))
	got, err := m.downloader().Download(context.Background(), m.artifact(gz, "/x.tar.gz"), t.TempDir())
	if err != nil {
		t.Fatalf("原样字节的摘要应通过：%v", err)
	}
	if data, _ := os.ReadFile(got.Path); !bytes.Equal(data, gz) {
		t.Fatal("文件应是原样 gzip 字节")
	}
}

func TestDownloadCancelMidBodyDeletesTempFile(t *testing.T) {
	started := make(chan struct{})
	m := newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload[:1024])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done() // 之后不再发数据，直到客户端取消
	}))
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := m.downloader().Download(ctx, m.artifact(payload, "/x"), dir)
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("应返回 context.Canceled，实际 %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("取消后下载没有返回")
	}
	if n := entries(t, dir); len(n) != 0 {
		t.Fatalf("取消必须删除临时文件，残留 %v", n)
	}
}

// flagCtx 的 Done 永不触发，只有 Err 随标志变化：传输层看不到取消，客户端必然按服务端的方式读完正文，
// 从而确定性地构造“正文结束时 ctx 已结束”的竞态（真实网络下只能偶发，Issue #168）。
type flagCtx struct {
	context.Context
	ended atomic.Bool
	err   error
}

func (c *flagCtx) Err() error {
	if c.ended.Load() {
		return c.err
	}
	return nil
}

// 正文读取结束时 ctx 已结束：无论正文截断、恰好完整还是读取报了别的错，都返回 ctx 的错误，不留文件也不返回内容。
func TestCtxEndedWhenBodyEnds(t *testing.T) {
	bodies := []struct {
		name  string
		n     int
		abort bool // 中断连接，让客户端读到非 ctx 的读取错误
	}{
		{"截断后正常结束", 1024, false},
		{"恰好完整", len(payload), false},
		{"读取报错", 1024, true},
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		for _, b := range bodies {
			setup := func(t *testing.T) (*mirror, *flagCtx) {
				ctx := &flagCtx{Context: context.Background(), err: cause}
				return newMirror(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write(payload[:b.n])
					_ = http.NewResponseController(w).Flush() // 强制分块响应，没有 Content-Length
					ctx.ended.Store(true)                     // 先于正文结束，客户端读到结尾时 ctx 必已结束
					if b.abort {
						panic(http.ErrAbortHandler)
					}
				})), ctx
			}
			t.Run("Download/"+b.name+"/"+cause.Error(), func(t *testing.T) {
				m, ctx := setup(t)
				dir := t.TempDir()
				got, err := m.downloader().Download(ctx, m.artifact(payload, "/x"), dir)
				if got != nil || !errors.Is(err, cause) {
					t.Errorf("Download = %v, %v；期望 %v", got, err, cause)
				}
				if n := entries(t, dir); len(n) != 0 {
					t.Errorf("必须删除临时文件，残留 %v", n)
				}
			})
			t.Run("FetchBytes/"+b.name+"/"+cause.Error(), func(t *testing.T) {
				m, ctx := setup(t)
				got, err := m.downloader().FetchBytes(ctx, m.srv.URL+"/x", int64(len(payload)))
				if got != nil || !errors.Is(err, cause) {
					t.Errorf("FetchBytes = %d 字节, %v；期望 %v", len(got), err, cause)
				}
			})
		}
	}
}

func TestDownloadValidatesArtifactAndStagingDir(t *testing.T) {
	m := newMirror(t, bodyHandler(payload))
	d := m.downloader()
	good := m.artifact(payload, "/x")
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		art  Artifact
		dir  string
		want error
	}{
		{"摘要非法", func() Artifact { a := good; a.SHA256 = "ABC"; return a }(), t.TempDir(), ErrInvalidArtifact},
		{"摘要大写", func() Artifact { a := good; a.SHA256 = strings.ToUpper(a.SHA256); return a }(), t.TempDir(), ErrInvalidArtifact},
		{"size 为零", func() Artifact { a := good; a.Size = 0; return a }(), t.TempDir(), ErrInvalidArtifact},
		{"url 为空", func() Artifact { a := good; a.URL = ""; return a }(), t.TempDir(), ErrInvalidArtifact},
		{"暂存目录为空串", good, "", ErrInvalidStagingDir},
		{"暂存目录不存在", good, filepath.Join(t.TempDir(), "missing"), ErrInvalidStagingDir},
		{"暂存目录是文件", good, file, ErrInvalidStagingDir},
	}
	for _, c := range cases {
		if _, err := d.Download(context.Background(), c.art, c.dir); !errors.Is(err, c.want) {
			t.Errorf("%s：期望 %v，实际 %v", c.name, c.want, err)
		}
	}
	if m.hits.Load() != 0 {
		t.Fatalf("入参非法时不得发出请求，hits=%d", m.hits.Load())
	}
}

// 错误信息不得回显 URL 的路径与查询（可能带令牌）。
func TestDownloadErrorsDoNotLeakURLPathOrQuery(t *testing.T) {
	m := newMirror(t, bodyHandler(payload))
	other := newMirror(t, bodyHandler(payload))
	art := m.artifact(payload, "/secret-path?token=s3cr3t")
	_, err := other.downloader().Download(context.Background(), art, t.TempDir())
	if err == nil {
		t.Fatal("应失败")
	}
	for _, leak := range []string{"secret-path", "s3cr3t"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("错误信息泄露了 %q：%v", leak, err)
		}
	}
}
