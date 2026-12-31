package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/remote"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// 本文件是远程网页管理接线进 daemon（Issue #86 R3a-2）的端到端测试：真实 runDaemon + 真实 HTTPS 监听（自签 CA，只监听 127.0.0.1）+
// 真实配对流程（POST /pair/<token>）与 Connect 客户端；二次验证走本机确认码路径（Passkey 路径由 remote 包的流程测试覆盖）。
// 沙箱、离线、不碰真实密钥库。

const (
	e2ePass      = "SENTINEL-E2E-REMOTE-PASS-7c1e5a90-3b2d-4f68-a1c4-9d0e8f7b6a53"
	resumeProc   = kernelv1connect.KernelServiceResumeProcedure
	unlockMethod = remote.MethodUnlockSecrets
)

// seedRemoteSettings 在 daemon 启动之前把远程配置写进数据目录（模拟此前经本机 CLI 启用过）。
func seedRemoteSettings(t *testing.T, dataDir string, s remote.Settings) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rs, err := remote.New(st, audit.New(st, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Enable(ctx, cliOrigin, s); err != nil {
		t.Fatal(err)
	}
}

// rawPost 发一个 POST 并返回状态码、响应体与响应头。
func rawPost(t *testing.T, hc *http.Client, url, contentType string, body []byte, hdr map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

// remoteDevice 是一台已配对的远程设备（真实兑换得到的 Cookie）。
type remoteDevice struct {
	role     remote.Role
	hc       *http.Client
	cookie   *http.Cookie
	kernel   kernelv1connect.KernelServiceClient
	addr     string
	deviceID string
}

// pairDevice 经控制器生成配对链接并用真实 HTTP 兑换，返回带 Cookie 的客户端。
func pairDevice(t *testing.T, ctl *remoteController, role remote.Role) remoteDevice {
	t.Helper()
	ticket, addr, err := ctl.CreatePairing("e2e-"+string(role), role, 0)
	if err != nil {
		t.Fatalf("CreatePairing(%s): %v", role, err)
	}
	ca, err := ctl.CACertPEM()
	if err != nil {
		t.Fatal(err)
	}
	cookie := redeemPairing(t, newRemoteHTTPClient(t, ca, addr, nil), addr, ticket.Token)
	return deviceFromCookie(t, ctl, role, addr, cookie)
}

func deviceFromCookie(t *testing.T, ctl *remoteController, role remote.Role, addr string, cookie *http.Cookie) remoteDevice {
	t.Helper()
	ca, err := ctl.CACertPEM()
	if err != nil {
		t.Fatal(err)
	}
	hc := newRemoteHTTPClient(t, ca, addr, cookie)
	d := remoteDevice{role: role, hc: hc, cookie: cookie, addr: addr, kernel: kernelv1connect.NewKernelServiceClient(hc, "https://"+addr+"/api")}
	code, body, _ := rawPost(t, hc, "https://"+addr+"/api"+remote.MethodGetSession, "application/json", []byte("{}"), nil)
	if code != http.StatusOK {
		t.Fatalf("GetSession(%s) = %d %s", role, code, body)
	}
	var sess struct {
		Device struct {
			DeviceID string `json:"deviceId"`
			Role     string `json:"role"`
		} `json:"device"`
		Devices []struct {
			DeviceID string `json:"deviceId"`
		} `json:"devices"`
		ListenNonLoopback bool `json:"listenNonLoopback"`
		Secrets           struct {
			Supported bool `json:"supported"`
			Locked    bool `json:"locked"`
		} `json:"secrets"`
	}
	if err := json.Unmarshal(body, &sess); err != nil {
		t.Fatal(err)
	}
	if sess.Device.Role != string(role) || sess.ListenNonLoopback {
		t.Fatalf("GetSession(%s) = %s", role, body)
	}
	d.deviceID = sess.Device.DeviceID
	return d
}

// reauth 经本机确认码路径（路径 B）为 action 换取一枚授权令牌：确认码由“本机”（控制器）生成，经远程接口兑换。
func (d remoteDevice) reauth(t *testing.T, ctl *remoteController, action string) string {
	t.Helper()
	code, err := ctl.CreateConfirmCode(0)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"action": action, "code": code.Code})
	status, resp, _ := rawPost(t, d.hc, "https://"+d.addr+"/api"+remote.MethodRedeemConfirmCode, "application/json", body, nil)
	if status != http.StatusOK {
		t.Fatalf("RedeemConfirmCode(%s, %s) = %d %s", d.role, action, status, resp)
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(resp, &tok); err != nil || tok.Token == "" {
		t.Fatalf("授权令牌响应异常：%s %v", resp, err)
	}
	return tok.Token
}

func (d remoteDevice) unlock(t *testing.T, pass, token string) (int, string) {
	t.Helper()
	hdr := map[string]string{}
	if token != "" {
		hdr[remote.ReauthHeader] = token
	}
	code, body, h := rawPost(t, d.hc, "https://"+d.addr+"/api"+unlockMethod, "application/octet-stream", []byte(pass), hdr)
	if token == "" && code == http.StatusForbidden {
		// 角色先于二次验证裁决：admin 缺令牌的 403 提示去做二次验证；角色不够的 403 不带该提示（不泄露“再验证就行”）。
		if has := h.Get(remote.ReauthRequiredHeader) == "required"; has != (d.role == remote.RoleAdmin) {
			t.Errorf("%s 无令牌 403 的 %s 头 = %v", d.role, remote.ReauthRequiredHeader, has)
		}
	}
	return code, string(body)
}

func wantCode(t *testing.T, what string, err error, want connect.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：期望 %v，实际成功", what, want)
	}
	if got := connect.CodeOf(err); got != want {
		t.Fatalf("%s：错误码 = %v（%v），期望 %v", what, got, err, want)
	}
}

