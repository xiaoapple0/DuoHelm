package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// ---- 假内核：WatchEvents ----

func (f *fakeKernel) WatchEvents(ctx context.Context, r *connect.Request[kernelv1.WatchEventsRequest], s *connect.ServerStream[kernelv1.WatchEventsResponse]) error {
	if err := f.record(r.Msg); err != nil {
		return err
	}
	if f.watch == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("测试没有配置事件流"))
	}
	return f.watch(ctx, r.Msg, func(m *kernelv1.WatchEventsResponse) error { return s.Send(m) })
}

// blockUntilGone 让流保持打开，直到客户端断开（ctx 被取消）。
func blockUntilGone(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func evResp(e *kernelv1.Event) *kernelv1.WatchEventsResponse {
	return &kernelv1.WatchEventsResponse{Event: e}
}

func pluginEv(seq int64, name string, from, to kernelv1.PluginState, reason string) *kernelv1.WatchEventsResponse {
	return evResp(&kernelv1.Event{Seq: seq, TsNs: testNow.UnixNano(), Topic: "plugin.state", Payload: &kernelv1.Event_PluginStateChanged{
		PluginStateChanged: &kernelv1.PluginStateChanged{Name: name, PluginId: "id-" + name, From: from, To: to, Reason: reason}}})
}

func heartbeatEv(seq int64) *kernelv1.WatchEventsResponse {
	return evResp(&kernelv1.Event{Seq: seq, TsNs: testNow.UnixNano(), Topic: "kernel.heartbeat", Payload: &kernelv1.Event_Heartbeat{Heartbeat: &kernelv1.Heartbeat{}}})
}

// ---- 可手动推进的假时钟（看门狗用） ----

type stepClock struct {
	mu     sync.Mutex
	t      time.Time
	timers []*stepTimer
	armed  chan struct{}
}

func newStepClock() *stepClock {
	return &stepClock{t: testNow, armed: make(chan struct{}, 64)}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stepClock) NewTimer(at time.Time) client.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := &stepTimer{c: c, at: at, ch: make(chan time.Time, 1)}
	if !at.After(c.t) {
		st.fired = true
		st.ch <- c.t
	}
	c.timers = append(c.timers, st)
	select {
	case c.armed <- struct{}{}:
	default:
	}
	return st
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	for _, st := range c.timers {
		if !st.fired && !st.stopped && !st.at.After(c.t) {
			st.fired = true
			st.ch <- c.t
		}
	}
}

// waitActive 等到有 n 个未到点也未停止的定时器（用创建信号唤醒，超时只防止测试永远挂住）。
func (c *stepClock) waitActive(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		c.mu.Lock()
		active := 0
		for _, st := range c.timers {
			if !st.fired && !st.stopped {
				active++
			}
		}
		c.mu.Unlock()
		if active == n {
			return
		}
		select {
		case <-c.armed:
		case <-time.After(5 * time.Millisecond):
		case <-deadline:
			t.Fatalf("活跃定时器 %d，期望 %d", active, n)
		}
	}
}

type stepTimer struct {
	c       *stepClock
	at      time.Time
	ch      chan time.Time
	fired   bool
	stopped bool
}

func (s *stepTimer) C() <-chan time.Time { return s.ch }
func (s *stepTimer) Stop() bool {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	was := !s.fired && !s.stopped
	s.stopped = true
	return was
}

// ---- 异步运行 events ----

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

type running struct {
	out, errb *syncBuf
	cancel    context.CancelFunc
	done      chan error
}

func startCLI(t *testing.T, clock client.Clock, args ...string) *running {
	t.Helper()
	r := &running{out: &syncBuf{}, errb: &syncBuf{}, done: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-r.done:
			_ = err // 退出原因由用例自己经 wait 检查
		case <-time.After(10 * time.Second):
			t.Error("命令没有在取消后退出")
		}
	})
	go func() {
		r.done <- Execute(ctx, args, Env{Stdout: r.out, Stderr: r.errb, Version: "dev", Clock: clock})
	}()
	return r
}

func (r *running) waitOutput(t *testing.T, sub string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(r.out.String(), sub) {
		select {
		case <-time.After(5 * time.Millisecond):
		case err := <-r.done:
			t.Fatalf("命令提前退出 err=%v，stdout=%q，期望出现 %q", err, r.out.String(), sub)
		case <-deadline:
			t.Fatalf("等不到输出 %q，stdout=%q", sub, r.out.String())
		}
	}
}

