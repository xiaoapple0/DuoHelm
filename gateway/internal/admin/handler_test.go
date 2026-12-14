package admin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

func ctx() context.Context { return context.Background() }

// 调用方传入大写或冒号分隔的指纹时，响应里的指纹字段仍须是 gateway.proto 约定的 64 位小写十六进制。
func TestFingerprintFieldsAreCanonical(t *testing.T) {
	r := newRig(t, func(o *Options) {
		var spaced strings.Builder
		for i, ch := range strings.ToUpper(o.ServerFingerprint) {
			if i > 0 && i%2 == 0 {
				spaced.WriteByte(':')
			}
			spaced.WriteRune(ch)
		}
		o.ServerFingerprint = spaced.String()
	})
	c := r.client()
	pc, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.GetLocalStatus(ctx(), connect.NewRequest(&gatewayv1.GetLocalStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"CreatePairingCode": pc.Msg.GetServerCertFingerprint(), "GetLocalStatus": st.Msg.GetServerCertFingerprint()} {
		if got != r.id.Fingerprint {
			t.Errorf("%s 的指纹 = %q，期望规范化后的 %q", name, got, r.id.Fingerprint)
		}
	}
}

func TestCreatePairingCode(t *testing.T) {
	r := newRig(t)
	c := r.client()
	resp, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	m := resp.Msg
	code, err := gwcrypto.ParsePairingCode(m.GetPairingCode())
	if err != nil {
		t.Fatalf("配对码无法解析: %v", err)
	}
	if !code.MatchesFingerprint(r.id.Fingerprint) {
		t.Fatal("配对码没有内嵌服务端指纹")
	}
	if m.GetServerCertFingerprint() != r.id.Fingerprint || m.GetGatewayId() != r.id.GatewayID {
		t.Fatalf("指纹或网关标识不符: %v", m)
	}
	if want := r.clk.Now().Add(5 * time.Minute).UnixNano(); m.GetExpiresAtNs() != want {
		t.Fatalf("expires_at_ns = %d，期望默认 5 分钟后 %d", m.GetExpiresAtNs(), want)
	}
	if !r.pairing.Active() {
		t.Fatal("创建后应有有效的配对会话")
	}

	// 指定有效期；再次创建作废旧码。
	resp2, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{TtlSeconds: 90}))
	if err != nil {
		t.Fatal(err)
	}
	if want := r.clk.Now().Add(90 * time.Second).UnixNano(); resp2.Msg.GetExpiresAtNs() != want {
		t.Fatalf("expires_at_ns = %d，期望 %d", resp2.Msg.GetExpiresAtNs(), want)
	}
	if resp2.Msg.GetPairingCode() == m.GetPairingCode() {
		t.Fatal("两次创建应得到不同的配对码")
	}
	// 有效期过后配对会话失效（时钟可注入）。
	r.clk.Advance(91 * time.Second)
	if r.pairing.Active() {
		t.Fatal("过期后配对会话应失效")
	}
}

func TestCreatePairingCodeTTLBounds(t *testing.T) {
	r := newRig(t)
	c := r.client()
	for _, secs := range []uint32{3601, 100000, 1 << 31, ^uint32(0)} {
		_, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{TtlSeconds: secs}))
		wantConnectCode(t, err, connect.CodeInvalidArgument)
		if r.pairing.Active() {
			t.Fatalf("ttl %d 被拒绝后不应产生配对会话", secs)
		}
	}
	for _, secs := range []uint32{1, 3600} {
		if _, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{TtlSeconds: secs})); err != nil {
			t.Fatalf("ttl %d 应被接受: %v", secs, err)
		}
	}
}

// 单内核约束：已配对一个内核时拒绝创建配对码，且不留下配对会话；Unpair 之后又可以创建。
func TestSingleKernelConstraint(t *testing.T) {
	r := newRig(t)
	r.addPeer(t, peerFP, "kernel-1")
	c := r.client()
	_, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{}))
	ce := wantConnectErr(t, err, connect.CodeFailedPrecondition)
	if !strings.Contains(ce.Message(), "unpair") {
		t.Fatalf("错误信息应提示先 unpair: %q", ce.Message())
	}
	if r.pairing.Active() {
		t.Fatal("被拒绝的创建不应留下配对会话")
	}
	if _, err := c.Unpair(ctx(), connect.NewRequest(&gatewayv1.UnpairRequest{})); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{})); err != nil {
		t.Fatalf("Unpair 之后应能创建配对码: %v", err)
	}
}

