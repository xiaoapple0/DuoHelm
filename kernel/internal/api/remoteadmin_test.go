package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// 本文件测试 RemoteAdminService（Issue #86 R3b）：只挂在本机控制 API 上、套 guard、参数校验、错误映射、凭证不泄露、
// 写操作与客户端连接脱钩，以及 NewServiceHandler（远程端口复用）结构上不含它。

const (
	secretPairURL = "https://127.0.0.1:8443/pair/SENTINEL-PAIR-TOKEN-0123456789abcdefghijklmnopqrstuvwxyz"
	secretCode    = "SENTINELC"
)

type remoteCall struct {
	method        string
	actor, client string
	enable        RemoteEnableRequest
	pair          RemotePairRequest
	deviceID      string
	ttl           time.Duration
	includeRev    bool
}

// fakeRemoteAdmin 是 [RemoteAdminController] 的假实现：记录调用，按字段返回预设的结果与错误。
type fakeRemoteAdmin struct {
	mu    sync.Mutex
	calls []remoteCall

	status  RemoteStatus
	devices []RemoteDevice
	err     error // 非 nil 时所有方法都返回它

	// hook 非 nil 时在写操作里调用（不持有 mu），收到服务端给的 context。
	hook func(ctx context.Context)
}

func (f *fakeRemoteAdmin) record(c remoteCall) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}

func (f *fakeRemoteAdmin) callList() []remoteCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]remoteCall(nil), f.calls...)
}

func (f *fakeRemoteAdmin) Enable(ctx context.Context, actor, client string, req RemoteEnableRequest) (RemoteStatus, []string, error) {
	f.record(remoteCall{method: "Enable", actor: actor, client: client, enable: req})
	if f.hook != nil {
		f.hook(ctx)
	}
	return f.status, []string{"风险：监听非回环地址"}, f.err
}

func (f *fakeRemoteAdmin) Disable(ctx context.Context, actor, client string) (RemoteStatus, error) {
	f.record(remoteCall{method: "Disable", actor: actor, client: client})
	if f.hook != nil {
		f.hook(ctx)
	}
	return f.status, f.err
}

func (f *fakeRemoteAdmin) Status(context.Context) (RemoteStatus, error) {
	f.record(remoteCall{method: "Status"})
	return f.status, f.err
}

func (f *fakeRemoteAdmin) CreatePairing(_ context.Context, actor, client string, req RemotePairRequest) (RemotePairResult, error) {
	f.record(remoteCall{method: "CreatePairing", actor: actor, client: client, pair: req})
	if f.err != nil {
		return RemotePairResult{}, f.err
	}
	return RemotePairResult{
		PairURL: RemoteCredential(secretPairURL), ExpiresAt: time.Unix(1_800_000_000, 5), Name: req.Name, Role: req.Role, Warnings: []string{"admin 设备拥有高危权限"},
	}, nil
}

func (f *fakeRemoteAdmin) ListDevices(_ context.Context, includeRevoked bool) ([]RemoteDevice, error) {
	f.record(remoteCall{method: "ListDevices", includeRev: includeRevoked})
	return f.devices, f.err
}

func (f *fakeRemoteAdmin) RevokeDevice(_ context.Context, actor, client, deviceID string) (RemoteDevice, bool, error) {
	f.record(remoteCall{method: "RevokeDevice", actor: actor, client: client, deviceID: deviceID})
	if f.err != nil {
		return RemoteDevice{}, false, f.err
	}
	return RemoteDevice{DeviceID: deviceID, Name: "手机", Role: RemoteRoleOps, CreatedAtNs: 1, LastSeenNs: 2, RevokedAtNs: 3}, true, nil
}

func (f *fakeRemoteAdmin) CreateConfirmCode(_ context.Context, actor, client string, ttl time.Duration) (RemoteConfirmCode, error) {
	f.record(remoteCall{method: "CreateConfirmCode", actor: actor, client: client, ttl: ttl})
	if f.err != nil {
		return RemoteConfirmCode{}, f.err
	}
	return RemoteConfirmCode{Code: RemoteCredential(secretCode), ExpiresAt: time.Unix(1_800_000_100, 7)}, nil
}

