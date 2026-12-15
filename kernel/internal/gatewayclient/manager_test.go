package gatewayclient

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/egress"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
)

// newManager 用 e 的真实 Store / Audit 构造 Manager；locked 为 true 时不给密钥库（--secrets-backend none）。
func newManager(t *testing.T, e *env, locked bool) *Manager {
	t.Helper()
	return newManagerCfg(t, e, locked, nil)
}

// newManagerCfg 同 newManager，并允许在构造前调整配置。急停状态、定时器与事件总线默认接到 e 上。
func newManagerCfg(t *testing.T, e *env, locked bool, mut func(*ManagerConfig)) *Manager {
	t.Helper()
	cfg := ManagerConfig{Store: e.st, Audit: e.log, Clock: e.clk, Timers: e.clk, Bus: e.bus, HaltState: e.halted.Load}
	if !locked {
		cfg.Secrets = e.sec
	}
	if mut != nil {
		mut(&cfg)
	}
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(m.Close)
	return m
}

func bgctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func mustPair(t *testing.T, m *Manager, g *fakeGW) PairResult {
	t.Helper()
	res, err := m.Pair(bgctx(t), "办公室网关", g.addr, g.codeString(), "")
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	return res
}

func TestPairSucceedsAndPersists(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)

	res := mustPair(t, m, g)
	p := res.Peer
	if p.GatewayID != g.id.Fingerprint[:GatewayIDLen] || p.ServerFingerprint != g.id.Fingerprint || p.Addr != g.addr || !p.Enabled {
		t.Fatalf("配对记录不符: %+v", p)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("回环地址不应有风险提示: %v", res.Warnings)
	}
	// 持久化：表、密钥库私钥、网关白名单里的指纹三者一致。
	got, err := m.Peers().GetPeer(bgctx(t), p.GatewayID)
	if err != nil || got != p {
		t.Fatalf("GetPeer = %+v, %v; 期望 %+v", got, err, p)
	}
	if len(e.sec.value(KeyID(p.GatewayID))) == 0 {
		t.Fatal("客户端私钥必须写入密钥库")
	}
	if want := g.allowedFPs(); len(want) != 1 || want[0] != p.ClientFingerprint {
		t.Fatalf("网关白名单 %v 应只含内核的客户端指纹 %s", want, p.ClientFingerprint)
	}
	if _, err := m.Peers().LoadClientCert(bgctx(t), p.GatewayID); err != nil {
		t.Fatalf("配对后应能从表与密钥库组装客户端证书: %v", err)
	}
	// 审计：gateway.pair，链校验通过，且不含配对码与私钥。
	recs := e.auditRecords(t)
	if len(recs) != 1 || recs[0].Action != ActionPair || recs[0].Actor != PairActor {
		t.Fatalf("审计 = %+v", recs)
	}
	if _, err := e.log.Verify(bgctx(t)); err != nil {
		t.Fatalf("审计链校验: %v", err)
	}
	blob := string(recs[0].Payload)
	for _, secret := range []string{g.codeString(), "PRIVATE KEY", string(e.sec.value(KeyID(p.GatewayID)))} {
		if strings.Contains(blob, secret) {
			t.Fatalf("审计不得含敏感值 %.8q…", secret)
		}
	}
	// 配对阶段结束后，临时白名单项已撤销。
	if len(m.pairing) != 0 {
		t.Errorf("Pair 结束后不应残留临时白名单: %v", m.pairing)
	}
}

func TestPairWithMatchingFullFingerprintAndReuseRejected(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	code := g.codeString()
	if _, err := m.Pair(bgctx(t), "gw", g.addr, code, g.id.Fingerprint); err != nil {
		t.Fatalf("完整指纹一致应配对成功: %v", err)
	}
	// 同一配对码再次配对（网关已作废它，同时本地已有该网关）：必须失败且不新增记录。
	rows := e.peerRows(t)
	if _, err := m.Pair(bgctx(t), "gw2", g.addr, code, g.id.Fingerprint); err == nil {
		t.Fatal("重用配对码必须被拒绝")
	}
	if e.peerRows(t) != rows {
		t.Error("重用配对码不得新增记录")
	}
}

func TestPairFingerprintPrefixMismatchRefusesBeforeAnyIO(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	other := newFakeGW(t, e, nil)
	m := newManager(t, e, false)

	_, err := m.Pair(bgctx(t), "gw", g.addr, g.codeString(), other.id.Fingerprint) // 配对码来自 g，指纹却是 other 的
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v，期望 ErrInvalid", err)
	}
	if g.ln.accepted.Load() != 0 || other.ln.accepted.Load() != 0 {
		t.Fatal("指纹与配对码不一致时不得发起任何连接")
	}
	if len(e.sec.ids()) != 0 || e.sec.sets != 0 || e.peerRows(t) != 0 {
		t.Fatal("拒绝时不得写密钥库或表")
	}
}

