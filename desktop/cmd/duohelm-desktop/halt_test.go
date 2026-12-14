package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

type recNotifier struct {
	mu   sync.Mutex
	msgs []string
}

func (r *recNotifier) Notify(title, body string) {
	r.mu.Lock()
	r.msgs = append(r.msgs, title+"|"+body)
	r.mu.Unlock()
}

func testLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

func TestRunHaltSuccessAndFailureNotify(t *testing.T) {
	log, _ := testLogger()
	n := &recNotifier{}
	runHalt(func(context.Context) error { return nil }, n, log)
	runHalt(func(context.Context) error { return client.ErrNotRunning }, n, log)
	runHalt(func(context.Context) error { return errors.New("boom") }, n, log)
	if len(n.msgs) != 3 {
		t.Fatalf("成功与失败都必须通知用户（失败说明急停没有生效）: %q", n.msgs)
	}
	if !strings.Contains(n.msgs[0], "已全局急停") || !strings.Contains(n.msgs[1], "没有运行") || !strings.Contains(n.msgs[2], "未生效") {
		t.Errorf("通知内容不对: %q", n.msgs)
	}
}

type haltServer struct {
	kernelv1connect.UnimplementedKernelServiceHandler
	mu     sync.Mutex
	reason string
	client string
	auth   string
	calls  int
}

func (h *haltServer) Halt(_ context.Context, req *connect.Request[kernelv1.HaltRequest]) (*connect.Response[kernelv1.HaltResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	h.reason = req.Msg.GetReason()
	h.client = req.Header().Get(client.ClientHeader)
	h.auth = req.Header().Get(client.AuthorizationHeader)
	return connect.NewResponse(&kernelv1.HaltResponse{}), nil
}

// 用真实的 kernel/client 与一个假内核端到端验证：托盘急停只靠 <数据目录>/api.json，不需要任何 WebView / 代理。
func TestKernelHaltCallsHaltWithDesktopClient(t *testing.T) {
	h := &haltServer{}
	mux := http.NewServeMux()
	mux.Handle(kernelv1connect.NewKernelServiceHandler(h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	const token = "dGVzdC10b2tlbi10ZXN0LXRva2VuLXRlc3QtdG9rZW4"
	if err := apistate.Write(dir, apistate.State{Addr: strings.TrimPrefix(srv.URL, "http://"), Token: token, PID: 1, StartedAtNs: 1}); err != nil {
		t.Skipf("无法构造状态文件（与本测试无关的平台限制）: %v", err)
	}
	if err := kernelHalt(dir)(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls != 1 || h.reason != haltReason || h.client != client.TypeDesktop || h.auth != "Bearer "+token {
		t.Errorf("Halt 调用不符: calls=%d reason=%q client=%q", h.calls, h.reason, h.client)
	}
}

func TestKernelHaltNotRunning(t *testing.T) {
	err := kernelHalt(t.TempDir())(context.Background())
	if !errors.Is(err, client.ErrNotRunning) {
		t.Fatalf("没有 api.json 应返回 ErrNotRunning，得到 %v", err)
	}
}

type fakeSender struct {
	err  error
	sent []string
}

func (f *fakeSender) Send(title, body string) error {
	f.sent = append(f.sent, title+"|"+body)
	return f.err
}

func TestSystemNotifierFailOpen(t *testing.T) {
	log, buf := testLogger()

	startErr := &systemNotifier{log: log, start: func() (sender, error) { return nil, errors.New("no bus") }}
	startErr.Notify("t", "b") // 不得 panic
	startErr.Notify("t", "b")
	if !strings.Contains(buf.String(), "系统通知不可用") {
		t.Errorf("启动失败应记日志: %s", buf.String())
	}

	buf.Reset()
	fs := &fakeSender{err: errors.New("denied")}
	sendErr := &systemNotifier{log: log, start: func() (sender, error) { return fs, nil }}
	sendErr.Notify("t", "b")
	if len(fs.sent) != 1 || !strings.Contains(buf.String(), "发送系统通知失败") {
		t.Errorf("发送失败应记日志: sent=%v log=%s", fs.sent, buf.String())
	}

	buf.Reset()
	boom := &systemNotifier{log: log, start: func() (sender, error) { panic("native") }}
	boom.Notify("t", "b")
	if !strings.Contains(buf.String(), "系统通知异常") {
		t.Errorf("panic 应被拦住并记日志: %s", buf.String())
	}

	ok := &fakeSender{}
	good := &systemNotifier{log: log, start: func() (sender, error) { return ok, nil }}
	good.Notify("a", "1")
	good.Notify("b", "2")
	if len(ok.sent) != 2 {
		t.Errorf("成功路径应复用同一发送端: %v", ok.sent)
	}
}

func TestNewHandlerRoutesAPIPrefix(t *testing.T) {
	tag := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(s)) })
	}
	h := newHandler(tag("api"), tag("static"))
	for path, want := range map[string]string{
		"/api/duohelm.kernel.v1.KernelService/GetStatus": "api",
		"/api/":     "api",
		"/api":      "static", // 没有斜杠不属于 /api/，不转发
		"/":         "static",
		"/app.js":   "static",
		"/apix/y":   "static",
		"/lib/a.js": "static",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Body.String() != want {
			t.Errorf("%s → %q，want %q", path, rec.Body.String(), want)
		}
	}
}
