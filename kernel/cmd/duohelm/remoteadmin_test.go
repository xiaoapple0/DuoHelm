package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/remote"
)

// 本文件测试本机 RemoteAdminService 的 daemon 适配器（Issue #86 R3b）：真实 runDaemon + 真实 HTTPS 监听（自签 CA，只监听 127.0.0.1）+
// 真实配对 / 确认码 / 吊销，以及“远程端口上没有这个服务”的结构性边界。沙箱、离线、不碰真实密钥库。

var remoteAdminProcedures = []string{
	kernelv1connect.RemoteAdminServiceEnableProcedure,
	kernelv1connect.RemoteAdminServiceDisableProcedure,
	kernelv1connect.RemoteAdminServiceGetRemoteStatusProcedure,
	kernelv1connect.RemoteAdminServiceCreatePairingProcedure,
	kernelv1connect.RemoteAdminServiceListDevicesProcedure,
	kernelv1connect.RemoteAdminServiceRevokeDeviceProcedure,
	kernelv1connect.RemoteAdminServiceCreateConfirmCodeProcedure,
}

func newRemoteAdminClient(t *testing.T, st apistate.State, token string) kernelv1connect.RemoteAdminServiceClient {
	t.Helper()
	tr := netguard.NewTransport()
	t.Cleanup(tr.CloseIdleConnections)
	header := map[string]string{api.ClientHeader: "cli"}
	if token != "" {
		header["Authorization"] = "Bearer " + token
	}
	return kernelv1connect.NewRemoteAdminServiceClient(&http.Client{Transport: headerTransport{base: tr, header: header}}, "http://"+st.Addr)
}

func adminCtx() context.Context { return context.Background() }