// wait 等命令退出并检查 Token 没有泄露，返回错误。
func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err // 留给 Cleanup
		for name, s := range map[string]string{"stdout": r.out.String(), "stderr": r.errb.String(), "error": errString(err)} {
			if strings.Contains(s, testToken) {
				t.Errorf("%s 含 Token", name)
			}
		}
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("命令没有退出")
		return nil
	}
}

// ---- 用例 ----

func TestEventsStreamsAndExitsZeroOnCtrlC(t *testing.T) {
	dir, fk := stateDir(t)
	fk.watch = func(ctx context.Context, _ *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error {
		for _, m := range []*kernelv1.WatchEventsResponse{
			pluginEv(1, "echo", kernelv1.PluginState_PLUGIN_STATE_STARTING, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, ""),
			heartbeatEv(2),
			evResp(&kernelv1.Event{Seq: 3, TsNs: testNow.UnixNano(), Topic: "scheduler.run.finished", Payload: &kernelv1.Event_TaskRun{
				TaskRun: &kernelv1.TaskRunEvent{TaskId: "t1", RunId: "r1", Status: "skipped", Reason: "gate_denied: halted", ScheduledForNs: testNow.UnixNano()}}}),
			evResp(&kernelv1.Event{Seq: 4, TsNs: testNow.UnixNano(), Topic: "kernel.halt", Payload: &kernelv1.Event_HaltChanged{
				HaltChanged: &kernelv1.HaltChanged{Halt: haltedState}}}),
			evResp(&kernelv1.Event{Seq: 5, TsNs: testNow.UnixNano(), Topic: "kernel.halt", Payload: &kernelv1.Event_HaltChanged{
				HaltChanged: &kernelv1.HaltChanged{Halt: &kernelv1.HaltState{}}}}),
			evResp(&kernelv1.Event{Seq: 6, TsNs: testNow.UnixNano(), Topic: "kernel.events", Payload: &kernelv1.Event_EventsDropped{
				EventsDropped: &kernelv1.EventsDropped{Dropped: 17}}}),
			evResp(&kernelv1.Event{Seq: 7, TsNs: testNow.UnixNano(), Topic: "future.thing"}), // 旧客户端不认识的新类型：payload 未设置
			pluginEv(8, "echo", kernelv1.PluginState_PLUGIN_STATE_ACTIVE, kernelv1.PluginState_PLUGIN_STATE_PAUSED, "手动暂停"),
		} {
			if err := send(m); err != nil {
				return err
			}
		}
		return blockUntilGone(ctx)
	}
	r := startCLI(t, newStepClock(), "--data-dir", dir, "events", "--topic", "plugin", "--topic", "kernel.halt")
	r.waitOutput(t, "手动暂停")
	r.cancel() // Ctrl+C
	if err := r.wait(t); err != nil || ExitCode(err) != 0 {
		t.Fatalf("Ctrl+C 应退出码 0，err=%v", err)
	}
	out := r.out.String()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 6 { // 8 条里去掉 Heartbeat 与未知类型
		t.Fatalf("应输出 6 行，实际 %d:\n%s", len(lines), out)
	}
	for i, want := range []string{
		"#1  plugin.state  插件 echo（id-echo）：starting → active",
		"#3  scheduler.run.finished  任务 t1 运行 r1：skipped",
		"#4  kernel.halt  !!! 已急停 !!!，原因：维护窗口，发起方：cli",
		"#5  kernel.halt  急停已解除",
		"丢弃了 17 条事件",
		"#8  plugin.state  插件 echo（id-echo）：active → paused，原因：手动暂停",
	} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("第 %d 行缺 %q: %q", i+1, want, lines[i])
		}
	}
	if strings.Contains(out, "heartbeat") || strings.Contains(out, "future.thing") || strings.Contains(out, "未知事件") {
		t.Errorf("Heartbeat 与未知类型不应输出:\n%s", out)
	}
	reqs := fk.requests()
	if len(reqs) != 1 || strings.Join(reqs[0].(*kernelv1.WatchEventsRequest).GetTopicPrefixes(), ",") != "plugin,kernel.halt" {
		t.Errorf("订阅请求 = %v", reqs)
	}
	assertCLIHeaders(t, fk)
}

