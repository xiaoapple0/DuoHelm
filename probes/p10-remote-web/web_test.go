package main

import (
	"bytes"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func frame(flags byte, payload string) []byte {
	return append([]byte{flags, 0, 0, 0, byte(len(payload))}, payload...)
}

func TestConnectStreamEnd(t *testing.T) {
	end := frame(2, `{"error":{"code":"unauthenticated","message":"x"}}`)
	cases := []struct {
		name     string
		body     []byte
		wantCode string
		wantData int
		wantErr  bool
	}{
		{"只有错误流尾帧", end, "unauthenticated", 0, false},
		{"数据帧在先（泄露事件）", append(frame(0, `{"event":{}}`), end...), "unauthenticated", 1, false},
		{"成功的流尾帧没有 error", frame(2, `{}`), "", 0, false},
		{"帧头被截断", []byte{2, 0, 0}, "", 0, true},
		{"帧长度超出剩余", []byte{2, 0, 0, 0, 99, '{'}, "", 0, true},
		{"流尾帧不是 JSON", frame(2, `nope`), "", 0, true},
		{"没有流尾帧", frame(0, `{}`), "", 1, true},
		{"空响应体", nil, "", 0, true},
	}
	for _, c := range cases {
		code, data, err := connectStreamEnd(c.body)
		if code != c.wantCode || data != c.wantData || (err != nil) != c.wantErr {
			t.Errorf("%s：got (%q, %d, %v)，期望 (%q, %d, err=%v)", c.name, code, data, err, c.wantCode, c.wantData, c.wantErr)
		}
	}
}

func TestStreamDenied(t *testing.T) {
	ct := http.Header{"Content-Type": {connectStream}}
	end := frame(2, `{"error":{"code":"unauthenticated"}}`)
	cases := []struct {
		name string
		rp   reply
		err  error
		bad  bool
	}{
		{"HTTP 401", reply{Status: 401}, nil, false},
		{"200 + 只有 unauthenticated 流尾帧", reply{Status: 200, Header: ct, Body: end}, nil, false},
		{"200 + 数据帧泄露", reply{Status: 200, Header: ct, Body: append(frame(0, `{}`), end...)}, nil, true},
		{"200 + 其他错误码", reply{Status: 200, Header: ct, Body: frame(2, `{"error":{"code":"internal"}}`)}, nil, true},
		{"200 + 成功流尾帧（放行了）", reply{Status: 200, Header: ct, Body: frame(2, `{}`)}, nil, true},
		{"200 + 不是 Connect 流", reply{Status: 200, Header: http.Header{"Content-Type": {"text/html"}}}, nil, true},
		{"500", reply{Status: 500}, nil, true},
		{"传输错误", reply{}, errors.New("x"), true},
	}
	for _, c := range cases {
		var f failures
		f.streamDenied(c.name, c.rp, c.err, http.StatusUnauthorized, "unauthenticated")
		if (len(f) > 0) != c.bad {
			t.Errorf("%s：不符 = %v，期望有不符=%v", c.name, f, c.bad)
		}
	}
}

func TestTokenFromPairURL(t *testing.T) {
	ok := []struct{ in, host, token string }{
		{"https://127.0.0.1:8443/pair/abc_DEF-123", "127.0.0.1:8443", "abc_DEF-123"},
		{"https://[::1]:8443/pair/tok", "[::1]:8443", "tok"},
	}
	for _, c := range ok {
		h, tk, err := tokenFromPairURL(c.in)
		if err != nil || h != c.host || tk != c.token {
			t.Errorf("%q → (%q, %q, %v)", c.in, h, tk, err)
		}
	}
	for _, in := range []string{"http://127.0.0.1:8443/pair/tok", "https://127.0.0.1:8443/", "https://127.0.0.1:8443/pair/", "https://127.0.0.1:8443/pair/a/b",
		"https://127.0.0.1:8443/pair/a?x=1", "https://127.0.0.1:8443/other/tok", "https:///pair/tok", "", "127.0.0.1/pair/tok"} {
		if _, _, err := tokenFromPairURL(in); err == nil {
			t.Errorf("%q 应被拒绝", in)
		}
	}
}

func TestFailuresStatus(t *testing.T) {
	var f failures
	if !f.status("a", reply{Status: 403}, nil, 401, 403) || len(f) != 0 {
		t.Fatalf("匹配的状态码不应记录不符：%v", f)
	}
	if f.status("b", reply{Status: 200}, nil, 403) || len(f) != 1 {
		t.Fatalf("不匹配的状态码应记录不符：%v", f)
	}
	if f.status("c", reply{}, errors.New("boom"), 200) || len(f) != 2 {
		t.Fatalf("传输错误应记录不符：%v", f)
	}
	f.noCORS("d", reply{Header: http.Header{"Access-Control-Allow-Origin": {"*"}}})
	f.noCORS("e", reply{Header: http.Header{"Content-Type": {"x"}}})
	if len(f) != 3 {
		t.Fatalf("CORS 头应记录一条不符：%v", f)
	}
}

func TestCookieAttrs(t *testing.T) {
	good := &http.Cookie{Name: cookieSecure, Value: randToken(32), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
	var f failures
	f.cookieAttrs(good)
	if len(f) != 0 {
		t.Fatalf("合规的 Cookie 被判不符：%v", f)
	}
	bad := map[string]func(c *http.Cookie){
		"HttpOnly": func(c *http.Cookie) { c.HttpOnly = false },
		"Secure":   func(c *http.Cookie) { c.Secure = false },
		"SameSite": func(c *http.Cookie) { c.SameSite = http.SameSiteLaxMode },
		"Path":     func(c *http.Cookie) { c.Path = "/api" },
		"Domain":   func(c *http.Cookie) { c.Domain = "example.com" },
		"值太短":      func(c *http.Cookie) { c.Value = "short" },
	}
	for name, mutate := range bad {
		c := *good
		mutate(&c)
		var f failures
		f.cookieAttrs(&c)
		if len(f) != 1 {
			t.Errorf("缺陷 %s：不符 = %v，期望恰好 1 条", name, f)
		}
	}
}

func TestRandTokenShape(t *testing.T) {
	a, b := randToken(32), randToken(32)
	if len(a) != 43 || a == b || strings.ContainsAny(a, "=+/") {
		t.Errorf("随机令牌形状不对：%q %q", a, b)
	}
}

// 沙箱环境：用户目录、配置目录与临时目录全部落在 home 下，宿主机的凭证类变量不被继承。
func TestSandboxEnv(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	base := []string{"PATH=/usr/bin", "HOME=/real/home", "AWS_SECRET_ACCESS_KEY=hunter2", "USERPROFILE=C:\\Users\\real", "SystemRoot=C:\\Windows", "TMPDIR=/real/tmp", "XDG_CONFIG_HOME=/real/cfg"}
	got := sandboxEnv(base, home)
	m := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	if m["PATH"] != "/usr/bin" || m["SystemRoot"] != "C:\\Windows" {
		t.Errorf("PATH 与 SystemRoot 应保留：%v", got)
	}
	if _, leaked := m["AWS_SECRET_ACCESS_KEY"]; leaked {
		t.Errorf("宿主机的凭证类变量不应被继承：%v", got)
	}
	for _, k := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "APPDATA", "LOCALAPPDATA", "TMPDIR", "TEMP", "TMP"} {
		if !strings.HasPrefix(m[k], home) {
			t.Errorf("%s = %q，应在 %s 之下", k, m[k], home)
		}
	}
	for _, kv := range got {
		if strings.Contains(kv, "/real/") || strings.Contains(kv, `\real`) {
			t.Errorf("环境里残留宿主机路径：%s", kv)
		}
	}
}

func TestStreamBodyIsOneEmptyJSONFrame(t *testing.T) {
	if !bytes.Equal(streamBody(), frame(0, "{}")) {
		t.Errorf("streamBody = %v", streamBody())
	}
}

func stubPortAnswers(t *testing.T, f func(addr string) bool) {
	t.Helper()
	old := portAnswers
	portAnswers = f
	t.Cleanup(func() { portAnswers = old })
}

func mustFreePort(t *testing.T) int {
	t.Helper()
	p, err := freePort("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFreePort(t *testing.T) {
	seen := map[int]bool{}
	for range 100 {
		p := mustFreePort(t)
		if p < 20000 || p > 31999 || seen[p] { // 字面量：锁定范围本身，不跟着常量走
			t.Fatalf("freePort = %d（应在 20000–31999 内且不重复）", p)
		}
		seen[p] = true
	}
}

// 拨号检查桩成“无人应答”，单独验证试监听会跳过被占用的端口。
func TestFreePortSkipsBusy(t *testing.T) {
	stubPortAnswers(t, func(string) bool { return false })
	held := mustFreePort(t)
	busy, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(held)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	portCursor.Add(^uint64(0)) // 退回一格：下一个候选正是被占住的端口
	if p := mustFreePort(t); p == held {
		t.Errorf("freePort 返回了被占住的端口 %d", p)
	}
}

// 能连通的候选即使可以监听也要跳过（别的进程监听通配地址时会这样）。
func TestFreePortSkipsAnswering(t *testing.T) {
	first := mustFreePort(t)
	next := freePortMin + (first-freePortMin+1)%freePortSpan
	nextAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(next))
	stubPortAnswers(t, func(addr string) bool { return addr == nextAddr })
	if p := mustFreePort(t); p == next {
		t.Errorf("freePort 返回了已有监听者应答的 %s", nextAddr)
	}
}

func TestPortAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	addr := ln.Addr().String()
	// 单次拨号只等 50ms，负载高时可能超时，所以在时限内重试。
	for deadline := time.Now().Add(10 * time.Second); !portAnswers(addr); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s 正在监听，应报告有应答", addr)
		}
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if portAnswers(addr) {
		t.Errorf("%s 已关闭，不应报告有应答", addr)
	}
}

