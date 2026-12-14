package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// 文档保留网段（RFC 5737 / RFC 3849）：永远不会出现在真实网络上，用作“非回环的真实目标”。
const (
	remoteIP   = "203.0.113.7"
	remoteAddr = "203.0.113.7:50443"
)

// recorder 记录注入的底层拨号与解析被调用的情况，用来证明被拒绝的目标从未走到这两步。
type recorder struct {
	mu      sync.Mutex
	dials   []string
	lookups []string
	// answers 是主机名 → 解析结果；dialErr 非空时按地址返回错误（其余成功）。
	answers map[string][]string
	dialErr map[string]error
	conns   []net.Conn
}

func (r *recorder) dial(_ context.Context, network, address string) (net.Conn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dials = append(r.dials, network+" "+address)
	if err := r.dialErr[address]; err != nil {
		return nil, err
	}
	c, s := net.Pipe()
	_ = s.Close()
	r.conns = append(r.conns, c)
	return c, nil
}

func (r *recorder) lookup(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookups = append(r.lookups, host)
	var out []netip.Addr
	for _, s := range r.answers[host] {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, nil
}

func (r *recorder) counts() (dials, lookups int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.dials), len(r.lookups)
}

// newTestDialer 构造注入了记录器的 Dialer；返回的连接在测试结束时关闭。
func newTestDialer(t *testing.T, p Policy, r *recorder) *Dialer {
	t.Helper()
	d := NewDialer(p)
	d.dial = r.dial
	d.lookup = r.lookup
	t.Cleanup(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.conns {
			_ = c.Close()
		}
	})
	return d
}

// 非白名单目标（含非回环 IP、主机名、0.0.0.0、回环）从未走到解析与拨号。
func TestNonAllowlistedTargetsNeverDial(t *testing.T) {
	policy := Policy{Allow: []string{"gw.example.com:50443", "[2001:db8::10]:50443"}}
	cases := map[string]struct{ network, address string }{
		"非回环 IPv4":          {"tcp", remoteAddr},
		"非回环 IPv6":          {"tcp", "[2001:db8::99]:50443"},
		"白名单主机的另一个端口":       {"tcp", "gw.example.com:80"},
		"白名单 IP 的另一个端口":     {"tcp", "[2001:db8::10]:80"},
		"其他主机名":             {"tcp", "evil.example.com:50443"},
		"白名单主机名的子域名":        {"tcp", "x.gw.example.com:50443"},
		"白名单主机名的父域名":        {"tcp", "example.com:50443"},
		"0.0.0.0":           {"tcp", "0.0.0.0:50443"},
		"::":                {"tcp", "[::]:50443"},
		"回环不隐含放行":           {"tcp", "127.0.0.1:50443"},
		"localhost 不隐含放行":   {"tcp", "localhost:50443"},
		"IPv6 回环不隐含放行":      {"tcp", "[::1]:50443"},
		"云元数据链路本地":          {"tcp", "169.254.169.254:80"},
		"组播":                {"tcp", "224.0.0.1:50443"},
		"十进制整数形式的 IP":       {"tcp", "2130706433:50443"},
		"空主机":               {"tcp", ":50443"},
		"缺少端口":              {"tcp", "gw.example.com"},
		"端口为 0":             {"tcp", "gw.example.com:0"},
		"带加号的端口":            {"tcp", "gw.example.com:+50443"},
		"前导零端口":             {"tcp", "gw.example.com:050443"},
		"超范围端口":             {"tcp", "gw.example.com:65536"},
		"服务名端口":             {"tcp", "gw.example.com:https"},
		"unix 套接字":          {"unix", "/tmp/gw.sock"},
		"udp":               {"udp", "gw.example.com:50443"},
		"空网络类型":             {"", "gw.example.com:50443"},
		"含 userinfo 的伪主机名":  {"tcp", "gw.example.com@evil.example:50443"},
		"含路径的伪主机名":          {"tcp", "evil.example/gw.example.com:50443"},
		"IPv6 zone 与白名单 IP": {"tcp", "[2001:db8::10%eth0]:50443"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := &recorder{answers: map[string][]string{"gw.example.com": {remoteIP}}}
			d := newTestDialer(t, policy, r)
			conn, err := d.DialContext(context.Background(), tc.network, tc.address)
			if conn != nil {
				_ = conn.Close()
				t.Fatalf("拨通了非白名单目标 %s %s", tc.network, tc.address)
			}
			if !errors.Is(err, ErrNotAllowed) {
				t.Fatalf("err = %v，期望 ErrNotAllowed", err)
			}
			if dials, lookups := r.counts(); dials != 0 || lookups != 0 {
				t.Fatalf("被拒绝的目标不应走到解析或拨号：dials=%d lookups=%d", dials, lookups)
			}
		})
	}
}