func TestEventsDefaultsToAllTopics(t *testing.T) {
	dir, fk := stateDir(t)
	fk.watch = func(ctx context.Context, _ *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error {
		if err := send(pluginEv(1, "echo", 0, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, "")); err != nil {
			return err
		}
		return blockUntilGone(ctx)
	}
	r := startCLI(t, newStepClock(), "--data-dir", dir, "events")
	r.waitOutput(t, "插件 echo")
	r.cancel()
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	if got := fk.requests()[0].(*kernelv1.WatchEventsRequest).GetTopicPrefixes(); len(got) != 0 {
		t.Errorf("不写 --topic 应订阅全部（空前缀列表），实际 %v", got)
	}
}

func TestEventsJSONLines(t *testing.T) {
	dir, fk := stateDir(t)
	fk.watch = func(ctx context.Context, _ *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error {
		for _, m := range []*kernelv1.WatchEventsResponse{
			pluginEv(1, "echo", kernelv1.PluginState_PLUGIN_STATE_STARTING, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, "含\n换行与\"引号"),
			heartbeatEv(2),
			evResp(&kernelv1.Event{Seq: 3, TsNs: testNow.UnixNano(), Topic: "kernel.events", Payload: &kernelv1.Event_EventsDropped{
				EventsDropped: &kernelv1.EventsDropped{Dropped: 5}}}),
			pluginEv(4, "echo", kernelv1.PluginState_PLUGIN_STATE_ACTIVE, kernelv1.PluginState_PLUGIN_STATE_OFF, ""),
		} {
			if err := send(m); err != nil {
				return err
			}
		}
		return blockUntilGone(ctx)
	}
	r := startCLI(t, newStepClock(), "--data-dir", dir, "--json", "events")
	r.waitOutput(t, `"seq":"4"`)
	r.cancel()
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(strings.NewReader(r.out.String()))
	var seqs []string
	var dropped bool
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("每行必须是完整 JSON: %q: %v", sc.Text(), err)
		}
		seqs = append(seqs, m["seq"].(string))
		if _, ok := m["events_dropped"]; ok {
			dropped = true
		}
		if _, ok := m["heartbeat"]; ok {
			t.Errorf("Heartbeat 不应输出: %q", sc.Text())
		}
		if m["seq"] == "1" && !strings.Contains(sc.Text(), `含\n换行与\"引号`) {
			t.Errorf("换行必须被 JSON 转义成一行: %q", sc.Text())
		}
	}
	if strings.Join(seqs, ",") != "1,3,4" || !dropped {
		t.Errorf("seq = %v dropped=%v（EventsDropped 在 JSON 模式也是流里的一行）", seqs, dropped)
	}
	if strings.Contains(r.out.String(), "丢弃") {
		t.Errorf("JSON 模式 stdout 只能有 JSON Lines: %q", r.out.String())
	}
}

