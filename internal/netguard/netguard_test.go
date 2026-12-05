package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 文档保留网段（RFC 5737 / RFC 3849）：永远不会出现在真实网络上，用作“非回环目标”的反例。
// 被拒绝的测试在第一道检查就返回，不会发出任何数据包。
const (
	testNet1 = "192.0.2.1"
	testNet2 = "198.51.100.7"
	docV6    = "2001:db8::1"
)

// recorder 是替身底层拨号：记录所有到达“拨号这一步”的地址。被拒绝的目标必须一次都不到达这里。
type recorder struct {
	calls atomic.Int32
	addrs []string
	// failFirst 为真时第一次拨号失败，用来验证 localhost 会继续尝试下一个回环地址。
	failFirst bool
}

func (r *recorder) dial(_ context.Context, _, address string) (net.Conn, error) {
	n := r.calls.Add(1)
	r.addrs = append(r.addrs, address)
	if r.failFirst && n == 1 {
		return nil, errors.New("模拟：连接被拒绝")
	}
	c, _ := net.Pipe()
	return c, nil
}

func TestResolve(t *testing.T) {
	cases := []struct {
		name, network, address string
		want                   []string // nil 表示必须被拒绝
	}{
		{"IPv4 回环", "tcp", "127.0.0.1:80", []string{"127.0.0.1:80"}},
		{"整个 127/8 都是回环", "tcp", "127.8.9.10:80", []string{"127.8.9.10:80"}},
		{"IPv6 回环", "tcp", "[::1]:80", []string{"[::1]:80"}},
		{"IPv4 映射的回环", "tcp", "[::ffff:127.0.0.1]:80", []string{"[::ffff:127.0.0.1]:80"}},
		{"udp 回环", "udp", "127.0.0.1:53", []string{"127.0.0.1:53"}},
		{"localhost 双栈", "tcp", "localhost:8080", []string{"127.0.0.1:8080", "[::1]:8080"}},
		{"localhost 大小写与结尾点", "tcp", "LocalHost.:8080", []string{"127.0.0.1:8080", "[::1]:8080"}},
		{"localhost 仅 v4", "tcp4", "localhost:8080", []string{"127.0.0.1:8080"}},
		{"localhost 仅 v6", "tcp6", "localhost:8080", []string{"[::1]:8080"}},
		{"unix 套接字", "unix", `/tmp/plugin.sock`, []string{`/tmp/plugin.sock`}},

		{"TEST-NET-1", "tcp", testNet1 + ":80", nil},
		{"TEST-NET-2 的 udp", "udp", testNet2 + ":53", nil},
		{"IPv6 文档网段", "tcp", "[" + docV6 + "]:80", nil},
		{"私网地址也不算回环", "tcp", "10.0.0.1:80", nil},
		{"链路本地", "tcp", "169.254.1.1:80", nil},
		{"未指定地址 0.0.0.0", "tcp", "0.0.0.0:80", nil},
		{"未指定地址 ::", "tcp", "[::]:80", nil},
		{"空主机", "tcp", ":80", nil},
		{"外部主机名不做解析", "tcp", "example.com:443", nil},
		{"localhost 的子域名不放行", "tcp", "evil.localhost:80", nil},
		{"看起来像 localhost 的外部名", "tcp", "localhost.example.com:80", nil},
		{"没有端口", "tcp", "127.0.0.1", nil},
		{"空地址", "tcp", "", nil},
		{"原始 IP 网络类型不支持", "ip4:icmp", "127.0.0.1", nil},
		{"未知网络类型", "bogus", "127.0.0.1:80", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolve(tc.network, tc.address)
			if tc.want == nil {
				if !errors.Is(err, ErrNotLoopback) {
					t.Fatalf("resolve(%q, %q) = %v, %v; 期望 ErrNotLoopback", tc.network, tc.address, got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve(%q, %q) 返回错误: %v", tc.network, tc.address, err)
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("resolve(%q, %q) = %v, 期望 %v", tc.network, tc.address, got, tc.want)
			}
		})
	}
}

// 被拒绝的目标必须在拨号之前就返回：替身底层拨号一次都不能被调用。
func TestRejectedTargetsNeverReachDial(t *testing.T) {
	for _, address := range []string{testNet1 + ":80", "[" + docV6 + "]:80", "example.com:443", "evil.localhost:80", ":80", "0.0.0.0:80"} {
		rec := &recorder{}
		d := &Dialer{dial: rec.dial}
		conn, err := d.DialContext(context.Background(), "tcp", address)
		if conn != nil {
			_ = conn.Close()
			t.Errorf("%s: 不应得到连接", address)
		}
		if !errors.Is(err, ErrNotLoopback) {
			t.Errorf("%s: err = %v, 期望 ErrNotLoopback", address, err)
		}
		if n := rec.calls.Load(); n != 0 {
			t.Errorf("%s: 被拒绝的目标仍触发了 %d 次拨号 %v", address, n, rec.addrs)
		}
	}
}

func TestLocalhostTriesNextLoopbackAddress(t *testing.T) {
	rec := &recorder{failFirst: true}
	d := &Dialer{dial: rec.dial}
	conn, err := d.DialContext(context.Background(), "tcp", "localhost:9")
	if err != nil {
		t.Fatalf("第一个回环地址失败后应改拨第二个: %v", err)
	}
	_ = conn.Close()
	if got, want := strings.Join(rec.addrs, ","), "127.0.0.1:9,[::1]:9"; got != want {
		t.Errorf("拨号顺序 = %s, 期望 %s", got, want)
	}
}

// 第二道检查独立于第一道：直接用底层拨号器拨一个非回环 IP 字面量，
// Control 必须在 connect 之前拒绝（不会发出 SYN）。
func TestControlRejectsNonLoopbackBeforeConnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, address := range []string{testNet1 + ":80", "[" + docV6 + "]:80"} {
		conn, err := (&Dialer{}).netDialer().DialContext(ctx, "tcp", address)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, ErrNotLoopback) {
			t.Errorf("底层拨号 %s: err = %v, 期望 ErrNotLoopback", address, err)
		}
	}
}

