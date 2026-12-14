package loopback

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/desktop/internal/proxy"
	"github.com/xiaoapple0/duohelm/web"
)

// 编译期断言：生产里的 API 处理器 *proxy.Proxy 满足 Options.API。
var _ http.Handler = (*proxy.Proxy)(nil)

// class 是判定表里的一类请求。build 返回该类请求的“完全合规”基线（调用方再按用例覆盖单个字段）。
type class struct {
	name  string
	entry bool
	build func(h *harness, cookie string) req
}

func classes() []class {
	return []class{
		{"入口", true, func(h *harness, _ string) req {
			return req{path: h.keyPath(), header: map[string][]string{"Sec-Fetch-Site": {"none"}}}
		}},
		{"顶层导航", false, func(_ *harness, cookie string) req {
			return req{path: "/", header: authed(cookie, map[string][]string{"Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Site": {"none"}})}
		}},
		{"API 请求", false, func(_ *harness, cookie string) req {
			return req{method: http.MethodPost, path: "/api/duohelm.kernel.v1.KernelService/GetStatus", header: authed(cookie, nil)}
		}},
		{"静态资源", false, func(_ *harness, cookie string) req {
			return req{path: "/app.js", header: authed(cookie, nil)}
		}},
	}
}

// accepted 判断响应是否算“通过四道判定”：入口是 303，其余不是 403。
func accepted(c class, resp *http.Response) bool {
	if c.entry {
		return resp.StatusCode == http.StatusSeeOther
	}
	return resp.StatusCode != http.StatusForbidden
}

func TestEntryIssuesSessionCookieAndRedirects(t *testing.T) {
	h := newHarness(t, nil)
	entry := h.srv.EntryURL()
	prefix := "http://" + h.srv.Addr() + AuthPrefix
	if !strings.HasPrefix(entry, prefix) {
		t.Fatalf("EntryURL = %q，应以 %q 开头", entry, prefix)
	}
	key := strings.TrimPrefix(entry, prefix)
	if raw, err := base64.RawURLEncoding.DecodeString(key); err != nil || len(raw) != 32 {
		t.Fatalf("入口钥匙应是 32 字节随机数的 Base64URL，解码得 %d 字节，err=%v", len(raw), err)
	}
	if !strings.HasPrefix(h.srv.Addr(), "127.0.0.1:") {
		t.Fatalf("监听地址 = %q，应在 127.0.0.1 上", h.srv.Addr())
	}

	resp := h.do(req{path: AuthPrefix + key, header: map[string][]string{"Sec-Fetch-Site": {"none"}}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("入口状态码 = %d，期望 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("Location = %q，期望 /（钥匙不得留在地址栏）", loc)
	}
	assertNoCORS(t, resp)
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("应恰好签发一个 Cookie，实际 %d 个", len(cookies))
	}
	c := cookies[0]
	if c.Name != CookieName || c.Path != "/" || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Errorf("Cookie 属性不对: %+v", c)
	}
	if c.Domain != "" || c.MaxAge != 0 || !c.Expires.IsZero() {
		t.Errorf("Cookie 应是无 Domain 的会话 Cookie: %+v", c)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(c.Value); err != nil || len(raw) != 32 {
		t.Errorf("会话 Cookie 应是 32 字节随机数，解码得 %d 字节，err=%v", len(raw), err)
	}
	if strings.Contains(body(t, resp), key) || strings.Contains(resp.Header.Get("Location"), key) {
		t.Error("响应不应回显入口钥匙")
	}

	// 用换到的 Cookie 取首页。
	page := h.do(req{path: "/", header: authed(c.Value, map[string][]string{"Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Site": {"same-origin"}})})
	if page.StatusCode != http.StatusOK || !strings.Contains(body(t, page), "<title>home</title>") {
		t.Errorf("带 Cookie 取首页失败: %d", page.StatusCode)
	}
}

func TestEntryKeyIsSingleUse(t *testing.T) {
	h := newHarness(t, nil)
	p := h.keyPath()
	hd := map[string][]string{"Sec-Fetch-Site": {"none"}}
	if resp := h.do(req{path: p, header: hd}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("首次使用应成功，实际 %d", resp.StatusCode)
	}
	again := h.do(req{path: p, header: hd})
	assertForbidden(t, again, "重复使用入口钥匙")
}

func TestEntryKeyExpiry(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.KeyTTL = 30 * time.Second })
	hd := map[string][]string{"Sec-Fetch-Site": {"none"}}

	// TTL 之内仍有效。
	p := h.keyPath()
	h.clock.Advance(30*time.Second - time.Nanosecond)
	if resp := h.do(req{path: p, header: hd}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("到期前一刻应仍有效，实际 %d", resp.StatusCode)
	}

	// 恰好到期即失效，失效后也不能再用（钥匙已被清除）。
	p = h.keyPath()
	h.clock.Advance(30 * time.Second)
	assertForbidden(t, h.do(req{path: p, header: hd}), "到期的入口钥匙")
	h.clock.Advance(-time.Hour)
	assertForbidden(t, h.do(req{path: p, header: hd}), "过期钥匙用完即焚后不可再用")
}