func TestEmptyPolicyDeniesEverything(t *testing.T) {
	for name, p := range map[string]Policy{
		"零值":          {},
		"空列表":         {Allow: []string{}},
		"回调返回 nil":    {AllowFunc: func() []string { return nil }},
		"只有不合规条目":     {Allow: []string{"", "gw.example.com", "gw.example.com:0", ":50443", "*.example.com:50443"}},
		"数字顶级域名条目被忽略": {Allow: []string{"2130706433:50443", "0x7f.1:50443"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := &recorder{}
			d := newTestDialer(t, p, r)
			for _, addr := range []string{remoteAddr, "gw.example.com:50443", "127.0.0.1:50443", "2130706433:50443", "0x7f.1:50443"} {
				if _, err := d.DialContext(context.Background(), "tcp", addr); !errors.Is(err, ErrNotAllowed) {
					t.Errorf("DialContext(%s) err = %v，期望 ErrNotAllowed", addr, err)
				}
			}
			if dials, lookups := r.counts(); dials != 0 || lookups != 0 {
				t.Fatalf("dials=%d lookups=%d，期望都是 0", dials, lookups)
			}
		})
	}
}

// 白名单内的非回环目标确实拨出，且拨的就是这个地址。
func TestAllowlistedNonLoopbackIsDialed(t *testing.T) {
	cases := map[string]struct {
		allow, address, wantDial string
	}{
		"IPv4 字面量":        {remoteAddr, remoteAddr, "tcp " + remoteAddr},
		"IPv6 字面量":        {"[2001:db8::10]:50443", "[2001:db8::10]:50443", "tcp [2001:db8::10]:50443"},
		"IPv6 写法不同但同一地址":  {"[2001:DB8:0:0:0:0:0:10]:50443", "[2001:db8::10]:50443", "tcp [2001:db8::10]:50443"},
		"IPv4 映射 IPv6 还原": {remoteAddr, "[::ffff:203.0.113.7]:50443", "tcp " + remoteAddr},
		"私网地址":            {"192.168.1.20:50443", "192.168.1.20:50443", "tcp 192.168.1.20:50443"},
		"白名单显式写回环":        {"127.0.0.1:50443", "127.0.0.1:50443", "tcp 127.0.0.1:50443"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := &recorder{}
			d := newTestDialer(t, Policy{Allow: []string{tc.allow}}, r)
			conn, err := d.DialContext(context.Background(), "tcp", tc.address)
			if err != nil {
				t.Fatalf("DialContext: %v", err)
			}
			_ = conn.Close()
			if len(r.dials) != 1 || r.dials[0] != tc.wantDial {
				t.Fatalf("dials = %v，期望 [%s]", r.dials, tc.wantDial)
			}
			if _, lookups := r.counts(); lookups != 0 {
				t.Fatalf("IP 字面量不应触发解析: %v", r.lookups)
			}
		})
	}
}

// 主机名先精确匹配白名单、之后才解析，拨的是解析出的 IP；大小写与末尾点不影响匹配。
func TestAllowlistedHostnameIsResolvedThenDialed(t *testing.T) {
	r := &recorder{answers: map[string][]string{"gw.example.com": {remoteIP}}}
	d := newTestDialer(t, Policy{Allow: []string{"GW.Example.com.:50443"}}, r)
	for _, addr := range []string{"gw.example.com:50443", "GW.EXAMPLE.COM:50443", "gw.example.com.:50443"} {
		conn, err := d.DialContext(context.Background(), "tcp", addr)
		if err != nil {
			t.Fatalf("DialContext(%s): %v", addr, err)
		}
		_ = conn.Close()
	}
	if len(r.lookups) != 3 {
		t.Fatalf("lookups = %v", r.lookups)
	}
	for _, l := range r.lookups {
		if l != "gw.example.com" {
			t.Fatalf("只应解析白名单内的规范化主机名，实际 %q", l)
		}
	}
	for _, dl := range r.dials {
		if dl != "tcp "+remoteAddr {
			t.Fatalf("应拨解析出的 IP，实际 %q", dl)
		}
	}
}

