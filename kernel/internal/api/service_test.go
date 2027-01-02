package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// ---- 审计元数据 context ----

func TestWithAuditMetaMergesAndCopies(t *testing.T) {
	if got := AuditMetaFrom(context.Background()); got != nil {
		t.Errorf("没有元数据时应为 nil: %v", got)
	}
	base := context.Background()
	if ctx := WithAuditMeta(base, nil); ctx != base {
		t.Error("空元数据应原样返回 ctx")
	}
	in := map[string]any{"device_id": "d1", "role": "ops"}
	ctx := WithAuditMeta(base, in)
	in["device_id"] = "被改写" // 调用方之后修改原 map 不得影响已注入的值
	got := AuditMetaFrom(ctx)
	if !reflect.DeepEqual(got, map[string]any{"device_id": "d1", "role": "ops"}) {
		t.Fatalf("元数据 = %v", got)
	}
	got["role"] = "被改写" // 修改返回值不得影响 ctx
	if AuditMetaFrom(ctx)["role"] != "ops" {
		t.Error("AuditMetaFrom 应返回副本")
	}
	// 嵌套注入：合并，同名键以内层（后注入）为准，外层 ctx 不受影响。
	inner := WithAuditMeta(ctx, map[string]any{"role": "admin", "reauth_method": "passkey"})
	want := map[string]any{"device_id": "d1", "role": "admin", "reauth_method": "passkey"}
	if g := AuditMetaFrom(inner); !reflect.DeepEqual(g, want) {
		t.Errorf("嵌套合并 = %v，期望 %v", g, want)
	}
	if AuditMetaFrom(ctx)["role"] != "ops" {
		t.Error("内层注入不应改动外层 ctx")
	}
}

func TestMergeAuditMetaServerFieldsWin(t *testing.T) {
	payload := map[string]any{"name": "a", "plugin_id": "id-a", "client": "web"}
	// 没有元数据：原样返回同一个 map（审计内容与改动前逐字节一致）。
	if got := mergeAuditMeta(context.Background(), payload); !sameMap(got, payload) {
		t.Errorf("无元数据时应原样返回 payload: %v", got)
	}
	ctx := WithAuditMeta(context.Background(), map[string]any{
		"device_id": "d1", "remote_addr": "192.0.2.7",
		"name": "伪造", "client": "cli", "plugin_id": "伪造", // 与服务端字段同名：必须被丢弃
	})
	got := mergeAuditMeta(ctx, payload)
	want := map[string]any{"name": "a", "plugin_id": "id-a", "client": "web", "device_id": "d1", "remote_addr": "192.0.2.7"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("合并结果 = %v，期望 %v", got, want)
	}
	if len(payload) != 3 || payload["name"] != "a" {
		t.Errorf("不得修改传入的 payload: %v", payload)
	}
}

func sameMap(a, b map[string]any) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func TestWithClientNormalizes(t *testing.T) {
	if got := ClientFrom(WithClient(context.Background(), ClientWeb)); got != ClientWeb {
		t.Errorf("client = %q", got)
	}
	if got := ClientFrom(WithClient(context.Background(), "evil\nclient")); got != ClientUnknown {
		t.Errorf("不认识的客户端应规整为 unknown: %q", got)
	}
}

// ---- NewServiceHandler ----

// svcRig 是一个只有服务实现、没有 guard 的 handler 及其假依赖。
type svcRig struct {
	src    *fakeSources
	w      *fakeWriter
	ev     *fakeEvents
	wl     *fakeWatchlist
	opts   HandlerOptions
	logs   *logCapture
	cancel context.CancelFunc
}