func TestDefaultKeyTTLIsSixtySeconds(t *testing.T) {
	h := newHarness(t, nil)
	hd := map[string][]string{"Sec-Fetch-Site": {"none"}}
	p := h.keyPath()
	h.clock.Advance(59 * time.Second)
	if resp := h.do(req{path: p, header: hd}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("59s 内应有效，实际 %d", resp.StatusCode)
	}
	p = h.keyPath()
	h.clock.Advance(60 * time.Second)
	assertForbidden(t, h.do(req{path: p, header: hd}), "默认 60s 到期")
}

func TestNewEntryURLInvalidatesPreviousKey(t *testing.T) {
	h := newHarness(t, nil)
	hd := map[string][]string{"Sec-Fetch-Site": {"none"}}
	first := h.keyPath()
	second := h.keyPath()
	if first == second {
		t.Fatal("两次 EntryURL 应得到不同的钥匙")
	}
	assertForbidden(t, h.do(req{path: first, header: hd}), "被新钥匙取代的旧钥匙")
	if resp := h.do(req{path: second, header: hd}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("最新钥匙应可用，实际 %d", resp.StatusCode)
	}
}

func TestWrongKeyDoesNotBurnRealKey(t *testing.T) {
	h := newHarness(t, nil)
	hd := map[string][]string{"Sec-Fetch-Site": {"none"}}
	p := h.keyPath()
	for _, wrong := range []string{AuthPrefix, AuthPrefix + "x", AuthPrefix + strings.Repeat("A", 43), p + "A", p[:len(p)-1]} {
		assertForbidden(t, h.do(req{path: wrong, header: hd}), "错误钥匙 "+strconv.Itoa(len(wrong)))
	}
	if resp := h.do(req{path: p, header: hd}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("错误尝试不应消耗真钥匙，实际 %d", resp.StatusCode)
	}
}

func TestNoEntryKeyBeforeEntryURL(t *testing.T) {
	h := newHarness(t, nil)
	assertForbidden(t, h.do(req{path: AuthPrefix + strings.Repeat("A", 43), header: map[string][]string{"Sec-Fetch-Site": {"none"}}}), "尚未生成钥匙")
}

func TestEntryRejectsNonGetWithoutBurningKey(t *testing.T) {
	h := newHarness(t, nil)
	p := h.keyPath()
	hd := map[string][]string{"Sec-Fetch-Site": {"none"}}
	for _, m := range []string{http.MethodPost, http.MethodHead, http.MethodPut, http.MethodDelete} {
		assertForbidden(t, h.do(req{method: m, path: p, header: hd}), "入口 "+m)
	}
	if resp := h.do(req{path: p, header: hd}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("非 GET 尝试不应消耗钥匙，实际 %d", resp.StatusCode)
	}
}

