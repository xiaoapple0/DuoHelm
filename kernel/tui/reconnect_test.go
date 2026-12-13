package tui

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// failSnapshots 让之后的快照都失败；ok 恢复。
func (f *fakeAPI) failSnapshots(err error) {
	f.mu.Lock()
	f.snapErr = err
	f.mu.Unlock()
}

// retry 执行“退避结束 → 重新拨号并取快照”这一步：返回新的 Model 与回来的快照消息。
func retry(t *testing.T, m Model) (Model, snapshotMsg) {
	t.Helper()
	m, cmd := send(m, retryMsg{link: m.link})
	snaps := snapshots(cmd)
	if len(snaps) != 1 {
		t.Fatalf("退避结束后应取一次快照，实际 %d", len(snaps))
	}
	return m, snaps[0]
}

func TestStreamEndEntersReconnecting(t *testing.T) {
	testsandbox.New(t)
	cases := map[string]struct {
		err  error
		want string
	}{
		"内核关闭了流": {nil, "内核关闭了事件流"},
		"看门狗超时":  {client.ErrStreamIdle, "看门狗超时"},
		"连接中断":   {errors.New("unavailable: 连接被重置"), "事件流中断: unavailable: 连接被重置"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, m := newLoaded(t)
			m, cmd := send(m, watchEndMsg{link: m.link, err: c.err})
			v := m.View()
			for _, want := range []string{"正在重连", c.want, "1 秒后重试", "alpha", "未急停"} {
				if !strings.Contains(v, want) {
					t.Errorf("缺少 %q:\n%s", want, v)
				}
			}
			if m.conn != connReconnecting || m.live || m.retryIn != time.Second {
				t.Errorf("conn=%v live=%v retryIn=%v", m.conn, m.live, m.retryIn)
			}
			if r, ok := cmd().(retryMsg); !ok || r.link != m.link {
				t.Errorf("应安排退避之后的重试，得到 %#v", r)
			}
		})
	}
}

// TestBackoffDoublesToCap 持续失败时退避 1、2、4、8、16、30、30 秒，每次重试都重新拨号（状态文件可能已换新）。
func TestBackoffDoublesToCap(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	api.failSnapshots(errors.New("连接被拒绝"))
	m, _ = send(m, watchEndMsg{link: m.link})
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i, w := range want {
		if m.retryIn != w*time.Second {
			t.Fatalf("第 %d 次失败后的退避 = %v，期望 %v", i+1, m.retryIn, w*time.Second)
		}
		var s snapshotMsg
		m, s = retry(t, m)
		if m.retryIn != 0 || !strings.Contains(m.View(), "正在重试") {
			t.Fatalf("重试进行中应提示正在重试:\n%s", m.View())
		}
		m, _ = send(m, s)
	}
	if api.redials != len(want) {
		t.Errorf("重新拨号 %d 次，期望每次重试一次共 %d 次", api.redials, len(want))
	}
}

// TestBackoffResetsOnlyAfterStreamIsStable 退避在事件流收到第一条消息后才归零：快照成功但事件流立刻又断的震荡不会被重置成 1 秒。
func TestBackoffResetsOnlyAfterStreamIsStable(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	m, _ = send(m, watchEndMsg{link: m.link}) // 1s
	var s snapshotMsg
	m, s = retry(t, m)
	m, _ = send(m, s)                                   // 快照成功、事件流启动，但没有收到过任何消息
	m, _ = send(m, watchEndMsg{link: m.link, err: nil}) // 又断了
	if m.retryIn != 2*time.Second {
		t.Fatalf("没有收到过消息就再次中断，退避应继续翻倍：%v", m.retryIn)
	}
	m, s = retry(t, m)
	m, _ = send(m, s)
	hb := heartbeatEvent()
	hb.link = m.link
	m, _ = send(m, hb) // 稳定了
	m, _ = send(m, watchEndMsg{link: m.link})
	if m.retryIn != time.Second {
		t.Errorf("稳定之后再中断，退避应归零为 1s：%v", m.retryIn)
	}
	_ = api
}

