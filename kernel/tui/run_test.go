package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	tea "github.com/charmbracelet/bubbletea"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

var testToken = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, apistate.TokenBytes))

// fakeKernel 是进程内假 KernelService：只监听 127.0.0.1，记录请求头与调用。
type fakeKernel struct {
	kernelv1connect.UnimplementedKernelServiceHandler

	mu      sync.Mutex
	calls   []string
	clients map[string]bool
	auths   map[string]bool
	listed  chan struct{} // 第一次 ListPlugins 之后关闭
	once    sync.Once

	stopHook func(ctx context.Context) // 非 nil 时 StopPlugin 先调用它（用于让请求挂起）
}

func (f *fakeKernel) record(name string) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	f.mu.Unlock()
}

func (f *fakeKernel) GetStatus(context.Context, *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	f.record("GetStatus")
	return connect.NewResponse(status("v-e2e", false)), nil
}

func (f *fakeKernel) ListPlugins(context.Context, *connect.Request[kernelv1.ListPluginsRequest]) (*connect.Response[kernelv1.ListPluginsResponse], error) {
	f.record("ListPlugins")
	f.once.Do(func() { close(f.listed) })
	return connect.NewResponse(&kernelv1.ListPluginsResponse{Plugins: threePlugins()}), nil
}

func (f *fakeKernel) StartPlugin(_ context.Context, r *connect.Request[kernelv1.StartPluginRequest]) (*connect.Response[kernelv1.StartPluginResponse], error) {
	f.record("StartPlugin:" + r.Msg.GetName())
	return connect.NewResponse(&kernelv1.StartPluginResponse{Plugin: plugin(r.Msg.GetName(), "x", kernelv1.PluginState_PLUGIN_STATE_STARTING, "")}), nil
}

func (f *fakeKernel) StopPlugin(ctx context.Context, r *connect.Request[kernelv1.StopPluginRequest]) (*connect.Response[kernelv1.StopPluginResponse], error) {
	f.record("StopPlugin:" + r.Msg.GetName())
	f.mu.Lock()
	hook := f.stopHook
	f.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return connect.NewResponse(&kernelv1.StopPluginResponse{Plugin: plugin(r.Msg.GetName(), "x", kernelv1.PluginState_PLUGIN_STATE_OFF, "")}), nil
}

func (f *fakeKernel) PausePlugin(_ context.Context, r *connect.Request[kernelv1.PausePluginRequest]) (*connect.Response[kernelv1.PausePluginResponse], error) {
	f.record("PausePlugin:" + r.Msg.GetName())
	return connect.NewResponse(&kernelv1.PausePluginResponse{Plugin: plugin(r.Msg.GetName(), "x", kernelv1.PluginState_PLUGIN_STATE_PAUSED, "")}), nil
}

// startKernel 启动假内核并写好状态文件，返回数据目录。
func startKernel(t *testing.T) (*fakeKernel, string) {
	t.Helper()
	fk := &fakeKernel{clients: map[string]bool{}, auths: map[string]bool{}, listed: make(chan struct{})}
	_, h := kernelv1connect.NewKernelServiceHandler(fk)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fk.mu.Lock()
		fk.clients[r.Header.Get("DuoHelm-Client")] = true
		fk.auths[r.Header.Get("Authorization")] = true
		fk.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	st := apistate.State{Addr: srv.Listener.Addr().String(), Token: testToken, PID: os.Getpid(), StartedAtNs: 1_700_000_000_000_000_000}
	if err := apistate.Write(dir, st); err != nil {
		t.Fatal(err)
	}
	return fk, dir
}

// syncBuf 是并发安全的输出缓冲（Bubble Tea 的渲染在自己的 goroutine 里写）。
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) Contains(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Contains(s.b.String(), sub)
}

// TestClientAPIAgainstFakeKernel 经真实的 kernel/client 与 Connect 对假内核验证适配器：快照与三种插件操作各打到对应的 RPC，
// 且请求带会话 Token 与客户端类型 tui。
func TestClientAPIAgainstFakeKernel(t *testing.T) {
	testsandbox.New(t)
	fk, dir := startKernel(t)
	c, err := client.Dial(context.Background(), client.Options{DataDir: dir, ClientType: client.TypeTUI})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	api := NewAPI(c)
	ctx := context.Background()
	snap, err := api.Snapshot(ctx)
	if err != nil || snap.Status.GetKernelVersion() != "v-e2e" || len(snap.Plugins) != 3 {
		t.Fatalf("Snapshot = %+v, %v", snap, err)
	}
	for _, op := range []PluginOp{OpStart, OpStop, OpPause} {
		p, err := api.PluginOp(ctx, op, "beta")
		if err != nil || p.GetName() != "beta" {
			t.Fatalf("PluginOp(%v) = %v, %v", op, p, err)
		}
	}
	if _, err := api.PluginOp(ctx, PluginOp(99), "beta"); err == nil {
		t.Error("未知操作应报错")
	}
	fk.mu.Lock()
	defer fk.mu.Unlock()
	want := "GetStatus,ListPlugins,StartPlugin:beta,StopPlugin:beta,PausePlugin:beta"
	if got := strings.Join(fk.calls, ","); got != want {
		t.Errorf("RPC 调用 = %s，期望 %s", got, want)
	}
	if len(fk.clients) != 1 || !fk.clients["tui"] || len(fk.auths) != 1 || !fk.auths["Bearer "+testToken] {
		t.Errorf("客户端类型 %v、鉴权头 %d 种", fk.clients, len(fk.auths))
	}
}

