package api

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// 规则与事件总线的 Topic 命名一致（kernel/internal/eventbus 的 validTopic）；api 不能导入它，所以用同一批用例锁定口径。
func TestValidTopicPrefix(t *testing.T) {
	bad := []string{
		".", "a.", ".a", "a..b", "A", "Scheduler.run", "a b", " a", "a ", "a-b", "a.b-c",
		"1a", "a.1b", "_a", "a._b", "中文", "a.中", "a\x00", "a/b", "a\n", "a\tb", "plugin.", "..",
	}
	for _, s := range bad {
		if validTopicPrefix(s) {
			t.Errorf("validTopicPrefix(%q) = true，期望 false", s)
		}
	}
	good := []string{"", "a", "a.b", "scheduler.run.finished", "a_b.c1.d_2", "plugin.state", "plugin", "kernel"}
	for _, s := range good {
		if !validTopicPrefix(s) {
			t.Errorf("validTopicPrefix(%q) = false，期望 true", s)
		}
	}
}

// 契约固定的两个常量：心跳 30 秒一次（客户端 90 秒无消息才判定断线），订阅缓冲 256。
func TestEventConstants(t *testing.T) {
	if HeartbeatInterval != 30*time.Second {
		t.Errorf("HeartbeatInterval = %v，契约为 30 秒", HeartbeatInterval)
	}
	if EventBufferSize != 256 {
		t.Errorf("EventBufferSize = %d，契约为 256", EventBufferSize)
	}
}

func TestTopicMatches(t *testing.T) {
	cases := []struct {
		prefix, topic string
		want          bool
	}{
		{"", "plugin.state", true},
		{"", "x", true},
		{"plugin", "plugin.state", true},
		{"plugin.state", "plugin.state", true},
		{"plugin", "plugin", true},
		{"plugin", "plugins.x", false}, // 只在 '.' 边界上匹配
		{"plugin", "pluginx", false},
		{"plugin.st", "plugin.state", false},
		{"plugin.state", "plugin", false}, // 前缀比 Topic 长
		{"scheduler.run", "scheduler.run.finished", true},
		{"scheduler.run.fin", "scheduler.run.finished", false},
		{"scheduler", "schedulerx.a", false},
		{"kernel.halt", "kernel.halt", true},
		{"kernel", "kernel.halt", true},
	}
	for _, c := range cases {
		if got := topicMatches(c.prefix, c.topic); got != c.want {
			t.Errorf("topicMatches(%q, %q) = %v，期望 %v", c.prefix, c.topic, got, c.want)
		}
	}
	if !matchesAny(nil, "a.b") || !matchesAny([]string{}, "a.b") {
		t.Error("前缀列表为空应匹配全部")
	}
	if !matchesAny([]string{"x", ""}, "a.b") {
		t.Error("列表里含空串应匹配全部")
	}
	if matchesAny([]string{"x", "y"}, "a.b") {
		t.Error("没有任何前缀匹配时不应匹配")
	}
}

// watch 是一条测试里的 WatchEvents 流。服务端到第一条消息（事件或心跳）才发响应头，所以客户端的 WatchEvents 调用
// 在那之前不会返回：这里在 goroutine 里发起调用，订阅创建后即可往事件源推送，第一次读取时才取得流。
type watch struct {
	t      *testing.T
	sub    *fakeSub
	cancel context.CancelFunc
	res    chan watchResult
	st     *connect.ServerStreamForClient[kernelv1.WatchEventsResponse]
}

type watchResult struct {
	st  *connect.ServerStreamForClient[kernelv1.WatchEventsResponse]
	err error
}

// openWatch 发起一条 WatchEvents 流并等到服务端完成订阅与心跳定时器的创建。
func (e *env) openWatch(t *testing.T, h2c bool, prefixes ...string) *watch {
	t.Helper()
	timersBefore := e.clock.createdTimers()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := e.clientWith(httpClient(h2c, e.authHeader("cli")))
	w := &watch{t: t, cancel: cancel, res: make(chan watchResult, 1)}
	go func() {
		st, err := c.WatchEvents(ctx, connect.NewRequest(&kernelv1.WatchEventsRequest{TopicPrefixes: prefixes}))
		w.res <- watchResult{st, err}
	}()
	w.sub = e.ev.next(t)
	e.clock.waitCreatedTimers(t, timersBefore+1) // 订阅之后紧接着创建心跳定时器：等它就绪，Advance 才有确定的结果
	return w
}