func TestControl(t *testing.T) {
	ok := map[string][2]string{
		"v4": {"tcp4", "127.0.0.1:80"}, "v6": {"tcp6", "[::1]:80"}, "udp": {"udp4", "127.0.0.1:53"}, "unix": {"unix", "/tmp/x.sock"},
	}
	for name, a := range ok {
		if err := control(a[0], a[1], nil); err != nil {
			t.Errorf("%s: control(%q, %q) = %v, 期望放行", name, a[0], a[1], err)
		}
	}
	bad := [][2]string{{"tcp4", "192.0.2.1:80"}, {"tcp6", "[2001:db8::1]:80"}, {"tcp", "not-an-address"}, {"tcp4", "0.0.0.0:80"}}
	for _, a := range bad {
		if err := control(a[0], a[1], nil); !errors.Is(err, ErrNotLoopback) {
			t.Errorf("control(%q, %q) = %v, 期望 ErrNotLoopback", a[0], a[1], err)
		}
	}
}

// 真实的回环连接：字面量 IP、localhost 与 IPv6。
func TestDialRealLoopback(t *testing.T) {
	sb := testsandbox.New(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	sb.Go("accept", func(ctx context.Context) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	})
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	for _, host := range []string{"127.0.0.1", "localhost"} {
		conn, err := DialContext(context.Background(), "tcp", net.JoinHostPort(host, port))
		if err != nil {
			t.Errorf("拨 %s 失败: %v", host, err)
			continue
		}
		_ = conn.Close()
	}
}

func TestDialUnixSocket(t *testing.T) {
	sb := testsandbox.New(t)
	path := filepath.Join(sb.Tmp, "p.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Skipf("本环境无法监听 unix 套接字: %v", err)
	}
	defer func() { _ = ln.Close() }()
	sb.Go("accept", func(ctx context.Context) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	})
	conn, err := DialContext(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("拨 unix 套接字失败: %v", err)
	}
	_ = conn.Close()
}

// 注意：本测试必须排在其他 HTTP 测试之前。http.ProxyFromEnvironment 在进程内第一次使用时才读取并缓存
// 代理环境变量，所以行为断言只在“此前没有人用过它”时才有区分力；下面对 tr.Proxy 的结构断言则与顺序无关。
func TestHTTPTransportIgnoresProxyEnvironment(t *testing.T) {
	testsandbox.New(t)
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)

	tr := NewTransport()
	defer tr.CloseIdleConnections()
	if tr.Proxy != nil {
		t.Error("NewTransport().Proxy 必须为 nil：环境变量里的代理会绕开对目标地址的检查")
	}

	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + testNet1 + ":8080/")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrNotLoopback) {
		t.Errorf("经环境代理访问非回环目标: err = %v, 期望 ErrNotLoopback", err)
	}
	if n := proxyHits.Load(); n != 0 {
		t.Errorf("请求被转发给了环境变量里的代理 %d 次", n)
	}
}

func TestHTTPClient(t *testing.T) {
	testsandbox.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pong"))
	}))
	defer srv.Close()
	client := NewHTTPClient()
	client.Timeout = 5 * time.Second
	defer client.CloseIdleConnections()

	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("访问回环服务失败: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("状态码 = %d", resp.StatusCode)
	}

	// http 与 https 的非回环目标都必须被同一个入口拒绝。
	for _, target := range []string{"http://" + testNet1 + ":8080/", "https://" + testNet2 + "/", "https://[" + docV6 + "]/"} {
		resp, err := client.Get(target)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrNotLoopback) {
			t.Errorf("GET %s: err = %v, 期望 ErrNotLoopback", target, err)
		}
	}
}

// gRPC 客户端经 WithContextDialer 共用同一个入口：回环目标可用，非回环目标不会走到拨号。
func TestGRPCClientUsesGuard(t *testing.T) {
	sb := testsandbox.New(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	sb.Go("grpc-server", func(ctx context.Context) {
		served := make(chan struct{})
		go func() { defer close(served); _ = srv.Serve(ln) }()
		<-ctx.Done()
		srv.Stop()
		<-served
	})

	check := func(target string, dial func(context.Context, string, string) (net.Conn, error)) error {
		conn, err := grpc.NewClient("passthrough:///"+target,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
				return dial(ctx, "tcp", addr)
			}))
		if err != nil {
			t.Fatalf("grpc.NewClient: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		return err
	}

	if err := check(ln.Addr().String(), DialContext); err != nil {
		t.Errorf("经受控入口访问回环 gRPC 服务失败: %v", err)
	}

	rec := &recorder{}
	err = check(testNet1+":50051", (&Dialer{dial: rec.dial}).DialContext)
	if err == nil {
		t.Fatal("访问非回环 gRPC 目标应当失败")
	}
	if !strings.Contains(err.Error(), ErrNotLoopback.Error()) {
		t.Errorf("错误应说明目标被拒绝, 实际: %v", err)
	}
	if n := rec.calls.Load(); n != 0 {
		t.Errorf("被拒绝的 gRPC 目标仍触发了 %d 次拨号", n)
	}
}