// 完整流程：未启用 → 启用（热生效）→ 配对（真实兑换）→ 确认码 → 吊销 → 停用；远程端口对本服务一律 404；审计不含任何凭证。
func TestRemoteAdminE2EFullFlowAndRemotePort404(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}, logs.logger())
	st, token := h.ready.APIState, h.ready.APIState.Token
	admin := newRemoteAdminClient(t, st, token)
	local := cliClient(t, h)
	ctx := adminCtx()

	// 没有 Token 的本机请求被守卫拒绝。
	_, err := newRemoteAdminClient(t, st, "").GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
	wantCode(t, "无 Token GetRemoteStatus", err, connect.CodeUnauthenticated)

	// 默认未启用、未运行。
	res, err := admin.GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if s := res.Msg.GetStatus(); s.GetEnabled() || s.GetRunning() || s.GetDeviceCount() != 0 {
		t.Fatalf("默认状态 = %v", s)
	}
	// 未运行时不能配对 / 生成确认码。
	_, err = admin.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: "x", Role: kernelv1.RemoteRole_REMOTE_ROLE_OPS}))
	wantCode(t, "未运行 CreatePairing", err, connect.CodeFailedPrecondition)
	_, err = admin.CreateConfirmCode(ctx, connect.NewRequest(&kernelv1.CreateConfirmCodeRequest{}))
	wantCode(t, "未运行 CreateConfirmCode", err, connect.CodeFailedPrecondition)

	// 非法启用请求：只给证书、非法地址 → InvalidArgument，且不落库。
	_, err = admin.Enable(ctx, connect.NewRequest(&kernelv1.EnableRequest{ListenAddr: loopAddr(freePort(t)), TlsCertPath: "/c.pem"}))
	wantCode(t, "只给证书的 Enable", err, connect.CodeInvalidArgument)
	_, err = admin.Enable(ctx, connect.NewRequest(&kernelv1.EnableRequest{ListenAddr: "not-an-addr"}))
	wantCode(t, "非法地址的 Enable", err, connect.CodeInvalidArgument)
	if s, err := h.ready.RemoteStore.GetSettings(ctx); err != nil || s.Enabled {
		t.Fatalf("失败的 Enable 不得落库：%+v %v", s, err)
	}

	// 启用：监听器热生效，状态带 CA。
	addr := loopAddr(freePort(t))
	en, err := admin.Enable(ctx, connect.NewRequest(&kernelv1.EnableRequest{ListenAddr: addr}))
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if s := en.Msg.GetStatus(); !s.GetEnabled() || !s.GetRunning() || s.GetActualAddr() != addr || s.GetNonLoopback() || s.GetCaCertPem() == "" {
		t.Fatalf("Enable 后状态 = %v", s)
	}
	if msg := remoteStartProblem(h.ready.Remote.Status(), addr, logs.String()); msg != "" {
		t.Fatal("Enable 应让控制器真实监听：" + msg)
	}
	ca := []byte(en.Msg.GetStatus().GetCaCertPem())

	// 配对：链接指向实际监听地址，真实兑换得到 Cookie。
	pair := func(role kernelv1.RemoteRole, name string) (string, remoteDevice) {
		t.Helper()
		pr, err := admin.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: name, Role: role}))
		if err != nil {
			t.Fatalf("CreatePairing(%s): %v", name, err)
		}
		u, err := url.Parse(pr.Msg.GetPairUrl())
		if err != nil || u.Scheme != "https" || u.Host != addr || !strings.HasPrefix(u.Path, remote.PairPathPrefix) {
			t.Fatalf("配对链接 = %q（%v）", pr.Msg.GetPairUrl(), err)
		}
		tok := strings.TrimPrefix(u.Path, remote.PairPathPrefix)
		cookie := redeemPairing(t, newRemoteHTTPClient(t, ca, addr, nil), addr, tok)
		rr := remote.RoleOps
		if role == kernelv1.RemoteRole_REMOTE_ROLE_ADMIN {
			rr = remote.RoleAdmin
		}
		return tok, deviceFromCookie(t, h.ready.Remote, rr, addr, cookie)
	}
	opsTok, ops := pair(kernelv1.RemoteRole_REMOTE_ROLE_OPS, "手机")
	admTok, adm := pair(kernelv1.RemoteRole_REMOTE_ROLE_ADMIN, "平板")

	// 配对链接是一次性的：重放被拒。
	if resp, err := newRemoteHTTPClient(t, ca, addr, nil).Post("https://"+addr+remote.PairPathPrefix+opsTok, "application/x-www-form-urlencoded", nil); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusSeeOther {
			t.Error("配对链接被重复兑换")
		}
	}

	// 设备列表与状态里的设备数。
	ld, err := admin.ListDevices(ctx, connect.NewRequest(&kernelv1.ListDevicesRequest{}))
	if err != nil || len(ld.Msg.GetDevices()) != 2 {
		t.Fatalf("ListDevices = %v %v", ld, err)
	}
	if s, _ := admin.GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{})); s.Msg.GetStatus().GetDeviceCount() != 2 {
		t.Errorf("device_count = %v", s.Msg.GetStatus())
	}

	// 边界：远程 HTTPS 端口上没有 RemoteAdminService —— 已认证的 admin 设备请求这些路径也只得到 404，未认证得到 401（先认证再路由）。
	for _, proc := range remoteAdminProcedures {
		if code, _, _ := rawPost(t, adm.hc, "https://"+addr+"/api"+proc, "application/json", []byte("{}"), nil); code != http.StatusNotFound {
			t.Errorf("admin 设备访问远程端口的 %s = %d，期望 404", proc, code)
		}
		if code, _, _ := rawPost(t, ops.hc, "https://"+addr+"/api"+proc, "application/json", []byte("{}"), nil); code != http.StatusNotFound {
			t.Errorf("ops 设备访问远程端口的 %s = %d，期望 404", proc, code)
		}
		anon := newRemoteHTTPClient(t, ca, addr, nil)
		if code, _, _ := rawPost(t, anon, "https://"+addr+"/api"+proc, "application/json", []byte("{}"), nil); code != http.StatusUnauthorized {
			t.Errorf("匿名访问远程端口的 %s = %d，期望 401", proc, code)
		}
		// 带本机 Bearer Token 也不行：远程端口不认它，也不挂载该服务。
		if code, _, _ := rawPost(t, anon, "https://"+addr+"/api"+proc, "application/json", []byte("{}"), map[string]string{"Authorization": "Bearer " + token}); code == http.StatusOK {
			t.Errorf("本机 Token 不得在远程端口上调用 %s", proc)
		}
	}
	// 同一设备访问普通的 KernelService 仍然正常（排除“整个 /api 都 404”的假阳性）。
	if _, err := ops.kernel.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("远程端口的 KernelService 应可用：%v", err)
	}

	// 确认码：由本机 RemoteAdminService 生成，admin 设备在远程接口兑换成授权令牌。
	cc, err := admin.CreateConfirmCode(ctx, connect.NewRequest(&kernelv1.CreateConfirmCodeRequest{}))
	if err != nil || cc.Msg.GetCode() == "" || cc.Msg.GetExpiresAtNs() == 0 {
		t.Fatalf("CreateConfirmCode = %v %v", cc, err)
	}
	body, _ := json.Marshal(map[string]string{"action": resumeProc, "code": cc.Msg.GetCode()})
	code, resp, _ := rawPost(t, adm.hc, "https://"+addr+"/api"+remote.MethodRedeemConfirmCode, "application/json", body, nil)
	if code != http.StatusOK {
		t.Fatalf("远程兑换确认码 = %d %s", code, resp)
	}
	var tk struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(resp, &tk)
	if code, _, _ := rawPost(t, adm.hc, "https://"+addr+"/api"+remote.MethodRedeemConfirmCode, "application/json", body, nil); code == http.StatusOK {
		t.Error("确认码应一次有效")
	}

	// 吊销：下一次请求即 401；重复吊销幂等（newly_revoked=false）；未知设备 NotFound；默认列表不含已吊销。
	rv, err := admin.RevokeDevice(ctx, connect.NewRequest(&kernelv1.RevokeDeviceRequest{DeviceId: ops.deviceID}))
	if err != nil || !rv.Msg.GetNewlyRevoked() || rv.Msg.GetDevice().GetRevokedAtNs() == 0 {
		t.Fatalf("RevokeDevice = %v %v", rv, err)
	}
	if code, _, _ := rawPost(t, ops.hc, "https://"+addr+"/api"+plainProc, "application/json", []byte("{}"), nil); code != http.StatusUnauthorized {
		t.Errorf("吊销后设备请求 = %d，期望 401", code)
	}
	if rv2, err := admin.RevokeDevice(ctx, connect.NewRequest(&kernelv1.RevokeDeviceRequest{DeviceId: ops.deviceID})); err != nil || rv2.Msg.GetNewlyRevoked() {
		t.Errorf("重复吊销 = %v %v，期望成功且 newly_revoked=false", rv2, err)
	}
	_, err = admin.RevokeDevice(ctx, connect.NewRequest(&kernelv1.RevokeDeviceRequest{DeviceId: strings.Repeat("ab", 16)}))
	wantCode(t, "未知设备吊销", err, connect.CodeNotFound)
	_, err = admin.RevokeDevice(ctx, connect.NewRequest(&kernelv1.RevokeDeviceRequest{DeviceId: "no-such-device"}))
	wantCode(t, "格式非法的设备 ID", err, connect.CodeInvalidArgument)
	if ld, _ := admin.ListDevices(ctx, connect.NewRequest(&kernelv1.ListDevicesRequest{})); len(ld.Msg.GetDevices()) != 1 {
		t.Errorf("默认列表应只含未吊销设备：%v", ld.Msg.GetDevices())
	}
	if ld, _ := admin.ListDevices(ctx, connect.NewRequest(&kernelv1.ListDevicesRequest{IncludeRevoked: true})); len(ld.Msg.GetDevices()) != 2 {
		t.Errorf("include_revoked 应含 2 台：%v", ld.Msg.GetDevices())
	}

	// 停用：监听器关闭；本机 API 与本服务照常。再停用一次幂等。
	for i := 0; i < 2; i++ {
		dis, err := admin.Disable(ctx, connect.NewRequest(&kernelv1.DisableRequest{}))
		if err != nil || dis.Msg.GetStatus().GetEnabled() || dis.Msg.GetStatus().GetRunning() {
			t.Fatalf("Disable #%d = %v %v", i, dis, err)
		}
	}
	refused(t, addr)
	if _, err := local.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Errorf("停用远程后本机 API 应不受影响：%v", err)
	}

	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}

	// 审计：remote.* 写操作都有记录，client 为 cli；配对令牌、确认码、Cookie、授权令牌、本机会话 Token 不出现在审计与日志里。
	rows := readAudit(t, dataDir)
	count := map[string]int{}
	for _, r := range rows {
		count[r.Action]++
		if strings.HasPrefix(r.Action, "remote.") && r.Payload["client"] == nil {
			t.Errorf("%s 审计缺 client：%+v", r.Action, r.Payload)
		}
		if r.Action == remote.ActionPairLink || r.Action == remote.ActionConfirmCode {
			if r.Actor != api.ActorUser || r.Payload["client"] != "cli" || r.Payload["expires_at_ns"] == nil {
				t.Errorf("%s 审计 = %+v", r.Action, r)
			}
		}
	}
	for action, want := range map[string]int{
		remote.ActionEnable: 1, remote.ActionPairLink: 2, remote.ActionConfirmCode: 1, remote.ActionRevoke: 1, remote.ActionDisable: 1,
	} {
		if count[action] < want {
			t.Errorf("审计 %s 条数 = %d，期望 ≥ %d（全部：%v）", action, count[action], want, count)
		}
	}
	assertNoToken(t, []string{token, opsTok, admTok, cc.Msg.GetCode(), ops.cookie.Value, adm.cookie.Value, tk.Token}, logs.String(), rows)
}