func TestEventsEscapesServerText(t *testing.T) {
	dir, fk := stateDir(t)
	fk.watch = func(ctx context.Context, _ *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error {
		if err := send(pluginEv(1, "a\x1b[2Jb", 0, kernelv1.PluginState_PLUGIN_STATE_FAILED, "x\ny\r\u202ez")); err != nil {
			return err
		}
		return blockUntilGone(ctx)
	}
	r := startCLI(t, newStepClock(), "--data-dir", dir, "events")
	r.waitOutput(t, "failed")
	r.cancel()
	if err := r.wait(t); err != nil {
		t.Fatal(err)
	}
	out := r.out.String()
	if strings.Count(out, "\n") != 1 || strings.ContainsAny(out, "\x1b\r\u202e") {
		t.Errorf("一事件必须一行且不含控制字符: %q", out)
	}
}

// 看门狗：90 秒内没有任何消息（心跳也算消息）→ ErrStreamIdle，退出码 1；期间收到消息则重新计时。
func TestEventsWatchdogIdleTimeout(t *testing.T) {
	dir, fk := stateDir(t)
	proceed := make(chan struct{})
	fk.watch = func(ctx context.Context, _ *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error {
		if err := send(pluginEv(1, "first", 0, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, "")); err != nil {
			return err
		}
		select {
		case <-proceed:
		case <-ctx.Done():
			return nil
		}
		if err := send(pluginEv(2, "second", 0, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, "")); err != nil {
			return err
		}
		return blockUntilGone(ctx)
	}
	clk := newStepClock()
	r := startCLI(t, clk, "--data-dir", dir, "events")
	r.waitOutput(t, "first")
	clk.waitActive(t, 1)

	clk.Advance(client.StreamIdleTimeout - time.Second) // 89 秒：还没超时
	proceed <- struct{}{}
	r.waitOutput(t, "second") // 在 89 秒收到消息 → 重新计时
	clk.Advance(time.Second)  // 原定时器到点，复核后发现有新消息，重新计时
	clk.waitActive(t, 1)
	select {
	case err := <-r.done:
		t.Fatalf("期间收到过消息，不应超时退出: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	clk.Advance(client.StreamIdleTimeout) // 之后再没有任何消息 → 超时
	err := r.wait(t)
	if !errors.Is(err, client.ErrStreamIdle) || ExitCode(err) != 1 {
		t.Fatalf("err = %v 退出码 %d，期望 ErrStreamIdle / 1", err, ExitCode(err))
	}
	if !strings.Contains(err.Error(), "不会自动重连") {
		t.Errorf("错误应说明不自动重连: %v", err)
	}
}

// 流以错误结束（连接断开）与内核正常关闭流，都是退出码 1 并写明原因。
func TestEventsDisconnectExitCodes(t *testing.T) {
	cases := map[string]struct {
		end  error
		want string
	}{
		"内核错误中断": {connect.NewError(connect.CodeUnavailable, errors.New("内核关闭中")), "事件流中断"},
		"内核正常关闭": {nil, "内核关闭了事件流"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir, fk := stateDir(t)
			fk.watch = func(_ context.Context, _ *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error {
				if err := send(pluginEv(1, "echo", 0, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, "")); err != nil {
					return err
				}
				return c.end
			}
			r := startCLI(t, newStepClock(), "--data-dir", dir, "events")
			err := r.wait(t)
			if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "不会自动重连") {
				t.Errorf("err=%v 退出码 %d，期望退出码 1 且含 %q", err, ExitCode(err), c.want)
			}
			if !strings.Contains(r.out.String(), "插件 echo") {
				t.Errorf("断开前的事件应已输出: %q", r.out.String())
			}
		})
	}
}

// 服务端连接被直接关掉（没有 Connect 错误帧）同样是退出码 1。
func TestEventsConnectionDropped(t *testing.T) {
	dir, fk := stateDir(t)
	fk.watch = func(ctx context.Context, _ *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error {
		if err := send(pluginEv(1, "echo", 0, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, "")); err != nil {
			return err
		}
		panic(http.ErrAbortHandler) // 让 net/http 直接中断连接，不写正常的流结束帧
	}
	r := startCLI(t, newStepClock(), "--data-dir", dir, "events")
	err := r.wait(t)
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("err=%v 退出码 %d，期望退出码 1", err, ExitCode(err))
	}
}

func TestEventsRPCErrors(t *testing.T) {
	dir, fk := stateDir(t)
	fk.rpcErr = connect.NewError(connect.CodeInvalidArgument, errors.New("topic 前缀非法"))
	r := exec(t, Env{Clock: newStepClock()}, "--data-dir", dir, "events", "--topic", "Bad Topic")
	if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "topic 前缀非法") {
		t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}

	fk.rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("nope"))
	if r := exec(t, Env{Clock: newStepClock()}, "--data-dir", dir, "events"); r.code != 3 || r.stdout != "" {
		t.Errorf("鉴权失败: code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}

	if r := exec(t, Env{Clock: newStepClock()}, "--data-dir", t.TempDir(), "events"); r.code != 3 || r.stdout != "" {
		t.Errorf("内核未运行: code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
}

func TestEventsUsageErrors(t *testing.T) {
	dir, fk := stateDir(t)
	for _, args := range [][]string{
		{"--data-dir", dir, "events", "extra"},
		{"--data-dir", dir, "events", "--topic", ""},
		{"--data-dir", dir, "events", "--topic", "plugin", "--topic", "  "},
		{"--data-dir", dir, "events", "--bogus"},
		{"--data-dir", " ", "events"},
	} {
		r := exec(t, Env{Clock: newStepClock()}, args...)
		if r.code != 2 || r.stdout != "" {
			t.Errorf("%v: code=%d stdout=%q", args, r.code, r.stdout)
		}
	}
	if n := len(fk.requests()); n != 0 {
		t.Errorf("用法错误不应发请求，实际 %d 个", n)
	}
}
