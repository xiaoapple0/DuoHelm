package server

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// pairedClient 返回一个已配对的内核客户端。
func (g *gw) pairedClient(t *testing.T) *client {
	t.Helper()
	cert := kernelCert(t)
	g.pair(t, cert)
	return g.kernel(t, cert)
}

// goOnline 让内核建立心跳并同步，网关解除失联保护。
func (g *gw) goOnline(t *testing.T, c *client) *hb {
	t.Helper()
	h := c.openHeartbeat(t)
	if resp := c.sync(t, false); resp.GetState().GetIsolated() {
		t.Fatal("同步后仍处于失联保护")
	}
	return h
}

// 验收：未配对（未出示证书）的连接只能调 Pair，其余控制面与转发调用一律 Unauthenticated，且后端从未被触达。
func TestUnpairedConnectionOnlyCallsPair(t *testing.T) {
	g := newGW(t, nil)
	c := g.anon(t)
	ctx := rpcCtx(t)

	_, err := c.Control.GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{})
	wantCode(t, err, codes.Unauthenticated, "")
	_, err = c.Control.SyncSafetyState(ctx, &gatewayv1.SyncSafetyStateRequest{ReconcileNonce: "n"})
	wantCode(t, err, codes.Unauthenticated, "")
	stream, err := c.Control.Heartbeat(ctx)
	if err == nil {
		if err = stream.Send(&gatewayv1.HeartbeatPing{Seq: 1}); err == nil || errors.Is(err, io.EOF) {
			_, err = stream.Recv()
		}
	}
	wantCode(t, err, codes.Unauthenticated, "")
	_, err = c.echo(t, "x")
	wantCode(t, err, codes.Unauthenticated, "")
	_, err = c.Plugin.Health(ctx, &pluginv1.HealthRequest{})
	wantCode(t, err, codes.Unauthenticated, "")
	if n := g.backend.conns.Load(); n != 0 {
		t.Fatalf("被拒绝的调用触达了后端 %d 次", n)
	}

	// Pair 本身可以到达处理器，但握手没有客户端证书。
	_, err = c.Control.Pair(ctx, &gatewayv1.PairRequest{PairingCode: "x", KernelId: "k"})
	wantCode(t, err, codes.Unauthenticated, "")
}

// 验收：没有配对会话时，出示了未知证书的连接在握手阶段就被拒绝。
func TestUnknownCertRejectedWithoutPairingSession(t *testing.T) {
	g := newGW(t, nil)
	c := g.kernel(t, kernelCert(t))
	_, err := c.Control.Pair(rpcCtx(t), &gatewayv1.PairRequest{PairingCode: "x", KernelId: "k"})
	if err == nil {
		t.Fatal("未知证书不应能完成握手")
	}
	if got := status.Code(err); got != codes.Unavailable {
		t.Fatalf("状态码 = %v，期望 Unavailable（握手失败）", got)
	}
}

// 完整配对流程：错配对码被拒且日志不含配对码；正确配对后，在同步前仍拒收转发，同步后恢复。
func TestPairThenForward(t *testing.T) {
	g := newGW(t, nil)
	cert := kernelCert(t)
	iss, err := g.pairing.CreatePairingCode(0)
	if err != nil {
		t.Fatal(err)
	}
	code := iss.Code.Reveal()
	c := g.kernel(t, cert)
	ctx := rpcCtx(t)

	_, err = c.Control.Pair(ctx, &gatewayv1.PairRequest{PairingCode: "ABCD-EFGH", KernelId: "kernel-a"})
	if got := status.Code(err); got != codes.InvalidArgument && got != codes.PermissionDenied {
		t.Fatalf("错配对码状态码 = %v", got)
	}
	resp, err := c.Control.Pair(ctx, &gatewayv1.PairRequest{PairingCode: code, KernelId: "kernel-a"})
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if resp.GetGatewayId() != g.id.GatewayID || resp.GetServerCertFingerprint() != g.id.Fingerprint {
		t.Fatalf("Pair 响应 = %+v", resp)
	}
	// 配对码已销毁：再用同一个码被拒。
	_, err = c.Control.Pair(ctx, &gatewayv1.PairRequest{PairingCode: code, KernelId: "kernel-a"})
	if err == nil {
		t.Fatal("重用配对码应被拒绝")
	}
	if strings.Contains(g.logs.String(), code) {
		t.Fatal("日志泄露了配对码")
	}

	// 配对完成但还没有心跳与同步：转发被失联保护拒收。
	_, err = c.echo(t, "hi")
	wantCode(t, err, codes.Unavailable, msgIsolated)
	g.goOnline(t, c)
	got, err := c.echo(t, "hi")
	if err != nil || got.GetMessage() != "hi" || got.GetPid() == 0 {
		t.Fatalf("Echo = %+v, %v", got, err)
	}
}