func TestConcurrentRedeemSucceedsExactlyOnce(t *testing.T) {
	h := newHarness(t, nil)
	p := h.keyPath()
	const n = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	statuses := make(chan int, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hr, err := http.NewRequest(http.MethodGet, "http://"+h.srv.Addr()+p, nil)
			if err != nil {
				statuses <- -1
				return
			}
			hr.Header.Set("Sec-Fetch-Site", "none")
			resp, err := h.client.Do(hr)
			if err != nil {
				statuses <- -1
				return
			}
			_ = resp.Body.Close()
			statuses <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st == http.StatusSeeOther {
			mu.Lock()
			ok++
			mu.Unlock()
		} else if st != http.StatusForbidden {
			t.Errorf("意外状态码 %d", st)
		}
	}
	if ok != 1 {
		t.Fatalf("并发使用同一钥匙应恰好成功一次，实际 %d 次", ok)
	}
}

// 第 1 道：Host 必须严格等于 127.0.0.1:<port>。每类请求都带着完全有效的凭据，所以只有 Host 判定能拦住它们。
func TestGateHost(t *testing.T) {
	for _, c := range classes() {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, nil)
			cookie := h.login()
			_, port, _ := strings.Cut(h.srv.Addr(), ":")
			portN, _ := strconv.Atoi(port)
			bad := []string{
				"localhost:" + port,
				"127.0.0.1",
				"127.0.0.1:" + strconv.Itoa(portN+1),
				"127.0.0.1:" + port + ".",
				"127.0.0.2:" + port,
				"[::1]:" + port,
				"evil.example",
				"evil.example:" + port,
				"127.0.0.1.evil.example:" + port,
				"0.0.0.0:" + port,
			}
			for _, host := range bad {
				r := c.build(h, cookie)
				r.host = host
				assertForbidden(t, h.do(r), c.name+" Host="+host)
			}
			if h.api.Count() != 0 {
				t.Errorf("Host 不合规的请求不应到达 API，实际 %d 次", h.api.Count())
			}
			// 入口请求被前三道拦下时不消耗钥匙：同一把钥匙随后仍可使用。
			if c.entry {
				r := c.build(h, cookie)
				r.host = "evil.example"
				pth := r.path
				assertForbidden(t, h.do(r), "入口 Host 不合规")
				r.host = ""
				if resp := h.do(r); resp.StatusCode != http.StatusSeeOther {
					t.Errorf("Host 被拒不应消耗钥匙（%s），实际 %d", pth, resp.StatusCode)
				}
			}
			if r := c.build(h, cookie); !accepted(c, h.do(r)) {
				t.Errorf("%s: 合规请求应通过", c.name)
			}
		})
	}
}

// 第 2 道：Origin 缺失或严格等于本源；入口请求不允许带 Origin。
func TestGateOrigin(t *testing.T) {
	for _, c := range classes() {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, nil)
			cookie := h.login()
			_, port, _ := strings.Cut(h.srv.Addr(), ":")
			bad := []string{
				"null", "",
				"http://evil.example",
				"http://localhost:" + port,
				"https://127.0.0.1:" + port,
				"http://127.0.0.1",
				"http://127.0.0.1:" + port + "/",
				"http://127.0.0.1:" + port + ".evil.example",
				"HTTP://127.0.0.1:" + port,
			}
			if c.entry {
				bad = append(bad, h.origin()) // 入口请求连正确的 Origin 也不接受
			}
			for _, origin := range bad {
				r := c.build(h, cookie)
				r.header["Origin"] = []string{origin}
				assertForbidden(t, h.do(r), c.name+" Origin="+origin)
			}
			// 多个 Origin 头，即使其中一个正确也拒绝。
			r := c.build(h, cookie)
			r.header["Origin"] = []string{h.origin(), h.origin()}
			assertForbidden(t, h.do(r), c.name+" 重复 Origin")
			if h.api.Count() != 0 {
				t.Errorf("Origin 不合规的请求不应到达 API，实际 %d 次", h.api.Count())
			}
			if c.entry {
				r := c.build(h, cookie)
				r.header["Origin"] = []string{"http://evil.example"}
				assertForbidden(t, h.do(r), "入口 Origin 不合规")
				delete(r.header, "Origin")
				if resp := h.do(r); resp.StatusCode != http.StatusSeeOther {
					t.Errorf("Origin 被拒不应消耗钥匙，实际 %d", resp.StatusCode)
				}
				return
			}
			// 正确的本源 Origin 通过（fetch 的 POST 就会带它）。
			r = c.build(h, cookie)
			r.header["Origin"] = []string{h.origin()}
			if !accepted(c, h.do(r)) {
				t.Errorf("%s: 本源 Origin 应通过", c.name)
			}
		})
	}
}