// remoteStartProblem 在远程服务没有按 wantAddr 运行时返回诊断说明（完整状态、期望地址与 daemon 日志），否则返回空串。
func remoteStartProblem(st remoteStatus, wantAddr, logs string) string {
	if st.Running && st.Addr == wantAddr {
		return ""
	}
	return fmt.Sprintf("远程服务没有按期望监听 %s\n状态：%+v\ndaemon 日志：\n%s", wantAddr, st, logs)
}

// 默认关闭：没有任何配置时 daemon 不监听远程端口，也不产生任何 remote.* 审计；本机控制 API 不受影响。
func TestRemoteE2EDefaultOffListensNothing(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}, logs.logger())
	if h.ready.Remote == nil {
		t.Fatal("daemonReady.Remote 应始终装配（即使未启用）")
	}
	if st := h.ready.Remote.Status(); st.Running || st.Addr != "" {
		t.Fatalf("默认配置下远程服务不得运行：%+v", st)
	}
	if s, err := h.ready.RemoteStore.GetSettings(context.Background()); err != nil || s.Enabled {
		t.Fatalf("默认配置应是未启用：%+v %v", s, err)
	}
	if _, _, err := h.ready.Remote.CreatePairing("x", remote.RoleAdmin, 0); err == nil {
		t.Error("远程服务未运行时不得生成配对链接")
	}
	if _, err := cliClient(t, h).GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Errorf("本机控制 API 应照常工作：%v", err)
	}
	if strings.Contains(logs.String(), "远程管理服务已启动") {
		t.Errorf("默认关闭时不应出现启动日志：%s", logs.String())
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	for _, r := range readAudit(t, dataDir) {
		if strings.HasPrefix(r.Action, "remote.") {
			t.Errorf("默认关闭时不应有 remote.* 审计：%+v", r)
		}
	}
}