func newRemoteAdminEnv(t *testing.T) (*env, *fakeRemoteAdmin, kernelv1connect.RemoteAdminServiceClient) {
	t.Helper()
	fr := &fakeRemoteAdmin{status: RemoteStatus{
		Enabled: true, Running: true, ListenAddr: "127.0.0.1:8443", ActualAddr: "127.0.0.1:8443", TLSMode: RemoteTLSAutoCA,
		AllowedHosts: []string{"a.example"}, UpdatedAtNs: 42, DeviceCount: 2, CACertPEM: "-----BEGIN CERTIFICATE-----\nX\n-----END CERTIFICATE-----\n",
	}}
	e := newEnvOpts(t, nil, func(o *Options) { o.RemoteAdmin = fr })
	c := kernelv1connect.NewRemoteAdminServiceClient(httpClient(false, e.authHeader("cli")), e.baseURL())
	return e, fr, c
}

func TestRemoteAdminRPCsRoundTrip(t *testing.T) {
	_, fr, c := newRemoteAdminEnv(t)
	ctx := context.Background()
	fr.devices = []RemoteDevice{{DeviceID: "d1", Name: "手机", Role: RemoteRoleAdmin, CreatedAtNs: 10, LastSeenNs: 20}}

	en, err := c.Enable(ctx, connect.NewRequest(&kernelv1.EnableRequest{
		ListenAddr: "0.0.0.0:8443", TlsCertPath: "/c.pem", TlsKeyPath: "/k.pem", AllowedHosts: []string{"a.example"},
	}))
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	st := en.Msg.GetStatus()
	if !st.GetEnabled() || !st.GetRunning() || st.GetListenAddr() != "127.0.0.1:8443" || st.GetTlsMode() != kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_AUTO_CA ||
		st.GetDeviceCount() != 2 || st.GetUpdatedAtNs() != 42 || st.GetCaCertPem() == "" || len(en.Msg.GetWarnings()) != 1 {
		t.Errorf("Enable 响应 = %v", en.Msg)
	}

	if _, err := c.Disable(ctx, connect.NewRequest(&kernelv1.DisableRequest{})); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	gs, err := c.GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
	if err != nil || gs.Msg.GetStatus().GetActualAddr() != "127.0.0.1:8443" {
		t.Fatalf("GetRemoteStatus = %v, %v", gs, err)
	}
	cp, err := c.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: "手机", Role: kernelv1.RemoteRole_REMOTE_ROLE_ADMIN, TtlSeconds: 90}))
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}
	if cp.Msg.GetPairUrl() != secretPairURL || cp.Msg.GetRole() != kernelv1.RemoteRole_REMOTE_ROLE_ADMIN || cp.Msg.GetName() != "手机" ||
		cp.Msg.GetExpiresAtNs() != time.Unix(1_800_000_000, 5).UnixNano() || len(cp.Msg.GetWarnings()) != 1 {
		t.Errorf("CreatePairing 响应 = %v", cp.Msg)
	}
	ld, err := c.ListDevices(ctx, connect.NewRequest(&kernelv1.ListDevicesRequest{IncludeRevoked: true}))
	if err != nil || len(ld.Msg.GetDevices()) != 1 || ld.Msg.GetDevices()[0].GetRole() != kernelv1.RemoteRole_REMOTE_ROLE_ADMIN || ld.Msg.GetDevices()[0].GetLastSeenNs() != 20 {
		t.Fatalf("ListDevices = %v, %v", ld, err)
	}
	rv, err := c.RevokeDevice(ctx, connect.NewRequest(&kernelv1.RevokeDeviceRequest{DeviceId: "d1"}))
	if err != nil || !rv.Msg.GetNewlyRevoked() || rv.Msg.GetDevice().GetRevokedAtNs() != 3 || rv.Msg.GetDevice().GetRole() != kernelv1.RemoteRole_REMOTE_ROLE_OPS {
		t.Fatalf("RevokeDevice = %v, %v", rv, err)
	}
	cc, err := c.CreateConfirmCode(ctx, connect.NewRequest(&kernelv1.CreateConfirmCodeRequest{TtlSeconds: 30}))
	if err != nil || cc.Msg.GetCode() != secretCode || cc.Msg.GetExpiresAtNs() != time.Unix(1_800_000_100, 7).UnixNano() {
		t.Fatalf("CreateConfirmCode = %v, %v", cc, err)
	}

	calls := fr.callList()
	want := []string{"Enable", "Disable", "Status", "CreatePairing", "ListDevices", "RevokeDevice", "CreateConfirmCode"}
	if len(calls) != len(want) {
		t.Fatalf("调用 = %+v", calls)
	}
	for i, c := range calls {
		if c.method != want[i] {
			t.Errorf("第 %d 次调用 = %s，期望 %s", i, c.method, want[i])
		}
		if c.method != "Status" && c.method != "ListDevices" && (c.actor != ActorUser || c.client != ClientCLI) {
			t.Errorf("%s 的 actor / client = %q / %q，期望 user / cli", c.method, c.actor, c.client)
		}
	}
	if e := calls[0].enable; e.ListenAddr != "0.0.0.0:8443" || e.TLSCertPath != "/c.pem" || e.TLSKeyPath != "/k.pem" || len(e.AllowedHosts) != 1 {
		t.Errorf("Enable 请求 = %+v", e)
	}
	if p := calls[3].pair; p.Name != "手机" || p.Role != RemoteRoleAdmin || p.TTL != 90*time.Second {
		t.Errorf("CreatePairing 请求 = %+v", p)
	}
	if !calls[4].includeRev || calls[5].deviceID != "d1" || calls[6].ttl != 30*time.Second {
		t.Errorf("参数传递 = %+v", calls[4:])
	}
}