func TestPairRejectsImpostorServerWithoutSendingCode(t *testing.T) {
	e := newEnv(t)
	real := newFakeGW(t, e, nil)
	// 冒名网关：配对码里内嵌的是 real 的指纹，但监听的是另一份证书。
	impostor := newFakeGW(t, e, func(string) string { return real.id.Fingerprint })
	m := newManager(t, e, false)

	_, err := m.Pair(bgctx(t), "gw", impostor.addr, impostor.codeString(), "")
	if !errors.Is(err, gwcrypto.ErrFingerprintMismatch) {
		t.Fatalf("err = %v，期望 ErrFingerprintMismatch", err)
	}
	if impostor.pairCalls.Load() != 0 {
		t.Fatal("服务端指纹不符时配对码不得发送给网关")
	}
	if e.sec.sets != 0 || e.peerRows(t) != 0 {
		t.Fatal("拒绝时不得持久化")
	}
}

func TestPairRejectsInconsistentResponse(t *testing.T) {
	cases := []struct {
		name string
		set  func(g *fakeGW)
	}{
		{"gateway_id 不是指纹前缀", func(g *fakeGW) { g.respGatewayID = strings.Repeat("a", GatewayIDLen) }},
		{"响应指纹与握手证书不一致", func(g *fakeGW) { g.respFingerprint = strings.Repeat("ab", 32) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			g := newFakeGW(t, e, nil)
			c.set(g)
			m := newManager(t, e, false)
			_, err := m.Pair(bgctx(t), "gw", g.addr, g.codeString(), "")
			if !errors.Is(err, ErrPairingResponse) {
				t.Fatalf("err = %v，期望 ErrPairingResponse", err)
			}
			if e.sec.sets != 0 || e.peerRows(t) != 0 {
				t.Fatal("响应不一致时不得持久化")
			}
		})
	}
}

func TestPairFailsClosedWhenSecretsLocked(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, true)
	_, err := m.Pair(bgctx(t), "gw", g.addr, g.codeString(), "")
	if !errors.Is(err, ErrSecretsUnavailable) {
		t.Fatalf("err = %v，期望 ErrSecretsUnavailable", err)
	}
	if g.ln.accepted.Load() != 0 {
		t.Fatal("密钥库不可用时不得连接网关")
	}
	if e.peerRows(t) != 0 {
		t.Fatal("不得写表")
	}
}

func TestPairLocalValidationNeverDials(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	good := g.codeString()
	cases := []struct{ name, nm, addr, code string }{
		{"名称为空", "", g.addr, good},
		{"地址缺端口", "gw", "127.0.0.1", good},
		{"端口前导零", "gw", "127.0.0.1:07443", good},
		{"配对码乱码", "gw", g.addr, "NOT-A-CODE"},
		{"配对码校验位被改", "gw", g.addr, flipCode(good)},
	}
	for _, c := range cases {
		_, err := m.Pair(bgctx(t), c.nm, c.addr, c.code, "")
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v，期望 ErrInvalid", c.name, err)
			continue
		}
		if strings.Contains(err.Error(), c.code) && c.code != "" {
			t.Errorf("%s: 错误信息不得回显配对码", c.name)
		}
	}
	if g.ln.accepted.Load() != 0 {
		t.Fatal("本地校验失败不得联网")
	}
}

// flipCode 改动配对码的最后一个字符，使校验位不符。
func flipCode(code string) string {
	b := []byte(code)
	if b[len(b)-1] == 'A' {
		b[len(b)-1] = 'B'
	} else {
		b[len(b)-1] = 'A'
	}
	return string(b)
}

func TestPublicAddrWarning(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:7443":     false,
		"[::1]:7443":         false,
		"localhost:7443":     false,
		"10.1.2.3:7443":      false,
		"192.168.1.20:7443":  false,
		"172.16.0.1:7443":    false,
		"100.64.1.2:7443":    false, // Tailscale / CGNAT
		"[fd7a:115c::1]:443": false, // ULA
		"8.8.8.8:7443":       true,
		"[2001:db8::1]:443":  true,
		"gw.example.com:443": true,
		"::ffff:8.8.8.8":     true, // 没有端口：无法解析，按公网处理（实际会在 validateAddr 被拒）
	}
	for addr, want := range cases {
		if got := publicAddrWarning(addr) != ""; got != want {
			t.Errorf("publicAddrWarning(%q) 有告警 = %v，期望 %v", addr, got, want)
		}
	}
}