// 验收：心跳超时后立即拒收（含积压请求），迟到的心跳不能复活，重连未同步前仍拒收，SyncSafetyState 后恢复。
func TestHeartbeatTimeoutRejectsBacklogUntilResync(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	h := g.goOnline(t, c)
	if _, err := c.echo(t, "ok"); err != nil {
		t.Fatalf("在线时应放行: %v", err)
	}

	g.clock.Advance(DefaultHeartbeatTimeout) // 恰好到达超时
	_, err := c.echo(t, "backlog")
	wantCode(t, err, codes.Unavailable, msgIsolated)

	// 迟到的心跳：流以 Unavailable 结束，且不能解除保护。
	_, err = h.ping()
	wantCode(t, err, codes.Unavailable, "")
	_, err = c.echo(t, "after-late-ping")
	wantCode(t, err, codes.Unavailable, msgIsolated)

	// 重连：新建心跳流但尚未同步，仍拒收。
	h2 := c.openHeartbeat(t)
	_, err = c.echo(t, "reconnected-not-synced")
	wantCode(t, err, codes.Unavailable, msgIsolated)
	if _, err := h2.ping(); err != nil {
		t.Fatal(err)
	}
	_, err = c.echo(t, "still-not-synced")
	wantCode(t, err, codes.Unavailable, msgIsolated)

	if resp := c.sync(t, false); resp.GetState().GetIsolated() {
		t.Fatal("同步后应解除失联保护")
	}
	if got, err := c.echo(t, "recovered"); err != nil || got.GetMessage() != "recovered" {
		t.Fatalf("同步后应恢复转发: %+v, %v", got, err)
	}
	if n := g.backend.conns.Load(); n != 2 {
		t.Fatalf("后端被触达 %d 次，期望只有两次放行的调用", n)
	}
}

// 心跳流断开立即进入失联保护。
func TestHeartbeatStreamDropIsolates(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	h := g.goOnline(t, c)
	if _, err := c.echo(t, "ok"); err != nil {
		t.Fatal(err)
	}
	h.cancel()
	eventually(t, "心跳流断开后进入失联保护", func() bool { return g.s.Snapshot().Isolated })
	_, err := c.echo(t, "after-drop")
	wantCode(t, err, codes.Unavailable, msgIsolated)
}

// 新流取代旧流：旧流以 Aborted 结束，网关回到失联保护，直到新流完成同步。
func TestNewHeartbeatSupersedesOld(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	h1 := g.goOnline(t, c)
	h2 := c.openHeartbeat(t)

	_, err := h1.ping()
	wantCode(t, err, codes.Aborted, "")
	_, err = c.echo(t, "x")
	wantCode(t, err, codes.Unavailable, msgIsolated)
	c.sync(t, false)
	if _, err := c.echo(t, "x"); err != nil {
		t.Fatal(err)
	}
	// 旧流结束不能误伤新流。
	if _, err := h2.ping(); err != nil {
		t.Fatalf("新流应继续存活: %v", err)
	}
}

