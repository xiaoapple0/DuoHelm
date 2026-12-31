package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/gatewayclient"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// 本文件是跨机网关装配进 daemon（Issue #85 G3b-1）的集成测试：真实 daemon（控制 API + gatewayclient.Manager + 急停控制器 + 事件总线）
// 对一个真实 mTLS 监听 + 真实 gRPC 的假网关（回环地址上的随机端口），全部在 testsandbox 下运行，不联网，密钥库用内存实现。
// 心跳用真实时钟（5 秒间隔），所以每个用例的总时长都远小于 15 秒的心跳超时。

// memSecrets 是内存密钥库（同一个实例可以跨 daemon 重启复用，模拟持久化的密钥库）。
type memSecrets struct {
	mu     sync.Mutex
	items  map[string][]byte
	closed int
}

func newMemSecrets() *memSecrets { return &memSecrets{items: map[string][]byte{}} }

func (m *memSecrets) Set(_ context.Context, id string, v []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[id] = append([]byte(nil), v...)
	return nil
}

func (m *memSecrets) Get(_ context.Context, id string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.items[id]
	if !ok {
		return nil, secrets.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (m *memSecrets) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.items[id]; !ok {
		return secrets.ErrNotFound
	}
	delete(m.items, id)
	return nil
}

func (m *memSecrets) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed++
	return nil
}

func (m *memSecrets) ids() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.items))
	for id := range m.items {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// testGateway 是最小的假网关：只实现内核客户端用到的 Pair、GetGatewayStatus、Heartbeat 与 SyncSafetyState，
// 并记录收到的急停同步与心跳流是否存活，用来证明“急停 / 解除确实下发到了网关”“停机后连接确实断开”。
type testGateway struct {
	gatewayv1.UnimplementedGatewayControlServiceServer

	addr string
	id   gwcrypto.Identity
	code gwcrypto.PairingCode

	accepted atomic.Int32

	mu            sync.Mutex
	allowed       []string
	pairingActive bool
	pairCalls     int
	hbGen, hbSeq  int
	synced        bool
	halted        bool
	syncHalted    []bool
}

func newTestGateway(t *testing.T) *testGateway {
	t.Helper()
	id, err := gwcrypto.GenerateIdentity("test-gateway", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := id.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	code, err := gwcrypto.GeneratePairingCode(id.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &testGateway{id: id, code: code, pairingActive: true, addr: ln.Addr().String()}
	cfg, err := gwcrypto.NewPinnedServerTLSConfig(cert, g.allowedFPs, gwcrypto.AllowNoClientCert(), gwcrypto.WithPairingSession(g.active))
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)))
	gatewayv1.RegisterGatewayControlServiceServer(srv, g)
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(&countingListener{Listener: ln, n: &g.accepted}) }()
	t.Cleanup(func() { srv.Stop(); <-done })
	return g
}

type countingListener struct {
	net.Listener
	n *atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

func (g *testGateway) allowedFPs() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.allowed...)
}

func (g *testGateway) active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pairingActive
}

func (g *testGateway) gatewayID() string { return g.id.Fingerprint[:gatewayclient.GatewayIDLen] }

func (g *testGateway) peerAuth(ctx context.Context) gwcrypto.PeerAuth {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return gwcrypto.PeerAuth{}
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return gwcrypto.PeerAuth{}
	}
	return gwcrypto.ClientAuthFromState(info.State, g.allowedFPs)
}

