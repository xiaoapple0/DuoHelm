package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

const (
	echoContract = "duohelm.echo.v1"
	echoName     = "echo-dir" // 在 Manager 里的登记名，刻意与清单 ID 不同
)

// connFixture 是一个已启用并 active 的模拟插件和取到的业务连接。
type connFixture struct {
	*fixture
	m    *Manager
	s    *Supervisor
	conn *PluginConn
}

// addPlugin 登记（不启动）一个插件。
func addPlugin(t *testing.T, m *Manager, name string, f *fixture, o Options) *Supervisor {
	t.Helper()
	s := f.newSupervisor(o)
	if err := m.Add(name, s); err != nil {
		t.Fatal(err)
	}
	return s
}

func waitConn(t *testing.T, m *Manager) *PluginConn {
	t.Helper()
	c, err := m.WaitConn(ctxTimeout(t, 30*time.Second), echoContract)
	if err != nil {
		t.Fatalf("WaitConn: %v", err)
	}
	return c
}

func newConnFixture(t *testing.T, modes ...string) *connFixture {
	t.Helper()
	return newTunedConnFixture(t, nil, modes...)
}

func newTunedConnFixture(t *testing.T, tune func(*Options), modes ...string) *connFixture {
	t.Helper()
	if len(modes) == 0 {
		modes = []string{modeOK}
	}
	f := newFixture(t, "")
	m := NewManager()
	o := f.opts(modes...)
	if tune != nil {
		tune(&o)
	}
	s := addPlugin(t, m, echoName, f, o)
	mustStart(t, s)
	return &connFixture{fixture: f, m: m, s: s, conn: waitConn(t, m)}
}

func (c *connFixture) client() echov1.EchoServiceClient { return echov1.NewEchoServiceClient(c.conn) }

// echo 经 conn 调一次 Echo。
func echo(t *testing.T, conn *PluginConn, msg string) (string, error) {
	t.Helper()
	resp, err := echov1.NewEchoServiceClient(conn).Echo(ctxTimeout(t, 20*time.Second), &echov1.EchoRequest{Message: msg})
	return resp.GetMessage(), err
}

func mustEcho(t *testing.T, conn *PluginConn, msg string) string {
	t.Helper()
	got, err := echo(t, conn, msg)
	if err != nil {
		t.Fatalf("Echo(%q): %v", msg, err)
	}
	return got
}

type echoStream = grpc.BidiStreamingClient[echov1.EchoStreamRequest, echov1.EchoStreamResponse]

func openStream(ctx context.Context, t *testing.T, conn *PluginConn) echoStream {
	t.Helper()
	s, err := echov1.NewEchoServiceClient(conn).EchoStream(ctx)
	if err != nil {
		t.Fatalf("EchoStream: %v", err)
	}
	return s
}

func roundTrip(t *testing.T, s echoStream, msg string) {
	t.Helper()
	if err := s.Send(&echov1.EchoStreamRequest{Message: msg}); err != nil {
		t.Fatalf("Send(%q): %v", msg, err)
	}
	got, err := s.Recv()
	if err != nil || got.GetMessage() != msg {
		t.Fatalf("Recv = %v, %v，期望 %q", got, err, msg)
	}
}

// drain 在后台读流直到出错，返回那个错误。
func drain(s echoStream) <-chan error {
	done := make(chan error, 1)
	go func() {
		for {
			if _, err := s.Recv(); err != nil {
				done <- err
				return
			}
		}
	}()
	return done
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("30 秒内没有等到%s", what)
		var zero T
		return zero
	}
}

// waitStreams 等连接上尚未释放资源的流个数变为 want。
func waitStreams(t *testing.T, c *PluginConn, want int32) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for c.live.streams.Load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("未释放的流个数 = %d，期望 %d", c.live.streams.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assertUnavailable 断言 err 是“连接失效”错误。
func assertUnavailable(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrPluginUnavailable) || status.Code(err) != codes.Unavailable {
		t.Errorf("err = %v（code=%v），期望 ErrPluginUnavailable 且 code=Unavailable", err, status.Code(err))
	}
}

