package mockdaemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/connectwire"
)

// streamEnv 是带注入节拍的模拟内核：测试用 tick(n) 精确控制“产生了多少条事件”，不依赖真实等待。
type streamEnv struct {
	t      *testing.T
	s      *Server
	ticks  chan time.Time
	cancel context.CancelFunc
	done   chan error
}

func startStream(t *testing.T, ringSize int) *streamEnv {
	t.Helper()
	ticks := make(chan time.Time)
	s, err := NewWithOptions(Options{RingSize: ringSize, Tick: ticks})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &streamEnv{t: t, s: s, ticks: ticks, cancel: cancel, done: make(chan error, 1)}
	dir := t.TempDir()
	go func() { e.done <- s.Serve(ctx, dir) }()
	t.Cleanup(func() {
		cancel()
		if err := <-e.done; err != nil {
			t.Errorf("Serve 退出: %v", err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := apistate.Read(dir); err == nil {
			return e
		}
		if time.Now().After(deadline) {
			t.Fatal("状态文件迟迟未出现")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// tick 发 n 个节拍，并等到环形缓冲真的多出 n 条。
func (e *streamEnv) tick(n int) {
	e.t.Helper()
	_, before := e.s.ring.bounds()
	for i := 0; i < n; i++ {
		select {
		case e.ticks <- time.Now():
		case <-time.After(5 * time.Second):
			e.t.Fatal("生产者没有接收节拍")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, latest := e.s.ring.bounds(); latest >= before+uint64(n) {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatal("节拍发出后事件迟迟没有进入缓冲")
		}
		time.Sleep(time.Millisecond)
	}
}

// waitSubs 等到登记在册的流恰为 n 条（订阅位置已确定、可以被 DropStreams 命中）。
func (e *streamEnv) waitSubs(n int) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.s.subMu.Lock()
		got := len(e.s.subs)
		e.s.subMu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("登记在册的流应为 %d 条，实际 %d", n, got)
		}
		time.Sleep(time.Millisecond)
	}
}

func (e *streamEnv) request(path, contentType string, body []byte, opts ...reqOpt) (*http.Response, error) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+e.s.State.Addr+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+e.s.State.Token)
	for _, o := range opts {
		o(req)
	}
	c := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := c.Do(req)
	if err == nil {
		e.t.Cleanup(func() { _ = resp.Body.Close() })
	}
	return resp, err
}

// watch 打开 WatchEvents，请求消息按 Connect 分帧发送。
func (e *streamEnv) watch(msg string) *http.Response {
	e.t.Helper()
	resp, err := e.request(WatchEventsPath, "application/connect+json", connectwire.Encode(connectwire.FlagData, []byte(msg)))
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("HTTP %d: %s", resp.StatusCode, b)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/connect+json" {
		e.t.Fatalf("Content-Type=%q", ct)
	}
	return resp
}

type frame struct {
	flag    byte
	payload []byte
	err     error
}

// next 读下一帧，超时即失败（缓冲 / 丢帧不会让测试挂死）。
func next(t *testing.T, r io.Reader) frame {
	t.Helper()
	ch := make(chan frame, 1)
	go func() {
		f, p, err := connectwire.Read(r)
		ch <- frame{f, p, err}
	}()
	select {
	case f := <-ch:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒内没有收到下一帧")
		return frame{}
	}
}

type msg struct {
	Seq    uint64 `json:"seq"`
	Epoch  uint64 `json:"epoch"`
	TsNs   string `json:"tsNs"`
	Replay bool   `json:"replay"`
}

func nextMsg(t *testing.T, r io.Reader) msg {
	t.Helper()
	f := next(t, r)
	if f.err != nil || f.flag != connectwire.FlagData {
		t.Fatalf("期望数据帧，得到 flag=%d err=%v payload=%s", f.flag, f.err, f.payload)
	}
	var m msg
	if err := json.Unmarshal(f.payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func expectEndError(t *testing.T, r io.Reader, code string) {
	t.Helper()
	f := next(t, r)
	if f.err != nil || f.flag != connectwire.FlagEndStream {
		t.Fatalf("期望结束帧，得到 flag=%d err=%v payload=%s", f.flag, f.err, f.payload)
	}
	end, err := connectwire.ParseEnd(f.payload)
	if err != nil || end == nil || end.Code != code {
		t.Fatalf("结束帧应带错误 %q，得到 %v %v（%s）", code, end, err, f.payload)
	}
}

func TestWatchPushesEventsLiveWithoutBuffering(t *testing.T) {
	e := startStream(t, 100)
	e.tick(2) // 订阅之前的事件：没有 afterSeq 时不补发
	resp := e.watch(`{}`)
	e.waitSubs(1)
	// 每产生一条，客户端立刻就能读到它，而此时流还没有结束——这是“不缓冲”的服务端一侧。
	for want := uint64(3); want <= 5; want++ {
		e.tick(1)
		m := nextMsg(t, resp.Body)
		if m.Seq != want || m.Epoch != e.s.State.Epoch || m.Replay {
			t.Fatalf("期望 seq=%d 的实时事件，得到 %+v", want, m)
		}
		if ns, err := strconv.ParseInt(m.TsNs, 10, 64); err != nil || time.Since(time.Unix(0, ns)) > 5*time.Second {
			t.Fatalf("tsNs 应是十进制字符串形式的当前纳秒时间戳: %q (%v)", m.TsNs, err)
		}
	}
}

func TestWatchResumesAfterSeqAndMarksReplay(t *testing.T) {
	e := startStream(t, 100)
	e.tick(5)
	resp := e.watch(`{"afterSeq":2,"epoch":` + strconv.FormatUint(e.s.State.Epoch, 10) + `}`)
	e.waitSubs(1)
	for want := uint64(3); want <= 5; want++ {
		if m := nextMsg(t, resp.Body); m.Seq != want || !m.Replay {
			t.Fatalf("期望补发 seq=%d（replay=true），得到 %+v", want, m)
		}
	}
	e.tick(1)
	if m := nextMsg(t, resp.Body); m.Seq != 6 || m.Replay {
		t.Fatalf("补发之后应是实时的 seq=6，得到 %+v", m)
	}
}

func TestWatchAfterSeqZeroReplaysFromStart(t *testing.T) {
	e := startStream(t, 100)
	e.tick(2)
	resp := e.watch(`{"afterSeq":0}`)
	if m := nextMsg(t, resp.Body); m.Seq != 1 || !m.Replay {
		t.Fatalf("afterSeq=0 应从 seq=1 补发: %+v", m)
	}
}

func TestWatchRejectsUnservableAfterSeq(t *testing.T) {
	e := startStream(t, 3)
	e.tick(10) // 缓冲只留最近 3 条：8、9、10
	// 超过当前最新序号：客户端指的不是这个实例的进度，必须报错，不能悄悄从别处推。
	expectEndError(t, e.watch(`{"afterSeq":11}`).Body, "out_of_range")
	// 已被淘汰：不能悄悄从最老的保留事件开始，那会掩盖真实缺口。
	expectEndError(t, e.watch(`{"afterSeq":2}`).Body, "out_of_range")
	// 刚好衔接缓冲的最老事件（afterSeq=7 → 从 8 开始）是可以服务的。
	if m := nextMsg(t, e.watch(`{"afterSeq":7}`).Body); m.Seq != 8 {
		t.Fatalf("afterSeq=7 应从 8 开始: %+v", m)
	}
}

func TestWatchEpochMismatchIgnoresAfterSeq(t *testing.T) {
	e := startStream(t, 100)
	e.tick(4)
	// 客户端拿旧实例的进度（afterSeq=5000）来订阅：忽略它，从本实例保留的最早事件开始，由客户端按 epoch 变化计为新实例。
	other := strconv.FormatUint(e.s.State.Epoch%1000+1, 10)
	if other == strconv.FormatUint(e.s.State.Epoch, 10) {
		other = "7"
	}
	resp := e.watch(`{"afterSeq":5000,"epoch":` + other + `}`)
	if m := nextMsg(t, resp.Body); m.Seq != 1 || m.Epoch != e.s.State.Epoch {
		t.Fatalf("epoch 不符应从 seq=1 开始并带本实例 epoch: %+v", m)
	}
}

func TestDropStreamsAbortsWithoutEndFrame(t *testing.T) {
	e := startStream(t, 100)
	a, b := e.watch(`{}`), e.watch(`{}`)
	e.waitSubs(2)
	resp, err := e.request(DropStreamsPath, "application/json", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Dropped int }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Dropped != 2 {
		t.Fatalf("应报告中断了 2 条流: %+v %v", out, err)
	}
	for i, r := range []io.Reader{a.Body, b.Body} {
		f := next(t, r)
		if f.err == nil || errors.Is(f.err, io.EOF) && f.flag == connectwire.FlagEndStream {
			t.Fatalf("流 %d 应是不带结束帧的异常中断，得到 %+v", i, f)
		}
	}
	e.waitSubs(0)
	// 中断之后可以带 afterSeq 重新订阅并继续收事件。
	e.tick(1)
	c := e.watch(`{"afterSeq":0}`)
	if m := nextMsg(t, c.Body); m.Seq != 1 {
		t.Fatalf("%+v", m)
	}
}

func TestShutdownSendsUnavailableEndFrame(t *testing.T) {
	e := startStream(t, 100)
	resp := e.watch(`{}`)
	e.waitSubs(1)
	e.cancel()
	expectEndError(t, resp.Body, "unavailable")
}

func TestStreamEndpointsShareTheGuards(t *testing.T) {
	e := startStream(t, 100)
	body := connectwire.Encode(connectwire.FlagData, []byte(`{}`))
	for _, path := range []string{WatchEventsPath, DropStreamsPath} {
		cases := map[string]struct {
			opt  reqOpt
			want int
		}{
			"无 Authorization": {func(r *http.Request) { r.Header.Del("Authorization") }, 401},
			"错误 Token":        {func(r *http.Request) { r.Header.Set("Authorization", "Bearer 00") }, 401},
			"带 Origin":        {func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }, 403},
			"错误 Host":         {func(r *http.Request) { r.Host = "localhost:1" }, 403},
		}
		for name, c := range cases {
			resp, err := e.request(path, "application/connect+json", body, c.opt)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != c.want {
				t.Errorf("%s %s: HTTP %d，应为 %d", path, name, resp.StatusCode, c.want)
			}
		}
	}
	if e.s.DropStreams() != 0 {
		t.Error("被拒绝的请求不应建立任何流")
	}
}

func TestWatchRejectsMalformedRequests(t *testing.T) {
	e := startStream(t, 100)
	ok := connectwire.Encode(connectwire.FlagData, []byte(`{}`))
	cases := map[string]struct {
		ct   string
		body []byte
		want int
	}{
		"裸 JSON 请求体（没有分帧）": {"application/connect+json", []byte(`{}`), 400},
		"空请求体":             {"application/connect+json", nil, 400},
		"Content-Type 是一元": {"application/json", ok, 415},
		"未知字段":             {"application/connect+json", connectwire.Encode(0, []byte(`{"afterseq":1}`)), 400},
		"afterSeq 为负":      {"application/connect+json", connectwire.Encode(0, []byte(`{"afterSeq":-1}`)), 400},
		"afterSeq 超出安全整数":  {"application/connect+json", connectwire.Encode(0, []byte(`{"afterSeq":9007199254740992}`)), 400},
		"请求帧之后有多余内容":       {"application/connect+json", append(append([]byte{}, ok...), 0), 400},
		"JSON 之后有多余内容":     {"application/connect+json", connectwire.Encode(0, []byte(`{} {}`)), 400},
		"压缩的请求帧":           {"application/connect+json", connectwire.Encode(1, []byte(`{}`)), 400},
	}
	for name, c := range cases {
		resp, err := e.request(WatchEventsPath, c.ct, c.body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != c.want {
			b, _ := io.ReadAll(resp.Body)
			t.Errorf("%s: HTTP %d（%s），应为 %d", name, resp.StatusCode, strings.TrimSpace(string(b)), c.want)
		}
	}
	resp, err := e.request(WatchEventsPath, "application/connect+json", ok, func(r *http.Request) { r.Method = http.MethodGet })
	if err != nil || resp.StatusCode != 405 {
		t.Errorf("GET 应是 405: %v %v", resp, err)
	}
}

func TestRingWindowAndTrim(t *testing.T) {
	r := newRing(3)
	for i := 0; i < 10; i++ {
		r.append(int64(i))
	}
	if o, l := r.bounds(); o != 8 || l != 10 {
		t.Fatalf("bounds=(%d,%d)，应为 (8,10)", o, l)
	}
	if _, _, err := r.from(7); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(7) 应报已淘汰: %v", err)
	}
	evs, _, err := r.from(9)
	if err != nil || len(evs) != 2 || evs[0].seq != 9 || evs[1].seq != 10 {
		t.Fatalf("from(9)=%v %v", evs, err)
	}
	if evs, _, err := r.from(11); err != nil || len(evs) != 0 {
		t.Fatalf("from(最新+1) 应为空且不报错: %v %v", evs, err)
	}
	for i := 0; i < 100; i++ { // 摊销裁剪不能让窗口漂移
		r.append(0)
	}
	if o, l := r.bounds(); l != 110 || o != 108 {
		t.Fatalf("bounds=(%d,%d)，应为 (108,110)", o, l)
	}
}

func TestParseWatchRequestStrict(t *testing.T) {
	good := map[string][2]*uint64{`{}`: {nil, nil}, `{"afterSeq":0}`: {u(0), nil}, `{"epoch":7,"afterSeq":3}`: {u(3), u(7)}, ` {"afterSeq" : 9007199254740991} `: {u(1<<53 - 1), nil}}
	for in, want := range good {
		got, err := parseWatchRequest([]byte(in))
		if err != nil || !eq(got.AfterSeq, want[0]) || !eq(got.Epoch, want[1]) {
			t.Errorf("%q: %+v %v", in, got, err)
		}
	}
	for _, in := range []string{``, `[]`, `null`, `1`, `{"afterseq":1}`, `{"AfterSeq":1}`, `{"afterSeq":1,"afterSeq":2}`, `{"afterSeq":-1}`, `{"afterSeq":1.0}`,
		`{"afterSeq":1e3}`, `{"afterSeq":"1"}`, `{"afterSeq":null}`, `{"afterSeq":9007199254740992}`, `{"x":1}`, `{} {}`, `{}}`, `{"afterSeq":1`} {
		if _, err := parseWatchRequest([]byte(in)); err == nil {
			t.Errorf("%q 应被拒绝", in)
		}
	}
}

func u(v uint64) *uint64 { return &v }

func eq(a, b *uint64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// 序号从 1 开始：from(0) 在空缓冲上不能因切片下标为负而 panic，在有数据的缓冲上与 from(1) 等价。
func TestRingFromZeroIsSafe(t *testing.T) {
	r := newRing(3)
	if evs, _, err := r.from(0); err != nil || len(evs) != 0 {
		t.Fatalf("空缓冲 from(0) 应为空且不报错: %v %v", evs, err)
	}
	r.append(1)
	r.append(2)
	evs, _, err := r.from(0)
	if err != nil || len(evs) != 2 || evs[0].seq != 1 {
		t.Fatalf("from(0) 应等价于 from(1): %v %v", evs, err)
	}
	for i := 0; i < 5; i++ {
		r.append(3)
	}
	if _, _, err := r.from(0); !errors.Is(err, errTrimmed) {
		t.Fatalf("起点已被淘汰时 from(0) 应报已淘汰: %v", err)
	}
}

// 经命令行入口 Run 传入的 --interval / --ring-size 必须真的生效（Run 曾解析并校验了它们，却调用无参 New()，两个参数被丢掉）。
func TestRunHonorsIntervalAndRingSizeFlags(t *testing.T) {
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		done <- Run([]string{"--state-dir", dir, "--interval", "50ms", "--ring-size", "3", "--max-lifetime", "3s"}, io.Discard)
	}()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Errorf("Run 退出: %v", err)
		}
	})
	var st apistate.State
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		if st, err = apistate.Read(dir); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("状态文件迟迟未出现")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e := &streamEnv{t: t, s: &Server{State: st}}
	resp := e.watch(`{}`)
	// 默认间隔是 1s：6 条事件要 6 秒；50ms 的话不到 1 秒。用总时限判断，而不是依赖单条的 5 秒超时。
	begin := time.Now()
	for want := uint64(1); want <= 6; want++ {
		_ = nextMsg(t, resp.Body)
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("--interval 50ms 下收 6 条事件用了 %v，说明间隔没有生效", took)
	}
	// ring-size=3：序号 1 早已被淘汰，从头续推必须报 out_of_range；默认 65536 的缓冲里它还在，会正常补发。
	expectEndError(t, e.watch(`{"epoch":`+strconv.FormatUint(st.Epoch, 10)+`,"afterSeq":0}`).Body, "out_of_range")
}
