package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/internal/testproc"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// 这组测试把真实的 Python 模拟回声插件（plugins/sim-echo，经 SDK 实现 PluginLifecycle 与 EchoService）
// 放进真实的 Supervisor：握手、Health、鉴权、业务 RPC、超时中断、崩溃重启（新 Token）、孙进程回收与异步 Shutdown。
//
// 离线：直接启动 plugins/sim-echo/.venv 里的解释器，不联网下载任何东西。环境必须事先准备好（CI 与本地都先执行）：
//
//	uv sync --frozen --directory plugins/sim-echo
//
// .venv 不存在时测试直接失败并给出这条命令，而不是静默跳过——跳过会让整组端到端检查在漏掉准备步骤时悄悄变成“绿”。
// 插件的特殊测试模式（崩溃、孙进程）由环境变量 SIM_ECHO_TEST_MODES=1 打开；它刻意不带 DUOHELM_ 前缀，
// 因为 testsandbox 会清除这类前缀的变量。

const (
	simEchoRelDir   = "../../../plugins/sim-echo"
	envSimEchoModes = "SIM_ECHO_TEST_MODES"
	simEchoID       = "cn.duohelm.sim.echo"
)

// simActive 是一次拉起握手成功时 Supervisor 交出的连接与会话信息。
type simActive struct {
	conn     *grpc.ClientConn // 已附带本次会话 Token
	endpoint string           // 就绪文件里的 127.0.0.1:<端口>
	tokenFP  string           // 本次会话 Token 的指纹（SHA-256 前 8 字节）；测试里从不保存或打印 Token 明文
}

func tokenFingerprint(tok pluginipc.Token) string {
	sum := sha256.Sum256([]byte(tok.Reveal()))
	return hex.EncodeToString(sum[:8])
}

type simEcho struct {
	t      *testing.T
	sb     *testsandbox.Sandbox
	logs   *logSink
	s      *Supervisor
	active chan simActive

	mu     sync.Mutex
	refs   []*testproc.Ref // 测试里观察到的全部插件 / 孙进程，结束时断言都已退出
	exited map[int]bool    // 登记时就已经退出的 pid
}

func simEchoDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(simEchoRelDir)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// newSimEcho 创建指向真实 sim-echo 插件的 Supervisor（尚未 Start）。
func newSimEcho(t *testing.T) *simEcho {
	t.Helper()
	dir := simEchoDir(t)
	py := venvPython(dir, runtime.GOOS)
	if _, err := os.Stat(py); err != nil {
		t.Fatalf("sim-echo 的 .venv 解释器不可用（%v）：请先执行 uv sync --frozen --directory plugins/sim-echo", err)
	}

	sb := testsandbox.New(t)
	t.Setenv(envSimEchoModes, "1") // 沙箱已清掉 DUOHELM_*；这个变量不在清除范围内，经内核环境继承给插件
	e := &simEcho{t: t, sb: sb, logs: &logSink{}, active: make(chan simActive, 32), exited: map[int]bool{}}

	// 先登记的清理后执行：下面 newSupervisor 的 Stop 先跑，这里再确认没有任何残留进程。
	t.Cleanup(e.assertNoResidue)

	opts := Options{
		PluginDir:  dir,
		RuntimeDir: sb.Tmp,
		CommandBuilder: func(spec LaunchSpec) (*exec.Cmd, error) {
			cmd, err := DefaultCommandBuilder(spec)
			if err != nil {
				return nil, err
			}
			// 不往仓库工作区里写 __pycache__（editable 安装让包目录就在仓库里）。
			cmd.Env = append(cmd.Env, "PYTHONDONTWRITEBYTECODE=1")
			return cmd, nil
		},
		Logger:                 slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		HandshakeTimeout:       30 * time.Second, // 慢 CI 上冷启动解释器并导入 grpc 可能要数秒；30s 是清单允许的握手时限上限，再大会被截断
		HealthInterval:         200 * time.Millisecond,
		HealthTimeout:          10 * time.Second,
		ShutdownTimeout:        10 * time.Second,
		HealthFailureThreshold: 3,
		BackoffInitial:         50 * time.Millisecond,
		BackoffMax:             200 * time.Millisecond,
		StableWindow:           time.Minute,
		MaxConsecutiveFailures: 5,
		onActive: func(sess *pluginipc.Session, conn *grpc.ClientConn) {
			ep, err := os.ReadFile(sess.Dir().ReadyFilePath())
			if err != nil {
				ep = nil
			}
			select {
			case e.active <- simActive{conn: conn, endpoint: string(ep), tokenFP: tokenFingerprint(sess.Token())}:
			default: // 回调不得阻塞运行协程；缓冲写满说明测试没在取，丢弃即可
			}
		},
	}
	s, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e.s = s
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Errorf("清理时 Stop: %v", err)
		}
	})
	return e
}