// 验收：急停与本地禁止执行经 gRPC 返回正确错误码，Pong 与快照反映状态。
func TestHaltedAndExecutionDisabledOverGRPC(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	h := g.goOnline(t, c)

	if resp := c.sync(t, true); !resp.GetState().GetHalted() || resp.GetState().GetIsolated() {
		t.Fatalf("急停同步快照 = %+v", resp.GetState())
	}
	_, err := c.echo(t, "x")
	wantCode(t, err, codes.FailedPrecondition, msgHalted)
	_, err = c.Plugin.Health(rpcCtx(t), &pluginv1.HealthRequest{})
	wantCode(t, err, codes.FailedPrecondition, msgHalted)
	if pong, err := h.ping(); err != nil || !pong.GetState().GetHalted() {
		t.Fatalf("Pong = %+v, %v", pong, err)
	}

	c.sync(t, false)
	if err := g.guard.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	_, err = c.echo(t, "x")
	wantCode(t, err, codes.FailedPrecondition, msgDisabled)
	if pong, err := h.ping(); err != nil || !pong.GetState().GetExecutionDisabled() {
		t.Fatalf("Pong = %+v, %v", pong, err)
	}
	if err := g.guard.SetExecutionDisabled(false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.echo(t, "x"); err != nil {
		t.Fatalf("解除禁止后应恢复: %v", err)
	}

	resp := c.sync(t, false)
	r := resp.GetRejections()
	if r.GetHalted() != 2 || r.GetExecutionDisabled() != 1 {
		t.Fatalf("拒绝计数 = %+v", r)
	}
}

// 白名单与频次兜底经 gRPC 生效。
func TestGuardWhitelistAndRateOverGRPC(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	two := uint32(2)
	if _, err := g.guard.Lower(guard.Lowering{MaxCallsPerMinute: &two}); err != nil {
		t.Fatal(err)
	}
	h := g.goOnline(t, c)

	if _, err := c.Plugin.Health(rpcCtx(t), &pluginv1.HealthRequest{}); err != nil {
		t.Fatalf("默认白名单应放行 Health: %v", err)
	}
	_, err := c.Plugin.Shutdown(rpcCtx(t), &pluginv1.ShutdownRequest{}) // 不在白名单，且不占额度
	wantCode(t, err, codes.PermissionDenied, "")
	if _, err := c.echo(t, "x"); err != nil {
		t.Fatalf("第 2 次放行的调用应通过: %v", err)
	}
	_, err = c.echo(t, "x")
	wantCode(t, err, codes.PermissionDenied, "")
	// 分步推进并保活，窗口滑出后恢复。
	for range 7 {
		g.clock.Advance(10 * time.Second)
		if _, err := h.ping(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.echo(t, "x"); err != nil {
		t.Fatalf("窗口滑出后应恢复: %v", err)
	}
	if r := g.s.Rejections(); r.NotAllowed != 1 || r.RateLimited != 1 {
		t.Fatalf("拒绝计数 = %+v", r)
	}
}

// 控制面方法在失联保护期间可用（它们是解除保护的途径）；GetGatewayStatus 返回完整状态。
func TestControlMethodsWorkWhileIsolated(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	resp, err := c.Control.GetGatewayStatus(rpcCtx(t), &gatewayv1.GetGatewayStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetGatewayId() != g.id.GatewayID || resp.GetVersion() != "test" || !resp.GetState().GetIsolated() {
		t.Fatalf("状态 = %+v", resp)
	}
	def := state.DefaultConfig()
	if len(resp.GetGuard().GetAllowedMethods()) != len(def.AllowedMethods) || resp.GetGuard().GetMaxCallsPerMinute() != def.MaxCallsPerMinute {
		t.Fatalf("限额 = %+v", resp.GetGuard())
	}
	if ps := resp.GetPlugins(); len(ps) != 1 || ps[0].GetState() != gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_ACTIVE {
		t.Fatalf("托管插件 = %+v", ps)
	}
	hb := c.openHeartbeat(t)
	if pong, err := hb.ping(); err != nil || !pong.GetState().GetIsolated() || pong.GetPingSentAtNs() != 42 || pong.GetSeq() != hb.seq {
		t.Fatalf("Pong = %+v, %v", pong, err)
	}
}

func TestSyncNonceValidationAndEcho(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	g.goOnline(t, c)
	for _, n := range []string{"", strings.Repeat("a", maxNonceBytes+1)} {
		_, err := c.Control.SyncSafetyState(rpcCtx(t), &gatewayv1.SyncSafetyStateRequest{ReconcileNonce: n})
		wantCode(t, err, codes.InvalidArgument, "")
	}
	resp, err := c.Control.SyncSafetyState(rpcCtx(t), &gatewayv1.SyncSafetyStateRequest{ReconcileNonce: strings.Repeat("a", maxNonceBytes)})
	if err != nil || resp.GetReconcileNonce() != strings.Repeat("a", maxNonceBytes) {
		t.Fatalf("nonce 应原样回显: %+v, %v", resp, err)
	}
	if len(resp.GetPlugins()) != 1 {
		t.Fatalf("同步响应应含托管插件摘要: %+v", resp.GetPlugins())
	}
}

// 没有存活心跳流时 SyncSafetyState 仍成功，但不解除失联保护（与 gateway.proto 一致）。
func TestSyncWithoutHeartbeatDoesNotLift(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	if resp := c.sync(t, false); !resp.GetState().GetIsolated() {
		t.Fatal("没有心跳流时不应解除失联保护")
	}
	c.openHeartbeat(t)
	_, err := c.echo(t, "x")
	wantCode(t, err, codes.Unavailable, msgIsolated)
}

func TestHeartbeatSeqValidation(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	for name, seqs := range map[string][]uint64{"零": {0}, "重复": {1, 1}, "回退": {5, 4}} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream, err := c.Control.Heartbeat(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var last error
			for _, s := range seqs {
				if err := stream.Send(&gatewayv1.HeartbeatPing{Seq: s}); err != nil {
					last = err
					break
				}
				_, last = stream.Recv()
			}
			if last != nil && !errors.Is(last, io.EOF) {
				wantCode(t, last, codes.InvalidArgument, "")
				return
			}
			_, err = stream.Recv()
			wantCode(t, err, codes.InvalidArgument, "")
		})
	}
}

// unpair（白名单移除）后：已建立的心跳流在下一条 Ping 以 Unauthenticated 结束，转发调用立即 Unauthenticated。
func TestUnpairInvalidatesEstablishedConnection(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	h := g.goOnline(t, c)
	if _, err := g.st.ClearPeers(); err != nil {
		t.Fatal(err)
	}
	_, err := c.echo(t, "x")
	wantCode(t, err, codes.Unauthenticated, "")
	_, err = h.ping()
	wantCode(t, err, codes.Unauthenticated, "")
	eventually(t, "心跳流结束后进入失联保护", func() bool { return g.s.Snapshot().Isolated })
}

// Server.Isolate 立即结束心跳流并进入失联保护（供 unpair 接线使用）。
func TestServerIsolate(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	h := g.goOnline(t, c)
	g.srv.Isolate()
	_, err := c.echo(t, "x")
	wantCode(t, err, codes.Unavailable, msgIsolated)
	_, err = h.ping()
	wantCode(t, err, codes.Aborted, "")
}

// 已知服务上的未知方法、以及网关自身命名空间下的方法同样落入转发层：必须仍经 Admit 裁决，且永远不转发给后端。
func TestGatewayNamespaceMethodsNeverForwarded(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	methods := []string{
		"/duohelm.gateway.v1.GatewayControlService/Bogus",
		"/duohelm.gateway.v1.GatewayAdminService/SetExecutionDisabled",
	}
	invoke := func(m string) error {
		return c.cc.Invoke(rpcCtx(t), m, &gatewayv1.GetGatewayStatusRequest{}, &gatewayv1.GetGatewayStatusResponse{})
	}
	for _, m := range methods { // 失联保护期间：被 Admit 拒绝，不因前缀豁免
		wantCode(t, invoke(m), codes.Unavailable, msgIsolated)
	}
	g.goOnline(t, c)
	for _, m := range methods { // 不在白名单
		wantCode(t, invoke(m), codes.PermissionDenied, "")
	}
	cfg := g.st.Config()
	for _, m := range methods {
		cfg.AllowedMethods = append(cfg.AllowedMethods, strings.TrimPrefix(m, "/"))
	}
	if err := g.st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, m := range methods { // 即使被配置进白名单，转发层也拒绝
		wantCode(t, invoke(m), codes.Unimplemented, "")
	}
	if n := g.backend.conns.Load(); n != 0 {
		t.Fatalf("网关命名空间的方法触达了后端 %d 次", n)
	}
}

// 流式调用与生命周期探活经转发层透传。
func TestForwardStreamAndLifecycle(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	g.goOnline(t, c)

	ctx := rpcCtx(t)
	stream, err := c.Echo.EchoStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"a", "b", "c"} {
		if err := stream.Send(&echov1.EchoStreamRequest{Message: m}); err != nil {
			t.Fatal(err)
		}
		got, err := stream.Recv()
		if err != nil || got.GetMessage() != m {
			t.Fatalf("EchoStream 回显 = %+v, %v", got, err)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("流应正常结束，得到 %v", err)
	}
	if h, err := c.Plugin.Health(ctx, &pluginv1.HealthRequest{}); err != nil || !h.GetReady() {
		t.Fatalf("Health = %+v, %v", h, err)
	}
}

// 客户端取消转发中的调用会取消后端调用，不泄漏。
func TestForwardCancelPropagates(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	g.goOnline(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := c.Echo.Echo(ctx, &echov1.EchoRequest{Message: "slow", DelayMs: 5000})
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("状态码 = %v（%v），期望 DeadlineExceeded", got, err)
	}
}

const leakSecret = "S3CR3T-token-0xDEADBEEF"

// leakyBackend 的各个层面都在错误文本里带密钥：取连接失败、建流失败、应答阶段的 gRPC 状态错误。
type leakyBackend struct{ mode string }

func (l leakyBackend) Conn(context.Context) (grpc.ClientConnInterface, error) {
	if l.mode == "conn" {
		return nil, errors.New("dial plugin: password=" + leakSecret)
	}
	return leakyConn(l), nil
}
func (leakyBackend) Plugins() []*gatewayv1.HostedPlugin { return nil }

type leakyConn struct{ mode string }

func (leakyConn) Invoke(context.Context, string, any, any, ...grpc.CallOption) error {
	return errors.New("unused")
}

func (l leakyConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	if l.mode == "newstream" {
		return nil, status.Error(codes.InvalidArgument, "bad credentials token="+leakSecret)
	}
	return leakyStream{}, nil
}

type leakyStream struct{ grpc.ClientStream }

func (leakyStream) SendMsg(any) error { return nil }
func (leakyStream) CloseSend() error  { return nil }
func (leakyStream) RecvMsg(any) error {
	return status.Error(codes.PermissionDenied, "db password="+leakSecret)
}
func (leakyStream) Context() context.Context { return context.Background() }

// 验收：转发错误不泄露密钥——后端各层的错误文本都不会出现在客户端错误或网关日志里，状态码仍保留。
func TestForwardErrorsDoNotLeakSecrets(t *testing.T) {
	cases := []struct {
		mode string
		want codes.Code
	}{
		{"conn", codes.Unavailable},
		{"newstream", codes.InvalidArgument},
		{"recv", codes.PermissionDenied},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			g := newGW(t, func(Backend) Backend { return leakyBackend{mode: tc.mode} })
			c := g.pairedClient(t)
			g.goOnline(t, c)
			_, err := c.echo(t, "x")
			wantCode(t, err, tc.want, "")
			if strings.Contains(err.Error(), leakSecret) || strings.Contains(err.Error(), "password") || strings.Contains(err.Error(), "token") {
				t.Fatalf("错误泄露了后端文本: %v", err)
			}
			if st := status.Convert(err); len(st.Details()) != 0 {
				t.Fatalf("不应转发状态详情: %v", st.Details())
			}
			if strings.Contains(g.logs.String(), leakSecret) {
				t.Fatal("网关日志泄露了密钥")
			}
		})
	}
}

