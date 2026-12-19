package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// testToken 是测试用的会话 Token（32 字节的 Base64URL 无填充编码）；用于断言它不出现在任何输出里。
var testToken = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, apistate.TokenBytes))

// seen 是假内核收到的一次请求的快照。
type seen struct {
	Proto  string // 例如 "HTTP/1.1"、"HTTP/2.0"
	Auth   string
	Client string
	Path   string
}

// fakeKernel 是进程内假 KernelService：只监听 127.0.0.1，记录每个请求的协议与头，GetStatus 返回固定内容，
// WatchEvents 把 events 通道里的消息发给客户端，直到通道关闭或客户端取消。
type fakeKernel struct {
	kernelv1connect.UnimplementedKernelServiceHandler
	srv *httptest.Server

	mu       sync.Mutex
	requests []seen

	status    *kernelv1.GetStatusResponse
	statusErr error
	events    chan *kernelv1.WatchEventsResponse
	watchErr  error

	// Shutdown（shutdown_test.go）：收到的请求与返回的错误。
	shutdownReq *kernelv1.ShutdownRequest
	shutdownErr error
}

// startFakeKernel 启动假内核。http2 为 true 时服务端同时启用 HTTP/1.1 与明文 HTTP/2，否则只有 HTTP/1.1。
func startFakeKernel(t *testing.T, http2 bool) *fakeKernel {
	t.Helper()
	fk := &fakeKernel{
		status: &kernelv1.GetStatusResponse{KernelVersion: "fake", ApiVersion: 1},
		events: make(chan *kernelv1.WatchEventsResponse, 16),
	}
	_, h := kernelv1connect.NewKernelServiceHandler(fk)
	mux := http.NewServeMux()
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fk.mu.Lock()
		fk.requests = append(fk.requests, seen{Proto: r.Proto, Auth: r.Header.Get("Authorization"), Client: r.Header.Get("DuoHelm-Client"), Path: r.URL.Path})
		fk.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	fk.srv = httptest.NewUnstartedServer(mux)
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(http2)
	fk.srv.Config.Protocols = &p
	fk.srv.Start()
	t.Cleanup(fk.srv.Close)
	return fk
}

func (f *fakeKernel) GetStatus(context.Context, *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return connect.NewResponse(f.status), nil
}

func (f *fakeKernel) WatchEvents(ctx context.Context, _ *connect.Request[kernelv1.WatchEventsRequest], st *connect.ServerStream[kernelv1.WatchEventsResponse]) error {
	if f.watchErr != nil {
		return f.watchErr
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case m, ok := <-f.events:
			if !ok {
				return nil
			}
			if err := st.Send(m); err != nil {
				return err
			}
		}
	}
}

func (f *fakeKernel) Requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.requests...)
}

// writeState 把假内核的地址与 testToken 写成 dir 里的状态文件。
func writeState(t *testing.T, dir, addr string) {
	t.Helper()
	err := apistate.Write(dir, apistate.State{Addr: addr, Token: testToken, PID: os.Getpid(), StartedAtNs: 1_700_000_000_000_000_000})
	if err != nil {
		t.Fatal(err)
	}
}

// dialFake 启动假内核、写状态文件并拨号。
func dialFake(t *testing.T, http2 bool, opts Options) (*Client, *fakeKernel) {
	t.Helper()
	fk := startFakeKernel(t, http2)
	dir := t.TempDir()
	writeState(t, dir, fk.srv.Listener.Addr().String())
	opts.DataDir = dir
	if opts.ClientType == "" {
		opts.ClientType = TypeCLI
	}
	c, err := Dial(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, fk
}

func heartbeatEvent(seq int64) *kernelv1.WatchEventsResponse {
	return &kernelv1.WatchEventsResponse{Event: &kernelv1.Event{Seq: seq, Payload: &kernelv1.Event_Heartbeat{Heartbeat: &kernelv1.Heartbeat{}}}}
}

// fakeClock 是可手动推进的假时钟：定时器只在 Advance 越过其到点时刻时触发，不依赖墙钟。
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	timers []*fakeTimer
	armed  chan struct{} // 每创建一个定时器收到一个信号，测试据此等待而不靠 sleep
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), armed: make(chan struct{}, 64)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) NewTimer(at time.Time) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	ft := &fakeTimer{c: c, at: at, ch: make(chan time.Time, 1)}
	if !at.After(c.t) {
		ft.fired = true
		ft.ch <- c.t
	}
	c.timers = append(c.timers, ft)
	select {
	case c.armed <- struct{}{}:
	default:
	}
	return ft
}

// Advance 把时间推进 d，并触发所有到点的定时器。
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	for _, ft := range c.timers {
		if !ft.fired && !ft.stopped && !ft.at.After(c.t) {
			ft.fired = true
			ft.ch <- c.t
		}
	}
}

func (c *fakeClock) counts() (created, active int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ft := range c.timers {
		if !ft.fired && !ft.stopped {
			active++
		}
	}
	return len(c.timers), active
}

// waitTimers 等到累计创建的定时器数达到 created 且活跃数等于 active（用创建信号唤醒，超时只防止测试永远挂住）。
func (c *fakeClock) waitTimers(t *testing.T, created, active int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		cr, ac := c.counts()
		if cr >= created && ac == active {
			return
		}
		select {
		case <-c.armed:
		case <-time.After(5 * time.Millisecond):
		case <-deadline:
			t.Fatalf("定时器：累计 %d 活跃 %d，期望累计至少 %d 活跃 %d", cr, ac, created, active)
		}
	}
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	ch      chan time.Time
	fired   bool
	stopped bool
}

func (f *fakeTimer) C() <-chan time.Time { return f.ch }

func (f *fakeTimer) Stop() bool {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	was := !f.fired && !f.stopped
	f.stopped = true
	return was
}
