package main

import (
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeKernel 是安全设计的“最小模型”：一个 httptest TLS 服务器按设计实现 Host / noFramedAPI / Origin / Cookie / 角色 / 配对 / 吊销，
// 同时实现 control（本机一侧）。mut 里的每个名字打开一个具体缺陷，单测据此证明探针的每条判定在缺陷出现时会真实 FAIL（Red-before-Green）。
type fakeKernel struct {
	mu   sync.Mutex
	mut  map[string]bool
	srv  *httptest.Server
	addr string

	enabled, nonLoop bool
	listenAddr       string
	tokens           map[string]string // 配对令牌 → 角色
	devs             []*fakeDev
	halted           bool
	stubDisabled     bool
	seq              int

	// 二次验证、Passkey、事件流与密钥库（fake_reauth_test.go）
	reauth
	hbEvery time.Duration // 事件流心跳间隔
}

type fakeDev struct {
	id, name, role, cookie string
	revoked                bool
}

func newFake(t *testing.T, muts ...string) *fakeKernel {
	t.Helper()
	f := &fakeKernel{mut: map[string]bool{}, tokens: map[string]string{}, hbEvery: 50 * time.Millisecond}
	f.init()
	for _, m := range muts {
		f.mut[m] = true
	}
	f.srv = httptest.NewUnstartedServer(f)
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0) // 明文探测会触发 TLS 握手错误日志，测试里不需要
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	f.addr = f.srv.Listener.Addr().String()
	return f
}

func (f *fakeKernel) m(name string) bool { return f.mut[name] }

func (f *fakeKernel) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}))
}

func (f *fakeKernel) newID() string {
	f.seq++
	return strings.Repeat("0", 31) + string(rune('a'+f.seq))
}

func isLoopbackHost(h string) bool {
	host, _, err := net.SplitHostPort(h)
	if err != nil {
		host = h
	}
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

func jsonReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", jsonType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func deny(w http.ResponseWriter, status int, code string) {
	jsonReply(w, status, map[string]string{"code": code, "message": "x"})
}

