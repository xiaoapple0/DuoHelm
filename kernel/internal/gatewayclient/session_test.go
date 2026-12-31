package gatewayclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
)

// 本文件是 G3a-2 的集成测试：真实 mTLS 监听 + 真实 gRPC 的假网关（fakegw_test.go），假时钟 / 假定时器驱动心跳与退避，
// 没有任何测试靠真实 sleep 推进心跳；等待“被测代码已响应”只用 waitFor / waitSyncHalted 轮询真实条件。

// onlineSetup 配对一个网关、启动 Manager 并等到 online。
func onlineSetup(t *testing.T, e *env, mut func(*ManagerConfig)) (*fakeGW, *Manager, *Client) {
	t.Helper()
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManagerCfg(t, e, false, mut), g).Peer
	m := newManagerCfg(t, e, false, mut)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, ok := m.Client(p.GatewayID)
	if !ok {
		t.Fatal("Start 应为已配对网关创建 Client")
	}
	waitFor(t, func() bool { return c.State() == StateOnline })
	return g, m, c
}

// step 把假时间推进 d，并等到被测代码因此重新装填了至少一个定时器（心跳节拍 / 退避）。
func (e *env) step(t *testing.T, d time.Duration) {
	t.Helper()
	before := e.clk.Created()
	e.clk.Advance(d)
	waitFor(t, func() bool { return e.clk.Created() > before })
}

func requireRejected(t *testing.T, c *Client) {
	t.Helper()
	conn, err := c.Conn()
	if conn != nil || !errors.Is(err, ErrGatewayOffline) {
		t.Fatalf("Conn = (%v, %v)，期望拒绝且 errors.Is(err, ErrGatewayOffline)", conn, err)
	}
}

// waitEvent 读取事件直到出现目标状态，返回它；之前读到的事件一并返回（按序）。
func waitEvent(t *testing.T, sub *eventbus.Subscription, want State) (StateEvent, []StateEvent) {
	t.Helper()
	var seen []StateEvent
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-sub.C():
			se, ok := ev.Payload.(StateEvent)
			if !ok || ev.Topic != TopicGatewayState {
				t.Fatalf("意外的事件 %+v", ev)
			}
			seen = append(seen, se)
			if se.State == want {
				return se, seen
			}
		case <-deadline:
			t.Fatalf("等待 %s 事件超时，已收到 %+v", want, seen)
		}
	}
}

func TestOnlyAfterHeartbeatAndSyncConfirmed(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer
	g.syncHold = make(chan struct{}) // 网关迟迟不确认对账
	sub := e.bus.Subscribe(TopicGatewayState, 64)
	defer sub.Close()

	m := newManager(t, e, false)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)
	waitFor(t, func() bool { return g.syncCount() == 1 })
	if g.hbOpenedCount() != 1 {
		t.Fatalf("同步必须发生在心跳流建立之后，心跳流数 = %d", g.hbOpenedCount())
	}
	if st := c.State(); st != StateReconciling {
		t.Fatalf("对账未确认前应为 reconciling，实际 %s", st)
	}
	requireRejected(t, c)
	if _, err := c.Conn(); err == nil {
		t.Fatal("reconciling 时必须拒绝转发")
	}

	close(g.syncHold)
	waitFor(t, func() bool { return c.State() == StateOnline })
	if conn, err := c.Conn(); err != nil || conn == nil {
		t.Fatalf("online 后应放行: %v", err)
	}
	ev, seen := waitEvent(t, sub, StateOnline)
	if ev.GatewayID != p.GatewayID || ev.Previous != StateReconciling {
		t.Errorf("online 事件 = %+v", ev)
	}
	var got []State
	for _, s := range seen {
		got = append(got, s.State)
	}
	if !slices.Equal(got, []State{StateReconciling, StateOnline}) {
		t.Errorf("事件序列 = %v，期望 [reconciling online]（reconciling 事件必须先于 online）", got)
	}
}