// TestReconnectRecoversAfterSnapshotThenResubscribes 断线 → 重连 → 恢复：界面全程可用；重连成功的顺序是“先快照、再订阅”。
func TestReconnectRecoversAfterSnapshotThenResubscribes(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
	var started int
	m := New(Config{API: api, Clock: fixedClock{testNow},
		After: func(_ time.Duration, msg tea.Msg) tea.Cmd { return func() tea.Msg { return msg } },
		Send:  func(tea.Msg) {}, Go: func(func()) bool { started++; return true }})
	m, _ = send(m, tea.WindowSizeMsg{Width: 100})
	for _, msg := range runCmd(m.Init()) {
		var cmd tea.Cmd
		m, cmd = send(m, msg)
		runCmd(cmd)
	}
	if started != 1 || m.conn != connConnected {
		t.Fatalf("初始：started=%d conn=%v", started, m.conn)
	}

	// 断线：旧数据仍可见，状态栏“正在重连”，插件操作提示未连接且不发请求。
	api.failSnapshots(errors.New("连接被拒绝"))
	m, cmd := send(m, watchEndMsg{link: m.link, err: errors.New("EOF")})
	runCmd(cmd)
	m, cmd = send(m, key("x"))
	v := m.View()
	if cmd != nil || len(api.ops) != 0 || !strings.Contains(v, "未连接，无法停用插件") || !strings.Contains(v, "正在重连") || !strings.Contains(v, "demo.alpha") {
		t.Fatalf("断线期间界面应可用并提示未连接：cmd=%v\n%s", cmd, v)
	}
	// 第一次重试仍然失败。
	m, s := retry(t, m)
	m, cmd = send(m, s)
	runCmd(cmd)
	if started != 1 || m.retryIn != 2*time.Second {
		t.Fatalf("失败的重试不应订阅事件流：started=%d retryIn=%v", started, m.retryIn)
	}
	// 内核恢复：重试成功。先快照（started 仍为 1），快照成功后才订阅。
	api.failSnapshots(nil)
	m, s = retry(t, m)
	if started != 1 {
		t.Fatalf("取快照期间不应订阅：started=%d", started)
	}
	m, cmd = send(m, s)
	runCmd(cmd)
	v = m.View()
	if started != 2 || m.conn != connConnected || !m.live {
		t.Fatalf("快照成功后应重新订阅：started=%d conn=%v", started, m.conn)
	}
	for _, bad := range []string{"正在重连", "未连接，无法", "已断开"} {
		if strings.Contains(v, bad) {
			t.Errorf("恢复后不应再有 %q:\n%s", bad, v)
		}
	}
	if !strings.Contains(v, "已连接") {
		t.Errorf("恢复后应显示已连接:\n%s", v)
	}
	if api.redials != 2 {
		t.Errorf("重新拨号 %d 次，期望 2", api.redials)
	}
	// 恢复后插件操作重新可用。
	_, cmd = send(m, key("x"))
	if cmd == nil {
		t.Error("恢复后插件操作应可用")
	}
}

func TestSnapshotFailureWhileLiveReconnects(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	m, cmd := send(m, pluginEvent())
	api.failSnapshots(errors.New("deadline_exceeded"))
	snaps := snapshots(cmd)
	m, cmd = send(m, snaps[0])
	if m.conn != connReconnecting || m.live || !strings.Contains(m.View(), "与内核的连接已断开，显示的是旧数据: deadline_exceeded（1 秒后重试）") {
		t.Errorf("事件触发的刷新失败应进入重连：conn=%v\n%s", m.conn, m.View())
	}
	if cmd == nil {
		t.Error("应安排重试")
	}
}

func TestStaleLinkMessagesIgnoredAfterReconnectStarts(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	m, cmd := send(m, pluginEvent())
	stale := snapshots(cmd)[0] // 旧连接代的在途快照
	m, _ = send(m, watchEndMsg{link: m.link})
	if m.refreshing {
		t.Fatal("进入重连应清除 refreshing")
	}
	m, c := send(m, stale)
	if m.conn != connReconnecting || c != nil || m.refreshing {
		t.Errorf("旧连接代的快照必须被忽略，不能冒充重连成功：conn=%v refreshing=%v", m.conn, m.refreshing)
	}
	_ = api
	// 旧的重试定时（link 已变）同样忽略。
	m, c = send(m, retryMsg{link: m.link - 1})
	if c != nil || m.refreshing {
		t.Error("旧代的重试不应发起快照")
	}
	// 重试重复投递也只取一次。
	m, c = send(m, retryMsg{link: m.link})
	m, c2 := send(m, retryMsg{link: m.link})
	if c == nil || c2 != nil {
		t.Errorf("重复的重试应只执行一次：%v %v", c != nil, c2 != nil)
	}
}

func TestRedialFailureIsShownAndRetried(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	api.redialErr = errors.New("内核未运行: 状态文件不存在")
	m, _ = send(m, watchEndMsg{link: m.link})
	m, s := retry(t, m)
	if s.err == nil || !strings.Contains(s.err.Error(), "内核未运行") {
		t.Fatalf("拨号失败应作为快照错误返回：%v", s.err)
	}
	if api.snapCalls != 1 { // 只有 newLoaded 的第一次；拨号失败后不再取快照
		t.Errorf("拨号失败后不应取快照，快照调用 %d 次", api.snapCalls)
	}
	m, _ = send(m, s)
	if !strings.Contains(m.View(), "内核未运行: 状态文件不存在（2 秒后重试）") {
		t.Errorf("应显示拨号失败原因与下次重试:\n%s", m.View())
	}
}

