package shellcore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/connectwire"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/mockdaemon"
)

// miniDaemon 在进程内起一个真实的模拟内核（回环随机端口），stop 优雅关闭它（之后端口拒绝连接）。
type miniDaemon struct {
	s     *mockdaemon.Server
	ticks chan time.Time
	stop  func()
}

func startMini(t *testing.T) *miniDaemon {
	t.Helper()
	ticks := make(chan time.Time)
	s, err := mockdaemon.NewWithOptions(mockdaemon.Options{Tick: ticks})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, dir) }()
	var once sync.Once
	d := &miniDaemon{s: s, ticks: ticks, stop: func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Logf("模拟内核退出: %v", err)
			}
		})
	}}
	t.Cleanup(d.stop)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := Probe(context.Background(), s.State); err == nil {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatal("模拟内核迟迟不可连接")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (d *miniDaemon) tick() {
	d.ticks <- time.Now()
}

// front 把代理放在一个真实的 HTTP 服务后面，模拟页面发起的同源请求。
func front(t *testing.T, p *Proxy) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv
}

func postJSON(t *testing.T, url string, hdr map[string]string, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

const statusURL = "/api/duohelm.kernel.v1.KernelService/GetStatus"

func TestProxyInjectsTokenAndStripsPageCredentials(t *testing.T) {
	d := startMini(t)
	srv := front(t, NewProxy(d.s.State, nil, nil))
	// 页面（或同机其他来源）带来的 Origin / Authorization / Cookie 都不能影响转发：内核只会看到代理注入的凭证。
	resp, body := postJSON(t, srv.URL+statusURL, map[string]string{
		"Origin": "http://wails.localhost", "Authorization": "Bearer evil", "Cookie": "p7session=x",
		"Referer": "http://wails.localhost/", "Sec-Fetch-Site": "same-origin",
	}, "{}")
	if resp.StatusCode != 200 || !strings.Contains(body, `"version":"probe"`) {
		t.Fatalf("经代理的 GetStatus 应成功: HTTP %d %s", resp.StatusCode, body)
	}
	if strings.Contains(body, d.s.State.Token) {
		t.Fatal("响应不得包含 Token")
	}
	for k := range resp.Header {
		if strings.Contains(strings.ToLower(k), "authorization") {
			t.Fatalf("响应头不得带 Authorization: %v", resp.Header)
		}
	}
	if resp, _ := postJSON(t, srv.URL+"/other/path", nil, "{}"); resp.StatusCode != 404 {
		t.Fatalf("非 /api/ 路径应 404: %d", resp.StatusCode)
	}
}

func TestProxyStreamsFramesWithoutBuffering(t *testing.T) {
	d := startMini(t)
	srv := front(t, NewProxy(d.s.State, nil, nil))
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api"+mockdaemon.WatchEventsPath, strings.NewReader(string(connectwire.Encode(0, []byte(`{}`)))))
	req.Header.Set("Content-Type", "application/connect+json")
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	time.Sleep(100 * time.Millisecond) // 等订阅登记
	for i := 1; i <= 3; i++ {
		d.tick()
		got := make(chan error, 1)
		go func() { _, _, err := connectwire.Read(resp.Body); got <- err }()
		select {
		case err := <-got:
			if err != nil {
				t.Fatalf("第 %d 帧: %v", i, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 帧在流未结束时没有到达客户端：代理缓冲了流式响应", i)
		}
	}
}

// 上游声明了 Content-Length 时，ReverseProxy 默认不会立刻 Flush；代理必须显式要求逐写入即 Flush，
// 否则小帧会被 net/http 的写缓冲攒到响应结束。
func TestProxyFlushesKnownLengthResponsesImmediately(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("hello"))
		w.(http.Flusher).Flush()
		<-release
		_, _ = w.Write([]byte("world"))
	}))
	defer up.Close()
	defer close(release)
	st := apistate.State{Addr: strings.TrimPrefix(up.URL, "http://"), Token: strings.Repeat("ab", 32), PID: 1, Epoch: 1}
	srv := front(t, NewProxy(st, nil, nil))
	// 响应头在第一次 Flush 时才会发出：被缓冲时连响应头都收不到，所以客户端必须有超时，否则 Red 时测试会挂死。
	c := &http.Client{Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: 3 * time.Second}}
	resp, err := c.Post(srv.URL+"/api/x", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("响应头在响应结束前没有到达客户端：代理缓冲了响应: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got := make(chan string, 1)
	go func() { b := make([]byte, 5); _, _ = io.ReadFull(resp.Body, b); got <- string(b) }()
	select {
	case s := <-got:
		if s != "hello" {
			t.Fatalf("得到 %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("已写出的 5 字节在响应结束前没有到达客户端：代理缓冲了响应")
	}
}

func TestProxyRevivesAndHotSwapsTarget(t *testing.T) {
	first := startMini(t)
	second := startMini(t)
	var calls atomic.Int32
	ensure := func(ctx context.Context) (Result, error) {
		calls.Add(1)
		return Result{State: second.s.State, Spawned: true}, nil
	}
	p := NewProxy(first.s.State, ensure, NewEventLog(t.TempDir()))
	srv := front(t, p)
	if _, body := postJSON(t, srv.URL+statusURL, nil, "{}"); !strings.Contains(body, utoa(first.s.State.Epoch)) {
		t.Fatalf("应由第一个内核应答: %s", body)
	}
	first.stop() // 内核“崩溃”：端口拒绝连接
	// 页面并发发起几个请求：只应触发一次恢复，且每个请求都在页面不刷新的情况下由新内核应答（代理自动重试）。
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, body := postJSON(t, srv.URL+statusURL, nil, "{}")
			if resp.StatusCode != 200 || !strings.Contains(body, utoa(second.s.State.Epoch)) {
				t.Errorf("恢复后应由新内核应答: HTTP %d %s", resp.StatusCode, body)
			}
		}()
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("恢复应只触发一次（单飞），实际 %d 次", n)
	}
	if got := p.Target(); got != second.s.State {
		t.Fatalf("代理目标应已热更新为新内核: %+v", got)
	}
	if toks := p.Tokens(); len(toks) != 2 {
		t.Fatalf("应记录见过的两个 Token: %d", len(toks))
	}
}

func TestProxyReportsUnavailableWhenReviveFails(t *testing.T) {
	d := startMini(t)
	d.stop()
	ensure := func(context.Context) (Result, error) { return Result{}, errors.New("拉起失败: " + d.s.State.Addr) }
	srv := front(t, NewProxy(d.s.State, ensure, nil))
	resp, body := postJSON(t, srv.URL+statusURL, nil, "{}")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "unavailable") {
		t.Fatalf("应返回 503 unavailable: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(body, d.s.State.Addr) || strings.Contains(body, d.s.State.Token) {
		t.Fatalf("错误响应不得泄露内核地址或 Token: %s", body)
	}
}

func TestProxyRefusesToSendTokenToNonLoopbackTarget(t *testing.T) {
	d := startMini(t)
	p := NewProxy(d.s.State, nil, nil)
	bad := d.s.State
	bad.Addr = "203.0.113.9:80"
	if err := p.SetTarget(bad); err == nil {
		t.Fatal("非回环目标应被拒绝")
	}
	if p.Target() != d.s.State {
		t.Fatal("被拒绝的目标不得替换当前目标")
	}
}

func utoa(n uint64) string { return strconv.FormatUint(n, 10) }

// roundTripFunc 让测试用一个函数充当底层传输，记录它是否被调用。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// NewProxy 的初始目标不经 SetTarget 的校验，所以每次转发前还有一道校验：不合规的目标（非回环地址、缺 Token）
// 绝不能走到底层传输——否则 Token 会被发往任意地址。
func TestProxyNeverRoundTripsToInvalidTarget(t *testing.T) {
	for name, st := range map[string]apistate.State{
		"非回环地址":   {Addr: "203.0.113.9:80", Token: strings.Repeat("a", 64), PID: 1, Epoch: 1},
		"空 Token": {Addr: "127.0.0.1:1", Token: "", PID: 1, Epoch: 1},
	} {
		t.Run(name, func(t *testing.T) {
			p := NewProxy(st, nil, nil)
			var calls atomic.Int32
			tr := &proxyTransport{p: p, base: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("不应被调用")
			})}
			req, err := http.NewRequest(http.MethodPost, "http://x/"+statusURL, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			if resp, _, err := tr.once(req); err == nil || resp != nil {
				t.Fatalf("不合规的目标应被拒绝: resp=%v err=%v", resp, err)
			}
			if calls.Load() != 0 {
				t.Fatalf("底层传输被调用了 %d 次：Token 会被发往不合规的目标", calls.Load())
			}
		})
	}
}

// 空 Token 不能进入“历史 Token”列表：空串是任何字符串的子串，会让 ProbeAPI 判断“页面读到过 Token”恒为真。
func TestProxyIgnoresEmptyTokenInHistory(t *testing.T) {
	p := NewProxy(apistate.State{Addr: "127.0.0.1:1"}, nil, nil)
	if toks := p.Tokens(); len(toks) != 0 {
		t.Fatalf("空 Token 不应被记录: %q", toks)
	}
}
