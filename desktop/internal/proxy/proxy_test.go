package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 一元请求：剥离 /api 前缀、保留查询串与请求体、改写 Host、注入 Token 与客户端类型，响应原样返回。
func TestUnaryForwarding(t *testing.T) {
	k := startKernel(t, 1)
	k.raw = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Kernel", "yes")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
	h := newHarness(t, Options{Initial: k.result(daemonctl.Started)})

	res := h.do(http.MethodPost, "/api/plain/echo?x=1&y=%20z", `{"a":1}`, http.Header{"Content-Type": {"application/json"}})
	if res.status != http.StatusAccepted || res.body != `{"ok":true}` || res.header.Get("X-Kernel") != "yes" {
		t.Fatalf("响应没有原样返回: %d %q %v", res.status, res.body, res.header)
	}
	reqs := k.requests()
	if len(reqs) != 1 {
		t.Fatalf("内核收到 %d 个请求，期望 1", len(reqs))
	}
	got := reqs[0]
	if got.path != "/plain/echo" || got.rawQuery != "x=1&y=%20z" || string(got.body) != `{"a":1}` || got.method != http.MethodPost {
		t.Errorf("转发内容不对: %+v", got)
	}
	if got.host != k.addr() {
		t.Errorf("Host = %q，期望内核监听地址 %q", got.host, k.addr())
	}
	if v := got.header.Values("Authorization"); len(v) != 1 || v[0] != "Bearer "+k.token {
		t.Errorf("Authorization 不对（%d 个值）", len(v))
	}
	if v := got.header.Values("DuoHelm-Client"); len(v) != 1 || v[0] != "desktop" {
		t.Errorf("DuoHelm-Client = %v，期望 [desktop]", v)
	}
}

// 页面带来的凭证与来源信息一律丢弃：伪造的 Origin、Referer、Cookie、Authorization、Sec-Fetch-*、Proxy-Authorization、DuoHelm-Client 都到不了内核。
func TestHeadersStrippedAndInjected(t *testing.T) {
	k := startKernel(t, 1)
	k.raw = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }
	h := newHarness(t, Options{Initial: k.result(daemonctl.Started)})

	forged := http.Header{
		"Origin":              {"http://evil.example"},
		"Referer":             {"http://evil.example/page"},
		"Cookie":              {"session=forged"},
		"Authorization":       {"Bearer forged-token", "Basic Zm9yZ2Vk"},
		"Proxy-Authorization": {"Basic Zm9yZ2Vk"},
		"Sec-Fetch-Site":      {"cross-site"},
		"Sec-Fetch-Mode":      {"cors"},
		"Sec-Fetch-Dest":      {"empty"},
		"Sec-Fetch-User":      {"?1"},
		"sec-fetch-extra":     {"x"}, // 非规范大小写的键
		"X-Forwarded-For":     {"203.0.113.7"},
		"DuoHelm-Client":      {"web"},
		"duohelm-client":      {"cli"},
		"Content-Type":        {"application/json"},
	}
	if res := h.do(http.MethodPost, "/api/x", `{}`, forged); res.status != http.StatusNoContent {
		t.Fatalf("状态 %d: %s", res.status, res.body)
	}
	got := k.requests()[0].header
	for name := range got {
		ln := strings.ToLower(name)
		if slices.Contains([]string{"origin", "referer", "cookie", "proxy-authorization", "x-forwarded-for"}, ln) || strings.HasPrefix(ln, "sec-fetch-") {
			t.Errorf("请求头 %s 到达了内核: %v", name, got[name])
		}
	}
	if v := got.Values("Authorization"); len(v) != 1 || v[0] != "Bearer "+k.token {
		t.Errorf("Authorization 应只有代理注入的一个值，实际 %d 个", len(v))
	}
	var clients []string
	for name, vs := range got {
		if strings.EqualFold(name, "DuoHelm-Client") {
			clients = append(clients, vs...)
		}
	}
	if len(clients) != 1 || clients[0] != "desktop" {
		t.Errorf("DuoHelm-Client = %v，期望只有 [desktop]", clients)
	}
	if got.Get("Content-Type") != "application/json" {
		t.Errorf("无关的请求头应保留，Content-Type = %q", got.Get("Content-Type"))
	}
}

// sanitize 直接处理非规范大小写的键（HTTP/2 或手工构造的头）。
func TestSanitizeHandlesNonCanonicalKeys(t *testing.T) {
	h := http.Header{
		"oRiGiN": {"x"}, "COOKIE": {"x"}, "authorization": {"x"}, "SEC-FETCH-SITE": {"x"}, "Sec-Fetch-Mode": {"x"},
		"DUOHELM-CLIENT": {"web"}, "Accept": {"keep"},
	}
	sanitize(h)
	if len(h) != 1 || h["Accept"] == nil {
		t.Errorf("sanitize 之后应只剩 Accept，实际 %v", h)
	}
}

