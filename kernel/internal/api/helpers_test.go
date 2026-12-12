package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// fakeClock 是可手动设定的假时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// fakeSources 同时实现 HaltReader、PluginReader、TaskReader、AuditReader。
type fakeSources struct {
	mu      sync.Mutex
	halt    HaltState
	plugins PluginCounts
	tasks   int
	taskErr error

	pluginList []PluginInfo
	taskList   []TaskInfo
	taskRuns   []TaskRun
	records    []AuditRecord
	verify     AuditVerification
	// err 非 nil 时，ListTasks / ListTaskRuns / ListAudit / VerifyAudit 返回它。
	err error

	// 最近一次调用的参数。
	gotRunsTaskID string
	gotRunsLimit  int
	gotAuditAfter int64
	gotAuditLimit int
	gotAuditDesc  bool
	// calls 记录列表 / 校验类数据来源被调用的次数（用来断言参数校验失败时不会触达数据来源）。
	calls int
}

func (f *fakeSources) ListPlugins() []PluginInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pluginList
}

func (f *fakeSources) ListTasks(context.Context) ([]TaskInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.taskList, f.err
}

func (f *fakeSources) ListTaskRuns(_ context.Context, taskID string, limit int) ([]TaskRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.gotRunsTaskID, f.gotRunsLimit = taskID, limit
	return f.taskRuns, f.err
}

func (f *fakeSources) ListAudit(_ context.Context, afterSeq int64, limit int, descending bool) ([]AuditRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.gotAuditAfter, f.gotAuditLimit, f.gotAuditDesc = afterSeq, limit, descending
	return f.records, f.err
}

func (f *fakeSources) VerifyAudit(context.Context) (AuditVerification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.verify, f.err
}

func (f *fakeSources) HaltState() HaltState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.halt
}

func (f *fakeSources) PluginCounts() PluginCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.plugins
}

func (f *fakeSources) TaskCount(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tasks, f.taskErr
}

// logCapture 是线程安全的日志缓冲区。
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// env 是一个运行中的测试服务及其依赖。
type env struct {
	t     *testing.T
	dir   string
	srv   *Server
	src   *fakeSources
	w     *fakeWriter
	clock *fakeClock
	logs  *logCapture
	// expectShutdownErr 为 true 时，清理阶段的 Shutdown 返回错误不算失败（用例自己已断言过该错误）。
	expectShutdownErr bool
}

var testStart = time.Date(2026, 12, 12, 9, 30, 0, 0, time.UTC)

// newEnv 在沙箱里启动服务（只监听 127.0.0.1），测试结束时有序停机。
func newEnv(t *testing.T, wrap func(base kernelv1connect.KernelServiceHandler, s *Server) kernelv1connect.KernelServiceHandler) *env {
	t.Helper()
	testsandbox.New(t)
	e := &env{
		t: t, dir: t.TempDir(), src: &fakeSources{}, w: newFakeWriter(), clock: &fakeClock{t: testStart}, logs: &logCapture{},
	}
	opts := Options{
		DataDir: e.dir, KernelVersion: "v-test", Clock: e.clock,
		Logger: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Halt:   e.src, Plugins: e.src, Tasks: e.src, Audit: e.src,
		PluginCtl: e.w, Disabled: e.w, Recorder: e.w, HaltCtl: e.w,
	}
	srv, err := serve(opts, wrap)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	e.srv = srv
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil && !e.expectShutdownErr {
			t.Errorf("清理时 Shutdown: %v", err)
		}
	})
	return e
}

func (e *env) token() string { return e.srv.State().Token }

func (e *env) baseURL() string { return "http://" + e.srv.Addr() }

// roundTripFunc 让测试注入请求头、改写 Host。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// httpClient 返回经 netguard 的客户端；h2c 为 true 时使用先验知识的 HTTP/2（明文）。
// header 里的每一项都会加到每个请求上（值为空串的键会被省略）。
func httpClient(h2c bool, header map[string]string) *http.Client {
	tr := netguard.NewTransport()
	var p http.Protocols
	if h2c {
		p.SetUnencryptedHTTP2(true)
	} else {
		p.SetHTTP1(true)
	}
	tr.Protocols = &p
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		for k, v := range header {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		return tr.RoundTrip(r)
	})}
}

// authHeader 返回带正确 Token（与可选客户端类型）的请求头。
func (e *env) authHeader(client string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + e.token()}
	if client != "" {
		h[ClientHeader] = client
	}
	return h
}

// client 返回带正确 Token 的 Connect 客户端。
func (e *env) client(opts ...connect.ClientOption) kernelv1connect.KernelServiceClient {
	return e.clientWith(httpClient(false, e.authHeader("cli")), opts...)
}

func (e *env) clientWith(hc *http.Client, opts ...connect.ClientOption) kernelv1connect.KernelServiceClient {
	return kernelv1connect.NewKernelServiceClient(hc, e.baseURL(), opts...)
}

// post 向给定过程发一个 Connect JSON 一元请求，返回状态码与响应体。
func (e *env) post(hc *http.Client, procedure string, mutate func(*http.Request)) (int, string) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.baseURL()+procedure, strings.NewReader("{}"))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if mutate != nil {
		mutate(req)
	}
	resp, err := hc.Do(req)
	if err != nil {
		e.t.Fatalf("请求失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// blockingStream 是测试专用的 WatchEvents：先发一条消息让客户端确认流已建立，然后阻塞到流级 context 被取消。
// active 记录当前仍在 handler 里的流数量，用来断言没有 goroutine 泄漏。
type blockingStream struct {
	kernelv1connect.KernelServiceHandler
	s      *Server
	active atomic.Int32
	// ignoreShutdown 为 true 时 handler 不使用 StreamContext，只在 release 关闭后返回（模拟不遵守约定的流）。
	ignoreShutdown bool
	release        chan struct{}
}

func newBlockingStream(base kernelv1connect.KernelServiceHandler, s *Server) *blockingStream {
	return &blockingStream{KernelServiceHandler: base, s: s, release: make(chan struct{})}
}

func (b *blockingStream) WatchEvents(ctx context.Context, _ *connect.Request[kernelv1.WatchEventsRequest], stream *connect.ServerStream[kernelv1.WatchEventsResponse]) error {
	b.active.Add(1)
	defer b.active.Add(-1)
	sctx, cancel := b.s.StreamContext(ctx)
	defer cancel()
	if err := stream.Send(&kernelv1.WatchEventsResponse{Event: &kernelv1.Event{Seq: 1, Payload: &kernelv1.Event_Heartbeat{Heartbeat: &kernelv1.Heartbeat{}}}}); err != nil {
		return err
	}
	if b.ignoreShutdown {
		<-b.release
		return nil
	}
	select {
	case <-sctx.Done():
		return nil
	case <-b.release:
		return nil
	}
}

// readState 读取并校验磁盘上的状态文件。
func readState(t *testing.T, dir string) apistate.State {
	t.Helper()
	s, err := apistate.Read(dir)
	if err != nil {
		t.Fatalf("读状态文件: %v", err)
	}
	return s
}

func isUnimplemented(err error) bool {
	var ce *connect.Error
	return errors.As(err, &ce) && ce.Code() == connect.CodeUnimplemented
}