// 多个解析结果依次尝试；tcp4 / tcp6 只用对应地址族。
func TestResolvedAddressesTriedInOrderAndByFamily(t *testing.T) {
	r := &recorder{
		answers: map[string][]string{"gw.example.com": {"2001:db8::10", remoteIP, "203.0.113.8"}},
		dialErr: map[string]error{"[2001:db8::10]:50443": errors.New("unreachable")},
	}
	d := newTestDialer(t, Policy{Allow: []string{"gw.example.com:50443"}}, r)
	conn, err := d.DialContext(context.Background(), "tcp", "gw.example.com:50443")
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	_ = conn.Close()
	if got := strings.Join(r.dials, ","); got != "tcp [2001:db8::10]:50443,tcp "+remoteAddr {
		t.Fatalf("dials = %s", got)
	}

	r.dials = nil
	conn, err = d.DialContext(context.Background(), "tcp4", "gw.example.com:50443")
	if err != nil {
		t.Fatalf("tcp4 DialContext: %v", err)
	}
	_ = conn.Close()
	if got := strings.Join(r.dials, ","); got != "tcp4 "+remoteAddr {
		t.Fatalf("tcp4 dials = %s", got)
	}

	r.dials = nil
	if _, err := d.DialContext(context.Background(), "tcp4", "[2001:db8::10]:50443"); !errors.Is(err, ErrNotAllowed) {
		// 不在白名单：先于地址族判断被拒绝
		t.Fatalf("err = %v", err)
	}
	if len(r.dials) != 0 {
		t.Fatalf("dials = %v", r.dials)
	}
}

func TestAllDialAttemptsFailReturnsJoinedError(t *testing.T) {
	boom := errors.New("boom")
	r := &recorder{dialErr: map[string]error{remoteAddr: boom}}
	d := newTestDialer(t, Policy{Allow: []string{remoteAddr}}, r)
	if _, err := d.DialContext(context.Background(), "tcp", remoteAddr); !errors.Is(err, boom) {
		t.Fatalf("err = %v，期望包含底层拨号错误", err)
	}
}

// 白名单内的特殊地址（字面量，或主机名的解析结果）同样不拨号；解析结果混有一个特殊地址即整体拒绝。
func TestSpecialAddressesRejectedEvenIfAllowlisted(t *testing.T) {
	special := []string{"0.0.0.0", "0.1.2.3", "224.0.0.1", "239.255.255.250", "169.254.169.254", "255.255.255.255",
		"::", "ff02::1", "fe80::1", "::ffff:0.0.0.0", "::ffff:169.254.1.1"}
	t.Run("字面量", func(t *testing.T) {
		for _, s := range special {
			addr := net.JoinHostPort(s, "50443")
			r := &recorder{}
			d := newTestDialer(t, Policy{Allow: []string{addr}}, r)
			if _, err := d.DialContext(context.Background(), "tcp", addr); !errors.Is(err, ErrSpecialAddress) {
				t.Errorf("%s: err = %v，期望 ErrSpecialAddress", addr, err)
			}
			if dials, lookups := r.counts(); dials != 0 || lookups != 0 {
				t.Errorf("%s: dials=%d lookups=%d", addr, dials, lookups)
			}
		}
	})
	t.Run("解析结果", func(t *testing.T) {
		for _, s := range special {
			r := &recorder{answers: map[string][]string{"gw.example.com": {remoteIP, s}}}
			d := newTestDialer(t, Policy{Allow: []string{"gw.example.com:50443"}}, r)
			if _, err := d.DialContext(context.Background(), "tcp", "gw.example.com:50443"); !errors.Is(err, ErrSpecialAddress) {
				t.Errorf("解析到 %s: err = %v，期望 ErrSpecialAddress", s, err)
			}
			if dials, _ := r.counts(); dials != 0 {
				t.Errorf("解析到 %s: 不应拨号，dials=%v", s, r.dials)
			}
		}
	})
	t.Run("解析为空", func(t *testing.T) {
		r := &recorder{}
		d := newTestDialer(t, Policy{Allow: []string{"gw.example.com:50443"}}, r)
		if _, err := d.DialContext(context.Background(), "tcp", "gw.example.com:50443"); err == nil {
			t.Fatal("没有解析结果应当失败")
		}
		if dials, _ := r.counts(); dials != 0 {
			t.Fatalf("dials = %v", r.dials)
		}
	})
}

