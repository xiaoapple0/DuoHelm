package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 模拟插件（TestHelperProcess 模式）：测试二进制自己按环境变量重入并扮演插件，不依赖 Python、uv 或外部可执行文件。
// 环境变量名不以 DUOHELM_ 开头（沙箱会清除这类前缀）。
const (
	envRole = "SUPTEST_ROLE"   // 非空即以插件身份运行
	envMode = "SUPTEST_MODE"   // 插件行为，见 pluginMain
	envDir  = "SUPTEST_DIR"    // 插件写 pid / token 等标记文件的目录
	envN    = "SUPTEST_LAUNCH" // 这是第几次拉起（标记文件名带上它，区分多次拉起）
)

// 模拟插件的行为模式。
const (
	modeOK            = "ok"              // 握手成功、Health 就绪、收到 Shutdown 后退出 0
	modeCrashAtStart  = "crash-at-start"  // 立刻以 3 退出（就绪之前）
	modeNeverReady    = "never-ready"     // 不写就绪文件（握手超时）
	modeBadID         = "bad-id"          // Handshake 返回错误的 plugin_id
	modeBadVersion    = "bad-version"     // Handshake 返回错误的 plugin_version
	modeBadContract   = "bad-contract"    // Handshake 报告的 echo 契约次版本低于清单要求
	modeMissContract  = "miss-contract"   // Handshake 漏报清单声明的 echo 契约
	modeBadToken      = "bad-token"       // 服务端用另一个 Token，内核的握手被 UNAUTHENTICATED 拒绝
	modeCrashWhenLive = "crash-when-live" // 握手成功、Health 通过 150ms 后以 4 崩溃
	modeHealthFail    = "health-fail"     // 握手成功，Health 恒返回 ready=false
	modeHangShutdown  = "hang-shutdown"   // 握手成功；Shutdown RPC 返回成功但进程不退出，只有强杀才能结束
	modeHangAll       = "hang-all"        // 握手成功；Shutdown RPC 本身永远阻塞
	modeChatty        = "chatty"          // 握手成功；并发向 stdout / stderr 各写大量输出，含 Token
	modeHealthHang    = "health-hang"     // 握手成功；Health 永远阻塞（只能靠内核的 RPC 时限）
	modeHealthFlap    = "health-flap"     // 握手成功；Health 第 1、2、4、5 次失败，其余成功（失败不连续）
	modeLeakHealth    = "leak-health"     // 握手成功；Health 的状态消息与 gRPC 错误、Shutdown 错误都回显会话 Token
	modeLeakHandshake = "leak-handshake"  // Handshake 把会话 Token 当作 plugin_id 回显
)

const (
	testPluginID      = "cn.duohelm.sim.echo"
	testPluginVersion = "0.1.0"
	chattyLines       = 4000 // 每个流的行数；每行约 200 字节，远大于任意管道缓冲
	chattyDone        = "CHATTY-DONE"
)

// TestHelperProcess 不是真正的测试：以插件身份运行时由 builderFor 重入；环境变量里没有角色时立即返回。
func TestHelperProcess(t *testing.T) {
	if os.Getenv(envRole) == "" {
		return
	}
	os.Exit(pluginMain(os.Getenv(envMode), os.Getenv(envDir)))
}

// fakePlugin 是模拟插件的 PluginLifecycle 服务端。
type fakePlugin struct {
	pluginv1.UnimplementedPluginLifecycleServer
	mode string
	dir  string
	n    string
	stop chan struct{}
	once sync.Once
	tok  string // 本次会话 Token 明文：泄漏类模式用它构造回显文本
	hn   atomic.Int32
}

func (f *fakePlugin) Handshake(_ context.Context, _ *pluginv1.HandshakeRequest) (*pluginv1.HandshakeResponse, error) {
	resp := &pluginv1.HandshakeResponse{
		PluginId:        testPluginID,
		PluginVersion:   testPluginVersion,
		ContractVersion: "duohelm.plugin.v1",
		ContractVersions: map[string]string{
			"duohelm.plugin.v1": "1.0.0",
			"duohelm.echo.v1":   "1.0.0",
		},
	}
	switch f.mode {
	case modeLeakHandshake:
		resp.PluginId = f.tok
	case modeBadID:
		resp.PluginId = "cn.evil.other"
	case modeBadVersion:
		resp.PluginVersion = "9.9.9"
	case modeBadContract:
		resp.ContractVersions["duohelm.echo.v1"] = "1.0.0"
		resp.ContractVersions["duohelm.plugin.v1"] = "0.9.0" // 清单要求 ^1.0，大版本不符
	case modeMissContract:
		delete(resp.ContractVersions, "duohelm.echo.v1")
	}
	return resp, nil
}