// TEST-NET-3 的地址本机没有：立即返回错误，而不是拨号或试满整个范围。
func TestFreePortReportsError(t *testing.T) {
	dials := 0
	stubPortAnswers(t, func(string) bool { dials++; return false })
	if _, err := freePort("203.0.113.77"); err == nil {
		t.Fatal("在本机没有的地址上监听应失败")
	}
	if dials != 0 {
		t.Errorf("地址不在本机时不应拨号，实际 %d 次", dials)
	}
}

// 数据目录由 daemon 自己创建，探针只准备插件与运行目录，并把占位插件的清单写进插件目录。
func TestStartDaemonPreparesLayoutButNotDataDir(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// 用测试二进制自己当“duohelm”：它会因为不认识 daemon 参数而很快退出，这里只关心目录布局。
	d, dataDir, err := startDaemon(exe, dir, sandboxEnv(os.Environ(), filepath.Join(dir, "home")))
	if err != nil {
		t.Fatal(err)
	}
	d.kill()
	if _, err := os.Stat(dataDir); err == nil {
		t.Errorf("数据目录不应由探针预先创建：%s", dataDir)
	}
	b, err := os.ReadFile(filepath.Join(dir, "plugins", stubPlugin, "duohelm.toml"))
	if err != nil || !strings.Contains(string(b), "cn.duohelm.probe.stub") {
		t.Errorf("占位插件清单缺失：%v", err)
	}
}