// 回调白名单每次拨号重新取值；静态白名单在 NewDialer 时复制，之后改原切片不影响。
func TestPolicyIsEvaluatedPerDial(t *testing.T) {
	var mu sync.Mutex
	current := []string{remoteAddr}
	r := &recorder{}
	d := newTestDialer(t, Policy{AllowFunc: func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), current...)
	}}, r)
	conn, err := d.DialContext(context.Background(), "tcp", remoteAddr)
	if err != nil {
		t.Fatalf("白名单内应拨出: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	current = nil // 例如网关被取消配对
	mu.Unlock()
	if _, err := d.DialContext(context.Background(), "tcp", remoteAddr); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("白名单撤销后 err = %v，期望 ErrNotAllowed", err)
	}
	if dials, _ := r.counts(); dials != 1 {
		t.Fatalf("dials = %v，撤销后不应再拨号", r.dials)
	}
}

func TestStaticAllowlistIsCopied(t *testing.T) {
	list := []string{remoteAddr}
	r := &recorder{}
	d := newTestDialer(t, Policy{Allow: list}, r)
	list[0] = "198.51.100.1:1"
	conn, err := d.DialContext(context.Background(), "tcp", remoteAddr)
	if err != nil {
		t.Fatalf("改动调用方切片不应影响已创建的 Dialer: %v", err)
	}
	_ = conn.Close()
	if _, err := d.DialContext(context.Background(), "tcp", "198.51.100.1:1"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("err = %v", err)
	}
}

func TestStaticAndFuncAllowlistsAreUnion(t *testing.T) {
	r := &recorder{}
	d := newTestDialer(t, Policy{Allow: []string{remoteAddr}, AllowFunc: func() []string { return []string{"203.0.113.9:1"} }}, r)
	for _, a := range []string{remoteAddr, "203.0.113.9:1"} {
		conn, err := d.DialContext(context.Background(), "tcp", a)
		if err != nil {
			t.Fatalf("%s: %v", a, err)
		}
		_ = conn.Close()
	}
	if _, err := d.DialContext(context.Background(), "tcp", "203.0.113.9:2"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("err = %v", err)
	}
}

func TestGRPCDialerUsesTCPAndPolicy(t *testing.T) {
	r := &recorder{}
	d := newTestDialer(t, Policy{Allow: []string{remoteAddr}}, r)
	dial := d.GRPCDialer()
	conn, err := dial(context.Background(), remoteAddr)
	if err != nil {
		t.Fatalf("GRPCDialer: %v", err)
	}
	_ = conn.Close()
	if len(r.dials) != 1 || r.dials[0] != "tcp "+remoteAddr {
		t.Fatalf("dials = %v", r.dials)
	}
	if _, err := dial(context.Background(), "203.0.113.99:50443"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("err = %v", err)
	}
	if dials, _ := r.counts(); dials != 1 {
		t.Fatalf("非白名单目标不应拨号: %v", r.dials)
	}
	// 包级入口返回同签名的函数，且同样默认拒绝。
	if _, err := GRPCDialer(Policy{})(context.Background(), remoteAddr); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("包级 GRPCDialer err = %v", err)
	}
}

func TestDefaultDialTimeout(t *testing.T) {
	if d := NewDialer(Policy{}); d.Timeout != DefaultDialTimeout {
		t.Fatalf("Timeout = %v", d.Timeout)
	}
}