// stream 返回客户端流；第一次调用会等到服务端发出第一条消息。
func (w *watch) stream() *connect.ServerStreamForClient[kernelv1.WatchEventsResponse] {
	w.t.Helper()
	if w.st == nil {
		select {
		case r := <-w.res:
			if r.err != nil {
				w.t.Fatalf("WatchEvents: %v", r.err)
			}
			w.st = r.st
			w.t.Cleanup(func() { _ = r.st.Close() })
		case <-time.After(10 * time.Second):
			w.t.Fatal("等不到服务端的第一条消息")
		}
	}
	return w.st
}

func (w *watch) recv() *kernelv1.Event {
	w.t.Helper()
	st := w.stream()
	if !st.Receive() {
		w.t.Fatalf("流提前结束: %v", st.Err())
	}
	return st.Msg().GetEvent()
}

// expectEnd 断言流已正常结束（没有错误，也没有多余的消息）。
func (w *watch) expectEnd() {
	w.t.Helper()
	st := w.stream()
	for st.Receive() {
		w.t.Fatalf("流应已结束，却又收到 %v", st.Msg())
	}
	if err := st.Err(); err != nil {
		w.t.Fatalf("流应正常结束，实际 err = %v", err)
	}
}

func pluginEv(ts int64, name string, from, to PluginState) SourceEvent {
	return SourceEvent{Topic: TopicPluginState, TsNs: ts, Payload: PluginStateEvent{Name: name, PluginID: "com.example." + name, From: from, To: to, Reason: "原因-" + name}}
}

func runEv(topic string, ts int64, task, status string) SourceEvent {
	return SourceEvent{Topic: topic, TsNs: ts, Payload: TaskRunEvent{TaskID: task, RunID: "run-" + task, Status: status, Reason: "r", ScheduledForNs: ts - 1}}
}

func TestWatchEventsInvalidPrefixRejectedBeforeSubscribe(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	bad := [][]string{
		{"plugin."}, {".plugin"}, {"Plugin"}, {"a..b"}, {"a b"}, {"plugin", "bad prefix"}, {"1a"}, {"a-b"}, {"中文"}, {"a\n"}, {"."},
		{"ok", "ok.two", "BAD"},
	}
	for _, prefixes := range bad {
		// 有界等待：校验被绕过时流会一直没有第一条消息，用超时把它变成明确的失败而不是挂住。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		st, err := c.WatchEvents(ctx, connect.NewRequest(&kernelv1.WatchEventsRequest{TopicPrefixes: prefixes}))
		if err == nil {
			for st.Receive() {
			}
			err = st.Err()
			_ = st.Close()
		}
		cancel()
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%q: err = %v，期望 CodeInvalidArgument", prefixes, err)
		}
		if err != nil && (strings.Contains(err.Error(), "bad prefix") || strings.Contains(err.Error(), "BAD")) {
			t.Errorf("%q: 错误信息不应回显客户端传来的前缀: %v", prefixes, err)
		}
	}
	if n := e.ev.subscribed(); n != 0 {
		t.Fatalf("非法前缀不得触达事件源，实际订阅 %d 次", n)
	}
	if n := e.clock.activeTimers(); n != 0 {
		t.Fatalf("非法前缀不得创建定时器，实际 %d 个", n)
	}
}

// 空前缀列表、含空串、合法前缀都被接受。
func TestWatchEventsAcceptsValidPrefixes(t *testing.T) {
	e := newEnv(t, nil)
	for _, prefixes := range [][]string{nil, {""}, {"plugin"}, {"plugin.state", "scheduler.run", "kernel"}} {
		w := e.openWatch(t, false, prefixes...)
		w.sub.push(pluginEv(5, "a", PluginOff, PluginStarting))
		if ev := w.recv(); ev.GetSeq() != 1 || ev.GetPluginStateChanged() == nil {
			t.Fatalf("%q: 合法前缀应被接受并收到事件: %v", prefixes, ev)
		}
		w.cancel()
		select {
		case <-w.sub.closedCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("%q: 客户端取消后订阅应被 Close", prefixes)
		}
	}
}