func allowedOptions(header, trailer *metadata.MD) []grpc.CallOption {
	return []grpc.CallOption{
		grpc.StaticMethod(), grpc.Header(header), grpc.Trailer(trailer),
		grpc.MaxCallRecvMsgSize(1 << 20), grpc.MaxCallSendMsgSize(1 << 20), grpc.WaitForReady(true),
	}
}

func TestConnCallsPluginByContract(t *testing.T) {
	f := newFixture(t, "")
	m := NewManager()
	s := addPlugin(t, m, echoName, f, f.opts(modeOK))
	mustStart(t, s)
	f.waitState(s, StateActive)
	// 看到 active 的人一定能立刻取到连接。
	conn, err := m.Conn(echoContract)
	if err != nil {
		t.Fatalf("active 之后 Conn: %v", err)
	}
	if conn.PluginID() != testPluginID || conn.Err() != nil {
		t.Fatalf("PluginID = %q、Err = %v，期望清单 ID %q 且连接有效", conn.PluginID(), conn.Err(), testPluginID)
	}
	client := echov1.NewEchoServiceClient(conn)

	var header, trailer metadata.MD
	resp, err := client.Echo(ctxTimeout(t, 20*time.Second), &echov1.EchoRequest{Message: "hi"}, allowedOptions(&header, &trailer)...)
	if err != nil || resp.GetMessage() != "hi" {
		t.Fatalf("Echo = %v, %v", resp, err)
	}
	if !slices.Equal(header.Get("x-echo-header"), []string{"h"}) || !slices.Equal(trailer.Get("x-echo-trailer"), []string{"t"}) {
		t.Errorf("响应元数据没有透传：header=%v trailer=%v", header, trailer)
	}

	stream, err := client.EchoStream(ctxTimeout(t, 20*time.Second), allowedOptions(&header, &trailer)...)
	if err != nil {
		t.Fatalf("EchoStream: %v", err)
	}
	roundTrip(t, stream, "one")
	roundTrip(t, stream, "two")
	if _, err := stream.Header(); err != nil {
		t.Errorf("Header: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("流应以 io.EOF 结束，实际 %v", err)
	}
}

func TestConnReportsWhyUnavailable(t *testing.T) {
	assertWhy := func(t *testing.T, m *Manager, want error) {
		t.Helper()
		c, err := m.Conn(echoContract)
		if c != nil || !errors.Is(err, want) {
			t.Errorf("Conn = %v, %v，期望 %v", c, err, want)
		}
	}
	setup := func(t *testing.T, tune func(*Options), modes ...string) (*fixture, *Manager, *Supervisor) {
		t.Helper()
		f := newFixture(t, "")
		m := NewManager()
		o := f.opts(modes...)
		if tune != nil {
			tune(&o)
		}
		return f, m, addPlugin(t, m, echoName, f, o)
	}

	t.Run("没有任何插件", func(t *testing.T) { assertWhy(t, NewManager(), ErrNoProvider) })
	t.Run("从未启动", func(t *testing.T) {
		_, m, _ := setup(t, nil, modeOK)
		assertWhy(t, m, ErrNoProvider)
	})
	t.Run("停用与用户暂停", func(t *testing.T) {
		f, m, s := setup(t, nil, modeOK)
		mustStart(t, s)
		f.waitState(s, StateActive)
		if err := s.Stop(); err != nil {
			t.Fatal(err)
		}
		assertWhy(t, m, ErrNoProvider)
		mustStart(t, s)
		f.waitState(s, StateActive)
		if err := s.Pause(); err != nil {
			t.Fatal(err)
		}
		assertWhy(t, m, ErrNoProvider)
	})
	t.Run("启动失败", func(t *testing.T) {
		f, m, s := setup(t, nil, modeBadID)
		mustStart(t, s)
		f.waitState(s, StateFailed)
		assertWhy(t, m, ErrNoProvider)
	})
	t.Run("不兼容", func(t *testing.T) {
		_, m, s := setup(t, func(o *Options) { o.KernelContracts = map[string]manifest.SemVer{} }, modeOK)
		if err := s.Start(); !errors.Is(err, ErrNotStarted) {
			t.Fatalf("Start = %v，期望 ErrNotStarted", err)
		}
		assertWhy(t, m, ErrNoProvider)
	})
	t.Run("启动中", func(t *testing.T) {
		f, m, s := setup(t, nil, modeNeverReady)
		mustStart(t, s)
		f.waitMarker("pid-1")
		assertWhy(t, m, ErrPluginUnavailable)
	})
	t.Run("退避中", func(t *testing.T) {
		f, m, s := setup(t, func(o *Options) { o.BackoffInitial, o.BackoffMax = time.Hour, time.Hour }, modeCrashAtStart)
		mustStart(t, s)
		f.waitWithin(s, 30*time.Second, "退避", func(st Status) bool { return st.InBackoff })
		assertWhy(t, m, ErrPluginUnavailable)
	})
}

func TestConnRejectsAmbiguousProviders(t *testing.T) {
	for _, mode := range []string{modeOK, modeNeverReady} {
		t.Run("第二个插件为 "+mode, func(t *testing.T) {
			c := newConnFixture(t)
			g := c.sub("second")
			other := addPlugin(t, c.m, "another-dir", g, g.opts(mode))
			mustStart(t, other)
			if mode == modeOK {
				g.waitState(other, StateActive)
			} else {
				g.waitMarker("pid-1")
			}

			conn, err := c.m.Conn(echoContract)
			if conn != nil || !errors.Is(err, ErrAmbiguousProvider) || !strings.Contains(err.Error(), "another-dir, "+echoName) {
				t.Errorf("Conn = %v, %v，期望 ErrAmbiguousProvider 并按名字排序列出两个登记名", conn, err)
			}
			if _, err := c.m.WaitConn(ctxTimeout(t, 30*time.Second), echoContract); !errors.Is(err, ErrAmbiguousProvider) {
				t.Errorf("WaitConn 应立即返回冲突，实际 %v", err)
			}
			mustEcho(t, c.conn, "已取得的连接不因后来的冲突而失效")

			if err := other.Stop(); err != nil {
				t.Fatal(err)
			}
			conn, err = c.m.Conn(echoContract)
			if err != nil {
				t.Fatalf("停用其中一个后应恢复可用: %v", err)
			}
			mustEcho(t, conn, "ok")
		})
	}
}

// 挂着持续推送的流时停用：连接必须在 Shutdown RPC 之前失效。模拟插件用 GracefulStop 退出，
// 流不结束它就退不出来，只能靠超时强杀。
func TestStopRevokesConnBeforeShutdown(t *testing.T) {
	// 时限放宽：-race 下插件进程退出本身就可能要一两秒；挂着流时 GracefulStop 永远不返回，放宽不影响判定。
	c := newTunedConnFixture(t, func(o *Options) { o.ShutdownTimeout = 10 * time.Second })
	stream := openStream(context.Background(), t, c.conn)
	roundTrip(t, stream, "push")
	ended := drain(stream)

	if err := c.s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	assertUnavailable(t, receive(t, ended, "推送流结束"))
	select {
	case <-c.conn.Done():
	default:
		t.Error("Stop 返回后 Done 应已关闭")
	}
	if !errors.Is(c.conn.Err(), ErrPluginUnavailable) {
		t.Errorf("Err = %v", c.conn.Err())
	}
	if c.readMarker("shutdown-rpc-1") == "" {
		t.Error("插件应收到 Shutdown RPC")
	}
	if logs := c.logs.String(); strings.Contains(logs, "未在 Shutdown 时限内退出") || strings.Contains(logs, "Shutdown RPC 失败") {
		t.Errorf("插件应自行退出，不应走到超时强杀：\n%s", logs)
	}
	_, err := echo(t, c.conn, "after stop")
	assertUnavailable(t, err)
	_, err = c.client().EchoStream(ctxTimeout(t, 10*time.Second))
	assertUnavailable(t, err)
	if _, err := c.m.Conn(echoContract); !errors.Is(err, ErrNoProvider) {
		t.Errorf("停用后 Conn = %v，期望 ErrNoProvider", err)
	}
}

func TestCrashRevokesConnAndWaitConnReturnsNewOne(t *testing.T) {
	c := newConnFixture(t)
	if _, err := echo(t, c.conn, "crash"); err == nil {
		t.Fatal("crash 指令应让调用失败")
	}
	receive(t, c.conn.Done(), "旧连接失效")
	next := waitConn(t, c.m)
	if next.live == c.conn.live {
		t.Fatal("WaitConn 返回了旧连接")
	}
	mustEcho(t, next, "new")
	if !errors.Is(c.conn.Err(), ErrPluginUnavailable) || next.Err() != nil {
		t.Errorf("旧连接 Err = %v，新连接 Err = %v", c.conn.Err(), next.Err())
	}
	_, err := echo(t, c.conn, "stale")
	assertUnavailable(t, err)
}

func TestWaitConn(t *testing.T) {
	type result struct {
		c   *PluginConn
		err error
	}
	wait := func(ctx context.Context, m *Manager) <-chan result {
		ch := make(chan result, 1)
		go func() {
			c, err := m.WaitConn(ctx, echoContract)
			ch <- result{c, err}
		}()
		return ch
	}
	stillWaiting := func(t *testing.T, ch <-chan result) {
		t.Helper()
		select {
		case r := <-ch:
			t.Fatalf("WaitConn 应仍在等待，实际返回 %v, %v", r.c, r.err)
		case <-time.After(100 * time.Millisecond):
		}
	}

	t.Run("被后来的登记与启动唤醒", func(t *testing.T) {
		f := newFixture(t, "")
		m := NewManager()
		ch := wait(ctxTimeout(t, 30*time.Second), m)
		stillWaiting(t, ch)
		s := addPlugin(t, m, echoName, f, f.opts(modeOK))
		stillWaiting(t, ch)
		mustStart(t, s)
		r := receive(t, ch, "WaitConn 返回")
		if r.err != nil {
			t.Fatal(r.err)
		}
		mustEcho(t, r.c, "woken")
	})
	t.Run("ctx 结束时带上不可用原因", func(t *testing.T) {
		f := newFixture(t, "")
		m := NewManager()
		check := func(reason error) {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			c, err := m.WaitConn(ctx, echoContract)
			if c != nil || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, reason) {
				t.Errorf("WaitConn = %v, %v，期望同时满足 DeadlineExceeded 与 %v", c, err, reason)
			}
		}
		check(ErrNoProvider)
		s := addPlugin(t, m, echoName, f, f.opts(modeNeverReady))
		mustStart(t, s)
		check(ErrPluginUnavailable)
	})
	t.Run("ctx 已结束时不返回可用连接", func(t *testing.T) {
		c := newConnFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		conn, err := c.m.WaitConn(ctx, echoContract)
		if conn != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("WaitConn = %v, %v，期望 nil 与 context.Canceled", conn, err)
		}
	})
}