func (g *testGateway) Pair(ctx context.Context, req *gatewayv1.PairRequest) (*gatewayv1.PairResponse, error) {
	pa := g.peerAuth(ctx)
	if !pa.Presented {
		return nil, status.Error(codes.Unauthenticated, "no client cert")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pairCalls++
	if !g.pairingActive || !gwcrypto.VerifyPairingCode(g.code, req.GetPairingCode()) {
		return nil, status.Error(codes.PermissionDenied, "配对码无效或已过期")
	}
	g.allowed = append(g.allowed, pa.Fingerprint)
	g.pairingActive = false
	return &gatewayv1.PairResponse{GatewayId: g.gatewayID(), ServerCertFingerprint: g.id.Fingerprint, CaCertPem: string(g.id.CACertPEM)}, nil
}

func (g *testGateway) GetGatewayStatus(ctx context.Context, _ *gatewayv1.GetGatewayStatusRequest) (*gatewayv1.GetGatewayStatusResponse, error) {
	if !g.peerAuth(ctx).Paired {
		return nil, status.Error(codes.Unauthenticated, "not paired")
	}
	return &gatewayv1.GetGatewayStatusResponse{GatewayId: g.gatewayID(), Version: "test"}, nil
}

func (g *testGateway) safetyLocked() *gatewayv1.SafetyState {
	return &gatewayv1.SafetyState{Isolated: g.hbGen == 0 || !g.synced, Halted: g.halted}
}

func (g *testGateway) Heartbeat(stream grpc.BidiStreamingServer[gatewayv1.HeartbeatPing, gatewayv1.HeartbeatPong]) error {
	if !g.peerAuth(stream.Context()).Paired {
		return status.Error(codes.Unauthenticated, "not paired")
	}
	g.mu.Lock()
	g.hbSeq++
	me := g.hbSeq
	g.hbGen, g.synced = me, false
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		if g.hbGen == me {
			g.hbGen, g.synced = 0, false
		}
		g.mu.Unlock()
	}()
	for {
		p, err := stream.Recv()
		if err != nil {
			return err
		}
		g.mu.Lock()
		st := g.safetyLocked()
		g.mu.Unlock()
		if err := stream.Send(&gatewayv1.HeartbeatPong{Seq: p.GetSeq(), PingSentAtNs: p.GetSentAtNs(), State: st}); err != nil {
			return err
		}
	}
}

func (g *testGateway) SyncSafetyState(ctx context.Context, req *gatewayv1.SyncSafetyStateRequest) (*gatewayv1.SyncSafetyStateResponse, error) {
	if !g.peerAuth(ctx).Paired {
		return nil, status.Error(codes.Unauthenticated, "not paired")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.halted = req.GetHalted()
	g.syncHalted = append(g.syncHalted, req.GetHalted())
	if g.hbGen != 0 {
		g.synced = true
	}
	return &gatewayv1.SyncSafetyStateResponse{ReconcileNonce: req.GetReconcileNonce(), State: g.safetyLocked()}, nil
}

// live 报告当前是否有存活的心跳流（内核已连接并处于心跳中）。
func (g *testGateway) live() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hbGen != 0
}

func (g *testGateway) syncs() []bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]bool(nil), g.syncHalted...)
}

func (g *testGateway) pairAttempts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pairCalls
}

// gwDaemon 启动带内存密钥库的 daemon（后端 keyring，经注入的 openSecrets）。
func gwDaemon(t *testing.T, dataDir string, sec secrets.Store, logs *logBuf) *daemonHarness {
	t.Helper()
	cfg := daemonConfig{
		PluginsDir: t.TempDir(), DataDir: dataDir, SecretsBackend: "keyring",
		openSecrets: func(context.Context, secrets.Options) (secrets.Store, error) { return sec, nil },
		// 心跳间隔拉长到远超单个用例的时长：急停同步只能来自转发器，不会被 Pong 的 halted 不一致自愈掩盖。
		gatewayTune: func(c *gatewayclient.ManagerConfig) {
			c.HeartbeatInterval, c.HeartbeatTimeout = time.Minute, 3*time.Minute
		},
	}
	return startDaemonLogged(t, cfg, logs.logger())
}