func TestWatchEventsMapsKnownEvents(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false)

	w.sub.push(pluginEv(101, "alpha", PluginStarting, PluginActive))
	w.sub.push(runEv("scheduler.run.finished", 102, "t1", "succeeded"))
	w.sub.push(runEv("scheduler.run.skipped", 103, "t2", "skipped"))
	w.sub.push(SourceEvent{Topic: TopicHalt, TsNs: 104, Payload: HaltState{Halted: true, SinceNs: 99, Reason: "手动", ByClient: "cli"}})

	ev := w.recv()
	pc := ev.GetPluginStateChanged()
	if ev.GetSeq() != 1 || ev.GetTsNs() != 101 || ev.GetTopic() != "plugin.state" || pc == nil ||
		pc.GetName() != "alpha" || pc.GetPluginId() != "com.example.alpha" || pc.GetFrom() != kernelv1.PluginState_PLUGIN_STATE_STARTING ||
		pc.GetTo() != kernelv1.PluginState_PLUGIN_STATE_ACTIVE || pc.GetReason() != "原因-alpha" {
		t.Errorf("plugin.state 映射不符: %v", ev)
	}
	ev = w.recv()
	tr := ev.GetTaskRun()
	if ev.GetSeq() != 2 || ev.GetTsNs() != 102 || ev.GetTopic() != "scheduler.run.finished" || tr == nil ||
		tr.GetTaskId() != "t1" || tr.GetRunId() != "run-t1" || tr.GetStatus() != "succeeded" || tr.GetReason() != "r" || tr.GetScheduledForNs() != 101 {
		t.Errorf("scheduler.run.finished 映射不符: %v", ev)
	}
	ev = w.recv()
	if ev.GetSeq() != 3 || ev.GetTopic() != "scheduler.run.skipped" || ev.GetTaskRun().GetStatus() != "skipped" {
		t.Errorf("scheduler.run.skipped 映射不符: %v", ev)
	}
	ev = w.recv()
	h := ev.GetHaltChanged().GetHalt()
	if ev.GetSeq() != 4 || ev.GetTopic() != "kernel.halt" || h == nil || !h.GetHalted() || h.GetSinceNs() != 99 || h.GetReason() != "手动" || h.GetByClient() != "cli" {
		t.Errorf("kernel.halt 映射不符: %v", ev)
	}
}

// 不认识的 Topic 静默忽略；Payload 类型不符的事件丢弃并记日志，且都不占用 seq、不中断流。
func TestWatchEventsIgnoresUnknownAndMismatchedPayload(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false)

	w.sub.push(SourceEvent{Topic: "audit.append", TsNs: 1, Payload: "whatever"})
	w.sub.push(SourceEvent{Topic: "plugins.x", TsNs: 2, Payload: PluginStateEvent{}})
	w.sub.push(SourceEvent{Topic: TopicRunPrefix, TsNs: 3, Payload: TaskRunEvent{TaskID: "t"}}) // 恰为前缀本身，不是 scheduler.run.* 下的 Topic
	w.sub.push(SourceEvent{Topic: TopicPluginState, TsNs: 4, Payload: "不是 PluginStateEvent"})
	w.sub.push(SourceEvent{Topic: TopicPluginState, TsNs: 5, Payload: &PluginStateEvent{}}) // 指针也算类型不符
	w.sub.push(SourceEvent{Topic: TopicHalt, TsNs: 6, Payload: nil})
	w.sub.push(SourceEvent{Topic: "scheduler.run.finished", TsNs: 7, Payload: HaltState{}})
	w.sub.push(pluginEv(8, "beta", PluginActive, PluginFailed))

	ev := w.recv()
	if ev.GetSeq() != 1 || ev.GetTsNs() != 8 || ev.GetPluginStateChanged().GetName() != "beta" {
		t.Fatalf("被忽略的事件不应占用 seq，期望第一条是 beta（seq=1），实际 %v", ev)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "Payload 类型不符") {
		t.Errorf("类型不符的事件应记日志: %s", logs)
	}
	w.sub.Close()
	w.expectEnd()
	if !strings.Contains(e.logs.String(), "count=4") {
		t.Errorf("流结束时应记录丢弃的类型不符事件总数（4 条）: %s", e.logs.String())
	}
}

// 不认识的插件状态映射为 UNSPECIFIED（与 ListPlugins 同口径），事件仍然转发并记日志。
func TestWatchEventsUnknownPluginState(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false)
	w.sub.push(pluginEv(1, "a", "weird", PluginActive))
	ev := w.recv()
	pc := ev.GetPluginStateChanged()
	if pc.GetFrom() != kernelv1.PluginState_PLUGIN_STATE_UNSPECIFIED || pc.GetTo() != kernelv1.PluginState_PLUGIN_STATE_ACTIVE {
		t.Errorf("状态映射不符: %v", pc)
	}
	if !strings.Contains(e.logs.String(), "插件或网关状态不认识") {
		t.Errorf("应记错误日志: %s", e.logs.String())
	}
}