// 第 3 道：Sec-Fetch-Site 的允许集合因请求类别而异；same-site / cross-site / 未知取值一律拒绝。
func TestGateSecFetchSite(t *testing.T) {
	type tc struct {
		site   string
		absent bool
		want   map[string]bool // 类别名 -> 是否通过
	}
	cases := []tc{
		{absent: true, want: map[string]bool{"入口": true, "顶层导航": true, "API 请求": true, "静态资源": true}},
		{site: "none", want: map[string]bool{"入口": true, "顶层导航": true, "API 请求": false, "静态资源": false}},
		{site: "same-origin", want: map[string]bool{"入口": false, "顶层导航": true, "API 请求": true, "静态资源": true}},
		{site: "same-site", want: map[string]bool{"入口": false, "顶层导航": false, "API 请求": false, "静态资源": false}},
		{site: "cross-site", want: map[string]bool{"入口": false, "顶层导航": false, "API 请求": false, "静态资源": false}},
		{site: "", want: map[string]bool{"入口": false, "顶层导航": false, "API 请求": false, "静态资源": false}},
		{site: "Same-Origin", want: map[string]bool{"入口": false, "顶层导航": false, "API 请求": false, "静态资源": false}},
		{site: "bogus", want: map[string]bool{"入口": false, "顶层导航": false, "API 请求": false, "静态资源": false}},
	}
	for _, c := range classes() {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, nil)
			cookie := h.login()
			for _, k := range cases {
				r := c.build(h, cookie)
				name := c.name + " Sec-Fetch-Site=" + strconv.Quote(k.site)
				if k.absent {
					delete(r.header, "Sec-Fetch-Site")
					name = c.name + " 无 Sec-Fetch-Site"
				} else {
					r.header["Sec-Fetch-Site"] = []string{k.site}
				}
				resp := h.do(r)
				if k.want[c.name] {
					if !accepted(c, resp) {
						t.Errorf("%s: 应通过，实际 %d", name, resp.StatusCode)
					}
					continue
				}
				assertForbidden(t, resp, name)
			}
			// 重复的 Sec-Fetch-Site 头一律拒绝。
			r := c.build(h, cookie)
			r.header["Sec-Fetch-Site"] = []string{"same-origin", "same-origin"}
			assertForbidden(t, h.do(r), c.name+" 重复 Sec-Fetch-Site")
			// 非导航请求（缺 Sec-Fetch-Mode 或不是 navigate）不能借 none 通过。
			if !c.entry && c.name != "顶层导航" {
				r := c.build(h, cookie)
				r.header["Sec-Fetch-Site"] = []string{"none"}
				r.header["Sec-Fetch-Mode"] = []string{"cors"}
				assertForbidden(t, h.do(r), c.name+" 非导航请求使用 none")
			}
			if c.entry {
				r := c.build(h, cookie)
				r.header["Sec-Fetch-Site"] = []string{"cross-site"}
				assertForbidden(t, h.do(r), "入口 cross-site")
				r.header["Sec-Fetch-Site"] = []string{"none"}
				if resp := h.do(r); resp.StatusCode != http.StatusSeeOther {
					t.Errorf("Sec-Fetch-Site 被拒不应消耗钥匙，实际 %d", resp.StatusCode)
				}
			}
			if h.api.Count() != 0 && c.name != "API 请求" {
				t.Errorf("非 API 请求不应到达 API，实际 %d 次", h.api.Count())
			}
		})
	}
	// API 类别：只有允许集合内的请求才到达 API。
	h := newHarness(t, nil)
	cookie := h.login()
	hit := func(site string) {
		r := req{method: http.MethodPost, path: "/api/x", header: authed(cookie, map[string][]string{"Sec-Fetch-Site": {site}})}
		h.do(r)
	}
	hit("cross-site")
	hit("same-site")
	if h.api.Count() != 0 {
		t.Fatalf("cross-site / same-site 请求到达了 API（%d 次）", h.api.Count())
	}
	hit("same-origin")
	if h.api.Count() != 1 {
		t.Fatalf("same-origin 请求应到达 API，实际 %d 次", h.api.Count())
	}
}

