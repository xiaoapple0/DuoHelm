package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type authEnv struct {
	*env
	a *Auth
}

func newAuthEnv(t *testing.T, opts AuthOptions) *authEnv {
	t.Helper()
	e := newEnv(t)
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	a, err := NewAuth(e.s, e.clk, opts)
	if err != nil {
		t.Fatal(err)
	}
	return &authEnv{env: e, a: a}
}

// whoami 是测试用的受保护端点：按 Cookie 认证，401 / 500 / 200 + 设备 id。
func (ae *authEnv) mux() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(PairPathPrefix, ae.a.PairHandler())
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) {
		d, err := ae.a.Authenticate(r)
		switch {
		case errors.Is(err, ErrUnauthenticated):
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
		case err != nil:
			http.Error(w, "internal", http.StatusInternalServerError)
		default:
			_, _ = io.WriteString(w, d.DeviceID)
		}
	})
	return mux
}

func noRedirect(c *http.Client) *http.Client {
	cc := *c
	cc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cc
}

func do(t *testing.T, c *http.Client, method, url string, cookies ...*http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func findCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (ae *authEnv) ticket(t *testing.T, role Role) PairTicket {
	t.Helper()
	tk, err := ae.a.CreatePairing("my-phone", role, 0)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// 回环明文 HTTP：完整配对流程；GET 不消费；POST 兑换一次；Cookie 属性；吊销即 401。
func TestPairFlowLoopbackPlainHTTP(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	tk := ae.ticket(t, RoleOps)
	pairURL := srv.URL + PairPathPrefix + tk.Token

	// 回环也不免配对。
	if resp, _ := do(t, c, "GET", srv.URL+"/whoami"); resp.StatusCode != 401 {
		t.Fatalf("未配对 /whoami = %d，期望 401", resp.StatusCode)
	}

	// GET 与 HEAD 任意次都不消费令牌，且页面里没有令牌明文。
	for i := 0; i < 5; i++ {
		resp, body := do(t, c, "GET", pairURL)
		if resp.StatusCode != 200 || !strings.Contains(body, "my-phone") || !strings.Contains(body, "ops") {
			t.Fatalf("第 %d 次 GET = %d %q", i, resp.StatusCode, body)
		}
		if strings.Contains(body, tk.Token) {
			t.Fatal("确认页正文不得包含令牌")
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("缺少 no-store / no-referrer: %v", resp.Header)
		}
		if resp.Header.Get("Set-Cookie") != "" {
			t.Fatal("GET 不得签发 Cookie")
		}
		if resp, _ := do(t, c, "HEAD", pairURL); resp.StatusCode != 200 {
			t.Fatalf("HEAD = %d", resp.StatusCode)
		}
	}
	if n := ae.count(t, "remote_devices"); n != 0 {
		t.Fatalf("GET 之后不应有设备: %d", n)
	}

	resp, _ := do(t, c, "POST", pairURL)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("POST = %d Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	ck := findCookie(resp, CookieNamePlain)
	if ck == nil {
		t.Fatalf("没有 %s Cookie: %v", CookieNamePlain, resp.Header["Set-Cookie"])
	}
	if !ck.HttpOnly || ck.Secure || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/" || ck.Domain != "" || ck.MaxAge <= 0 {
		t.Fatalf("回环明文 Cookie 属性不对: %+v", ck)
	}
	if strings.Contains(strings.Join(resp.Header["Set-Cookie"], ";"), CookieNameSecure) {
		t.Fatal("明文连接不得用 __Host- 名")
	}

	// 令牌单次兑换：再 POST / GET 都是 404。
	for _, m := range []string{"POST", "GET"} {
		if resp, _ := do(t, c, m, pairURL); resp.StatusCode != 404 {
			t.Fatalf("已兑换后 %s = %d，期望 404", m, resp.StatusCode)
		}
	}

	resp2, body := do(t, c, "GET", srv.URL+"/whoami", ck)
	if resp2.StatusCode != 200 || len(body) != DeviceIDLen {
		t.Fatalf("带 Cookie 的 /whoami = %d %q", resp2.StatusCode, body)
	}
	devs, _ := ae.s.ListDevices(ctx(), false)
	if len(devs) != 1 || devs[0].Role != RoleOps || devs[0].Name != "my-phone" || devs[0].DeviceID != body {
		t.Fatalf("设备 = %+v", devs)
	}

	// 库里只有哈希：Cookie 明文不出现在任何表或审计里。
	for _, r := range ae.records(t) {
		if strings.Contains(string(r.Payload), ck.Value) || strings.Contains(string(r.Payload), tk.Token) {
			t.Fatalf("审计含令牌明文: %s", r.Payload)
		}
	}
	if d, err := ae.s.DeviceByTokenHash(ctx(), SessionTokenHash([]byte(ck.Value))); err == nil {
		t.Fatalf("用 Cookie 文本哈希不应命中设备: %+v", d)
	}

	// 吊销即 401：下一次请求立刻失败。
	if _, err := ae.s.Revoke(ctx(), cli, devs[0].DeviceID); err != nil {
		t.Fatal(err)
	}
	if resp, _ := do(t, c, "GET", srv.URL+"/whoami", ck); resp.StatusCode != 401 {
		t.Fatalf("吊销后 /whoami = %d，期望 401", resp.StatusCode)
	}
}

// HTTPS：__Host- 前缀 + Secure；两种 Cookie 名不能互换。
func TestPairFlowTLSUsesHostPrefixCookie(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewTLSServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	tk := ae.ticket(t, RoleAdmin)

	resp, _ := do(t, c, "POST", srv.URL+PairPathPrefix+tk.Token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST = %d", resp.StatusCode)
	}
	ck := findCookie(resp, CookieNameSecure)
	if ck == nil || findCookie(resp, CookieNamePlain) != nil {
		t.Fatalf("HTTPS 应只签发 %s: %v", CookieNameSecure, resp.Header["Set-Cookie"])
	}
	if !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/" || ck.Domain != "" {
		t.Fatalf("HTTPS Cookie 属性不对: %+v", ck)
	}
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", ck); r.StatusCode != 200 {
		t.Fatalf("HTTPS 带 Cookie = %d", r.StatusCode)
	}
	// 同一个值换成明文 Cookie 名，在 HTTPS 下不被接受。
	wrong := &http.Cookie{Name: CookieNamePlain, Value: ck.Value}
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", wrong); r.StatusCode != 401 {
		t.Fatalf("HTTPS 下接受了明文 Cookie 名: %d", r.StatusCode)
	}
}