func TestRemoteAdminRequestValidation(t *testing.T) {
	_, fr, c := newRemoteAdminEnv(t)
	ctx := context.Background()
	cases := map[string]func() error{
		"Enable 空地址": func() error {
			_, err := c.Enable(ctx, connect.NewRequest(&kernelv1.EnableRequest{ListenAddr: "  "}))
			return err
		},
		"CreatePairing 未设置角色": func() error {
			_, err := c.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: "x"}))
			return err
		},
		"CreatePairing 未知角色编号": func() error {
			_, err := c.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: "x", Role: 99}))
			return err
		},
		"CreatePairing 负有效期": func() error {
			_, err := c.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: "x", Role: kernelv1.RemoteRole_REMOTE_ROLE_OPS, TtlSeconds: -1}))
			return err
		},
		"CreatePairing 超长有效期": func() error {
			_, err := c.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: "x", Role: kernelv1.RemoteRole_REMOTE_ROLE_OPS, TtlSeconds: MaxRemotePairTTLSeconds + 1}))
			return err
		},
		"RevokeDevice 空标识": func() error {
			_, err := c.RevokeDevice(ctx, connect.NewRequest(&kernelv1.RevokeDeviceRequest{}))
			return err
		},
		"CreateConfirmCode 负有效期": func() error {
			_, err := c.CreateConfirmCode(ctx, connect.NewRequest(&kernelv1.CreateConfirmCodeRequest{TtlSeconds: -5}))
			return err
		},
		"CreateConfirmCode 超长有效期": func() error {
			_, err := c.CreateConfirmCode(ctx, connect.NewRequest(&kernelv1.CreateConfirmCodeRequest{TtlSeconds: MaxRemoteConfirmCodeTTLSeconds + 1}))
			return err
		},
	}
	for name, call := range cases {
		if got := connect.CodeOf(call()); got != connect.CodeInvalidArgument {
			t.Errorf("%s: code = %v，期望 InvalidArgument", name, got)
		}
	}
	if n := len(fr.callList()); n != 0 {
		t.Errorf("参数不合法的请求不应到达控制器，实际 %d 次调用", n)
	}
}

