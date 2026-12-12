package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

const statusProc = kernelv1connect.KernelServiceGetStatusProcedure

func TestGetStatus(t *testing.T) {
	e := newEnv(t, nil)
	e.src.mu.Lock()
	e.src.halt = HaltState{Halted: true, SinceNs: 123, Reason: "手动急停", ByClient: "cli"}
	e.src.plugins = PluginCounts{Off: 1, Starting: 2, Active: 3, Paused: 4, Failed: 5, Incompatible: 6}
	e.src.tasks = 7
	e.src.mu.Unlock()

	resp, err := e.client().GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	m := resp.Msg
	if m.GetKernelVersion() != "v-test" || m.GetApiVersion() != 1 || m.GetStartedAtNs() != testStart.UnixNano() || m.GetTaskCount() != 7 {
		t.Errorf("基本字段不符: %v", m)
	}
	if h := m.GetHalt(); !h.GetHalted() || h.GetSinceNs() != 123 || h.GetReason() != "手动急停" || h.GetByClient() != "cli" {
		t.Errorf("急停状态不符: %v", h)
	}
	if p := m.GetPlugins(); p.GetOff() != 1 || p.GetStarting() != 2 || p.GetActive() != 3 || p.GetPaused() != 4 || p.GetFailed() != 5 || p.GetIncompatible() != 6 {
		t.Errorf("插件计数不符: %v", p)
	}
	if got := readState(t, e.dir).StartedAtNs; got != testStart.UnixNano() {
		t.Errorf("状态文件的 started_at_ns = %d，期望注入时钟的时间 %d", got, testStart.UnixNano())
	}
}

func TestGetStatusStartedAtOption(t *testing.T) {
	testsandbox.New(t)
	src := &fakeSources{}
	explicit := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	srv, err := Serve(Options{DataDir: t.TempDir(), StartedAt: explicit, Clock: &fakeClock{t: testStart}, Halt: src, Plugins: src, Tasks: src})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	if got := srv.State().StartedAtNs; got != explicit.UnixNano() {
		t.Fatalf("StartedAt 显式给出时应优先于时钟: %d", got)
	}
}

// 读取任务数量失败是“未知”，必须报错，不能报成 0；错误信息不回显内部细节。
func TestGetStatusTaskCountFailureIsInternal(t *testing.T) {
	e := newEnv(t, nil)
	e.src.mu.Lock()
	e.src.taskErr = errors.New("sqlite: 数据库内部细节 /secret/path")
	e.src.mu.Unlock()
	_, err := e.client().GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("err = %v，期望 CodeInternal", err)
	}
	if strings.Contains(err.Error(), "secret/path") {
		t.Errorf("错误信息泄露内部细节: %v", err)
	}
	if !strings.Contains(e.logs.String(), "secret/path") {
		t.Errorf("内部错误应该写进日志: %s", e.logs.String())
	}
}

// 除 GetStatus 外的 RPC 在通过鉴权后都返回 CodeUnimplemented（M3.2b–d 才会实现）。
func TestOtherRPCsAreUnimplemented(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	ctx := context.Background()
	calls := map[string]func() error{
		"ListPlugins": func() error {
			_, err := c.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{}))
			return err
		},
		"StartPlugin": func() error {
			_, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{}))
			return err
		},
		"StopPlugin": func() error {
			_, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{}))
			return err
		},
		"PausePlugin": func() error {
			_, err := c.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{}))
			return err
		},
		"ListTasks": func() error { _, err := c.ListTasks(ctx, connect.NewRequest(&kernelv1.ListTasksRequest{})); return err },
		"ListTaskRuns": func() error {
			_, err := c.ListTaskRuns(ctx, connect.NewRequest(&kernelv1.ListTaskRunsRequest{}))
			return err
		},
		"ListAudit": func() error { _, err := c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{})); return err },
		"VerifyAudit": func() error {
			_, err := c.VerifyAudit(ctx, connect.NewRequest(&kernelv1.VerifyAuditRequest{}))
			return err
		},
		"GetHalt": func() error { _, err := c.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{})); return err },
		"Halt":    func() error { _, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{})); return err },
		"Resume":  func() error { _, err := c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{})); return err },
		"WatchEvents": func() error {
			st, err := c.WatchEvents(ctx, connect.NewRequest(&kernelv1.WatchEventsRequest{}))
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			for st.Receive() {
			}
			return st.Err()
		},
	}
	if len(calls) != 12 {
		t.Fatalf("应覆盖 GetStatus 之外的全部 12 个 RPC，实际 %d", len(calls))
	}
	for name, call := range calls {
		if err := call(); !isUnimplemented(err) {
			t.Errorf("%s: err = %v，期望 CodeUnimplemented", name, err)
		}
	}
}