func newSvcRig(t *testing.T, names ...string) *svcRig {
	t.Helper()
	testsandbox.New(t)
	r := &svcRig{src: &fakeSources{}, w: newFakeWriter(names...), ev: newFakeEvents(), wl: &fakeWatchlist{}, logs: &logCapture{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r.cancel = cancel
	r.opts = HandlerOptions{
		KernelVersion: "v-test", Clock: newFakeClock(testStart),
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Halt:   r.src, Plugins: r.src, Tasks: r.src, Audit: r.src,
		PluginCtl: r.w, Disabled: r.w, Recorder: r.w, HaltCtl: r.w, Events: r.ev, Gateways: r.w, Watchlist: r.wl,
		StreamContext: ctx,
	}
	return r
}

// serve 把 handler 挂到回环测试服务器上；front 非 nil 时先过这个前置层（模拟远程的鉴权中间件）。
func (r *svcRig) serve(t *testing.T, front func(http.Handler) http.Handler) string {
	t.Helper()
	path, h := NewServiceHandler(r.opts)
	if path != "/"+kernelv1connect.KernelServiceName+"/" {
		t.Fatalf("path = %q", path)
	}
	if front != nil {
		h = front(h)
	}
	mux := http.NewServeMux()
	mux.Handle(path, h)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestNewServiceHandlerValidate(t *testing.T) {
	r := newSvcRig(t)
	if err := r.opts.Validate(); err != nil {
		t.Fatalf("完整选项应通过: %v", err)
	}
	for name, mut := range map[string]func(*HandlerOptions){
		"Halt": func(o *HandlerOptions) { o.Halt = nil }, "Plugins": func(o *HandlerOptions) { o.Plugins = nil },
		"Tasks": func(o *HandlerOptions) { o.Tasks = nil }, "Audit": func(o *HandlerOptions) { o.Audit = nil },
		"PluginCtl": func(o *HandlerOptions) { o.PluginCtl = nil }, "Disabled": func(o *HandlerOptions) { o.Disabled = nil },
		"Recorder": func(o *HandlerOptions) { o.Recorder = nil }, "HaltCtl": func(o *HandlerOptions) { o.HaltCtl = nil },
		"Events": func(o *HandlerOptions) { o.Events = nil }, "Gateways": func(o *HandlerOptions) { o.Gateways = nil },
		"Watchlist": func(o *HandlerOptions) { o.Watchlist = nil },
	} {
		o := r.opts
		mut(&o)
		err := o.Validate()
		if err == nil || !strings.Contains(err.Error(), name+" 不能为空") {
			t.Errorf("%s 缺失: err = %v", name, err)
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s 缺失时 NewServiceHandler 应 panic", name)
				}
			}()
			NewServiceHandler(o)
		}()
	}
	// Clock / Logger 为 nil 时用默认值，且 Validate 不改动调用方的值。
	o := r.opts
	o.Clock, o.Logger = nil, nil
	if err := o.Validate(); err != nil || o.Clock != nil || o.Logger != nil {
		t.Errorf("Validate 不应改动接收者: err=%v clock=%v logger=%v", err, o.Clock, o.Logger)
	}
	NewServiceHandler(o) // 不 panic
}

// 同样的请求经 Serve（带 guard）与经 NewServiceHandler（无 guard）得到逐字段相同的响应与相同的副作用：
// 包装只拿掉了鉴权层，没有改变任何 RPC 行为。
func TestServiceHandlerMatchesGuardedServer(t *testing.T) {
	e := newWriteEnv(t, "a")
	r := newSvcRig(t, "a")
	for _, src := range []*fakeSources{e.src, r.src} {
		src.halt = HaltState{Halted: true, SinceNs: 7, Reason: "x", ByClient: "cli"}
		src.plugins = PluginCounts{Active: 2, Failed: 1}
		src.tasks = 3
		src.pluginList = []PluginInfo{{Name: "a", PluginID: "id-a", State: PluginActive}, {Name: "b", PluginID: "id-b", State: PluginOff}}
		src.records = []AuditRecord{{Seq: 1, TsNs: 5, Actor: "user", Action: "plugin.stop", Payload: []byte(`{"name":"a"}`), Hash: make([]byte, 32)}}
	}
	// 两边都带 DuoHelm-Client: cli，保证客户端类型一致（Serve 由 guard 解析，handler 由回退逻辑解析）。
	guarded := e.client()
	bare := kernelv1connect.NewKernelServiceClient(httpClient(false, map[string]string{ClientHeader: "cli"}), r.serve(t, nil))
	ctx := context.Background()

	type call func(c kernelv1connect.KernelServiceClient) (proto.Message, error)
	calls := map[string]call{
		"GetStatus": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
			return msgOf(resp, err)
		},
		"ListPlugins": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{}))
			return msgOf(resp, err)
		},
		"ListAudit": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{}))
			return msgOf(resp, err)
		},
		"StopPlugin": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "a"}))
			return msgOf(resp, err)
		},
		"StopPlugin 不存在": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "nope"}))
			return msgOf(resp, err)
		},
		"Resume": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "ok"}))
			return msgOf(resp, err)
		},
		"Halt reason 越界": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: strings.Repeat("x", MaxHaltReasonBytes+1)}))
			return msgOf(resp, err)
		},
		"Halt": func(c kernelv1connect.KernelServiceClient) (proto.Message, error) {
			resp, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "r"}))
			return msgOf(resp, err)
		},
	}
	for _, name := range []string{"GetStatus", "ListPlugins", "ListAudit", "StopPlugin", "StopPlugin 不存在", "Resume", "Halt reason 越界", "Halt"} {
		gm, gerr := calls[name](guarded)
		bm, berr := calls[name](bare)
		if (gerr == nil) != (berr == nil) || (gerr != nil && connect.CodeOf(gerr) != connect.CodeOf(berr)) {
			t.Errorf("%s: 错误不一致 guarded=%v bare=%v", name, gerr, berr)
			continue
		}
		if gerr == nil && !proto.Equal(gm, bm) {
			t.Errorf("%s: 响应不一致\nguarded=%v\nbare=%v", name, gm, bm)
		}
	}
	// 副作用（审计、急停调用、停用列表）一致。
	gd, gs, ga := e.w.snapshotState()
	bd, bs, ba := r.w.snapshotState()
	if !reflect.DeepEqual(gd, bd) || !reflect.DeepEqual(gs, bs) || !reflect.DeepEqual(ga, ba) {
		t.Errorf("副作用不一致:\nguarded disabled=%v saves=%v audits=%+v\nbare    disabled=%v saves=%v audits=%+v", gd, gs, ga, bd, bs, ba)
	}
	if !reflect.DeepEqual(e.w.halts, r.w.halts) {
		t.Errorf("急停调用不一致: guarded=%+v bare=%+v", e.w.halts, r.w.halts)
	}
	if len(ba) == 0 || len(r.w.halts) == 0 {
		t.Fatalf("用例没有产生审计或急停调用，比较失去意义: audits=%d halts=%d", len(ba), len(r.w.halts))
	}
}