// 后端关闭后，转发返回固定的 Unavailable，其余控制面不受影响。
func TestBackendClosed(t *testing.T) {
	var eb *EchoBackend
	g := newGW(t, func(b Backend) Backend { eb = b.(*EchoBackend); return b })
	c := g.pairedClient(t)
	g.goOnline(t, c)
	eb.Close()
	_, err := c.echo(t, "x")
	wantCode(t, err, codes.Unavailable, "gateway: 后端不可用")
	resp, err := c.Control.GetGatewayStatus(rpcCtx(t), &gatewayv1.GetGatewayStatusRequest{})
	if err != nil || resp.GetPlugins()[0].GetState() != gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_STOPPED {
		t.Fatalf("状态 = %+v, %v", resp, err)
	}
	if _, err := eb.Conn(context.Background()); err == nil {
		t.Fatal("关闭后的后端不应再提供连接")
	}
	eb.Close() // 幂等
}

// 真实回环 TCP 上的同一条链路：Serve 接受 net.Listener，mTLS 与转发行为与内存管道一致。
func TestServeOverLoopbackTCP(t *testing.T) {
	g := newGW(t, nil)
	cert := kernelCert(t)
	g.pair(t, cert)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = g.srv.Serve(lis)
	}()
	defer func() {
		g.srv.Stop()
		<-done
	}()

	cfg, err := gwcrypto.NewPinnedClientTLSConfig(cert, g.id.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	cc, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	c := &client{cc: cc, Control: gatewayv1.NewGatewayControlServiceClient(cc), Echo: echov1.NewEchoServiceClient(cc)}
	c.openHeartbeat(t)
	c.sync(t, false)
	if got, err := c.echo(t, "tcp"); err != nil || got.GetMessage() != "tcp" {
		t.Fatalf("Echo = %+v, %v", got, err)
	}

	// 固定了错误服务端指纹的客户端握手失败。
	bad, err := gwcrypto.NewPinnedClientTLSConfig(cert, strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	cc2, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(bad)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc2.Close() }()
	_, err = gatewayv1.NewGatewayControlServiceClient(cc2).GetGatewayStatus(rpcCtx(t), &gatewayv1.GetGatewayStatusRequest{})
	wantCode(t, err, codes.Unavailable, "")
}