func TestRemoteAdminErrorMapping(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		code     connect.Code
		contains string
		absent   string
	}{
		{"设备不存在", fmt.Errorf("%w: 没有该设备 %s", ErrNotFound, "SENSITIVE-DETAIL"), connect.CodeNotFound, "设备不存在", "SENSITIVE-DETAIL"},
		{"参数不合法", fmt.Errorf("%w: 监听地址\x1b[31m不合法\n第二行", ErrInvalidArgument), connect.CodeInvalidArgument, "监听地址 [31m不合法 第二行", "\x1b"},
		{"未运行", fmt.Errorf("%w: 内部细节", ErrRemoteNotRunning), connect.CodeFailedPrecondition, "duohelm remote enable", "内部细节"},
		{"启动失败", fmt.Errorf("%w: 监听 127.0.0.1:1: 端口被占用", ErrRemoteApplyFailed), connect.CodeFailedPrecondition, "配置已保存", ""},
		{"凭证过多", fmt.Errorf("%w: 64", ErrRemoteTooMany), connect.CodeResourceExhausted, "凭证过多", "64"},
		{"取消", fmt.Errorf("x: %w", context.Canceled), connect.CodeCanceled, "已取消", ""},
		{"超时", fmt.Errorf("x: %w", context.DeadlineExceeded), connect.CodeCanceled, "已取消", ""},
		{"未识别", errors.New("读库失败: /secret/path/db"), connect.CodeInternal, "失败", "/secret/path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, fr, c := newRemoteAdminEnv(t)
			fr.err = tc.err
			_, err := c.GetRemoteStatus(context.Background(), connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
			if connect.CodeOf(err) != tc.code {
				t.Fatalf("code = %v（%v），期望 %v", connect.CodeOf(err), err, tc.code)
			}
			var ce *connect.Error
			if !errors.As(err, &ce) {
				t.Fatal(err)
			}
			if !strings.Contains(ce.Message(), tc.contains) {
				t.Errorf("错误说明 %q 缺少 %q", ce.Message(), tc.contains)
			}
			if tc.absent != "" && strings.Contains(ce.Message(), tc.absent) {
				t.Errorf("错误说明 %q 不应含 %q", ce.Message(), tc.absent)
			}
			if tc.code == connect.CodeInternal && !strings.Contains(e.logs.String(), "/secret/path/db") {
				t.Errorf("内部错误的细节应只进日志: %s", e.logs.String())
			}
		})
	}
}

func TestRemoteAdminErrorMessageIsBounded(t *testing.T) {
	_, fr, c := newRemoteAdminEnv(t)
	fr.err = fmt.Errorf("%w: %s", ErrRemoteApplyFailed, strings.Repeat("长", 2000))
	_, err := c.Disable(context.Background(), connect.NewRequest(&kernelv1.DisableRequest{}))
	var ce *connect.Error
	if !errors.As(err, &ce) || len(ce.Message()) > 2*maxGatewayErrorBytes {
		t.Fatalf("错误说明过长: %v", err)
	}
}

func TestRemoteAdminStatusLastErrorScrubbed(t *testing.T) {
	_, fr, c := newRemoteAdminEnv(t)
	fr.status.LastError = "bad\x1b[2Jcert\n"
	r, err := c.GetRemoteStatus(context.Background(), connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Msg.GetStatus().GetLastError(); strings.ContainsAny(got, "\x1b\n") {
		t.Errorf("last_error 含控制字符: %q", got)
	}
}

// 凭证类型在 fmt / slog / JSON 里只输出占位。
func TestRemoteCredentialNeverFormats(t *testing.T) {
	c := RemoteCredential(secretCode)
	var logs strings.Builder
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "c", c, "res", RemotePairResult{PairURL: c}, "code", RemoteConfirmCode{Code: c})
	js, err := json.Marshal(RemoteConfirmCode{Code: c})
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{
		fmt.Sprint(c), fmt.Sprintf("%v %+v %#v %s %q %x %d", c, c, c, c, c, c, c), fmt.Sprintf("%+v %#v", RemotePairResult{PairURL: c}, RemoteConfirmCode{Code: c}),
		logs.String(), string(js),
	}
	for i, o := range outs {
		if strings.Contains(o, secretCode) {
			t.Errorf("输出 %d 泄露凭证: %s", i, o)
		}
	}
	if c.Reveal() != secretCode {
		t.Error("Reveal 应返回原文")
	}
}

