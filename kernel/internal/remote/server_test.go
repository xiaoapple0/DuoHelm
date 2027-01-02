package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/web"
)

const (
	kernelSvcPath = "/duohelm.kernel.v1.KernelService/"
	apiPrefix     = "/api"
	goodPass      = "correct horse battery staple"
)

// syncBuf 是并发安全的日志缓冲。
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type testInjKey struct{}

// apiCall 是 fakeAPI 看到的一次请求。
type apiCall struct {
	path      string
	info      AuditInfo // 经 InjectAudit 注入的审计上下文
	hasInfo   bool
	reauthHdr string
	flusher   bool
}

// fakeAPI 代替 daemon 注入的 KernelService handler：记录每次调用，被拒绝的请求绝不应该走到这里。
type fakeAPI struct {
	mu    sync.Mutex
	calls []apiCall
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	info, ok := r.Context().Value(testInjKey{}).(AuditInfo)
	_, fl := w.(http.Flusher)
	f.mu.Lock()
	f.calls = append(f.calls, apiCall{path: r.URL.Path, info: info, hasInfo: ok, reauthHdr: r.Header.Get(ReauthHeader), flusher: fl})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeAPI) last() apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return apiCall{}
	}
	return f.calls[len(f.calls)-1]
}

// fakeSecrets 是内存里的 SecretsUnlocker：口令必须等于 goodPass；与真实 LockedStore 一样接管并清零口令。
type fakeSecrets struct {
	mu      sync.Mutex
	locked  bool
	tries   int
	gotPass [][]byte // 收到的口令副本（Unlock 清零前复制）
}

func (f *fakeSecrets) Status() (secrets.Backend, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return secrets.BackendFile, f.locked
}

func (f *fakeSecrets) Unlock(_ context.Context, pass []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tries++
	f.gotPass = append(f.gotPass, append([]byte(nil), pass...))
	ok := string(pass) == goodPass
	for i := range pass {
		pass[i] = 0
	}
	switch {
	case !f.locked:
		return secrets.ErrAlreadyUnlocked
	case !ok:
		return secrets.ErrBadPassphrase
	}
	f.locked = false
	return nil
}

// srvEnv 是远程服务的测试环境：真实 Store / Auth / Security / Reauth / Passkeys（假时钟）+ fakeAPI + fakeSecrets。
type srvEnv struct {
	*authEnv
	sec   *Security
	re    *Reauth
	pk    *Passkeys
	api   *fakeAPI
	fsec  *fakeSecrets
	srv   *Server
	logs  *syncBuf
	hosts []string
}