// 第 4 道：凭据。非入口请求必须带有效会话 Cookie；其余头完全合规，所以只有凭据判定能拦住它们。
func TestGateCredential(t *testing.T) {
	h := newHarness(t, nil)
	cookie := h.login()
	other := strings.Repeat("A", len(cookie))
	bad := map[string][]string{
		"无 Cookie":     nil,
		"空值":           {CookieName + "="},
		"错误值":          {CookieName + "=" + other},
		"真值前缀":         {CookieName + "=" + cookie[:len(cookie)-1]},
		"真值加后缀":        {CookieName + "=" + cookie + "A"},
		"其他名字":         {"other=" + cookie},
		"名字大小写不同":      {strings.ToUpper(CookieName) + "=" + cookie},
		"真值前带空格后带多余字符": {CookieName + "= " + cookie + "x"},
	}
	for name, ck := range bad {
		hd := map[string][]string{"Sec-Fetch-Site": {"same-origin"}}
		if ck != nil {
			hd["Cookie"] = ck
		}
		for _, p := range []string{"/", "/app.js", "/api/duohelm.kernel.v1.KernelService/GetStatus", "/lib/connect.js"} {
			assertForbidden(t, h.do(req{path: p, header: hd}), name+" "+p)
		}
	}
	if h.api.Count() != 0 {
		t.Fatalf("无凭据请求到达了 API（%d 次）", h.api.Count())
	}
	// 有效 Cookie 之外多带一个错误同名 Cookie：任一匹配即可（浏览器可能带有重复同名 Cookie），错误的不能破坏判定。
	ok := h.do(req{path: "/app.js", header: map[string][]string{
		"Cookie": {CookieName + "=" + other + "; " + CookieName + "=" + cookie}, "Sec-Fetch-Site": {"same-origin"},
	}})
	if ok.StatusCode != http.StatusOK {
		t.Errorf("同时带错误与正确的同名 Cookie 应通过，实际 %d", ok.StatusCode)
	}
	if resp := h.do(req{path: "/app.js", header: authed(cookie, nil)}); resp.StatusCode != http.StatusOK {
		t.Errorf("有效 Cookie 应通过，实际 %d", resp.StatusCode)
	}
}

// 会话 Cookie 与入口钥匙是两种凭据，不能互换。
func TestCredentialsAreNotInterchangeable(t *testing.T) {
	h := newHarness(t, nil)
	cookie := h.login()
	key := strings.TrimPrefix(h.keyPath(), AuthPrefix)
	// 把有效 Cookie 当钥匙去入口。
	assertForbidden(t, h.do(req{path: AuthPrefix + cookie, header: map[string][]string{"Sec-Fetch-Site": {"none"}}}), "Cookie 当钥匙")
	// 把尚未使用的钥匙当 Cookie。
	assertForbidden(t, h.do(req{path: "/app.js", header: authed(key, nil)}), "钥匙当 Cookie")
}