// 成功与失败的请求都不把凭证写进服务日志。
func TestRemoteAdminCredentialsNotLogged(t *testing.T) {
	e, _, c := newRemoteAdminEnv(t)
	ctx := context.Background()
	if _, err := c.CreatePairing(ctx, connect.NewRequest(&kernelv1.CreatePairingRequest{Name: "手机", Role: kernelv1.RemoteRole_REMOTE_ROLE_READONLY})); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateConfirmCode(ctx, connect.NewRequest(&kernelv1.CreateConfirmCodeRequest{})); err != nil {
		t.Fatal(err)
	}
	if log := e.logs.String(); strings.Contains(log, secretCode) || strings.Contains(log, "SENTINEL-PAIR-TOKEN") || strings.Contains(log, e.token()) {
		t.Errorf("服务日志含凭证: %s", log)
	}
}

// 本服务只挂在套了 guard 的本机控制 API 上。
func TestRemoteAdminRequiresGuard(t *testing.T) {
	e, fr, _ := newRemoteAdminEnv(t)
	proc := kernelv1connect.RemoteAdminServiceEnableProcedure
	cases := []struct {
		name   string
		hc     *http.Client
		mutate func(*http.Request)
		want   int
	}{
		{"无 Token", httpClient(false, nil), nil, http.StatusUnauthorized},
		{"错误 Token", httpClient(false, map[string]string{"Authorization": "Bearer wrong"}), nil, http.StatusUnauthorized},
		{"带 Origin", httpClient(false, e.authHeader("cli")), func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden},
		{"错误 Host", httpClient(false, e.authHeader("cli")), func(r *http.Request) { r.Host = "evil.example" }, http.StatusForbidden},
	}
	for _, tc := range cases {
		code, body := e.post(tc.hc, proc, tc.mutate)
		if code != tc.want {
			t.Errorf("%s: HTTP %d（%s），期望 %d", tc.name, code, body, tc.want)
		}
	}
	if n := len(fr.callList()); n != 0 {
		t.Errorf("被 guard 拒绝的请求到达了控制器 %d 次", n)
	}
}

// 没有注入 RemoteAdmin 时不挂载该服务：路径是 404，而不是 Unimplemented 的占位服务。
func TestRemoteAdminNotMountedWhenAbsent(t *testing.T) {
	e := newEnv(t, nil)
	for _, proc := range remoteAdminProcedures() {
		if code, body := e.post(httpClient(false, e.authHeader("cli")), proc, nil); code != http.StatusNotFound {
			t.Errorf("%s: HTTP %d（%s），期望 404", proc, code, body)
		}
	}
}

func remoteAdminProcedures() []string {
	return []string{
		kernelv1connect.RemoteAdminServiceEnableProcedure, kernelv1connect.RemoteAdminServiceDisableProcedure,
		kernelv1connect.RemoteAdminServiceGetRemoteStatusProcedure, kernelv1connect.RemoteAdminServiceCreatePairingProcedure,
		kernelv1connect.RemoteAdminServiceListDevicesProcedure, kernelv1connect.RemoteAdminServiceRevokeDeviceProcedure,
		kernelv1connect.RemoteAdminServiceCreateConfirmCodeProcedure,
	}
}

// 远程端口复用的 NewServiceHandler 结构上不含 RemoteAdminService：它返回的 handler 对该服务的全部路径都是 404，
// 即使前面的鉴权层已经放行（远程设备再高的角色也无从调用）。
func TestNewServiceHandlerDoesNotServeRemoteAdmin(t *testing.T) {
	r := newSvcRig(t)
	base := r.serve(t, nil)
	// 同一个 mux 里只挂了 NewServiceHandler 返回的路径；再用“把整个前缀都交给该 handler”的挂法确认它自己也不认识这些路径。
	path, h := NewServiceHandler(r.opts)
	if strings.Contains(path, "RemoteAdmin") {
		t.Fatalf("NewServiceHandler 的路径 = %q", path)
	}
	all := httptest.NewServer(h)
	t.Cleanup(all.Close)
	for _, proc := range remoteAdminProcedures() {
		for _, url := range []string{base + proc, all.URL + proc} {
			resp, err := http.Post(url, "application/json", strings.NewReader("{}")) //nolint:noctx // 测试内的回环请求
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("POST %s = %d，期望 404", url, resp.StatusCode)
			}
		}
	}
}

