package loopback

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"log/slog"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// fakeClock 是可手动推进的时钟。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// syncBuffer 是并发安全的日志缓冲。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// apiHits 记录假 API 收到的请求（只记路径、方法与是否带 Cookie 头）。
type apiHits struct {
	mu   sync.Mutex
	hits []string
}

func (a *apiHits) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.hits = append(a.hits, r.Method+" "+r.URL.Path)
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"api":"ok"}`)
	})
}

func (a *apiHits) Count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.hits)
}

// harness 是一个真实监听的 loopback.Server 加上直连它的客户端。
type harness struct {
	t      *testing.T
	srv    *Server
	clock  *fakeClock
	api    *apiHits
	logs   *syncBuffer
	client *http.Client
}

func testFiles() fstest.MapFS {
	return fstest.MapFS{
		"index.html":     {Data: []byte("<!doctype html><title>home</title>")},
		"app.js":         {Data: []byte("console.log('app')")},
		"lib/connect.js": {Data: []byte("export {}")},
	}
}

func newHarness(t *testing.T, mutate func(*Options)) *harness {
	t.Helper()
	testsandbox.New(t)
	h := &harness{t: t, clock: newFakeClock(), api: &apiHits{}, logs: &syncBuffer{}}
	opts := Options{
		API:    h.api.Handler(),
		Files:  testFiles(),
		Clock:  h.clock,
		Logger: slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if mutate != nil {
		mutate(&opts)
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.srv = srv
	tr := &http.Transport{Proxy: nil}
	h.client = &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		if err := srv.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return h
}

// req 描述一个发往服务的请求；Header 里的取值原样发送（Host / Origin 等都可以被测试覆盖）。
type req struct {
	method string
	path   string
	host   string // 空表示使用服务的真实地址
	header map[string][]string
}

func (h *harness) do(r req) *http.Response {
	h.t.Helper()
	method := r.method
	if method == "" {
		method = http.MethodGet
	}
	hr, err := http.NewRequest(method, "http://"+h.srv.Addr()+r.path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if r.host != "" {
		hr.Host = r.host
	}
	for k, vs := range r.header {
		for _, v := range vs {
			hr.Header.Add(k, v)
		}
	}
	resp, err := h.client.Do(hr)
	if err != nil {
		h.t.Fatalf("请求 %s %s: %v", method, r.path, err)
	}
	h.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// origin 返回服务的 Origin 取值。
func (h *harness) origin() string { return "http://" + h.srv.Addr() }

// keyPath 取出入口 URL 里的路径部分（/_auth/<钥匙>）。
func (h *harness) keyPath() string {
	h.t.Helper()
	u := h.srv.EntryURL()
	prefix := "http://" + h.srv.Addr()
	if !strings.HasPrefix(u, prefix+AuthPrefix) {
		h.t.Fatalf("EntryURL 形状不对: %q", u)
	}
	return strings.TrimPrefix(u, prefix)
}

// login 走一遍合法入口，返回会话 Cookie 值。
func (h *harness) login() string {
	h.t.Helper()
	resp := h.do(req{path: h.keyPath(), header: map[string][]string{"Sec-Fetch-Site": {"none"}}})
	if resp.StatusCode != http.StatusSeeOther {
		h.t.Fatalf("入口应返回 303，实际 %d", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == CookieName {
			return c.Value
		}
	}
	h.t.Fatal("入口没有签发会话 Cookie")
	return ""
}

// authed 返回带有效会话 Cookie 与同源取指头的请求头。
func authed(cookie string, extra map[string][]string) map[string][]string {
	hd := map[string][]string{"Cookie": {CookieName + "=" + cookie}, "Sec-Fetch-Site": {"same-origin"}}
	for k, v := range extra {
		hd[k] = v
	}
	return hd
}

// assertNoCORS 断言响应没有任何 Access-Control-* 头。
func assertNoCORS(t *testing.T, resp *http.Response) {
	t.Helper()
	for k := range resp.Header {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("响应不应带 CORS 头，实际有 %s", k)
		}
	}
}

// assertForbidden 断言响应是 403、不含 CORS 头、不含 Set-Cookie。
func assertForbidden(t *testing.T, resp *http.Response, what string) {
	t.Helper()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("%s: 状态码 = %d，期望 403", what, resp.StatusCode)
	}
	assertNoCORS(t, resp)
	if len(resp.Header.Values("Set-Cookie")) != 0 {
		t.Errorf("%s: 被拒绝的响应不应设置 Cookie", what)
	}
}
