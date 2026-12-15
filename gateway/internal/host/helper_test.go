package host

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 模拟插件（TestHelperProcess 模式）：测试二进制自己按环境变量重入并扮演插件，不依赖 Python、uv 或外部可执行文件。
// 环境变量名不以 DUOHELM_ 开头（沙箱会清除这类前缀）。
const (
	envRole = "HOSTTEST_ROLE" // plugin | sleeper | gateway
	envMode = "HOSTTEST_MODE"
	envDir  = "HOSTTEST_DIR" // 辅助进程写 pid / token 等标记文件的目录
)

// 模拟插件的行为模式。
const (
	modeOK            = "ok"              // 握手成功、Health 就绪、收到 Shutdown 后退出 0
	modeCrashAtStart  = "crash-at-start"  // 立刻以 3 退出（就绪之前）
	modeNeverReady    = "never-ready"     // 不写就绪文件（握手超时）
	modeBadID         = "bad-id"          // Handshake 返回错误的 plugin_id
	modeBadVersion    = "bad-version"     // Handshake 返回错误的 plugin_version
	modeBadMinor      = "bad-minor"       // Handshake 报告的 echo 契约次版本低于清单要求
	modeMissContract  = "miss-contract"   // Handshake 漏报清单声明的 echo 契约
	modeBadToken      = "bad-token"       // 服务端用另一个 Token，宿主的握手被 UNAUTHENTICATED 拒绝
	modeCrashWhenLive = "crash-when-live" // 握手成功、首次 Health 通过后 300ms 以 4 崩溃
	modeHealthFail    = "health-fail"     // 握手与首次 Health 就绪，之后 Health 恒返回 ready=false
	modeFirstNotReady = "first-not-ready" // 首次 Health 即 ready=false
	modeHangShutdown  = "hang-shutdown"   // Shutdown RPC 返回成功但进程不退出，只有强杀才能结束
	modeGrandchild    = "grandchild"      // 握手成功后派生一个长期阻塞的孙进程
	modeLeakHandshake = "leak-handshake"  // Handshake 把会话 Token 当作 plugin_id 回显
	modeChatty        = "chatty"          // 并发向 stdout / stderr 写大量输出，含 Token
)

const (
	testPluginID      = "cn.duohelm.host.fake"
	testPluginVersion = "0.2.0"
	chattyLines       = 4000
)

const fakeManifest = `
[plugin]
id = "cn.duohelm.host.fake"
name = "宿主测试插件"
version = "0.2.0"
kind = "infrastructure"
tier = 2
contracts = [
  "duohelm.plugin.v1 ^1.0",
  "duohelm.echo.v1 ^1.0",
]
runtime = "python"
entrypoint = "fake_entry"
requires-python = ">=3.11"
`

// TestHelperProcess 不是真正的测试：以辅助进程身份运行时由 fixture 重入；环境变量里没有角色时立即返回。
func TestHelperProcess(t *testing.T) {
	switch os.Getenv(envRole) {
	case "":
		return
	case "plugin":
		os.Exit(pluginMain(os.Getenv(envMode), os.Getenv(envDir)))
	case "sleeper":
		writeMarker(os.Getenv(envDir), "sleeper-pid", strconv.Itoa(os.Getpid()))
		time.Sleep(10 * time.Minute)
		os.Exit(0)
	case "gateway":
		os.Exit(gatewayMain(os.Getenv(envDir)))
	}
}

// fakePlugin 是模拟插件的 PluginLifecycle + EchoService 服务端。
type fakePlugin struct {
	pluginv1.UnimplementedPluginLifecycleServer
	echov1.UnimplementedEchoServiceServer
	mode string
	stop chan struct{}
	once sync.Once
	tok  string
	hn   atomic.Int32
}