func TestHeartbeatPingsEveryIntervalAndPongsKeepOnline(t *testing.T) {
	e := newEnv(t)
	g, _, c := onlineSetup(t, e, nil)
	waitFor(t, func() bool { return slices.Equal(g.pingSeqs(), []uint64{1}) })
	// 推进 20 秒（超过 15 秒超时）：只要 Pong 持续到达，就必须一直 online，且 Ping 的 seq 严格递增。
	for i := 2; i <= 5; i++ {
		e.step(t, 5*time.Second)
		want := i
		waitFor(t, func() bool { return len(g.pingSeqs()) >= want })
		if c.State() != StateOnline {
			t.Fatalf("第 %d 个间隔后状态 = %s，Pong 持续到达时必须保持 online", i, c.State())
		}
	}
	for i, seq := range g.pingSeqs() {
		if seq != uint64(i+1) {
			t.Fatalf("Ping seq 必须从 1 严格递增: %v", g.pingSeqs())
		}
	}
}

func TestSilentNetworkFailsClosedAfterHeartbeatTimeout(t *testing.T) {
	for name, tc := range map[string]struct{ interval, timeout time.Duration }{
		"默认 5s/15s": {5 * time.Second, 15 * time.Second},
		"自定义 1s/3s": {time.Second, 3 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			g, _, c := onlineSetup(t, e, func(cfg *ManagerConfig) {
				if tc.interval != 5*time.Second {
					cfg.HeartbeatInterval, cfg.HeartbeatTimeout = tc.interval, tc.timeout
				}
			})
			sub := e.bus.Subscribe(TopicGatewayState, 64)
			defer sub.Close()

			g.muteHB.Store(true) // 网络静默：Ping 发得出去，Pong 再也回不来
			for elapsed := tc.interval; elapsed < tc.timeout; elapsed += tc.interval {
				e.step(t, tc.interval)
				if c.State() != StateOnline {
					t.Fatalf("静默 %s 时（超时 %s）状态 = %s，不应提前 Fail-Closed", elapsed, tc.timeout, c.State())
				}
			}
			e.step(t, tc.interval) // 抵达超时
			waitFor(t, func() bool { return c.State() == StateOffline })
			requireRejected(t, c)
			ev, _ := waitEvent(t, sub, StateOffline)
			if ev.Previous != StateOnline || ev.Reason == "" {
				t.Errorf("offline 事件 = %+v，期望 Previous=online 且带原因", ev)
			}
			waitFor(t, func() bool { return !g.liveStream() }) // 内核已断开：网关一侧的心跳流随之结束
		})
	}
}

func TestConnectionDropFailsClosedImmediately(t *testing.T) {
	e := newEnv(t)
	g, _, c := onlineSetup(t, e, nil)
	sub := e.bus.Subscribe(TopicGatewayState, 64)
	defer sub.Close()

	g.ln.refuse.Store(true)
	g.ln.dropAll() // 不推进任何时间：流断开必须立即 Fail-Closed
	waitFor(t, func() bool { return c.State() == StateOffline })
	requireRejected(t, c)
	ev, _ := waitEvent(t, sub, StateOffline)
	if ev.Previous != StateOnline {
		t.Errorf("offline 事件 = %+v", ev)
	}
}

func TestBackoffReconnectUnderInjectedClock(t *testing.T) {
	e := newEnv(t)
	g, _, c := onlineSetup(t, e, func(cfg *ManagerConfig) {
		cfg.ReconnectInitial, cfg.ReconnectMax = time.Second, 4*time.Second
	})
	pending := func(want ...time.Duration) {
		t.Helper()
		waitFor(t, func() bool { return slices.Equal(e.clk.PendingDurations(), want) })
	}

	g.ln.refuse.Store(true)
	g.ln.dropAll()
	// 退避序列 1s → 2s → 4s → 4s（封顶），每一步都必须在假时间推进之后才发生下一次尝试。
	for i, d := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second} {
		pending(d)
		if c.State() != StateOffline {
			t.Fatalf("第 %d 次退避期间状态 = %s", i+1, c.State())
		}
		before := g.ln.accepted.Load()
		e.clk.Advance(d - time.Millisecond) // 未到期：不得重试
		time.Sleep(50 * time.Millisecond)
		if g.ln.accepted.Load() != before {
			t.Fatalf("第 %d 次退避未到期就重试了", i+1)
		}
		e.clk.Advance(time.Millisecond)
		waitFor(t, func() bool { return g.ln.accepted.Load() > before }) // 到期后尝试一次（被拒绝）
	}
	pending(4 * time.Second)

	// 网络恢复：下一次到期的重试成功并上线，之后再断开，退避重置回初值。
	g.ln.refuse.Store(false)
	e.clk.Advance(4 * time.Second)
	waitFor(t, func() bool { return c.State() == StateOnline })
	g.ln.refuse.Store(true)
	g.ln.dropAll()
	waitFor(t, func() bool { return c.State() == StateOffline })
	pending(time.Second)
}