func TestAuth(t *testing.T) {
	e := newEnv(t, nil)
	good := e.token()
	cases := []struct {
		name       string
		set        func(r *http.Request)
		wantStatus int
	}{
		{"无 Token", func(*http.Request) {}, 401},
		{"错 Token", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+strings.Repeat("A", len(good))) }, 401},
		{"Token 前缀正确但被截断", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+good[:len(good)-1]) }, 401},
		{"Token 后多一个字符", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+good+"A") }, 401},
		{"只有 Bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") }, 401},
		{"没有方案", func(r *http.Request) { r.Header.Set("Authorization", good) }, 401},
		{"Basic 方案", func(r *http.Request) { r.Header.Set("Authorization", "Basic "+good) }, 401},
		{"Token 放在别的头里", func(r *http.Request) { r.Header.Set("X-Token", good) }, 401},
		{"两个 Authorization 头", func(r *http.Request) {
			r.Header.Add("Authorization", "Bearer "+good)
			r.Header.Add("Authorization", "Bearer "+good)
		}, 401},
		{"对的 Token", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+good) }, 200},
		{"方案小写", func(r *http.Request) { r.Header.Set("Authorization", "bearer "+good) }, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := e.post(httpClient(false, nil), statusProc, tc.set)
			if status != tc.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d（响应 %s）", status, tc.wantStatus, body)
			}
			if tc.wantStatus == 401 {
				if !strings.Contains(body, `"unauthenticated"`) {
					t.Errorf("401 响应应是 Connect 错误码 unauthenticated: %s", body)
				}
				if strings.Contains(body, good) {
					t.Errorf("响应回显了 Token: %s", body)
				}
			}
		})
	}
}

// 三种线协议（Connect、gRPC、gRPC-Web）与一元 / 流方法，没有 Token 或 Token 错误时都是 CodeUnauthenticated，且早于 Unimplemented。
func TestUnauthenticatedAcrossProtocolsAndStreams(t *testing.T) {
	e := newEnv(t, nil)
	wrong := map[string]string{"Authorization": "Bearer wrong-token-value-1234567890"}
	protocols := map[string]struct {
		h2c  bool
		opts []connect.ClientOption
	}{
		"connect":  {false, nil},
		"grpc":     {true, []connect.ClientOption{connect.WithGRPC()}},
		"grpc-web": {false, []connect.ClientOption{connect.WithGRPCWeb()}},
	}
	for pname, p := range protocols {
		for hname, hdr := range map[string]map[string]string{"无 Token": nil, "错 Token": wrong} {
			t.Run(pname+"/"+hname, func(t *testing.T) {
				c := e.clientWith(httpClient(p.h2c, hdr), p.opts...)
				ctx := context.Background()
				_, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
				if connect.CodeOf(err) != connect.CodeUnauthenticated {
					t.Errorf("GetStatus err = %v，期望 CodeUnauthenticated", err)
				}
				_, err = c.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{}))
				if connect.CodeOf(err) != connect.CodeUnauthenticated {
					t.Errorf("ListPlugins err = %v，期望 CodeUnauthenticated（不能因未实现而先于鉴权）", err)
				}
				st, err := c.WatchEvents(ctx, connect.NewRequest(&kernelv1.WatchEventsRequest{}))
				if err == nil {
					defer func() { _ = st.Close() }()
					for st.Receive() {
					}
					err = st.Err()
				}
				if connect.CodeOf(err) != connect.CodeUnauthenticated {
					t.Errorf("WatchEvents err = %v，期望 CodeUnauthenticated（流方法同样受鉴权）", err)
				}
				if err != nil && strings.Contains(err.Error(), "wrong-token-value") {
					t.Errorf("错误信息回显了收到的 Token: %v", err)
				}
			})
		}
	}
	// 同样三种协议用对的 Token 能通过鉴权。
	for pname, p := range protocols {
		c := e.clientWith(httpClient(p.h2c, e.authHeader("cli")), p.opts...)
		if _, err := c.GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
			t.Errorf("%s 协议带对的 Token: %v", pname, err)
		}
	}
}