func newSrvEnv(t *testing.T, mod func(*ServerOptions)) *srvEnv {
	t.Helper()
	logs := &syncBuf{}
	lg := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	se := &srvEnv{authEnv: newAuthEnv(t, AuthOptions{Logger: lg}), api: &fakeAPI{}, fsec: &fakeSecrets{locked: true}, logs: logs, hosts: []string{testHost}}
	sec, err := NewSecurity(SecurityOptions{
		Auth: se.a, AllowedHosts: func() []string { return se.hosts }, Logger: lg,
		InjectAudit: func(ctx context.Context, info AuditInfo) context.Context {
			return context.WithValue(ctx, testInjKey{}, info)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	se.sec = sec
	se.re = NewReauth(se.clk, se.a.Limiter())
	pk, err := NewPasskeys(se.s, se.re, se.clk, PasskeyOptions{Logger: lg})
	if err != nil {
		t.Fatal(err)
	}
	se.pk = pk
	opts := ServerOptions{
		Store: se.s, Auth: se.a, Security: sec, Reauth: se.re, Passkeys: pk,
		API: se.api, APIPath: kernelSvcPath, Secrets: se.fsec, Logger: lg,
	}
	if mod != nil {
		mod(&opts)
	}
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	se.srv = srv
	return se
}

// cookies 配对三个角色各一台设备，返回 角色→（设备，该传输下的 Cookie）。
type paired struct {
	dev    Device
	cookie *http.Cookie
}

func (se *srvEnv) pairAll(t *testing.T, secure bool) map[Role]paired {
	t.Helper()
	name := CookieNamePlain
	if secure {
		name = CookieNameSecure
	}
	out := map[Role]paired{}
	for _, role := range []Role{RoleReadonly, RoleOps, RoleAdmin} {
		sess, err := se.a.Redeem(ctx(), se.ticket(t, role).Token, "192.0.2.9:4000")
		if err != nil {
			t.Fatal(err)
		}
		out[role] = paired{dev: sess.Device, cookie: &http.Cookie{Name: name, Value: sess.CookieValue}}
	}
	return out
}

// req 描述一次测试请求；Origin 为空时按服务根地址补同源 Origin（noOrigin 为真时不带）。
type req struct {
	method   string
	path     string
	body     string
	ctype    string
	host     string // 覆盖 Host 头（同时用于推出同源 Origin）
	origin   string // 覆盖 Origin
	noOrigin bool
	cookie   *http.Cookie
	hdr      map[string]string
}

type resp struct {
	status int
	proto  int // HTTP 主版本号（ProtoMajor）
	hdr    http.Header
	body   string
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("响应不是 JSON %q: %v", r.body, err)
	}
	return m
}

// do 向 base（httptest 服务根）发送请求。
func do2(t *testing.T, c *http.Client, base string, q req) resp {
	t.Helper()
	if q.method == "" {
		q.method = http.MethodPost
	}
	var body io.Reader
	if q.body != "" {
		body = strings.NewReader(q.body)
	}
	hr, err := http.NewRequest(q.method, base+q.path, body)
	if err != nil {
		t.Fatal(err)
	}
	if q.host != "" {
		hr.Host = q.host
	}
	switch {
	case q.origin != "":
		hr.Header.Set("Origin", q.origin)
	case !q.noOrigin:
		scheme := "http"
		if strings.HasPrefix(base, "https://") {
			scheme = "https"
		}
		h := hr.Host
		if h == "" {
			h = strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
		}
		hr.Header.Set("Origin", scheme+"://"+h)
	}
	if q.ctype != "" {
		hr.Header.Set("Content-Type", q.ctype)
	}
	if q.cookie != nil {
		hr.AddCookie(q.cookie)
	}
	for k, v := range q.hdr {
		hr.Header.Set(k, v)
	}
	res, err := noRedirect(c).Do(hr)
	if err != nil {
		t.Fatalf("%s %s: %v", q.method, q.path, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, proto: res.ProtoMajor, hdr: res.Header, body: string(b)}
}

func apiReq(method string, cookie *http.Cookie, token string) req {
	q := req{path: apiPrefix + method, body: "{}", ctype: "application/json", cookie: cookie}
	if token != "" {
		q.hdr = map[string]string{ReauthHeader: token}
	}
	return q
}

func (se *srvEnv) plain(t *testing.T) (*httptest.Server, map[Role]paired) {
	t.Helper()
	ts := httptest.NewServer(se.srv.Handler())
	t.Cleanup(ts.Close)
	return ts, se.pairAll(t, false)
}

func (se *srvEnv) tlsServer(t *testing.T) (*httptest.Server, map[Role]paired) {
	t.Helper()
	ts := httptest.NewTLSServer(se.srv.Handler())
	t.Cleanup(ts.Close)
	return ts, se.pairAll(t, true)
}

// confirmToken 经远程接口用本机确认码换一个绑定 (设备, action) 的授权令牌。
func (se *srvEnv) confirmToken(t *testing.T, ts *httptest.Server, p paired, action string) string {
	t.Helper()
	code, err := se.re.CreateConfirmCode(0)
	if err != nil {
		t.Fatal(err)
	}
	r := do2(t, ts.Client(), ts.URL, req{
		path: apiPrefix + MethodRedeemConfirmCode, ctype: "application/json", cookie: p.cookie,
		body: fmt.Sprintf(`{"action":%q,"code":%q}`, action, code.Code),
	})
	if r.status != 200 {
		t.Fatalf("兑换确认码 = %d %s", r.status, r.body)
	}
	tok, _ := r.json(t)["token"].(string)
	if tok == "" {
		t.Fatalf("没有令牌：%s", r.body)
	}
	return tok
}

// 每个角色对每类接口：放行 / 拒绝；被拒绝的请求绝不到达下游 handler；高危方法缺令牌被拒且带二次验证提示。
func TestRoleMatrixOverHTTP(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	type row struct {
		method          string
		ro, ops, admin  int
		reauthHintAdmin bool
	}
	rows := []row{
		{kernelv1connect.KernelServiceGetStatusProcedure, 200, 200, 200, false},
		{kernelv1connect.KernelServiceListAuditProcedure, 200, 200, 200, false},
		{kernelv1connect.KernelServiceWatchEventsProcedure, 200, 200, 200, false},
		{kernelv1connect.KernelServiceHaltProcedure, 200, 200, 200, false}, // 急停对所有角色开放
		{kernelv1connect.KernelServiceListWatchlistProcedure, 200, 200, 200, false},
		{kernelv1connect.KernelServiceUpdateWatchlistProcedure, 403, 200, 200, false}, // 修改自选：ops 起，不要求二次验证
		{kernelv1connect.KernelServiceStartPluginProcedure, 403, 200, 200, false},
		{kernelv1connect.KernelServiceStopPluginProcedure, 403, 200, 200, false},
		{kernelv1connect.KernelServicePausePluginProcedure, 403, 200, 200, false},
		{kernelv1connect.KernelServiceResumeProcedure, 403, 403, 403, true}, // admin 缺二次验证令牌
		{kernelv1connect.KernelServicePairGatewayProcedure, 403, 403, 403, true},
		{kernelv1connect.KernelServiceUnpairGatewayProcedure, 403, 403, 403, true},
		{MethodUnlockSecrets, 403, 403, 403, true},
		{kernelv1connect.KernelServiceShutdownProcedure, 403, 403, 403, false}, // 本机专用（localOnly）：对所有角色拒绝，admin 也没有二次验证提示
		{kernelSvcPath + "NoSuchMethod2", 403, 403, 403, false},                // 未登记的方法对所有角色拒绝
		{kernelSvcPath + "NoSuchMethod", 403, 403, 403, false},
	}
	for _, rw := range rows {
		for _, c := range []struct {
			role Role
			want int
		}{{RoleReadonly, rw.ro}, {RoleOps, rw.ops}, {RoleAdmin, rw.admin}} {
			before := se.api.count()
			q := apiReq(rw.method, ps[c.role].cookie, "")
			if rw.method == MethodUnlockSecrets {
				q.ctype, q.body = "application/octet-stream", goodPass
			}
			r := do2(t, ts.Client(), ts.URL, q)
			if r.status != c.want {
				t.Errorf("%s × %s = %d，期望 %d（%s）", c.role, rw.method, r.status, c.want, r.body)
			}
			reached := se.api.count() - before
			if c.want == 200 && strings.HasPrefix(rw.method, kernelSvcPath) && reached != 1 {
				t.Errorf("%s × %s 放行后应到达下游 1 次，实际 %d", c.role, rw.method, reached)
			}
			if c.want != 200 && reached != 0 {
				t.Errorf("%s × %s 被拒绝却到达了下游 %d 次", c.role, rw.method, reached)
			}
			if c.want == 403 {
				hint := r.hdr.Get(ReauthRequiredHeader) == "required"
				if wantHint := c.role == RoleAdmin && rw.reauthHintAdmin; hint != wantHint {
					t.Errorf("%s × %s 二次验证提示头 = %v，期望 %v", c.role, rw.method, hint, wantHint)
				}
			}
		}
	}
	// 没有 Cookie：一律 401（含急停），不到达下游。
	before := se.api.count()
	for _, rw := range rows {
		if r := do2(t, ts.Client(), ts.URL, apiReq(rw.method, nil, "")); r.status != 401 {
			t.Errorf("未配对 × %s = %d，期望 401", rw.method, r.status)
		}
	}
	if se.api.count() != before {
		t.Error("未配对的请求到达了下游")
	}
	if se.fsec.tries != 0 {
		t.Errorf("没有二次验证令牌却调用了 Unlock %d 次", se.fsec.tries)
	}
	// 拒绝响应是 Connect 规范的 JSON 错误。
	r := do2(t, ts.Client(), ts.URL, apiReq(kernelv1connect.KernelServiceStartPluginProcedure, ps[RoleReadonly].cookie, ""))
	if got := r.json(t)["code"]; got != "permission_denied" {
		t.Errorf("拒绝响应 code = %v", got)
	}
	// 放行后流式能力保留：下游拿到的 ResponseWriter 仍是 Flusher。
	if c := se.api.last(); c.path == "" {
		t.Fatal("没有记录到任何下游调用")
	}
	do2(t, ts.Client(), ts.URL, apiReq(kernelv1connect.KernelServiceWatchEventsProcedure, ps[RoleReadonly].cookie, ""))
	if c := se.api.last(); !c.flusher || c.path != kernelv1connect.KernelServiceWatchEventsProcedure {
		t.Errorf("下游看到 %+v：应保留 Flusher 且路径已去掉 /api 前缀", c)
	}
}

// 高危方法：令牌单次、绑定设备与动作；通过后审计上下文带 reauth_method；令牌不进入下游。
func TestResumeNeedsSingleUseBoundToken(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin, ops := ps[RoleAdmin], ps[RoleOps]
	resume := kernelv1connect.KernelServiceResumeProcedure

	// ops 不能为 Resume 换令牌，也不消耗确认码。
	code, _ := se.re.CreateConfirmCode(0)
	r := do2(t, ts.Client(), ts.URL, req{path: apiPrefix + MethodRedeemConfirmCode, ctype: "application/json", cookie: ops.cookie,
		body: fmt.Sprintf(`{"action":%q,"code":%q}`, resume, code.Code)})
	if r.status != 403 || r.json(t)["reason"] != "role_not_allowed" {
		t.Fatalf("ops 兑换高危令牌 = %d %s", r.status, r.body)
	}
	// 同一个确认码 admin 仍可兑换。
	r = do2(t, ts.Client(), ts.URL, req{path: apiPrefix + MethodRedeemConfirmCode, ctype: "application/json", cookie: admin.cookie,
		body: fmt.Sprintf(`{"action":%q,"code":%q}`, resume, code.Code)})
	if r.status != 200 {
		t.Fatalf("admin 兑换 = %d %s", r.status, r.body)
	}
	tok := r.json(t)["token"].(string)

	// 令牌挪用到别的动作：被拒，且令牌同时作废。
	if r := do2(t, ts.Client(), ts.URL, apiReq(kernelv1connect.KernelServicePairGatewayProcedure, admin.cookie, tok)); r.status != 403 {
		t.Fatalf("挪用令牌到 PairGateway = %d", r.status)
	}
	if r := do2(t, ts.Client(), ts.URL, apiReq(resume, admin.cookie, tok)); r.status != 403 {
		t.Fatalf("被挪用过的令牌应已作废，Resume = %d", r.status)
	}
	if se.api.count() != 0 {
		t.Fatal("被拒绝的高危请求到达了下游")
	}

	// 正常：新令牌放行一次，第二次被拒。
	tok = se.confirmToken(t, ts, admin, resume)
	if r := do2(t, ts.Client(), ts.URL, apiReq(resume, admin.cookie, tok)); r.status != 200 {
		t.Fatalf("带令牌的 Resume = %d %s", r.status, r.body)
	}
	c := se.api.last()
	if !c.hasInfo || c.info.DeviceID != admin.dev.DeviceID || c.info.Role != RoleAdmin || c.info.ReauthMethod != string(ReauthMethodConfirmCode) || c.info.ReauthCredID != "" {
		t.Errorf("下游审计上下文 = %+v", c.info)
	}
	meta := c.info.Meta()
	if meta[MetaReauthMethod] != "confirm_code" || meta[MetaDeviceID] != admin.dev.DeviceID {
		t.Errorf("审计元数据 = %v", meta)
	}
	if c.reauthHdr != "" {
		t.Errorf("授权令牌被转发给了下游：%q", c.reauthHdr)
	}
	if r := do2(t, ts.Client(), ts.URL, apiReq(resume, admin.cookie, tok)); r.status != 403 {
		t.Fatalf("令牌重用 = %d", r.status)
	}
	// 另一台 admin 设备拿不了别人的令牌。
	other, err := se.a.Redeem(ctx(), se.ticket(t, RoleAdmin).Token, "192.0.2.9:4000")
	if err != nil {
		t.Fatal(err)
	}
	tok = se.confirmToken(t, ts, admin, resume)
	oc := &http.Cookie{Name: CookieNamePlain, Value: other.CookieValue}
	if r := do2(t, ts.Client(), ts.URL, apiReq(resume, oc, tok)); r.status != 403 {
		t.Fatalf("别的设备使用令牌 = %d", r.status)
	}
	// 令牌过期。
	tok = se.confirmToken(t, ts, admin, resume)
	se.clk.Advance(DefaultReauthTokenTTL + time.Second)
	if r := do2(t, ts.Client(), ts.URL, apiReq(resume, admin.cookie, tok)); r.status != 403 {
		t.Fatalf("过期令牌 = %d", r.status)
	}
}

func hasAll(t *testing.T, what, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			t.Errorf("%s 缺少 %q：%s", what, sub, s)
		}
	}
}

// 严格 CSP 与安全响应头：所有响应类别（静态、API 放行、各类拒绝、404）都带；CSP 不含 unsafe-*。
func TestSecurityHeadersOnEveryResponseClass(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin := ps[RoleAdmin].cookie
	classes := map[string]req{
		"静态首页":           {method: "GET", path: "/"},
		"静态 404":         {method: "GET", path: "/no-such-file.js"},
		"静态 405":         {method: "POST", path: "/"},
		"API 放行":         apiReq(kernelv1connect.KernelServiceGetStatusProcedure, admin, ""),
		"API 角色拒绝":       apiReq(kernelv1connect.KernelServiceResumeProcedure, ps[RoleReadonly].cookie, ""),
		"API 未认证":        apiReq(kernelv1connect.KernelServiceGetStatusProcedure, nil, ""),
		"API 无此路径":       {path: apiPrefix + "/duohelm.kernel.v1.RemoteAdminService/Enable", body: "{}", ctype: "application/json", cookie: admin},
		"Guard 拒绝（Host）": {method: "GET", path: "/", host: "attacker.example"},
		"Guard 拒绝（GET）":  {method: "GET", path: apiPrefix + "/x", cookie: admin},
		"配对页 404":        {method: "GET", path: PairPathPrefix + "bad"},
	}
	for name, q := range classes {
		r := do2(t, ts.Client(), ts.URL, q)
		h := r.hdr
		csp := h.Get("Content-Security-Policy")
		if name == "配对页 404" {
			hasAll(t, name+" CSP", csp, "default-src 'none'", "frame-ancestors 'none'")
		} else {
			if csp != ContentSecurityPolicy {
				t.Errorf("%s: CSP = %q", name, csp)
			}
		}
		for k, want := range map[string]string{
			"X-Content-Type-Options":       "nosniff",
			"X-Frame-Options":              "DENY",
			"Referrer-Policy":              "no-referrer",
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Resource-Policy": "same-origin",
		} {
			if got := h.Get(k); got != want {
				t.Errorf("%s: %s = %q，期望 %q", name, k, got, want)
			}
		}
		if h.Get("Permissions-Policy") == "" {
			t.Errorf("%s: 缺 Permissions-Policy", name)
		}
		// http.FileServer 在错误响应上会主动删除 Cache-Control（Go 标准库行为），所以只有静态 404 例外，其余响应都要求带。
		if h.Get("Cache-Control") == "" && name != "静态 404" {
			t.Errorf("%s: 缺 Cache-Control", name)
		}
		if h.Get("Strict-Transport-Security") != "" {
			t.Errorf("%s: 明文回环不应带 HSTS", name)
		}
		assertNoCORSHeader(t, name, h)
	}
	// CSP 内容：只允许同源，禁止内联与 eval、插件、嵌入与表单。
	hasAll(t, "CSP", ContentSecurityPolicy, "default-src 'self'", "script-src 'self'", "style-src 'self'", "connect-src 'self'",
		"object-src 'none'", "base-uri 'none'", "form-action 'none'", "frame-ancestors 'none'")
	for _, bad := range []string{"unsafe-inline", "unsafe-eval", " *", "http:", "https:"} {
		if strings.Contains(ContentSecurityPolicy, bad) {
			t.Errorf("CSP 不应含 %q", bad)
		}
	}
	// API 响应不可缓存。
	if r := do2(t, ts.Client(), ts.URL, apiReq(kernelv1connect.KernelServiceGetStatusProcedure, admin, "")); r.hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("API Cache-Control = %q", r.hdr.Get("Cache-Control"))
	}
}