func TestReconnectReconcilesBeforeResumingAndCarriesHalt(t *testing.T) {
	e := newEnv(t)
	g, _, c := onlineSetup(t, e, nil)
	sub := e.bus.Subscribe(TopicGatewayState, 64)
	defer sub.Close()

	g.ln.refuse.Store(true)
	g.ln.dropAll()
	waitFor(t, func() bool { return c.State() == StateOffline })
	e.halted.Store(true) // 断线期间内核急停：网关收不到急停指令
	g.mu.Lock()
	g.syncHold = make(chan struct{})
	hold := g.syncHold
	g.mu.Unlock()
	g.ln.refuse.Store(false)
	opened := g.hbOpenedCount()
	waitFor(t, func() bool { return slices.Equal(e.clk.PendingDurations(), []time.Duration{time.Second}) })
	e.clk.Advance(time.Second)

	// 重连成功后先处于 reconciling：心跳流已建立、同步请求已发出但网关尚未确认，此时仍拒收派发。
	waitFor(t, func() bool { return g.hbOpenedCount() == opened+1 && g.syncCount() == 2 })
	if st := c.State(); st != StateReconciling {
		t.Fatalf("重连后对账未确认前应为 reconciling，实际 %s", st)
	}
	requireRejected(t, c)
	if got := g.syncHaltedValues(); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("对账必须携带当前急停状态，网关收到的 halted 序列 = %v", got)
	}

	close(hold)
	waitFor(t, func() bool { return c.State() == StateOnline })
	g.mu.Lock()
	gwHalted := g.halted
	g.mu.Unlock()
	if !gwHalted {
		t.Error("对账完成后网关应已得知急停")
	}
	_, seen := waitEvent(t, sub, StateOnline)
	var got []State
	for _, s := range seen {
		got = append(got, s.State)
	}
	if !slices.Equal(got, []State{StateOffline, StateReconciling, StateOnline}) {
		t.Errorf("断线重连的事件序列 = %v，期望 [offline reconciling online]", got)
	}
}

// waitSyncHalted 轮询到 ok 接受网关收到的原始 halted 序列为止，返回该序列；超时时写明步骤并打印原始序列。
func waitSyncHalted(t *testing.T, g *fakeGW, step string, ok func(raw []bool) bool) []bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		raw := g.syncHaltedValues()
		if ok(raw) {
			return raw
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s：等待超时，网关收到的原始 halted 序列 = %v", step, raw)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// transitionsAre 判断 halted 序列折叠相邻重复值后是否为 want：同一状态可能重复推送，推送次数不代表变化次数。
func transitionsAre(want ...bool) func([]bool) bool {
	return func(raw []bool) bool { return slices.Equal(slices.Compact(slices.Clone(raw)), want) }
}

// gatewayHalted 读取假网关最近一次采纳的急停状态（它在记录序列之后才更新，需配合 waitFor）。
func gatewayHalted(g *fakeGW) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.halted
}

func TestHaltChangedPushesToAllOnlineGateways(t *testing.T) {
	e := newEnv(t)
	g1 := newFakeGW(t, e, nil)
	g2 := newFakeGW(t, e, nil)
	pm := newManager(t, e, false)
	p1, p2 := mustPair(t, pm, g1).Peer, mustPair(t, pm, g2).Peer
	m := newManager(t, e, false)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c1, _ := m.Client(p1.GatewayID)
	c2, _ := m.Client(p2.GatewayID)
	waitFor(t, func() bool { return c1.State() == StateOnline && c2.State() == StateOnline })
	for _, g := range []*fakeGW{g1, g2} {
		if got := g.syncHaltedValues(); !slices.Equal(got, []bool{false}) {
			t.Fatalf("初次对账 halted 序列 = %v", got)
		}
	}

	e.halted.Store(true)
	m.HaltChanged()
	for i, g := range []*fakeGW{g1, g2} {
		waitSyncHalted(t, g, fmt.Sprintf("网关 %d 应收到急停", i+1), transitionsAre(false, true))
		waitFor(t, func() bool { return gatewayHalted(g) })
	}
	e.halted.Store(false)
	m.HaltChanged()
	for i, g := range []*fakeGW{g1, g2} {
		waitSyncHalted(t, g, fmt.Sprintf("网关 %d 应收到解除", i+1), transitionsAre(false, true, false))
	}
	if c1.State() != StateOnline || c2.State() != StateOnline {
		t.Fatal("推送同步成功后应保持 online")
	}
}