func TestConnRejectsForeignMethods(t *testing.T) {
	c := newConnFixture(t)
	assertRejected := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrContractNotCallable) {
			t.Errorf("err = %v，期望 ErrContractNotCallable", err)
		}
	}
	_, err := pluginv1.NewPluginLifecycleClient(c.conn).Shutdown(ctxTimeout(t, 10*time.Second), &pluginv1.ShutdownRequest{})
	assertRejected(err)
	for _, method := range []string{
		pluginv1.PluginLifecycle_Shutdown_FullMethodName,
		"/duohelm.echo.v2.EchoService/EchoStream", // 另一版本的契约
	} {
		_, err := c.conn.NewStream(ctxTimeout(t, 10*time.Second), &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method)
		assertRejected(err)
	}
	for _, contract := range []string{"", manifest.LifecycleContract} {
		_, err := c.m.Conn(contract)
		assertRejected(err)
		_, err = c.m.WaitConn(ctxTimeout(t, 30*time.Second), contract)
		assertRejected(err)
	}
	mustEcho(t, c.conn, "still fine")
	if st := c.s.Status(); st.State != StateActive || st.Launches != 1 || c.readMarker("shutdown-rpc-1") != "" {
		t.Errorf("插件应仍为 active 且没收到 Shutdown：%+v", st)
	}
}