// 只接受 /api/ 前缀（区分大小写）；带点路径段、协议升级与其他路径都被拒绝，且内核一个请求也收不到。
func TestOnlyAPIPrefixIsAccepted(t *testing.T) {
	k := startKernel(t, 1)
	k.raw = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }
	h := newHarness(t, Options{Initial: k.result(daemonctl.Started)})

	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/", http.StatusNotFound},
		{"/api", http.StatusNotFound},
		{"/apix/y", http.StatusNotFound},
		{"/API/x", http.StatusNotFound},
		{"/foo/api/x", http.StatusNotFound},
		{"/index.html", http.StatusNotFound},
		{"/api/../secret", http.StatusBadRequest},
		{"/api/a/./b", http.StatusBadRequest},
		{"/api/%2e%2e/x", http.StatusBadRequest},
	} {
		res := h.do(http.MethodGet, tc.path, "", nil)
		if res.status != tc.status {
			t.Errorf("%s: 状态 %d，期望 %d（%s）", tc.path, res.status, tc.status, res.body)
		}
		assertConnectError(t, res)
	}
	if res := h.do(http.MethodGet, "/api/x", "", http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}}); res.status != http.StatusBadRequest {
		t.Errorf("协议升级: 状态 %d，期望 400", res.status)
	}
	if n := k.count(); n != 0 {
		t.Errorf("被拒绝的请求不应到达内核，实际 %d 个", n)
	}
}

// 超过 1 MiB 的非流式请求体返回 413，内核收不到。
func TestOversizedBodyRejected(t *testing.T) {
	k := startKernel(t, 1)
	h := newHarness(t, Options{Initial: k.result(daemonctl.Started)})
	res := h.post("/api/x", strings.Repeat("a", MaxBodyBytes+1))
	if res.status != http.StatusRequestEntityTooLarge {
		t.Errorf("状态 %d，期望 413", res.status)
	}
	assertConnectError(t, res)
	if k.count() != 0 {
		t.Error("超限请求不应到达内核")
	}
}

// 没有目标时返回 503；零值 Initial 不会让请求发往任何地方。
func TestNoTargetReturns503(t *testing.T) {
	h := newHarness(t, Options{})
	res := h.post(statusPath, `{}`)
	if res.status != http.StatusServiceUnavailable {
		t.Errorf("状态 %d，期望 503", res.status)
	}
	assertConnectError(t, res)
	if st := h.p.Status(); st.Connected || st.Owned {
		t.Errorf("Status = %+v", st)
	}
}

// 流式响应逐帧透传：内核发出一帧并 Flush 后，页面立刻读到它，不必等后面的帧或响应结束。
// 两种响应形态都要覆盖：分块（长度未知）与声明了 Content-Length 的响应（后者没有 FlushInterval = -1 就会被代理攒着）。
func TestStreamingFramesAreNotBuffered(t *testing.T) {
	for _, tc := range []struct {
		name          string
		contentLength string
	}{
		{"分块", ""},
		{"声明长度", "14"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := startKernel(t, 1)
			release := make(chan struct{})
			k.raw = func(w http.ResponseWriter, r *http.Request) {
				if tc.contentLength != "" {
					w.Header().Set("Content-Length", tc.contentLength)
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("frame1\n"))
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = w.Write([]byte("frame2\n"))
			}
			h := newHarness(t, Options{Initial: k.result(daemonctl.Started)})

			// 被代理缓冲时响应头也到不了页面，Do 会一直阻塞：放进协程并带期限，失败时是干净的 FAIL 而不是挂起；
			// 取消请求（先于服务器关闭执行）让代理与内核的处理器随之退出。
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.front.URL+"/api/stream", nil)
			if err != nil {
				t.Fatal(err)
			}
			type doResult struct {
				resp *http.Response
				err  error
			}
			done := make(chan doResult, 1)
			go func() {
				resp, err := h.client.Do(req)
				done <- doResult{resp, err}
			}()
			var resp *http.Response
			select {
			case r := <-done:
				if r.err != nil {
					t.Fatal(r.err)
				}
				resp = r.resp
			case <-time.After(5 * time.Second):
				t.Fatal("5 秒内没有收到响应头：第一帧被代理缓冲了")
			}
			t.Cleanup(func() { _ = resp.Body.Close() })
			br := bufio.NewReader(resp.Body)

			if line := readLineWithin(t, br, 5*time.Second); line != "frame1\n" {
				t.Fatalf("第一帧 = %q", line)
			}
			close(release) // 第一帧已经到达页面之后，内核才发第二帧
			if line := readLineWithin(t, br, 5*time.Second); line != "frame2\n" {
				t.Fatalf("第二帧 = %q", line)
			}
		})
	}
}

func readLineWithin(t *testing.T, br *bufio.Reader, d time.Duration) string {
	t.Helper()
	ch := make(chan string, 1)
	go func() {
		s, _ := br.ReadString('\n')
		ch <- s
	}()
	select {
	case s := <-ch:
		return s
	case <-time.After(d):
		t.Fatalf("%s 内没有读到一帧：响应被代理缓冲了", d)
		return ""
	}
}