func TestPlainCookieNameRejectedOverHostPrefixOnPlain(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	tk := ae.ticket(t, RoleReadonly)
	resp, _ := do(t, c, "POST", srv.URL+PairPathPrefix+tk.Token)
	ck := findCookie(resp, CookieNamePlain)
	if ck == nil {
		t.Fatal("没有 Cookie")
	}
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", &http.Cookie{Name: CookieNameSecure, Value: ck.Value}); r.StatusCode != 401 {
		t.Fatalf("明文连接接受了 __Host- 名: %d", r.StatusCode)
	}
}

func TestAuthenticateRejectsMalformedAndAmbiguousCookies(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	tk := ae.ticket(t, RoleReadonly)
	resp, _ := do(t, c, "POST", srv.URL+PairPathPrefix+tk.Token)
	good := findCookie(resp, CookieNamePlain)

	flip := func(s string) string { // 改最后一位，保持长度与字符集
		if s[len(s)-1] == 'A' {
			return s[:len(s)-1] + "B"
		}
		return s[:len(s)-1] + "A"
	}
	bad := []string{"", good.Value[:len(good.Value)-1], good.Value + "A", flip(good.Value), strings.Repeat("A", PairTokenLen), strings.Repeat("-", PairTokenLen)}
	for _, v := range bad {
		if r, _ := do(t, c, "GET", srv.URL+"/whoami", &http.Cookie{Name: CookieNamePlain, Value: v}); r.StatusCode != 401 {
			t.Errorf("坏 Cookie %q = %d，期望 401", v, r.StatusCode)
		}
	}
	// 同名 Cookie 出现两次（可能被投毒覆盖）：即使其中一个有效也拒绝。
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", good, &http.Cookie{Name: CookieNamePlain, Value: "x"}); r.StatusCode != 401 {
		t.Errorf("重复同名 Cookie = %d，期望 401", r.StatusCode)
	}
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", good); r.StatusCode != 200 {
		t.Fatalf("有效 Cookie 被误拒: %d", r.StatusCode)
	}
}