func TestSessionsAreIndependentAndBounded(t *testing.T) {
	h := newHarness(t, nil)
	first := h.login()
	second := h.login()
	if first == second {
		t.Fatal("每次入口应签发不同的会话")
	}
	for _, c := range []string{first, second} {
		if resp := h.do(req{path: "/app.js", header: authed(c, nil)}); resp.StatusCode != http.StatusOK {
			t.Fatalf("新会话不应使旧会话失效，实际 %d", resp.StatusCode)
		}
	}
	for range maxSessions {
		h.login()
	}
	assertForbidden(t, h.do(req{path: "/app.js", header: authed(first, nil)}), "超出上限被淘汰的最旧会话")
}

func TestClosedServerRevokesEverything(t *testing.T) {
	h := newHarness(t, nil)
	cookie := h.login()
	if h.srv.EntryURL() == "" {
		t.Fatal("关闭前 EntryURL 不应为空")
	}
	if err := h.srv.Close(); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.EntryURL(); got != "" {
		t.Errorf("关闭后 EntryURL 应为空，实际 %q", got)
	}
	// 直接调用处理器（监听已关闭）：Cookie 与钥匙都已失效。
	if h.srv.validSession(httpReqWithCookie(cookie)) {
		t.Error("关闭后会话 Cookie 应失效")
	}
	if err := h.srv.Close(); err != nil && !strings.Contains(err.Error(), "closed") {
		t.Errorf("重复 Close 不应报意外错误: %v", err)
	}
}

func httpReqWithCookie(cookie string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	r.AddCookie(&http.Cookie{Name: CookieName, Value: cookie})
	return r
}

func TestRouting(t *testing.T) {
	h := newHarness(t, nil)
	cookie := h.login()
	get := func(method, p string) *http.Response {
		return h.do(req{method: method, path: p, header: authed(cookie, nil)})
	}
	if resp := get(http.MethodGet, "/"); resp.StatusCode != http.StatusOK || !strings.Contains(body(t, resp), "<title>home</title>") {
		t.Errorf("/ 应返回 index.html，实际 %d", resp.StatusCode)
	}
	if resp := get(http.MethodGet, "/lib/connect.js"); resp.StatusCode != http.StatusOK || body(t, resp) != "export {}" {
		t.Errorf("/lib/connect.js 应返回文件内容，实际 %d", resp.StatusCode)
	}
	for _, p := range []string{"/lib/", "/lib", "/nope.js", "/api", "/%2e%2e/secret", "/lib/../../etc/passwd", "/_auth", "/index.html/x"} {
		if resp := get(http.MethodGet, p); resp.StatusCode == http.StatusOK {
			t.Errorf("%s 不应返回 200", p)
		}
	}
	if resp := get(http.MethodPost, "/app.js"); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST 静态资源应 405，实际 %d", resp.StatusCode)
	}
	if resp := get(http.MethodGet, "/app.js"); resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("静态资源应禁缓存并带 nosniff: %v", resp.Header)
	}

	if resp := get(http.MethodPost, "/api/duohelm.kernel.v1.KernelService/GetStatus"); resp.StatusCode != http.StatusOK || body(t, resp) != `{"api":"ok"}` {
		t.Errorf("/api/ 应交给 API 处理器，实际 %d", resp.StatusCode)
	}
	if h.api.Count() != 1 {
		t.Errorf("API 处理器应恰好收到 1 个请求，实际 %d", h.api.Count())
	}
}

func TestDefaultFilesAreEmbeddedWeb(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Files = nil })
	cookie := h.login()
	resp := h.do(req{path: "/", header: authed(cookie, nil)})
	if resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(body(t, resp)), "<html") {
		t.Fatalf("默认应托管 web.Files() 的 index.html，实际 %d", resp.StatusCode)
	}
	if _, err := web.Files().Open("app.js"); err != nil {
		t.Fatal(err)
	}
	if resp := h.do(req{path: "/app.js", header: authed(cookie, nil)}); resp.StatusCode != http.StatusOK {
		t.Errorf("/app.js 应来自 web.Files()，实际 %d", resp.StatusCode)
	}
}

