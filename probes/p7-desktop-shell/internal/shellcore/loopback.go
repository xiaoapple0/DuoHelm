package shellcore

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Loopback 是“绕过 Wails 自定义协议缓冲”的备选方案：外壳自己在 127.0.0.1 上起一个 HTTP 服务承载页面与 /api，
// WebView 直接打开它。回环服务对本机任何进程（含浏览器里的任何网页）都是可达的，所以每个请求都要过下面的守卫，
// 否则本机任何网页都能借这个代理以内核 Token 发请求：
//
//  1. Host 必须等于实际绑定的 127.0.0.1:<端口>（防 DNS 重绑定）；
//  2. Origin 缺失，或等于本服务自己的源（http://127.0.0.1:<端口>），否则拒绝；
//  3. Sec-Fetch-Site 存在时必须是 same-origin；唯一例外是带一次性钥匙的入口请求，以及已持有 Cookie 的顶层导航
//     （Sec-Fetch-Mode=navigate 且 Sec-Fetch-Site=none：应用自己发起的导航、刷新），因为 WebView 自己发起的导航不是 same-origin；
//  4. 必须带会话 Cookie（HttpOnly + SameSite=Strict，由一次性随机 URL 换取），没有就拒绝。
type Loopback struct {
	inner  http.Handler
	log    *EventLog
	ln     net.Listener
	srv    *http.Server
	origin string // http://127.0.0.1:<端口>
	host   string // 127.0.0.1:<端口>

	mu     sync.Mutex
	keys   map[string]time.Time // 一次性钥匙 → 过期时间
	cookie string               // 会话 Cookie 值（本进程一份）
}

const (
	// EntryPath 是用一次性钥匙换取会话 Cookie 的入口路径。
	EntryPath  = "/__enter"
	cookieName = "p7session"
	keyTTL     = 60 * time.Second
)

// NewLoopback 在 127.0.0.1:0 上监听（还没开始服务），inner 是通过守卫之后的处理器。
func NewLoopback(inner http.Handler, log *EventLog) (*Loopback, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	c, err := randomHex(32)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	l := &Loopback{inner: inner, log: log, ln: ln, keys: map[string]time.Time{}, cookie: c,
		host: ln.Addr().String(), origin: "http://" + ln.Addr().String()}
	l.srv = &http.Server{Handler: l, ReadHeaderTimeout: 10 * time.Second}
	return l, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Origin 返回页面的源。
func (l *Loopback) Origin() string { return l.origin }

// Serve 开始服务，直到 Close。
func (l *Loopback) Serve() error {
	if err := l.srv.Serve(l.ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Close 关闭服务。
func (l *Loopback) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := l.srv.Shutdown(ctx); err != nil {
		return l.srv.Close()
	}
	return nil
}

// NewEntryURL 生成一个一次性入口 URL：WebView 首次导航到它，换得会话 Cookie 后被重定向到 /，钥匙随即作废。
func (l *Loopback) NewEntryURL() (string, error) {
	k, err := randomHex(32)
	if err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for old, exp := range l.keys {
		if now.After(exp) {
			delete(l.keys, old)
		}
	}
	l.keys[k] = now.Add(keyTTL)
	return l.origin + EntryPath + "?k=" + url.QueryEscape(k), nil
}

func (l *Loopback) consumeKey(k string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	exp, ok := l.keys[k]
	delete(l.keys, k) // 无论是否过期都作废：一次性
	return ok && time.Now().Before(exp)
}

func (l *Loopback) hasSession(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	return err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(l.cookie)) == 1
}

func deny(w http.ResponseWriter, reason string) {
	http.Error(w, "forbidden: "+reason, http.StatusForbidden)
}

// ServeHTTP 实现守卫，通过后交给 inner。
func (l *Loopback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if r.Host != l.host {
		deny(w, "host")
		return
	}
	if vals, ok := r.Header["Origin"]; ok && (len(vals) != 1 || vals[0] != l.origin) {
		deny(w, "origin")
		return
	}
	site := r.Header.Values("Sec-Fetch-Site")
	if len(site) > 1 {
		deny(w, "sec-fetch-site")
		return
	}
	navigation := r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate"
	if r.URL.Path == EntryPath {
		l.enter(w, r, site, navigation)
		return
	}
	if len(site) == 1 && site[0] != "same-origin" && (!navigation || site[0] != "none") {
		deny(w, "sec-fetch-site")
		return
	}
	if !l.hasSession(r) {
		deny(w, "no session")
		return
	}
	l.inner.ServeHTTP(w, r)
}

// enter 处理入口：一次性钥匙有效才下发会话 Cookie。钥匙只能是 GET 的顶层导航携带（Sec-Fetch-Site 为 none 或 same-origin），
// 也不允许任何跨站来源。记录 WebView 实际发来的 Sec-Fetch-* 头，作为各平台行为的证据。
func (l *Loopback) enter(w http.ResponseWriter, r *http.Request, site []string, navigation bool) {
	s := ""
	if len(site) == 1 {
		s = site[0]
	}
	l.log.Emit("loopback-entry", map[string]any{"sec_fetch_site": s, "sec_fetch_mode": r.Header.Get("Sec-Fetch-Mode"), "sec_fetch_dest": r.Header.Get("Sec-Fetch-Dest"), "has_origin": r.Header.Get("Origin") != ""})
	if r.Method != http.MethodGet || (s != "" && s != "none" && s != "same-origin") || (s == "none" && !navigation) {
		deny(w, "entry request")
		return
	}
	if !l.consumeKey(r.URL.Query().Get("k")) {
		deny(w, "entry key")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: l.cookie, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/", http.StatusFound) // 钥匙不留在地址栏 / 历史里
}