func (e *simEcho) logsText() string { return e.logs.String() }

// waitWithin 在 d 内等待 pred 成立，失败时带上最后一次快照与日志。
func (e *simEcho) waitWithin(d time.Duration, desc string, pred func(Status) bool) Status {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	st, err := e.s.WaitFor(ctx, pred)
	if err != nil {
		e.t.Fatalf("等待 %s 超时（%v）：最后状态 %+v\n日志：\n%s", desc, d, st, e.logsText())
	}
	return st
}

// start 启用插件并等到第 launch 次拉起 active，返回那次握手交出的连接。
func (e *simEcho) start(launch int) simActive {
	e.t.Helper()
	if launch == 1 {
		if err := e.s.Start(); err != nil {
			e.t.Fatalf("Start: %v", err)
		}
	}
	return e.waitActive(launch)
}

func (e *simEcho) waitActive(launch int) simActive {
	e.t.Helper()
	e.waitWithin(90*time.Second, "第 "+strconv.Itoa(launch)+" 次拉起 active", func(st Status) bool {
		return st.State == StateActive && st.Launches == launch
	})
	select {
	case a := <-e.active:
		return a
	case <-time.After(10 * time.Second):
		e.t.Fatalf("第 %d 次拉起 active，但没有收到 onActive 回调", launch)
		return simActive{}
	}
}

// track 登记一个进程，之后只经引用判断它的存活；登记时已经退出的记入 exited。
func (e *simEcho) track(pid int) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.refs {
		if r.Info().PID == pid && r.Alive() {
			return
		}
	}
	ref, err := testproc.Open(pid)
	switch {
	case errors.Is(err, testproc.ErrGone):
		e.exited[pid] = true
	case err != nil:
		e.t.Fatalf("登记进程 %d: %v", pid, err)
	default:
		e.refs = append(e.refs, ref)
	}
}

// refsFor 返回以 pid 登记过的引用。
func (e *simEcho) refsFor(pid int) []*testproc.Ref {
	e.mu.Lock()
	defer e.mu.Unlock()
	var refs []*testproc.Ref
	for _, r := range e.refs {
		if r.Info().PID == pid {
			refs = append(refs, r)
		}
	}
	return refs
}

// mustTrack 登记一个此刻必须还在运行的进程。
func (e *simEcho) mustTrack(pid int) {
	e.t.Helper()
	e.track(pid)
	for _, r := range e.refsFor(pid) {
		if r.Alive() {
			return
		}
	}
	e.t.Fatalf("进程 %d 应在运行，却登记不到", pid)
}

// waitGone 等待登记过的进程退出，返回到期后仍在运行的引用。从未登记过的 pid 让测试失败，不能当作已退出。
func (e *simEcho) waitGone(pid int, d time.Duration) []*testproc.Ref {
	e.t.Helper()
	refs := e.refsFor(pid)
	e.mu.Lock()
	exited := e.exited[pid]
	e.mu.Unlock()
	if len(refs) == 0 && !exited {
		e.t.Fatalf("进程 %d 从未登记，无法判断是否已退出", pid)
	}
	return testproc.WaitGone(refs, d)
}

