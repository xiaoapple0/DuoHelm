package remote

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testHost   = "duohelm.example.ts.net"
	testOrigin = "https://" + testHost
	apiHalt    = "/api/duohelm.kernel.v1.KernelService/Halt"
)

// secEnv 是安全中间件的测试环境：真实 Store 与 Auth（假时钟），next 处理器记录是否被调用以及看到的 context。
type secEnv struct {
	*authEnv
	sec    *Security
	hosts  []string
	called int
	gotCtx context.Context
	injCtx []AuditInfo
}

func newSecEnv(t *testing.T) *secEnv {
	t.Helper()
	se := &secEnv{authEnv: newAuthEnv(t, AuthOptions{}), hosts: []string{testHost}}
	sec, err := NewSecurity(SecurityOptions{
		Auth:         se.a,
		AllowedHosts: func() []string { return se.hosts },
		InjectAudit: func(ctx context.Context, info AuditInfo) context.Context {
			se.injCtx = append(se.injCtx, info)
			return ctx
		},
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	se.sec = sec
	return se
}

func (se *secEnv) next() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		se.called++
		se.gotCtx = r.Context()
		w.WriteHeader(http.StatusOK)
	})
}

// session 配对一台设备并返回它与 TLS 下的会话 Cookie。
func (se *secEnv) session(t *testing.T, role Role) (Device, *http.Cookie) {
	t.Helper()
	tk := se.ticket(t, role)
	sess, err := se.a.Redeem(ctx(), tk.Token, "192.0.2.9:4000")
	if err != nil {
		t.Fatal(err)
	}
	return sess.Device, &http.Cookie{Name: CookieNameSecure, Value: sess.CookieValue}
}

// tlsReq 构造一个 HTTPS 请求（r.TLS 非空），Host 与来源地址可定制。
func tlsReq(method, target, host string, hdr map[string]string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Host = host
	r.RemoteAddr = "192.0.2.1:50000"
	r.TLS = &tls.ConnectionState{}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func assertNoCORS(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for k := range w.Header() {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("响应不得带 CORS 头，但有 %s", k)
		}
	}
}