func TestWatchEventsPrefixFiltering(t *testing.T) {
	cases := []struct {
		name     string
		prefixes []string
		want     []string // 期望收到的 Topic，按序
	}{
		{"空列表收到全部", nil, []string{"plugin.state", "scheduler.run.finished", "scheduler.run.started", "kernel.halt"}},
		{"含空串收到全部", []string{"scheduler.run.finished", ""}, []string{"plugin.state", "scheduler.run.finished", "scheduler.run.started", "kernel.halt"}},
		{"整段前缀", []string{"plugin"}, []string{"plugin.state"}},
		{"多个前缀", []string{"kernel", "scheduler.run.started"}, []string{"scheduler.run.started", "kernel.halt"}},
		{"中间前缀", []string{"scheduler"}, []string{"scheduler.run.finished", "scheduler.run.started"}},
		{"完整 Topic", []string{"scheduler.run.finished"}, []string{"scheduler.run.finished"}},
		{"不在 . 边界上不匹配", []string{"scheduler.run.fin"}, nil},
		{"比 Topic 长的前缀不匹配", []string{"plugin.state.extra"}, nil},
		{"复数不匹配", []string{"plugins"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, nil)
			w := e.openWatch(t, false, tc.prefixes...)
			w.sub.push(pluginEv(1, "a", PluginOff, PluginStarting))
			w.sub.push(runEv("scheduler.run.finished", 2, "t", "succeeded"))
			w.sub.push(runEv("scheduler.run.started", 3, "t", "running"))
			w.sub.push(SourceEvent{Topic: TopicHalt, TsNs: 4, Payload: HaltState{Halted: true}})
			w.sub.Close() // 缓冲事件读完后流结束
			var got []string
			var seqs []int64
			st := w.stream()
			for st.Receive() {
				ev := st.Msg().GetEvent()
				got = append(got, ev.GetTopic())
				seqs = append(seqs, ev.GetSeq())
			}
			if err := st.Err(); err != nil {
				t.Fatalf("流应正常结束: %v", err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("收到 %v，期望 %v", got, tc.want)
			}
			for i, s := range seqs {
				if s != int64(i+1) {
					t.Errorf("seq 应连续递增（被过滤的事件不占 seq）: %v", seqs)
					break
				}
			}
		})
	}
}

func TestWatchEventsDroppedNotice(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false)

	w.sub.push(pluginEv(1, "a", PluginOff, PluginStarting))
	if ev := w.recv(); ev.GetSeq() != 1 || ev.GetEventsDropped() != nil {
		t.Fatalf("没有丢弃时不应有 EventsDropped: %v", ev)
	}
	w.sub.dropped.Store(3)
	w.sub.push(pluginEv(2, "a", PluginStarting, PluginActive))
	ev := w.recv() // 先发 EventsDropped，再发触发检测的那条事件
	if ev.GetSeq() != 2 || ev.GetEventsDropped().GetDropped() != 3 || ev.GetTopic() != "" {
		t.Fatalf("应先发 EventsDropped{3} 且占用 seq=2: %v", ev)
	}
	if ev = w.recv(); ev.GetSeq() != 3 || ev.GetPluginStateChanged() == nil {
		t.Fatalf("EventsDropped 之后是触发检测的事件: %v", ev)
	}
	// 计数没有再增长：不重复通知；再增长 2 条时只报增量。
	w.sub.push(pluginEv(3, "a", PluginActive, PluginPaused))
	if ev = w.recv(); ev.GetSeq() != 4 || ev.GetPluginStateChanged() == nil {
		t.Fatalf("没有新增丢弃时不应再发 EventsDropped: %v", ev)
	}
	w.sub.dropped.Store(5)
	w.sub.push(pluginEv(4, "a", PluginPaused, PluginActive))
	ev = w.recv()
	if ev.GetSeq() != 5 || ev.GetEventsDropped().GetDropped() != 2 {
		t.Fatalf("应只报告增量 2: %v", ev)
	}
}

