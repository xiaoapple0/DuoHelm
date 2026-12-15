package pluginipc

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
)

// grpc 解析 target 时用 url.Parse，passthrough resolver 的地址是 URL.Path 去掉开头一个 "/"。
// 这里复现这一步，证明各种端点（含 Windows 路径、空格、% ? #）经 target() 往返后不变，
// 而且 scheme 恒为 passthrough（解析失败时 grpc 会回退到 dns scheme，那正是要避免的）。
func TestTargetRoundTripsAndIsPassthrough(t *testing.T) {
	for _, ep := range []string{
		"127.0.0.1:8080",
		"/tmp/dh-abc/s.sock",
		`C:\Users\some user\AppData\Local\Temp\dh-1\s.sock`,
		"/tmp/with space/%41/s.sock",
		"/tmp/x?y#z/s.sock",
	} {
		tg := target(ep)
		if !strings.HasPrefix(tg, "passthrough:///") && !strings.HasPrefix(tg, "passthrough:////") {
			t.Errorf("target %q 必须以 passthrough:/// 开头", tg)
		}
		u, err := url.Parse(tg)
		if err != nil {
			t.Errorf("url.Parse(%q): %v", tg, err)
			continue
		}
		if u.Scheme != "passthrough" || u.Opaque != "" || u.Host != "" {
			t.Errorf("target %q 解析为 scheme=%q host=%q opaque=%q", tg, u.Scheme, u.Host, u.Opaque)
		}
		if got := strings.TrimPrefix(u.Path, "/"); got != ep {
			t.Errorf("target %q 往返后端点 %q，期望 %q", tg, got, ep)
		}
	}
}

type spyDNS struct{ builds atomic.Int64 }

func (s *spyDNS) Scheme() string { return "dns" }
func (s *spyDNS) Build(resolver.Target, resolver.ClientConn, resolver.BuildOptions) (resolver.Resolver, error) {
	s.builds.Add(1)
	return nil, errors.New("spy: dns resolver 不应被构建")
}

// installDNSSpy 用计数替身覆盖全局 dns resolver，测试结束后还原。
func installDNSSpy(t *testing.T) *spyDNS {
	t.Helper()
	prev := resolver.Get("dns")
	spy := &spyDNS{}
	resolver.Register(spy)
	t.Cleanup(func() {
		if prev != nil {
			resolver.Register(prev)
		}
	})
	return spy
}