func msgOf[T any](resp *connect.Response[T], err error) (proto.Message, error) {
	if err != nil {
		return nil, err
	}
	m, ok := any(resp.Msg).(proto.Message)
	if !ok {
		return nil, errors.New("响应不是 proto 消息")
	}
	return m, nil
}

// 无 guard 的 handler 不做 Host / Origin / Bearer 校验（由调用方的前置层负责）；同样的请求经 Serve 必须被拒。
func TestServiceHandlerHasNoGuardButServeDoes(t *testing.T) {
	e := newEnv(t, nil)
	r := newSvcRig(t)
	url := r.serve(t, nil)
	hostile := func(req *http.Request) {
		req.Header.Set("Origin", "https://example.com")
		req.Header.Set("Content-Type", "application/json")
	}
	do := func(base string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+kernelv1connect.KernelServiceGetStatusProcedure, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		hostile(req)
		req.Host = "evil.example"
		resp, err := httpClient(false, nil).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	if got := do(url); got != http.StatusOK {
		t.Errorf("无 guard 的 handler: 状态 = %d，期望 200（鉴权由前置层负责）", got)
	}
	if got := do(e.baseURL()); got != http.StatusForbidden {
		t.Errorf("Serve 的 guard 应拒绝（Host 不在白名单）: 状态 = %d", got)
	}
}

// 前置层经 WithClient / WithAuditMeta 注入的客户端类型与元数据进入插件审计与急停适配器的 context，
// 且与服务端字段同名的元数据键被丢弃；客户端自报的 DuoHelm-Client 头不得覆盖前置层固定的值。
func TestServiceHandlerAuditMetaAndClient(t *testing.T) {
	r := newSvcRig(t, "a")
	hc := &ctxCapture{HaltController: r.w}
	r.opts.HaltCtl = hc
	front := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := WithClient(req.Context(), ClientWeb)
			ctx = WithAuditMeta(ctx, map[string]any{
				"device_id": "dev-1", "role": "ops", "remote_addr": "192.0.2.7",
				"name": "伪造", "client": "cli", // 与服务端字段同名
			})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	}
	url := r.serve(t, front)
	c := kernelv1connect.NewKernelServiceClient(httpClient(false, map[string]string{ClientHeader: "cli"}), url)
	ctx := context.Background()

	if _, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: "a"})); err != nil {
		t.Fatal(err)
	}
	_, _, audits := r.w.snapshotState()
	want := map[string]any{"name": "a", "plugin_id": "id-a", "client": "web", "device_id": "dev-1", "role": "ops", "remote_addr": "192.0.2.7"}
	if len(audits) != 1 || audits[0].actor != ActorUser || audits[0].action != "plugin.start" || !reflect.DeepEqual(audits[0].payload, want) {
		t.Errorf("插件审计 = %+v，期望 payload %v", audits, want)
	}

	// 急停适配器的 context 同样带元数据；client 参数取前置层固定的 web，而不是请求头自报的 cli。
	if _, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "r"})); err != nil {
		t.Fatal(err)
	}
	if len(hc.metas) != 1 || !reflect.DeepEqual(hc.metas[0], map[string]any{
		"device_id": "dev-1", "role": "ops", "remote_addr": "192.0.2.7", "name": "伪造", "client": "cli",
	}) {
		t.Errorf("急停适配器收到的元数据 = %v", hc.metas)
	}
	if got := r.w.halts; len(got) != 1 || got[0].client != "web" {
		t.Errorf("急停 client = %+v，期望 web", got)
	}
}