func TestMethodOfContract(t *testing.T) {
	for method, want := range map[string]bool{
		"/duohelm.echo.v1.EchoService/Echo":    true,
		"duohelm.echo.v1.EchoService/Echo":     false,
		"/duohelm.echo.v1x.EchoService/Echo":   false,
		"/duohelm.echo.v1.sub.EchoService/E":   false,
		"/duohelm.echo.v1./Echo":               false,
		"/duohelm.echo.v1.EchoService/":        false,
		"/duohelm.echo.v1.EchoService":         false,
		"/duohelm.echo.v1.EchoService/a/b":     false,
		"/duohelm.echo.v1.EchoService/a.b":     false,
		"/DuoHelm.echo.v1.EchoService/Echo":    false,
		"/duohelm.plugin.v1.PluginLifecycle/X": false,
	} {
		if got := methodOfContract(method, echoContract); got != want {
			t.Errorf("methodOfContract(%q) = %v，期望 %v", method, got, want)
		}
	}
	// 契约名是另一个契约名的前缀时不越界。
	if methodOfContract(pluginv1.PluginLifecycle_Shutdown_FullMethodName, "duohelm") {
		t.Error("duohelm 不应能调用 duohelm.plugin.v1 的方法")
	}
}

// sessionToken 读取模拟插件记下的本次会话 Token 明文。
func (c *connFixture) sessionToken() string { return c.waitMarker("token-1") }

