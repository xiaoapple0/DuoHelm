package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// 本文件测试 duohelm remote 子命令（Issue #86 R3b）：假的 RemoteAdminService、输出、退出码、用法错误不发请求、凭证与会话 Token 不进错误与 stderr。

const (
	fakePairURL = "https://127.0.0.1:8443/pair/FAKE-PAIR-TOKEN-0123456789abcdefghijklmnopqrstuvwxyz"
	fakeCode    = "7K3M9PQ2"
)

type fakeRemote struct {
	kernelv1connect.UnimplementedRemoteAdminServiceHandler

	mu      sync.Mutex
	reqs    []any
	clients []string
	auths   []string

	status  *kernelv1.RemoteStatus
	devices []*kernelv1.RemoteDevice
	revoke  *kernelv1.RevokeDeviceResponse
	warns   []string
	err     error // 非 nil 时所有 RPC 都返回它
}

func (f *fakeRemote) rec(r any) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
}

func (f *fakeRemote) requests() []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]any(nil), f.reqs...)
}

func (f *fakeRemote) Enable(_ context.Context, r *connect.Request[kernelv1.EnableRequest]) (*connect.Response[kernelv1.EnableResponse], error) {
	f.rec(r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&kernelv1.EnableResponse{Status: f.status, Warnings: f.warns}), nil
}

func (f *fakeRemote) Disable(_ context.Context, r *connect.Request[kernelv1.DisableRequest]) (*connect.Response[kernelv1.DisableResponse], error) {
	f.rec(r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&kernelv1.DisableResponse{Status: &kernelv1.RemoteStatus{}}), nil
}

func (f *fakeRemote) GetRemoteStatus(_ context.Context, r *connect.Request[kernelv1.GetRemoteStatusRequest]) (*connect.Response[kernelv1.GetRemoteStatusResponse], error) {
	f.rec(r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&kernelv1.GetRemoteStatusResponse{Status: f.status}), nil
}

func (f *fakeRemote) CreatePairing(_ context.Context, r *connect.Request[kernelv1.CreatePairingRequest]) (*connect.Response[kernelv1.CreatePairingResponse], error) {
	f.rec(r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&kernelv1.CreatePairingResponse{
		PairUrl: fakePairURL, ExpiresAtNs: 1_800_000_000_000_000_000, Name: r.Msg.GetName(), Role: r.Msg.GetRole(), Warnings: f.warns,
	}), nil
}

func (f *fakeRemote) ListDevices(_ context.Context, r *connect.Request[kernelv1.ListDevicesRequest]) (*connect.Response[kernelv1.ListDevicesResponse], error) {
	f.rec(r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&kernelv1.ListDevicesResponse{Devices: f.devices}), nil
}

func (f *fakeRemote) RevokeDevice(_ context.Context, r *connect.Request[kernelv1.RevokeDeviceRequest]) (*connect.Response[kernelv1.RevokeDeviceResponse], error) {
	f.rec(r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(f.revoke), nil
}

func (f *fakeRemote) CreateConfirmCode(_ context.Context, r *connect.Request[kernelv1.CreateConfirmCodeRequest]) (*connect.Response[kernelv1.CreateConfirmCodeResponse], error) {
	f.rec(r.Msg)
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&kernelv1.CreateConfirmCodeResponse{Code: fakeCode, ExpiresAtNs: 1_800_000_100_000_000_000}), nil
}

func remoteDir(t *testing.T) (string, *fakeRemote) {
	t.Helper()
	fr := &fakeRemote{status: &kernelv1.RemoteStatus{
		Enabled: true, Running: true, ListenAddr: "127.0.0.1:8443", ActualAddr: "127.0.0.1:8443",
		TlsMode: kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_AUTO_CA, DeviceCount: 2, UpdatedAtNs: 1_800_000_000_000_000_000,
		CaCertPem: "-----BEGIN CERTIFICATE-----\nQUJD\n-----END CERTIFICATE-----\n",
	}}
	_, h := kernelv1connect.NewRemoteAdminServiceHandler(fr)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fr.mu.Lock()
		fr.clients = append(fr.clients, r.Header.Get("DuoHelm-Client"))
		fr.auths = append(fr.auths, r.Header.Get("Authorization"))
		fr.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	writeState(t, dir, srv.Listener.Addr().String())
	return dir, fr
}