// assertNoResidue 是“子进程都退出了”检查：测试中观察过的每个进程（插件与孙进程）在测试结束时都必须已不存在。
// 失败时先报告残留信息，再经引用终止，避免一个失败的测试把长期阻塞的孙进程留在宿主机上。
func (e *simEcho) assertNoResidue() {
	e.mu.Lock()
	refs := append([]*testproc.Ref(nil), e.refs...)
	e.mu.Unlock()
	testproc.RequireGone(e.t, refs, 10*time.Second, e.logsText)
	for _, r := range refs {
		r.Kill()
		r.Close()
	}
}

// echo 经已鉴权的连接调一次 Echo，并登记应答里的插件 pid。
func (e *simEcho) echo(ctx context.Context, conn grpc.ClientConnInterface, msg string, delayMS int64) (*echov1.EchoResponse, error) {
	e.t.Helper()
	resp, err := echov1.NewEchoServiceClient(conn).Echo(ctx, &echov1.EchoRequest{Message: msg, DelayMs: delayMS})
	if err == nil {
		e.track(int(resp.GetPid()))
	}
	return resp, err
}

func rpcCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	return ctxTimeout(t, d)
}

func codeOf(err error) codes.Code { return status.Code(err) }

// ---------------------------------------------------------------------------

// 清单是内核判定插件身份与契约的依据：真实的 plugins/sim-echo/duohelm.toml 必须通过加载、平台与契约兼容判定。
// 这一项不需要 .venv，所以即使环境没准备好也能先暴露清单问题。
func TestSimEchoManifestIsValidAndCompatible(t *testing.T) {
	m, err := manifest.Load(simEchoDir(t))
	if err != nil {
		t.Fatalf("manifest.Load: %v", err)
	}
	if m.Plugin.ID != simEchoID || m.Plugin.Entrypoint != "duohelm_sim_echo" || m.Plugin.Runtime != manifest.RuntimePython {
		t.Errorf("清单身份不对：%+v", m.Plugin)
	}
	for _, goos := range []string{"windows", "darwin", "linux"} { // SupportsPlatform 接收的是 GOOS 名称
		if !manifest.SupportsPlatform(m, goos) {
			t.Errorf("清单应声明支持 %s", goos)
		}
	}
	if err := manifest.CheckCompatibility(m, manifest.KernelContracts()); err != nil {
		t.Errorf("清单与内核契约不兼容：%v", err)
	}
}

