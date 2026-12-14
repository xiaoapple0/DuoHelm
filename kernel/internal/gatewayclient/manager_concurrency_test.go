package gatewayclient

import (
	"errors"
	"testing"
	"time"
)

// 这些用例经 Manager.hooks 在并发窗口里确定性地插入其他操作，覆盖 PR #107 评审指出的锁序与 TOCTOU 缺陷。

// simulateUnlockSwap 复现 Manager.Unlock 的第一阶段：在锁内换上密钥库与新的 PeerStore（不触发后续同步）。
func simulateUnlockSwap(t *testing.T, e *env, m *Manager) {
	t.Helper()
	ps, err := NewPeerStore(e.st, e.log, e.sec, e.clk)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.cfg.Secrets = e.sec
	m.peers = ps
	m.mu.Unlock()
}

// 连接建立期间网关被移除：新连接必须被关闭，不得挂到已移除的 Client 上，也不得误报 ErrManagerClosed。
func TestConnectDoesNotAttachToRemovedClient(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	p := mustPair(t, m, g).Peer
	if err := m.syncClients(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)

	m.hooks.afterDial = func() {
		m.hooks.afterDial = nil
		if err := m.Peers().DeletePeer(bgctx(t), "user", p.GatewayID); err != nil {
			t.Error(err)
			return
		}
		if err := m.syncClients(bgctx(t)); err != nil {
			t.Error(err)
		}
	}
	err := c.connect(bgctx(t))
	if !errors.Is(err, ErrClientRemoved) {
		t.Fatalf("err = %v，期望 ErrClientRemoved", err)
	}
	if errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Manager 并未关闭，不得误报 ErrManagerClosed: %v", err)
	}
	if st := c.State(); st != StateOffline {
		t.Fatalf("已移除的 Client state = %s，期望 offline", st)
	}
	c.mu.Lock()
	leaked := c.conn != nil
	c.mu.Unlock()
	if leaked {
		t.Fatal("连接泄漏：已移除的 Client 仍持有新建连接")
	}
}

// 并发的两次 connect：落后者必须关闭自己的连接并返回 ErrConnectSuperseded，而不是误报 ErrManagerClosed。
func TestConnectSupersededByConcurrentConnect(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	p := mustPair(t, m, g).Peer
	if err := m.syncClients(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)

	m.hooks.afterDial = func() {
		m.hooks.afterDial = nil
		if err := c.connect(bgctx(t)); err != nil { // 内层连接先完成挂载
			t.Errorf("内层 connect: %v", err)
		}
	}
	err := c.connect(bgctx(t))
	if !errors.Is(err, ErrConnectSuperseded) || errors.Is(err, ErrManagerClosed) {
		t.Fatalf("err = %v，期望 ErrConnectSuperseded", err)
	}
	if st := c.State(); st != StateReconciling {
		t.Fatalf("先完成的连接应保持，state = %s", st)
	}
}

// connect 挂载连接时必须先 m.mu 后 c.mu（与 syncClients 同序）：m.mu 被占用时 connect 阻塞，但不得持有 c.mu，
// 否则读取 Client 状态的调用方（以及 syncClients 的 setPeer）会与之形成 AB-BA 死锁。
func TestConnectDoesNotHoldClientLockWhileWaitingForManager(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	p := mustPair(t, m, g).Peer
	if err := m.syncClients(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)

	reached, proceed := make(chan struct{}), make(chan struct{})
	m.hooks.afterDial = func() {
		m.hooks.afterDial = nil
		close(reached)
		<-proceed
	}
	done := make(chan error, 1)
	go func() { done <- c.connect(bgctx(t)) }()
	<-reached
	m.mu.Lock() // 模拟 syncClients 正持有 m.mu
	close(proceed)
	time.Sleep(100 * time.Millisecond) // 让 connect 走到挂载处并在 m.mu 上等待

	got := make(chan State, 1)
	go func() { got <- c.State() }()
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		m.mu.Unlock()
		if err := <-done; err != nil {
			t.Logf("connect: %v", err)
		}
		t.Fatal("connect 等待 m.mu 时持有 c.mu：与 syncClients 的 m.mu→c.mu 形成 AB-BA 死锁")
	}
	m.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("connect: %v", err)
	}
}

// syncClients 读库期间发生解锁：新建的 Client 必须按重新加锁后的密钥库状态建立，不得沿用锁外的过期快照而被误置为 locked。
func TestSyncClientsUsesCurrentLockedStateAfterConcurrentUnlock(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer

	m := newManager(t, e, true)
	m.hooks.afterList = func() {
		m.hooks.afterList = nil
		simulateUnlockSwap(t, e, m)
	}
	if err := m.syncClients(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, ok := m.Client(p.GatewayID)
	if !ok {
		t.Fatal("应创建 Client")
	}
	if st := c.State(); st != StateOffline {
		t.Fatalf("解锁后新建的 Client state = %s，期望 offline（过期的 locked 快照会让它永远停在 locked）", st)
	}
}

// Pair 对 closed / locked / PeerStore 必须来自同一次快照：locked 时发现解锁在判定之后发生，仍须 Fail-Closed，
// 不得联网消耗网关的一次性配对码再因持久化失败留下“网关已配对、内核无记录”。
func TestPairDecisionUsesSingleSnapshotAcrossUnlock(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, true)
	m.hooks.pairSnapshot = func() {
		m.hooks.pairSnapshot = nil
		simulateUnlockSwap(t, e, m)
	}
	_, err := m.Pair(bgctx(t), "gw", g.addr, g.codeString(), "")
	if !errors.Is(err, ErrSecretsUnavailable) {
		t.Fatalf("err = %v，期望 ErrSecretsUnavailable", err)
	}
	if errors.Is(err, ErrPairingPersist) || g.pairCalls.Load() != 0 || g.ln.accepted.Load() != 0 {
		t.Fatalf("快照为 locked 时不得联网或消耗配对码: pairCalls=%d accepted=%d err=%v", g.pairCalls.Load(), g.ln.accepted.Load(), err)
	}
	if !g.active() {
		t.Fatal("网关的一次性配对码不得被消耗")
	}
}