// 监听启动失败（端口被占用）：配置已保存、监听器保持停止，返回 FailedPrecondition 且错误里不含内部细节之外的凭证；之后换个空闲地址可恢复。
func TestRemoteAdminE2EEnableApplyFailureThenRecover(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	admin := newRemoteAdminClient(t, h.ready.APIState, h.ready.APIState.Token)
	ctx := adminCtx()

	busy := listenLoopback(t)
	t.Cleanup(func() { _ = busy.Close() })
	_, err := admin.Enable(ctx, connect.NewRequest(&kernelv1.EnableRequest{ListenAddr: busy.Addr().String()}))
	wantCode(t, "端口被占用的 Enable", err, connect.CodeFailedPrecondition)
	if st := h.ready.Remote.Status(); st.Running {
		t.Fatalf("启动失败时不得运行：%+v", st)
	}
	res, err := admin.GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if s := res.Msg.GetStatus(); !s.GetEnabled() || s.GetRunning() || s.GetLastError() == "" || len(s.GetWarnings()) == 0 {
		t.Fatalf("启动失败后应是“已启用但未运行”并带 last_error 与提示：%v", s)
	}
	addr := loopAddr(freePort(t))
	en, err := admin.Enable(ctx, connect.NewRequest(&kernelv1.EnableRequest{ListenAddr: addr}))
	if err != nil || !en.Msg.GetStatus().GetRunning() {
		t.Fatalf("换地址后应恢复：%v %v", en, err)
	}
}