func gwIDs(t *testing.T, c kernelv1connect.KernelServiceClient) []*kernelv1.GatewayInfo {
	t.Helper()
	resp, err := c.ListGateways(context.Background(), connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
	if err != nil {
		t.Fatalf("ListGateways: %v", err)
	}
	return resp.Msg.GetGateways()
}

func pairVia(t *testing.T, c kernelv1connect.KernelServiceClient, g *testGateway) *kernelv1.PairGatewayResponse {
	t.Helper()
	resp, err := c.PairGateway(context.Background(), connect.NewRequest(&kernelv1.PairGatewayRequest{
		Name: "办公室", Addr: g.addr, PairingCode: g.code.Reveal(), ServerFingerprint: g.id.Fingerprint,
	}))
	if err != nil {
		t.Fatalf("PairGateway: %v", err)
	}
	return resp.Msg
}

// awaitSubscribed 确认 WatchEvents 的订阅已经建立：服务端在第一条消息前不发响应头，客户端无从得知订阅何时完成，
// 所以反复切换急停，直到从 events 读到第一条 kernel.halt 事件，最后保证内核处于未急停状态。
// 只能在还没有网关配对时调用（急停切换会向网关下发同步，污染对同步序列的断言）。
// 急停通知是异步转发给网关客户端的，返回时可能还有未送达的通知：配对后才到的通知可能多触发几次同步，推送的都是当时的最新状态（未急停）。
func awaitSubscribed(t *testing.T, c kernelv1connect.KernelServiceClient, events <-chan *kernelv1.Event) {
	t.Helper()
	ctx := context.Background()
	halted := false
	deadline := time.Now().Add(30 * time.Second)
	for seen := false; !seen; {
		if time.Now().After(deadline) {
			t.Fatal("30 秒内没有收到 kernel.halt 事件：事件订阅未建立")
		}
		var err error
		if halted {
			_, err = c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "await-subscribed"}))
		} else {
			_, err = c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "await-subscribed"}))
		}
		if err != nil {
			t.Fatal(err)
		}
		halted = !halted
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("事件流提前结束")
			}
			seen = ev.GetHaltChanged() != nil
		case <-time.After(100 * time.Millisecond):
		}
	}
	if halted {
		if _, err := c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "await-subscribed"})); err != nil {
			t.Fatal(err)
		}
	}
}