// ReverseProxy 的配置本身：逐帧 Flush 与同源传输不能被悄悄改掉（直接断言配置，补充上面的行为用例）。
func TestReverseProxyConfig(t *testing.T) {
	p, err := New(Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if p.rp.FlushInterval != -1 {
		t.Errorf("FlushInterval = %v，期望 -1（逐帧 Flush）", p.rp.FlushInterval)
	}
	if p.rp.Rewrite == nil {
		t.Error("必须使用 Rewrite（它会清除 X-Forwarded-* 与 Forwarded 头）")
	}
}

// 真实的 Connect 协议端到端：一元 GetStatus 与服务端流 WatchEvents（第一帧在内核发第二帧之前就到达客户端）。
func TestConnectUnaryAndServerStreamThroughProxy(t *testing.T) {
	k := startKernel(t, 1)
	h := newHarness(t, Options{Initial: k.result(daemonctl.Started)})
	kc := kernelv1connect.NewKernelServiceClient(h.client, h.front.URL+"/api") // 客户端自己不带 Token

	st, err := kc.GetStatus(t.Context(), connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if st.Msg.GetKernelVersion() != "fake" {
		t.Errorf("KernelVersion = %q", st.Msg.GetKernelVersion())
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := kc.WatchEvents(ctx, connect.NewRequest(&kernelv1.WatchEventsRequest{}))
	if err != nil {
		t.Fatalf("WatchEvents: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	recv := func() (int64, bool) {
		ch := make(chan int64, 1)
		go func() {
			if stream.Receive() {
				ch <- stream.Msg().GetEvent().GetSeq()
			} else {
				ch <- -1
			}
		}()
		select {
		case seq := <-ch:
			return seq, seq >= 0
		case <-time.After(5 * time.Second):
			t.Fatal("5 秒内没有收到事件：流被代理缓冲了")
			return 0, false
		}
	}
	if seq, ok := recv(); !ok || seq != 1 {
		t.Fatalf("第一条事件 seq = %d ok=%v", seq, ok)
	}
	close(k.release)
	if seq, ok := recv(); !ok || seq != 2 {
		t.Fatalf("第二条事件 seq = %d ok=%v", seq, ok)
	}
	for _, r := range k.requests() {
		if r.header.Get("Authorization") != "Bearer "+k.token || r.header.Get("DuoHelm-Client") != "desktop" {
			t.Errorf("%s 缺少注入的凭证或客户端类型", r.path)
		}
	}
}

// 代理自己产生的错误是 Connect 风格 JSON：{"code": ..., "message": ...}。
func assertConnectError(t *testing.T, res result) {
	t.Helper()
	if ct := res.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("错误响应 Content-Type = %q", ct)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(res.body), &body); err != nil {
		t.Fatalf("错误响应不是 JSON: %v: %q", err, res.body)
	}
	if body["code"] == "" || body["message"] == "" || len(body) != 2 {
		t.Errorf("错误响应字段不对: %v", body)
	}
}

func TestNewValidatesOptions(t *testing.T) {
	k := startKernel(t, 1)
	bad := k.state()
	bad.Addr = "10.0.0.1:80" // 非回环
	for name, opts := range map[string]Options{
		"负的最小间隔":   {DataDir: t.TempDir(), MinRecoverInterval: -1},
		"负的恢复期限":   {DataDir: t.TempDir(), RecoverTimeout: -1},
		"空白数据目录":   {DataDir: "  "},
		"非回环的初始目标": {DataDir: t.TempDir(), Initial: daemonctl.Result{Outcome: daemonctl.Started, State: bad}},
		"空状态但有归属":  {DataDir: t.TempDir(), Initial: daemonctl.Result{Outcome: daemonctl.Started}},
	} {
		t.Run(name, func(t *testing.T) {
			if p, err := New(opts); err == nil {
				p.Close()
				t.Error("应当返回错误")
			}
		})
	}
}

// DaemonEnsure 真的调用 daemonctl.Ensure：复用已有内核时 Outcome 为 Reused，代理据此把它当作“不是本外壳拉起的”。
func TestDaemonEnsureReusesRunningKernel(t *testing.T) {
	k := startKernel(t, 1)
	h := newHarness(t, Options{})
	if err := apistate.Write(h.dataDir, k.state()); err != nil {
		t.Fatal(err)
	}
	p, err := New(Options{DataDir: h.dataDir, Ensure: DaemonEnsure(daemonctl.Options{DataDir: h.dataDir, ProbeTimeout: 5 * time.Second})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if st := p.Status(); !st.Connected || st.Owned {
		t.Errorf("复用已有内核后 Status = %+v，期望已连接且 Owned=false", st)
	}
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)
	kc := kernelv1connect.NewKernelServiceClient(h.client, front.URL+"/api")
	if _, err := kc.GetStatus(t.Context(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("经代理 GetStatus: %v", err)
	}
}