func TestHaltChangedSkipsOfflineGatewayButReconnectCarriesIt(t *testing.T) {
	e := newEnv(t)
	g, m, c := onlineSetup(t, e, nil)
	g.ln.refuse.Store(true)
	g.ln.dropAll()
	waitFor(t, func() bool { return c.State() == StateOffline })
	calls := g.syncCount()
	e.halted.Store(true)
	m.HaltChanged() // 离线网关不推送：没有连接可用，重连对账时才会带上
	g.ln.refuse.Store(false)
	waitFor(t, func() bool { return slices.Equal(e.clk.PendingDurations(), []time.Duration{time.Second}) })
	e.clk.Advance(time.Second)
	waitFor(t, func() bool { return c.State() == StateOnline })
	if got := g.syncHaltedValues(); len(got) != calls+1 || !got[len(got)-1] {
		t.Fatalf("重连对账应带上急停状态，halted 序列 = %v", got)
	}
}

// holdNextSync 让网关扣住此后开始的 SyncSafetyState（已在途的不受影响），返回放行函数。
func holdNextSync(g *fakeGW) (release func()) {
	hold := make(chan struct{})
	g.mu.Lock()
	g.syncHold = hold
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		if g.syncHold == hold {
			g.syncHold = nil
		}
		g.mu.Unlock()
		close(hold)
	}
}

// 初次对账的同步在途期间内核急停：网关确认的 halted=false 已是过期确认，绝不能据此上线，
// 必须等携带最新 halted=true 的同步被确认后才放行转发（审核阻塞项：先 promoteOnline 后补推会留下放行窗口）。
func TestHaltDuringInitialReconcileStaysReconcilingUntilLatestConfirmed(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer
	releaseFirst := holdNextSync(g)
	sub := e.bus.Subscribe(TopicGatewayState, 64)
	defer sub.Close()
	m := newManager(t, e, false)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)
	waitFor(t, func() bool { return g.syncCount() == 1 })

	e.halted.Store(true) // 首次 halted=false 的同步还没返回，内核就急停了
	m.HaltChanged()
	releaseSecond := holdNextSync(g) // 之后开始的（即补推的）同步同样扣住
	releaseFirst()                   // 放行首次同步：网关确认的是过期的 halted=false

	waitFor(t, func() bool { return g.syncCount() == 2 })
	if got := g.syncHaltedValues(); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("网关收到的 halted 序列 = %v，期望首次后立即补推 [false true]", got)
	}
	if st := c.State(); st != StateReconciling {
		t.Fatalf("最新急停状态未被网关确认前应保持 reconciling，实际 %s", st)
	}
	requireRejected(t, c)

	releaseSecond()
	waitFor(t, func() bool { return c.State() == StateOnline })
	g.mu.Lock()
	gwHalted := g.halted
	g.mu.Unlock()
	if !gwHalted {
		t.Error("上线时网关应已确认急停")
	}
	_, seen := waitEvent(t, sub, StateOnline)
	var got []State
	for _, s := range seen {
		got = append(got, s.State)
	}
	if !slices.Equal(got, []State{StateReconciling, StateOnline}) {
		t.Errorf("事件序列 = %v，期望 [reconciling online]", got)
	}
}

// online 期间连续两次急停变化：第一次推送在途时的第二次变化必须合并为一次补推，最终网关确认的是最新状态，期间一直 online。
func TestHaltChangeDuringOnlinePushCoalescesIntoLatest(t *testing.T) {
	e := newEnv(t)
	g, m, c := onlineSetup(t, e, nil)
	release := holdNextSync(g)

	e.halted.Store(true)
	m.HaltChanged()
	waitFor(t, func() bool { return g.syncCount() == 2 }) // 推送 halted=true 在途
	e.halted.Store(false)
	m.HaltChanged() // 在途期间再次变化
	// 会话取走通知后在同一轮循环里标记 dirty，之后才可能处理应答：放行前等通知被取走，合并就是确定的。
	waitFor(t, func() bool { return len(c.haltCh) == 0 })
	release()

	waitSyncHalted(t, g, "在途期间的变化应合并为一次补推", func(raw []bool) bool {
		return slices.Equal(raw, []bool{false, true, false})
	})
	waitFor(t, func() bool { return !gatewayHalted(g) })
	if c.State() != StateOnline {
		t.Fatalf("推送均成功后应保持 online，实际 %s", c.State())
	}
}