// 第二道检查独立于第一道：直接用默认底层拨号器的 Control 拒绝特殊地址，白名单之外的检查不参与。
func TestControlRejectsSpecialAddresses(t *testing.T) {
	for _, a := range []string{"0.0.0.0:1", "[::]:1", "224.0.0.1:1", "169.254.1.1:1", "[fe80::1]:1", "[ff02::1]:1", "255.255.255.255:1", "host:1", "garbage"} {
		if err := control("tcp", a, nil); !errors.Is(err, ErrSpecialAddress) {
			t.Errorf("control(%s) = %v，期望 ErrSpecialAddress", a, err)
		}
	}
	for _, a := range []string{remoteAddr, "127.0.0.1:1", "[::1]:1", "192.168.1.1:1", "[2001:db8::1]:1"} {
		if err := control("tcp", a, nil); err != nil {
			t.Errorf("control(%s) = %v，期望放行", a, err)
		}
	}
}

// 带 zone 的地址一律按特殊地址拒绝：resolve 与 control 不得事先抹掉 zone，否则 isSpecial 的 zone 判定是死代码；
// IPv4 映射 IPv6 地址上的 zone 也不能被 Unmap 丢掉。
func TestZonedAddressesAreSpecial(t *testing.T) {
	for _, a := range []string{"[2001:db8::1%eth0]:1", "[::ffff:203.0.113.7%eth0]:1", "[::1%lo]:1"} {
		if err := control("tcp", a, nil); !errors.Is(err, ErrSpecialAddress) {
			t.Errorf("control(%s) = %v，期望 ErrSpecialAddress", a, err)
		}
	}
	for _, s := range []string{"2001:db8::1%eth0", "::ffff:203.0.113.7%eth0", "::1%lo"} {
		if ip := netip.MustParseAddr(s); !isSpecial(ip) {
			t.Errorf("isSpecial(%s) = false，期望 true", s)
		}
	}
	// 主机名解析结果里出现带 zone 的地址：整体拒绝，不挑出别的地址继续拨。
	r := &recorder{}
	d := newTestDialer(t, Policy{Allow: []string{"gw.example.com:443"}}, r)
	d.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8::1%eth0"), netip.MustParseAddr("203.0.113.7")}, nil
	}
	if _, err := d.DialContext(context.Background(), "tcp", "gw.example.com:443"); !errors.Is(err, ErrSpecialAddress) {
		t.Fatalf("err = %v，期望 ErrSpecialAddress", err)
	}
	if dials, _ := r.counts(); dials != 0 {
		t.Fatalf("带 zone 的解析结果不得触发拨号，实际 %d 次", dials)
	}
}

// Transport.Clone 必须保留 requireTLS：内嵌类型的 Clone 只返回裸 *http.Transport，会静默丢掉明文拒绝。
func TestTransportClonePreservesRequireTLS(t *testing.T) {
	tr := NewTransport(Policy{Allow: []string{"203.0.113.10:80"}}, true)
	c := tr.Clone()
	if !c.requireTLS || c.Proxy != nil || c.DialContext == nil {
		t.Fatalf("Clone 丢失约束：requireTLS=%v Proxy=%v DialContext=%v", c.requireTLS, c.Proxy != nil, c.DialContext != nil)
	}
	req, err := http.NewRequest(http.MethodGet, "http://203.0.113.10:80/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := c.RoundTrip(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("Clone 之后 requireTLS 仍应拒绝明文")
	} else if !errors.Is(err, ErrPlaintext) {
		t.Fatalf("err = %v，期望 ErrPlaintext", err)
	}
}

// 默认底层拨号器走真实回环：白名单里显式写的回环目标可以连上（离线、只用回环）。
func TestDefaultDialerConnectsToAllowlistedLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if c, err := ln.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	addr := ln.Addr().String()

	// 回环不在白名单里：即使是真实监听的端口也不拨。
	if _, err := NewDialer(Policy{}).DialContext(context.Background(), "tcp", addr); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("未列入白名单的回环目标 err = %v", err)
	}
	conn, err := NewDialer(Policy{Allow: []string{addr}}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("白名单内的回环目标应连上: %v", err)
	}
	_ = conn.Close()
}