func (f *fakePlugin) Health(ctx context.Context, _ *pluginv1.HealthRequest) (*pluginv1.HealthResponse, error) {
	i := f.hn.Add(1) // 第几次探活
	switch f.mode {
	case modeHealthFail:
		return &pluginv1.HealthResponse{Ready: false, StatusMessage: "故意不就绪"}, nil
	case modeHealthHang:
		<-ctx.Done()
		return nil, ctx.Err()
	case modeHealthFlap:
		writeMarker(f.dir, "health-"+f.n+"-"+strconv.Itoa(int(i)), "1")
		if i == 1 || i == 2 || i == 4 || i == 5 {
			return &pluginv1.HealthResponse{Ready: false, StatusMessage: "抖动"}, nil
		}
	case modeLeakHealth:
		if i%2 == 1 {
			return &pluginv1.HealthResponse{Ready: false, StatusMessage: "token=" + f.tok}, nil
		}
		return nil, status.Error(codes.Internal, "token="+f.tok)
	}
	return &pluginv1.HealthResponse{Ready: true}, nil
}

func (f *fakePlugin) Shutdown(ctx context.Context, _ *pluginv1.ShutdownRequest) (*pluginv1.ShutdownResponse, error) {
	writeMarker(f.dir, "shutdown-rpc-"+f.n, "1")
	switch f.mode {
	case modeHangAll:
		<-ctx.Done()
		return nil, ctx.Err()
	case modeHangShutdown:
		return &pluginv1.ShutdownResponse{}, nil // 假装接受，但不退出
	case modeLeakHealth:
		return nil, status.Error(codes.Internal, "token="+f.tok)
	}
	f.once.Do(func() { close(f.stop) })
	return &pluginv1.ShutdownResponse{}, nil
}

// fakeEcho 是模拟插件的业务服务（duohelm.echo.v1）。请求里的 message 兼作指令：
// "crash" 让进程立刻退出；"leak" 返回在文本与 details 里回显会话 Token 的错误；"count" 返回已收到的业务调用数；
// "health-count" 返回已收到的探活数；流里的 "push" 让服务端持续推送直到流结束。其余原样回显。
type fakeEcho struct {
	echov1.UnimplementedEchoServiceServer
	f     *fakePlugin
	calls atomic.Int32 // 收到的业务调用（一元请求与建立的流）
}

func (e *fakeEcho) leakError() error {
	st, err := status.New(codes.FailedPrecondition, "token="+e.f.tok).WithDetails(&echov1.EchoRequest{Message: e.f.tok})
	if err != nil {
		return status.Error(codes.Internal, "构造 details 失败")
	}
	return st.Err()
}