func (f *fakeKernel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	locked := true
	unlock := func() { // 事件流在开始推送前放掉锁，其余请求全程持锁
		if locked {
			locked = false
			f.mu.Unlock()
		}
	}
	defer unlock()
	reject := func() {
		if f.m("cors-header") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		http.Error(w, "forbidden", http.StatusForbidden)
	}
	if !f.m("host-open") && !isLoopbackHost(r.Host) {
		reject()
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, pairPrefix):
		f.pairHTTP(w, r, reject)
	case strings.HasPrefix(strings.ToLower(path.Clean("/"+r.URL.Path)), apiPrefix):
		f.apiHTTP(w, r, reject, unlock)
	default:
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if f.nonLoop && f.m("nl-root-500") {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		if f.nonLoop && !f.m("nl-no-hsts") {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		if f.m("static-cookie") {
			http.SetCookie(w, &http.Cookie{Name: cookieSecure, Value: "x"})
		}
		f.static(w, r)
	}
}

func (f *fakeKernel) guard(r *http.Request) bool {
	h := r.Header
	if !f.m("null-origin-ok") && strings.EqualFold(h.Get("Origin"), "null") {
		return false
	}
	if !f.m("dest-ok") {
		switch strings.ToLower(h.Get("Sec-Fetch-Dest")) {
		case "iframe", "frame", "embed", "object":
			return false
		}
	}
	if !f.m("cross-site-ok") && strings.EqualFold(h.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	if r.Method != http.MethodPost {
		return f.m("get-api-ok") || f.m("preflight-ok")
	}
	return f.originOK(r)
}

func (f *fakeKernel) originOK(r *http.Request) bool {
	if f.m("origin-open") {
		return true
	}
	if o := r.Header.Get("Origin"); o != "" {
		return o == "https://"+r.Host
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

func (f *fakeKernel) auth(r *http.Request) *fakeDev {
	if f.m("unauth-ok") {
		return &fakeDev{id: "anon", role: "admin"}
	}
	name := cookieSecure
	if f.m("plain-cookie-ok") {
		if c, err := r.Cookie("duohelm_session"); err == nil {
			name = c.Name
		}
	}
	c, err := r.Cookie(name)
	if err != nil || c.Value == "" {
		return nil
	}
	for _, d := range f.devs {
		if d.cookie == c.Value && (!d.revoked || f.m("revoke-noop")) {
			return d
		}
	}
	return nil
}

func (f *fakeKernel) pairHTTP(w http.ResponseWriter, r *http.Request, reject func()) {
	tok := strings.TrimPrefix(r.URL.Path, pairPrefix)
	role, ok := f.tokens[tok]
	switch r.Method {
	case http.MethodGet:
		if !ok {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		if f.m("get-consumes") {
			delete(f.tokens, tok)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html>确认配对</html>"))
	case http.MethodPost:
		if !f.m("pair-origin-open") && !f.originOK(r) {
			reject()
			return
		}
		if !ok {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		if !f.m("token-reusable") {
			delete(f.tokens, tok)
		}
		d := &fakeDev{id: f.newID(), name: "dev", role: role, cookie: randToken(32)}
		f.devs = append(f.devs, d)
		ck := &http.Cookie{Name: cookieSecure, Value: d.cookie, Path: "/", Secure: true, HttpOnly: !f.m("cookie-insecure"), SameSite: http.SameSiteStrictMode}
		if f.m("cookie-lax") {
			ck.SameSite = http.SameSiteLaxMode
		}
		if !f.nonLoop || !f.m("nl-no-cookie") { // 303 但不签发 Cookie：只在非回环阶段生效
			http.SetCookie(w, ck)
		}
		w.Header().Set("Location", "/")
		w.WriteHeader(http.StatusSeeOther)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func (f *fakeKernel) apiHTTP(w http.ResponseWriter, r *http.Request, reject, unlock func()) {
	if !f.guard(r) {
		reject()
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodOptions {
		if f.m("preflight-ok") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		jsonReply(w, http.StatusOK, map[string]string{"ok": "x"}) // 只有 get-api-ok / preflight-ok 缺陷会走到这里
		return
	}
	d := f.auth(r)
	if d == nil {
		if strings.HasPrefix(r.Header.Get("Content-Type"), connectStream) {
			w.Header().Set("Content-Type", connectStream)
			body := []byte(`{"error":{"code":"unauthenticated","message":"x"}}`)
			frame := append([]byte{2, 0, 0, 0, byte(len(body))}, body...)
			if f.m("stream-leak") {
				frame = append([]byte{0, 0, 0, 0, 2, '{', '}'}, frame...)
			}
			_, _ = w.Write(frame)
			return
		}
		deny(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, apiPrefix)
	switch {
	case strings.HasPrefix(rest, remoteAdmin):
		if f.m("admin-config") {
			f.listenAddr = "0.0.0.0:9"
			jsonReply(w, http.StatusOK, map[string]string{})
			return
		}
		deny(w, http.StatusNotFound, "not_found")
	case strings.HasPrefix(rest, ownSvc):
		f.own(w, r, d, strings.TrimPrefix(rest, ownSvc))
	case rest == kernelSvc+"WatchEvents":
		f.watch(w, r, unlock)
	case strings.HasPrefix(rest, kernelSvc):
		f.kernel(w, r, d, strings.TrimPrefix(rest, kernelSvc))
	default:
		deny(w, http.StatusNotFound, "not_found")
	}
}

func (f *fakeKernel) kernel(w http.ResponseWriter, r *http.Request, d *fakeDev, method string) {
	ok := func(v any) { jsonReply(w, http.StatusOK, v) }
	forbidden := func() { deny(w, http.StatusForbidden, "permission_denied") }
	opsUp := d.role == "ops" || d.role == "admin"
	switch method {
	case "ListPlugins":
		if f.m("ro-blind") && d.role == "readonly" {
			forbidden()
			return
		}
		ok(map[string]any{"plugins": []map[string]string{{"name": stubPlugin}}})
	case "ListAudit":
		ok(f.auditJSON())
	case "GetStatus", "ListTasks", "VerifyAudit":
		ok(map[string]any{})
	case "GetHalt":
		ok(map[string]any{"halt": map[string]bool{"halted": f.halted}})
	case "Halt":
		if f.m("ro-no-halt") && d.role == "readonly" {
			forbidden()
			return
		}
		if f.sec.supported && f.sec.locked && f.m("locked-blocks-halt") {
			forbidden()
			return
		}
		f.halted = f.halted || !f.m("halt-noop")
		f.emitHalt(f.halted)
		ok(map[string]any{"halt": map[string]bool{"halted": true}})
	case "StartPlugin", "PausePlugin":
		if !opsUp {
			forbidden()
			return
		}
		ok(map[string]any{})
	case "StopPlugin":
		if !opsUp && !f.m("ro-can-stop") {
			forbidden()
			return
		}
		f.stubDisabled = true
		ok(map[string]any{})
	case "Resume":
		if d.role != "admin" {
			if !f.m("ro-can-resume") {
				forbidden()
				return
			}
		} else if !f.reauthOK(w, r, d, actResume) {
			return
		}
		f.halted = false
		f.emitHalt(false)
		ok(map[string]any{})
	default:
		deny(w, http.StatusNotFound, "not_found")
	}
}

// ---- control（本机一侧） ----

func (f *fakeKernel) status() remoteStatus {
	n := 0
	for _, d := range f.devs {
		if !d.revoked {
			n++
		}
	}
	st := remoteStatus{Enabled: f.enabled, Running: f.enabled, ListenAddr: f.listenAddr, TLSMode: "REMOTE_TLS_MODE_AUTO_CA", DeviceCount: n}
	if f.enabled {
		st.ActualAddr, st.CACertPEM, st.NonLoopback = f.addr, f.caPEM(), f.nonLoop
		if f.m("new-ca") && f.sec.supported {
			st.CACertPEM += "\n" // 重启后重新生成了自签 CA（内容不同，仍是合法 PEM）
		}
		if f.nonLoop {
			st.Warnings = []string{"非回环监听"}
		}
	}
	return st
}

func (f *fakeKernel) RemoteStatus() (remoteStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status(), nil
}

func (f *fakeKernel) Enable(addr string) (remoteStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enabled, f.listenAddr = true, addr
	f.nonLoop = !isLoopbackHost(addr)
	return f.status(), nil
}

func (f *fakeKernel) Disable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enabled = false
	return nil
}

func (f *fakeKernel) Pair(role, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := randToken(32)
	f.tokens[tok] = role
	return "https://" + f.addr + pairPrefix + tok, nil
}

func (f *fakeKernel) Devices(all bool) ([]device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []device
	for _, d := range f.devs {
		if d.revoked && !all {
			continue
		}
		v := device{DeviceID: d.id, Name: d.name, Role: d.role, RevokedAtNs: "0"}
		if d.revoked {
			v.RevokedAtNs = "1"
		}
		out = append(out, v)
	}
	return out, nil
}

func (f *fakeKernel) Revoke(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.devs {
		if d.id == id || f.m("revoke-all") {
			d.revoked = true
		}
	}
	return nil
}

func (f *fakeKernel) Halted() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.halted, nil
}

func (f *fakeKernel) Plugins() ([]pluginInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []pluginInfo{{Name: stubPlugin, State: "failed", Disabled: f.stubDisabled}}, nil
}

func (f *fakeKernel) Resume() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halted = false
	f.emitHalt(false)
	return nil
}

func (f *fakeKernel) EnableRaw(args ...string) (int, string, error) {
	for _, a := range args {
		if a == "--no-tls" && f.m("plain-switch") {
			return 0, "", nil
		}
	}
	return 2, "unknown flag", nil
}

func (f *fakeKernel) EnableHelp() (string, error) {
	h := "Flags:\n      --addr string   监听地址\n      --allowed-host stringArray   允许的 Host\n      --tls-cert string   证书\n  -h, --help   help\n"
	if f.m("help-plain") {
		h += "      --allow-http   允许明文 HTTP\n"
	}
	return h, nil
}

var _ control = (*fakeKernel)(nil)

// errControl 让指定操作失败，验证探针把“读不到本机状态”判为 FAIL 而不是通过。
type errControl struct {
	control
	failStatus bool
}

func (e errControl) RemoteStatus() (remoteStatus, error) {
	if e.failStatus {
		return remoteStatus{}, errors.New("本机控制 API 不可用")
	}
	return e.control.RemoteStatus()
}