func TestFirstConnectFailureRetries(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snapErr: errors.New("内核未运行")}
	m := newModel(api)
	m, _ = send(m, tea.WindowSizeMsg{Width: 100})
	for _, msg := range runCmd(m.Init()) {
		m, _ = send(m, msg)
	}
	v := m.View()
	for _, want := range []string{"无法获取内核状态: 内核未运行", "正在重连（1 秒后重试）", "急停状态未知"} {
		if !strings.Contains(v, want) {
			t.Errorf("缺少 %q:\n%s", want, v)
		}
	}
	api.failSnapshots(nil)
	api.snap = Snapshot{Status: status("v1", false), Plugins: threePlugins()}
	var s snapshotMsg
	m, s = retry(t, m)
	m, _ = send(m, s)
	if !strings.Contains(m.View(), "已连接") || !strings.Contains(m.View(), "alpha") {
		t.Errorf("内核启动后应连上:\n%s", m.View())
	}
}

// TestReconnectCancelsOldStream 进入重连时主动取消旧流（它的泵必须结束并 Close，且不再向程序发消息）。
func TestReconnectCancelsOldStream(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}, watched: make(chan *fakeStream, 2)}
	sent := make(chan tea.Msg, 8)
	var wg sync.WaitGroup
	m := New(Config{API: api, Clock: fixedClock{testNow},
		After: func(_ time.Duration, msg tea.Msg) tea.Cmd { return func() tea.Msg { return msg } },
		Send:  func(msg tea.Msg) { sent <- msg },
		Go:    func(f func()) bool { wg.Add(1); go func() { defer wg.Done(); f() }(); return true }})
	for _, msg := range runCmd(m.Init()) {
		var cmd tea.Cmd
		m, cmd = send(m, msg)
		runCmd(cmd)
	}
	s := nextStream(t, api)
	// 快照失败触发重连（流还活着）：旧流被取消。
	api.failSnapshots(errors.New("boom"))
	m, cmd := send(m, pluginEvent())
	m, _ = send(m, snapshots(cmd)[0])
	waited := make(chan struct{})
	go func() { wg.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second): // 旧流没被取消时泵永远不会结束：要报失败而不是挂到测试超时
		t.Fatal("进入重连后旧流必须被取消，事件流泵没有退出")
	}
	select {
	case <-s.closed:
	default:
		t.Fatal("进入重连后旧流必须被取消并 Close")
	}
	if len(sent) != 0 {
		t.Errorf("主动取消的流不应再发消息: %v", <-sent)
	}
	_ = m
}

// TestHaltWhileReconnectingRedialsFirst 急停不受“未连接”限制：断线期间照样尝试，并先重新拨号（内核重启后旧 Token 已失效）。
func TestHaltWhileReconnectingRedialsFirst(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	m, _ = send(m, watchEndMsg{link: m.link})
	m, cmd := send(m, key("H"))
	msgs := runCmd(cmd)
	if api.redials != 1 || len(api.halts) != 1 || api.halts[0] != "halt" {
		t.Fatalf("断线时急停应先重新拨号再请求：redials=%d halts=%v", api.redials, api.halts)
	}
	m, _ = send(m, msgs...)
	if !strings.Contains(m.View(), haltedText) {
		t.Errorf("急停成功后状态栏应显示:\n%s", m.View())
	}
	// 拨号失败：急停失败并写明原因，不假装成功。
	api2, m2 := newLoaded(t)
	m2, _ = send(m2, watchEndMsg{link: m2.link})
	api2.redialErr = errors.New("内核未运行")
	m2, cmd = send(m2, key("H"))
	attempt, gen := m2.attempt, m2.gen
	m2, followup := send(m2, runCmd(cmd)...)
	if v := m2.View(); !strings.Contains(v, "急停失败: 内核未运行") || strings.Contains(v, haltedText) || len(api2.halts) != 0 {
		t.Errorf("拨号失败时急停应失败:\n%s", v)
	}
	// 未连接且急停失败：不得再对旧连接取快照（它必然失败并进入 beginReconnect，冲掉失败提示、额外推高退避）。
	if followup != nil {
		t.Errorf("未连接且急停失败时不应触发刷新，得到后续命令: %v", runCmd(followup))
	}
	if m2.attempt != attempt {
		t.Errorf("急停失败不应改变重连退避次数: %d → %d", attempt, m2.attempt)
	}
	if m2.gen == gen {
		t.Errorf("急停结果返回应令在途快照作废（gen 应递增）")
	}
}

func TestHaltWhenConnectedDoesNotRedial(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	_, cmd := send(m, key("H"))
	runCmd(cmd)
	if api.redials != 0 {
		t.Errorf("已连接时急停不应重新拨号，redials=%d", api.redials)
	}
}
