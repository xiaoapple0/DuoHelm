package shellcore

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newLoopback(t *testing.T) *Loopback {
	t.Helper()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("inner")) })
	l, err := NewLoopback(inner, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.ln.Close() })
	return l
}

// session 走一遍“一次性 URL → Cookie”，返回会话 Cookie 的请求头值。
func session(t *testing.T, l *Loopback) string {
	t.Helper()
	u, err := l.NewEntryURL()
	if err != nil {
		t.Fatal(err)
	}
	rec := do(l, u, func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "none")
		r.Header.Set("Sec-Fetch-Mode", "navigate")
	})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
		t.Fatalf("入口应 302 到 /: %d %v", rec.Code, rec.Header())
	}
	cs := rec.Result().Cookies()
	if len(cs) != 1 || !cs[0].HttpOnly || cs[0].SameSite != http.SameSiteStrictMode || cs[0].Path != "/" {
		t.Fatalf("Cookie 必须是 HttpOnly + SameSite=Strict: %+v", cs)
	}
	return cs[0].Name + "=" + cs[0].Value
}

func do(l *Loopback, rawURL string, opts ...func(*http.Request)) *httptest.ResponseRecorder {
	path := strings.TrimPrefix(rawURL, l.origin)
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = l.host
	for _, o := range opts {
		o(r)
	}
	rec := httptest.NewRecorder()
	l.ServeHTTP(rec, r)
	return rec
}

func TestLoopbackEntryKeyIsOneTimeAndExpires(t *testing.T) {
	l := newLoopback(t)
	u, _ := l.NewEntryURL()
	if rec := do(l, u); rec.Code != http.StatusFound {
		t.Fatalf("第一次使用应成功: %d", rec.Code)
	}
	if rec := do(l, u); rec.Code != http.StatusForbidden {
		t.Fatalf("钥匙只能用一次，第二次应 403: %d", rec.Code)
	}
	u2, _ := l.NewEntryURL()
	for k := range l.keys {
		l.keys[k] = time.Now().Add(-time.Second) // 过期
	}
	if rec := do(l, u2); rec.Code != http.StatusForbidden {
		t.Fatalf("过期的钥匙应 403: %d", rec.Code)
	}
	if rec := do(l, l.origin+EntryPath+"?k=deadbeef"); rec.Code != http.StatusForbidden {
		t.Fatalf("伪造的钥匙应 403: %d", rec.Code)
	}
	if rec := do(l, l.origin+EntryPath); rec.Code != http.StatusForbidden {
		t.Fatalf("没有钥匙应 403: %d", rec.Code)
	}
}

func TestLoopbackEntryRejectsHostileRequests(t *testing.T) {
	l := newLoopback(t)
	cases := map[string]func(*http.Request){
		"跨站来源带钥匙":       func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"同站（same-site）": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
		"none 但不是导航":    func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "none"); r.Header.Set("Sec-Fetch-Mode", "cors") },
		"错误 Host":       func(r *http.Request) { r.Host = "evil.example:80" },
		"外域 Origin":     func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") },
		"POST":          func(r *http.Request) { r.Method = http.MethodPost },
	}
	for name, mod := range cases {
		u, _ := l.NewEntryURL()
		if rec := do(l, u, mod); rec.Code != http.StatusForbidden {
			t.Errorf("%s: 应 403，得到 %d", name, rec.Code)
		}
	}
}

func TestLoopbackGuardsEveryRequest(t *testing.T) {
	l := newLoopback(t)
	cookie := session(t, l)
	withCookie := func(extra func(*http.Request)) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("Cookie", cookie)
			if extra != nil {
				extra(r)
			}
		}
	}
	allowed := map[string]func(*http.Request){
		"同源 fetch":            withCookie(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin"); r.Header.Set("Origin", l.origin) }),
		"不带 Sec-Fetch-*（旧引擎）": withCookie(nil),
		"应用自己发起的导航（none）": withCookie(func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "none")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
		}),
	}
	for name, mod := range allowed {
		if rec := do(l, l.origin+"/api/x", mod); rec.Code != 200 || rec.Body.String() != "inner" {
			t.Errorf("%s: 应放行: %d", name, rec.Code)
		}
	}
	denied := map[string]func(*http.Request){
		"没有 Cookie":         func(r *http.Request) {},
		"错误的 Cookie":        func(r *http.Request) { r.Header.Set("Cookie", cookieName+"=00") },
		"DNS 重绑定（Host 不符）":  withCookie(func(r *http.Request) { r.Host = "attacker.example:" + strings.Split(l.host, ":")[1] }),
		"外域 Origin":         withCookie(func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }),
		"Origin: null":      withCookie(func(r *http.Request) { r.Header.Set("Origin", "null") }),
		"Origin 为空":         withCookie(func(r *http.Request) { r.Header["Origin"] = []string{""} }),
		"多个 Origin":         withCookie(func(r *http.Request) { r.Header["Origin"] = []string{l.origin, l.origin} }),
		"cross-site":        withCookie(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }),
		"same-site":         withCookie(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }),
		"none 但不是导航（脚本发起）":  withCookie(func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "none"); r.Header.Set("Sec-Fetch-Mode", "cors") }),
		"多个 Sec-Fetch-Site": withCookie(func(r *http.Request) { r.Header["Sec-Fetch-Site"] = []string{"same-origin", "same-origin"} }),
		"空的 Sec-Fetch-Site": withCookie(func(r *http.Request) { r.Header["Sec-Fetch-Site"] = []string{""} }),
	}
	for name, mod := range denied {
		if rec := do(l, l.origin+"/api/x", mod); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "inner") {
			t.Errorf("%s: 应 403，得到 %d", name, rec.Code)
		}
	}
}