func TestCanceledContextStopsDialing(t *testing.T) {
	r := &recorder{
		answers: map[string][]string{"gw.example.com": {remoteIP, "203.0.113.8"}},
		dialErr: map[string]error{remoteAddr: context.Canceled},
	}
	d := newTestDialer(t, Policy{Allow: []string{"gw.example.com:50443"}}, r)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.DialContext(ctx, "tcp", "gw.example.com:50443"); err == nil {
		t.Fatal("已取消的 ctx 应当失败")
	}
	if len(r.dials) != 1 {
		t.Fatalf("ctx 取消后不应继续尝试其他地址: %v", r.dials)
	}
}

// 代理环境变量被忽略：请求直接拨白名单目标，而不是环境变量里的代理。
func TestTransportIgnoresProxyEnvironment(t *testing.T) {
	const proxyAddr = "203.0.113.50:3128"
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "http://"+proxyAddr)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			r := &recorder{dialErr: map[string]error{}}
			target := "203.0.113.10:8443"
			r.dialErr[target] = errors.New("stop")
			tr := newTransport(newTestDialer(t, Policy{Allow: []string{target}}, r), false)
			if tr.Proxy != nil {
				t.Fatal("Transport.Proxy 必须为 nil")
			}
			req, err := http.NewRequest(http.MethodGet, scheme+"://"+target+"/x", nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := tr.RoundTrip(req); err == nil {
				_ = resp.Body.Close()
				t.Fatal("底层拨号返回错误，请求应当失败")
			}
			if len(r.dials) != 1 || r.dials[0] != "tcp "+target {
				t.Fatalf("应只拨白名单目标，实际 %v（不得拨环境变量里的代理 %s）", r.dials, proxyAddr)
			}
			tr.CloseIdleConnections()
		})
	}
}

// 经 Transport 访问非白名单目标：请求在拨号前失败。
func TestTransportRejectsNonAllowlisted(t *testing.T) {
	r := &recorder{}
	tr := newTransport(newTestDialer(t, Policy{Allow: []string{"203.0.113.10:443"}}, r), false)
	client := &http.Client{Transport: tr}
	for _, u := range []string{"https://203.0.113.11:443/", "http://203.0.113.10:80/", "https://evil.example.com/", "http://0.0.0.0:80/", "http://127.0.0.1:80/"} {
		resp, err := client.Get(u)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("GET %s 应当失败", u)
		}
		if !errors.Is(err, ErrNotAllowed) {
			t.Errorf("GET %s err = %v，期望 ErrNotAllowed", u, err)
		}
	}
	if dials, lookups := r.counts(); dials != 0 || lookups != 0 {
		t.Fatalf("dials=%d lookups=%d", dials, lookups)
	}
}

// requireTLS：明文 http 在拨号前被拒绝（即使目标在白名单内）。
func TestTransportRequireTLSRefusesPlaintext(t *testing.T) {
	r := &recorder{dialErr: map[string]error{"203.0.113.10:443": errors.New("stop")}}
	tr := newTransport(newTestDialer(t, Policy{Allow: []string{"203.0.113.10:443"}}, r), true)
	client := &http.Client{Transport: tr}

	resp, err := client.Get("http://203.0.113.10:443/secret?token=abc")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("明文 http 应当被拒绝")
	}
	if !errors.Is(err, ErrPlaintext) {
		t.Fatalf("err = %v，期望 ErrPlaintext", err)
	}
	// 本包自己的错误不回显路径与查询（http.Client 会把请求 URL 包进 *url.Error，所以直接看 RoundTrip）。
	req, err := http.NewRequest(http.MethodGet, "http://203.0.113.10:443/secret?token=abc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); err == nil || strings.Contains(err.Error(), "token=abc") || strings.Contains(err.Error(), "/secret") {
		t.Fatalf("错误文本不应回显路径与查询: %v", err)
	}
	if dials, _ := r.counts(); dials != 0 {
		t.Fatalf("被拒绝的明文请求不应拨号: %v", r.dials)
	}

	// https 照常走到拨号（这里由注入的底层错误终止）。
	if resp, err := client.Get("https://203.0.113.10:443/"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("底层拨号失败，请求应当失败")
	} else if errors.Is(err, ErrPlaintext) {
		t.Fatalf("https 不应被当作明文: %v", err)
	}
	if dials, _ := r.counts(); dials != 1 {
		t.Fatalf("https 请求应走到拨号一次: %v", r.dials)
	}
}