func TestConnErrorsRedactToken(t *testing.T) {
	c := newConnFixture(t)
	token := c.sessionToken()
	check := func(t *testing.T, err error) {
		t.Helper()
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("code = %v（%v），期望保持 FailedPrecondition", status.Code(err), err)
		}
		st := status.Convert(err)
		if len(st.Details()) != 0 {
			t.Errorf("status details 不应透传：%d 项", len(st.Details()))
		}
		texts := []string{err.Error(), fmt.Sprintf("%+v", err), st.Message(), fmt.Sprint(st.Proto())}
		for e := err; e != nil; e = errors.Unwrap(e) {
			texts = append(texts, e.Error())
		}
		for _, s := range texts {
			if strings.Contains(s, token) {
				t.Fatal("错误里出现了会话 Token")
			}
		}
		if !strings.Contains(st.Message(), redacted) {
			t.Errorf("message = %q，期望 Token 被替换", st.Message())
		}
	}
	t.Run("一元", func(t *testing.T) {
		_, err := echo(t, c.conn, "leak")
		check(t, err)
	})
	t.Run("流", func(t *testing.T) {
		stream := openStream(ctxTimeout(t, 20*time.Second), t, c.conn)
		if err := stream.Send(&echov1.EchoStreamRequest{Message: "leak"}); err != nil {
			t.Fatal(err)
		}
		_, err := stream.Recv()
		check(t, err)
	})
}

func TestConnStreamContextHidesToken(t *testing.T) {
	c := newConnFixture(t)
	token := c.sessionToken()
	ctx := metadata.AppendToOutgoingContext(ctxTimeout(t, 20*time.Second), "x-caller", "keep")
	stream := openStream(ctx, t, c.conn)
	check := func(when string) {
		t.Helper()
		md, _ := metadata.FromOutgoingContext(stream.Context())
		if len(md.Get("authorization")) != 0 {
			t.Errorf("%s：Context() 里带有 authorization", when)
		}
		for _, vals := range md {
			for _, v := range vals {
				if strings.Contains(v, token) {
					t.Errorf("%s：Context() 的出站元数据含会话 Token", when)
				}
			}
		}
		if !slices.Equal(md.Get("x-caller"), []string{"keep"}) {
			t.Errorf("%s：调用方自己的元数据丢了：%v", when, md.Get("x-caller"))
		}
	}
	check("流建立后")
	roundTrip(t, stream, "hello") // 插件能正常应答，说明 Token 确实发出去了
	check("收到消息后")
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("Recv = %v，期望 io.EOF", err)
	}
	check("流结束后")
}

