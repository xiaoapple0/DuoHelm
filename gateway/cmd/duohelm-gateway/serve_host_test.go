package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 本文件验证 serve --plugin-dir 经 gateway/internal/host 真实托管 plugins/sim-echo 子进程（Issue #85 G2e）。
// 离线：直接启动 plugins/sim-echo/.venv 里的解释器。环境必须事先准备好：uv sync --frozen --directory plugins/sim-echo
// （task py:sync-plugins）；.venv 不存在时测试直接失败并给出这条命令，而不是静默跳过。

const simEchoRelDir = "../../../plugins/sim-echo"

func simEchoDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(simEchoRelDir)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func requireSimEchoVenv(t *testing.T) string {
	t.Helper()
	dir := simEchoDir(t)
	py := filepath.Join(dir, ".venv", "bin", "python")
	if runtime.GOOS == "windows" {
		py = filepath.Join(dir, ".venv", "Scripts", "python.exe")
	}
	if _, err := os.Stat(py); err != nil {
		t.Fatalf("sim-echo 的 .venv 解释器不可用（%v）：请先执行 uv sync --frozen --directory plugins/sim-echo（task py:sync-plugins）", err)
	}
	return dir
}

// 指定 --plugin-dir 但插件目录没有 .venv：serve 必须以明确错误失败（退出码 1、提示 uv sync --frozen），
// 不得退回回声后端，也不留下监听或状态文件。
func TestServePluginDirWithoutVenvFails(t *testing.T) {
	sb := testsandbox.New(t)
	plugin := filepath.Join(sb.Root, "plugin-no-venv")
	if err := os.MkdirAll(plugin, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(simEchoDir(t), "duohelm.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugin, "duohelm.toml"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(sb.Root, "gw")
	r := call(t, Env{}, "serve", "--data-dir", dir, "--listen", "127.0.0.1:0", "--plugin-dir", plugin)
	if r.code != exitRuntime || !strings.Contains(r.errText(), "uv sync --frozen") {
		t.Fatalf("缺 .venv: 退出码 %d, 错误 %v", r.code, r.err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gateway-api.json")); !os.IsNotExist(err) {
		t.Errorf("启动失败不应留下状态文件, Stat 错误 = %v", err)
	}

	r = call(t, Env{}, "serve", "--data-dir", filepath.Join(sb.Root, "gw2"), "--listen", "127.0.0.1:0", "--plugin-dir", filepath.Join(sb.Root, "absent"))
	if r.code != exitRuntime || r.err == nil {
		t.Fatalf("插件目录不存在: 退出码 %d, 错误 %v", r.code, r.err)
	}
}

// 完整链路：serve --plugin-dir sim-echo → status 列出托管插件 → 内核经真实 mTLS 配对、心跳与同步 →
// Echo / EchoStream 经网关转发到真实 sim-echo 子进程（应答 pid 是插件自己的）→ 停机后插件进程已退出。
func TestServeHostsRealSimEcho(t *testing.T) {
	plugin := requireSimEchoVenv(t)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1") // 不往仓库工作区里写 __pycache__
	g := startGateway(t, Env{}, "", "--plugin-dir", plugin)

	r := g.run("status", "--json")
	if r.code != 0 || !strings.Contains(r.stdout, "cn.duohelm.sim.echo") || !strings.Contains(r.stdout, "0.1.0") {
		t.Fatalf("status 应列出真实托管的 sim-echo (code=%d):\n%s", r.code, r.stdout)
	}
	if h := r.stdout; !strings.Contains(h, "sim-echo") {
		t.Errorf("托管插件名应是插件目录名 sim-echo:\n%s", h)
	}

	st := g.status()
	fp, listenAddr := field(t, st, "server_cert_fingerprint").(string), field(t, st, "listen_addr").(string)
	code := field(t, parseJSON(t, g.run("pair", "--json").stdout), "pairing_code").(string)
	peer := dialKernel(t, listenAddr, fp, newKernelCert(t))
	if _, err := peer.control.Pair(rpcCtx(t), &gatewayv1.PairRequest{PairingCode: code, KernelId: "k"}); err != nil {
		t.Fatal(err)
	}
	hbCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := peer.control.Heartbeat(hbCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&gatewayv1.HeartbeatPing{Seq: 1, SentAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.control.SyncSafetyState(rpcCtx(t), &gatewayv1.SyncSafetyStateRequest{ReconcileNonce: "n"}); err != nil {
		t.Fatal(err)
	}

	echo := echov1.NewEchoServiceClient(peer.cc)
	resp, err := echo.Echo(rpcCtx(t), &echov1.EchoRequest{Message: "经网关转发"})
	if err != nil {
		t.Fatalf("Echo: %v", err)
	}
	pluginPID := int(resp.GetPid())
	if resp.GetMessage() != "经网关转发" || pluginPID <= 0 || pluginPID == os.Getpid() {
		t.Fatalf("Echo = %v（网关 pid %d）", resp, os.Getpid())
	}
	es, err := echo.EchoStream(rpcCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"x", "y"} {
		if err := es.Send(&echov1.EchoStreamRequest{Message: m}); err != nil {
			t.Fatal(err)
		}
		got, err := es.Recv()
		if err != nil || got.GetMessage() != m || int(got.GetPid()) != pluginPID {
			t.Fatalf("EchoStream(%s) = %v, %v", m, got, err)
		}
	}
	if err := es.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := es.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("半关闭后应为 io.EOF，实际 %v", err)
	}

	g.stop()
	deadline := time.Now().Add(30 * time.Second)
	for pidAlive(pluginPID) {
		if time.Now().After(deadline) {
			killPID(pluginPID)
			t.Fatalf("网关停机后 sim-echo 插件进程 %d 仍然存活", pluginPID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