// 启用后的跨角色权限矩阵与二次验证：未配对 401；readonly 可看可急停但不能启停插件与解除急停；ops 可启停插件但不能解除急停；
// admin 须带授权令牌才能解除急停与解锁密钥库（令牌单次有效）。审计带设备元数据且不含口令 / Cookie / 令牌 / 确认码。
func TestRemoteE2ERolesAndReauth(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	writePlugin(t, root, "stub", manifestFor("cn.duohelm.test.stub")) // 没有 .venv：启动即 failed，不依赖 Python
	dataDir := filepath.Join(t.TempDir(), "data")
	addr := loopAddr(freePort(t))
	seedRemoteSettings(t, dataDir, autoCASettings(addr))
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{
		PluginsDir: root, DataDir: dataDir, SecretsBackend: "file", SecretsDeferredUnlock: true,
	}, logs.logger())
	ctl, ctx := h.ready.Remote, context.Background()
	if msg := remoteStartProblem(ctl.Status(), addr, logs.String()); msg != "" {
		t.Fatal("启用的配置应在 daemon 启动时监听：" + msg)
	}
	local := cliClient(t, h)

	// 未配对：401（HTTP）/ unauthenticated（Connect）；静态前端无需认证（配对失效提示页由前端渲染）。
	ca, err := ctl.CACertPEM()
	if err != nil {
		t.Fatal(err)
	}
	anon := newRemoteHTTPClient(t, ca, addr, nil)
	if code, _, _ := rawPost(t, anon, "https://"+addr+"/api"+plainProc, "application/json", []byte("{}"), nil); code != http.StatusUnauthorized {
		t.Errorf("未配对访问 /api = %d，期望 401", code)
	}
	_, err = kernelv1connect.NewKernelServiceClient(anon, "https://"+addr+"/api").GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	wantCode(t, "未配对 GetStatus", err, connect.CodeUnauthenticated)
	if resp, err := anon.Get("https://" + addr + "/"); err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("静态前端应可匿名加载：%v %v", resp, err)
	} else {
		_ = resp.Body.Close()
	}

	ro := pairDevice(t, ctl, remote.RoleReadonly)
	ops := pairDevice(t, ctl, remote.RoleOps)
	adm := pairDevice(t, ctl, remote.RoleAdmin)

	// readonly：能看、能急停；不能启停插件、不能解除急停、不能解锁密钥库。
	if _, err := ro.kernel.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("readonly GetStatus: %v", err)
	}
	if _, err := ro.kernel.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{})); err != nil {
		t.Fatalf("readonly ListPlugins: %v", err)
	}
	_, err = ro.kernel.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "stub"}))
	wantCode(t, "readonly StopPlugin", err, connect.CodePermissionDenied)
	_, err = ro.kernel.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: "stub"}))
	wantCode(t, "readonly StartPlugin", err, connect.CodePermissionDenied)
	_, err = ro.kernel.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{Name: "stub"}))
	wantCode(t, "readonly PausePlugin", err, connect.CodePermissionDenied)
	if _, err := ro.kernel.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "readonly 急停"})); err != nil {
		t.Fatalf("急停对所有角色开放，readonly Halt: %v", err)
	}
	if hs, err := local.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{})); err != nil || !hs.Msg.GetHalt().GetHalted() {
		t.Fatalf("远程急停应立即在内核生效：%v %v", hs, err)
	}
	_, err = ro.kernel.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "readonly 不得解除"}))
	wantCode(t, "readonly Resume", err, connect.CodePermissionDenied)
	if code, _ := ro.unlock(t, e2ePass, ""); code != http.StatusForbidden {
		t.Errorf("readonly 解锁密钥库 = %d，期望 403", code)
	}

	// ops：能启停插件；不能解除急停（即使带了 admin 才能拿到的令牌路径也不行：角色先于二次验证裁决）。
	if _, err := ops.kernel.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "stub"})); err != nil {
		t.Fatalf("ops StopPlugin: %v", err)
	}
	eventually(t, 30*time.Second, "插件被远程停用后进入 off", func() bool {
		return listPlugins(t, local)["stub"].GetDisabled()
	})
	if _, err := ops.kernel.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: "stub"})); err != nil {
		t.Fatalf("ops StartPlugin: %v", err)
	}
	_, err = ops.kernel.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "ops 不得解除"}))
	wantCode(t, "ops Resume", err, connect.CodePermissionDenied)
	if code, _, _ := rawPost(t, ops.hc, "https://"+ops.addr+"/api"+remote.MethodRedeemConfirmCode, "application/json", []byte(`{"action":"`+resumeProc+`","code":"AAAAAAAA"}`), nil); code != http.StatusForbidden {
		// ops 无权的高危动作不给签发令牌（也不碰确认码）。
		t.Errorf("ops 兑换 Resume 的二次验证令牌 = %d，期望 403", code)
	}

	// admin：解除急停需要二次验证。没有令牌 → 拒绝并提示；带令牌 → 通过；令牌单次有效。
	_, err = adm.kernel.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "admin 无令牌"}))
	wantCode(t, "admin 无令牌 Resume", err, connect.CodePermissionDenied)
	if hs, _ := local.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{})); !hs.Msg.GetHalt().GetHalted() {
		t.Fatal("没有授权令牌的 Resume 不得解除急停")
	}
	tok := adm.reauth(t, ctl, resumeProc)
	req := connect.NewRequest(&kernelv1.ResumeRequest{Reason: "admin 已二次验证"})
	req.Header().Set(remote.ReauthHeader, tok)
	if _, err := adm.kernel.Resume(ctx, req); err != nil {
		t.Fatalf("admin 带授权令牌 Resume: %v", err)
	}
	if hs, _ := local.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{})); hs.Msg.GetHalt().GetHalted() {
		t.Fatal("带授权令牌的 Resume 应解除急停")
	}
	if _, err := ro.kernel.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "再次急停"})); err != nil {
		t.Fatal(err)
	}
	reuse := connect.NewRequest(&kernelv1.ResumeRequest{Reason: "重放令牌"})
	reuse.Header().Set(remote.ReauthHeader, tok)
	_, err = adm.kernel.Resume(ctx, reuse)
	wantCode(t, "重放已使用的令牌", err, connect.CodePermissionDenied)
	// 令牌绑定动作：为 Resume 签发的令牌不能用来解锁密钥库。
	tokResume := adm.reauth(t, ctl, resumeProc)
	if code, _ := adm.unlock(t, e2ePass, tokResume); code != http.StatusForbidden {
		t.Errorf("挪用 Resume 令牌解锁 = %d，期望 403", code)
	}

	// Shutdown 是本机专用方法（Issue #87 P8.0）：任何远程角色（含 admin）都被拒绝，daemon 不停机、不写 kernel.shutdown 审计。
	for _, d := range []remoteDevice{ro, ops, adm} {
		_, err = d.kernel.Shutdown(ctx, connect.NewRequest(&kernelv1.ShutdownRequest{Reason: "远程 " + string(d.role)}))
		wantCode(t, string(d.role)+" 远程 Shutdown", err, connect.CodePermissionDenied)
		if code, _, _ := rawPost(t, d.hc, "https://"+d.addr+"/api"+kernelv1connect.KernelServiceShutdownProcedure, "application/json", []byte("{}"), nil); code != http.StatusForbidden {
			t.Errorf("%s 远程 Shutdown 的 HTTP 状态 = %d，期望 403", d.role, code)
		}
	}
	if _, err := local.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("远程 Shutdown 被拒后 daemon 应仍在运行: %v", err)
	}

	// 远程解锁密钥库（admin + 二次验证）：无令牌 403；令牌正确且口令正确 → 解锁；锁回后口令错误保持锁定。
	if code, _ := adm.unlock(t, e2ePass, ""); code != http.StatusForbidden {
		t.Errorf("无令牌解锁 = %d，期望 403", code)
	}
	if _, locked := h.ready.LockedSecrets.Status(); !locked {
		t.Fatal("解锁前密钥库应处于锁定态")
	}
	if code, body := adm.unlock(t, e2ePass, adm.reauth(t, ctl, unlockMethod)); code != http.StatusOK {
		t.Fatalf("远程解锁 = %d %s", code, body)
	}
	if _, locked := h.ready.LockedSecrets.Status(); locked {
		t.Fatal("远程解锁后密钥库应已解锁")
	}
	if err := h.ready.LockedSecrets.Lock(); err != nil {
		t.Fatal(err)
	}
	if code, body := adm.unlock(t, "WRONG-"+e2ePass, adm.reauth(t, ctl, unlockMethod)); code != http.StatusBadRequest || !strings.Contains(body, "bad_passphrase") {
		t.Fatalf("错误口令 = %d %s，期望 400 bad_passphrase", code, body)
	}
	if _, locked := h.ready.LockedSecrets.Status(); !locked {
		t.Fatal("口令错误应保持锁定")
	}
	if code, body := adm.unlock(t, e2ePass, adm.reauth(t, ctl, unlockMethod)); code != http.StatusOK {
		t.Fatalf("再次远程解锁 = %d %s", code, body)
	}

	// 设备列表可见性：readonly 只看到自己，admin 看到全部（会话信息接口）。
	for _, c := range []struct {
		d    remoteDevice
		want int
	}{{ro, 1}, {ops, 1}, {adm, 3}} {
		_, body, _ := rawPost(t, c.d.hc, "https://"+c.d.addr+"/api"+remote.MethodGetSession, "application/json", []byte("{}"), nil)
		var s struct {
			Devices []struct{} `json:"devices"`
		}
		if err := json.Unmarshal(body, &s); err != nil || len(s.Devices) != c.want {
			t.Errorf("%s 看到的设备数 = %d，期望 %d（%s）", c.d.role, len(s.Devices), c.want, body)
		}
	}

	if err := h.stop(t); err != nil {
		t.Fatalf("daemon 退出: %v", err)
	}

	// 审计：远程写操作带设备元数据；敏感值（口令、Cookie、授权令牌、确认码）不出现在审计与日志里。
	rows := readAudit(t, dataDir)
	find := func(action, deviceID string) *auditRow {
		for i := range rows {
			if rows[i].Action == action && rows[i].Payload["device_id"] == deviceID {
				return &rows[i]
			}
		}
		return nil
	}
	if r := find("kernel.halt", ro.deviceID); r == nil || r.Payload["client"] != "web" || r.Payload["role"] != "readonly" || r.Payload["remote_addr"] != "127.0.0.1" {
		t.Errorf("readonly 的 kernel.halt 审计应带 client / role / remote_addr / device_id：%+v", r)
	}
	if r := find("kernel.resume", adm.deviceID); r == nil || r.Payload["reauth_method"] != "confirm_code" || r.Payload["client"] != "web" {
		t.Errorf("admin 的 kernel.resume 审计应带 reauth_method = confirm_code：%+v", r)
	}
	if r := find("plugin.stop", ops.deviceID); r == nil || r.Payload["client"] != "web" || r.Payload["role"] != "ops" {
		t.Errorf("ops 的 plugin.stop 审计应带设备元数据：%+v", r)
	}
	for _, r := range rows {
		if r.Action == "kernel.shutdown" {
			t.Errorf("被拒绝的远程 Shutdown 不得写 kernel.shutdown 审计：%+v", r)
		}
	}
	unlockedOK := 0
	for _, r := range rows {
		if r.Action == "remote.security" && r.Payload["reason"] == remote.ReasonSecretsUnlocked && r.Payload["device_id"] == adm.deviceID {
			unlockedOK++
		}
	}
	if unlockedOK != 2 {
		t.Errorf("remote.security 应记录两次成功的远程解锁，实际 %d", unlockedOK)
	}
	dump, _ := json.Marshal(rows)
	secretsToHide := []string{e2ePass, tok, tokResume, ro.cookie.Value, ops.cookie.Value, adm.cookie.Value}
	assertNoToken(t, secretsToHide, logs.String(), rows)
	if bytes.Contains(dump, []byte(e2ePass)) {
		t.Error("审计里出现了口令")
	}
}