// Unpair：作废未使用的配对码、清空白名单、断开跨机连接（进入失联保护）；幂等。
func TestUnpair(t *testing.T) {
	r := newRig(t)
	r.addPeer(t, peerFP, "kernel-1")
	// 让网关处于“已连接且已同步”的在线状态。
	_ = r.safety.OpenHeartbeat()
	_ = r.safety.Sync(false)
	if r.safety.Snapshot().Isolated {
		t.Fatal("前提不成立：应处于在线状态")
	}
	c := r.client()
	resp, err := c.Unpair(ctx(), connect.NewRequest(&gatewayv1.UnpairRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Msg.GetWasPaired() {
		t.Fatal("was_paired 应为 true")
	}
	if len(r.st.Peers()) != 0 || len(r.st.Fingerprints()) != 0 {
		t.Fatal("白名单应已清空")
	}
	if r.iso.calls.Load() != 1 || !r.safety.Snapshot().Isolated {
		t.Fatalf("应断开跨机连接并进入失联保护: isolate 调用 %d 次，isolated=%v", r.iso.calls.Load(), r.safety.Snapshot().Isolated)
	}
	// 已落盘：重新打开数据目录，白名单仍为空。
	reopened, err := state.Open(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.Peers()) != 0 {
		t.Fatal("白名单清空应已持久化")
	}
	// 幂等：再次调用成功，was_paired 为 false。
	resp, err = c.Unpair(ctx(), connect.NewRequest(&gatewayv1.UnpairRequest{}))
	if err != nil || resp.Msg.GetWasPaired() {
		t.Fatalf("第二次 Unpair = %v, %v，期望成功且 was_paired=false", resp, err)
	}
}

func TestUnpairCancelsPendingPairingCode(t *testing.T) {
	r := newRig(t)
	c := r.client()
	if _, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{})); err != nil {
		t.Fatal(err)
	}
	resp, err := c.Unpair(ctx(), connect.NewRequest(&gatewayv1.UnpairRequest{}))
	if err != nil || resp.Msg.GetWasPaired() {
		t.Fatalf("Unpair = %v, %v", resp, err)
	}
	if r.pairing.Active() {
		t.Fatal("Unpair 应作废未使用的配对码")
	}
}

// 清空白名单落盘失败：返回 Internal、不谎报成功、不断开连接，且错误里没有底层路径。
func TestUnpairPersistFailure(t *testing.T) {
	r := newRig(t, func(o *Options) {
		o.Peers = failPeers{inner: o.Peers, err: errors.New(secretPathErr)}
	})
	r.addPeer(t, peerFP, "kernel-1")
	_, err := r.client().Unpair(ctx(), connect.NewRequest(&gatewayv1.UnpairRequest{}))
	ce := wantConnectErr(t, err, connect.CodeInternal)
	if strings.Contains(ce.Message(), "secret-data-dir") {
		t.Fatalf("错误信息泄露了底层路径: %q", ce.Message())
	}
	if r.iso.calls.Load() != 0 {
		t.Fatal("白名单没清掉时不应断开连接")
	}
	if len(r.st.Peers()) != 1 {
		t.Fatal("落盘失败时白名单应保持不变")
	}
	if !strings.Contains(r.logs.String(), "secret-data-dir") {
		t.Fatal("底层错误应写进本机日志")
	}
}