// ctxCapture 记录急停调用收到的审计元数据。
type ctxCapture struct {
	HaltController
	mu    sync.Mutex
	metas []map[string]any
}

func (c *ctxCapture) Halt(ctx context.Context, actor, client, reason string) (HaltState, error) {
	c.mu.Lock()
	c.metas = append(c.metas, AuditMetaFrom(ctx))
	c.mu.Unlock()
	return c.HaltController.Halt(ctx, actor, client, reason)
}

// 没有前置层标注时，客户端类型取自 DuoHelm-Client 头（与 guard 同一口径）：认识的值保留，缺失与不认识的值是 unknown。
func TestServiceHandlerClientFallbackFromHeader(t *testing.T) {
	r := newSvcRig(t, "a")
	url := r.serve(t, nil)
	for header, want := range map[string]string{"cli": "cli", "web": "web", "": "unknown", "evil": "unknown"} {
		c := kernelv1connect.NewKernelServiceClient(httpClient(false, map[string]string{ClientHeader: header}), url)
		if _, err := c.Halt(context.Background(), connect.NewRequest(&kernelv1.HaltRequest{})); err != nil {
			t.Fatal(err)
		}
		r.w.mu.Lock()
		got := r.w.halts[len(r.w.halts)-1].client
		r.w.mu.Unlock()
		if got != want {
			t.Errorf("DuoHelm-Client=%q → client %q，期望 %q", header, got, want)
		}
	}
}

// 与本机控制 API 共用停用列表时，PluginLock 必须真的被两边的 handler 使用，保证读改写互斥。
func TestServiceHandlerUsesSharedPluginLock(t *testing.T) {
	r := newSvcRig(t, "a")
	lock := &countingLocker{}
	r.opts.PluginLock = lock
	url := r.serve(t, nil)
	c := kernelv1connect.NewKernelServiceClient(httpClient(false, nil), url)
	if _, err := c.StopPlugin(context.Background(), connect.NewRequest(&kernelv1.StopPluginRequest{Name: "a"})); err != nil {
		t.Fatal(err)
	}
	if lock.locks.Load() != 1 || lock.unlocks.Load() != 1 {
		t.Errorf("Lock/Unlock = %d/%d，期望 1/1", lock.locks.Load(), lock.unlocks.Load())
	}

	// Serve 同样遵守 Options.PluginLock。
	e2lock := &countingLocker{}
	e := newEnvOpts(t, nil, func(o *Options) { o.PluginLock = e2lock })
	e.w.plugins["a"] = &PluginInfo{Name: "a", PluginID: "id-a", State: PluginOff}
	if _, err := e.client().StopPlugin(context.Background(), connect.NewRequest(&kernelv1.StopPluginRequest{Name: "a"})); err != nil {
		t.Fatal(err)
	}
	if e2lock.locks.Load() != 1 {
		t.Errorf("Serve 未使用 Options.PluginLock: Lock = %d", e2lock.locks.Load())
	}
}

// 取消 StreamContext 后，经 handler 打开的事件流结束并释放订阅（调用方先取消它才能让自己的 http.Server.Shutdown 不被长流拖住）。
func TestServiceHandlerStreamContextEndsStreams(t *testing.T) {
	r := newSvcRig(t)
	url := r.serve(t, nil)
	c := kernelv1connect.NewKernelServiceClient(httpClient(false, nil), url)
	// WatchEvents 在服务端发出第一条消息前不会返回，所以在 goroutine 里发起，等订阅创建后再取消 StreamContext。
	type result struct {
		err error
	}
	done := make(chan result, 1)
	go func() {
		st, err := c.WatchEvents(context.Background(), connect.NewRequest(&kernelv1.WatchEventsRequest{}))
		if err == nil {
			for st.Receive() { // 排空到流结束
			}
			err = st.Err()
			_ = st.Close()
		}
		done <- result{err}
	}()
	sub := r.ev.next(t)
	r.cancel()
	select {
	case res := <-done:
		if res.err != nil {
			t.Errorf("流应正常结束: %v", res.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("取消 StreamContext 后事件流没有结束")
	}
	select {
	case <-sub.closedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("事件流结束后订阅没有关闭")
	}
}

// countingLocker 记录 Lock / Unlock 次数。
type countingLocker struct {
	mu             sync.Mutex
	locks, unlocks atomic.Int32
}

func (c *countingLocker) Lock()   { c.mu.Lock(); c.locks.Add(1) }
func (c *countingLocker) Unlock() { c.unlocks.Add(1); c.mu.Unlock() }
