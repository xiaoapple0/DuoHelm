package mockdaemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
)

// start 启动一个真实的模拟内核（回环随机端口），测试结束前关闭并等待其退出。
func start(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, dir) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve 退出: %v", err)
		}
	})
	// Serve 先写状态文件再服务，状态文件出现即表示可连接
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := apistate.Read(dir); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("状态文件迟迟未出现")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return s, dir
}

type reqOpt func(*http.Request)

// setBody 同时更新 Body 与 ContentLength，否则 net/http 会因长度不符拒绝发送。
func setBody(r *http.Request, body string) {
	r.Body = io.NopCloser(strings.NewReader(body))
	r.ContentLength = int64(len(body))
}

func do(t *testing.T, s *Server, opts ...reqOpt) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+s.State.Addr+GetStatusPath, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.State.Token)
	for _, o := range opts {
		o(req)
	}
	c := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestGetStatus(t *testing.T) {
	s, dir := start(t)
	code, body := do(t, s)
	if code != 200 {
		t.Fatalf("HTTP %d: %s", code, body)
	}
	var out struct {
		Version  string `json:"version"`
		Epoch    uint64 `json:"epoch"`
		UptimeMs *int64 `json:"uptimeMs"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if out.Version != "probe" || out.Epoch != s.State.Epoch || out.UptimeMs == nil || *out.UptimeMs < 0 {
		t.Fatalf("响应不对: %s", body)
	}
	st, err := apistate.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st != s.State {
		t.Fatalf("状态文件 %+v 与实例 %+v 不一致", st, s.State)
	}
	if st.Epoch == 0 || st.Epoch > apistate.MaxSafeEpoch || len(st.Token) != 64 {
		t.Fatalf("epoch / token 不合规: %+v", st)
	}
}

// 与正式内核约定一致：缺失或错误的 Authorization、带 Origin、Host 不等于实际绑定地址的请求一律拒绝。
func TestRequestValidation(t *testing.T) {
	s, _ := start(t)
	hdr := func(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }
	cases := []struct {
		name string
		opt  reqOpt
		want int
	}{
		{"缺 Authorization", func(r *http.Request) { r.Header.Del("Authorization") }, 401},
		{"错误 Token", hdr("Authorization", "Bearer "+strings.Repeat("0", 64)), 401},
		{"空 Bearer", hdr("Authorization", "Bearer "), 401},
		{"Token 缺 Bearer 前缀", func(r *http.Request) { r.Header.Set("Authorization", s.State.Token) }, 401},
		{"小写 bearer", func(r *http.Request) { r.Header.Set("Authorization", "bearer "+s.State.Token) }, 401},
		{"Token 后多一个字符", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+s.State.Token+"0") }, 401},
		{"两个 Authorization 头", func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+s.State.Token) }, 401},
		{"带 Origin", hdr("Origin", "http://127.0.0.1:1"), 403},
		{"带空 Origin", func(r *http.Request) { r.Header["Origin"] = []string{""} }, 403},
		{"带 Origin: null", hdr("Origin", "null"), 403},
		{"Host 为 localhost", func(r *http.Request) { r.Host = "localhost" + s.State.Addr[strings.LastIndex(s.State.Addr, ":"):] }, 403},
		{"Host 端口不对", func(r *http.Request) { r.Host = "127.0.0.1:1" }, 403},
		{"Host 无端口", func(r *http.Request) { r.Host = "127.0.0.1" }, 403},
		{"Host 为 IPv4 的另一写法", func(r *http.Request) { r.Host = "127.1:" + s.State.Addr[strings.LastIndex(s.State.Addr, ":")+1:] }, 403},
		{"GET", func(r *http.Request) { r.Method = http.MethodGet }, 405},
		{"Content-Type 不是 JSON", hdr("Content-Type", "text/plain"), 415},
		{"Content-Type 是 connect+json", hdr("Content-Type", "application/connect+json"), 415},
		{"未知方法", func(r *http.Request) { r.URL.Path = "/duohelm.kernel.v1.KernelService/Nope" }, 404},
		{"请求体不是对象", func(r *http.Request) { setBody(r, "[1]") }, 400},
		{"请求体为空", func(r *http.Request) { setBody(r, "") }, 400},
		{"请求体为 null", func(r *http.Request) { setBody(r, "null") }, 400},
		{"Content-Type 带 charset 仍可", hdr("Content-Type", "application/json; charset=utf-8"), 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body := do(t, s, c.opt)
			if code != c.want {
				t.Fatalf("HTTP %d（想要 %d）: %s", code, c.want, body)
			}
			if code != 200 && strings.Contains(body, s.State.Token) {
				t.Fatalf("错误响应不得回显 Token: %s", body)
			}
		})
	}
}

func TestServeRemovesOwnStateFileOnExit(t *testing.T) {
	dir := t.TempDir()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, dir) }()
	for {
		if _, err := apistate.Read(dir); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := apistate.Read(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("退出后状态文件应被删除: %v", err)
	}
}

// 被强杀的旧实例留下的状态文件已被新实例覆盖时，旧实例的迟到清理不得删掉新实例的文件。
func TestServeKeepsNewerInstanceStateFile(t *testing.T) {
	dir := t.TempDir()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, dir) }()
	for {
		if _, err := apistate.Read(dir); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	newer := s.State
	newer.Epoch++
	if err := apistate.Write(dir, newer); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, err := apistate.Read(dir)
	if err != nil || got != newer {
		t.Fatalf("新实例的状态文件被旧实例删除或改写: %+v %v", got, err)
	}
}

func TestRunRequiresStateDir(t *testing.T) {
	if err := Run(nil, io.Discard); err == nil {
		t.Fatal("缺 --state-dir 应报错")
	}
}

// --crash-after 到期时进程要以非零码退出，且不经过 Serve 的清理（状态文件原样留下）。
// 退出动作被替换成记录调用，--max-lifetime 兜底让 Run 自行返回。
func TestRunCrashAfterExitsAbnormally(t *testing.T) {
	codes := make(chan int, 4)
	old := crashExit
	crashExit = func(code int) { codes <- code }
	t.Cleanup(func() { crashExit = old })
	dir := t.TempDir()
	var stderr strings.Builder
	start := time.Now()
	if err := Run([]string{"--state-dir", dir, "--crash-after", "100ms", "--max-lifetime", "1500ms"}, &lockedWriter{w: &stderr}); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-codes:
		if code == 0 {
			t.Fatalf("崩溃退出码不应为 0")
		}
	default:
		t.Fatalf("--crash-after 100ms 在 %v 内没有触发崩溃退出", time.Since(start))
	}
}

func TestRunRejectsNegativeCrashAfter(t *testing.T) {
	if err := Run([]string{"--state-dir", t.TempDir(), "--crash-after", "-1s"}, io.Discard); err == nil {
		t.Fatal("负的 --crash-after 应报错")
	}
}

// lockedWriter 让 Run 的 stderr 输出与 AfterFunc 的 goroutine 写入互不竞争。
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