func assertNoCORSHeader(t *testing.T, name string, h http.Header) {
	t.Helper()
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("%s: 不得带 CORS 头 %s", name, k)
		}
	}
}

// HSTS 只在 HTTPS 且主机不是回环时发出。
func TestHSTSOnlyForNonLoopbackHTTPS(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, _ := se.tlsServer(t)
	r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: "/", host: testHost})
	if r.status != 200 || r.hdr.Get("Strict-Transport-Security") != HSTSValue {
		t.Errorf("域名 + HTTPS: %d HSTS=%q", r.status, r.hdr.Get("Strict-Transport-Security"))
	}
	r = do2(t, ts.Client(), ts.URL, req{method: "GET", path: "/"})
	if r.status != 200 || r.hdr.Get("Strict-Transport-Security") != "" {
		t.Errorf("回环 IP + HTTPS 不应发 HSTS：%d %q", r.status, r.hdr.Get("Strict-Transport-Security"))
	}
}

// 静态前端：同源提供 web.Files()；不列目录、不接受写方法、不托管未嵌入的文件；Content-Type 不依赖宿主 mime 表。
func TestStaticFrontend(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, _ := se.plain(t)
	index, err := fs.ReadFile(web.Files(), "index.html")
	if err != nil {
		t.Fatal(err)
	}
	r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: "/"})
	if r.status != 200 || r.body != string(index) || !strings.HasPrefix(r.hdr.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / = %d %q", r.status, r.hdr.Get("Content-Type"))
	}
	// 未配对也能加载（前端壳不含机密，需要它渲染配对提示页）。
	appJS, _ := fs.ReadFile(web.Files(), "app.js")
	r = do2(t, ts.Client(), ts.URL, req{method: "GET", path: "/app.js"})
	if r.status != 200 || r.body != string(appJS) || !strings.HasPrefix(r.hdr.Get("Content-Type"), "text/javascript") {
		t.Fatalf("GET /app.js = %d %q", r.status, r.hdr.Get("Content-Type"))
	}
	if r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: "/styles.css"}); r.status != 200 || !strings.HasPrefix(r.hdr.Get("Content-Type"), "text/css") {
		t.Errorf("GET /styles.css = %d %q", r.status, r.hdr.Get("Content-Type"))
	}
	if r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: "/lib/connect.js"}); r.status != 200 {
		t.Errorf("GET /lib/connect.js = %d", r.status)
	}
	if r := do2(t, ts.Client(), ts.URL, req{method: "HEAD", path: "/"}); r.status != 200 || r.body != "" {
		t.Errorf("HEAD / = %d %q", r.status, r.body)
	}
	for _, p := range []string{"/lib/", "/lib", "/pages/", "/app.test.mjs", "/types.d.ts", "/nope"} {
		r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: p})
		if r.status == 200 || strings.Contains(r.body, "connect.js") && !strings.Contains(p, "nope") {
			t.Errorf("GET %s = %d：不应列目录或托管未嵌入文件：%s", p, r.status, r.body)
		}
	}
	if r := do2(t, ts.Client(), ts.URL, req{method: "POST", path: "/"}); r.status != 405 || r.hdr.Get("Allow") != "GET, HEAD" {
		t.Errorf("POST / = %d Allow=%q", r.status, r.hdr.Get("Allow"))
	}
	if r := do2(t, ts.Client(), ts.URL, req{method: "POST", path: "/", noOrigin: true}); r.status != 403 {
		t.Errorf("无 Origin 的 POST / = %d（Guard 应拒绝）", r.status)
	}
	// 大小写变体不会绕到静态处理器去 /api。
	if r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: "/API/duohelm.kernel.v1.KernelService/GetStatus"}); r.status == 200 {
		t.Errorf("GET /API/... = %d", r.status)
	}
}