func waitGatewayState(t *testing.T, c kernelv1connect.KernelServiceClient, want kernelv1.GatewayState) *kernelv1.GatewayInfo {
	t.Helper()
	var last []*kernelv1.GatewayInfo
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		last = gwIDs(t, c)
		if len(last) == 1 && last[0].GetState() == want {
			return last[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("10 秒内网关没有进入 %v，当前 %v", want, last)
	return nil
}

// syncTransitions 返回 raw 折叠相邻重复值后的状态变化序列，不修改 raw。
func syncTransitions(raw []bool) []bool { return slices.Compact(slices.Clone(raw)) }

// awaitSyncs 轮询 read，直到它返回的序列折叠后等于 want；超时错误带最后一次样本的原始序列。
func awaitSyncs(timeout time.Duration, read func() []bool, want []bool) error {
	if len(syncTransitions(want)) != len(want) {
		return fmt.Errorf("期望的状态变化 %v 含相邻重复值，折叠后的序列永远匹配不上", want)
	}
	deadline := time.Now().Add(timeout)
	for {
		raw := read()
		got := syncTransitions(raw)
		if slices.Equal(got, want) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%v 内网关收到的急停状态变化没有达到 %v：折叠后为 %v，原始序列为 %v", timeout, want, got, raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitSyncs 等网关收到的急停状态按 want 变化。内核只保证推送最新状态、不保证推送次数（通知迟到或应答过期会让同一状态
// 再推一次，见 gatewayclient 的 HaltChanged），所以比较前折叠相邻重复值。
func waitSyncs(t *testing.T, g *testGateway, want []bool) {
	t.Helper()
	if err := awaitSyncs(10*time.Second, g.syncs, want); err != nil {
		t.Fatal(err)
	}
}

func TestAwaitSyncs(t *testing.T) {
	const f, tr = false, true
	cases := []struct {
		name      string
		raw, want []bool
		ok        bool
	}{
		{"逐次一致", []bool{f, tr, f}, []bool{f, tr, f}, true},
		{"末尾重复推送", []bool{f, tr, f, f}, []bool{f, tr, f}, true},
		{"多处重复推送", []bool{f, f, tr, tr, f}, []bool{f, tr, f}, true},
		{"漏掉解除", []bool{f, tr}, []bool{f, tr, f}, false},
		{"解除后仍推急停", []bool{f, tr, tr}, []bool{f, tr, f}, false},
		{"顺序错误", []bool{tr, f}, []bool{f, tr, f}, false},
		{"状态反复", []bool{f, tr, f, tr, f}, []bool{f, tr, f}, false},
		{"没有任何推送", nil, []bool{f}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := slices.Clone(tc.raw)
			err := awaitSyncs(50*time.Millisecond, func() []bool { return raw }, tc.want)
			if (err == nil) != tc.ok {
				t.Fatalf("awaitSyncs(%v, %v) = %v", tc.raw, tc.want, err)
			}
			// 错误必须带未折叠的原始序列，且比较过程不得改写样本。
			if err != nil && !strings.Contains(err.Error(), fmt.Sprintf("原始序列为 %v", tc.raw)) {
				t.Errorf("错误信息缺原始序列 %v: %v", tc.raw, err)
			}
			if !slices.Equal(raw, tc.raw) {
				t.Errorf("样本被改写为 %v，原为 %v", raw, tc.raw)
			}
		})
	}
	t.Run("期望含相邻重复时立即报错", func(t *testing.T) {
		reads := 0
		err := awaitSyncs(time.Minute, func() []bool { reads++; return []bool{f, tr, tr} }, []bool{f, tr, tr})
		if err == nil || !strings.Contains(err.Error(), "相邻重复") || reads != 0 {
			t.Fatalf("应不读样本直接报错，读了 %d 次，err = %v", reads, err)
		}
	})
}

// 配对 → 在线 → 急停 / 解除向网关下发 SyncSafetyState → 停机时有序断开；全程配对码不进审计与日志。
func TestDaemonGatewayPairHaltResumeAndOrderlyShutdown(t *testing.T) {
	testsandbox.New(t)
	g := newTestGateway(t)
	sec := newMemSecrets()
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	h := gwDaemon(t, dataDir, sec, logs)
	c := cliClient(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, _ := watch(t, c, ctx)
	// 先确认事件订阅已建立，再配对，否则 gateway.state 事件可能先于订阅发布而被漏掉。此时还没有网关，急停切换本身不产生同步；
	// 迟到的通知可能在配对后多触发几次同步，推送的都是当时的最新状态（未急停）。
	awaitSubscribed(t, c, events)

	if got := gwIDs(t, c); len(got) != 0 {
		t.Fatalf("初始不应有网关: %v", got)
	}
	resp := pairVia(t, c, g)
	if resp.GetGateway().GetGatewayId() != g.gatewayID() || resp.GetGateway().GetAddr() != g.addr || len(resp.GetWarnings()) != 0 {
		t.Fatalf("配对响应不符: %v", resp)
	}
	info := waitGatewayState(t, c, kernelv1.GatewayState_GATEWAY_STATE_ONLINE)
	if !info.GetEnabled() || info.GetName() != "办公室" || info.GetServerFingerprint() != g.id.Fingerprint {
		t.Errorf("ListGateways 的网关快照不符: %v", info)
	}
	if !slices.Equal(sec.ids(), []string{gatewayclient.KeyID(g.gatewayID())}) {
		t.Errorf("客户端私钥应存入密钥库: %v", sec.ids())
	}
	// 上线时同步一次当时的急停状态（未急停）。
	waitSyncs(t, g, []bool{false})

	// 事件流：配对后的状态变化以 gateway.state 事件发布，最终到 ONLINE。
	sawOnline := false
	for !sawOnline {
		ev := recvEvent(t, events)
		if gc := ev.GetGatewayStateChanged(); gc != nil {
			if gc.GetGatewayId() != g.gatewayID() || ev.GetTopic() != "gateway.state" {
				t.Fatalf("gateway.state 事件不符: %v", ev)
			}
			sawOnline = gc.GetTo() == kernelv1.GatewayState_GATEWAY_STATE_ONLINE
		}
	}

	// 急停与解除都同步到网关。
	if _, err := c.Halt(context.Background(), connect.NewRequest(&kernelv1.HaltRequest{Reason: "e2e"})); err != nil {
		t.Fatal(err)
	}
	waitSyncs(t, g, []bool{false, true})
	if _, err := c.Resume(context.Background(), connect.NewRequest(&kernelv1.ResumeRequest{Reason: "e2e"})); err != nil {
		t.Fatal(err)
	}
	waitSyncs(t, g, []bool{false, true, false})
	// 固定触发一次重复推送（模拟迟到的急停通知）：同一状态多推一次不算状态变化。
	before := len(g.syncs())
	h.ready.Gateways.HaltChanged()
	deadline := time.Now().Add(10 * time.Second)
	for len(g.syncs()) <= before {
		if time.Now().After(deadline) {
			t.Fatalf("模拟迟到的通知后 10s 内没有多出一次同步：通知前 %d 次，原始序列 %v", before, g.syncs())
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitSyncs(t, g, []bool{false, true, false})
	waitGatewayState(t, c, kernelv1.GatewayState_GATEWAY_STATE_ONLINE)

	// 重复配对：配对码已作废，网关拒绝，状态不变。
	_, err := c.PairGateway(context.Background(), connect.NewRequest(&kernelv1.PairGatewayRequest{Name: "二次", Addr: g.addr, PairingCode: g.code.Reveal()}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("配对码作废后再次配对应是 FailedPrecondition，实际 %v", err)
	}
	if strings.Contains(err.Error(), g.code.Reveal()) {
		t.Errorf("错误信息泄露了配对码: %v", err)
	}

	// 有序停机：runDaemon 返回时网关连接必须已断开，且没有残留协程（testsandbox 会检查）。
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	// 内核侧连接已随 Manager.Close 关闭；假网关的服务端协程是异步感知对端关闭的，所以轮询而不是即时断言。
	if n := len(h.ready.Gateways.States()); n != 0 {
		t.Errorf("daemon 停机返回后内核侧不应再持有网关连接: %d", n)
	}
	eventually(t, 5*time.Second, "daemon 停机后网关的心跳流应已断开：停机必须先有序断开网关", func() bool { return !g.live() })
	// 事件流随服务端关闭而结束：排空通道，确保 watch 协程在沙箱清理前确定性退出。
	cancel()
	for range events {
	}
	sec.mu.Lock()
	closed := sec.closed
	sec.mu.Unlock()
	if closed == 0 {
		t.Error("停机时应关闭密钥库")
	}

	rows := readAudit(t, dataDir)
	if countAction(rows, "gateway.pair") != 1 {
		t.Fatalf("gateway.pair 审计应恰有一条: %v", actions(rows))
	}
	for _, r := range rows {
		if r.Action == "gateway.pair" && (r.Actor != "user" || r.Payload["gateway_id"] != g.gatewayID()) {
			t.Errorf("gateway.pair 审计不符: %+v", r)
		}
	}
	assertNoSecret(t, []string{g.code.Reveal(), strings.ReplaceAll(g.code.Reveal(), "-", "")}, logs.String(), rows)
}

// assertNoSecret 断言给定的敏感串不出现在日志与审计里。
func assertNoSecret(t *testing.T, secretsList []string, logText string, rows []auditRow) {
	t.Helper()
	var all strings.Builder
	all.WriteString(logText)
	for _, r := range rows {
		b, err := json.Marshal(r.Payload)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
		all.WriteString(r.Actor + r.Action)
	}
	for _, s := range secretsList {
		if s == "" {
			t.Fatal("测试里的敏感串为空，断言没有意义")
		}
		if strings.Contains(strings.ToLower(all.String()), strings.ToLower(s)) {
			t.Errorf("敏感串 %q… 出现在日志或审计里", s[:4])
		}
	}
}

// 解除配对：断开连接、删除配对记录与私钥、审计 actor = user；再次解除是 NotFound。
func TestDaemonGatewayUnpair(t *testing.T) {
	testsandbox.New(t)
	g := newTestGateway(t)
	sec := newMemSecrets()
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	h := gwDaemon(t, dataDir, sec, logs)
	c := cliClient(t, h)
	pairVia(t, c, g)
	waitGatewayState(t, c, kernelv1.GatewayState_GATEWAY_STATE_ONLINE)
	eventually(t, 10*time.Second, "网关看到存活的心跳流", g.live)

	ctx := context.Background()
	if _, err := c.UnpairGateway(ctx, connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: g.gatewayID()})); err != nil {
		t.Fatalf("UnpairGateway: %v", err)
	}
	if got := gwIDs(t, c); len(got) != 0 {
		t.Errorf("解除配对后列表应为空: %v", got)
	}
	eventually(t, 10*time.Second, "解除配对后网关的心跳流被断开", func() bool { return !g.live() })
	if ids := sec.ids(); len(ids) != 0 {
		t.Errorf("解除配对应删除私钥条目: %v", ids)
	}
	_, err := c.UnpairGateway(ctx, connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: g.gatewayID()}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("再次解除应是 NotFound，实际 %v", err)
	}
	_, err = c.UnpairGateway(ctx, connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: "不合法"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("非法 gateway_id 应是 InvalidArgument，实际 %v", err)
	}
	// 解除后不再重连：给重连退避（默认 1 秒起）足够的时间，网关不应再看到存活的心跳流。
	time.Sleep(1500 * time.Millisecond)
	if g.live() {
		t.Error("解除配对后内核不应再连接该网关")
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	rows := readAudit(t, dataDir)
	if countAction(rows, "gateway.unpair") != 1 {
		t.Fatalf("gateway.unpair 审计应恰有一条: %v", actions(rows))
	}
	for _, r := range rows {
		if r.Action == "gateway.unpair" && r.Actor != "user" {
			t.Errorf("gateway.unpair 的 actor 应为 user: %+v", r)
		}
	}
	assertNoSecret(t, []string{g.code.Reveal()}, logs.String(), rows)
}

// 密钥库未开启（--secrets-backend none）：配对 Fail-Closed 且完全不联系网关；列表仍可读且为空。
func TestDaemonGatewayPairWithoutSecretsFailsClosed(t *testing.T) {
	testsandbox.New(t)
	g := newTestGateway(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}) // 默认 none
	c := cliClient(t, h)
	_, err := c.PairGateway(context.Background(), connect.NewRequest(&kernelv1.PairGatewayRequest{
		Name: "办公室", Addr: g.addr, PairingCode: g.code.Reveal(), ServerFingerprint: g.id.Fingerprint,
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "--secrets-backend") {
		t.Fatalf("没有密钥库时配对应是 FailedPrecondition 并提示配置密钥库，实际 %v", err)
	}
	if strings.Contains(err.Error(), g.code.Reveal()) {
		t.Errorf("错误信息泄露了配对码: %v", err)
	}
	if got := gwIDs(t, c); len(got) != 0 {
		t.Errorf("列表应为空: %v", got)
	}
	if n, p := g.accepted.Load(), g.pairAttempts(); n != 0 || p != 0 {
		t.Errorf("没有密钥库时不得联系网关：连接 %d 次，Pair %d 次", n, p)
	}
	_, err = c.UnpairGateway(context.Background(), connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: g.gatewayID()}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("没有密钥库时解除配对应是 FailedPrecondition，实际 %v", err)
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
}

// 重启：已配对网关自动重连，对账时带上重启前持久化的急停状态；密钥库未开启的重启后网关为 locked，不连接。
func TestDaemonGatewayRestartReconnectsWithHaltState(t *testing.T) {
	testsandbox.New(t)
	g := newTestGateway(t)
	sec := newMemSecrets()
	dataDir := filepath.Join(t.TempDir(), "data")

	h := gwDaemon(t, dataDir, sec, &logBuf{})
	c := cliClient(t, h)
	pairVia(t, c, g)
	waitGatewayState(t, c, kernelv1.GatewayState_GATEWAY_STATE_ONLINE)
	if _, err := c.Halt(context.Background(), connect.NewRequest(&kernelv1.HaltRequest{Reason: "重启前急停"})); err != nil {
		t.Fatal(err)
	}
	waitSyncs(t, g, []bool{false, true})
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "daemon 停机后网关的心跳流应已断开", func() bool { return !g.live() })

	// 无密钥库重启：已配对网关处于 locked，绝不连接。
	before := g.accepted.Load()
	h = startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	c = cliClient(t, h)
	info := gwIDs(t, c)
	if len(info) != 1 || info[0].GetState() != kernelv1.GatewayState_GATEWAY_STATE_LOCKED {
		t.Fatalf("没有密钥库时已配对网关应为 LOCKED: %v", info)
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	if g.accepted.Load() != before {
		t.Error("locked 的网关不得被连接")
	}

	// 带密钥库重启：自动重连，并带着急停状态对账。旧 daemon 已停止、心跳流已断开，base 之后的记录都来自这次重启。
	base := len(g.syncs())
	h = gwDaemon(t, dataDir, sec, &logBuf{})
	c = cliClient(t, h)
	waitGatewayState(t, c, kernelv1.GatewayState_GATEWAY_STATE_ONLINE)
	// 上线以同步被确认为前提，到这里新增记录必然已经存在。按状态变化比较分不清有没有重新同步，所以直接看新增部分。
	if raw := g.syncs(); len(raw) <= base || slices.Contains(raw[base:], false) {
		t.Fatalf("重启后应重新同步且只推送急停状态：base = %d，原始序列 %v", base, raw)
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
}

// gateway_peers 里有不合法的行：拒绝启动（状态未知不等于没有网关），并写 kernel.stop。
func TestDaemonRefusesCorruptGatewayRow(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	err = st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO gateway_peers (gateway_id, name, addr, server_fingerprint, client_cert_pem, client_fingerprint, secret_key_id, enabled, paired_at_ns)
			VALUES ('不是合法的网关标识', 'x', '127.0.0.1:1', 'y', 'z', 'w', 'v', 1, 5)`)
		return e
	})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	err = runRefused(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	if !errors.Is(err, gatewayclient.ErrCorruptPeer) || !strings.Contains(err.Error(), "网关") {
		t.Errorf("错误应指明网关存储不合法: %v", err)
	}
	rows := readAudit(t, dataDir)
	if countAction(rows, "kernel.start") != 1 || countAction(rows, "kernel.stop") != 1 {
		t.Errorf("kernel.start 已写入，拒绝启动也必须写 kernel.stop: %v", actions(rows))
	}
}

// 适配器的错误映射与 actor 约束。
func TestGatewayAdapterErrorMapping(t *testing.T) {
	pairCases := []struct {
		name string
		err  error
		want error
	}{
		{"密钥库不可用", fmt.Errorf("x: %w", gatewayclient.ErrSecretsUnavailable), api.ErrGatewaySecretsUnavailable},
		{"参数不合规", fmt.Errorf("x: %w", gatewayclient.ErrInvalid), api.ErrInvalidArgument},
		{"持久化失败", fmt.Errorf("x: %w", gatewayclient.ErrPairingPersist), api.ErrGatewayPairPersist},
		{"该网关已配对", fmt.Errorf("%w: %w", gatewayclient.ErrPairingPersist, gatewayclient.ErrPeerExists), api.ErrGatewayPairPersist},
		{"网关拒绝", errors.New("gatewayclient: 网关拒绝配对"), api.ErrGatewayPairFailed},
		{"响应与握手不一致", fmt.Errorf("x: %w", gatewayclient.ErrPairingResponse), api.ErrGatewayPairFailed},
		{"Manager 已关闭", gatewayclient.ErrManagerClosed, api.ErrGatewayPairFailed},
		{"取消", context.Canceled, context.Canceled},
	}
	for _, tc := range pairCases {
		if got := mapPairErr(tc.err); !errors.Is(got, tc.want) {
			t.Errorf("mapPairErr(%s) = %v，期望满足 %v", tc.name, got, tc.want)
		}
	}
	if mapPairErr(context.Canceled) == nil || errors.Is(mapPairErr(context.Canceled), api.ErrGatewayPairFailed) {
		t.Error("取消不应被归为配对失败")
	}
	unpairCases := []struct {
		name string
		err  error
		want error
	}{
		{"不存在", gatewayclient.ErrPeerNotFound, api.ErrNotFound},
		{"标识不合法", fmt.Errorf("x: %w", gatewayclient.ErrInvalid), api.ErrInvalidArgument},
		{"密钥库不可用", gatewayclient.ErrSecretsUnavailable, api.ErrGatewaySecretsUnavailable},
		{"私钥清理失败", fmt.Errorf("x: %w", gatewayclient.ErrKeyCleanup), api.ErrGatewayKeyCleanup},
	}
	for _, tc := range unpairCases {
		if got := mapUnpairErr(tc.err); !errors.Is(got, tc.want) {
			t.Errorf("mapUnpairErr(%s) = %v，期望满足 %v", tc.name, got, tc.want)
		}
	}
	if mapUnpairErr(nil) != nil {
		t.Error("nil 应映射为 nil")
	}
	// 其余错误（如行不合法）原样返回，由 api 映射为 Internal。
	raw := fmt.Errorf("x: %w", gatewayclient.ErrCorruptPeer)
	if got := mapUnpairErr(raw); !errors.Is(got, gatewayclient.ErrCorruptPeer) || errors.Is(got, api.ErrNotFound) {
		t.Errorf("未分类错误应原样保留: %v", got)
	}
}

// 适配器与 gatewayclient 对“用户操作”的 actor 口径必须一致：api 恒传 api.ActorUser，网关客户端固定记 PairActor。
func TestGatewayActorsAgree(t *testing.T) {
	if api.ActorUser != gatewayclient.PairActor {
		t.Fatalf("api.ActorUser = %q，gatewayclient.PairActor = %q：配对审计的 actor 口径分叉", api.ActorUser, gatewayclient.PairActor)
	}
	a := &gatewayAdapter{}
	_, err := a.PairGateway(context.Background(), "kernel", api.GatewayPairRequest{})
	if err == nil || !strings.Contains(err.Error(), "actor") {
		t.Errorf("actor 不是 user 时必须拒绝（mgr 为 nil 也不能走到配对）: %v", err)
	}
}

// 状态映射：四个网关客户端状态与 api 状态逐一同名，不认识的值不会被当作 online。
func TestGatewayStateNamesMatch(t *testing.T) {
	for _, s := range []gatewayclient.State{gatewayclient.StateLocked, gatewayclient.StateOffline, gatewayclient.StateReconciling, gatewayclient.StateOnline} {
		info := toGatewayInfo(gatewayclient.Peer{GatewayID: "g", Enabled: true}, s)
		if string(info.State) != string(s) {
			t.Errorf("状态 %q 映射为 %q", s, info.State)
		}
	}
}