// 以下是必须被拒绝的调用选项；回调记下自己有没有被执行。
type spyCreds struct{ calls *int }

func (s spyCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	*s.calls++
	return nil, nil
}

func (spyCreds) RequireTransportSecurity() bool { return false }

var _ credentials.PerRPCCredentials = spyCreds{}

type customOption struct{ grpc.EmptyCallOption }

func TestConnRejectsUnsafeCallOptions(t *testing.T) {
	c := newConnFixture(t)
	calls := 0
	cases := map[string]grpc.CallOption{
		"grpc.OnFinishCallOption":    grpc.OnFinish(func(error) { calls++ }),
		"grpc.PerRPCCredsCallOption": grpc.PerRPCCredentials(spyCreds{&calls}),
		"supervisor.customOption":    customOption{},
		"<nil>":                      nil,
	}
	for name, opt := range cases {
		t.Run(name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if status.Code(err) != codes.InvalidArgument || !strings.Contains(fmt.Sprint(err), name) {
					t.Errorf("err = %v，期望 InvalidArgument 并写明类型 %s", err, name)
				}
			}
			_, err := c.client().Echo(ctxTimeout(t, 10*time.Second), &echov1.EchoRequest{Message: "x"}, opt)
			check(err)
			stream, err := c.client().EchoStream(ctxTimeout(t, 10*time.Second), opt)
			check(err)
			if err == nil {
				_ = stream.CloseSend()
			}
		})
	}
	if calls != 0 {
		t.Errorf("被拒绝的选项的回调执行了 %d 次", calls)
	}
	if got := mustEcho(t, c.conn, "count"); got != "1" {
		t.Errorf("插件收到了 %s 次业务调用，期望只有这 1 次", got)
	}
}

func TestConnObjectsNeverPrintToken(t *testing.T) {
	c := newConnFixture(t)
	token := c.sessionToken()
	check := func(when string, objects map[string]any) {
		t.Helper()
		for name, obj := range objects {
			if obj == nil {
				t.Fatalf("%s：对象 %s 为 nil", when, name)
			}
			wrappers := map[string]any{
				"直接":    obj,
				"导出字段":  struct{ Field any }{obj},
				"未导出字段": struct{ field any }{obj},
			}
			for where, v := range wrappers {
				var logged bytes.Buffer
				slog.New(slog.NewTextHandler(&logged, nil)).Info("m", "v", v)
				outputs := map[string]string{"slog": logged.String()}
				for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
					outputs[verb] = fmt.Sprintf(verb, v)
				}
				for how, out := range outputs {
					if strings.Contains(out, token) {
						t.Errorf("%s：%s（%s，%s）打印出了会话 Token", when, name, where, how)
					}
				}
			}
		}
	}

	stream := openStream(context.Background(), t, c.conn)
	roundTrip(t, stream, "hi")
	_, unaryErr := echo(t, c.conn, "leak")
	failed := openStream(ctxTimeout(t, 20*time.Second), t, c.conn)
	if err := failed.Send(&echov1.EchoStreamRequest{Message: "leak"}); err != nil {
		t.Fatal(err)
	}
	_, streamErr := failed.Recv()
	// 打印靠反射读取内部字段：先与 context 的惰性初始化同步，且此刻没有进行中的调用。
	stream.Context().Done()
	check("连接有效时", map[string]any{
		"PluginConn": c.conn, "流": stream.(*grpc.GenericClientStream[echov1.EchoStreamRequest, echov1.EchoStreamResponse]).ClientStream,
		"一元错误": unaryErr, "流错误": streamErr,
	})

	if err := c.s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	_, revokedStreamErr := stream.Recv()
	_, revokedUnaryErr := echo(t, c.conn, "after")
	waitStreams(t, c.conn, 0)
	stream.Context().Done()
	check("连接失效后", map[string]any{
		"PluginConn": c.conn, "流": stream.(*grpc.GenericClientStream[echov1.EchoStreamRequest, echov1.EchoStreamResponse]).ClientStream,
		"一元错误": revokedUnaryErr, "流错误": revokedStreamErr, "Err()": c.conn.Err(),
	})
}