// 应答已按最新状态补推之后，迟到的急停通知会让同一状态再推一次：推送次数不等于急停变化次数，网关看到的状态变化不变。
func TestLateHaltNoticeRepeatsLatestState(t *testing.T) {
	e := newEnv(t)
	g, m, c := onlineSetup(t, e, nil)
	sub := e.bus.Subscribe(TopicGatewayState, 64)
	defer sub.Close()
	release := holdNextSync(g)

	e.halted.Store(true)
	m.HaltChanged()
	waitSyncHalted(t, g, "第 2 步：急停通知应触发推送", func(raw []bool) bool { return len(raw) == 2 })
	e.halted.Store(false) // 只改状态，通知还没到
	release()
	waitSyncHalted(t, g, "第 4 步：过期的应答应触发补推", func(raw []bool) bool {
		return slices.Equal(raw, []bool{false, true, false})
	})
	m.HaltChanged() // 迟到的通知
	got := waitSyncHalted(t, g, "第 5 步：迟到的通知应重新推送最新状态", func(raw []bool) bool {
		return slices.Equal(raw, []bool{false, true, false, false})
	})
	if !transitionsAre(false, true, false)(got) {
		t.Errorf("状态变化应为 [false true false]，原始序列 = %v", got)
	}
	waitFor(t, func() bool { return !gatewayHalted(g) })
	if c.State() != StateOnline {
		t.Fatalf("重复推送后应保持 online，实际 %s", c.State())
	}
	select {
	case ev := <-sub.C():
		t.Errorf("期间不应有网关状态变化事件: %+v", ev.Payload)
	default:
	}
}

func TestNextBackoffDoublesCapsAndNeverOverflows(t *testing.T) {
	const maxD = time.Duration(1<<63 - 1)
	cases := []struct{ cur, limit, want time.Duration }{
		{time.Second, 30 * time.Second, 2 * time.Second},
		{16 * time.Second, 30 * time.Second, 30 * time.Second},
		{30 * time.Second, 30 * time.Second, 30 * time.Second},
		{2, 5, 4},
		{3, 5, 5},
		{maxD/2 + 1, maxD, maxD},   // 翻倍会溢出成负数
		{maxD - 1, maxD, maxD},     // 同上
		{maxD / 2, maxD, maxD - 1}, // 恰好不溢出
	}
	for _, tc := range cases {
		if got := nextBackoff(tc.cur, tc.limit); got != tc.want || got < 0 {
			t.Errorf("nextBackoff(%d, %d) = %d，期望 %d", tc.cur, tc.limit, got, tc.want)
		}
	}
}

func TestSyncFailuresNeverGoOnline(t *testing.T) {
	cases := map[string]func(g *fakeGW){
		"网关返回错误":            func(g *fakeGW) { g.syncFail.Store(true) },
		"nonce 未原样回显":       func(g *fakeGW) { g.syncBadNonce.Store(true) },
		"同步后仍处于失联保护":        func(g *fakeGW) { g.syncIsolated.Store(true) },
		"确认的 halted 与所发不一致": func(g *fakeGW) { g.syncFlipHalt.Store(true) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			g := newFakeGW(t, e, nil)
			p := mustPair(t, newManager(t, e, false), g).Peer
			setup(g)
			sub := e.bus.Subscribe(TopicGatewayState, 64)
			defer sub.Close()
			m := newManager(t, e, false)
			if err := m.Start(bgctx(t)); err != nil {
				t.Fatal(err)
			}
			c, _ := m.Client(p.GatewayID)
			waitFor(t, func() bool {
				return g.syncCount() >= 1 && c.State() == StateOffline && slices.Equal(e.clk.PendingDurations(), []time.Duration{time.Second})
			})
			requireRejected(t, c)
			m.Close()
			for {
				select {
				case ev := <-sub.C():
					if ev.Payload.(StateEvent).State == StateOnline {
						t.Fatal("对账未被确认，绝不能进入 online")
					}
				default:
					return
				}
			}
		})
	}
}