// requireTLS 的请求体按 RoundTripper 约定在拒绝时被关闭。
func TestTransportRequireTLSClosesBody(t *testing.T) {
	tr := newTransport(NewDialer(Policy{}), true)
	body := &closeRecorder{Reader: strings.NewReader("x")}
	req, err := http.NewRequest(http.MethodPost, "http://203.0.113.10:80/", body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); !errors.Is(err, ErrPlaintext) {
		t.Fatalf("err = %v", err)
	}
	if !body.closed {
		t.Fatal("拒绝请求时应关闭请求体")
	}
}

type closeRecorder struct {
	*strings.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }

// 真实 TLS 服务器（回环）：requireTLS 下 https 可用；https → http 的重定向降级被拒绝。
func TestTransportRequireTLSEndToEndAndRedirectDowngrade(t *testing.T) {
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("/downgrade", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+srv.Listener.Addr().String()+"/ok", http.StatusFound)
	})
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()

	tr := NewTransport(Policy{Allow: []string{addr}}, true)
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tr.TLSClientConfig.MinVersion = tls.VersionTLS12
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	resp, err := client.Get("https://" + addr + "/ok")
	if err != nil {
		t.Fatalf("白名单内的 https 应成功: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	resp, err = client.Get("https://" + addr + "/downgrade")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("重定向到明文 http 应被拒绝")
	}
	if !errors.Is(err, ErrPlaintext) {
		t.Fatalf("err = %v，期望 ErrPlaintext", err)
	}
}

func TestNewTransportDefaults(t *testing.T) {
	tr := NewTransport(Policy{}, false)
	if tr.Proxy != nil {
		t.Fatal("Proxy 必须为 nil")
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext 必须设置")
	}
	// requireTLS=false 仍受白名单约束。
	client := &http.Client{Transport: tr}
	if resp, err := client.Get("http://203.0.113.10:80/"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("空白名单下任何请求都应失败")
	} else if !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("err = %v", err)
	}
}

func TestParseTargetNormalization(t *testing.T) {
	good := map[string]string{
		"gw.example.com:443":        "gw.example.com:443",
		"GW.Example.COM.:443":       "gw.example.com:443",
		"203.0.113.7:443":           "203.0.113.7:443",
		"[::ffff:203.0.113.7]:443":  "203.0.113.7:443",
		"[2001:DB8::1]:443":         "[2001:db8::1]:443",
		"my_host.internal-net:1":    "my_host.internal-net:1",
		"localhost:65535":           "localhost:65535",
		"a.b-c.example.co.uk.:8080": "a.b-c.example.co.uk:8080",
	}
	for in, want := range good {
		got, err := parseTarget(in)
		if err != nil || got.key != want {
			t.Errorf("parseTarget(%q) = %q, %v，期望 %q", in, got.key, err, want)
		}
	}
	bad := []string{"", ":", "host", "host:", ":80", "host:0", "host:00", "host:080", "host:+80", "host:-1", "host:65536", "host:99999", "host:123456",
		"host:http", "host:8 0", "ho st:80", "host..example:80", ".example.com:80", "-:80x", "exa mple.com:80", "例子.测试:80", "Kexample.com:80", "gw.Kexample.com:80", "İ.example.com:80",
		"1.2.3:80", "0x7f.1:80", "2130706433:80", "1.2.3.4.5:80", "[fe80::1%eth0]:80", "a@b:80", "a/b:80", "a:b:80",
		strings.Repeat("a", 64) + ".com:80", strings.Repeat("a.", 130) + "com:80"}
	for _, in := range bad {
		if got, err := parseTarget(in); err == nil {
			t.Errorf("parseTarget(%q) 应当失败，得到 %+v", in, got)
		}
	}
}