func TestCallerCancelIsNotPluginUnavailable(t *testing.T) {
	c := newConnFixture(t)
	assertCode := func(t *testing.T, err error, want codes.Code) {
		t.Helper()
		if status.Code(err) != want || errors.Is(err, ErrPluginUnavailable) {
			t.Errorf("err = %v（code=%v），期望 %v 且不是 ErrPluginUnavailable", err, status.Code(err), want)
		}
	}
	slow := &echov1.EchoRequest{Message: "slow", DelayMs: 60_000}

	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(100*time.Millisecond, cancel)
	defer timer.Stop()
	_, err := c.client().Echo(ctx, slow)
	assertCode(t, err, codes.Canceled)
	_, err = c.client().Echo(ctxTimeout(t, 200*time.Millisecond), slow)
	assertCode(t, err, codes.DeadlineExceeded)

	ctx, cancel = context.WithCancel(context.Background())
	stream := openStream(ctx, t, c.conn)
	roundTrip(t, stream, "hi")
	cancel()
	_, err = stream.Recv()
	assertCode(t, err, codes.Canceled)

	if c.conn.Err() != nil {
		t.Errorf("调用方取消不应影响连接: %v", c.conn.Err())
	}
	mustEcho(t, c.conn, "still ok")

	// 连接失效后，已经取消的调用仍按调用方取消报告。
	if err := c.s.Stop(); err != nil {
		t.Fatal(err)
	}
	_, err = c.client().Echo(ctx, slow)
	assertCode(t, err, codes.Canceled)
}

func TestConnStreamReleasesResources(t *testing.T) {
	c := newConnFixture(t)
	streams := &c.conn.live.streams
	// releasedNow 断言资源已经同步释放（不依赖调用方取消 ctx）。
	releasedNow := func(t *testing.T, ctx context.Context) {
		t.Helper()
		if n := streams.Load(); n != 0 || ctx.Err() == nil {
			t.Errorf("未释放的流 = %d，流 ctx.Err = %v，期望已释放", n, ctx.Err())
		}
	}

	t.Run("正常结束", func(t *testing.T) {
		stream := openStream(context.Background(), t, c.conn)
		roundTrip(t, stream, "a")
		if streams.Load() != 1 {
			t.Fatalf("打开后计数 = %d", streams.Load())
		}
		if err := stream.CloseSend(); err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); err != io.EOF {
			t.Fatalf("Recv = %v", err)
		}
		releasedNow(t, stream.Context())
	})
	t.Run("非服务端流读完唯一响应", func(t *testing.T) {
		stream, err := c.conn.NewStream(context.Background(), &grpc.StreamDesc{ClientStreams: true}, echov1.EchoService_EchoStream_FullMethodName)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.SendMsg(&echov1.EchoStreamRequest{Message: "one"}); err != nil {
			t.Fatal(err)
		}
		if err := stream.CloseSend(); err != nil {
			t.Fatal(err)
		}
		var resp echov1.EchoStreamResponse
		if err := stream.RecvMsg(&resp); err != nil || resp.GetMessage() != "one" {
			t.Fatalf("RecvMsg = %v, %v", resp.GetMessage(), err)
		}
		releasedNow(t, stream.Context())
	})
	t.Run("SendMsg 返回 EOF 时不提前释放", func(t *testing.T) {
		stream := openStream(context.Background(), t, c.conn)
		if err := stream.Send(&echov1.EchoStreamRequest{Message: "leak"}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		var err error
		for i := 0; err == nil; i++ {
			if time.Now().After(deadline) {
				t.Fatal("服务端结束流后 Send 一直不返回错误")
			}
			time.Sleep(5 * time.Millisecond)
			err = stream.Send(&echov1.EchoStreamRequest{Message: strconv.Itoa(i)})
		}
		if err != io.EOF || streams.Load() != 1 {
			t.Fatalf("Send = %v，未释放的流 = %d，期望 io.EOF 且仍为 1", err, streams.Load())
		}
		if _, err := stream.Recv(); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("Recv 应取得真实错误，实际 %v", err)
		}
		releasedNow(t, stream.Context())
	})
	t.Run("建流失败", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.client().EchoStream(ctx); status.Code(err) != codes.Canceled {
			t.Fatalf("EchoStream = %v", err)
		}
		waitStreams(t, c.conn, 0)
	})
	t.Run("调用方取消后不再读取", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		stream := openStream(ctx, t, c.conn)
		roundTrip(t, stream, "push")
		cancel()
		waitStreams(t, c.conn, 0)
	})
	t.Run("连接失效", func(t *testing.T) {
		stream := openStream(context.Background(), t, c.conn)
		roundTrip(t, stream, "push")
		if err := c.s.Stop(); err != nil {
			t.Fatal(err)
		}
		waitStreams(t, c.conn, 0)
		if stream.Context().Err() == nil {
			t.Error("连接失效后流 ctx 应已取消")
		}
	})
}