// 远程端口不存在任何改配置 / 开关远程 / 生成配对链接 / 改角色的接口：任何这类路径（含本机专用的 RemoteAdminService）对 admin 也是 404 / 403，且不到达下游。
func TestRemotePortHasNoConfigEndpoints(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin := ps[RoleAdmin].cookie
	svc := "/duohelm.kernel.v1.RemoteAdminService/"
	var paths []string
	for _, m := range []string{"Enable", "Disable", "GetRemoteStatus", "CreatePairing", "ListDevices", "RevokeDevice", "CreateConfirmCode", "SetRole", "UpdateSettings"} {
		paths = append(paths,
			apiPrefix+svc+m, apiPrefix+OwnServicePrefix+m,
			apiPrefix+"/remote/"+strings.ToLower(m), "/remote/"+strings.ToLower(m), "/settings/"+strings.ToLower(m), "/"+strings.ToLower(m),
			apiPrefix+kernelSvcPath+m, // KernelService 上也没有
		)
	}
	paths = append(paths, "/pair/", "/api/remote", "/api/")
	for _, p := range paths {
		for _, cookie := range []*http.Cookie{admin, nil} {
			for _, method := range []string{"POST", "GET", "PUT", "DELETE"} {
				r := do2(t, ts.Client(), ts.URL, req{method: method, path: p, body: "{}", ctype: "application/json", cookie: cookie})
				if r.status < 400 {
					t.Errorf("%s %s (cookie=%v) = %d：不应成功", method, p, cookie != nil, r.status)
				}
			}
		}
	}
	// 已认证 admin 访问不属于 KernelService 与远程专用接口的 /api 路径：404。
	for _, p := range []string{apiPrefix + svc + "Enable", apiPrefix + OwnServicePrefix + "Enable", apiPrefix + "/remote/enable"} {
		if r := do2(t, ts.Client(), ts.URL, req{path: p, body: "{}", ctype: "application/json", cookie: admin}); r.status != 404 {
			t.Errorf("admin POST %s = %d，期望 404", p, r.status)
		}
	}
	if se.api.count() != 0 {
		t.Errorf("配置类路径到达了下游 %d 次", se.api.count())
	}
	// 结构锁定：远程专用接口恰好是这 7 个，名字里没有配置 / 开关 / 配对 / 角色 / 设备管理类的动词。
	want := []string{MethodGetSession, MethodUnlockSecrets, MethodRedeemConfirmCode, MethodBeginAssertion, MethodFinishAssertion, MethodBeginRegistration, MethodFinishRegistration}
	if len(se.srv.own) != len(want) {
		t.Errorf("远程专用接口 %d 个，期望 %d：%v", len(se.srv.own), len(want), se.srv.own)
	}
	forbidden := regexp.MustCompile(`(?i)enable|disable|pair|role|setting|listen|config|revoke|device|cert|tls|host`)
	for _, m := range want {
		if _, ok := se.srv.own[m]; !ok {
			t.Errorf("缺少远程专用接口 %s", m)
		}
		if !strings.HasPrefix(m, OwnServicePrefix) || forbidden.MatchString(strings.TrimPrefix(m, OwnServicePrefix)) {
			t.Errorf("远程专用接口名 %s 不合规", m)
		}
	}
	for m := range se.srv.own {
		if !strings.HasPrefix(m, OwnServicePrefix) {
			t.Errorf("远程专用接口 %s 不在 %s 之下", m, OwnServicePrefix)
		}
	}
}

// 攻击向量穿过完整服务：DNS 重绑定、Origin: null、iframe、跨站、GET 调 API——全部 403 且不到达下游。
func TestAttackVectorsThroughAssembledServer(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin := ps[RoleAdmin].cookie
	status := kernelv1connect.KernelServiceGetStatusProcedure
	cases := map[string]req{
		"重绑定 Host":          {path: apiPrefix + status, body: "{}", ctype: "application/json", cookie: admin, host: "attacker.example", origin: "http://attacker.example"},
		"Origin null":       {path: apiPrefix + status, body: "{}", ctype: "application/json", cookie: admin, origin: "null"},
		"iframe":            {path: apiPrefix + status, body: "{}", ctype: "application/json", cookie: admin, hdr: map[string]string{"Sec-Fetch-Dest": "iframe"}},
		"frame":             {path: apiPrefix + status, body: "{}", ctype: "application/json", cookie: admin, hdr: map[string]string{"Sec-Fetch-Dest": "frame"}},
		"cross-site":        {path: apiPrefix + status, body: "{}", ctype: "application/json", cookie: admin, hdr: map[string]string{"Sec-Fetch-Site": "cross-site"}},
		"跨站 Origin":         {path: apiPrefix + status, body: "{}", ctype: "application/json", cookie: admin, origin: "https://evil.example"},
		"缺 Origin":          {path: apiPrefix + status, body: "{}", ctype: "application/json", cookie: admin, noOrigin: true},
		"GET 调 API":         {method: "GET", path: apiPrefix + status, cookie: admin},
		"静态页重绑定 Host":       {method: "GET", path: "/", host: "attacker.example"},
		"配对 POST 跨站 Origin": {path: PairPathPrefix + strings.Repeat("A", PairTokenLen), origin: "https://evil.example"},
		// ServeMux 会对缺尾斜杠与非规范路径先返回 301 / 307：Guard 必须在 mux 外层，这些请求才先被 403。
		"/api 无尾斜杠重绑定 Host":     {path: "/api", body: "{}", ctype: "application/json", cookie: admin, host: "attacker.example", origin: "http://attacker.example"},
		"/api 无尾斜杠 Origin null": {path: "/api", body: "{}", ctype: "application/json", cookie: admin, origin: "null"},
		"/api 无尾斜杠 GET":         {method: "GET", path: "/api", cookie: admin},
		"//api Origin null":     {path: "//api" + status, body: "{}", ctype: "application/json", cookie: admin, origin: "null"},
		"//api 重绑定 Host":        {path: "//api" + status, body: "{}", ctype: "application/json", cookie: admin, host: "attacker.example", origin: "http://attacker.example"},
		"/./api iframe":         {path: "/./api" + status, body: "{}", ctype: "application/json", cookie: admin, hdr: map[string]string{"Sec-Fetch-Dest": "iframe"}},
		"/./api cross-site":     {path: "/./api" + status, body: "{}", ctype: "application/json", cookie: admin, hdr: map[string]string{"Sec-Fetch-Site": "cross-site"}},
		"/pair 无尾斜杠重绑定 Host":    {method: "GET", path: "/pair", host: "attacker.example"},
		"/./pair 重绑定 Host":      {method: "GET", path: "/./pair/" + strings.Repeat("A", PairTokenLen), host: "attacker.example"},
		"//pair 跨站 POST":        {path: "//pair/" + strings.Repeat("A", PairTokenLen), origin: "https://evil.example"},
	}
	for name, q := range cases {
		r := do2(t, ts.Client(), ts.URL, q)
		if r.status != 403 {
			t.Errorf("%s = %d，期望 403", name, r.status)
		}
		assertNoCORSHeader(t, name, r.hdr)
	}
	if se.api.count() != 0 {
		t.Errorf("攻击请求到达了下游 %d 次", se.api.count())
	}
}

// 设备吊销后原 Cookie 的下一次请求立即 401。
func TestRevokedDeviceRejectedImmediately(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	ops := ps[RoleOps]
	q := apiReq(kernelv1connect.KernelServiceHaltProcedure, ops.cookie, "")
	if r := do2(t, ts.Client(), ts.URL, q); r.status != 200 {
		t.Fatalf("吊销前 = %d", r.status)
	}
	if _, err := se.s.Revoke(ctx(), cli, ops.dev.DeviceID); err != nil {
		t.Fatal(err)
	}
	if r := do2(t, ts.Client(), ts.URL, q); r.status != 401 {
		t.Fatalf("吊销后 = %d，期望 401", r.status)
	}
	if r := do2(t, ts.Client(), ts.URL, req{path: apiPrefix + MethodGetSession, body: "{}", ctype: "application/json", cookie: ops.cookie}); r.status != 401 {
		t.Fatalf("吊销后 GetSession = %d，期望 401", r.status)
	}
}

type sessionResp struct {
	Device struct {
		DeviceID string `json:"deviceId"`
		Name     string `json:"name"`
		Role     string `json:"role"`
		Current  bool   `json:"current"`
	} `json:"device"`
	Devices []struct {
		DeviceID string `json:"deviceId"`
		Role     string `json:"role"`
		Current  bool   `json:"current"`
	} `json:"devices"`
	ListenNonLoopback bool   `json:"listenNonLoopback"`
	RiskNotice        string `json:"riskNotice"`
	Secrets           struct {
		Supported bool   `json:"supported"`
		Locked    bool   `json:"locked"`
		Backend   string `json:"backend"`
	} `json:"secrets"`
	Passkey struct {
		Available  bool   `json:"available"`
		RPID       string `json:"rpId"`
		Registered int    `json:"registered"`
		Reason     string `json:"reason"`
		Hint       string `json:"hint"`
	} `json:"passkey"`
}

func getSession(t *testing.T, ts *httptest.Server, q req) (resp, sessionResp) {
	t.Helper()
	q.path, q.body, q.ctype = apiPrefix+MethodGetSession, "{}", "application/json"
	r := do2(t, ts.Client(), ts.URL, q)
	var s sessionResp
	if r.status == 200 {
		if err := json.Unmarshal([]byte(r.body), &s); err != nil {
			t.Fatalf("会话信息不是 JSON：%v %s", err, r.body)
		}
	}
	return r, s
}