func (e *fakeEcho) Echo(ctx context.Context, req *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	n := e.calls.Add(1)
	reply := req.GetMessage()
	switch reply {
	case "crash":
		os.Exit(7)
	case "leak":
		return nil, e.leakError()
	case "count":
		reply = strconv.Itoa(int(n))
	case "health-count":
		reply = strconv.Itoa(int(e.f.hn.Load()))
	}
	_ = grpc.SetHeader(ctx, metadata.Pairs("x-echo-header", "h"))
	_ = grpc.SetTrailer(ctx, metadata.Pairs("x-echo-trailer", "t"))
	if d := req.GetDelayMs(); d > 0 {
		select {
		case <-time.After(time.Duration(d) * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &echov1.EchoResponse{Message: reply, Pid: int64(os.Getpid())}, nil
}

func (e *fakeEcho) EchoStream(stream grpc.BidiStreamingServer[echov1.EchoStreamRequest, echov1.EchoStreamResponse]) error {
	e.calls.Add(1)
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		resp := &echov1.EchoStreamResponse{Message: req.GetMessage(), Pid: int64(os.Getpid())}
		switch req.GetMessage() {
		case "leak":
			return e.leakError()
		case "push":
			for {
				if err := stream.Send(resp); err != nil {
					return err
				}
				select {
				case <-time.After(10 * time.Millisecond):
				case <-stream.Context().Done():
					return stream.Context().Err()
				}
			}
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}

func pluginMain(mode, dir string) int {
	n := os.Getenv(envN)
	writeMarker(dir, "pid-"+n, strconv.Itoa(os.Getpid()))
	tok, err := pluginipc.ParseToken(os.Getenv(pluginipc.EnvSessionToken))
	if err != nil {
		fmt.Fprintln(os.Stderr, "无效 Token:", err)
		return 10
	}
	writeMarker(dir, "token-"+n, tok.Reveal())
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
	fp := &fakePlugin{mode: mode, dir: dir, n: n, stop: make(chan struct{}), tok: tok.Reveal()}
	pluginv1.RegisterPluginLifecycleServer(srv, fp)
	echov1.RegisterEchoServiceServer(srv, &fakeEcho{f: fp})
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
		time.Sleep(150 * time.Millisecond)
		return 4
	case modeChatty:
		chatty(tok.Reveal(), dir, n)
	}
	<-fp.stop
	srv.GracefulStop()
	return 0
}

// chatty 先向 stderr 再向 stdout 各写 chattyLines 行：只要读取方是串行的（先读完 stdout 再读 stderr），
// 管道缓冲写满后插件就会卡死在 stderr 写上，读取方卡死在 stdout 读上，形成死锁。
func chatty(token, dir, n string) {
	pad := strings.Repeat("x", 180)
	for _, w := range []*os.File{os.Stderr, os.Stdout} {
		name := "stderr"
		if w == os.Stdout {
			name = "stdout"
		}
		for i := 0; i < chattyLines; i++ {
			_, _ = fmt.Fprintf(w, "%s line %d %s\n", name, i, pad)
		}
		_, _ = fmt.Fprintf(w, "%s token=%s end\n", name, token) // Token 整串出现在输出里
		_, _ = fmt.Fprintf(w, "%s %s\n", name, chattyDone)
	}
	writeMarker(dir, "chatty-done-"+n, "1")
}

func writeMarker(dir, name, content string) {
	tmp := filepath.Join(dir, name+".tmp")
	if os.WriteFile(tmp, []byte(content), 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, name))
	}
}

// ---------------------------------------------------------------------------
// 测试夹具

// fixture 是一个插件目录 + 沙箱 + 日志捕获 + 可按次数切换模式的 CommandBuilder。
type fixture struct {
	t         *testing.T
	sb        *testsandbox.Sandbox
	dir       string // 插件目录（含 duohelm.toml）
	markerDir string // 模拟插件的标记文件目录
	logs      *logSink
}

const fixtureManifest = `
[plugin]
id = "cn.duohelm.sim.echo"
name = "模拟回声插件"
version = "0.1.0"
kind = "infrastructure"
tier = 2
contracts = [
  "duohelm.plugin.v1 ^1.0",
  "duohelm.echo.v1 ^1.0",
]
runtime = "python"
entrypoint = "duohelm_sim_echo"
requires-python = ">=3.11"

[platform]
native = ["windows", "macos", "linux"]
gateway = false

[permissions]
network = []
secrets = []
config = []
`

// sub 返回共享沙箱与日志、但插件目录与标记目录独立的另一个插件夹具（多插件测试用）。
func (f *fixture) sub(name string) *fixture {
	f.t.Helper()
	g := &fixture{t: f.t, sb: f.sb, dir: filepath.Join(f.sb.Root, name, "plugin"), markerDir: filepath.Join(f.sb.Root, name, "marks"), logs: f.logs}
	for _, d := range []string{g.dir, g.markerDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			f.t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(f.dir, "duohelm.toml"))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.dir, "duohelm.toml"), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
	return g
}