// 被前缀过滤掉的事件也会触发丢弃检测（丢弃发生在过滤之前，无法知道丢的是什么），空闲时由心跳触发检测。
func TestWatchEventsDroppedNoticeWhenFilteredOrIdle(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false, "kernel")
	w.sub.dropped.Store(1)
	w.sub.push(pluginEv(1, "a", PluginOff, PluginStarting)) // 不匹配 kernel，被过滤，但仍触发检测
	ev := w.recv()
	if ev.GetSeq() != 1 || ev.GetEventsDropped().GetDropped() != 1 {
		t.Fatalf("过滤掉的事件也应触发 EventsDropped: %v", ev)
	}

	w.sub.dropped.Store(4) // 之后没有任何事件到达：心跳到点时先报告丢弃，再发心跳
	e.clock.waitActiveTimers(t, 1)
	e.clock.Advance(HeartbeatInterval)
	ev = w.recv()
	if ev.GetSeq() != 2 || ev.GetEventsDropped().GetDropped() != 3 {
		t.Fatalf("心跳到点时应先报告丢弃增量 3: %v", ev)
	}
	if ev = w.recv(); ev.GetSeq() != 3 || ev.GetHeartbeat() == nil {
		t.Fatalf("EventsDropped 之后应是 Heartbeat: %v", ev)
	}
}

func TestWatchEventsHeartbeatWithFakeClock(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false)
	e.clock.waitActiveTimers(t, 1)

	// 未到 30 秒：不发心跳。用一条事件作为“期间什么都没有发生”的证据。
	e.clock.Advance(HeartbeatInterval - time.Second)
	w.sub.push(pluginEv(1, "a", PluginOff, PluginStarting))
	if ev := w.recv(); ev.GetSeq() != 1 || ev.GetHeartbeat() != nil || ev.GetPluginStateChanged() == nil {
		t.Fatalf("29 秒时不应有心跳，下一条应是插件事件: %v", ev)
	}

	e.clock.Advance(time.Second)
	hbTime := e.clock.Now().UnixNano()
	ev := w.recv()
	if ev.GetSeq() != 2 || ev.GetHeartbeat() == nil || ev.GetTsNs() != hbTime || ev.GetTopic() != "" {
		t.Fatalf("到 30 秒应发 Heartbeat（seq=2，ts 取注入时钟）: %v", ev)
	}

	// 心跳之后重新计时：再过 30 秒才有下一条，且心跳与事件共用同一个 seq 序列。
	e.clock.waitActiveTimers(t, 1)
	w.sub.push(pluginEv(2, "a", PluginStarting, PluginActive))
	if ev = w.recv(); ev.GetSeq() != 3 || ev.GetPluginStateChanged() == nil {
		t.Fatalf("心跳之后重新计时，下一条应是插件事件: %v", ev)
	}
	e.clock.Advance(HeartbeatInterval)
	if ev = w.recv(); ev.GetSeq() != 4 || ev.GetHeartbeat() == nil {
		t.Fatalf("第二个 30 秒应再发 Heartbeat: %v", ev)
	}
	// 时钟一次跳过多个间隔也只发一条，不连发。
	e.clock.waitActiveTimers(t, 1)
	e.clock.Advance(10 * HeartbeatInterval)
	if ev = w.recv(); ev.GetSeq() != 5 || ev.GetHeartbeat() == nil {
		t.Fatalf("时钟大步前进应发一条 Heartbeat: %v", ev)
	}
	e.clock.waitActiveTimers(t, 1)
	w.sub.push(pluginEv(3, "a", PluginActive, PluginPaused))
	if ev = w.recv(); ev.GetSeq() != 6 || ev.GetHeartbeat() != nil {
		t.Fatalf("大步前进后不应连发心跳: %v", ev)
	}
}

// 每条流各自维护 seq，各自订阅、各自计时。
func TestWatchEventsStreamsAreIndependent(t *testing.T) {
	e := newEnv(t, nil)
	w1 := e.openWatch(t, false, "plugin")
	w2 := e.openWatch(t, true, "kernel")
	if w1.sub == w2.sub {
		t.Fatal("每条流应有自己的订阅")
	}
	w1.sub.push(pluginEv(1, "a", PluginOff, PluginStarting))
	w1.sub.push(pluginEv(2, "a", PluginStarting, PluginActive))
	w2.sub.push(SourceEvent{Topic: TopicHalt, TsNs: 3, Payload: HaltState{Halted: true}})
	if ev := w1.recv(); ev.GetSeq() != 1 {
		t.Errorf("流 1 第一条 seq = %d", ev.GetSeq())
	}
	if ev := w1.recv(); ev.GetSeq() != 2 {
		t.Errorf("流 1 第二条 seq = %d", ev.GetSeq())
	}
	if ev := w2.recv(); ev.GetSeq() != 1 || ev.GetHaltChanged() == nil {
		t.Errorf("流 2 第一条应是 seq=1 的 halt: %v", ev)
	}
	e.clock.waitActiveTimers(t, 2)
}