// 会话信息：readonly / ops 只见本设备，admin 见完整列表；风险提示随监听地址；密钥库状态与 Passkey 可用性。
func TestGetSession(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	for _, role := range []Role{RoleReadonly, RoleOps} {
		r, s := getSession(t, ts, req{cookie: ps[role].cookie})
		if r.status != 200 || len(s.Devices) != 1 || s.Devices[0].DeviceID != ps[role].dev.DeviceID || !s.Devices[0].Current {
			t.Errorf("%s 应只见本设备：%d %s", role, r.status, r.body)
		}
		if s.Device.Role != string(role) || s.Device.Name != ps[role].dev.Name || s.Device.DeviceID != ps[role].dev.DeviceID {
			t.Errorf("%s 的当前设备信息 = %+v", role, s.Device)
		}
		if strings.Contains(r.body, ps[RoleAdmin].dev.DeviceID) || strings.Contains(r.body, ps[RoleAdmin].cookie.Value) {
			t.Errorf("%s 的会话信息泄露了别的设备或 Cookie：%s", role, r.body)
		}
	}
	r, s := getSession(t, ts, req{cookie: ps[RoleAdmin].cookie})
	if r.status != 200 || len(s.Devices) != 3 {
		t.Fatalf("admin 应见 3 台设备：%d %s", r.status, r.body)
	}
	cur := 0
	for _, d := range s.Devices {
		if d.Current {
			cur++
			if d.DeviceID != ps[RoleAdmin].dev.DeviceID {
				t.Errorf("current 标在了别的设备上：%+v", d)
			}
		}
	}
	if cur != 1 {
		t.Errorf("current 应恰有 1 个，实际 %d", cur)
	}
	for _, p := range ps {
		if strings.Contains(r.body, p.cookie.Value) {
			t.Error("会话信息含 Cookie 明文")
		}
	}
	// 吊销的设备不再出现在列表里。
	if _, err := se.s.Revoke(ctx(), cli, ps[RoleOps].dev.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, s := getSession(t, ts, req{cookie: ps[RoleAdmin].cookie}); len(s.Devices) != 2 {
		t.Errorf("吊销后 admin 见 %d 台设备，期望 2", len(s.Devices))
	}
	// 密钥库状态。
	if !s.Secrets.Supported || !s.Secrets.Locked || s.Secrets.Backend != "file" {
		t.Errorf("密钥库状态 = %+v", s.Secrets)
	}
	// 回环明文：没有 Passkey，原因与引导给出。
	if s.Passkey.Available || s.Passkey.Reason != PasskeyReasonInsecureTransport || !strings.Contains(s.Passkey.Hint, "duohelm remote confirm-code") {
		t.Errorf("明文下的 Passkey 信息 = %+v", s.Passkey)
	}
	// GET 不可调用（只收 POST）。
	if r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: apiPrefix + MethodGetSession, cookie: ps[RoleAdmin].cookie}); r.status != 403 {
		t.Errorf("GET GetSession = %d", r.status)
	}
}

func TestGetSessionRiskNoticeFollowsListenAddr(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	cookie := ps[RoleReadonly].cookie
	set := func(addr string) {
		t.Helper()
		if _, err := se.s.Enable(ctx(), cli, Settings{ListenAddr: addr, TLSMode: TLSAutoCA}); err != nil {
			t.Fatal(err)
		}
	}
	set("0.0.0.0:8443")
	if _, s := getSession(t, ts, req{cookie: cookie}); !s.ListenNonLoopback || s.RiskNotice == "" {
		t.Errorf("0.0.0.0 应有风险提示：%+v", s)
	}
	set("192.168.1.20:8443")
	if _, s := getSession(t, ts, req{cookie: cookie}); !s.ListenNonLoopback || s.RiskNotice == "" {
		t.Errorf("局域网地址应有风险提示：%+v", s)
	}
	set("127.0.0.1:8443")
	if _, s := getSession(t, ts, req{cookie: cookie}); s.ListenNonLoopback || s.RiskNotice != "" {
		t.Errorf("回环不应有风险提示：%+v", s)
	}
	set("localhost:8443") // 主机名按非回环处理（R1b 口径）
	if _, s := getSession(t, ts, req{cookie: cookie}); !s.ListenNonLoopback {
		t.Errorf("主机名监听应按非回环：%+v", s)
	}
}

func TestGetSessionWithoutSecrets(t *testing.T) {
	se := newSrvEnv(t, func(o *ServerOptions) { o.Secrets = nil })
	ts, ps := se.plain(t)
	_, s := getSession(t, ts, req{cookie: ps[RoleAdmin].cookie})
	if s.Secrets.Supported || s.Secrets.Locked {
		t.Errorf("没有可解锁的密钥库：%+v", s.Secrets)
	}
	// 解锁接口：admin + 令牌也得到明确的“不支持”，不 panic。
	tok := se.confirmToken(t, ts, ps[RoleAdmin], MethodUnlockSecrets)
	r := do2(t, ts.Client(), ts.URL, req{path: apiPrefix + MethodUnlockSecrets, ctype: "application/octet-stream", body: goodPass, cookie: ps[RoleAdmin].cookie, hdr: map[string]string{ReauthHeader: tok}})
	if r.status != 400 || r.json(t)["reason"] != "not_supported" {
		t.Errorf("无密钥库时解锁 = %d %s", r.status, r.body)
	}
}

func unlockReq(cookie *http.Cookie, token, pass string) req {
	q := req{path: apiPrefix + MethodUnlockSecrets, ctype: "application/octet-stream", body: pass, cookie: cookie}
	if token != "" {
		q.hdr = map[string]string{ReauthHeader: token}
	}
	return q
}

// 远程解锁：admin + 二次验证；口令以原始字节流到达 Unlock；不进审计、日志与响应；口令错误保持锁定并计入限速。
func TestUnlockSecrets(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin := ps[RoleAdmin]

	// 非 admin 即使拿到令牌也不行：根本换不到。
	for _, role := range []Role{RoleReadonly, RoleOps} {
		if r := do2(t, ts.Client(), ts.URL, unlockReq(ps[role].cookie, "", goodPass)); r.status != 403 {
			t.Errorf("%s 解锁 = %d", role, r.status)
		}
	}
	// admin 没有令牌：拒绝，并提示需要二次验证。
	r := do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, "", goodPass))
	if r.status != 403 || r.hdr.Get(ReauthRequiredHeader) != "required" || se.fsec.tries != 0 {
		t.Fatalf("无令牌解锁 = %d %v tries=%d", r.status, r.hdr, se.fsec.tries)
	}
	// 用别的动作的令牌（Resume）不行。
	wrong := se.confirmToken(t, ts, admin, kernelv1connect.KernelServiceResumeProcedure)
	if r := do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, wrong, goodPass)); r.status != 403 || se.fsec.tries != 0 {
		t.Fatalf("Resume 令牌解锁 = %d tries=%d", r.status, se.fsec.tries)
	}

	// 口令错误：400，保持锁定，写 secrets_unlock_failed 审计。
	tok := se.confirmToken(t, ts, admin, MethodUnlockSecrets)
	r = do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, tok, "wrong-pass-123"))
	if r.status != 400 || r.json(t)["reason"] != "bad_passphrase" {
		t.Fatalf("错误口令 = %d %s", r.status, r.body)
	}
	if _, s := getSession(t, ts, req{cookie: admin.cookie}); !s.Secrets.Locked {
		t.Fatal("口令错误后应保持锁定")
	}
	// 口令错误的那张令牌已被消耗：重用得 403。
	if r := do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, tok, goodPass)); r.status != 403 {
		t.Fatalf("令牌重用 = %d", r.status)
	}
	// 非 octet-stream：400，不调用 Unlock。
	tries := se.fsec.tries
	tok = se.confirmToken(t, ts, admin, MethodUnlockSecrets)
	q := unlockReq(admin.cookie, tok, goodPass)
	q.ctype = "application/json"
	if r := do2(t, ts.Client(), ts.URL, q); r.status != 400 || se.fsec.tries != tries {
		t.Fatalf("错误 Content-Type = %d tries=%d", r.status, se.fsec.tries)
	}
	// 空口令与超长口令：400，不调用 Unlock。
	for name, pass := range map[string]string{"空": "", "超长": strings.Repeat("x", secrets.MaxPassphraseSize+1)} {
		tok = se.confirmToken(t, ts, admin, MethodUnlockSecrets)
		if r := do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, tok, pass)); r.status != 400 || se.fsec.tries != tries {
			t.Errorf("%s口令 = %d tries=%d", name, r.status, se.fsec.tries)
		}
	}

	// 正确口令：200，Unlock 收到的恰是请求体字节（含首尾空白与换行，原样）。
	tok = se.confirmToken(t, ts, admin, MethodUnlockSecrets)
	r = do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, tok, goodPass))
	if r.status != 200 || r.json(t)["locked"] != false {
		t.Fatalf("正确口令 = %d %s", r.status, r.body)
	}
	if got := string(se.fsec.gotPass[len(se.fsec.gotPass)-1]); got != goodPass {
		t.Errorf("Unlock 收到 %q", got)
	}
	if _, s := getSession(t, ts, req{cookie: admin.cookie}); s.Secrets.Locked {
		t.Error("解锁后会话信息仍显示锁定")
	}
	// 已解锁：409。
	tok = se.confirmToken(t, ts, admin, MethodUnlockSecrets)
	if r := do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, tok, goodPass)); r.status != 409 || r.json(t)["reason"] != "already_unlocked" {
		t.Errorf("重复解锁 = %d %s", r.status, r.body)
	}

	// 审计：两条 remote.security（失败 / 成功），含 device_id、role、reauth_method，不含口令与令牌；日志同样不含。
	var reasons []string
	for _, rec := range se.records(t) {
		p := payloadOf(t, rec)
		if rec.Action == ActionSecurity {
			reasons = append(reasons, p["reason"].(string))
			if p["device_id"] != admin.dev.DeviceID || p["role"] != "admin" || p[MetaReauthMethod] != "confirm_code" || p["client"] != "web" {
				t.Errorf("解锁审计 payload = %v", p)
			}
		}
	}
	if len(reasons) != 2 || reasons[0] != ReasonSecretsUnlockFailed || reasons[1] != ReasonSecretsUnlocked {
		t.Errorf("remote.security 原因 = %v", reasons)
	}
	assertNoSecretsLeak(t, se, []string{goodPass, "wrong-pass-123", tok, wrong, admin.cookie.Value})
}