// 配对令牌不得经传输错误进入报告：对 /pair/<令牌> 的请求失败时，错误文本里不能出现令牌。
func TestTransportErrorRedactsPairToken(t *testing.T) {
	const secret = "SECRET-pair-token_123"
	port, err := freePort("127.0.0.1") // 无人监听的端口：连接必然被拒绝
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	check := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s：连接已关闭的端口应当失败", name)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s：错误文本泄露了配对令牌：%v", name, err)
		}
		if !strings.Contains(err.Error(), pairPrefix+"<redacted>") {
			t.Errorf("%s：错误文本应保留脱敏后的路径：%v", name, err)
		}
	}
	c := newWebClient(addr, x509.NewCertPool())
	_, err = c.get(pairPrefix+secret, opts{})
	check("webClient.get", err)
	_, err = c.do(pairPrefix+secret, opts{})
	check("webClient.do POST", err)
	_, err = plainHTTP(addr, http.MethodPost, pairPrefix+secret, nil, []byte("{}"))
	check("plainHTTP", err)
}

func TestRedactURLError(t *testing.T) {
	inner := errors.New("boom")
	got := redactURLError(&url.Error{Op: "Get", URL: "https://1.2.3.4:5/pair/TOK", Err: inner})
	var ue *url.Error
	if !errors.As(got, &ue) || ue.Op != "Get" || !errors.Is(got, inner) || strings.Contains(got.Error(), "TOK") {
		t.Errorf("脱敏结果 = %v", got)
	}
	plain := errors.New("not a url error")
	if redactURLError(plain) != plain {
		t.Error("非 *url.Error 应原样返回")
	}
	if got := redactURLError(&url.Error{Op: "Get", URL: "https://h/api/x", Err: inner}); !strings.Contains(got.Error(), "https://h/api/x") {
		t.Errorf("不含令牌的 URL 不应被改写：%v", got)
	}
}

// 沙箱环境变量指向的临时目录与运行时目录必须由探针创建：子进程不会替 TMPDIR / XDG_RUNTIME_DIR 建目录。
func TestSandboxDirsCoverTempEnv(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	dirs := sandboxDirs(home)
	for _, kv := range sandboxEnv(nil, home) {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "TMPDIR", "TEMP", "TMP", "XDG_RUNTIME_DIR":
			found := false
			for _, d := range dirs {
				found = found || d == v
			}
			if !found {
				t.Errorf("%s=%s 不在探针创建的目录 %v 里", k, v, dirs)
			}
		}
	}
}