func TestHostValidation(t *testing.T) {
	e := newEnv(t, nil)
	_, port, err := net.SplitHostPort(e.srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		host string
		want int
	}{
		{"127.0.0.1:" + port, 200},
		{"localhost:" + port, 200},
		{"LocalHost:" + port, 200},
		{"[::1]:" + port, 200},
		{"evil.example.com:" + port, 403},
		{"evil.example.com", 403},
		{"127.0.0.1", 403},
		{"localhost", 403},
		{"127.0.0.1:1", 403},
		{"127.0.0.1:0" + port, 403},
		{"127.0.0.2:" + port, 403},
		{"0.0.0.0:" + port, 403},
		{"[::]:" + port, 403},
		{"localhost.evil.com:" + port, 403},
		{"127.0.0.1:" + port + ".evil.com", 403},
		{"user@127.0.0.1:" + port, 403},
	}
	for _, withToken := range []bool{true, false} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("token=%v/%q", withToken, tc.host), func(t *testing.T) {
				hdr := map[string]string{}
				if withToken {
					hdr = e.authHeader("cli")
				}
				status, body := e.post(httpClient(false, hdr), statusProc, func(r *http.Request) { r.Host = tc.host })
				want := tc.want
				if !withToken && want == 200 {
					want = 401 // Host 合法但没有 Token：只有鉴权失败
				}
				if status != want {
					t.Fatalf("Host %q：状态码 = %d，期望 %d（%s）", tc.host, status, want, body)
				}
			})
		}
	}
}

func TestOriginRejected(t *testing.T) {
	e := newEnv(t, nil)
	for name, origin := range map[string]string{
		"跨源":        "https://evil.example.com",
		"同源本机":      "http://127.0.0.1:1234",
		"null":      "null",
		"空值":        "",
		"带空格的空值":    " ",
		"file 源":    "file://",
		"localhost": "http://localhost",
	} {
		for _, withToken := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/token=%v", name, withToken), func(t *testing.T) {
				hdr := map[string]string{}
				if withToken {
					hdr = e.authHeader("cli")
				}
				status, body := e.post(httpClient(false, hdr), statusProc, func(r *http.Request) {
					r.Header["Origin"] = []string{origin} // 直接写 map：空值也要发出 Origin 头
				})
				if status != http.StatusForbidden {
					t.Fatalf("状态码 = %d，期望 403（%s）", status, body)
				}
			})
		}
	}
	// 没有 Origin 头的合法请求不受影响。
	if status, body := e.post(httpClient(false, e.authHeader("cli")), statusProc, nil); status != 200 {
		t.Fatalf("无 Origin 的合法请求状态码 = %d（%s）", status, body)
	}
}