// assertNoSecretsLeak 断言这些敏感串没有出现在审计链与日志里。
func assertNoSecretsLeak(t *testing.T, se *srvEnv, needles []string) {
	t.Helper()
	var all strings.Builder
	for _, rec := range se.records(t) {
		fmt.Fprintf(&all, "%s %s %s\n", rec.Actor, rec.Action, rec.Payload)
	}
	all.WriteString(se.logs.String())
	for _, n := range needles {
		if n != "" && strings.Contains(all.String(), n) {
			t.Errorf("敏感内容 %q 出现在审计或日志里", n)
		}
	}
}

// 暴力破解口令：错误口令计入来源限速，锁定后 429 且不再调用 Unlock。
func TestUnlockBadPassphraseRateLimited(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin := ps[RoleAdmin]
	var last resp
	for i := 0; i < 20; i++ {
		// 令牌经真实的 HTTP 二次验证接口换取：兑换确认码成功会清零 Auth 限速器里该来源的失败计数，
		// 口令错误若与它共用限速器，单来源阈值（5 次）永远到不了。
		tok := se.confirmToken(t, ts, admin, MethodUnlockSecrets)
		last = do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, tok, fmt.Sprintf("guess-%d", i)))
		if last.status == 429 {
			if i != DefaultIPThreshold {
				t.Errorf("第 %d 次（从 0 计）才被锁定，期望恰在第 %d 次失败之后", i, DefaultIPThreshold)
			}
			break
		}
		if last.status != 400 {
			t.Fatalf("第 %d 次 = %d %s", i, last.status, last.body)
		}
	}
	if last.status != 429 || last.hdr.Get("Retry-After") == "" || last.json(t)["reason"] != "locked" {
		t.Fatalf("应被临时锁定：%d %v %s", last.status, last.hdr, last.body)
	}
	tries := se.fsec.tries
	if tries != DefaultIPThreshold {
		t.Fatalf("Unlock 调用次数 %d，期望 %d", tries, DefaultIPThreshold)
	}
	// 锁定期间连正确口令也不再尝试。
	lockedTok := se.confirmToken(t, ts, admin, MethodUnlockSecrets)
	if r := do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, lockedTok, goodPass)); r.status != 429 || se.fsec.tries != tries {
		t.Fatalf("锁定期间的正确口令 = %d tries=%d（应 429 且不再调用 Unlock，原 %d）", r.status, se.fsec.tries, tries)
	}
	se.clk.Advance(time.Hour) // 锁定窗口过去后恢复
	tok := se.confirmToken(t, ts, admin, MethodUnlockSecrets)
	if r := do2(t, ts.Client(), ts.URL, unlockReq(admin.cookie, tok, goodPass)); r.status != 200 {
		t.Fatalf("锁定结束后正确口令 = %d %s", r.status, r.body)
	}
}