// 客户端断开：订阅被 Close、心跳定时器被停止、handler 退出。
func TestWatchEventsClientDisconnectCleansUp(t *testing.T) {
	for _, h2c := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2c=%v", h2c), func(t *testing.T) {
			e := newEnv(t, nil)
			w := e.openWatch(t, h2c)
			w.sub.push(pluginEv(1, "a", PluginOff, PluginStarting))
			w.recv()
			e.clock.waitActiveTimers(t, 1)
			if e.ev.open() != 1 {
				t.Fatalf("流活跃时应有 1 个打开的订阅，实际 %d", e.ev.open())
			}
			w.cancel()
			select {
			case <-w.sub.closedCh:
			case <-time.After(10 * time.Second):
				t.Fatal("客户端断开后订阅应被 Close")
			}
			e.clock.waitActiveTimers(t, 0)
			// handler 已退出：Shutdown 立即成功，且不用等流。
			ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			start := time.Now()
			if err := e.srv.Shutdown(ctx); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("Shutdown 耗时 %v，handler 应已退出", d)
			}
		})
	}
}

// 事件源关闭（总线停机）：缓冲事件读完后流正常结束。
func TestWatchEventsSourceClosedEndsStream(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false)
	w.sub.push(pluginEv(1, "a", PluginOff, PluginStarting))
	w.sub.Close()
	if ev := w.recv(); ev.GetSeq() != 1 {
		t.Fatalf("缓冲事件应先读完: %v", ev)
	}
	w.expectEnd()
	e.clock.waitActiveTimers(t, 0)
}

// 有活跃的真实 WatchEvents 流时 Shutdown 迅速返回（远小于传入的超时），流正常结束，订阅与定时器全部释放。
func TestShutdownWithActiveWatchEventsIsFast(t *testing.T) {
	for _, h2c := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2c=%v", h2c), func(t *testing.T) {
			e := newEnv(t, nil)
			const streams = 3
			var open []*watch
			for i := range streams {
				w := e.openWatch(t, h2c)
				w.sub.push(pluginEv(int64(i+1), "a", PluginOff, PluginStarting))
				w.recv() // 流已建立
				open = append(open, w)
			}
			if got := e.ev.open(); got != streams {
				t.Fatalf("活跃订阅 = %d，期望 %d", got, streams)
			}

			const timeout = 20 * time.Second
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			start := time.Now()
			err := e.srv.Shutdown(ctx)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("Shutdown: %v（耗时 %v）", err, elapsed)
			}
			if elapsed > timeout/4 {
				t.Fatalf("Shutdown 耗时 %v，应远小于传入的超时 %v", elapsed, timeout)
			}
			// Shutdown 返回时 http.Server 已等所有 handler 返回：订阅全部 Close、定时器全部停止。
			if got := e.ev.open(); got != 0 {
				t.Fatalf("Shutdown 返回后仍有 %d 个订阅未 Close（泄漏）", got)
			}
			if got := e.clock.activeTimers(); got != 0 {
				t.Fatalf("Shutdown 返回后仍有 %d 个心跳定时器未停止", got)
			}
			for _, w := range open {
				w.expectEnd()
			}
		})
	}
}

// 未通过鉴权的 WatchEvents 不得触达事件源。
func TestWatchEventsUnauthenticatedDoesNotSubscribe(t *testing.T) {
	e := newEnv(t, nil)
	c := e.clientWith(httpClient(false, nil))
	st, err := c.WatchEvents(context.Background(), connect.NewRequest(&kernelv1.WatchEventsRequest{}))
	if err == nil {
		for st.Receive() {
		}
		err = st.Err()
		_ = st.Close()
	}
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("err = %v，期望 CodeUnauthenticated", err)
	}
	if n := e.ev.subscribed(); n != 0 {
		t.Fatalf("未鉴权的请求不得订阅事件，实际 %d 次", n)
	}
}