func (f *fakePlugin) Handshake(_ context.Context, _ *pluginv1.HandshakeRequest) (*pluginv1.HandshakeResponse, error) {
	resp := &pluginv1.HandshakeResponse{
		PluginId:        testPluginID,
		PluginVersion:   testPluginVersion,
		ContractVersion: lifecycleContract,
		ContractVersions: map[string]string{
			lifecycleContract: "1.0.0",
			"duohelm.echo.v1": "1.0.0",
		},
	}
	switch f.mode {
	case modeLeakHandshake:
		resp.PluginId = f.tok
	case modeBadID:
		resp.PluginId = "cn.evil.other"
	case modeBadVersion:
		resp.PluginVersion = "9.9.9"
	case modeBadMinor:
		resp.ContractVersions["duohelm.echo.v1"] = "0.9.0" // 清单要求 ^1.0，大版本不符
	case modeMissContract:
		delete(resp.ContractVersions, "duohelm.echo.v1")
	}
	return resp, nil
}

func (f *fakePlugin) Health(context.Context, *pluginv1.HealthRequest) (*pluginv1.HealthResponse, error) {
	switch f.mode {
	case modeFirstNotReady:
		return &pluginv1.HealthResponse{Ready: false, StatusMessage: "故意不就绪"}, nil
	case modeHealthFail:
		if f.hn.Add(1) > 1 {
			return &pluginv1.HealthResponse{Ready: false, StatusMessage: "故意不就绪"}, nil
		}
	}
	return &pluginv1.HealthResponse{Ready: true}, nil
}

func (f *fakePlugin) Shutdown(context.Context, *pluginv1.ShutdownRequest) (*pluginv1.ShutdownResponse, error) {
	if f.mode == modeHangShutdown {
		return &pluginv1.ShutdownResponse{}, nil
	}
	f.once.Do(func() { close(f.stop) })
	return &pluginv1.ShutdownResponse{}, nil
}

func (f *fakePlugin) Echo(_ context.Context, req *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	return &echov1.EchoResponse{Message: req.GetMessage(), Pid: int64(os.Getpid())}, nil
}

func pluginMain(mode, dir string) int {
	writeMarker(dir, "pid", strconv.Itoa(os.Getpid()))
	tok, err := pluginipc.ParseToken(os.Getenv(pluginipc.EnvSessionToken))
	if err != nil {
		fmt.Fprintln(os.Stderr, "无效 Token:", err)
		return 10
	}
	writeMarker(dir, "token", tok.Reveal())
	if mode == modeCrashAtStart {
		fmt.Fprintln(os.Stderr, "boom: 启动即崩溃")
		return 3
	}
	serverTok := tok
	if mode == modeBadToken {
		if serverTok, err = pluginipc.NewToken(); err != nil {
			return 11
		}
	}
	l, err := pluginipc.Listen(pluginipc.Transport(os.Getenv(pluginipc.EnvTransport)), os.Getenv(pluginipc.EnvEndpoint))
	if err != nil {
		fmt.Fprintln(os.Stderr, "监听失败:", err)
		return 12
	}
	srv, err := pluginipc.NewServer(serverTok)
	if err != nil {
		return 13
	}
	fp := &fakePlugin{mode: mode, stop: make(chan struct{}), tok: tok.Reveal()}
	pluginv1.RegisterPluginLifecycleServer(srv, fp)
	echov1.RegisterEchoServiceServer(srv, fp)
	go func() { _ = srv.Serve(l) }()

	if mode != modeNeverReady {
		if err := pluginipc.WriteReadyFile(os.Getenv(pluginipc.EnvReadyFile), l.Addr().String()); err != nil {
			fmt.Fprintln(os.Stderr, "写就绪文件失败:", err)
			return 14
		}
	}
	fmt.Println("plugin ready")

	switch mode {
	case modeCrashWhenLive:
		time.Sleep(300 * time.Millisecond)
		return 4
	case modeChatty:
		chatty(tok.Reveal(), dir)
	case modeGrandchild:
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(), envRole+"=sleeper")
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "派生孙进程失败:", err)
			return 15
		}
	}
	<-fp.stop
	srv.GracefulStop()
	return 0
}

// chatty 先向 stderr 再向 stdout 各写 chattyLines 行：读取方一旦是串行的，管道写满后插件会卡死在 stderr 写上。
func chatty(token, dir string) {
	pad := strings.Repeat("x", 180)
	for _, w := range []*os.File{os.Stderr, os.Stdout} {
		name := "stderr"
		if w == os.Stdout {
			name = "stdout"
		}
		for i := range chattyLines {
			_, _ = fmt.Fprintf(w, "%s line %d %s\n", name, i, pad)
		}
		_, _ = fmt.Fprintf(w, "%s token=%s end\n", name, token)
	}
	writeMarker(dir, "chatty-done", "1")
}