// 握手、Health、业务 RPC 与鉴权：真实 SDK 与真实 Supervisor 之间的整条链路。
func TestSimEchoHandshakeHealthEchoAndAuth(t *testing.T) {
	e := newSimEcho(t)
	a := e.start(1)

	st := e.s.Status()
	if st.PluginID != simEchoID || st.Launches != 1 || st.ConsecutiveFailures != 0 {
		t.Fatalf("active 快照不对：%+v", st)
	}
	if !strings.HasPrefix(a.endpoint, "127.0.0.1:") {
		t.Fatalf("就绪端点 %q 必须是回环 127.0.0.1:<端口>", a.endpoint)
	}

	// Health：真实 SDK 报告就绪。
	h, err := pluginv1.NewPluginLifecycleClient(a.conn).Health(rpcCtx(t, 10*time.Second), &pluginv1.HealthRequest{})
	if err != nil || !h.GetReady() {
		t.Fatalf("Health = %v, %v，期望 ready", h, err)
	}

	// Echo：原样回显，pid 是活着的插件进程。
	resp, err := e.echo(rpcCtx(t, 10*time.Second), a.conn, "你好，DuoHelm", 0)
	if err != nil {
		t.Fatalf("Echo: %v", err)
	}
	if resp.GetMessage() != "你好，DuoHelm" || resp.GetPid() <= 0 || !pidAlive(int(resp.GetPid())) {
		t.Fatalf("Echo 应答不对：%v（pid 存活=%v）", resp, pidAlive(int(resp.GetPid())))
	}
	pluginPID := resp.GetPid()

	// EchoStream：多帧双向流，逐帧应答且顺序一致。
	stream, err := echov1.NewEchoServiceClient(a.conn).EchoStream(rpcCtx(t, 20*time.Second))
	if err != nil {
		t.Fatalf("EchoStream: %v", err)
	}
	frames := []string{"第一帧", "second", "第三帧 ✓", "4", "5"}
	for i, msg := range frames {
		if err := stream.Send(&echov1.EchoStreamRequest{Message: msg}); err != nil {
			t.Fatalf("Send #%d: %v", i, err)
		}
		got, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv #%d: %v", i, err)
		}
		if got.GetMessage() != msg || got.GetPid() != pluginPID {
			t.Fatalf("第 %d 帧应答 = %v，期望 message=%q pid=%d", i, got, msg, pluginPID)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("关闭发送端后流应正常结束（io.EOF），实际 %v", err)
	}

	// 鉴权：没有 Token、错 Token 的客户端，一元与流式（含生命周期服务）都被 UNAUTHENTICATED 拒绝。
	wrongTok, err := pluginipc.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := pluginipc.Dial(pluginipc.DialConfig{Transport: pluginipc.TransportTCP, Endpoint: a.endpoint, Token: wrongTok})
	if err != nil {
		t.Fatalf("拨号（错误 Token）: %v", err)
	}
	t.Cleanup(func() { _ = wrong.Close() })
	none, err := grpc.NewClient("passthrough:///"+a.endpoint,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(netguard.GRPCDialer("tcp")),
		grpc.WithNoProxy())
	if err != nil {
		t.Fatalf("拨号（无 Token）: %v", err)
	}
	t.Cleanup(func() { _ = none.Close() })

	for name, conn := range map[string]*grpc.ClientConn{"错误 Token": wrong, "没有 Token": none} {
		if _, err := echov1.NewEchoServiceClient(conn).Echo(rpcCtx(t, 10*time.Second), &echov1.EchoRequest{Message: "x"}); codeOf(err) != codes.Unauthenticated {
			t.Errorf("%s 调 Echo：code = %v（%v），期望 Unauthenticated", name, codeOf(err), err)
		}
		if _, err := pluginv1.NewPluginLifecycleClient(conn).Health(rpcCtx(t, 10*time.Second), &pluginv1.HealthRequest{}); codeOf(err) != codes.Unauthenticated {
			t.Errorf("%s 调 Health：code = %v（%v），期望 Unauthenticated", name, codeOf(err), err)
		}
		bad, err := echov1.NewEchoServiceClient(conn).EchoStream(rpcCtx(t, 10*time.Second))
		if err == nil {
			_ = bad.Send(&echov1.EchoStreamRequest{Message: "x"})
			_, err = bad.Recv()
		}
		if codeOf(err) != codes.Unauthenticated {
			t.Errorf("%s 调 EchoStream：code = %v（%v），期望 Unauthenticated", name, codeOf(err), err)
		}
	}
	// 被拒绝不影响正常会话。
	if _, err := e.echo(rpcCtx(t, 10*time.Second), a.conn, "still ok", 0); err != nil {
		t.Errorf("鉴权被拒之后，持有正确 Token 的连接应不受影响：%v", err)
	}
	if got := e.s.Status(); got.State != StateActive || got.Launches != 1 {
		t.Errorf("鉴权探测后状态变了：%+v", got)
	}
}

