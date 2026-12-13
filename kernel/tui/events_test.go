package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

func pluginEvent() watchMsg {
	return watchMsg{ev: &kernelv1.Event{Seq: 1, Topic: "plugin.state", Payload: &kernelv1.Event_PluginStateChanged{
		PluginStateChanged: &kernelv1.PluginStateChanged{Name: "alpha", From: kernelv1.PluginState_PLUGIN_STATE_ACTIVE, To: kernelv1.PluginState_PLUGIN_STATE_FAILED}}}}
}

func haltEvent(halted bool, reason string) watchMsg {
	return watchMsg{ev: &kernelv1.Event{Seq: 2, Topic: "kernel.halt", Payload: &kernelv1.Event_HaltChanged{
		HaltChanged: &kernelv1.HaltChanged{Halt: &kernelv1.HaltState{Halted: halted, Reason: reason, ByClient: "cli"}}}}}
}

func taskRunEvent() watchMsg {
	return watchMsg{ev: &kernelv1.Event{Seq: 3, Topic: "scheduler.run", Payload: &kernelv1.Event_TaskRun{
		TaskRun: &kernelv1.TaskRunEvent{TaskId: "daily", RunId: "r1", Status: "succeeded"}}}}
}

func droppedEvent(n int64) watchMsg {
	return watchMsg{ev: &kernelv1.Event{Seq: 4, Payload: &kernelv1.Event_EventsDropped{EventsDropped: &kernelv1.EventsDropped{Dropped: n}}}}
}

func heartbeatEvent() watchMsg {
	return watchMsg{ev: &kernelv1.Event{Seq: 5, Payload: &kernelv1.Event_Heartbeat{Heartbeat: &kernelv1.Heartbeat{}}}}
}

// snapshots 返回 cmd 产生的全部快照消息（事件触发的刷新）。
func snapshots(cmd tea.Cmd) []snapshotMsg {
	var out []snapshotMsg
	for _, msg := range runCmd(cmd) {
		if s, ok := msg.(snapshotMsg); ok {
			out = append(out, s)
		}
	}
	return out
}

func newLoaded(t *testing.T) (*fakeAPI, Model) {
	t.Helper()
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
	return api, loaded(t, api, 100, 0)
}

// TestFirstSnapshotThenSubscribe 锁定“先快照再订阅”：第一份快照成功之后才启动事件流，且只启动一次。
func TestFirstSnapshotThenSubscribe(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
	started := 0
	m := New(Config{API: api, Clock: fixedClock{testNow}, Send: func(tea.Msg) {},
		Go: func(f func()) bool { started++; return true }})
	if len(runCmd(m.Init())) != 1 || started != 0 {
		t.Fatal("快照回来之前不应启动事件流")
	}
	snap := runCmd(m.Init())[0]
	m, cmd := send(m, snap)
	runCmd(cmd)
	if started != 1 || !m.live {
		t.Fatalf("快照成功后应启动一条事件流：started=%d live=%v", started, m.live)
	}
	// 之后的快照（事件触发的刷新）不再重复订阅。
	m, cmd = send(m, snapshotMsg{gen: m.gen, snap: api.snap, at: testNow})
	runCmd(cmd)
	if started != 1 {
		t.Errorf("事件触发的刷新不应重复订阅，started=%d", started)
	}
}

func TestPluginEventTriggersCoalescedRefresh(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	before := api.snapCalls
	m, cmd := send(m, pluginEvent())
	if len(snapshots(cmd)) != 1 || api.snapCalls != before+1 || !m.refreshing {
		t.Fatalf("插件状态事件应触发一次快照：calls=%d refreshing=%v", api.snapCalls-before, m.refreshing)
	}
	// 刷新在途时又来一串事件：不并发发起，只记下“回来后再取一次”。
	m, c2 := send(m, pluginEvent(), pluginEvent(), taskRunEvent())
	if c2 != nil || api.snapCalls != before+1 || !m.dirty {
		t.Fatalf("在途刷新期间不应再发起：calls=%d dirty=%v", api.snapCalls-before, m.dirty)
	}
	_, c3 := send(m, snapshotMsg{gen: m.gen, snap: api.snap, at: testNow})
	if len(snapshots(c3)) != 1 || api.snapCalls != before+2 {
		t.Errorf("合并的事件应在刷新回来后补取一次：calls=%d", api.snapCalls-before)
	}
}

func TestEventsUpdateView(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	// 事件触发刷新，快照里 alpha 已变为 failed：界面随之更新。
	api.snap.Plugins[0] = plugin("alpha", "demo.alpha", kernelv1.PluginState_PLUGIN_STATE_FAILED, "崩溃了")
	m, cmd := send(m, pluginEvent())
	for _, s := range snapshots(cmd) {
		m, _ = send(m, s)
	}
	if l := lineWith(t, m.View(), "崩溃了"); l == "" {
		t.Errorf("事件之后界面应显示新的插件状态:\n%s", m.View())
	}
}

// TestHaltEventUpdatesImmediately 急停事件带着完整状态：不等快照就更新状态栏，同时重取快照核对，并让在途的旧快照作废。
func TestHaltEventUpdatesImmediately(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	// 先有一份在途刷新（发起时没有急停）。
	m, stale := send(m, pluginEvent())
	staleSnaps := snapshots(stale)
	m, c := send(m, haltEvent(true, "别的客户端急停"))
	v := m.View()
	if !strings.Contains(lineWith(t, v, "内核 v1", "刷新"), haltedText) || !strings.Contains(v, "急停原因: 别的客户端急停（发起方 cli）") {
		t.Fatalf("急停事件应立即反映到状态栏与标题:\n%s", v)
	}
	if c != nil {
		t.Error("已有刷新在途时只应记下 dirty，不并发发起")
	}
	// 旧快照（急停之前取的）回来：必须作废，不能把状态栏改回“未急停”。
	api.snap.Status = status("v1", true)
	m, c = send(m, staleSnaps[0])
	if !strings.Contains(m.View(), haltedText) {
		t.Errorf("旧快照不应覆盖急停事件:\n%s", m.View())
	}
	if len(snapshots(c)) != 1 {
		t.Error("丢弃旧快照后应重取")
	}
	// 解除事件同理。
	m, _ = send(m, haltEvent(false, ""))
	if strings.Contains(m.View(), haltedText) || !strings.Contains(m.View(), "未急停") {
		t.Errorf("解除事件应立即清除急停状态:\n%s", m.View())
	}
}