func writeMarker(dir, name, content string) {
	tmp := filepath.Join(dir, name+".tmp")
	if os.WriteFile(tmp, []byte(content), 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, name))
	}
}

// ---------------------------------------------------------------------------
// 测试夹具

// logSink 是并发安全的日志缓冲。
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// fixture 是一个替身插件目录 + 沙箱 + 日志捕获。
type fixture struct {
	t         *testing.T
	sb        *testsandbox.Sandbox
	dir       string // 插件目录（含 duohelm.toml）
	markerDir string // 替身插件的标记文件目录
	runtime   string // 会话私有目录的父目录
	logs      *logSink
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sb := testsandbox.New(t)
	f := &fixture{t: t, sb: sb, dir: filepath.Join(sb.Root, "plugin"), markerDir: filepath.Join(sb.Root, "marks"), runtime: filepath.Join(sb.Root, "run"), logs: &logSink{}}
	for _, d := range []string{f.dir, f.markerDir, f.runtime} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.dir, ManifestFileName), []byte(fakeManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// cfg 返回适合快速测试的 Config：所有时限都压到毫秒级，替身插件按 mode 行为。
func (f *fixture) cfg(mode string) Config {
	return Config{
		PluginDir:  f.dir,
		RuntimeDir: f.runtime,
		Logger:     slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		CommandBuilder: func(LaunchSpec) (*exec.Cmd, error) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
			cmd.Env = append(os.Environ(), envRole+"=plugin", envMode+"="+mode, envDir+"="+f.markerDir)
			return cmd, nil
		},
		HandshakeTimeout:       10 * time.Second, // 宽松：慢 CI 上拉起测试二进制可能要几百毫秒
		HealthInterval:         50 * time.Millisecond,
		HealthTimeout:          2 * time.Second,
		HealthFailureThreshold: 3,
		ShutdownTimeout:        2 * time.Second,
	}
}

func (f *fixture) start(mode string) *Host {
	f.t.Helper()
	h, err := Start(context.Background(), f.cfg(mode))
	if err != nil {
		f.t.Fatalf("Start(%s): %v\n日志：\n%s", mode, err, f.logs.String())
	}
	f.t.Cleanup(func() {
		if err := h.Stop(); err != nil {
			f.t.Errorf("清理时 Stop: %v", err)
		}
	})
	return h
}

// marker 读取替身插件写下的标记文件内容，最多等 d。
func (f *fixture) marker(name string, d time.Duration) string {
	f.t.Helper()
	deadline := time.Now().Add(d)
	for {
		b, err := os.ReadFile(filepath.Join(f.markerDir, name))
		if err == nil {
			return string(b)
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("等待标记 %s 超时（%v）", name, d)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fixture) markerPID(name string) int {
	f.t.Helper()
	n, err := strconv.Atoi(f.marker(name, 15*time.Second))
	if err != nil {
		f.t.Fatalf("标记 %s 不是 pid: %v", name, err)
	}
	return n
}

// echo 经 Conn 调一次 Echo。
func echoOnce(ctx context.Context, conn grpc.ClientConnInterface, msg string) (*echov1.EchoResponse, error) {
	return echov1.NewEchoServiceClient(conn).Echo(ctx, &echov1.EchoRequest{Message: msg})
}

func waitPIDDead(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !pidAlive(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func killPID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// requireDead 断言 pid 在 d 内退出；否则强杀它（避免失败的测试留下进程）并报错。
func requireDead(t *testing.T, what string, pid int, d time.Duration) {
	t.Helper()
	if !waitPIDDead(pid, d) {
		killPID(pid)
		t.Errorf("%s（pid %d）在 %v 后仍然存活", what, pid, d)
	}
}

// requireEmptyDir 断言目录里没有任何条目（会话私有目录都已删除）。
func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Errorf("%s 里残留 %v", dir, names)
	}
}

func parsePID(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		t.Fatalf("%q 不是 pid", s)
	}
	return n
}