func newFixture(t *testing.T, manifestTOML string) *fixture {
	t.Helper()
	sb := testsandbox.New(t)
	f := &fixture{t: t, sb: sb, dir: filepath.Join(sb.Root, "plugin"), markerDir: filepath.Join(sb.Root, "marks"), logs: &logSink{}}
	for _, d := range []string{f.dir, f.markerDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if manifestTOML == "" {
		manifestTOML = fixtureManifest
	}
	if err := os.WriteFile(filepath.Join(f.dir, "duohelm.toml"), []byte(manifestTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// builderFor 返回按拉起次数选择模式的 CommandBuilder：第 n 次拉起用 modes[n-1]，超出后沿用最后一个。
func (f *fixture) builderFor(modes ...string) CommandBuilder {
	return func(spec LaunchSpec) (*exec.Cmd, error) {
		mode := modes[min(spec.Launch, len(modes))-1]
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(), envRole+"=plugin", envMode+"="+mode, envDir+"="+f.markerDir, envN+"="+strconv.Itoa(spec.Launch))
		return cmd, nil
	}
}

// opts 返回适合快速测试的 Options：所有时限都压到毫秒级，日志写入 f.logs。
func (f *fixture) opts(modes ...string) Options {
	return Options{
		PluginDir:              f.dir,
		RuntimeDir:             f.sb.Tmp,
		CommandBuilder:         f.builderFor(modes...),
		Logger:                 slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		HandshakeTimeout:       10 * time.Second, // 宽松：慢 CI 上拉起测试二进制可能要几百毫秒
		HealthInterval:         50 * time.Millisecond,
		HealthTimeout:          2 * time.Second,
		ShutdownTimeout:        2 * time.Second,
		HealthFailureThreshold: 3,
		BackoffInitial:         10 * time.Millisecond,
		BackoffMax:             80 * time.Millisecond,
		StableWindow:           time.Minute,
		MaxConsecutiveFailures: 5,
	}
}

func (f *fixture) newSupervisor(o Options) *Supervisor {
	f.t.Helper()
	s, err := New(o)
	if err != nil {
		f.t.Fatalf("New: %v", err)
	}
	f.t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			f.t.Errorf("清理时 Stop: %v", err)
		}
	})
	return s
}

// waitWithin 在 d 内等待 pred 成立，失败时带上最后一次快照与日志。
func (f *fixture) waitWithin(s *Supervisor, d time.Duration, desc string, pred func(Status) bool) Status {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	st, err := s.WaitFor(ctx, pred)
	if err != nil {
		f.t.Fatalf("等待 %s 超时（%v）：最后状态 %+v\n日志：\n%s", desc, d, st, f.logs.String())
	}
	return st
}

func (f *fixture) waitState(s *Supervisor, want State) Status {
	f.t.Helper()
	return f.waitWithin(s, 30*time.Second, string(want), func(st Status) bool { return st.State == want })
}

func (f *fixture) readMarker(name string) string {
	b, err := os.ReadFile(filepath.Join(f.markerDir, name))
	if err != nil {
		return ""
	}
	return string(b)
}

// waitMarker 等待标记文件出现并返回内容。
func (f *fixture) waitMarker(name string) string {
	f.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if s := f.readMarker(name); s != "" {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatalf("标记文件 %s 没有出现", name)
	return ""
}

// pluginPID 读取第 launch 次拉起的模拟插件（本测试二进制）自己的 pid。它与 Status.LauncherPID 不要求相等：
// 真实 Windows venv 里两者通常不同，测试只用它判断“插件进程是否还活着”。
func (f *fixture) pluginPID(launch int) int {
	f.t.Helper()
	n, err := strconv.Atoi(f.waitMarker("pid-" + strconv.Itoa(launch)))
	if err != nil {
		f.t.Fatalf("pid 标记不是数字：%v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// 日志捕获

// logSink 是线程安全的 io.Writer，slog JSON 处理器把每条记录写成一行。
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

type logRecord struct {
	Msg       string `json:"msg"`
	PluginID  string `json:"plugin_id"`
	Stream    string `json:"stream"`
	Line      string `json:"line"`
	Truncated bool   `json:"truncated"`
	To        string `json:"to"`
	Reason    string `json:"reason"`
	// Consecutive 是 Health 探活失败日志里的连续失败计数。
	Consecutive int `json:"consecutive"`
}

func (l *logSink) records() []logRecord {
	var out []logRecord
	for _, ln := range strings.Split(l.String(), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var r logRecord
		if err := json.Unmarshal([]byte(ln), &r); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// pluginLines 返回转发的插件输出行（按流）。
func (l *logSink) pluginLines(stream string) []logRecord {
	var out []logRecord
	for _, r := range l.records() {
		if r.Msg == "插件输出" && r.Stream == stream {
			out = append(out, r)
		}
	}
	return out
}

func ctxTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func mustSup(m *Manager, id string) *Supervisor {
	s, ok := m.Get(id)
	if !ok {
		panic("未登记的插件 " + id)
	}
	return s
}