// 确认码路径：错误的确认码 403 并计入限速；格式错误的请求体 400。
func TestRedeemConfirmCodeErrors(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin := ps[RoleAdmin].cookie
	post := func(body, ctype string) resp {
		return do2(t, ts.Client(), ts.URL, req{path: apiPrefix + MethodRedeemConfirmCode, ctype: ctype, cookie: admin, body: body})
	}
	resume := kernelv1connect.KernelServiceResumeProcedure
	if r := post(fmt.Sprintf(`{"action":%q,"code":"ZZZZZZZZ"}`, resume), "application/json"); r.status != 403 || r.json(t)["reason"] != "confirm_code_invalid" {
		t.Errorf("错误确认码 = %d %s", r.status, r.body)
	}
	if r := post(`{"action":"x"`, "application/json"); r.status != 400 {
		t.Errorf("畸形 JSON = %d", r.status)
	}
	if r := post(`{"action":"x","code":"y","extra":1}`, "application/json"); r.status != 400 {
		t.Errorf("未知字段 = %d", r.status)
	}
	if r := post(`{"action":"x","code":"y"} {}`, "application/json"); r.status != 400 {
		t.Errorf("尾部多余内容 = %d", r.status)
	}
	if r := post(fmt.Sprintf(`{"action":%q,"code":"ZZZZZZZZ"}`, resume), "text/plain"); r.status != 400 {
		t.Errorf("错误 Content-Type = %d", r.status)
	}
	if r := post(`{"action":"/duohelm.kernel.v1.KernelService/GetStatus","code":"ZZZZZZZZ"}`, "application/json"); r.status != 403 || r.json(t)["reason"] != "role_not_allowed" {
		t.Errorf("非高危动作 = %d %s", r.status, r.body)
	}
	if r := post(strings.Repeat("a", maxJSONBody+1), "application/json"); r.status != 400 {
		t.Errorf("超长请求体 = %d", r.status)
	}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// decodeB64 必须严格规范：标准库 Strict() 会静默忽略 \r 与 \n，带换行 / 填充 / 标准字母表 / 非规范尾位的输入一律拒绝。
func TestDecodeB64Strict(t *testing.T) {
	if got, ok := decodeB64("QUJD"); !ok || string(got) != "ABC" {
		t.Fatalf("规范输入 = %q %v", got, ok)
	}
	for name, in := range map[string]string{
		"空": "", "尾部 LF": "QUJD\n", "尾部 CRLF": "QUJD\r\n", "中间 LF": "QU\nJD", "首部 CR": "\rQUJD",
		"带填充": "QQ==", "标准字母表 +": "+/+/", "非规范尾位": "QR", "空格": "QU JD",
	} {
		if b, ok := decodeB64(in); ok {
			t.Errorf("%s %q 应被拒绝，得到 %q", name, in, b)
		}
	}
}

// 带换行的 base64url 字段在 HTTP 层被 400 拒绝（同样规范的字段则通过解码、进入后续校验）。
func TestFinishFieldsRejectNewlineInBase64(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.plain(t)
	admin := ps[RoleAdmin].cookie
	post := func(method, body string) resp {
		return do2(t, ts.Client(), ts.URL, req{path: apiPrefix + method, ctype: "application/json", cookie: admin, body: body})
	}
	isBadReq := func(r resp) bool { return r.status == 400 && r.json(t)["reason"] == "bad_request" }
	clean := `{"attestationObject":"QUJD","clientDataJson":"QUJD"}`
	if r := post(MethodFinishRegistration, clean); isBadReq(r) {
		t.Fatalf("规范字段不应在解码处被拒：%d %s", r.status, r.body)
	}
	for _, body := range []string{
		`{"attestationObject":"QUJD\n","clientDataJson":"QUJD"}`,
		`{"attestationObject":"QUJD","clientDataJson":"QU\r\nJD"}`,
	} {
		if r := post(MethodFinishRegistration, body); !isBadReq(r) {
			t.Errorf("FinishRegistration %s = %d %s，期望 400 bad_request", body, r.status, r.body)
		}
	}
	for _, f := range []string{"authenticatorData", "clientDataJson", "signature"} {
		fields := map[string]string{"authenticatorData": "QUJD", "clientDataJson": "QUJD", "signature": "QUJD"}
		fields[f] = "QUJD\n"
		body := fmt.Sprintf(`{"action":%q,"credId":"x","authenticatorData":%q,"clientDataJson":%q,"signature":%q}`,
			kernelv1connect.KernelServiceResumeProcedure, fields["authenticatorData"], fields["clientDataJson"], fields["signature"])
		if r := post(MethodFinishAssertion, body); !isBadReq(r) {
			t.Errorf("FinishAssertion 的 %s 带换行 = %d %s，期望 400 bad_request", f, r.status, r.body)
		}
	}
}

// Passkey 路径 A 全流程（HTTPS + 域名）：注册 → 断言 → 令牌 → Resume 放行，审计上下文带 reauth_method=passkey 与 reauth_cred_id。
func TestPasskeyFlowOverHTTPS(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.tlsServer(t)
	admin := ps[RoleAdmin]
	f := newWAFixture(t)
	host := "duohelm.example.ts.net:8443" // 与夹具的 origin 一致
	post := func(m string, p paired, body string) resp {
		return do2(t, ts.Client(), ts.URL, req{path: apiPrefix + m, ctype: "application/json", cookie: p.cookie, body: body, host: host})
	}
	resume := kernelv1connect.KernelServiceResumeProcedure

	// 非 admin 不能绑定 Passkey。
	for _, role := range []Role{RoleReadonly, RoleOps} {
		if r := post(MethodBeginRegistration, ps[role], "{}"); r.status != 403 || r.json(t)["reason"] != "role_not_allowed" {
			t.Errorf("%s 开始注册 = %d %s", role, r.status, r.body)
		}
	}
	// 没有 Passkey 时断言开始：引导用确认码。
	if r := post(MethodBeginAssertion, admin, fmt.Sprintf(`{"action":%q}`, resume)); r.status != 400 || r.json(t)["reason"] != "no_passkey" || !strings.Contains(r.body, "confirm-code") {
		t.Errorf("无 Passkey 的断言开始 = %d %s", r.status, r.body)
	}

	r := post(MethodBeginRegistration, admin, "{}")
	if r.status != 200 {
		t.Fatalf("开始注册 = %d %s", r.status, r.body)
	}
	opts := r.json(t)
	if opts["rpId"] != "duohelm.example.ts.net" || opts["userId"] != admin.dev.DeviceID {
		t.Fatalf("注册选项 = %v", opts)
	}
	f.challenge = mustB64(t, opts["challenge"].(string))
	reg := f.registration(flagsUPUV, 0)
	r = post(MethodFinishRegistration, admin, fmt.Sprintf(`{"attestationObject":%q,"clientDataJson":%q}`, b64(reg.AttestationObject), b64(reg.ClientDataJSON)))
	credID := b64(f.credID)
	if r.status != 200 || r.json(t)["credId"] != credID {
		t.Fatalf("完成注册 = %d %s", r.status, r.body)
	}
	if _, s := getSession(t, ts, req{cookie: admin.cookie, host: host}); !s.Passkey.Available || s.Passkey.RPID != "duohelm.example.ts.net" || s.Passkey.Registered != 1 {
		t.Errorf("注册后的 Passkey 信息 = %+v", s.Passkey)
	}

	r = post(MethodBeginAssertion, admin, fmt.Sprintf(`{"action":%q}`, resume))
	if r.status != 200 || r.json(t)["action"] != resume {
		t.Fatalf("开始断言 = %d %s", r.status, r.body)
	}
	f.challenge = mustB64(t, r.json(t)["challenge"].(string))
	as := f.assertion(flagsUPUV, 1)
	finish := fmt.Sprintf(`{"action":%q,"credId":%q,"authenticatorData":%q,"clientDataJson":%q,"signature":%q}`,
		resume, credID, b64(as.AuthData), b64(as.ClientDataJSON), b64(as.Signature))
	// 篡改签名：403，且消耗挑战。
	bad := fmt.Sprintf(`{"action":%q,"credId":%q,"authenticatorData":%q,"clientDataJson":%q,"signature":%q}`,
		resume, credID, b64(as.AuthData), b64(as.ClientDataJSON), b64(append([]byte{0}, as.Signature[1:]...)))
	if r := post(MethodFinishAssertion, admin, bad); r.status != 403 || r.json(t)["reason"] != "passkey_invalid" {
		t.Fatalf("篡改签名 = %d %s", r.status, r.body)
	}
	if r := post(MethodFinishAssertion, admin, finish); r.status != 400 || r.json(t)["reason"] != "challenge_invalid" {
		t.Fatalf("失败后挑战应已消耗：%d %s", r.status, r.body)
	}
	// 重新开始并成功。
	r = post(MethodBeginAssertion, admin, fmt.Sprintf(`{"action":%q}`, resume))
	f.challenge = mustB64(t, r.json(t)["challenge"].(string))
	as = f.assertion(flagsUPUV, 2)
	finish = fmt.Sprintf(`{"action":%q,"credId":%q,"authenticatorData":%q,"clientDataJson":%q,"signature":%q}`,
		resume, credID, b64(as.AuthData), b64(as.ClientDataJSON), b64(as.Signature))
	r = post(MethodFinishAssertion, admin, finish)
	if r.status != 200 {
		t.Fatalf("完成断言 = %d %s", r.status, r.body)
	}
	tok := r.json(t)["token"].(string)
	res := do2(t, ts.Client(), ts.URL, req{path: apiPrefix + resume, ctype: "application/json", cookie: admin.cookie, body: "{}", host: host, hdr: map[string]string{ReauthHeader: tok}})
	if res.status != 200 {
		t.Fatalf("带 Passkey 令牌的 Resume = %d %s", res.status, res.body)
	}
	c := se.api.last()
	if c.info.ReauthMethod != string(ReauthMethodPasskey) || c.info.ReauthCredID != credID || c.info.DeviceID != admin.dev.DeviceID {
		t.Errorf("下游审计上下文 = %+v", c.info)
	}
	if m := c.info.Meta(); m[MetaReauthMethod] != "passkey" || m[MetaReauthCredID] != credID {
		t.Errorf("审计元数据 = %v", m)
	}
	// 设备吊销后 Passkey 一并失效：Cookie 401。
	if _, err := se.s.Revoke(ctx(), cli, admin.dev.DeviceID); err != nil {
		t.Fatal(err)
	}
	if r := post(MethodBeginAssertion, admin, fmt.Sprintf(`{"action":%q}`, resume)); r.status != 401 {
		t.Errorf("吊销后 = %d", r.status)
	}
	assertNoSecretsLeak(t, se, []string{tok, b64(as.Signature), admin.cookie.Value})
}

// 纯 IP 访问：Passkey 接口明确拒绝并引导确认码；HTTPS 下的 Cookie 名是 __Host- 版本。
func TestPasskeyUnavailableOnIPAndPlain(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts, ps := se.tlsServer(t) // https://127.0.0.1:port
	resume := kernelv1connect.KernelServiceResumeProcedure
	if ps[RoleAdmin].cookie.Name != CookieNameSecure {
		t.Fatalf("HTTPS Cookie 名 = %s", ps[RoleAdmin].cookie.Name)
	}
	for _, path := range []string{MethodBeginAssertion, MethodBeginRegistration} {
		r := do2(t, ts.Client(), ts.URL, req{path: apiPrefix + path, ctype: "application/json", cookie: ps[RoleAdmin].cookie, body: fmt.Sprintf(`{"action":%q}`, resume)})
		if r.status != 400 || r.json(t)["reason"] != PasskeyReasonIPHost || !strings.Contains(r.body, "duohelm remote confirm-code") {
			t.Errorf("IP 访问 %s = %d %s", path, r.status, r.body)
		}
	}
	// 明文回环：同样不可用（insecure_transport）。
	pts, pps := se.plain(t)
	r := do2(t, pts.Client(), pts.URL, req{path: apiPrefix + MethodBeginAssertion, ctype: "application/json", cookie: pps[RoleAdmin].cookie, body: fmt.Sprintf(`{"action":%q}`, resume)})
	if r.status != 400 || r.json(t)["reason"] != PasskeyReasonInsecureTransport {
		t.Errorf("明文 = %d %s", r.status, r.body)
	}
}

// 配对流程穿过完整服务：GET 确认页不消费令牌，POST（同源 Origin）兑换并写 Cookie，随后可以调用 API。
func TestPairingThroughServer(t *testing.T) {
	se := newSrvEnv(t, nil)
	ts := httptest.NewServer(se.srv.Handler())
	defer ts.Close()
	tk := se.ticket(t, RoleOps)
	for i := 0; i < 3; i++ {
		if r := do2(t, ts.Client(), ts.URL, req{method: "GET", path: PairPathPrefix + tk.Token}); r.status != 200 || !strings.Contains(r.body, "确认配对") {
			t.Fatalf("第 %d 次 GET 确认页 = %d", i, r.status)
		}
	}
	r := do2(t, ts.Client(), ts.URL, req{path: PairPathPrefix + tk.Token})
	if r.status != http.StatusSeeOther {
		t.Fatalf("POST 兑换 = %d %s", r.status, r.body)
	}
	var cookie *http.Cookie
	for _, c := range (&http.Response{Header: r.hdr}).Cookies() {
		if c.Name == CookieNamePlain {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("Cookie = %+v", cookie)
	}
	if r := do2(t, ts.Client(), ts.URL, apiReq(kernelv1connect.KernelServiceStartPluginProcedure, cookie, "")); r.status != 200 {
		t.Errorf("配对后 ops StartPlugin = %d", r.status)
	}
	if r := do2(t, ts.Client(), ts.URL, req{path: PairPathPrefix + tk.Token}); r.status != 404 {
		t.Errorf("令牌重用 = %d", r.status)
	}
}

// 非 TLS 且本地地址不是回环的请求一律 403（兜住直接使用 Handler 的误配置）。
func TestTransportGuardRejectsPlainNonLoopback(t *testing.T) {
	se := newSrvEnv(t, nil)
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = testHost
	r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.168.1.20"), Port: 8443}))
	w := httptest.NewRecorder()
	se.srv.Handler().ServeHTTP(w, r)
	if w.Code != 403 || w.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("非回环明文 = %d", w.Code)
	}
}

type fakeAddrListener struct {
	addr     net.Addr
	accepted bool
}

func (l *fakeAddrListener) Accept() (net.Conn, error) {
	l.accepted = true
	return nil, errors.New("不应调用")
}
func (l *fakeAddrListener) Close() error   { return nil }
func (l *fakeAddrListener) Addr() net.Addr { return l.addr }

// Serve 拒绝没有 TLS 的非回环监听，且不会 Accept。
func TestServeRefusesNonLoopbackWithoutTLS(t *testing.T) {
	se := newSrvEnv(t, nil)
	for _, a := range []string{"0.0.0.0:8443", "192.168.1.20:8443", "100.64.0.5:8443", "[::]:8443"} {
		ln := &fakeAddrListener{addr: tcpAddr(t, a)}
		err := se.srv.Serve(ln)
		if !errors.Is(err, ErrTLSRequired) || ln.accepted {
			t.Errorf("Serve(%s) = %v accepted=%v", a, err, ln.accepted)
		}
	}
}

func tcpAddr(t *testing.T, s string) net.Addr {
	t.Helper()
	a, err := net.ResolveTCPAddr("tcp", s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// 真实监听：明文回环与 HTTPS（自签 CA）都能服务；Shutdown 后 Serve 返回 ErrServerClosed。
func TestServeAndShutdown(t *testing.T) {
	run := func(t *testing.T, se *srvEnv, client *http.Client, scheme string, wantProto int) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- se.srv.Serve(ln) }()
		t.Cleanup(func() { _ = se.srv.Close() }) // 中途 t.Fatal 时也让 Serve 返回，不泄漏后台 goroutine
		base := scheme + "://" + ln.Addr().String()
		ps := se.pairAll(t, scheme == "https")
		r := do2(t, client, base, apiReq(kernelv1connect.KernelServiceGetStatusProcedure, ps[RoleReadonly].cookie, ""))
		if r.status != 200 {
			t.Errorf("%s GetStatus = %d %s", scheme, r.status, r.body)
		}
		// TLS 通告了 ALPN h2：客户端协商到 h2 时服务端必须真的会讲 HTTP/2（回环明文为 HTTP/1.1）。
		if r.proto != wantProto {
			t.Errorf("%s 协议主版本 = %d，期望 %d", scheme, r.proto, wantProto)
		}
		if r := do2(t, client, base, req{method: "GET", path: "/"}); r.status != 200 {
			t.Errorf("%s GET / = %d", scheme, r.status)
		}
		// 实际监听地址进入会话信息：回环 → 无风险提示。
		if _, s := getSessionAt(t, client, base, ps[RoleReadonly].cookie); s.ListenNonLoopback {
			t.Errorf("回环监听不应有风险提示：%+v", s)
		}
		ctx2, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := se.srv.Shutdown(ctx2); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("Serve 返回 %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Serve 没有在 Shutdown 后返回")
		}
	}
	t.Run("明文回环", func(t *testing.T) {
		se := newSrvEnv(t, nil)
		client := &http.Client{Transport: &http.Transport{}}
		defer client.CloseIdleConnections()
		run(t, se, client, "http", 1)
	})
	t.Run("HTTPS 自签 CA", func(t *testing.T) {
		e := newEnv(t)
		tl, err := NewTLS(TLSOptions{ListenAddr: "127.0.0.1:8443", Mode: TLSAutoCA, DataDir: e.dir, Clock: e.clk, Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		pem, err := tl.CACertPEM()
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			t.Fatal("CA PEM 无效")
		}
		se := newSrvEnv(t, func(o *ServerOptions) { o.TLS = tl })
		// 假时钟在 2023 年，证书按同一时钟签发，客户端校验需要同一时间。
		// ForceAttemptHTTP2：自定义 TLSClientConfig 的 Transport 默认只走 HTTP/1.1，必须显式打开才会协商 h2。
		client := &http.Client{Transport: &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: pool, Time: e.clk.Now}}}
		defer client.CloseIdleConnections()
		run(t, se, client, "https", 2)
	})
}