func TestRemoteNoSubcommandIsUsageError(t *testing.T) {
	for _, args := range [][]string{{"remote"}, {"remote", "devices"}} {
		r := exec(t, Env{}, args...)
		if r.code != 2 || r.stdout != "" {
			t.Errorf("%v: code = %d stdout = %q，期望退出码 2 且 stdout 为空", args, r.code, r.stdout)
		}
	}
}

func TestRemoteEnableSendsRequestAndWarnsOnStderr(t *testing.T) {
	dir, fr := remoteDir(t)
	fr.status.ListenAddr, fr.status.NonLoopback = "0.0.0.0:8443", true
	fr.warns = []string{"安全风险：监听在非回环地址"}
	cert, key := filepath.Join(t.TempDir(), "c.pem"), filepath.Join(t.TempDir(), "k.pem")
	r := exec(t, Env{}, "--data-dir", dir, "remote", "enable", "--addr", "0.0.0.0:8443", "--tls-cert", cert, "--tls-key", key,
		"--allowed-host", "a.example", "--allowed-host", "b.example:8443")
	if r.code != 0 {
		t.Fatalf("code = %d err = %v stderr = %s", r.code, r.err, r.stderr)
	}
	reqs := fr.requests()
	if len(reqs) != 1 {
		t.Fatalf("请求 = %v", reqs)
	}
	m := reqs[0].(*kernelv1.EnableRequest)
	if m.GetListenAddr() != "0.0.0.0:8443" || m.GetTlsCertPath() != cert || m.GetTlsKeyPath() != key || len(m.GetAllowedHosts()) != 2 {
		t.Errorf("请求 = %v", m)
	}
	if !strings.Contains(r.stdout, "远程管理已启用") || !strings.Contains(r.stdout, "0.0.0.0:8443") {
		t.Errorf("stdout = %q", r.stdout)
	}
	if !strings.Contains(r.stderr, "警告: 安全风险") || strings.Contains(r.stdout, "安全风险") {
		t.Errorf("风险提示应只在 stderr: stdout = %q stderr = %q", r.stdout, r.stderr)
	}
	if got := fr.clients[0]; got != "cli" {
		t.Errorf("DuoHelm-Client = %q", got)
	}
}

func TestRemoteEnableDefaultsAndRelativePathsBecomeAbsolute(t *testing.T) {
	dir, fr := remoteDir(t)
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "enable"); r.code != 0 {
		t.Fatalf("默认参数: %v %s", r.err, r.stderr)
	}
	if m := fr.requests()[0].(*kernelv1.EnableRequest); m.GetListenAddr() != "127.0.0.1:8443" || m.GetTlsCertPath() != "" {
		t.Errorf("默认请求 = %v", m)
	}
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "enable", "--tls-cert", "rel/c.pem", "--tls-key", "rel/k.pem"); r.code != 0 {
		t.Fatalf("相对路径: %v", r.err)
	}
	m := fr.requests()[1].(*kernelv1.EnableRequest)
	if !filepath.IsAbs(m.GetTlsCertPath()) || !filepath.IsAbs(m.GetTlsKeyPath()) {
		t.Errorf("证书路径应转为绝对路径: %v", m)
	}
}