// 已配对网关连接：服务端指纹被固定。
func TestConnectRejectsServerFingerprintMismatch(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	p := mustPair(t, m, g).Peer
	g.statusCalls.Store(0)

	// 把已固定的服务端指纹篡改 1 个字节：同一个网关现在对内核而言是“另一个身份”。
	tampered := flipFP(p.ServerFingerprint)
	if _, err := e.rawExec(`UPDATE gateway_peers SET server_fingerprint = ? WHERE gateway_id = ?`, tampered, p.GatewayID); err != nil {
		t.Fatal(err)
	}
	m2 := newManager(t, e, false)
	if err := m2.syncClients(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m2.Client(p.GatewayID)
	err := c.connect(bgctx(t))
	if !errors.Is(err, gwcrypto.ErrFingerprintMismatch) {
		t.Fatalf("err = %v，期望 ErrFingerprintMismatch", err)
	}
	if c.State() != StateOffline {
		t.Fatalf("state = %s，期望 offline", c.State())
	}
	if g.statusCalls.Load() != 0 {
		t.Fatal("指纹不符时不得发出任何 RPC")
	}
	if _, err := c.Conn(); !errors.Is(err, ErrGatewayOffline) {
		t.Fatalf("Conn err = %v，期望 ErrGatewayOffline", err)
	}
}

func flipFP(fp string) string {
	b := []byte(fp)
	if b[5] == '0' {
		b[5] = '1'
	} else {
		b[5] = '0'
	}
	return string(b)
}

func TestStartConnectsPairedGatewayAndGoesOnline(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer

	m := newManager(t, e, false)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, ok := m.Client(p.GatewayID)
	if !ok {
		t.Fatal("Start 应为已配对网关创建 Client")
	}
	waitFor(t, func() bool { return c.State() == StateOnline })
	if conn, err := c.Conn(); err != nil || conn == nil {
		t.Fatalf("online 时应返回连接: %v", err)
	}
	m.Close()
	if st := c.State(); st != StateOffline {
		t.Errorf("Close 后 state = %s，期望 offline", st)
	}
	if _, err := c.Conn(); !errors.Is(err, ErrGatewayOffline) {
		t.Errorf("Close 后 Conn err = %v", err)
	}
}

func TestConnectRejectsUnpairedClientCert(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	p := mustPair(t, m, g).Peer

	// 网关侧撤销该内核（模拟网关 unpair）：内核的客户端证书不再被接受，建连后的受保护 RPC 必须失败。
	g.mu.Lock()
	g.allowed = nil
	g.mu.Unlock()
	if err := m.syncClients(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)
	if err := c.connect(bgctx(t)); err == nil {
		t.Fatal("网关已不接受内核证书，建连必须失败")
	}
	if c.State() != StateOffline {
		t.Fatalf("state = %s，期望 offline", c.State())
	}
}

func TestConnectRejectsGatewayIDMismatch(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	p := mustPair(t, m, g).Peer
	g.respGatewayID = strings.Repeat("c", GatewayIDLen)
	if err := m.syncClients(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)
	if err := c.connect(bgctx(t)); err == nil || c.State() != StateOffline {
		t.Fatalf("网关自报的 gateway_id 与记录不一致必须拒连: err=%v state=%s", err, c.State())
	}
}

// 非白名单目标不经 egress 拨出；白名单随配对表实时变化。
func TestEgressAllowlistFollowsPeers(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	stranger := countingListen(t) // 不在任何白名单里的回环监听
	m := newManager(t, e, false)

	dial := func(addr string) error {
		c, err := egress.NewDialer(m.policy).DialContext(bgctx(t), "tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	// 1. 尚无配对：任何地址（含回环、含将要配对的 g）都被拒绝，且没有任何连接走到监听器。
	for _, addr := range []string{stranger.Addr().String(), g.addr} {
		if err := dial(addr); !errors.Is(err, egress.ErrNotAllowed) {
			t.Fatalf("未配对时拨 %s: err = %v，期望 ErrNotAllowed", addr, err)
		}
	}
	if stranger.accepted.Load() != 0 || g.ln.accepted.Load() != 0 {
		t.Fatal("非白名单目标不得有任何连接到达")
	}
	// 2. 配对后：只有已配对网关的 addr 放行，stranger 仍被拒绝。
	p := mustPair(t, m, g).Peer
	before := g.ln.accepted.Load()
	if err := dial(g.addr); err != nil {
		t.Fatalf("已配对网关地址应放行: %v", err)
	}
	waitFor(t, func() bool { return g.ln.accepted.Load() > before })
	if err := dial(stranger.Addr().String()); !errors.Is(err, egress.ErrNotAllowed) {
		t.Fatalf("stranger: err = %v，期望 ErrNotAllowed", err)
	}
	if stranger.accepted.Load() != 0 {
		t.Fatal("stranger 不得有连接到达")
	}
	// 3. 禁用 / 解除配对后立即撤销。
	if _, err := e.rawExec(`UPDATE gateway_peers SET enabled = 0 WHERE gateway_id = ?`, p.GatewayID); err != nil {
		t.Fatal(err)
	}
	if err := dial(g.addr); !errors.Is(err, egress.ErrNotAllowed) {
		t.Fatalf("禁用后: err = %v，期望 ErrNotAllowed", err)
	}
	if _, err := e.rawExec(`UPDATE gateway_peers SET enabled = 1 WHERE gateway_id = ?`, p.GatewayID); err != nil {
		t.Fatal(err)
	}
	if err := m.Peers().DeletePeer(bgctx(t), "user", p.GatewayID); err != nil {
		t.Fatal(err)
	}
	if err := dial(g.addr); !errors.Is(err, egress.ErrNotAllowed) {
		t.Fatalf("解除配对后: err = %v，期望 ErrNotAllowed", err)
	}
}

func TestEgressAllowlistFailsClosedOnCorruptTable(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, false)
	mustPair(t, m, g)
	if _, err := e.rawExec(`UPDATE gateway_peers SET secret_key_id = 'x'`); err != nil {
		t.Fatal(err)
	}
	if got := m.allowedTargets(); len(got) != 0 {
		t.Fatalf("表损坏时白名单必须为空（Fail-Closed），实际 %v", got)
	}
}

// 以 locked 启动的 Client 初始状态就是 locked：不得向总线发布“offline → locked”的伪转换事件
// （非锁定启动同样不发初始事件，两条路径口径一致）。
func TestLockedStartPublishesNoPhantomTransition(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer
	sub := e.bus.Subscribe(TopicGatewayState, 64)
	defer sub.Close()

	m := newManager(t, e, true)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	if c, ok := m.Client(p.GatewayID); !ok || c.State() != StateLocked {
		t.Fatalf("应为 locked: ok=%v", ok)
	}
	select { // Publish 同步入队，Start 返回时若发布过事件必已在通道里
	case ev := <-sub.C():
		t.Fatalf("locked 启动不应发布状态事件，收到 %+v", ev)
	default:
	}
}

// 已 Close 的 Client 直接 connect 必须在拨号前就拒绝：不能先建一条连接再在挂载处丢弃。
func TestConnectOnClosedClientDoesNotDial(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer
	m := newManager(t, e, false)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, _ := m.Client(p.GatewayID)
	waitFor(t, func() bool { return c.State() == StateOnline })
	c.Close()
	before := g.ln.accepted.Load()
	if err := c.connect(bgctx(t)); !errors.Is(err, ErrConnectSuperseded) {
		t.Fatalf("已关闭 Client 的 connect err = %v，期望 ErrConnectSuperseded", err)
	}
	if g.ln.accepted.Load() != before {
		t.Fatal("已关闭的 Client 不应再拨号")
	}
}

func TestLockedGatewaysDoNotConnectUntilUnlocked(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer
	before := g.ln.accepted.Load()

	m := newManager(t, e, true) // --secrets-backend none
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	c, ok := m.Client(p.GatewayID)
	if !ok || c.State() != StateLocked || !m.Locked() {
		t.Fatalf("密钥库不可用时应为 locked: ok=%v state=%v", ok, c.State())
	}
	if g.ln.accepted.Load() != before {
		t.Fatal("locked 时不得连接网关")
	}
	_, err := c.Conn()
	if !errors.Is(err, ErrGatewayOffline) || !errors.Is(err, ErrSecretsUnavailable) {
		t.Fatalf("locked 的 Conn err = %v，期望同时满足 ErrGatewayOffline 与 ErrSecretsUnavailable", err)
	}
	if err := c.connect(bgctx(t)); !errors.Is(err, ErrSecretsUnavailable) {
		t.Fatalf("locked 时直接连接 err = %v", err)
	}
	if g.ln.accepted.Load() != before {
		t.Fatal("locked 时直接连接也不得拨号")
	}

	// 解锁事件到来后自动连接并完成对账。
	if err := m.Unlock(bgctx(t), e.sec); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	waitFor(t, func() bool { return c.State() == StateOnline })
	if m.Locked() || g.ln.accepted.Load() <= before {
		t.Fatal("解锁后应已连接网关")
	}
}

func TestWatchUnlockConnectsOnNotification(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	p := mustPair(t, newManager(t, e, false), g).Peer
	m := newManager(t, e, true)
	if err := m.Start(bgctx(t)); err != nil {
		t.Fatal(err)
	}
	ch := make(chan secrets.Store)
	ctx, cancel := context.WithCancel(bgctx(t))
	done := make(chan struct{})
	go func() { defer close(done); m.WatchUnlock(ctx, ch) }()
	t.Cleanup(func() { cancel(); <-done })

	ch <- nil // nil 通知被忽略，不能把 Manager 解锁
	ch <- e.sec
	c, _ := m.Client(p.GatewayID)
	waitFor(t, func() bool { return c.State() == StateOnline })
}

func TestUnlockRejectsNilAndStartRejectsCorruptTable(t *testing.T) {
	e := newEnv(t)
	g := newFakeGW(t, e, nil)
	m := newManager(t, e, true)
	if err := m.Unlock(bgctx(t), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Unlock(nil) err = %v", err)
	}
	if !m.Locked() {
		t.Fatal("Unlock(nil) 不得解锁")
	}
	mustPair(t, newManager(t, e, false), g)
	if _, err := e.rawExec(`UPDATE gateway_peers SET enabled = 1, secret_key_id = 'x'`); err != nil {
		t.Fatal(err)
	}
	if err := newManager(t, e, false).Start(bgctx(t)); !errors.Is(err, ErrCorruptPeer) {
		t.Fatalf("表损坏时 Start err = %v，期望 ErrCorruptPeer（状态未知不等于没有网关）", err)
	}
}

func TestNewManagerValidatesConfig(t *testing.T) {
	e := newEnv(t)
	if _, err := NewManager(ManagerConfig{Audit: e.log}); err == nil {
		t.Error("缺 Store 应报错")
	}
	if _, err := NewManager(ManagerConfig{Store: e.st}); err == nil {
		t.Error("缺 Audit 应报错")
	}
	// 没有急停状态来源就无法对账：拒绝（绝不默认“未急停”）。
	if _, err := NewManager(ManagerConfig{Store: e.st, Audit: e.log}); err == nil {
		t.Error("缺 HaltState 应报错")
	}
	base := ManagerConfig{Store: e.st, Audit: e.log, HaltState: func() bool { return false }}
	for name, mut := range map[string]func(*ManagerConfig){
		"负的心跳间隔":       func(c *ManagerConfig) { c.HeartbeatInterval = -1 },
		"负的心跳超时":       func(c *ManagerConfig) { c.HeartbeatTimeout = -1 },
		"负的同步时限":       func(c *ManagerConfig) { c.SyncTimeout = -1 },
		"负的退避初值":       func(c *ManagerConfig) { c.ReconnectInitial = -1 },
		"负的退避上限":       func(c *ManagerConfig) { c.ReconnectMax = -1 },
		"超时不大于间隔":      func(c *ManagerConfig) { c.HeartbeatInterval, c.HeartbeatTimeout = 5*time.Second, 5*time.Second },
		"退避上限小于初值":     func(c *ManagerConfig) { c.ReconnectInitial, c.ReconnectMax = 10*time.Second, time.Second },
		"默认间隔不小于自定义超时": func(c *ManagerConfig) { c.HeartbeatTimeout = time.Second },
	} {
		cfg := base
		mut(&cfg)
		if _, err := NewManager(cfg); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v，期望 ErrInvalid", name, err)
		}
	}
	m := newManager(t, e, false)
	m.Close()
	m.Close() // 幂等
	if err := m.Start(bgctx(t)); !errors.Is(err, ErrManagerClosed) {
		t.Errorf("Close 后 Start err = %v", err)
	}
	if _, err := m.Pair(bgctx(t), "gw", "127.0.0.1:1", "x", ""); !errors.Is(err, ErrManagerClosed) {
		t.Errorf("Close 后 Pair err = %v", err)
	}
}

func TestStateValid(t *testing.T) {
	for _, s := range []State{StateLocked, StateOffline, StateReconciling, StateOnline} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	if State("").Valid() || State("ONLINE").Valid() {
		t.Error("未知状态不得合法")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("等待条件超时")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