// Stop 之后网关进入失联保护。
func TestStopIsolates(t *testing.T) {
	g := newGW(t, nil)
	c := g.pairedClient(t)
	g.goOnline(t, c)
	g.srv.Stop()
	if !g.s.Snapshot().Isolated {
		t.Fatal("Stop 之后应处于失联保护")
	}
}

func TestNewServerRejectsIncompleteConfig(t *testing.T) {
	g := newGW(t, nil)
	good := ServerConfig{
		Safety: g.s, Pairing: g.pairing, Peers: g.st, Backend: g.backend, TLS: &tls.Config{MinVersion: tls.VersionTLS13}, GatewayID: g.id.GatewayID,
	}
	if _, err := NewServer(good); err != nil {
		t.Fatalf("完整配置应通过: %v", err)
	}
	mutations := map[string]func(*ServerConfig){
		"Safety": func(c *ServerConfig) { c.Safety = nil }, "Pairing": func(c *ServerConfig) { c.Pairing = nil },
		"Peers": func(c *ServerConfig) { c.Peers = nil }, "Backend": func(c *ServerConfig) { c.Backend = nil },
		"TLS": func(c *ServerConfig) { c.TLS = nil }, "GatewayID": func(c *ServerConfig) { c.GatewayID = "" },
	}
	for name, m := range mutations {
		cfg := good
		m(&cfg)
		if _, err := NewServer(cfg); err == nil {
			t.Errorf("缺少 %s 应被拒绝", name)
		}
	}
}