// 用法错误：退出码 2，stdout 为空，且没有向内核发任何请求。
func TestRemoteUsageErrorsSendNothing(t *testing.T) {
	cases := map[string][]string{
		"只给证书":                {"remote", "enable", "--tls-cert", "/c.pem"},
		"只给私钥":                {"remote", "enable", "--tls-key", "/k.pem"},
		"空地址":                 {"remote", "enable", "--addr", " "},
		"显式空证书与私钥":            {"remote", "enable", "--tls-cert", "", "--tls-key", ""},
		"显式空证书":               {"remote", "enable", "--tls-cert", ""},
		"显式空私钥":               {"remote", "enable", "--tls-key", ""},
		"空证书配有效私钥":            {"remote", "enable", "--tls-cert", "", "--tls-key", "/k.pem"},
		"空白证书配空白私钥":           {"remote", "enable", "--tls-cert", " ", "--tls-key", " "},
		"status ca 与 json 互斥": {"remote", "status", "--ca", "--json"},
		"enable 多余参数":         {"remote", "enable", "x"},
		"pair 缺角色":            {"remote", "pair", "--name", "手机"},
		"pair 缺名称":            {"remote", "pair", "--role", "ops"},
		"pair 空名称":            {"remote", "pair", "--role", "ops", "--name", " "},
		"pair 非法角色":           {"remote", "pair", "--role", "root", "--name", "手机"},
		"pair 位置参数":           {"remote", "pair", "--role", "ops", "--name", "x", "extra"},
		"pair ttl 为 0":        {"remote", "pair", "--role", "ops", "--name", "x", "--ttl", "0s"},
		"pair ttl 负数":         {"remote", "pair", "--role", "ops", "--name", "x", "--ttl=-1m"},
		"pair ttl 非整秒":        {"remote", "pair", "--role", "ops", "--name", "x", "--ttl", "1500ms"},
		"pair ttl 超上限":        {"remote", "pair", "--role", "ops", "--name", "x", "--ttl", "2h"},
		"code ttl 超上限":        {"remote", "confirm-code", "--ttl", "11m"},
		"code ttl 负数":         {"remote", "confirm-code", "--ttl=-2m"},
		"revoke 无参数":          {"remote", "devices", "revoke"},
		"revoke 空白":           {"remote", "devices", "revoke", " "},
		"revoke 两个参数":         {"remote", "devices", "revoke", "a", "b"},
		"list 位置参数":           {"remote", "devices", "list", "x"},
		"status 位置参数":         {"remote", "status", "x"},
		"disable 位置参数":        {"remote", "disable", "x"},
		"未知 flag":             {"remote", "pair", "--role", "ops", "--name", "x", "--plain-http"},
		"data-dir 空白":         {"--data-dir", " ", "remote", "status"},
		"不存在 allow 明文":        {"remote", "enable", "--allow-plain-http"},
	}
	for name, args := range cases {
		dir, fr := remoteDir(t)
		full := args
		if args[0] != "--data-dir" {
			full = append([]string{"--data-dir", dir}, args...)
		}
		r := exec(t, Env{}, full...)
		if r.code != 2 {
			t.Errorf("%s: code = %d（%v），期望 2", name, r.code, r.err)
		}
		if r.stdout != "" {
			t.Errorf("%s: stdout 应为空: %q", name, r.stdout)
		}
		if n := len(fr.requests()); n != 0 {
			t.Errorf("%s: 用法错误不应发请求，实际 %d 次", name, n)
		}
	}
}

func TestRemotePairOutputsLinkAndWarnings(t *testing.T) {
	dir, fr := remoteDir(t)
	fr.warns = []string{"admin 设备拥有高危权限"}
	r := exec(t, Env{}, "--data-dir", dir, "remote", "pair", "--role", "admin", "--name", "我的手机", "--ttl", "90s")
	if r.code != 0 {
		t.Fatalf("code = %d err = %v", r.code, r.err)
	}
	m := fr.requests()[0].(*kernelv1.CreatePairingRequest)
	if m.GetName() != "我的手机" || m.GetRole() != kernelv1.RemoteRole_REMOTE_ROLE_ADMIN || m.GetTtlSeconds() != 90 {
		t.Errorf("请求 = %v", m)
	}
	if !strings.Contains(r.stdout, fakePairURL) || !strings.Contains(r.stdout, "admin") || !strings.Contains(r.stdout, "我的手机") {
		t.Errorf("stdout = %q", r.stdout)
	}
	if !strings.Contains(r.stderr, "警告: admin 设备拥有高危权限") || strings.Contains(r.stderr, "FAKE-PAIR-TOKEN") {
		t.Errorf("stderr = %q", r.stderr)
	}
}

func TestRemotePairDefaultTTLIsServerDefault(t *testing.T) {
	dir, fr := remoteDir(t)
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "pair", "--role", "readonly", "--name", "x"); r.code != 0 {
		t.Fatal(r.err)
	}
	if got := fr.requests()[0].(*kernelv1.CreatePairingRequest).GetTtlSeconds(); got != 0 {
		t.Errorf("未给 --ttl 应发送 0（服务端默认值），实际 %d", got)
	}
}