// 拒绝响应绝不带 CORS 头，包括跨源预检；预检也不能到达 API。
func TestDeniedResponsesNeverCarryCORSHeaders(t *testing.T) {
	h := newHarness(t, nil)
	cookie := h.login()
	cross := map[string][]string{
		"Origin":                         {"http://evil.example"},
		"Sec-Fetch-Site":                 {"cross-site"},
		"Access-Control-Request-Method":  {"POST"},
		"Access-Control-Request-Headers": {"authorization"},
		"Cookie":                         {CookieName + "=" + cookie},
	}
	for _, m := range []string{http.MethodOptions, http.MethodPost, http.MethodGet} {
		resp := h.do(req{method: m, path: "/api/duohelm.kernel.v1.KernelService/Halt", header: cross})
		assertForbidden(t, resp, "跨源 "+m)
		if got := body(t, resp); strings.TrimSpace(got) != "forbidden" {
			t.Errorf("403 应为固定文案，实际 %q", got)
		}
	}
	if h.api.Count() != 0 {
		t.Fatalf("跨源请求到达了 API（%d 次）", h.api.Count())
	}
}

// 日志与响应里不得出现入口钥匙、会话 Cookie 或请求里携带的伪造值。
func TestNoSecretsInLogsOrErrors(t *testing.T) {
	h := newHarness(t, nil)
	p := h.keyPath()
	key := strings.TrimPrefix(p, AuthPrefix)
	forgedKey := strings.Repeat("Z", 43)
	forgedCookie := strings.Repeat("Q", 43)

	hd := map[string][]string{"Sec-Fetch-Site": {"none"}}
	assertForbidden(t, h.do(req{path: AuthPrefix + forgedKey, header: hd}), "伪造钥匙")
	assertForbidden(t, h.do(req{path: p, host: "evil.example", header: hd}), "钥匙加坏 Host")
	cookie := ""
	resp := h.do(req{path: p, header: hd})
	for _, c := range resp.Cookies() {
		cookie = c.Value
	}
	if cookie == "" {
		t.Fatal("入口应成功")
	}
	assertForbidden(t, h.do(req{path: p, header: hd}), "重复使用")
	assertForbidden(t, h.do(req{path: "/app.js", header: authed(forgedCookie, nil)}), "伪造 Cookie")
	assertForbidden(t, h.do(req{path: "/app.js", header: authed(cookie, map[string][]string{"Origin": {"http://evil.example"}})}), "坏 Origin")
	assertForbidden(t, h.do(req{path: "/api/x", header: authed(cookie, map[string][]string{"Sec-Fetch-Site": {"cross-site"}})}), "坏 Sec-Fetch-Site")
	if resp := h.do(req{path: "/app.js", header: authed(cookie, nil)}); resp.StatusCode != http.StatusOK {
		t.Fatalf("合法请求应通过，实际 %d", resp.StatusCode)
	}

	logs := h.logs.String()
	if logs == "" {
		t.Fatal("被拒绝的请求应留下日志（否则本用例无法证明“不泄露”）")
	}
	for name, secret := range map[string]string{"入口钥匙": key, "会话 Cookie": cookie, "伪造钥匙": forgedKey, "伪造 Cookie": forgedCookie, "路径": "/_auth/", "Cookie 名": CookieName} {
		if strings.Contains(logs, secret) {
			t.Errorf("日志泄露了%s:\n%s", name, logs)
		}
	}
}

func TestNewRejectsBadOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("API 为空应报错")
	}
	h := &apiHits{}
	if _, err := New(Options{API: h.Handler(), KeyTTL: -time.Second}); err == nil {
		t.Error("负 KeyTTL 应报错")
	}
}