func getSessionAt(t *testing.T, c *http.Client, base string, cookie *http.Cookie) (resp, sessionResp) {
	t.Helper()
	r := do2(t, c, base, req{path: apiPrefix + MethodGetSession, body: "{}", ctype: "application/json", cookie: cookie})
	var s sessionResp
	if r.status == 200 {
		if err := json.Unmarshal([]byte(r.body), &s); err != nil {
			t.Fatal(err)
		}
	}
	return r, s
}

func TestNewServerValidation(t *testing.T) {
	good := func() ServerOptions {
		se := newSrvEnv(t, nil)
		return ServerOptions{Store: se.s, Auth: se.a, Security: se.sec, Reauth: se.re, Passkeys: se.pk, API: se.api, APIPath: kernelSvcPath}
	}
	cases := map[string]func(*ServerOptions){
		"Store":      func(o *ServerOptions) { o.Store = nil },
		"Auth":       func(o *ServerOptions) { o.Auth = nil },
		"Security":   func(o *ServerOptions) { o.Security = nil },
		"Reauth":     func(o *ServerOptions) { o.Reauth = nil },
		"Passkeys":   func(o *ServerOptions) { o.Passkeys = nil },
		"API":        func(o *ServerOptions) { o.API = nil },
		"空路径":        func(o *ServerOptions) { o.APIPath = "" },
		"无前导斜杠":      func(o *ServerOptions) { o.APIPath = "x/" },
		"无结尾斜杠":      func(o *ServerOptions) { o.APIPath = "/x" },
		"未规范":        func(o *ServerOptions) { o.APIPath = "/a/../b/" },
		"仅斜杠":        func(o *ServerOptions) { o.APIPath = "/" },
		"与远程专用接口冲突":  func(o *ServerOptions) { o.APIPath = OwnServicePrefix },
		"落在远程专用接口之下": func(o *ServerOptions) { o.APIPath = OwnServicePrefix + "sub/" },
	}
	for name, mod := range cases {
		o := good()
		mod(&o)
		if _, err := NewServer(o); err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
	if _, err := NewServer(good()); err != nil {
		t.Errorf("合法配置被拒绝：%v", err)
	}
}