func TestRemoteJSONOutputs(t *testing.T) {
	dir, fr := remoteDir(t)
	fr.devices = []*kernelv1.RemoteDevice{{DeviceId: "d1", Name: "手机", Role: kernelv1.RemoteRole_REMOTE_ROLE_OPS, CreatedAtNs: 5}}
	fr.revoke = &kernelv1.RevokeDeviceResponse{Device: &kernelv1.RemoteDevice{DeviceId: "d1", Role: kernelv1.RemoteRole_REMOTE_ROLE_OPS, RevokedAtNs: 9}, NewlyRevoked: true}
	for _, args := range [][]string{
		{"remote", "status"}, {"remote", "enable"}, {"remote", "disable"}, {"remote", "pair", "--role", "ops", "--name", "x"},
		{"remote", "devices", "list"}, {"remote", "devices", "revoke", "d1"}, {"remote", "confirm-code"},
	} {
		r := exec(t, Env{}, append([]string{"--data-dir", dir, "--json"}, args...)...)
		if r.code != 0 {
			t.Errorf("%v: code = %d err = %v", args, r.code, r.err)
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(r.stdout), &v); err != nil {
			t.Errorf("%v: stdout 不是单个 JSON 文档: %v\n%s", args, err, r.stdout)
		}
		if r.stderr != "" {
			t.Errorf("%v: --json 不应写 stderr: %q", args, r.stderr)
		}
	}
}

func TestRemoteStatusHumanAndCA(t *testing.T) {
	dir, fr := remoteDir(t)
	fr.status.LastError = "bad\x1b[2Jcert"
	fr.status.Warnings = []string{"已启用但未监听"}
	r := exec(t, Env{}, "--data-dir", dir, "remote", "status")
	if r.code != 0 {
		t.Fatal(r.err)
	}
	for _, want := range []string{"运行中", "127.0.0.1:8443", "auto_ca", "已配对设备:", "2", `bad\x1b[2Jcert`} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("status 输出缺少 %q:\n%s", want, r.stdout)
		}
	}
	if strings.ContainsRune(r.stdout, 0x1b) {
		t.Error("status 输出含未转义的终端控制字符")
	}
	if !strings.Contains(r.stderr, "警告: 已启用但未监听") {
		t.Errorf("stderr = %q", r.stderr)
	}

	ca := exec(t, Env{}, "--data-dir", dir, "remote", "status", "--ca")
	if ca.code != 0 || ca.stdout != fr.status.CaCertPem || ca.stderr != "" {
		t.Errorf("--ca = %d %q %q", ca.code, ca.stdout, ca.stderr)
	}
	fr.status.CaCertPem = ""
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "status", "--ca"); r.code != 1 || r.stdout != "" {
		t.Errorf("没有 CA 时 --ca 应退出码 1 且 stdout 为空: %d %q", r.code, r.stdout)
	}
}

func TestRemoteDevicesListAndRevoke(t *testing.T) {
	dir, fr := remoteDir(t)
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "devices", "list"); r.code != 0 || !strings.Contains(r.stdout, "没有已配对的设备") {
		t.Errorf("空列表: %d %q", r.code, r.stdout)
	}
	fr.devices = []*kernelv1.RemoteDevice{
		{DeviceId: "d1", Name: "手机", Role: kernelv1.RemoteRole_REMOTE_ROLE_ADMIN, CreatedAtNs: 5, LastSeenNs: 6},
		{DeviceId: "d2", Name: "坏\nrole", Role: 42, CreatedAtNs: 5, LastSeenNs: 6, RevokedAtNs: 7},
	}
	r := exec(t, Env{}, "--data-dir", dir, "remote", "devices", "list", "--all")
	if r.code != 0 || !strings.Contains(r.stdout, "admin") || !strings.Contains(r.stdout, "unknown") || strings.Contains(r.stdout, "坏\nrole") {
		t.Errorf("list: %d\n%s", r.code, r.stdout)
	}
	if !fr.requests()[len(fr.requests())-1].(*kernelv1.ListDevicesRequest).GetIncludeRevoked() {
		t.Error("--all 应传 include_revoked")
	}

	fr.revoke = &kernelv1.RevokeDeviceResponse{Device: &kernelv1.RemoteDevice{DeviceId: "d1", Name: "手机", Role: kernelv1.RemoteRole_REMOTE_ROLE_ADMIN, RevokedAtNs: 9}, NewlyRevoked: true}
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "devices", "revoke", "d1"); r.code != 0 || !strings.Contains(r.stdout, "已吊销设备 d1") {
		t.Errorf("revoke: %d %q", r.code, r.stdout)
	}
	fr.revoke.NewlyRevoked = false
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "devices", "revoke", "d1"); r.code != 0 || !strings.Contains(r.stdout, "此前已吊销") {
		t.Errorf("重复 revoke: %d %q", r.code, r.stdout)
	}
}