// 非 Connect 请求（未知路径、GET）同样先过 Host / Origin / 鉴权，不会绕过中间件。
func TestGuardCoversEveryPath(t *testing.T) {
	e := newEnv(t, nil)
	for _, p := range []string{"/", "/nope", "/duohelm.kernel.v1.KernelService/", "/duohelm.kernel.v1.KernelService/Nope"} {
		status, _ := e.post(httpClient(false, nil), p, nil)
		if status != http.StatusUnauthorized {
			t.Errorf("无 Token 访问 %s: 状态码 = %d，期望 401", p, status)
		}
	}
	req, err := http.NewRequest(http.MethodGet, e.baseURL()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpClient(false, nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("无 Token GET /: 状态码 = %d，期望 401", resp.StatusCode)
	}
}

func TestParseClient(t *testing.T) {
	cases := map[string]string{
		"cli": "cli", "tui": "tui", "desktop": "desktop", "web": "web",
		"": "unknown", "CLI": "unknown", "Cli": "unknown", " cli": "unknown", "cli ": "unknown",
		"bogus": "unknown", "kernel": "unknown", "cli,tui": "unknown", "unknown": "unknown",
	}
	for in, want := range cases {
		if got := ParseClient(in); got != want {
			t.Errorf("ParseClient(%q) = %q，期望 %q", in, got, want)
		}
	}
	if got := ClientFrom(context.Background()); got != ClientUnknown {
		t.Errorf("没有经过中间件的 context 应是 unknown，实际 %q", got)
	}
}

// capturingHandler 记录处理器里看到的客户端类型。
type capturingHandler struct {
	kernelv1connect.KernelServiceHandler
	seen chan string
}

func (c *capturingHandler) GetStatus(ctx context.Context, req *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	c.seen <- ClientFrom(ctx)
	return c.KernelServiceHandler.GetStatus(ctx, req)
}

func TestClientTypeReachesHandler(t *testing.T) {
	var ch *capturingHandler
	e := newEnv(t, func(base kernelv1connect.KernelServiceHandler, _ *Server) kernelv1connect.KernelServiceHandler {
		ch = &capturingHandler{KernelServiceHandler: base, seen: make(chan string, 1)}
		return ch
	})
	cases := map[string]string{"cli": "cli", "tui": "tui", "desktop": "desktop", "web": "web", "": "unknown", "bogus": "unknown", "CLI": "unknown"}
	for header, want := range cases {
		hdr := e.authHeader(header)
		c := e.clientWith(httpClient(false, hdr))
		if _, err := c.GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
			t.Fatalf("DuoHelm-Client=%q: %v", header, err)
		}
		if got := <-ch.seen; got != want {
			t.Errorf("DuoHelm-Client=%q: 处理器看到 %q，期望 %q", header, got, want)
		}
	}
}

// 日志里不得出现 Token（对的、错的都不行），也不能出现在错误信息里；同时断言日志确实记录了拒绝事件，避免空断言。
func TestTokenNeverLogged(t *testing.T) {
	e := newEnv(t, nil)
	good := e.token()
	wrong := "wrong-" + strings.Repeat("Z", 40)
	hc := httpClient(false, map[string]string{"Authorization": "Bearer " + wrong})
	var errTexts []string
	if _, err := e.clientWith(hc).GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		errTexts = append(errTexts, err.Error())
	}
	if _, err := e.client().GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatal(err)
	}
	e.post(httpClient(false, e.authHeader("cli")), statusProc, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example.com") })
	e.post(httpClient(false, e.authHeader("cli")), statusProc, func(r *http.Request) { r.Host = "evil.example.com" })
	e.srv.log.Info("State 作为日志属性", "state", e.srv.State())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	logs := e.logs.String()
	for _, want := range []string{"鉴权失败", "Origin", "Host", "已启动", "已停止"} {
		if !strings.Contains(logs, want) {
			t.Errorf("日志里应有 %q，实际:\n%s", want, logs)
		}
	}
	for _, secret := range []string{good, wrong} {
		if strings.Contains(logs, secret) {
			t.Errorf("日志泄露了 Token:\n%s", logs)
		}
		for _, et := range errTexts {
			if strings.Contains(et, secret) {
				t.Errorf("错误信息泄露了 Token: %s", et)
			}
		}
	}
}