// TestRunProgramLoop 真正跑一遍 Bubble Tea 程序循环（输入输出注入，不需要 TTY）：
// 启动快照经真实客户端渲染出插件卡片，按 q 后 Run 返回 nil；调用方给的客户端类型被强制为 tui。
func TestRunProgramLoop(t *testing.T) {
	testsandbox.New(t)
	fk, dir := startKernel(t)
	in, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = in.Close() }) // 断言提前 Fatalf 时也要关管道
	out := &syncBuf{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, client.Options{DataDir: dir, ClientType: client.TypeCLI}, func() tea.Cmd { return nil },
			tea.WithInput(in), tea.WithOutput(out), tea.WithoutSignalHandler())
	}()
	select {
	case <-fk.listed:
	case err := <-done:
		t.Fatalf("程序提前结束: %v", err)
	case <-ctx.Done():
		t.Fatal("等待启动快照超时")
	}
	for !out.Contains("demo.gamma") { // 渲染在程序自己的 goroutine 里进行，等它出现
		select {
		case err := <-done:
			t.Fatalf("程序提前结束: %v", err)
		case <-ctx.Done():
			t.Fatal("等待界面渲染超时")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := inW.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v，期望 nil", err)
		}
	case <-ctx.Done():
		t.Fatal("按 q 后程序没有退出")
	}
	if !out.Contains("内核 v-e2e") || !out.Contains("已连接") {
		t.Error("状态栏应显示内核版本与已连接")
	}
	fk.mu.Lock()
	defer fk.mu.Unlock()
	if len(fk.clients) != 1 || !fk.clients["tui"] {
		t.Errorf("客户端类型 = %v，期望只有 tui", fk.clients)
	}
}

// TestRunQuitCancelsInFlightCalls 锁定退出路径：按 q 退出时父 ctx 并没有被取消，
// 在途的插件操作 RPC 必须由 run 自己派生的 ctx 及时中止，而不是挂到 60 秒的操作超时。
func TestRunQuitCancelsInFlightCalls(t *testing.T) {
	testsandbox.New(t)
	fk, dir := startKernel(t)
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	var startOnce, cancelOnce sync.Once
	fk.mu.Lock()
	fk.stopHook = func(ctx context.Context) {
		startOnce.Do(func() { close(started) })
		select {
		case <-ctx.Done():
			cancelOnce.Do(func() { close(cancelled) })
		case <-release:
		}
	}
	fk.mu.Unlock()
	t.Cleanup(func() { close(release) }) // 先于 srv.Close 执行（后进先出），保证挂起的处理器一定能退出

	in, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = in.Close() })
	out := &syncBuf{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, client.Options{DataDir: dir}, func() tea.Cmd { return nil },
			tea.WithInput(in), tea.WithOutput(out), tea.WithoutSignalHandler())
	}()
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case err := <-done:
			t.Fatalf("%s前程序已结束: %v", what, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("等待%s超时", what)
		}
	}
	for !out.Contains("demo.alpha") {
		select {
		case err := <-done:
			t.Fatalf("程序提前结束: %v", err)
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("等待界面渲染超时")
		}
	}
	if _, err := inW.Write([]byte("x")); err != nil { // 停用选中的 alpha：假内核让请求一直挂起
		t.Fatal(err)
	}
	wait(started, "插件操作请求到达假内核")
	if _, err := inW.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v，期望 nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("按 q 后程序没有退出")
	}
	wait(cancelled, "在途请求被取消")
	if ctx.Err() != nil {
		t.Fatal("测试前提不成立：父 ctx 不应已被取消")
	}
}

func TestRunDialErrors(t *testing.T) {
	testsandbox.New(t)
	if err := Run(context.Background(), client.Options{DataDir: t.TempDir()}); !errors.Is(err, client.ErrNotRunning) {
		t.Errorf("没有状态文件：%v，期望 ErrNotRunning", err)
	}
	if err := Run(context.Background(), client.Options{DataDir: "  "}); err == nil {
		t.Error("纯空白数据目录应报错")
	}
}