// delay_ms 模拟慢响应：客户端时限到期时 RPC 被中断，插件的工作线程随之释放，后续调用不被拖住。
func TestSimEchoDelayedResponseIsInterruptedByTheDeadline(t *testing.T) {
	e := newSimEcho(t)
	a := e.start(1)

	// 在时限内的延迟正常返回。
	began := time.Now()
	if _, err := e.echo(rpcCtx(t, 10*time.Second), a.conn, "slow", 300); err != nil {
		t.Fatalf("300ms 延迟的 Echo: %v", err)
	}
	if took := time.Since(began); took < 250*time.Millisecond {
		t.Errorf("delay_ms=300 的应答只用了 %v，延迟没有生效", took)
	}

	// 超出时限：被中断，并且很快返回（远小于 60s 的延迟）。
	began = time.Now()
	_, err := e.echo(rpcCtx(t, 600*time.Millisecond), a.conn, "never", 60_000)
	if codeOf(err) != codes.DeadlineExceeded {
		t.Fatalf("超时调用的 code = %v（%v），期望 DeadlineExceeded", codeOf(err), err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("时限 600ms 的调用 %v 才返回", took)
	}

	// 超时只中断这一次调用：同一会话上紧接着的调用立刻得到应答。
	// “被取消的调用会释放插件工作线程”这一点由 plugins/sim-echo 自己的 pytest 在小线程池下断言，这里不重复。
	began = time.Now()
	if _, err := e.echo(rpcCtx(t, 10*time.Second), a.conn, "after", 0); err != nil {
		t.Fatalf("超时之后的 Echo: %v", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("超时之后的 Echo 用了 %v，应立刻返回", took)
	}
	if got := e.s.Status(); got.State != StateActive || got.Launches != 1 || got.ConsecutiveFailures != 0 {
		t.Errorf("超时中断不应让插件重启：%+v", got)
	}
}

// 插件主动崩溃：Supervisor 按退避重启，新的会话换了新 Token，新实例可正常服务，旧进程已经不存在。
func TestSimEchoCrashRestartsWithBackoffAndANewToken(t *testing.T) {
	e := newSimEcho(t)
	first := e.start(1)

	pidResp, err := e.echo(rpcCtx(t, 10*time.Second), first.conn, "@sim:pids", 0)
	if err != nil || !strings.HasPrefix(pidResp.GetMessage(), "pids:") {
		t.Fatalf("@sim:pids = %v, %v", pidResp, err)
	}
	firstPID := int(pidResp.GetPid())

	// 崩溃命令让插件 os._exit(7)：调用拿不到应答，连接断开。
	if _, err := e.echo(rpcCtx(t, 15*time.Second), first.conn, "@sim:crash", 0); err == nil {
		t.Fatal("@sim:crash 应让插件崩溃、RPC 失败，实际成功了")
	}

	// 退避后重启：第 2 次拉起 active。
	second := e.waitActive(2)
	if second.tokenFP == first.tokenFP {
		t.Error("重启后的会话 Token 必须轮换，但与上一次相同")
	}
	st := e.s.Status()
	if st.ConsecutiveFailures != 1 {
		t.Errorf("崩溃应计 1 次连续失败，实际 %+v", st)
	}
	// 崩溃有两条检测路径：直接子进程退出（“运行期间插件进程退出”），或 Health 连续失败。POSIX 上 proctree 在
	// 报告进程退出之前要先等 watchdog 解除武装（-race 下最长 2 秒），Health 可能先走到阈值；两条路径都走同一个
	// 退避重启，这里不把“哪条先到”当作被测行为，只要求记录了第 1 次失败及其原因。
	if logs := e.logsText(); !strings.Contains(logs, "第 1 次失败") ||
		(!strings.Contains(logs, "运行期间插件进程退出") && !strings.Contains(logs, "Health 连续 3 次失败")) {
		t.Errorf("日志里应有“第 1 次失败…后重试”及其原因（进程退出或 Health 连续失败）：\n%s", logs)
	}

	// 旧进程已不存在；新实例正常服务（用新 Token 的连接）。
	if left := e.waitGone(firstPID, 10*time.Second); len(left) != 0 {
		t.Errorf("崩溃的旧插件进程仍存活：%v", left)
	}
	resp, err := e.echo(rpcCtx(t, 10*time.Second), second.conn, "恢复了", 0)
	if err != nil || resp.GetMessage() != "恢复了" {
		t.Fatalf("重启后的 Echo = %v, %v", resp, err)
	}
	if int(resp.GetPid()) == firstPID {
		t.Errorf("重启后应是新进程，pid 仍是 %d", firstPID)
	}
	// 旧连接（旧 Token、旧进程）不再可用。
	if _, err := e.echo(rpcCtx(t, 5*time.Second), first.conn, "stale", 0); err == nil {
		t.Error("旧会话的连接在重启后不应还能调用成功")
	}
}

// 孙进程：插件拉起一个长期阻塞的孙进程后，Stop 必须回收整棵进程树（无残留），且先走优雅的 Shutdown。
func TestSimEchoStopReclaimsTheWholeProcessTree(t *testing.T) {
	e := newSimEcho(t)
	a := e.start(1)

	pidResp, err := e.echo(rpcCtx(t, 10*time.Second), a.conn, "@sim:pids", 0)
	if err != nil {
		t.Fatalf("@sim:pids: %v", err)
	}
	pluginPID := int(pidResp.GetPid())

	gcResp, err := e.echo(rpcCtx(t, 20*time.Second), a.conn, "@sim:grandchild", 0)
	if err != nil || !strings.HasPrefix(gcResp.GetMessage(), "grandchild:") {
		t.Fatalf("@sim:grandchild = %v, %v", gcResp, err)
	}
	grandchild, err := strconv.Atoi(strings.TrimPrefix(gcResp.GetMessage(), "grandchild:"))
	if err != nil || grandchild <= 0 {
		t.Fatalf("孙进程 pid 不合法：%q", gcResp.GetMessage())
	}
	e.mustTrack(grandchild)
	launcher := e.s.Status().LauncherPID // Windows venv 里它是 python.exe 转发器，与 pluginPID 可能不同
	e.mustTrack(launcher)
	if !pidAlive(pluginPID) || !pidAlive(grandchild) {
		t.Fatalf("Stop 之前插件 %d 与孙进程 %d 都应存活", pluginPID, grandchild)
	}

	if err := e.s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st := e.s.Status(); st.State != StateOff || st.LauncherPID != 0 {
		t.Errorf("Stop 之后状态 = %+v，期望 off 且无进程", st)
	}
	for name, pid := range map[string]int{"插件": pluginPID, "启动器": launcher, "孙进程": grandchild} {
		if left := e.waitGone(pid, 10*time.Second); len(left) != 0 {
			t.Errorf("Stop 返回后%s仍存活：进程树没有被回收干净：%v", name, left)
		}
	}
	if ents, err := os.ReadDir(e.sb.Tmp); err != nil || len(ents) != 0 {
		t.Errorf("运行时目录 %s 下遗留了会话目录：%v（%v）", e.sb.Tmp, ents, err)
	}
	if strings.Contains(e.logsText(), "Shutdown RPC 失败") || strings.Contains(e.logsText(), "未在 Shutdown 时限内退出") {
		t.Errorf("Stop 应走通优雅的 Shutdown，而不是靠强杀兜底：\n%s", e.logsText())
	}
}

// 异步 Shutdown：插件先把 ShutdownResponse 送回内核，再自行停止并以退出码 0 退出——响应不能被截断成 CANCELLED / UNAVAILABLE。
func TestSimEchoShutdownResponseIsDeliveredBeforeTheProcessExits(t *testing.T) {
	e := newSimEcho(t)
	a := e.start(1)

	pidResp, err := e.echo(rpcCtx(t, 10*time.Second), a.conn, "@sim:pids", 0)
	if err != nil {
		t.Fatalf("@sim:pids: %v", err)
	}
	pluginPID := int(pidResp.GetPid())

	if _, err := pluginv1.NewPluginLifecycleClient(a.conn).Shutdown(rpcCtx(t, 15*time.Second), &pluginv1.ShutdownRequest{GracePeriodMs: 5000}); err != nil {
		t.Fatalf("Shutdown 必须收到完整响应，实际 %v（code=%v）：响应被截断了", err, codeOf(err))
	}
	if left := e.waitGone(pluginPID, 15*time.Second); len(left) != 0 {
		t.Fatalf("收到 Shutdown 响应后插件进程应自行退出：%v", left)
	}
	// 进程是自己退出的，不是被内核强杀：等 Supervisor 重新拉起（说明它已处理完这次退出）。
	// 若它经“进程退出”路径观察到，退出信息必须是“退出码 0”，而不是“exit status N”或“signal: killed”；
	// 与崩溃用例同理，POSIX 上 Health 失败可能先于进程退出被观察到，所以不强求走哪条路径。
	e.waitWithin(30*time.Second, "插件被重新拉起", func(st Status) bool { return st.Launches >= 2 })
	logs := e.logsText()
	if i := strings.Index(logs, "运行期间插件进程退出（"); i >= 0 && !strings.HasPrefix(logs[i:], "运行期间插件进程退出（退出码 0）") {
		t.Errorf("插件应以退出码 0 自行退出，实际：\n%s", logs[i:min(len(logs), i+200)])
	}
}

// 经 Manager 按契约取得的连接调用真实 SDK 插件；流没有关闭时停用，连接先失效，插件不必等满宽限期就能退出。
func TestSimEchoBusinessConn(t *testing.T) {
	e := newSimEcho(t)
	// SDK 用内核给的宽限期的 0.8 倍调用 server.stop。时限取清单上限 30s（宽限期 24s），下面“Stop 少于 15s”两边都留足余量：
	// 连接若没有在 Shutdown 之前失效，挂着的流会让插件等满宽限期才退出，而那时并不会触发强杀。
	e.s.cfg.ShutdownTimeout = time.Duration(manifest.MaxShutdownMS) * time.Millisecond
	m := NewManager()
	if err := m.Add("sim-echo", e.s); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	conn, err := m.WaitConn(rpcCtx(t, 90*time.Second), "duohelm.echo.v1")
	if err != nil {
		t.Fatalf("WaitConn: %v\n%s", err, e.logsText())
	}
	if conn.PluginID() != simEchoID {
		t.Errorf("PluginID = %q", conn.PluginID())
	}
	resp, err := e.echo(rpcCtx(t, 10*time.Second), conn, "business", 0)
	if err != nil || resp.GetMessage() != "business" {
		t.Fatalf("Echo = %v, %v", resp, err)
	}
	stream, err := echov1.NewEchoServiceClient(conn).EchoStream(rpcCtx(t, 90*time.Second))
	if err != nil {
		t.Fatalf("EchoStream: %v", err)
	}
	if err := stream.Send(&echov1.EchoStreamRequest{Message: "open"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got, err := stream.Recv(); err != nil || got.GetMessage() != "open" {
		t.Fatalf("Recv = %v, %v", got, err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		ended <- err
	}()

	began := time.Now()
	if err := e.s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("流未关闭时 Stop 用了 %v：插件像是在等满宽限期", took)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, ErrPluginUnavailable) {
			t.Errorf("流应以 ErrPluginUnavailable 结束，实际 %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop 返回后流仍未结束")
	}
	if logs := e.logsText(); strings.Contains(logs, "Shutdown RPC 失败") || strings.Contains(logs, "未在 Shutdown 时限内退出") {
		t.Errorf("停用不应触发强杀：\n%s", logs)
	}
}