// 会话有效期由注入时钟判定：到期即 401。
func TestSessionExpiresByInjectedClock(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{SessionTTL: time.Hour})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	tk := ae.ticket(t, RoleReadonly)
	resp, _ := do(t, c, "POST", srv.URL+PairPathPrefix+tk.Token)
	ck := findCookie(resp, CookieNamePlain)
	if ck.MaxAge != 3600 {
		t.Fatalf("MaxAge = %d，期望 3600", ck.MaxAge)
	}
	ae.clk.Advance(time.Hour - time.Nanosecond)
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", ck); r.StatusCode != 200 {
		t.Fatalf("到期前 = %d", r.StatusCode)
	}
	ae.clk.Advance(time.Nanosecond)
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", ck); r.StatusCode != 401 {
		t.Fatalf("到期后 = %d，期望 401", r.StatusCode)
	}
}

// 防暴力：同一来源连续失败达到阈值后 429 + Retry-After，有效令牌在锁定期间也不会被消费；时间推进后恢复；写 remote.auth_lockout 审计。
func TestPairBruteForceLockoutAndRecovery(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	valid := ae.ticket(t, RoleReadonly)
	guess := func() string { return srv.URL + PairPathPrefix + strings.Repeat("A", PairTokenLen) }

	for i := 0; i < DefaultIPThreshold; i++ {
		if r, _ := do(t, c, "POST", guess()); r.StatusCode != 404 {
			t.Fatalf("第 %d 次猜测 = %d，期望 404", i+1, r.StatusCode)
		}
	}
	for _, m := range []string{"POST", "GET"} {
		r, _ := do(t, c, m, srv.URL+PairPathPrefix+valid.Token)
		if r.StatusCode != 429 || r.Header.Get("Retry-After") != "900" {
			t.Fatalf("锁定后 %s 有效令牌 = %d Retry-After=%q", m, r.StatusCode, r.Header.Get("Retry-After"))
		}
	}
	if n := ae.count(t, "remote_devices"); n != 0 {
		t.Fatal("锁定期间有效令牌不应被兑换")
	}

	var found bool
	for _, rec := range ae.records(t) {
		if rec.Action != ActionAuthLockout {
			continue
		}
		found = true
		p := payloadOf(t, rec)
		if rec.Actor != "system" || p["scope"] != "ip" || p["source"] != "127.0.0.1" || p["client"] != "web" || p["failures"] != float64(DefaultIPThreshold) {
			t.Fatalf("lockout 审计 = %s actor=%s", rec.Payload, rec.Actor)
		}
		if strings.Contains(string(rec.Payload), "AAAA") {
			t.Fatalf("审计含猜测的令牌: %s", rec.Payload)
		}
	}
	if !found {
		t.Fatal("没有 remote.auth_lockout 审计")
	}
	ae.verify(t)

	ae.clk.Advance(DefaultLockout)
	// 令牌 5 分钟有效，此时已过期。
	if r, _ := do(t, c, "GET", srv.URL+PairPathPrefix+valid.Token); r.StatusCode != 404 {
		t.Fatalf("锁定恢复后，已过期令牌应 404: %d", r.StatusCode)
	}
	fresh := ae.ticket(t, RoleReadonly)
	if r, _ := do(t, c, "POST", srv.URL+PairPathPrefix+fresh.Token); r.StatusCode != http.StatusSeeOther {
		t.Fatalf("锁定恢复后新令牌应可兑换: %d", r.StatusCode)
	}
}

// GET 探测同样计失败（令牌猜测不能靠 GET 绕过限速）；路径格式不对的请求不计失败。
func TestPairProbeAccounting(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	for _, p := range []string{"", "x", "a/b", strings.Repeat("A", PairTokenLen+1), strings.Repeat("A", PairTokenLen-1), "%0a" + strings.Repeat("A", PairTokenLen-3)} {
		for i := 0; i < 10; i++ {
			if r, _ := do(t, c, "GET", srv.URL+PairPathPrefix+p); r.StatusCode != 404 {
				t.Fatalf("坏路径 %q = %d", p, r.StatusCode)
			}
		}
	}
	tk := ae.ticket(t, RoleReadonly)
	if r, _ := do(t, c, "GET", srv.URL+PairPathPrefix+tk.Token); r.StatusCode != 200 {
		t.Fatalf("格式错误的请求不应计入失败: %d", r.StatusCode)
	}
	for i := 0; i < DefaultIPThreshold; i++ {
		do(t, c, "GET", srv.URL+PairPathPrefix+strings.Repeat("B", PairTokenLen))
	}
	if r, _ := do(t, c, "GET", srv.URL+PairPathPrefix+tk.Token); r.StatusCode != 429 {
		t.Fatalf("GET 探测达到阈值后应锁定: %d", r.StatusCode)
	}
}