// 经控制器热开关与改地址：无需重启 daemon。停用 / 改地址时活跃长流（WatchEvents）被断开，本机控制 API 不受影响；
// 已配对设备在重新启用后仍有效。
func TestRemoteE2EHotToggleAndChangeAddr(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	ctl, rs, ctx := h.ready.Remote, h.ready.RemoteStore, context.Background()
	local := cliClient(t, h)
	addrA, addrB := loopAddr(freePort(t)), loopAddr(freePort(t))

	refused(t, addrA)
	if _, err := rs.Enable(ctx, cliOrigin, autoCASettings(addrA)); err != nil {
		t.Fatal(err)
	}
	refused(t, addrA) // 写库本身不会让监听器出现：必须经控制器热生效
	if err := ctl.Reconfigure(ctx); err != nil {
		t.Fatalf("Reconfigure（启用）: %v", err)
	}
	dev := pairDevice(t, ctl, remote.RoleReadonly)

	// 远程事件流：readonly 可订阅。反复经本机切换急停产生事件，直到远程流收到第一条事件。
	events, streamErr := watch(t, dev.kernel, ctx)
	waitRemoteStreamReady(t, local, events, streamErr, "e2e")

	// 改监听地址：旧端口关闭、远程长流断开；新端口可用，旧 Cookie（设备在库里）继续有效。
	if _, err := rs.Enable(ctx, cliOrigin, autoCASettings(addrB)); err != nil {
		t.Fatal(err)
	}
	if err := ctl.Reconfigure(ctx); err != nil {
		t.Fatalf("Reconfigure（改地址）: %v", err)
	}
	drainUntilClosed(t, events, "改地址后远程事件流应结束")
	refused(t, addrA)
	moved := deviceFromCookie(t, ctl, remote.RoleReadonly, addrB, dev.cookie)
	if _, err := moved.kernel.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("新地址上已配对设备 GetStatus: %v", err)
	}
	if _, err := local.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("改地址期间本机控制 API 应不受影响：%v", err)
	}

	// 停用：新端口关闭、再开一条远程长流也被断开；本机 API 仍可用。
	events2, streamErr2 := watch(t, moved.kernel, ctx)
	waitRemoteStreamReady(t, local, events2, streamErr2, "e2e2")
	if err := rs.Disable(ctx, cliOrigin); err != nil {
		t.Fatal(err)
	}
	if err := ctl.Reconfigure(ctx); err != nil {
		t.Fatalf("Reconfigure（停用）: %v", err)
	}
	drainUntilClosed(t, events2, "停用后远程事件流应结束")
	refused(t, addrB)
	if st := ctl.Status(); st.Running {
		t.Fatalf("停用后不得运行：%+v", st)
	}
	if _, err := local.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("停用远程后本机控制 API 应不受影响：%v", err)
	}

	// 重新启用到新地址 C：同一设备 Cookie 仍有效（停止只丢内存状态）。
	addrC := loopAddr(freePort(t))
	if _, err := rs.Enable(ctx, cliOrigin, autoCASettings(addrC)); err != nil {
		t.Fatal(err)
	}
	if err := ctl.Reconfigure(ctx); err != nil {
		t.Fatal(err)
	}
	again := deviceFromCookie(t, ctl, remote.RoleReadonly, addrC, dev.cookie)
	if _, err := again.kernel.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("重新启用后已配对设备 GetStatus: %v", err)
	}
	// 吊销设备：下一次请求立即 401。
	if _, err := rs.Revoke(ctx, cliOrigin, again.deviceID); err != nil {
		t.Fatal(err)
	}
	_, err := again.kernel.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	wantCode(t, "吊销后 GetStatus", err, connect.CodeUnauthenticated)
}

