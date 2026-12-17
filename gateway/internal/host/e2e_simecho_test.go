package host

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 这组测试把真实的 Python 模拟回声插件（plugins/sim-echo）放进真实的宿主：拉起、握手、Echo / EchoStream、停机、
// 以及“网关被强杀后插件进程树不残留”。
//
// 离线：直接启动 plugins/sim-echo/.venv 里的解释器，不联网下载任何东西。环境必须事先准备好：
//
//	uv sync --frozen --directory plugins/sim-echo     （即 task py:sync-plugins）
//
// .venv 不存在时测试直接失败并给出这条命令，而不是静默跳过——跳过会让整组端到端检查在漏掉准备步骤时悄悄变成“绿”。

const (
	simEchoRelDir = "../../../plugins/sim-echo"
	simEchoID     = "cn.duohelm.sim.echo"
	// 端到端的握手时限：慢 CI 上冷启动解释器并导入 grpc 可能要数秒。
	e2eHandshake = 30 * time.Second
	// 网关强杀后等待插件进程树被 OS 机制回收的上限。
	reapWait = 30 * time.Second
)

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
	py := venvPython(dir, runtime.GOOS)
	if _, err := os.Stat(py); err != nil {
		t.Fatalf("sim-echo 的 .venv 解释器不可用（%v）：请先执行 uv sync --frozen --directory plugins/sim-echo（task py:sync-plugins）", err)
	}
	return dir
}

// simEchoConfig 是指向真实 sim-echo 的宿主配置（使用默认的 .venv 命令构建器）。
func simEchoConfig(t *testing.T, sb *testsandbox.Sandbox, logs io.Writer) Config {
	t.Helper()
	runDir := filepath.Join(sb.Root, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return Config{
		PluginDir:        requireSimEchoVenv(t),
		RuntimeDir:       runDir,
		Logger:           slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		HandshakeTimeout: e2eHandshake,
		HealthInterval:   200 * time.Millisecond,
		HealthTimeout:    10 * time.Second,
		ShutdownTimeout:  10 * time.Second,
	}
}

func TestSimEchoEchoAndEchoStream(t *testing.T) {
	sb := testsandbox.New(t)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1") // 不往仓库工作区里写 __pycache__（editable 安装让包目录就在仓库里）
	logs := &logSink{}
	cfg := simEchoConfig(t, sb, logs)
	h, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Start: %v\n日志：\n%s", err, logs.String())
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = h.Stop()
		}
	})

	ps := h.Plugins()
	if len(ps) != 1 || ps[0].GetName() != "sim-echo" || ps[0].GetPluginId() != simEchoID || ps[0].GetPluginVersion() != "0.1.0" || ps[0].GetState() != stActive {
		t.Fatalf("Plugins() = %v", ps)
	}
	conn, err := h.Conn(ctxTimeout(t, 5*time.Second))
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}

	// Echo 一元调用：消息原样返回，pid 是插件进程自己的 pid（不是网关的）。
	ctx := ctxTimeout(t, 30*time.Second)
	resp, err := echov1.NewEchoServiceClient(conn).Echo(ctx, &echov1.EchoRequest{Message: "你好, sim-echo"})
	if err != nil {
		t.Fatalf("Echo: %v", err)
	}
	if resp.GetMessage() != "你好, sim-echo" {
		t.Errorf("Echo message = %q", resp.GetMessage())
	}
	pluginPID := int(resp.GetPid())
	if pluginPID <= 0 || pluginPID == os.Getpid() {
		t.Errorf("Echo pid = %d，应是独立的插件进程（网关 pid %d）", pluginPID, os.Getpid())
	}

	// EchoStream 双向流：每条请求一条应答，半关闭后服务端有序结束。
	stream, err := echov1.NewEchoServiceClient(conn).EchoStream(ctx)
	if err != nil {
		t.Fatalf("EchoStream: %v", err)
	}
	msgs := []string{"a", "b", "c"}
	for _, m := range msgs {
		if err := stream.Send(&echov1.EchoStreamRequest{Message: m}); err != nil {
			t.Fatalf("Send(%s): %v", m, err)
		}
		got, err := stream.Recv()
		if err != nil || got.GetMessage() != m || int(got.GetPid()) != pluginPID {
			t.Fatalf("Recv(%s) = %v, %v", m, got, err)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("半关闭后 Recv 应为 io.EOF，实际 %v", err)
	}

	// 停机：Shutdown RPC → 进程树回收 → 会话目录删除。
	if err := h.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped = true
	requireDead(t, "sim-echo 插件进程", pluginPID, 15*time.Second)
	requireDead(t, "sim-echo 启动进程", h.PID(), 15*time.Second)
	requireEmptyDir(t, cfg.RuntimeDir)
	if got := h.Plugins()[0].GetState(); got != stStopped {
		t.Errorf("停止后状态 = %v", got)
	}
	if _, err := h.Conn(context.Background()); err == nil {
		t.Error("停止后 Conn 应返回错误")
	}
}