func TestEventsDroppedRefetchesSnapshot(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	before := api.snapCalls
	m, cmd := send(m, droppedEvent(7))
	if len(snapshots(cmd)) != 1 || api.snapCalls != before+1 {
		t.Fatalf("EventsDropped 应重新拉取快照：calls=%d", api.snapCalls-before)
	}
	if !strings.Contains(m.View(), "丢弃了 7 条事件") {
		t.Errorf("应提示丢弃了事件:\n%s", m.View())
	}
}

func TestHeartbeatAndUnknownEventsAreIgnored(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	before := api.snapCalls
	m, cmd := send(m, heartbeatEvent(), watchMsg{ev: &kernelv1.Event{Seq: 9}}, watchMsg{ev: nil})
	if cmd != nil || api.snapCalls != before || m.refreshing {
		t.Errorf("心跳与未知事件不应触发刷新：cmd=%v", cmd)
	}
}

func TestStaleWatchMessagesAreIgnored(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	before := api.snapCalls
	m.link = 3
	old := pluginEvent()
	old.link = 2
	m, cmd := send(m, old, watchEndMsg{link: 2})
	if cmd != nil || api.snapCalls != before || m.conn != connConnected {
		t.Errorf("旧连接代的消息必须被忽略：conn=%v cmd=%v", m.conn, cmd)
	}
}

// nextStream 等待泵订阅事件流（不靠 sleep：fakeAPI.Watch 把流送进 watched）。
func nextStream(t *testing.T, api *fakeAPI) *fakeStream {
	t.Helper()
	select {
	case s := <-api.watched:
		return s
	case <-time.After(10 * time.Second):
		t.Fatal("没有订阅事件流")
		return nil
	}
}

// TestPumpDeliversAndEnds 用真实的事件流泵与假流：事件按序送回，流正常结束发 watchEndMsg，流被主动取消则不发。
func TestPumpDeliversAndEnds(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{watched: make(chan *fakeStream, 1)}
	got := make(chan tea.Msg, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); pump(ctx, api, 4, func(m tea.Msg) { got <- m }) }()
	s := nextStream(t, api)
	s.ch <- pluginEvent().ev
	s.ch <- haltEvent(true, "x").ev
	close(s.ch)
	<-done
	close(got)
	var msgs []tea.Msg
	for m := range got {
		msgs = append(msgs, m)
	}
	if len(msgs) != 3 {
		t.Fatalf("消息 %v，期望 2 条事件加 1 条结束", msgs)
	}
	if w, ok := msgs[0].(watchMsg); !ok || w.link != 4 || w.ev.GetTopic() != "plugin.state" {
		t.Errorf("第一条 = %#v", msgs[0])
	}
	if e, ok := msgs[2].(watchEndMsg); !ok || e.link != 4 || e.err != nil {
		t.Errorf("结束消息 = %#v，期望 link 4 且 err 为 nil（内核正常关闭）", msgs[2])
	}
	select {
	case <-s.closed:
	default:
		t.Error("流结束后必须 Close")
	}

	// 本端取消（退出或主动重连）：流结束并 Close，但不发结束消息。
	api2 := &fakeAPI{watched: make(chan *fakeStream, 1)}
	ctx2, cancel2 := context.WithCancel(context.Background())
	got2 := make(chan tea.Msg, 2)
	done2 := make(chan struct{})
	go func() { defer close(done2); pump(ctx2, api2, 1, func(m tea.Msg) { got2 <- m }) }()
	s2 := nextStream(t, api2)
	cancel2()
	<-done2
	if len(got2) != 0 {
		t.Errorf("本端取消不应发结束消息: %v", <-got2)
	}
	select {
	case <-s2.closed:
	default:
		t.Error("取消后流必须 Close")
	}
}

// TestPumpReportsStreamError 流带错误结束（含看门狗的 ErrStreamIdle）时，结束消息携带原因。
func TestPumpReportsStreamError(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{watched: make(chan *fakeStream, 1)}
	got := make(chan tea.Msg, 2)
	done := make(chan struct{})
	go func() { defer close(done); pump(context.Background(), api, 0, func(m tea.Msg) { got <- m }) }()
	nextStream(t, api).failed <- client.ErrStreamIdle
	<-done
	if e, ok := (<-got).(watchEndMsg); !ok || !errors.Is(e.err, client.ErrStreamIdle) {
		t.Errorf("结束消息应携带 ErrStreamIdle: %#v", e)
	}
}

func TestTrackerRefusesAfterShutdown(t *testing.T) {
	var tr tracker
	ran := make(chan struct{})
	if !tr.Go(func() { close(ran) }) {
		t.Fatal("Shutdown 之前应能启动")
	}
	tr.Shutdown()
	select {
	case <-ran:
	default:
		t.Error("Shutdown 应等待已启动的 goroutine 结束")
	}
	if tr.Go(func() { t.Error("Shutdown 之后不应再运行") }) {
		t.Error("Shutdown 之后 Go 应返回 false")
	}
}