func TestPairHandlerMethods(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	tk := ae.ticket(t, RoleReadonly)
	for _, m := range []string{"PUT", "DELETE", "PATCH", "OPTIONS"} {
		r, _ := do(t, c, m, srv.URL+PairPathPrefix+tk.Token)
		if r.StatusCode != 405 || r.Header.Get("Allow") == "" {
			t.Errorf("%s = %d Allow=%q", m, r.StatusCode, r.Header.Get("Allow"))
		}
	}
	if _, err := ae.a.PreviewPairing(tk.Token); err != nil {
		t.Fatalf("非法方法不应消费令牌: %v", err)
	}
}

// 非回环明文：既不渲染配对页、不签发 Cookie，也不认 Cookie。
func TestNonLoopbackPlaintextRefused(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	tk := ae.ticket(t, RoleReadonly)
	withLocal := func(req *http.Request, local string) *http.Request {
		if local == "" {
			return req
		}
		a, _ := net.ResolveTCPAddr("tcp", local)
		return req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, net.Addr(a)))
	}
	for _, local := range []string{"", "192.168.1.5:8443", "0.0.0.0:8443", "[2001:db8::1]:8443"} {
		for _, m := range []string{"GET", "POST"} {
			req := withLocal(httptest.NewRequest(m, PairPathPrefix+tk.Token, nil), local)
			rec := httptest.NewRecorder()
			ae.a.PairHandler().ServeHTTP(rec, req)
			if rec.Code != 403 || rec.Header().Get("Set-Cookie") != "" {
				t.Errorf("local=%q %s = %d Set-Cookie=%q", local, m, rec.Code, rec.Header().Get("Set-Cookie"))
			}
		}
		if _, err := ae.a.Authenticate(withLocal(httptest.NewRequest("GET", "/whoami", nil), local)); !errors.Is(err, ErrInsecureTransport) {
			t.Errorf("local=%q Authenticate err = %v", local, err)
		}
	}
	if _, err := ae.a.PreviewPairing(tk.Token); err != nil {
		t.Fatalf("被拒绝的明文请求不应消费令牌: %v", err)
	}
	// 回环本地地址的明文放行（含 IPv4-mapped）。
	for _, local := range []string{"127.0.0.1:8443", "[::1]:8443"} {
		rec := httptest.NewRecorder()
		ae.a.PairHandler().ServeHTTP(rec, withLocal(httptest.NewRequest("GET", PairPathPrefix+tk.Token, nil), local))
		if rec.Code != 200 {
			t.Errorf("local=%q GET = %d", local, rec.Code)
		}
	}
}

// 内部错误（库里的行损坏）绝不当作“未认证”或“已认证”：Authenticate 返回非 ErrUnauthenticated 的错误，HTTP 500。
func TestAuthenticateCorruptRowIsInternalError(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	srv := httptest.NewServer(ae.mux())
	defer srv.Close()
	c := noRedirect(srv.Client())
	tk := ae.ticket(t, RoleReadonly)
	resp, _ := do(t, c, "POST", srv.URL+PairPathPrefix+tk.Token)
	ck := findCookie(resp, CookieNamePlain)
	if err := ae.exec(t, `UPDATE remote_devices SET name = ''`); err != nil {
		t.Skipf("表约束拒绝构造损坏行: %v", err)
	}
	if r, _ := do(t, c, "GET", srv.URL+"/whoami", ck); r.StatusCode != 500 {
		t.Fatalf("损坏行 = %d，期望 500", r.StatusCode)
	}
}

// Redeem 的审计只记 IP（无端口），actor=user，client=web；同一令牌的并发兑换至多成功一次。
func TestRedeemAuditAndConcurrency(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	tk := ae.ticket(t, RoleAdmin)
	results := make(chan error, 16)
	for i := 0; i < 16; i++ {
		go func() {
			_, err := ae.a.Redeem(ctx(), tk.Token, "203.0.113.7:5555")
			results <- err
		}()
	}
	ok := 0
	for i := 0; i < 16; i++ {
		if err := <-results; err == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("并发兑换成功 %d 次，期望 1 次", ok)
	}
	var seen bool
	for _, rec := range ae.records(t) {
		if rec.Action == ActionPair {
			seen = true
			var p map[string]any
			_ = json.Unmarshal(rec.Payload, &p)
			if rec.Actor != "user" || p["client"] != "web" || p["remote_addr"] != "203.0.113.7" || p["role"] != "admin" {
				t.Fatalf("pair 审计 = %s actor=%s", rec.Payload, rec.Actor)
			}
		}
	}
	if !seen {
		t.Fatal("没有 remote.pair 审计")
	}
}