// 插件 .venv 缺失必须是明确的启动错误（不是挂起、不是回落到别的解释器），且不留下任何会话目录。
func TestStartWithoutVenvIsClearError(t *testing.T) {
	sb := testsandbox.New(t)
	plugin := filepath.Join(sb.Root, "no-venv")
	if err := os.MkdirAll(plugin, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(simEchoDir(t), ManifestFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugin, ManifestFileName), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(sb.Root, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := Start(context.Background(), Config{PluginDir: plugin, RuntimeDir: runDir})
	if err == nil {
		_ = h.Stop()
		t.Fatal(".venv 缺失却启动成功")
	}
	if !errors.Is(err, ErrVenvMissing) {
		t.Errorf("err = %v，应包装 ErrVenvMissing", err)
	}
	if !strings.Contains(err.Error(), "uv sync --frozen") {
		t.Errorf("错误应提示准备命令 uv sync --frozen：%v", err)
	}
	requireEmptyDir(t, runDir)
}

// ---------------------------------------------------------------------------
// 强杀网关后无残留插件进程

const (
	envGatewayRuntime = "HOSTTEST_RUNTIME"
	envGatewayPlugin  = "HOSTTEST_PLUGIN"
)

// gatewayMain 是“网关进程”的替身：在独立进程里用真实 sim-echo 启动宿主，把插件 pid（Echo 应答里的 pid 与启动进程 pid）
// 写到标记目录后永远阻塞，等父测试把它强杀。它与真实网关一样链接了 proctree，POSIX 的 watchdog 重入随之可用。
func gatewayMain(dir string) int {
	h, err := Start(context.Background(), Config{
		PluginDir:        os.Getenv(envGatewayPlugin),
		RuntimeDir:       os.Getenv(envGatewayRuntime),
		HandshakeTimeout: e2eHandshake,
	})
	if err != nil {
		writeMarker(dir, "start-error", err.Error())
		return 20
	}
	conn, err := h.Conn(context.Background())
	if err != nil {
		writeMarker(dir, "start-error", err.Error())
		return 21
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := echov1.NewEchoServiceClient(conn).Echo(ctx, &echov1.EchoRequest{Message: "ping"})
	if err != nil {
		writeMarker(dir, "start-error", err.Error())
		return 22
	}
	writeMarker(dir, "launcher-pid", strconv.Itoa(h.PID()))
	writeMarker(dir, "plugin-pid", strconv.FormatInt(resp.GetPid(), 10))
	time.Sleep(10 * time.Minute) // 等父测试强杀；不调用 Stop，模拟网关崩溃
	return 0
}

func TestKillingGatewayLeavesNoPluginProcess(t *testing.T) {
	plugin := requireSimEchoVenv(t)
	sb := testsandbox.New(t)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	markers := filepath.Join(sb.Root, "marks")
	runDir := filepath.Join(sb.Root, "run")
	for _, d := range []string{markers, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), envRole+"=gateway", envDir+"="+markers, envGatewayRuntime+"="+runDir, envGatewayPlugin+"="+plugin)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	gwPID := cmd.Process.Pid
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { // 失败时也不留下网关替身
		_ = cmd.Process.Kill()
		<-exited
	})

	waitMarker := func(name string) string {
		deadline := time.Now().Add(90 * time.Second)
		for {
			if b, err := os.ReadFile(filepath.Join(markers, name)); err == nil {
				return string(b)
			}
			if b, err := os.ReadFile(filepath.Join(markers, "start-error")); err == nil {
				t.Fatalf("网关替身启动失败：%s", b)
			}
			select {
			case <-exited:
				t.Fatalf("网关替身在写出 %s 之前退出", name)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待标记 %s 超时", name)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	pluginPID := parsePID(t, waitMarker("plugin-pid"))
	launcherPID := parsePID(t, waitMarker("launcher-pid"))
	if !pidAlive(pluginPID) || !pidAlive(launcherPID) {
		t.Fatalf("强杀前插件进程应在运行（插件 %d 存活=%v，启动进程 %d 存活=%v）", pluginPID, pidAlive(pluginPID), launcherPID, pidAlive(launcherPID))
	}

	// 强杀网关：它没有任何机会执行 Stop，进程树只能靠 proctree 的 OS 机制回收。
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-exited
	requireDead(t, "被强杀网关的 sim-echo 插件进程", pluginPID, reapWait)
	requireDead(t, "被强杀网关的 sim-echo 启动进程", launcherPID, reapWait)
	if pidAlive(gwPID) {
		t.Errorf("网关替身 %d 应已退出", gwPID)
	}
}