// waitRemoteStreamReady 让刚发起的远程事件流真正建立并收到第一条事件。`watch` 在独立协程里异步建立请求并订阅事件总线，
// 订阅完成的时刻不可预知，所以不能只触发固定次数的事件：这里反复经本机切换急停产生事件，直到远程流收到第一条（30 秒上限）。
func waitRemoteStreamReady(t *testing.T, local kernelv1connect.KernelServiceClient, events <-chan *kernelv1.Event, streamErr *atomic.Value, reason string) *kernelv1.Event {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for halted := false; ; halted = !halted {
		if time.Now().After(deadline) {
			t.Fatal("30 秒内远程事件流没有收到事件")
		}
		var err error
		if halted {
			_, err = local.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: reason}))
		} else {
			_, err = local.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: reason}))
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("远程事件流意外结束：%v", streamErr.Load())
			}
			return ev
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func drainUntilClosed(t *testing.T, events <-chan *kernelv1.Event, what string) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatalf("15 秒内没有结束：%s", what)
		}
	}
}

// 停机：有活跃远程长流时 daemon 迅速有序退出（远程服务最先关闭并取消长流），端口随之释放。
func TestRemoteE2EShutdownClosesRemoteStreams(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	addr := loopAddr(freePort(t))
	seedRemoteSettings(t, dataDir, autoCASettings(addr))
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}, logs.logger())
	if msg := remoteStartProblem(h.ready.Remote.Status(), addr, logs.String()); msg != "" {
		t.Fatal("启用的配置应在启动时监听：" + msg)
	}
	local, ctx := cliClient(t, h), context.Background()
	dev := pairDevice(t, h.ready.Remote, remote.RoleReadonly)
	events, streamErr := watch(t, dev.kernel, ctx)
	waitRemoteStreamReady(t, local, events, streamErr, "e2e")
	start := time.Now()
	if err := h.stop(t); err != nil {
		t.Fatalf("daemon 退出: %v", err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("有活跃远程长流时停机耗时 %v，应迅速完成", d)
	}
	drainUntilClosed(t, events, "停机后远程事件流应结束")
	refused(t, addr)
}