func TestTokenFormatAndRotation(t *testing.T) {
	a := newEnv(t, nil)
	b := newEnv(t, nil)
	for _, e := range []*env{a, b} {
		tok := e.token()
		raw, err := base64.RawURLEncoding.Strict().DecodeString(tok)
		if err != nil || len(raw) != 32 || len(tok) != 43 || strings.ContainsAny(tok, "=+/") {
			t.Fatalf("token 必须是 32 字节的 Base64URL 无填充编码: %q (%v)", tok, err)
		}
	}
	if a.token() == b.token() {
		t.Fatal("不同实例的 Token 必须不同（每次启动轮换）")
	}
}

func TestStateFileMatchesServer(t *testing.T) {
	e := newEnv(t, nil)
	got := readState(t, e.dir)
	if got != e.srv.State() {
		t.Fatalf("状态文件 %+v 与服务状态 %+v 不一致", got.Redacted(), e.srv.State().Redacted())
	}
	if got.PID != os.Getpid() || !strings.HasPrefix(got.Addr, "127.0.0.1:") || got.Addr != e.srv.Addr() {
		t.Fatalf("状态文件内容不符: %v", got)
	}
}

func TestIPv6Loopback(t *testing.T) {
	testsandbox.New(t)
	src := &fakeSources{}
	dir := t.TempDir()
	srv, err := Serve(Options{DataDir: dir, ListenAddr: "[::1]:0", Halt: src, Plugins: src, Tasks: src})
	if err != nil {
		t.Skipf("本机没有可用的 IPv6 回环，跳过: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	if !strings.HasPrefix(srv.Addr(), "[::1]:") {
		t.Fatalf("addr = %s", srv.Addr())
	}
	c := kernelv1connect.NewKernelServiceClient(httpClient(false, map[string]string{"Authorization": "Bearer " + srv.State().Token}), "http://"+srv.Addr())
	if _, err := c.GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("经状态文件里的 [::1] 地址调用: %v", err)
	}
	if got := readState(t, dir); got.Addr != srv.Addr() {
		t.Fatalf("状态文件 addr = %s", got.Addr)
	}
}

func TestListenAddrMustBeLoopbackLiteral(t *testing.T) {
	src := &fakeSources{}
	for _, addr := range []string{
		"0.0.0.0:0", ":0", "[::]:0", "192.168.1.10:0", "10.0.0.1:8080", "8.8.8.8:0",
		"localhost:0", "example.com:80", "127.0.0.2:0", "127.0.0.1", "[::1%lo]:0", "[::ffff:127.0.0.1]:0", "garbage",
	} {
		t.Run(addr, func(t *testing.T) {
			testsandbox.New(t)
			dir := t.TempDir()
			srv, err := Serve(Options{DataDir: dir, ListenAddr: addr, Halt: src, Plugins: src, Tasks: src})
			if err == nil {
				_ = srv.Shutdown(context.Background())
				t.Fatalf("监听地址 %q 必须被拒绝", addr)
			}
			if _, rerr := apistate.Read(dir); !errors.Is(rerr, apistate.ErrNotRunning) {
				t.Fatalf("被拒绝后不应留下状态文件: %v", rerr)
			}
		})
	}
}

func TestOptionsValidation(t *testing.T) {
	testsandbox.New(t)
	src := &fakeSources{}
	dir := t.TempDir()
	cases := map[string]Options{
		"没有数据目录":      {Halt: src, Plugins: src, Tasks: src},
		"没有 Halt":     {DataDir: dir, Plugins: src, Tasks: src},
		"没有 Plugins":  {DataDir: dir, Halt: src, Tasks: src},
		"没有 Tasks":    {DataDir: dir, Halt: src, Plugins: src},
		"数据目录不存在":     {DataDir: dir + "/missing", Halt: src, Plugins: src, Tasks: src},
		"Token 随机源失败": {DataDir: dir, Halt: src, Plugins: src, Tasks: src, tokenSource: strings.NewReader("short")},
	}
	for name, o := range cases {
		srv, err := Serve(o)
		if err == nil {
			_ = srv.Shutdown(context.Background())
			t.Errorf("%s：必须返回错误", name)
		}
	}
	if _, err := apistate.Read(dir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Fatalf("启动失败不应留下状态文件: %v", err)
	}
}