func TestRemoteConfirmCodeOutput(t *testing.T) {
	dir, fr := remoteDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "remote", "confirm-code", "--ttl", "30s")
	if r.code != 0 || !strings.Contains(r.stdout, fakeCode) || r.stderr != "" {
		t.Fatalf("confirm-code: %d %q %q", r.code, r.stdout, r.stderr)
	}
	if got := fr.requests()[0].(*kernelv1.CreateConfirmCodeRequest).GetTtlSeconds(); got != 30 {
		t.Errorf("ttl_seconds = %d", got)
	}
}

func TestRemoteDisable(t *testing.T) {
	dir, _ := remoteDir(t)
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "disable"); r.code != 0 || !strings.Contains(r.stdout, "远程管理已关闭") {
		t.Errorf("disable: %d %q", r.code, r.stdout)
	}
}

// 服务端错误：退出码 1，stdout 为空，错误里有操作名与服务端说明，不含凭证与会话 Token。
func TestRemoteServerErrorsExitCodeAndNoLeak(t *testing.T) {
	cmds := map[string][]string{
		"enable":       {"remote", "enable"},
		"disable":      {"remote", "disable"},
		"status":       {"remote", "status"},
		"pair":         {"remote", "pair", "--role", "ops", "--name", "x"},
		"devices list": {"remote", "devices", "list"},
		"revoke":       {"remote", "devices", "revoke", "d1"},
		"confirm-code": {"remote", "confirm-code"},
	}
	for name, args := range cmds {
		dir, fr := remoteDir(t)
		fr.err = connect.NewError(connect.CodeFailedPrecondition, errors.New("远程管理服务未运行"))
		r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...)
		if r.code != 1 || r.stdout != "" {
			t.Errorf("%s: code = %d stdout = %q，期望 1 且 stdout 为空", name, r.code, r.stdout)
		}
		if !strings.Contains(errString(r.err), "远程管理服务未运行") {
			t.Errorf("%s: 错误缺少服务端说明: %v", name, r.err)
		}
		for _, secret := range []string{fakePairURL, "FAKE-PAIR-TOKEN", fakeCode} {
			if strings.Contains(r.stderr+errString(r.err)+r.stdout, secret) {
				t.Errorf("%s: 输出或错误含凭证 %q", name, secret)
			}
		}
	}
}

// 无法连接内核（没有状态文件）退出码 3，且不输出任何内容。
func TestRemoteNotRunningExitCode3(t *testing.T) {
	for _, args := range [][]string{
		{"remote", "status"}, {"remote", "enable"}, {"remote", "disable"}, {"remote", "pair", "--role", "ops", "--name", "x"},
		{"remote", "devices", "list"}, {"remote", "devices", "revoke", "d1"}, {"remote", "confirm-code"},
	} {
		r := exec(t, Env{}, append([]string{"--data-dir", t.TempDir()}, args...)...)
		if r.code != 3 || r.stdout != "" {
			t.Errorf("%v: code = %d stdout = %q，期望 3", args, r.code, r.stdout)
		}
	}
}

// Token 错误时（鉴权失败）退出码 3，错误里不含会话 Token。
func TestRemoteUnauthenticatedExitCode3(t *testing.T) {
	dir, _ := remoteDir(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	writeState(t, dir, srv.Listener.Addr().String())
	r := exec(t, Env{}, "--data-dir", dir, "remote", "status")
	if r.code != 3 {
		t.Errorf("code = %d err = %v", r.code, r.err)
	}
}

// 请求头：会话 Token 与客户端类型 cli 随每个请求发送（exec 已断言 Token 不出现在任何输出里）。
func TestRemoteSendsAuthAndClientType(t *testing.T) {
	dir, fr := remoteDir(t)
	if r := exec(t, Env{}, "--data-dir", dir, "remote", "status"); r.code != 0 {
		t.Fatal(r.err)
	}
	if fr.auths[0] != "Bearer "+testToken || fr.clients[0] != "cli" {
		t.Errorf("auth = %q client = %q", fr.auths[0], fr.clients[0])
	}
}