func TestGetLocalStatus(t *testing.T) {
	r := newRig(t, func(o *Options) {
		hb := time.Date(2026, 12, 14, 11, 59, 58, 0, time.UTC)
		o.LastHeartbeat = func() (time.Time, bool) { return hb, true }
	})
	c := r.client()

	st, err := c.GetLocalStatus(ctx(), connect.NewRequest(&gatewayv1.GetLocalStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	m := st.Msg
	if m.GetGatewayId() != r.id.GatewayID || m.GetVersion() != "test" || m.GetListenAddr() != "0.0.0.0:7443" ||
		m.GetServerCertFingerprint() != r.id.Fingerprint || m.GetServerCertNotAfterNs() != r.id.NotAfter.UnixNano() {
		t.Fatalf("基础字段不符: %v", m)
	}
	if m.GetPaired() || m.PairedKernelFingerprint != nil || m.PairedKernelId != nil || m.PairedAtNs != nil {
		t.Fatalf("未配对时配对字段应为空: %v", m)
	}
	if m.GetPairingCodePending() {
		t.Fatal("尚无配对码")
	}
	if !m.GetState().GetIsolated() || m.GetState().GetHalted() || m.GetState().GetExecutionDisabled() {
		t.Fatalf("初始状态应为失联保护: %v", m.GetState())
	}
	if m.GetGuard().GetMaxCallsPerMinute() != 60 || !slices.Contains(m.GetGuard().GetAllowedMethods(), "duohelm.echo.v1.EchoService/Echo") {
		t.Fatalf("guard = %v", m.GetGuard())
	}
	if m.GetLastHeartbeatAtNs() != time.Date(2026, 12, 14, 11, 59, 58, 0, time.UTC).UnixNano() {
		t.Fatalf("last_heartbeat_at_ns = %d", m.GetLastHeartbeatAtNs())
	}
	if names := pluginNames(m.GetPlugins()); !slices.Equal(names, []string{"sim-echo", "zeta"}) {
		t.Fatalf("插件应按 name 升序: %v", names)
	}

	// 有配对码、已配对、有拒绝计数。
	if _, err := c.CreatePairingCode(ctx(), connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{})); err != nil {
		t.Fatal(err)
	}
	_ = r.safety.Admit("/duohelm.echo.v1.EchoService/Echo") // 失联保护下被拒，计数 +1
	st, err = c.GetLocalStatus(ctx(), connect.NewRequest(&gatewayv1.GetLocalStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !st.Msg.GetPairingCodePending() || st.Msg.GetRejections().GetIsolated() != 1 {
		t.Fatalf("pending=%v rejections=%v", st.Msg.GetPairingCodePending(), st.Msg.GetRejections())
	}
	// 配对码响应里从不出现在状态里（没有任何字段能带出明文）。
	r.addPeer(t, peerFP, "kernel-1")
	st, err = c.GetLocalStatus(ctx(), connect.NewRequest(&gatewayv1.GetLocalStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	m = st.Msg
	if !m.GetPaired() || m.GetPairedKernelFingerprint() != peerFP || m.GetPairedKernelId() != "kernel-1" || m.GetPairedAtNs() != 1_700_000_000_000_000_000 {
		t.Fatalf("配对字段不符: %v", m)
	}
}

func TestGetLocalStatusNoHeartbeatLeavesFieldUnset(t *testing.T) {
	for name, hook := range map[string]func() (time.Time, bool){
		"未提供回调":  nil,
		"从未收到心跳": func() (time.Time, bool) { return time.Time{}, false },
	} {
		r := newRig(t, func(o *Options) { o.LastHeartbeat = hook })
		st, err := r.client().GetLocalStatus(ctx(), connect.NewRequest(&gatewayv1.GetLocalStatusRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if st.Msg.LastHeartbeatAtNs != nil {
			t.Errorf("%s: last_heartbeat_at_ns 应未设置，实际 %d", name, st.Msg.GetLastHeartbeatAtNs())
		}
	}
}

func pluginNames(ps []*gatewayv1.HostedPlugin) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.GetName())
	}
	return out
}

func TestGetGuard(t *testing.T) {
	r := newRig(t)
	resp, err := r.client().GetGuard(ctx(), connect.NewRequest(&gatewayv1.GetGuardRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	def := state.DefaultConfig()
	if resp.Msg.GetGuard().GetMaxCallsPerMinute() != def.MaxCallsPerMinute || !slices.Equal(resp.Msg.GetGuard().GetAllowedMethods(), def.AllowedMethods) {
		t.Fatalf("guard = %v，期望默认配置 %+v", resp.Msg.GetGuard(), def)
	}
}

// 只允许调低：调低成功并持久化；任何放宽或不合法的请求被拒绝，且配置（含磁盘上的）完全不变。
func TestSetGuardOnlyLowers(t *testing.T) {
	r := newRig(t)
	c := r.client()
	set := func(req *gatewayv1.SetGuardRequest) (*gatewayv1.SetGuardResponse, error) {
		resp, err := c.SetGuard(ctx(), connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	def := state.DefaultConfig()

	// 调低上限成功；允许的方法保持不变（未设置的部分不动）。
	got, err := set(&gatewayv1.SetGuardRequest{MaxCallsPerMinute: ptr(uint32(30))})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetGuard().GetMaxCallsPerMinute() != 30 || !slices.Equal(got.GetGuard().GetAllowedMethods(), def.AllowedMethods) {
		t.Fatalf("调低上限后 guard = %v", got.GetGuard())
	}
	// 同值幂等。
	if _, err := set(&gatewayv1.SetGuardRequest{MaxCallsPerMinute: ptr(uint32(30))}); err != nil {
		t.Fatalf("同值应成功: %v", err)
	}

	rejected := map[string]*gatewayv1.SetGuardRequest{
		"放宽上限":     {MaxCallsPerMinute: ptr(uint32(31))},
		"放宽到很大":    {MaxCallsPerMinute: ptr(^uint32(0))},
		"上限为 0":    {MaxCallsPerMinute: ptr(uint32(0))},
		"白名单加入新方法": {AllowedMethods: &gatewayv1.MethodAllowlist{Methods: []string{def.AllowedMethods[0], "duohelm.evil.v1.Evil/Run"}}},
		"白名单全是新方法": {AllowedMethods: &gatewayv1.MethodAllowlist{Methods: []string{"duohelm.evil.v1.Evil/Run"}}},
		"白名单重复":    {AllowedMethods: &gatewayv1.MethodAllowlist{Methods: []string{def.AllowedMethods[0], def.AllowedMethods[0]}}},
		"一项调低一项放宽（整体拒绝，调低的那项也不生效）": {MaxCallsPerMinute: ptr(uint32(10)), AllowedMethods: &gatewayv1.MethodAllowlist{Methods: []string{"duohelm.evil.v1.Evil/Run"}}},
	}
	for name, req := range rejected {
		_, err := set(req)
		wantConnectCode(t, err, connect.CodeInvalidArgument)
		if cur := r.st.Config(); cur.MaxCallsPerMinute != 30 || !slices.Equal(cur.AllowedMethods, def.AllowedMethods) {
			t.Fatalf("%s：被拒绝后配置不应改变，实际 %+v", name, cur)
		}
	}

	// 调低白名单为子集成功；随后原来的方法就不能加回来了（放宽）。
	subset := def.AllowedMethods[:1]
	got, err = set(&gatewayv1.SetGuardRequest{AllowedMethods: &gatewayv1.MethodAllowlist{Methods: subset}})
	if err != nil || !slices.Equal(got.GetGuard().GetAllowedMethods(), subset) || got.GetGuard().GetMaxCallsPerMinute() != 30 {
		t.Fatalf("调低白名单 = %v, %v", got, err)
	}
	_, err = set(&gatewayv1.SetGuardRequest{AllowedMethods: &gatewayv1.MethodAllowlist{Methods: def.AllowedMethods}})
	wantConnectCode(t, err, connect.CodeInvalidArgument)

	// 已落盘。
	reopened, err := state.Open(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg := reopened.Config(); cfg.MaxCallsPerMinute != 30 || !slices.Equal(cfg.AllowedMethods, subset) {
		t.Fatalf("重新打开后 guard = %+v", cfg)
	}
	// 生效：被移出白名单的方法被 guard 拒绝（经真实 Safety 裁决）。
	_ = r.safety.OpenHeartbeat()
	_ = r.safety.Sync(false)
	if err := r.safety.Admit("/" + def.AllowedMethods[1]); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("被移出白名单的方法应 PermissionDenied: %v", err)
	}
}

// allowed_methods 消息已设置但为空表示清空白名单；消息未设置表示不修改。
func TestSetGuardEmptyAllowlistClears(t *testing.T) {
	r := newRig(t)
	c := r.client()
	resp, err := c.SetGuard(ctx(), connect.NewRequest(&gatewayv1.SetGuardRequest{}))
	if err != nil || len(resp.Msg.GetGuard().GetAllowedMethods()) != len(state.DefaultConfig().AllowedMethods) {
		t.Fatalf("空请求应保持原状: %v, %v", resp, err)
	}
	resp, err = c.SetGuard(ctx(), connect.NewRequest(&gatewayv1.SetGuardRequest{AllowedMethods: &gatewayv1.MethodAllowlist{}}))
	if err != nil || len(resp.Msg.GetGuard().GetAllowedMethods()) != 0 {
		t.Fatalf("空白名单应清空: %v, %v", resp, err)
	}
	if cfg := r.st.Config(); len(cfg.AllowedMethods) != 0 {
		t.Fatalf("清空应已生效: %+v", cfg)
	}
}

// 持久化失败：Internal、配置不变、错误里没有底层路径。
func TestSetGuardPersistFailure(t *testing.T) {
	fs := &failStore{}
	r := newRig(t, func(o *Options) {
		fs.ConfigStore = o.Peers.(*state.Store)
		g, err := guard.New(fs, nil)
		if err != nil {
			t.Fatal(err)
		}
		o.Guard = g
	})
	fs.fail.Store(true)
	_, err := r.client().SetGuard(ctx(), connect.NewRequest(&gatewayv1.SetGuardRequest{MaxCallsPerMinute: ptr(uint32(5))}))
	ce := wantConnectErr(t, err, connect.CodeInternal)
	if strings.Contains(ce.Message(), "secret-data-dir") {
		t.Fatalf("错误信息泄露了底层路径: %q", ce.Message())
	}
	if r.st.Config().MaxCallsPerMinute != 60 {
		t.Fatal("落盘失败时配置应保持不变")
	}
}

func TestSetExecutionDisabled(t *testing.T) {
	r := newRig(t)
	c := r.client()
	_ = r.safety.OpenHeartbeat()
	_ = r.safety.Sync(false)
	if err := r.safety.Admit("/duohelm.echo.v1.EchoService/Echo"); err != nil {
		t.Fatalf("前提不成立：在线时应放行: %v", err)
	}

	resp, err := c.SetExecutionDisabled(ctx(), connect.NewRequest(&gatewayv1.SetExecutionDisabledRequest{Disabled: true}))
	if err != nil || !resp.Msg.GetExecutionDisabled() {
		t.Fatalf("打开 = %v, %v", resp, err)
	}
	if err := r.safety.Admit("/duohelm.echo.v1.EchoService/Echo"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("打开后调用应 FailedPrecondition: %v", err)
	}
	// 持久化：重新打开数据目录仍是禁止执行。
	reopened, err := state.Open(r.dir)
	if err != nil || !reopened.Config().ExecutionDisabled {
		t.Fatalf("开关应已持久化: %v", err)
	}
	// 幂等。
	if resp, err := c.SetExecutionDisabled(ctx(), connect.NewRequest(&gatewayv1.SetExecutionDisabledRequest{Disabled: true})); err != nil || !resp.Msg.GetExecutionDisabled() {
		t.Fatalf("重复打开 = %v, %v", resp, err)
	}
	resp, err = c.SetExecutionDisabled(ctx(), connect.NewRequest(&gatewayv1.SetExecutionDisabledRequest{Disabled: false}))
	if err != nil || resp.Msg.GetExecutionDisabled() {
		t.Fatalf("关闭 = %v, %v", resp, err)
	}
	if err := r.safety.Admit("/duohelm.echo.v1.EchoService/Echo"); err != nil {
		t.Fatalf("关闭后应放行: %v", err)
	}
}

// 打开“禁止执行”失败时必须报错且开关保持关闭：不能让管理员以为已经禁止执行。
func TestSetExecutionDisabledPersistFailure(t *testing.T) {
	fs := &failStore{}
	r := newRig(t, func(o *Options) {
		fs.ConfigStore = o.Peers.(*state.Store)
		g, err := guard.New(fs, nil)
		if err != nil {
			t.Fatal(err)
		}
		o.Guard = g
	})
	fs.fail.Store(true)
	_, err := r.client().SetExecutionDisabled(ctx(), connect.NewRequest(&gatewayv1.SetExecutionDisabledRequest{Disabled: true}))
	ce := wantConnectErr(t, err, connect.CodeInternal)
	if strings.Contains(ce.Message(), "secret-data-dir") {
		t.Fatalf("错误信息泄露了底层路径: %q", ce.Message())
	}
	if r.st.Config().ExecutionDisabled {
		t.Fatal("落盘失败时开关应保持原值")
	}
}