func TestShutdownRemovesStateFileAndStopsListening(t *testing.T) {
	e := newEnv(t, nil)
	addr := e.srv.Addr()
	if err := e.srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := apistate.Read(e.dir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Fatalf("Shutdown 后状态文件应已删除: %v", err)
	}
	select {
	case <-e.srv.Done():
	default:
		t.Fatal("Shutdown 返回后服务循环应已退出")
	}
	if err := e.srv.Err(); err != nil {
		t.Fatalf("正常停机 Err = %v", err)
	}
	if _, err := httpClient(false, nil).Get("http://" + addr + "/"); err == nil {
		t.Fatal("停机后端口不应再接受连接")
	}
	// 幂等：重复调用返回同一结果、不 panic。
	if err := e.srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("第二次 Shutdown: %v", err)
	}
}

// 状态文件已被新实例覆盖时，旧实例停机不得删除它。
func TestShutdownKeepsReplacedStateFile(t *testing.T) {
	e := newEnv(t, nil)
	fresh := e.srv.State()
	fresh.Token = base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("N", 32)))
	fresh.PID++
	if err := apistate.Write(e.dir, fresh); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, err := apistate.Read(e.dir); err != nil || got != fresh {
		t.Fatalf("新实例的状态文件被误删或改动: %v, %v", got.Redacted(), err)
	}
}

// 有活跃服务端流时 Shutdown 必须先结束流再停 HTTP，迅速返回（远小于传入的超时），流以正常结束收场，handler 无残留。
func TestShutdownWithActiveStreamsIsFast(t *testing.T) {
	for _, h2c := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2c=%v", h2c), func(t *testing.T) {
			var bs *blockingStream
			e := newEnv(t, func(base kernelv1connect.KernelServiceHandler, s *Server) kernelv1connect.KernelServiceHandler {
				bs = newBlockingStream(base, s)
				return bs
			})
			c := e.clientWith(httpClient(h2c, e.authHeader("cli")))
			const streams = 3
			var open []*connect.ServerStreamForClient[kernelv1.WatchEventsResponse]
			for range streams {
				st, err := c.WatchEvents(context.Background(), connect.NewRequest(&kernelv1.WatchEventsRequest{}))
				if err != nil {
					t.Fatal(err)
				}
				if !st.Receive() { // 收到第一条消息，说明流已建立
					t.Fatalf("流没有建立: %v", st.Err())
				}
				open = append(open, st)
			}
			if got := bs.active.Load(); got != streams {
				t.Fatalf("活跃流 = %d，期望 %d", got, streams)
			}

			const timeout = 20 * time.Second
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			start := time.Now()
			err := e.srv.Shutdown(ctx)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("Shutdown: %v（耗时 %v）", err, elapsed)
			}
			if elapsed > timeout/4 {
				t.Fatalf("Shutdown 耗时 %v，应远小于传入的超时 %v", elapsed, timeout)
			}
			if got := bs.active.Load(); got != 0 {
				t.Fatalf("Shutdown 返回后仍有 %d 个流 handler 未退出（goroutine 泄漏）", got)
			}
			for i, st := range open {
				for st.Receive() {
				}
				if err := st.Err(); err != nil {
					t.Errorf("流 %d 应正常结束，实际 err = %v", i, err)
				}
				_ = st.Close()
			}
			if _, err := apistate.Read(e.dir); !errors.Is(err, apistate.ErrNotRunning) {
				t.Errorf("状态文件应已删除: %v", err)
			}
		})
	}
}