func TestPongIsolatedWhileOnlineFailsClosed(t *testing.T) {
	e := newEnv(t)
	g, _, c := onlineSetup(t, e, nil)
	g.pongIsolated.Store(true) // 网关一侧已进入失联保护（例如心跳流被取代）
	e.step(t, 5*time.Second)
	waitFor(t, func() bool { return c.State() == StateOffline })
	requireRejected(t, c)
}

func TestInvalidPongSeqFailsClosed(t *testing.T) {
	e := newEnv(t)
	g, _, c := onlineSetup(t, e, nil)
	g.pongSeqSkew.Store(100) // 应答了从未发出的 seq
	e.step(t, 5*time.Second)
	waitFor(t, func() bool { return c.State() == StateOffline })
	requireRejected(t, c)
}

func TestPongHaltedMismatchTriggersResync(t *testing.T) {
	e := newEnv(t)
	g, _, c := onlineSetup(t, e, nil)
	g.mu.Lock()
	g.halted = true // 网关丢了急停状态（与内核不一致）
	g.mu.Unlock()
	e.step(t, 5*time.Second)
	waitFor(t, func() bool { return slices.Equal(g.syncHaltedValues(), []bool{false, false}) })
	waitFor(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return !g.halted
	})
	if c.State() != StateOnline {
		t.Fatalf("重新同步成功后应保持 online，实际 %s", c.State())
	}
}

func TestPushSyncFailureFailsClosed(t *testing.T) {
	e := newEnv(t)
	g, m, c := onlineSetup(t, e, nil)
	g.syncFail.Store(true)
	e.halted.Store(true)
	m.HaltChanged() // 急停没能送达网关：必须 Fail-Closed 并重新对账，不能留在 online
	waitFor(t, func() bool { return c.State() == StateOffline })
	requireRejected(t, c)
}

func TestRemovedGatewayStopsItsLoop(t *testing.T) {
	e := newEnv(t)
	g, m, c := onlineSetup(t, e, nil)
	if err := m.Peers().DeletePeer(bgctx(t), "user", c.GatewayID()); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(bgctx(t)); err != nil { // 重新对账 Client 与 gateway_peers
		t.Fatal(err)
	}
	if st := c.State(); st != StateOffline {
		t.Fatalf("解除配对后 state = %s", st)
	}
	requireRejected(t, c)
	waitFor(t, func() bool { return !g.liveStream() })
	if len(m.Clients()) != 0 {
		t.Fatal("已解除配对的网关不应再有 Client")
	}
}

func TestCloseStopsLoopsAndIsFinal(t *testing.T) {
	e := newEnv(t)
	g, m, c := onlineSetup(t, e, nil)
	m.Close() // 返回即意味着常驻 goroutine 已全部退出
	if st := c.State(); st != StateOffline {
		t.Fatalf("Close 后 state = %s", st)
	}
	requireRejected(t, c)
	waitFor(t, func() bool { return !g.liveStream() })
	c.mu.Lock()
	running := c.loop != nil
	c.mu.Unlock()
	if running {
		t.Fatal("Close 后不应还有常驻 goroutine")
	}
	c.startLoop(context.Background()) // 即使给一个没被取消的 ctx，已 Close 的 Client 也不得被重新拉起
	c.mu.Lock()
	running = c.loop != nil
	c.mu.Unlock()
	if running || c.State() != StateOffline || g.hbOpenedCount() != 1 {
		t.Fatalf("已关闭的 Client 被重新拉起: running=%v state=%s hb=%d", running, c.State(), g.hbOpenedCount())
	}
}

func TestSystemTimersFireAndStop(t *testing.T) {
	tm := SystemTimers.NewTimer(time.Millisecond)
	select {
	case <-tm.C():
	case <-time.After(5 * time.Second):
		t.Fatal("系统定时器未到期")
	}
	if tm.Stop() {
		t.Error("已到期的定时器 Stop 应返回 false")
	}
	long := SystemTimers.NewTimer(time.Hour)
	if !long.Stop() {
		t.Error("未到期的定时器 Stop 应返回 true")
	}
}