// 前三步校验（Guard）：每条攻击向量都是 403 且不进入下游、没有 CORS 头；合法请求放行。
func TestGuardAttackVectors(t *testing.T) {
	post := map[string]string{"Origin": testOrigin}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{"Origin": testOrigin}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	cases := []struct {
		name   string
		method string
		target string
		host   string
		hdr    map[string]string
		plain  bool // 回环明文（非 TLS）
		want   int
	}{
		// 基线与合法请求。
		{"合法 API POST", "POST", apiHalt, testHost, post, false, 200},
		{"合法 API POST（Host 带端口，Origin 带端口）", "POST", apiHalt, testHost + ":8443", map[string]string{"Origin": testOrigin + ":8443"}, false, 200},
		{"没有 Origin 但浏览器声明 same-origin", "POST", apiHalt, testHost, map[string]string{"Sec-Fetch-Site": "same-origin"}, false, 200},
		{"静态页 GET 不要求 Origin", "GET", "/index.html", testHost, nil, false, 200},
		{"静态页 HEAD", "HEAD", "/app.js", testHost, nil, false, 200},
		{"静态页 GET 带跨站 Sec-Fetch-Site 不受 noFramedAPI 约束", "GET", "/index.html", testHost, map[string]string{"Sec-Fetch-Site": "cross-site"}, false, 200},
		{"回环 IPv4 明文", "POST", apiHalt, "127.0.0.1:8443", map[string]string{"Origin": "http://127.0.0.1:8443"}, true, 200},
		{"回环 localhost 明文", "POST", apiHalt, "localhost:3000", map[string]string{"Origin": "http://localhost:3000"}, true, 200},
		{"回环 IPv6 明文", "POST", apiHalt, "[::1]:8443", map[string]string{"Origin": "http://[::1]:8443"}, true, 200},
		{"/pair 同源 POST", "POST", "/pair/abc", testHost, post, false, 200},

		// 1. Host 白名单（DNS 重绑定）。
		{"DNS 重绑定：陌生 Host", "POST", apiHalt, "evil.example.com", map[string]string{"Origin": "https://evil.example.com"}, false, 403},
		{"DNS 重绑定：陌生 Host 的静态页 GET", "GET", "/index.html", "evil.example.com", nil, false, 403},
		{"Host 为空", "POST", apiHalt, "", nil, false, 403},
		{"Host 是 0.0.0.0", "POST", apiHalt, "0.0.0.0:8443", map[string]string{"Origin": "https://0.0.0.0:8443"}, false, 403},
		{"Host 带 userinfo", "POST", apiHalt, "user@" + testHost, nil, false, 403},
		{"Host 带尾点", "POST", apiHalt, testHost + ".", nil, false, 403},
		{"Host 前缀拼接", "POST", apiHalt, testHost + ".evil.com", nil, false, 403},
		{"Host 端口非法", "POST", apiHalt, "127.0.0.1:99999", nil, false, 403},
		{"Host 端口为空", "POST", apiHalt, "127.0.0.1:", nil, false, 403},
		{"Host 端口前导零", "POST", apiHalt, "127.0.0.1:08443", nil, false, 403},
		{"Host 裸 IPv6", "POST", apiHalt, "::1", nil, false, 403},
		{"Host 方括号不闭合", "POST", apiHalt, "[::1", nil, false, 403},
		{"Host 是 localhost 的子域", "POST", apiHalt, "evil.localhost", nil, false, 403},
		{"Host 为大小写混合的允许主机", "POST", apiHalt, "DuoHelm.Example.TS.net", map[string]string{"Origin": testOrigin}, false, 200},

		// 2. noFramedAPI。
		{"Origin: null", "POST", apiHalt, testHost, map[string]string{"Origin": "null"}, false, 403},
		{"Origin: NULL（大小写）", "POST", apiHalt, testHost, map[string]string{"Origin": "NULL"}, false, 403},
		{"iframe", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Dest": "iframe"}), false, 403},
		{"frame", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Dest": "frame"}), false, 403},
		{"IFrame（大小写）", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Dest": "IFrame"}), false, 403},
		{"embed", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Dest": "embed"}), false, 403},
		{"object", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Dest": "object"}), false, 403},
		{"Sec-Fetch-Dest: empty 正常 fetch", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Dest": "empty"}), false, 200},
		{"Sec-Fetch-Site: cross-site 即使 Origin 同源", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Site": "cross-site"}), false, 403},
		{"Sec-Fetch-Site: same-origin", "POST", apiHalt, testHost, with(map[string]string{"Sec-Fetch-Site": "same-origin"}), false, 200},
		{"/API 大小写绕过路径 + GET", "GET", "/API/x", testHost, map[string]string{"Origin": "null"}, false, 403},
		{"/./api 路径绕过 + iframe", "POST", "/./api/x", testHost, with(map[string]string{"Sec-Fetch-Dest": "iframe"}), false, 403},
		{"//api 路径绕过 + cross-site", "POST", "//api/x", testHost, with(map[string]string{"Sec-Fetch-Site": "cross-site"}), false, 403},

		// 3. POST 与同源 Origin。
		{"跨站 Origin", "POST", apiHalt, testHost, map[string]string{"Origin": "https://evil.example.com"}, false, 403},
		{"Origin 是 http 降级", "POST", apiHalt, testHost, map[string]string{"Origin": "http://" + testHost}, false, 403},
		{"Origin 端口不同", "POST", apiHalt, testHost + ":8443", map[string]string{"Origin": testOrigin + ":9443"}, false, 403},
		{"Origin 带路径", "POST", apiHalt, testHost, map[string]string{"Origin": testOrigin + "/"}, false, 403},
		{"Origin 是子域", "POST", apiHalt, testHost, map[string]string{"Origin": "https://a." + testHost}, false, 403},
		{"Origin 为空串", "POST", apiHalt, testHost, map[string]string{"Origin": ""}, false, 403},
		{"回环明文 Origin 端口不同", "POST", apiHalt, "127.0.0.1:8443", map[string]string{"Origin": "http://127.0.0.1:9"}, true, 403},
		{"回环明文 Origin 用 https", "POST", apiHalt, "127.0.0.1:8443", map[string]string{"Origin": "https://127.0.0.1:8443"}, true, 403},
		{"缺失 Origin 且无任何 Fetch 元数据", "POST", apiHalt, testHost, nil, false, 403},
		{"缺失 Origin 且 Sec-Fetch-Site: same-site", "POST", apiHalt, testHost, map[string]string{"Sec-Fetch-Site": "same-site"}, false, 403},
		{"缺失 Origin 且 Sec-Fetch-Site: none", "POST", apiHalt, testHost, map[string]string{"Sec-Fetch-Site": "none"}, false, 403},
		{"GET 调写接口", "GET", apiHalt, testHost, post, false, 403},
		{"GET /api 且同源", "GET", "/api/", testHost, post, false, 403},
		{"PUT 调写接口", "PUT", apiHalt, testHost, post, false, 403},
		{"DELETE 调写接口", "DELETE", apiHalt, testHost, post, false, 403},
		{"OPTIONS 预检（跨站）", "OPTIONS", apiHalt, testHost, map[string]string{"Origin": "https://evil.example.com", "Access-Control-Request-Method": "POST"}, false, 403},
		{"OPTIONS 预检（同源也不放行）", "OPTIONS", apiHalt, testHost, post, false, 403},
		{"/pair 跨站 POST（CSRF 配对）", "POST", "/pair/abc", testHost, map[string]string{"Origin": "https://evil.example.com"}, false, 403},
		{"/pair 缺失 Origin 的 POST", "POST", "/pair/abc", testHost, nil, false, 403},
		{"非 API 路径的 PUT 视为修改类", "PUT", "/anything", testHost, map[string]string{"Origin": "https://evil.example.com"}, false, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			se := newSecEnv(t)
			r := tlsReq(c.method, c.target, c.host, c.hdr)
			if c.plain {
				r.TLS = nil
			}
			w := serve(se.sec.Guard(se.next()), r)
			if w.Code != c.want {
				t.Fatalf("状态码 = %d，期望 %d", w.Code, c.want)
			}
			if c.want == 403 {
				if se.called != 0 {
					t.Fatal("被拒绝的请求不得进入下游处理器")
				}
				assertNoCORS(t, w)
			} else if se.called != 1 {
				t.Fatalf("放行的请求应进入下游，called = %d", se.called)
			}
		})
	}
}

// Origin 重复（多个头值）一律拒绝；Sec-Fetch-Dest 多值里任一为 iframe 也拒绝。
func TestGuardMultiValuedHeaders(t *testing.T) {
	se := newSecEnv(t)
	r := tlsReq("POST", apiHalt, testHost, nil)
	r.Header["Origin"] = []string{testOrigin, testOrigin}
	if w := serve(se.sec.Guard(se.next()), r); w.Code != 403 {
		t.Fatalf("重复 Origin = %d", w.Code)
	}
	r = tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
	r.Header["Sec-Fetch-Dest"] = []string{"empty", "iframe"}
	if w := serve(se.sec.Guard(se.next()), r); w.Code != 403 {
		t.Fatalf("多值 Sec-Fetch-Dest 含 iframe = %d", w.Code)
	}
	r = tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
	r.Header["Sec-Fetch-Site"] = []string{"same-origin", "cross-site"}
	if w := serve(se.sec.Guard(se.next()), r); w.Code != 403 {
		t.Fatalf("多值 Sec-Fetch-Site 含 cross-site = %d", w.Code)
	}
	if se.called != 0 {
		t.Fatal("不得进入下游")
	}
}

// Host 白名单随配置热变化；带端口的配置项要求端口一致；没有 AllowedHosts 时只有回环。
func TestGuardAllowedHostsDynamic(t *testing.T) {
	se := newSecEnv(t)
	h := se.sec.Guard(se.next())
	req := func(host string) int {
		return serve(h, tlsReq("GET", "/x", host, nil)).Code
	}
	if req("nas.lan") != 403 {
		t.Fatal("未配置的主机应 403")
	}
	se.hosts = []string{"nas.lan", "192.168.1.5", "tail.example.ts.net:8443", "[fd7a::1]"}
	for host, want := range map[string]int{
		"nas.lan": 200, "nas.lan:8443": 200, "192.168.1.5:9": 200, "192.168.1.6": 403,
		"tail.example.ts.net:8443": 200, "tail.example.ts.net:9443": 403, "tail.example.ts.net": 403,
		"[fd7a::1]:443": 200, "[fd7a::2]:443": 403, "127.0.0.1": 200, "[::ffff:127.0.0.1]:1": 200,
	} {
		if got := req(host); got != want {
			t.Errorf("Host %q = %d，期望 %d", host, got, want)
		}
	}
	se.hosts = nil
	if req("nas.lan") != 403 || req("localhost:1") != 200 {
		t.Fatal("清空后应只剩回环")
	}
	sec, err := NewSecurity(SecurityOptions{Auth: se.a, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if serve(sec.Guard(se.next()), tlsReq("GET", "/x", "nas.lan", nil)).Code != 403 {
		t.Fatal("AllowedHosts 为 nil 时只允许回环")
	}
}

func TestSplitHost(t *testing.T) {
	cases := []struct {
		in         string
		host, port string
		ok         bool
	}{
		{"example.com", "example.com", "", true},
		{"example.com:8443", "example.com", "8443", true},
		{"127.0.0.1:1", "127.0.0.1", "1", true},
		{"[::1]", "::1", "", true},
		{"[::1]:443", "::1", "443", true},
		{"[::ffff:7f00:1]:443", "127.0.0.1", "443", true},
		{"::1", "", "", false},
		{"[::1]x", "", "", false},
		{"[::1", "", "", false},
		{"[fe80::1%eth0]:1", "", "", false},
		{"[127.0.0.1]:1", "", "", false},
		{"", "", "", false},
		{":80", "", "", false},
		{"a b", "", "", false},
		{"a_b.com", "", "", false},
		{".a.com", "", "", false},
		{"a.com.", "", "", false},
		{"a.com:0", "", "", false},
		{"a.com:65536", "", "", false},
		{"a.com:+80", "", "", false},
		{"a.com:80:80", "", "", false},
	}
	for _, c := range cases {
		host, port, ok := splitHost(c.in)
		if host != c.host || port != c.port || ok != c.ok {
			t.Errorf("splitHost(%q) = %q %q %v，期望 %q %q %v", c.in, host, port, ok, c.host, c.port, c.ok)
		}
	}
}

// 第四步：Cookie 认证。
func TestAuthenticateVectors(t *testing.T) {
	t.Run("没有 Cookie 401", func(t *testing.T) {
		se := newSecEnv(t)
		w := serve(se.sec.Authenticate(se.next()), tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin}))
		if w.Code != 401 || se.called != 0 {
			t.Fatalf("code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("Connect 客户端得到 unauthenticated 错误体", func(t *testing.T) {
		se := newSecEnv(t)
		r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin, "Content-Type": "application/json", "Connect-Protocol-Version": "1"})
		w := serve(se.sec.Authenticate(se.next()), r)
		if w.Code != 401 || !strings.Contains(w.Body.String(), "unauthenticated") {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})
	t.Run("伪造 Cookie 401", func(t *testing.T) {
		se := newSecEnv(t)
		r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
		r.AddCookie(&http.Cookie{Name: CookieNameSecure, Value: strings.Repeat("A", 43)})
		if w := serve(se.sec.Authenticate(se.next()), r); w.Code != 401 || se.called != 0 {
			t.Fatalf("code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("已吊销设备的 Cookie 立刻 401", func(t *testing.T) {
		se := newSecEnv(t)
		dev, ck := se.session(t, RoleOps)
		h := se.sec.Handler(se.next())
		mk := func() *http.Request {
			r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
			r.AddCookie(ck)
			return r
		}
		if w := serve(h, mk()); w.Code != 200 {
			t.Fatalf("吊销前 = %d", w.Code)
		}
		if _, err := se.s.Revoke(ctx(), cli, dev.DeviceID); err != nil {
			t.Fatal(err)
		}
		before := se.called
		if w := serve(h, mk()); w.Code != 401 || se.called != before {
			t.Fatalf("吊销后 code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("HTTPS 下普通名 Cookie 不被接受", func(t *testing.T) {
		se := newSecEnv(t)
		_, ck := se.session(t, RoleOps)
		r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
		r.AddCookie(&http.Cookie{Name: CookieNamePlain, Value: ck.Value})
		if w := serve(se.sec.Handler(se.next()), r); w.Code != 401 {
			t.Fatalf("code=%d", w.Code)
		}
	})
	t.Run("非回环明文 403", func(t *testing.T) {
		se := newSecEnv(t)
		_, ck := se.session(t, RoleOps)
		se.hosts = []string{"nas.lan"}
		r := tlsReq("POST", apiHalt, "nas.lan", map[string]string{"Origin": "http://nas.lan"})
		r.TLS = nil
		r.AddCookie(&http.Cookie{Name: CookieNamePlain, Value: ck.Value})
		w := serve(se.sec.Handler(se.next()), r)
		if w.Code != 403 || se.called != 0 {
			t.Fatalf("code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("读库失败 500 而不是放行", func(t *testing.T) {
		se := newSecEnv(t)
		_, ck := se.session(t, RoleOps)
		if err := se.st.Close(); err != nil {
			t.Fatal(err)
		}
		r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
		r.AddCookie(ck)
		if w := serve(se.sec.Handler(se.next()), r); w.Code != 500 || se.called != 0 {
			t.Fatalf("code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("库返回的哈希与请求不符时拒绝（常量时间比对）", func(t *testing.T) {
		se := newSecEnv(t)
		_, ck := se.session(t, RoleOps)
		se.a.lookup = func(ctx context.Context, h string) (Device, string, error) {
			d, _, err := se.s.lookupByTokenHash(ctx, h)
			return d, tokenHash(99), err // 构造“查到的行哈希不同”
		}
		r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
		r.AddCookie(ck)
		if w := serve(se.sec.Handler(se.next()), r); w.Code != 401 || se.called != 0 {
			t.Fatalf("code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("前置校验先于认证：陌生 Host 即使 Cookie 有效也是 403", func(t *testing.T) {
		se := newSecEnv(t)
		_, ck := se.session(t, RoleAdmin)
		r := tlsReq("POST", apiHalt, "evil.example.com", map[string]string{"Origin": "https://evil.example.com"})
		r.AddCookie(ck)
		if w := serve(se.sec.Handler(se.next()), r); w.Code != 403 || se.called != 0 {
			t.Fatalf("code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("跨站 Origin 即使 Cookie 有效也是 403", func(t *testing.T) {
		se := newSecEnv(t)
		_, ck := se.session(t, RoleAdmin)
		r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": "https://evil.example.com"})
		r.AddCookie(ck)
		if w := serve(se.sec.Handler(se.next()), r); w.Code != 403 || se.called != 0 {
			t.Fatalf("code=%d called=%d", w.Code, se.called)
		}
	})
	t.Run("未认证的请求不触发 last_seen 写入", func(t *testing.T) {
		se := newSecEnv(t)
		dev, _ := se.session(t, RoleOps)
		se.clk.Advance(time.Hour)
		serve(se.sec.Handler(se.next()), tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin}))
		got, _ := se.s.GetDevice(ctx(), dev.DeviceID)
		if got.LastSeenNs != dev.LastSeenNs {
			t.Fatal("未认证请求不应更新 last_seen_ns")
		}
	})
}

// 审计上下文：client、device_id、role、remote_addr 经注入钩子与 context 透传；reauth_cred_id 由二次验证层追加。
func TestAuditContextPropagation(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		wantAddr   string
	}{
		{"IPv4", "198.51.100.7:51234", "198.51.100.7"},
		{"IPv6", "[2001:db8::1]:51234", "2001:db8::1"},
		{"IPv4-mapped", "[::ffff:198.51.100.7]:1", "198.51.100.7"},
		{"无法解析的来源不写 remote_addr", "pipe", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			se := newSecEnv(t)
			dev, ck := se.session(t, RoleAdmin)
			r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
			r.RemoteAddr = c.remoteAddr
			r.AddCookie(ck)
			if w := serve(se.sec.Handler(se.next()), r); w.Code != 200 {
				t.Fatalf("code=%d", w.Code)
			}
			want := AuditInfo{Client: "web", DeviceID: dev.DeviceID, Role: RoleAdmin, RemoteAddr: c.wantAddr}
			if len(se.injCtx) != 1 || se.injCtx[0] != want {
				t.Fatalf("注入钩子收到 %+v，期望 %+v", se.injCtx, want)
			}
			got, ok := AuditInfoFrom(se.gotCtx)
			if !ok || got != want {
				t.Fatalf("context 里的 AuditInfo = %+v %v", got, ok)
			}
			d, ok := DeviceFrom(se.gotCtx)
			if !ok || d.DeviceID != dev.DeviceID || d.Role != RoleAdmin {
				t.Fatalf("DeviceFrom = %+v %v", d, ok)
			}
			meta := want.Meta()
			wantMeta := map[string]any{"device_id": dev.DeviceID, "role": "admin"}
			if c.wantAddr != "" {
				wantMeta["remote_addr"] = c.wantAddr
			}
			if !reflect.DeepEqual(meta, wantMeta) {
				t.Fatalf("Meta = %v，期望 %v", meta, wantMeta)
			}

			// 二次验证层追加 reauth_cred_id：钩子再次被调用，之后的 context 带上它。
			ctx2 := se.sec.WithReauthCredID(se.gotCtx, "cred-abc")
			got2, _ := AuditInfoFrom(ctx2)
			if got2.ReauthCredID != "cred-abc" || len(se.injCtx) != 2 || se.injCtx[1].ReauthCredID != "cred-abc" {
				t.Fatalf("WithReauthCredID 后 = %+v，钩子 %+v", got2, se.injCtx)
			}
			if m := got2.Meta(); m["reauth_cred_id"] != "cred-abc" {
				t.Fatalf("Meta 缺 reauth_cred_id: %v", m)
			}
			if orig, _ := AuditInfoFrom(se.gotCtx); orig.ReauthCredID != "" {
				t.Fatal("WithReauthCredID 不得修改原 context")
			}
		})
	}
}

func TestWithReauthCredIDWithoutAuthIsNoop(t *testing.T) {
	se := newSecEnv(t)
	c := context.Background()
	if got := se.sec.WithReauthCredID(c, "x"); got != c {
		t.Fatal("没有 AuditInfo 的 context 应原样返回")
	}
	if len(se.injCtx) != 0 {
		t.Fatal("不应调用钩子")
	}
	se2 := newSecEnv(t)
	_, ck := se2.session(t, RoleAdmin)
	r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
	r.AddCookie(ck)
	serve(se2.sec.Handler(se2.next()), r)
	if got := se2.sec.WithReauthCredID(se2.gotCtx, ""); got != se2.gotCtx {
		t.Fatal("空 cred_id 应原样返回")
	}
}

// last_seen_ns 节流：间隔内不写；超过间隔写一次；吊销设备不被“续命”。
func TestLastSeenThrottled(t *testing.T) {
	se := newSecEnv(t)
	dev, ck := se.session(t, RoleOps)
	h := se.sec.Handler(se.next())
	hit := func() {
		t.Helper()
		r := tlsReq("POST", apiHalt, testHost, map[string]string{"Origin": testOrigin})
		r.AddCookie(ck)
		if w := serve(h, r); w.Code != 200 {
			t.Fatalf("code=%d", w.Code)
		}
	}
	seen := func() int64 {
		t.Helper()
		d, err := se.s.GetDevice(ctx(), dev.DeviceID)
		if err != nil {
			t.Fatal(err)
		}
		return d.LastSeenNs
	}
	start := seen()
	se.clk.Advance(30 * time.Second)
	hit()
	if got := seen(); got != start {
		t.Fatalf("间隔内不应更新: %d != %d", got, start)
	}
	se.clk.Advance(31 * time.Second) // 距配对 61s
	hit()
	updated := seen()
	if want := se.clk.Now().UnixNano(); updated != want {
		t.Fatalf("超过间隔应更新为当前时间 %d，实际 %d", want, updated)
	}
	se.clk.Advance(10 * time.Second)
	hit()
	if got := seen(); got != updated {
		t.Fatalf("刚更新过不应再写: %d != %d", got, updated)
	}
}

func TestTouchDevice(t *testing.T) {
	e := newEnv(t)
	d := e.pair(t, "phone", RoleOps, 1)
	touch := func(id string, iv time.Duration) bool {
		t.Helper()
		ok, err := e.s.TouchDevice(ctx(), id, iv)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if touch(d.DeviceID, time.Minute) {
		t.Fatal("刚配对（间隔未到）不应更新")
	}
	e.clk.Advance(59 * time.Second)
	if touch(d.DeviceID, time.Minute) {
		t.Fatal("59s 不应更新")
	}
	e.clk.Advance(time.Second)
	if !touch(d.DeviceID, time.Minute) {
		t.Fatal("60s 应更新")
	}
	got, _ := e.s.GetDevice(ctx(), d.DeviceID)
	if got.LastSeenNs != e.clk.Now().UnixNano() {
		t.Fatalf("last_seen_ns = %d", got.LastSeenNs)
	}
	if touch(d.DeviceID, 0) {
		t.Fatal("同一时刻间隔 0 也不应重复写")
	}
	e.clk.Advance(time.Nanosecond)
	if !touch(d.DeviceID, 0) {
		t.Fatal("间隔 0 且时间前进应更新")
	}
	if touch(strings.Repeat("0", DeviceIDLen), 0) {
		t.Fatal("不存在的设备应是空操作")
	}
	if _, err := e.s.TouchDevice(ctx(), "BAD", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("非法 device_id: %v", err)
	}
	if _, err := e.s.TouchDevice(ctx(), d.DeviceID, -1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("负间隔: %v", err)
	}
	if _, err := e.s.Revoke(ctx(), cli, d.DeviceID); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Hour)
	before, _ := e.s.GetDevice(ctx(), d.DeviceID)
	if touch(d.DeviceID, 0) {
		t.Fatal("已吊销设备不应更新")
	}
	if after, _ := e.s.GetDevice(ctx(), d.DeviceID); after.LastSeenNs != before.LastSeenNs {
		t.Fatal("已吊销设备的 last_seen_ns 不得变化")
	}
}

func TestNewSecurityValidation(t *testing.T) {
	if _, err := NewSecurity(SecurityOptions{}); err == nil {
		t.Fatal("Auth 为空应报错")
	}
	ae := newAuthEnv(t, AuthOptions{})
	if _, err := NewSecurity(SecurityOptions{Auth: ae.a, LastSeenInterval: -1}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("负间隔: %v", err)
	}
	sec, err := NewSecurity(SecurityOptions{Auth: ae.a})
	if err != nil || sec.interval != DefaultLastSeenInterval {
		t.Fatalf("默认间隔 = %v %v", sec.interval, err)
	}
}

// 端到端：真实回环 HTTP 服务 + 真实 http.Client。中间件不包装 ResponseWriter，流式响应的 Flusher 仍然可用；
// 回环明文同样要先配对（duohelm_session）。
func TestSecurityEndToEndLoopback(t *testing.T) {
	se := newSecEnv(t)
	var flusher atomic.Bool
	mux := http.NewServeMux()
	mux.Handle(PairPathPrefix, se.sec.Guard(se.a.PairHandler()))
	mux.Handle(APIPathPrefix+"/", se.sec.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, ok := w.(http.Flusher)
		flusher.Store(ok)
		info, _ := AuditInfoFrom(r.Context())
		_, _ = io.WriteString(w, info.DeviceID)
	})))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := noRedirect(srv.Client())
	origin := srv.URL // http://127.0.0.1:port

	post := func(url string, hdr map[string]string, ck *http.Cookie) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", url, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		if ck != nil {
			req.AddCookie(ck)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	// 配对 POST 缺 Origin → 403；带同源 Origin 才成功。
	tk := se.ticket(t, RoleOps)
	if resp, _ := post(srv.URL+PairPathPrefix+tk.Token, nil, nil); resp.StatusCode != 403 {
		t.Fatalf("缺 Origin 的配对 POST = %d", resp.StatusCode)
	}
	resp, _ := post(srv.URL+PairPathPrefix+tk.Token, map[string]string{"Origin": origin}, nil)
	ck := findCookie(resp, CookieNamePlain)
	if resp.StatusCode != http.StatusSeeOther || ck == nil {
		t.Fatalf("同源配对 = %d %v", resp.StatusCode, resp.Header)
	}
	api := srv.URL + APIPathPrefix + "/x"
	if resp, _ := post(api, map[string]string{"Origin": origin}, nil); resp.StatusCode != 401 {
		t.Fatalf("未带 Cookie = %d", resp.StatusCode)
	}
	resp, body := post(api, map[string]string{"Origin": origin}, ck)
	if resp.StatusCode != 200 || len(body) != DeviceIDLen || !flusher.Load() {
		t.Fatalf("带 Cookie = %d %q flusher=%v", resp.StatusCode, body, flusher.Load())
	}
	if resp, _ := post(api, map[string]string{"Origin": "null"}, ck); resp.StatusCode != 403 {
		t.Fatalf("Origin: null = %d", resp.StatusCode)
	}
	if resp, _ := post(api, map[string]string{"Origin": origin, "Sec-Fetch-Dest": "iframe"}, ck); resp.StatusCode != 403 {
		t.Fatalf("iframe = %d", resp.StatusCode)
	}
	// 经由 DNS 重绑定把陌生主机名指向本机：Host 不在白名单。
	req, _ := http.NewRequest("POST", api, nil)
	req.Host = "attacker.example"
	req.Header.Set("Origin", "http://attacker.example")
	req.AddCookie(ck)
	rresp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = rresp.Body.Close()
	if rresp.StatusCode != 403 {
		t.Fatalf("重绑定 Host = %d", rresp.StatusCode)
	}
}

// noFramedAPI 的判定函数本身：Origin: null 在完整链路里还会被同源校验拒绝，所以这里直接锁定第二步的口径，
// 防止它被同源校验“顺带遮住”后悄悄失效。
func TestFramedReason(t *testing.T) {
	cases := []struct {
		name string
		hdr  http.Header
		want string
	}{
		{"空", http.Header{}, ""},
		{"Origin null", http.Header{"Origin": {"null"}}, "framed-origin-null"},
		{"Origin NULL 带空白", http.Header{"Origin": {" NULL "}}, "framed-origin-null"},
		{"Origin 同源", http.Header{"Origin": {testOrigin}}, ""},
		{"Dest iframe", http.Header{"Sec-Fetch-Dest": {"iframe"}}, "framed-fetch-dest"},
		{"Dest frame", http.Header{"Sec-Fetch-Dest": {"Frame"}}, "framed-fetch-dest"},
		{"Dest empty", http.Header{"Sec-Fetch-Dest": {"empty"}}, ""},
		{"Site cross-site", http.Header{"Sec-Fetch-Site": {"cross-site"}}, "cross-site"},
		{"Site same-site 不属于第二步", http.Header{"Sec-Fetch-Site": {"same-site"}}, ""},
	}
	for _, c := range cases {
		if got := framedReason(c.hdr); got != c.want {
			t.Errorf("%s: framedReason = %q，期望 %q", c.name, got, c.want)
		}
	}
}

// 拒绝日志不得泄露还没消费的一次性配对令牌：/pair/<token> 因 Host、Origin 等被 Guard 拒绝时，path 字段必须脱敏，
// 路径变体（/./、//、大小写、% 编码）同样处理；非配对路径保持原样便于排障。
func TestGuardRejectLogRedactsPairToken(t *testing.T) {
	const token = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdE"
	cases := []struct {
		name     string
		method   string
		target   string
		host     string
		hdr      map[string]string
		wantPath string
	}{
		{"Host 不在白名单", "GET", "/pair/" + token, "evil.example", nil, "/pair/[REDACTED]"},
		{"POST 缺 Origin", "POST", "/pair/" + token, testHost, nil, "/pair/[REDACTED]"},
		{"POST 跨站 Origin", "POST", "/pair/" + token, testHost, map[string]string{"Origin": "https://evil.example"}, "/pair/[REDACTED]"},
		{"点段变体", "POST", "/./pair/" + token, testHost, nil, "/pair/[REDACTED]"},
		{"双斜杠变体", "POST", "//pair/" + token, testHost, nil, "/pair/[REDACTED]"},
		{"大小写变体", "POST", "/PAIR/" + token, testHost, nil, "/pair/[REDACTED]"},
		{"百分号编码变体", "POST", "/%70air/" + token, testHost, nil, "/pair/[REDACTED]"},
		{"非配对路径保持原样", "POST", "/other/page", testHost, nil, "/other/page"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			se := newSecEnv(t)
			var buf strings.Builder
			se.sec.log = slog.New(slog.NewTextHandler(&buf, nil))
			w := serve(se.sec.Guard(se.next()), tlsReq(c.method, c.target, c.host, c.hdr))
			if w.Code != http.StatusForbidden || se.called != 0 {
				t.Fatalf("应 403 且不进入下游：code=%d called=%d", w.Code, se.called)
			}
			out := buf.String()
			if strings.Contains(out, token) {
				t.Errorf("拒绝日志泄露了配对令牌：%s", out)
			}
			if !strings.Contains(out, "path="+c.wantPath) {
				t.Errorf("日志 path 字段应为 %q，实际日志：%s", c.wantPath, out)
			}
		})
	}
}