// 不遵守约定的 handler（不看流级 context）会拖住 http Shutdown：超过期限后强制关闭，返回超时错误，但状态文件仍然被删除。
func TestShutdownDeadlineStillRemovesStateFile(t *testing.T) {
	var bs *blockingStream
	e := newEnv(t, func(base kernelv1connect.KernelServiceHandler, s *Server) kernelv1connect.KernelServiceHandler {
		bs = newBlockingStream(base, s)
		bs.ignoreShutdown = true
		return bs
	})
	t.Cleanup(func() {
		select {
		case <-bs.release:
		default:
			close(bs.release)
		}
	})
	st, err := e.client().WatchEvents(context.Background(), connect.NewRequest(&kernelv1.WatchEventsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if !st.Receive() {
		t.Fatalf("流没有建立: %v", st.Err())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	e.expectShutdownErr = true
	err = e.srv.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown err = %v，期望包含 DeadlineExceeded", err)
	}
	if _, rerr := apistate.Read(e.dir); !errors.Is(rerr, apistate.ErrNotRunning) {
		t.Fatalf("超时后状态文件仍应被删除: %v", rerr)
	}
}

// Shutdown 的顺序：停机期间新请求不再被接受之前，流已经被取消——这里直接验证 StreamContext 在 Shutdown 开始时被取消，
// 且从已取消的请求 context 派生的流同样结束。
func TestStreamContext(t *testing.T) {
	e := newEnv(t, nil)
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel := e.srv.StreamContext(parent)
	defer cancel()
	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("父 context 取消后流 context 应结束")
	}

	ctx2, cancel2 := e.srv.StreamContext(context.Background())
	defer cancel2()
	if ctx2.Err() != nil {
		t.Fatal("Shutdown 之前流 context 不应被取消")
	}
	if err := e.srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 流 context 由 context.AfterFunc 在独立 goroutine 里取消，Shutdown 返回时不保证已经取消：只要求很快被取消。
	// 这里的超时只是防止测试永远挂住，不是对延迟的断言。
	select {
	case <-ctx2.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown 之后流 context 必须被取消")
	}
}

func TestHTTP2CleartextAndHTTP1(t *testing.T) {
	e := newEnv(t, nil)
	for _, h2c := range []bool{false, true} {
		req, err := http.NewRequest(http.MethodPost, e.baseURL()+statusProc, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range e.authHeader("cli") {
			req.Header.Set(k, v)
		}
		resp, err := httpClient(h2c, nil).Do(req)
		if err != nil {
			t.Fatalf("h2c=%v: %v", h2c, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		wantMajor := 1
		if h2c {
			wantMajor = 2
		}
		if resp.StatusCode != 200 || resp.ProtoMajor != wantMajor {
			t.Errorf("h2c=%v: 状态 %d 协议 HTTP/%d，期望 200 与 HTTP/%d", h2c, resp.StatusCode, resp.ProtoMajor, wantMajor)
		}
	}
}

func TestRequestLimits(t *testing.T) {
	e := newEnv(t, nil)
	// 超大请求体被拒绝，不会被当作正常请求处理。
	big := `{"x":"` + strings.Repeat("a", maxRequestBytes+1024) + `"}`
	req, err := http.NewRequest(http.MethodPost, e.baseURL()+statusProc, strings.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient(false, e.authHeader("cli")).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Errorf("超过 %d 字节的请求体不应成功", maxRequestBytes)
	}
	// 超大请求头被拒绝（431 或连接被关闭）。
	status, _ := e.post(httpClient(false, e.authHeader("cli")), statusProc, func(r *http.Request) {
		r.Header.Set("X-Big", strings.Repeat("a", maxHeaderBytes*2))
	})
	if status == 200 {
		t.Errorf("超过 MaxHeaderBytes 的请求头不应成功")
	}
}