// 风险提示以“配置的监听地址”为准：已启用的非回环配置即使监听没有成功，Status 也带非回环风险提示（这里直接写库，不真的监听 0.0.0.0）。
func TestRemoteAdminStatusWarnsForConfiguredNonLoopback(t *testing.T) {
	e := newCtlEnv(t, nil)
	e.enable(remote.Settings{ListenAddr: "0.0.0.0:" + "18443", TLSMode: remote.TLSAutoCA})
	ad := newRemoteAdminAdapter(e.rs, e.ctl, audit.New(e.st, nil), e.logs.logger())
	st, err := ad.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Running {
		t.Fatalf("状态 = %+v", st)
	}
	var nonLoop, notRunning bool
	for _, w := range st.Warnings {
		nonLoop = nonLoop || w == warnNonLoopback
		notRunning = notRunning || strings.Contains(w, "没有监听")
	}
	if !nonLoop || !notRunning {
		t.Errorf("warnings = %v", st.Warnings)
	}
}

func TestPairURL(t *testing.T) {
	cases := []struct {
		name      string
		addr      string
		allowed   []string
		wantURL   string
		wantWarns int
	}{
		{"回环", "127.0.0.1:8443", nil, "https://127.0.0.1:8443/pair/T", 0},
		{"具体地址忽略 allowed_hosts", "100.64.0.2:8443", []string{"x.example"}, "https://100.64.0.2:8443/pair/T", 0},
		{"IPv6 回环", "[::1]:8443", nil, "https://[::1]:8443/pair/T", 0},
		{"通配取 allowed_hosts 并补端口", "0.0.0.0:8443", []string{"h.example"}, "https://h.example:8443/pair/T", 0},
		{"通配 allowed_hosts 自带端口", "[::]:8443", []string{"h.example:9443"}, "https://h.example:9443/pair/T", 0},
		{"通配无 allowed_hosts 时提示", "0.0.0.0:8443", nil, "https://0.0.0.0:8443/pair/T", 1},
		// middleware.go 的 splitHost 只接受方括号形式的无端口 IPv6：补端口前必须先剥掉外层方括号，否则会拼出 [[...]]。
		{"通配 allowed_hosts 无端口方括号 IPv6", "[::]:8443", []string{"[2001:db8::1]"}, "https://[2001:db8::1]:8443/pair/T", 0},
		{"通配 allowed_hosts 带端口方括号 IPv6", "0.0.0.0:8443", []string{"[2001:db8::1]:9443"}, "https://[2001:db8::1]:9443/pair/T", 0},
		{"通配 allowed_hosts 无端口 IPv4", "0.0.0.0:8443", []string{"192.0.2.7"}, "https://192.0.2.7:8443/pair/T", 0},
	}
	for _, c := range cases {
		got, warns := pairURL(c.addr, c.allowed, "T")
		if got != c.wantURL || len(warns) != c.wantWarns {
			t.Errorf("%s: pairURL = %q %v，期望 %q（%d 条提示）", c.name, got, warns, c.wantURL, c.wantWarns)
		}
	}
}

// 先写审计再交出凭证：审计写不进去（存储已关闭）时，配对链接与确认码都不得交给调用方（Fail-Closed），错误里也没有凭证。
func TestRemoteAdminCredentialWithheldWhenAuditFails(t *testing.T) {
	e := newCtlEnv(t, nil)
	addr := loopAddr(freePort(t))
	e.enable(autoCASettings(addr))
	if err := e.ctl.Reconfigure(context.Background()); err != nil {
		t.Fatal(err)
	}
	ad := newRemoteAdminAdapter(e.rs, e.ctl, audit.New(e.st, nil), e.logs.logger())
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := ad.CreatePairing(ctx, api.ActorUser, "cli", api.RemotePairRequest{Name: "x", Role: api.RemoteRoleOps})
	if err == nil || res.PairURL.Reveal() != "" {
		t.Fatalf("审计失败时不得交出配对链接：%q %v", res.PairURL.Reveal(), err)
	}
	cc, err := ad.CreateConfirmCode(ctx, api.ActorUser, "cli", 0)
	if err == nil || cc.Code.Reveal() != "" {
		t.Fatalf("审计失败时不得交出确认码：%q %v", cc.Code.Reveal(), err)
	}
}