// 启用但无法启动（端口被占用）：daemon 仍启动，远程保持关闭并带 LastError，其余功能正常；释放端口后 Reconfigure 恢复。
func TestRemoteE2EStartFailureKeepsDaemonUp(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	busy := listenLoopback(t)
	t.Cleanup(func() { _ = busy.Close() })
	addr := busy.Addr().String()
	seedRemoteSettings(t, dataDir, autoCASettings(addr))
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}, logs.logger())
	st := h.ready.Remote.Status()
	if st.Running || st.LastError == "" {
		t.Fatalf("端口被占用时远程应保持关闭并记录原因：%+v", st)
	}
	if !strings.Contains(st.LastError, addr) {
		t.Errorf("LastError 应带被占用的地址 %s：%q", addr, st.LastError)
	}
	if !strings.Contains(logs.String(), "远程管理服务未启动") {
		t.Errorf("应记录启动失败的错误日志：%s", logs.String())
	}
	// 用这次真实的启动失败验证诊断内容。LastError 按 %+v 的字段名匹配：日志里也有同一句错误，只匹配错误文本分不出状态有没有输出。
	msg := remoteStartProblem(st, addr, logs.String())
	if !strings.Contains(msg, "LastError:"+st.LastError) || !strings.Contains(msg, "远程管理服务未启动") {
		t.Errorf("启动失败的诊断应含 LastError 与 daemon 日志：%q", msg)
	}
	if _, err := cliClient(t, h).GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Errorf("远程启动失败不得影响本机控制 API：%v", err)
	}
	_ = busy.Close()
	if err := h.ready.Remote.Reconfigure(context.Background()); err != nil {
		t.Fatalf("释放端口后 Reconfigure: %v", err)
	}
	if st := h.ready.Remote.Status(); !st.Running || st.LastError != "" {
		t.Fatalf("恢复后状态 = %+v", st)
	}
}