// headerErrStream 是 Header 返回指定错误的底层流；fakeConn 的 NewStream 总是返回它。
type headerErrStream struct {
	grpc.ClientStream
	err error
}

func (s headerErrStream) Header() (metadata.MD, error) { return nil, s.err }

type fakeConn struct {
	grpc.ClientConnInterface
	stream grpc.ClientStream
}

func (f fakeConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return f.stream, nil
}

// 当前版本的 grpc 在 Header 里吞掉错误，但它的公开约定允许返回，所以用假的底层流覆盖。
func TestStreamHeaderErrorReleasesResources(t *testing.T) {
	token, err := pluginipc.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		err  error
		left int32
	}{
		{"错误即流结束", status.Error(codes.Internal, "boom"), 0},
		{"EOF 时不提前释放", io.EOF, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := newLiveConn(fakeConn{stream: headerErrStream{err: tc.err}}, token)
			defer live.cancel()
			conn := &PluginConn{contract: echoContract, live: live}
			stream, err := conn.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true}, echov1.EchoService_EchoStream_FullMethodName)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stream.Header(); status.Code(err) != status.Code(tc.err) {
				t.Fatalf("Header = %v", err)
			}
			if n := live.streams.Load(); n != tc.left || (stream.Context().Err() == nil) != (tc.left == 1) {
				t.Errorf("未释放的流 = %d，流 ctx.Err = %v，期望剩 %d 条", n, stream.Context().Err(), tc.left)
			}
		})
	}
}

// 连接已失效时，bind 返回的 ctx 必须立即处于取消状态，不能等 AfterFunc 的协程去取消。
func TestBindOnRevokedConnIsCanceledSynchronously(t *testing.T) {
	live := newLiveConn(nil, pluginipc.Token{})
	live.cancel()
	conn := &PluginConn{live: live}
	// 只靠 AfterFunc 时能否观察到未取消取决于调度，多试几次。
	for i := range 1000 {
		ctx, unbind := conn.bind(context.Background())
		err := ctx.Err()
		unbind()
		if err == nil {
			t.Fatalf("第 %d 次：连接已失效，bind 出来的 ctx 却还没取消", i+1)
		}
	}
}

func TestLongStreamDoesNotAffectHealth(t *testing.T) {
	c := newConnFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := openStream(ctx, t, c.conn)
	roundTrip(t, stream, "push")
	ended := drain(stream)

	healthCount := func() int {
		n, err := strconv.Atoi(mustEcho(t, c.conn, "health-count"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	target := healthCount() + 10
	deadline := time.Now().Add(30 * time.Second)
	for healthCount() < target {
		if time.Now().After(deadline) {
			t.Fatalf("长流期间探活次数没有增长到 %d：%+v", target, c.s.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := c.s.Status(); st.State != StateActive || st.Launches != 1 || c.conn.Err() != nil {
		t.Errorf("长流期间插件不应重启：%+v", st)
	}
	select {
	case err := <-ended:
		t.Fatalf("推送流提前结束: %v", err)
	default:
	}
	cancel()
	_ = receive(t, ended, "推送流结束") // 取消后的错误不是本用例关心的
}