// passthrough:/// 不触发 DNS resolver：一次真实 RPC（含建连）之后 dns resolver 一次都没被构建。
func TestDialDoesNotUseDNSResolver(t *testing.T) {
	testsandboxEnv(t)
	spy := installDNSSpy(t)
	tok := mustToken(t)
	addr := servePlugin(t, TransportTCP, TCPListenEndpoint, tok, &echoServer{})

	cc, err := Dial(DialConfig{Transport: TransportTCP, Endpoint: addr, Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	if err := callEcho(ctxTimeout(t), cc); err != nil {
		t.Fatal(err)
	}
	if n := spy.builds.Load(); n != 0 {
		t.Fatalf("dns resolver 被构建了 %d 次", n)
	}
}

// 前提自检：假如 target 不是 passthrough，spy 确实会被触发（否则上面的测试什么都证明不了）。
func TestDNSSpyDetectsDNSScheme(t *testing.T) {
	testsandboxEnv(t)
	spy := installDNSSpy(t)
	cc, err := newPlainClient("dns:///127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = callEcho(ctx, cc)
	if spy.builds.Load() == 0 {
		t.Fatal("dns scheme 的 target 应触发 dns resolver（spy 失效）")
	}
}

// 恶意就绪文件：端点在拨号前被拒绝（ErrInvalidEndpoint），回环上的“金丝雀”监听从未收到连接，也就没有 Token 外泄。
func TestSessionRejectsMaliciousReadyFileBeforeDialing(t *testing.T) {
	c := newCanary(t)
	_, port, _ := strings.Cut(c.addr, ":")
	s := newTestSession(t, TransportTCP)
	for name, content := range map[string]string{
		"localhost":   "localhost:" + port,
		"IPv6 回环":     "[::1]:" + port,
		"0.0.0.0":     "0.0.0.0:" + port,
		"非回环 IP":      "192.0.2.1:80",
		"外部主机名":       "example.com:80",
		"带空白":         " " + c.addr,
		"多余内容":        c.addr + " extra",
		"dns scheme":  "dns:///" + c.addr,
		"passthrough": "passthrough:///" + c.addr,
		"端口 0":        "127.0.0.1:0",
		"UDS 路径":      "/tmp/x.sock",
		"用户信息":        "user@" + c.addr,
		"URL":         "http://" + c.addr,
	} {
		t.Run(name, func(t *testing.T) {
			mustNoErr(t, os.RemoveAll(s.Dir().ReadyFilePath()))
			writeFile(t, s.Dir().ReadyFilePath(), content)
			cc, err := s.Dial(ctxMillis(t, 5000), fastWait())
			if err == nil {
				_ = cc.Close()
				t.Fatalf("恶意就绪文件内容 %q 应被拒绝", content)
			}
			if !errors.Is(err, ErrInvalidEndpoint) {
				t.Fatalf("应返回 ErrInvalidEndpoint（拨号前拒绝），得到 %v", err)
			}
			if strings.Contains(err.Error(), s.Token().Reveal()) {
				t.Fatal("错误信息泄露了 Token")
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	if n := c.conns.Load(); n != 0 {
		t.Fatalf("金丝雀收到了 %d 个连接：被拒绝的端点不得被拨号", n)
	}
}

// UDS：就绪文件里的路径必须严格等于分配路径，指向别的 socket 一律拒绝。
func TestSessionUDSRejectsForeignSocketPath(t *testing.T) {
	s := newTestUDSSession(t)
	for name, ep := range map[string]string{
		"另一路径": s.Dir().SocketPath() + "x",
		"TCP":  "127.0.0.1:1",
		"相对":   "s.sock",
	} {
		t.Run(name, func(t *testing.T) {
			mustNoErr(t, os.RemoveAll(s.Dir().ReadyFilePath()))
			writeFile(t, s.Dir().ReadyFilePath(), ep)
			if _, err := s.Dial(ctxMillis(t, 5000), fastWait()); !errors.Is(err, ErrInvalidEndpoint) {
				t.Fatalf("应返回 ErrInvalidEndpoint: %v", err)
			}
		})
	}
}

func TestDialRejectsInvalidEndpointWithoutConnection(t *testing.T) {
	tok := mustToken(t)
	for _, cfg := range []DialConfig{
		{Transport: TransportTCP, Endpoint: "localhost:80", Token: tok},
		{Transport: TransportTCP, Endpoint: "", Token: tok},
		{Transport: TransportUDS, Endpoint: "/tmp/a.sock", AllocatedPath: "/tmp/b.sock", Token: tok},
		{Transport: "quic", Endpoint: "127.0.0.1:1", Token: tok},
	} {
		if cc, err := Dial(cfg); err == nil {
			_ = cc.Close()
			t.Errorf("Dial(%+v) 应被拒绝", cfg)
		} else if !errors.Is(err, ErrInvalidEndpoint) {
			t.Errorf("Dial(%+v) 应返回 ErrInvalidEndpoint: %v", cfg, err)
		}
	}
}

// UDS 路径里含空格、% 等字符时端到端可用（也覆盖 Windows 反斜杠路径经 target 转义后的往返）。
func TestUDSWeirdDirectoryNameEndToEnd(t *testing.T) {
	base := shortBase(t)
	testsandboxEnv(t)
	dir, err := os.MkdirTemp(base, "w e%41-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	if len(sock) > MaxUDSPathLen {
		t.Skipf("临时目录过长: %d", len(sock))
	}
	tok := mustToken(t)
	servePlugin(t, TransportUDS, sock, tok, &echoServer{})
	spy := installDNSSpy(t)
	cc, err := Dial(DialConfig{Transport: TransportUDS, Endpoint: sock, AllocatedPath: sock, Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	if err := callEcho(ctxTimeout(t), cc); err != nil {
		t.Fatal(err)
	}
	if spy.builds.Load() != 0 {
		t.Fatal("UDS 路径被当成 dns target 解析了")
	}
	// 同一连接上错误 Token 的客户端仍被拒绝。
	bad, err := Dial(DialConfig{Transport: TransportUDS, Endpoint: sock, AllocatedPath: sock, Token: mustToken(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bad.Close() })
	if got := status.Code(callEcho(ctxTimeout(t), bad)); got != codes.Unauthenticated {
		t.Fatalf("错误 Token 应 UNAUTHENTICATED，得到 %s", got)
	}
}

// 代理环境变量不得影响本机 IPC：把代理指向金丝雀，TCP 与 UDS 的拨号都不经过它，RPC 正常。
// 注：当前 grpc-go（设置了自定义拨号器时不启用代理解析）下这条在没有 WithNoProxy 时同样为绿，
// 它是对 grpc 将来行为变化的回归防线；WithNoProxy 本身由 TestDialOptionsDisableProxy 钉住。
func TestDialIgnoresProxyEnvironment(t *testing.T) {
	c := newCanary(t)
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		t.Setenv(k, "http://"+c.addr)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	for _, tr := range []Transport{TransportTCP, TransportUDS} {
		t.Run(string(tr), func(t *testing.T) {
			tok := mustToken(t)
			var ep, alloc string
			if tr == TransportUDS {
				dir, err := os.MkdirTemp(shortBase(t), "dh-px-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
				ep = filepath.Join(dir, "s.sock")
				alloc = ep
			} else {
				ep = TCPListenEndpoint
			}
			addr := servePlugin(t, tr, ep, tok, &echoServer{})
			if tr == TransportTCP {
				ep = addr
			}
			cc, err := Dial(DialConfig{Transport: tr, Endpoint: ep, AllocatedPath: alloc, Token: tok})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cc.Close() })
			if err := callEcho(ctxTimeout(t), cc); err != nil {
				t.Fatalf("设置代理环境变量后调用应仍直连成功: %v", err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	if n := c.conns.Load(); n != 0 {
		t.Fatalf("代理金丝雀收到 %d 个连接", n)
	}
}

// 钉住 dial.go 显式禁用代理（防御纵深，与 netguard.NewTransport 的 Proxy: nil 一致）。
func TestDialOptionsDisableProxy(t *testing.T) {
	src, err := os.ReadFile("dial.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "grpc.WithNoProxy()") {
		t.Fatal("dial.go 的 grpc.NewClient 必须显式传入 grpc.WithNoProxy()")
	}
}
