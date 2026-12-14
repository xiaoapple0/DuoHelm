package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

const kernelPrefix = "/duohelm.kernel.v1.KernelService/"

// testToken 返回合法的 32 字节 Base64URL Token；不同 seed 得到互不相同、也不会被别的字符串拼出的值。
func testToken(seed byte) string {
	raw := bytes.Repeat([]byte{seed}, apistate.TokenBytes)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// recorded 是假内核收到的一个请求（Token 已校验之前的原始样子）。
type recorded struct {
	method, path, rawQuery, host string
	header                       http.Header
	body                         []byte
}

// fakeKernel 是用真实回环监听实现的假内核：按真实内核的口径校验 Host 与 Bearer Token，Connect 路径由真实的 kernelv1connect 处理器响应
// （GetStatus 与可由测试控制节奏的 WatchEvents），其余路径交给 raw。
type fakeKernel struct {
	srv   *httptest.Server
	token string
	pid   int

	// authStatus 非零时无条件返回该状态码（模拟内核拒绝凭证，401 / 403）。
	authStatus atomic.Int32
	// raw 处理非 Connect 路径；在校验通过之后调用。
	raw http.HandlerFunc
	// release 控制 WatchEvents 发出第二条事件的时刻。
	release chan struct{}

	mu   sync.Mutex
	reqs []recorded
}

func startKernel(t *testing.T, seed byte) *fakeKernel {
	t.Helper()
	k := &fakeKernel{token: testToken(seed), pid: 1000 + int(seed), release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle(kernelv1connect.NewKernelServiceHandler(&fakeService{k: k}))
	k.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		k.mu.Lock()
		k.reqs = append(k.reqs, recorded{r.Method, r.URL.Path, r.URL.RawQuery, r.Host, r.Header.Clone(), body})
		k.mu.Unlock()

		if st := int(k.authStatus.Load()); st != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"kernel says no"}`)
			return
		}
		if r.Host != k.srv.Listener.Addr().String() {
			http.Error(w, "bad host", http.StatusForbidden)
			return
		}
		if _, has := r.Header["Origin"]; has {
			http.Error(w, "origin", http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+k.token {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"invalid credentials"}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, kernelPrefix) {
			mux.ServeHTTP(w, r)
			return
		}
		if k.raw != nil {
			k.raw(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(k.close)
	return k
}

func (k *fakeKernel) close() { k.srv.Close() }

func (k *fakeKernel) addr() string { return k.srv.Listener.Addr().String() }

func (k *fakeKernel) state() apistate.State {
	return apistate.State{Addr: k.addr(), Token: k.token, PID: k.pid, StartedAtNs: int64(k.pid) * 1_000_000}
}

func (k *fakeKernel) result(o daemonctl.Outcome) daemonctl.Result {
	return daemonctl.Result{Outcome: o, State: k.state()}
}

func (k *fakeKernel) requests() []recorded {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]recorded(nil), k.reqs...)
}

func (k *fakeKernel) count() int { return len(k.requests()) }

type fakeService struct {
	kernelv1connect.UnimplementedKernelServiceHandler
	k *fakeKernel
}

func (s *fakeService) GetStatus(context.Context, *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	return connect.NewResponse(&kernelv1.GetStatusResponse{KernelVersion: "fake", ApiVersion: 1}), nil
}

// WatchEvents 立即发出 seq=1，等测试放行（release 被关闭）后再发出 seq=2。
func (s *fakeService) WatchEvents(ctx context.Context, _ *connect.Request[kernelv1.WatchEventsRequest], stream *connect.ServerStream[kernelv1.WatchEventsResponse]) error {
	if err := stream.Send(&kernelv1.WatchEventsResponse{Event: &kernelv1.Event{Seq: 1, Topic: "kernel.test"}}); err != nil {
		return err
	}
	select {
	case <-s.k.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return stream.Send(&kernelv1.WatchEventsResponse{Event: &kernelv1.Event{Seq: 2, Topic: "kernel.test"}})
}

// fakeClock 是可手动推进的时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ensureStub 是可编程的 EnsureFunc，记录调用次数。
type ensureStub struct {
	calls atomic.Int32
	fn    func(call int) (daemonctl.Result, error)
}

func (e *ensureStub) Ensure(context.Context) (daemonctl.Result, error) {
	return e.fn(int(e.calls.Add(1)))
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

// harness 是一个被测代理加上对着它的真实 HTTP 服务器与客户端。
type harness struct {
	t       *testing.T
	p       *Proxy
	front   *httptest.Server
	client  *http.Client
	logs    *syncBuffer
	dataDir string
	clock   *fakeClock
}

// newHarness 建立零污染沙箱与数据目录并构造代理；opts 里未填的 DataDir、Clock、Logger 由这里补上。测试结束前关闭服务器与代理。
func newHarness(t *testing.T, opts Options) *harness {
	t.Helper()
	sb := testsandbox.New(t)
	h := &harness{t: t, logs: &syncBuffer{}, clock: newFakeClock()}
	h.dataDir = filepath.Join(sb.Root, "data")
	if err := os.MkdirAll(h.dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if opts.DataDir == "" {
		opts.DataDir = h.dataDir
	}
	if opts.Clock == nil {
		opts.Clock = h.clock
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	p, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	h.p = p
	h.front = httptest.NewServer(p)
	h.client = netguard.NewHTTPClient()
	t.Cleanup(p.Close) // 后注册先执行：先关前端服务器，再关代理
	t.Cleanup(h.front.Close)
	t.Cleanup(h.client.CloseIdleConnections)
	return h
}

// result 是一次请求的完整结果。
type result struct {
	status int
	header http.Header
	body   string
}

// do 发出请求并读完响应。
func (h *harness) do(method, path, body string, header http.Header) result {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.front.URL+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	for k, vs := range header {
		req.Header[k] = vs // 保持调用方给的键写法（含非规范大小写）
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("读取响应: %v", err)
	}
	return result{resp.StatusCode, resp.Header, string(b)}
}

// post 发出一元 Connect JSON 请求。
func (h *harness) post(path, body string) result {
	h.t.Helper()
	return h.do(http.MethodPost, path, body, http.Header{"Content-Type": {"application/json"}})
}

const statusPath = "/api" + kernelPrefix + "GetStatus"