// HandlerOptions（NewServiceHandler 的参数）没有任何类型为 RemoteAdminController 的字段：远程端口复用的入口无从挂载本服务。
func TestHandlerOptionsHasNoRemoteAdminField(t *testing.T) {
	ctlType := reflect.TypeFor[RemoteAdminController]()
	ht := reflect.TypeFor[HandlerOptions]()
	for i := range ht.NumField() {
		if f := ht.Field(i); f.Type == ctlType || strings.Contains(f.Name, "RemoteAdmin") {
			t.Errorf("HandlerOptions.%s 不应存在", f.Name)
		}
	}
	// 对照：Options（只给 Serve 用）确实有它，说明上面的检查不是空转。
	found := false
	ot := reflect.TypeFor[Options]()
	for i := range ot.NumField() {
		found = found || ot.Field(i).Type == ctlType
	}
	if !found {
		t.Error("Options 应有 RemoteAdminController 字段")
	}
}

// 写操作与客户端连接脱钩：客户端取消不会把操作中断在半途；Server.Shutdown 才会取消它。
func TestRemoteAdminWriteDetachedFromClientButStoppedByShutdown(t *testing.T) {
	e, fr, c := newRemoteAdminEnv(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	seen := make(chan error, 1)
	fr.hook = func(ctx context.Context) {
		close(entered)
		<-release
		seen <- ctx.Err()
	}
	callCtx, cancelCall := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := c.Disable(callCtx, connect.NewRequest(&kernelv1.DisableRequest{}))
		errc <- err
	}()
	<-entered
	cancelCall()
	if err := <-errc; err == nil {
		t.Fatal("客户端取消后调用应返回错误")
	}
	close(release)
	if got := <-seen; got != nil {
		t.Fatalf("客户端取消不应取消服务端写操作，ctx.Err = %v", got)
	}

	// Shutdown 会取消进行中的写操作（否则 http.Server.Shutdown 要等到它自己结束）。
	entered2 := make(chan struct{})
	done := make(chan error, 1)
	fr.hook = func(ctx context.Context) {
		close(entered2)
		<-ctx.Done()
		done <- ctx.Err()
	}
	go func() { _, _ = c.Disable(context.Background(), connect.NewRequest(&kernelv1.DisableRequest{})) }()
	<-entered2
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.srv.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := <-done; !errors.Is(got, context.Canceled) {
		t.Fatalf("Shutdown 应取消写操作，ctx.Err = %v", got)
	}
}

// RemoteAdminService 的审计元数据由适配器自行写入；这里锁定 api 层给适配器的 actor 固定为 user，client 取自 DuoHelm-Client 头。
func TestRemoteAdminClientTypeFromHeader(t *testing.T) {
	e, fr, _ := newRemoteAdminEnv(t)
	for _, tc := range []struct{ header, want string }{{"tui", ClientTUI}, {"desktop", ClientDesktop}, {"", ClientUnknown}, {"hacker", ClientUnknown}} {
		c := kernelv1connect.NewRemoteAdminServiceClient(httpClient(false, e.authHeader(tc.header)), e.baseURL())
		if _, err := c.Disable(context.Background(), connect.NewRequest(&kernelv1.DisableRequest{})); err != nil {
			t.Fatal(err)
		}
		calls := fr.callList()
		if got := calls[len(calls)-1]; got.client != tc.want || got.actor != ActorUser {
			t.Errorf("DuoHelm-Client %q: actor / client = %q / %q，期望 user / %q", tc.header, got.actor, got.client, tc.want)
		}
	}
}
