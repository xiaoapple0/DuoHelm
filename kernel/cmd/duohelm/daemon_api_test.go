package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/config"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// 本文件是控制 API 与全局急停装配进 daemon（M3.3）的端到端测试：全部在 testsandbox 下运行，客户端经 netguard 只连回环，
// 不联网、不碰真实系统密钥库。涉及 sim-echo 的用例要求先执行 uv sync --frozen --directory plugins/sim-echo。

const (
	simEchoName = "sim-echo"
	simEchoID   = "cn.duohelm.sim.echo"
)

// logBuf 是并发安全的日志捕获缓冲。
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuf) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// headerTransport 给每个请求加固定的请求头。
type headerTransport struct {
	base   http.RoundTripper
	header map[string]string
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.header {
		r.Header.Set(k, v)
	}
	return h.base.RoundTrip(r)
}

// newAPIClient 返回经 netguard 连接 addr 的生成的 Connect 客户端；token 为空时不带 Authorization。
func newAPIClient(t *testing.T, st apistate.State, token, clientType string) kernelv1connect.KernelServiceClient {
	t.Helper()
	tr := netguard.NewTransport()
	t.Cleanup(tr.CloseIdleConnections)
	header := map[string]string{api.ClientHeader: clientType}
	if token != "" {
		header["Authorization"] = "Bearer " + token
	}
	return kernelv1connect.NewKernelServiceClient(&http.Client{Transport: headerTransport{base: tr, header: header}}, "http://"+st.Addr)
}

// cliClient 返回带该守护进程正确 Token、客户端类型为 cli 的客户端。
func cliClient(t *testing.T, h *daemonHarness) kernelv1connect.KernelServiceClient {
	t.Helper()
	return newAPIClient(t, h.ready.APIState, h.ready.APIState.Token, "cli")
}

// simEchoPluginsDir 返回只含 sim-echo 的临时插件目录（里面是指向 plugins/sim-echo 的链接）：仓库的 plugins/
// 还有别的插件，直接用它会把它们一起拉起。必须在 testsandbox.New 之前调用。
func simEchoPluginsDir(t *testing.T) string {
	t.Helper()
	simEcho, err := filepath.Abs("../../../plugins/" + simEchoName)
	if err != nil {
		t.Fatal(err)
	}
	py := filepath.Join(simEcho, ".venv", "bin", "python")
	if runtime.GOOS == "windows" {
		py = filepath.Join(simEcho, ".venv", "Scripts", "python.exe")
	}
	if _, err := os.Stat(py); err != nil {
		t.Fatalf("sim-echo 的 .venv 解释器不可用（%v）：请先执行 uv sync --frozen --directory plugins/sim-echo", err)
	}
	pluginsDir := t.TempDir()
	linkPluginDir(t, filepath.Join(pluginsDir, simEchoName), simEcho)
	return pluginsDir
}

func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%v 内没有达成：%s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func listPlugins(t *testing.T, c kernelv1connect.KernelServiceClient) map[string]*kernelv1.PluginInfo {
	t.Helper()
	resp, err := c.ListPlugins(context.Background(), connect.NewRequest(&kernelv1.ListPluginsRequest{}))
	if err != nil {
		t.Fatalf("ListPlugins: %v", err)
	}
	out := map[string]*kernelv1.PluginInfo{}
	for _, p := range resp.Msg.GetPlugins() {
		out[p.GetName()] = p
	}
	return out
}

// storedDisabled 读出数据目录里 plugins.disabled 的原始值（要求没有 daemon 在使用它）。
func storedDisabled(t *testing.T, dataDir string) string {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	raw, err := config.New(st, audit.New(st, nil), nil).Get(ctx, config.KernelNamespace, disabledKey)
	if err != nil {
		t.Fatalf("读取 %s: %v", disabledKey, err)
	}
	return string(raw)
}

// assertNoToken 断言 Token 不出现在日志与审计里。
func assertNoToken(t *testing.T, tokens []string, logs string, rows []auditRow) {
	t.Helper()
	var all strings.Builder
	all.WriteString(logs)
	for _, r := range rows {
		b, err := json.Marshal(r.Payload)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
		all.WriteString(r.Actor + r.Action)
	}
	for _, tok := range tokens {
		if tok == "" {
			t.Fatal("测试里的 Token 为空，断言没有意义")
		}
		if strings.Contains(all.String(), tok) {
			t.Fatal("会话 Token 出现在日志或审计里")
		}
	}
}

// 1. 状态文件、权限与鉴权。
func TestDaemonAPIStatusFileAndAuth(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}, logs.logger())

	st, err := apistate.Read(dataDir) // POSIX 上权限宽于 0600 会在这里返回 ErrInvalid
	if err != nil {
		t.Fatalf("读取状态文件: %v", err)
	}
	if st != h.ready.APIState {
		t.Fatalf("状态文件 %v 与 ready 交出的状态 %v 不一致", st, h.ready.APIState)
	}
	if st.PID != os.Getpid() {
		t.Errorf("状态文件 pid = %d，期望本进程 %d", st.PID, os.Getpid())
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(apistate.Path(dataDir))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("状态文件权限 = %v，期望 0600", fi.Mode().Perm())
		}
	}

	ctx := context.Background()
	resp, err := cliClient(t, h).GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		t.Fatalf("带 Token 的 GetStatus: %v", err)
	}
	if resp.Msg.GetKernelVersion() != version || resp.Msg.GetApiVersion() != api.APIVersion || resp.Msg.GetHalt().GetHalted() {
		t.Errorf("GetStatus 响应不符: %v", resp.Msg)
	}
	for name, token := range map[string]string{"无 Token": "", "错误 Token": strings.Repeat("A", 43)} {
		_, err := newAPIClient(t, st, token, "cli").GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s: 错误码 = %v（%v），期望 Unauthenticated", name, connect.CodeOf(err), err)
		}
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if _, err := os.Stat(apistate.Path(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("正常停机后状态文件应已删除: %v", err)
	}
	assertNoToken(t, []string{st.Token}, logs.String(), readAudit(t, dataDir))
}

// --api=false 不监听、不写状态文件；其余装配照常。
func TestDaemonAPIDisabled(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir, DisableAPI: true}, logs.logger())
	if h.ready.APIState != (apistate.State{}) {
		t.Errorf("--api=false 时不应有 API 状态: %v", h.ready.APIState)
	}
	if _, err := os.Stat(apistate.Path(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("--api=false 不应写状态文件: %v", err)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if !strings.Contains(logs.String(), "控制 API 已关闭") {
		t.Errorf("--api=false 的日志应写明控制 API 已关闭:\n%s", logs.String())
	}
}

// 2. 插件停用持久化：StopPlugin → off 且持久化 → 重启保持 off → StartPlugin 后 active 且移出列表；审计里有 actor=user 的记录。
func TestDaemonAPIStopPluginPersistsAcrossRestart(t *testing.T) {
	pluginsDir := simEchoPluginsDir(t)
	sb := testsandbox.New(t)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	cfg := daemonConfig{
		PluginsDir: pluginsDir, RuntimeDir: sb.Tmp, DataDir: dataDir,
		tune: func(o *supervisor.Options) { o.HandshakeTimeout = 30 * time.Second },
	}
	ctx := context.Background()
	var tokens []string

	h := startDaemonLogged(t, cfg, logs.logger())
	tokens = append(tokens, h.ready.APIState.Token)
	c := cliClient(t, h)
	waitState(t, h.mgr, simEchoName, supervisor.StateActive, 120*time.Second)
	if p := listPlugins(t, c)[simEchoName]; p.GetState() != kernelv1.PluginState_PLUGIN_STATE_ACTIVE || p.GetDisabled() || p.GetPluginId() != simEchoID {
		t.Fatalf("启动后的 sim-echo 应为 active 且未停用: %v", p)
	}
	if _, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: simEchoName})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("对已在运行的插件 StartPlugin 应是 FailedPrecondition（也不写审计）: %v", err)
	}
	stop, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: simEchoName}))
	if err != nil {
		t.Fatalf("StopPlugin: %v", err)
	}
	if p := stop.Msg.GetPlugin(); p.GetState() != kernelv1.PluginState_PLUGIN_STATE_OFF || !p.GetDisabled() {
		t.Errorf("StopPlugin 响应应为 off 且 disabled: %v", p)
	}
	if st := h.mgr.Statuses()[simEchoName].State; st != supervisor.StateOff {
		t.Errorf("Manager 里的状态 = %s，期望 off", st)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if got := storedDisabled(t, dataDir); got != `["sim-echo"]` {
		t.Fatalf("持久化的停用列表 = %s，期望 [\"sim-echo\"]", got)
	}

	// 重启：插件仍登记在 Manager 里，但保持 off，从未拉起过进程。
	h = startDaemonLogged(t, cfg, logs.logger())
	tokens = append(tokens, h.ready.APIState.Token)
	c = cliClient(t, h)
	if st := h.mgr.Statuses()[simEchoName]; st.State != supervisor.StateOff || st.Launches != 0 {
		t.Fatalf("重启后被停用的插件应保持 off 且没有拉起过进程: %+v", st)
	}
	if p := listPlugins(t, c)[simEchoName]; p.GetState() != kernelv1.PluginState_PLUGIN_STATE_OFF || !p.GetDisabled() {
		t.Fatalf("重启后 ListPlugins 应显示 off 且 disabled: %v", p)
	}
	if _, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: simEchoName})); err != nil {
		t.Fatalf("StartPlugin: %v", err)
	}
	waitState(t, h.mgr, simEchoName, supervisor.StateActive, 120*time.Second)
	if p := listPlugins(t, c)[simEchoName]; p.GetState() != kernelv1.PluginState_PLUGIN_STATE_ACTIVE || p.GetDisabled() {
		t.Fatalf("StartPlugin 后应为 active 且移出停用列表: %v", p)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if got := storedDisabled(t, dataDir); got != `[]` {
		t.Fatalf("StartPlugin 后持久化的停用列表 = %s，期望 []", got)
	}

	rows := readAudit(t, dataDir) // 同时校验整条审计链
	var userRows []auditRow
	for _, r := range rows {
		if r.Actor == "user" {
			userRows = append(userRows, r)
		}
	}
	if len(userRows) != 4 {
		t.Fatalf("actor=user 的审计应有 4 条（plugin.stop、config.change、plugin.start、config.change），实际 %d 条: %v", len(userRows), actions(userRows))
	}
	for _, r := range userRows {
		switch r.Action {
		case "plugin.stop", "plugin.start":
			if r.Payload["name"] != simEchoName || r.Payload["plugin_id"] != simEchoID || r.Payload["client"] != "cli" {
				t.Errorf("%s 的 payload 不符: %v", r.Action, r.Payload)
			}
		case "config.change":
			if r.Payload["key"] != disabledKey || r.Payload["namespace"] != config.KernelNamespace {
				t.Errorf("config.change 的 payload 不符: %v", r.Payload)
			}
		default:
			t.Errorf("意外的 actor=user 审计: %s", r.Action)
		}
	}
	assertNoToken(t, tokens, logs.String(), rows)
}

// upsertOnce 登记一个在 delay 之后触发一次的任务并让引擎重新装载。
func upsertOnce(t *testing.T, r daemonReady, id string, delay time.Duration) {
	t.Helper()
	task := scheduler.Task{
		ID: id, Handler: "e2e_probe", Enabled: true, Misfire: scheduler.MisfireSkip{},
		Trigger: scheduler.Once{At: time.Now().Add(delay)},
	}
	ctx := context.Background()
	if err := r.Tasks.Upsert(ctx, task); err != nil {
		t.Fatalf("登记任务 %s: %v", id, err)
	}
	if err := r.Engine.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
}

// waitRun 轮询 ListTaskRuns，直到任务出现状态为 status 的运行记录并返回它。
func waitRun(t *testing.T, c kernelv1connect.KernelServiceClient, taskID, status string) *kernelv1.TaskRun {
	t.Helper()
	var found *kernelv1.TaskRun
	eventually(t, 30*time.Second, fmt.Sprintf("任务 %s 出现 %s 运行记录", taskID, status), func() bool {
		resp, err := c.ListTaskRuns(context.Background(), connect.NewRequest(&kernelv1.ListTaskRunsRequest{TaskId: taskID}))
		if err != nil {
			t.Fatalf("ListTaskRuns: %v", err)
		}
		for _, r := range resp.Msg.GetRuns() {
			if r.GetStatus() == status {
				found = r
				return true
			}
		}
		return false
	})
	return found
}

// 3. 急停拦截调度器触发、解除后恢复、重启后急停状态保持；审计里有 kernel.halt / kernel.resume。
func TestDaemonAPIHaltInterceptsScheduler(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	logs := &logBuf{}
	var probeRuns atomic.Int32
	cfg := daemonConfig{
		PluginsDir: t.TempDir(), DataDir: dataDir,
		setupScheduler: func(r *scheduler.Registry) {
			if err := r.RegisterHandler("e2e_probe", func(context.Context, scheduler.RunInfo) error { probeRuns.Add(1); return nil }); err != nil {
				t.Error(err)
			}
		},
	}
	ctx := context.Background()
	var tokens []string

	h := startDaemonLogged(t, cfg, logs.logger())
	tokens = append(tokens, h.ready.APIState.Token)
	c := cliClient(t, h)
	halted, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "e2e 急停"}))
	if err != nil {
		t.Fatalf("Halt: %v", err)
	}
	if !halted.Msg.GetHalt().GetHalted() || halted.Msg.GetHalt().GetByClient() != "cli" {
		t.Fatalf("Halt 响应不符: %v", halted.Msg)
	}
	upsertOnce(t, h.ready, "e2e_task_1", 1500*time.Millisecond)
	skipped := waitRun(t, c, "e2e_task_1", "skipped")
	if !strings.Contains(skipped.GetReason(), "halted") {
		t.Errorf("急停期间的触发应记为 skipped 且原因含 halted: %v", skipped)
	}
	if n := probeRuns.Load(); n != 0 {
		t.Fatalf("急停期间 handler 被调用了 %d 次", n)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}

	// 重启后急停状态保持；解除之后下一次触发正常运行。
	h = startDaemonLogged(t, cfg, logs.logger())
	tokens = append(tokens, h.ready.APIState.Token)
	c = cliClient(t, h)
	status, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if hs := status.Msg.GetHalt(); !hs.GetHalted() || hs.GetReason() != "e2e 急停" || hs.GetByClient() != "cli" {
		t.Fatalf("重启后急停状态应保持: %v", hs)
	}
	// 先解除急停再登记一次性任务：反过来的话，慢速 CI 上 Upsert/Reload 与 Resume 的耗时一旦超过触发延迟，任务会在解除前触发而被拦截。
	if _, err := c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "e2e 解除"})); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	upsertOnce(t, h.ready, "e2e_task_2", 1500*time.Millisecond)
	waitRun(t, c, "e2e_task_2", "succeeded")
	if n := probeRuns.Load(); n != 1 {
		t.Fatalf("解除后 handler 应被调用 1 次，实际 %d 次", n)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}

	rows := readAudit(t, dataDir) // 同时校验整条审计链
	for action, reason := range map[string]string{"kernel.halt": "e2e 急停", "kernel.resume": "e2e 解除"} {
		if countAction(rows, action) != 1 {
			t.Fatalf("%s 审计应恰有一条: %v", action, actions(rows))
		}
		for _, r := range rows {
			if r.Action == action && (r.Actor != "user" || r.Payload["client"] != "cli" || r.Payload["reason"] != reason) {
				t.Errorf("%s 审计不符: %+v", action, r)
			}
		}
	}
	assertNoToken(t, tokens, logs.String(), rows)
}

// recvEvent 从流里读下一条非心跳事件；超时或流结束都算失败。
func recvEvent(t *testing.T, events <-chan *kernelv1.Event) *kernelv1.Event {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("事件流意外结束")
		}
		return ev
	case <-time.After(30 * time.Second):
		t.Fatal("30 秒内没有收到事件")
		return nil
	}
}

// watch 打开 WatchEvents 并把非心跳事件转给通道；流结束时关闭通道，结束原因写入 *err。
func watch(t *testing.T, c kernelv1connect.KernelServiceClient, ctx context.Context) (events <-chan *kernelv1.Event, streamErr *atomic.Value) {
	t.Helper()
	ch := make(chan *kernelv1.Event, 64)
	var errVal atomic.Value
	go func() {
		defer close(ch)
		st, err := c.WatchEvents(ctx, connect.NewRequest(&kernelv1.WatchEventsRequest{}))
		if err != nil {
			errVal.Store(err)
			return
		}
		defer func() { _ = st.Close() }()
		for st.Receive() {
			if ev := st.Msg().GetEvent(); ev.GetHeartbeat() == nil {
				ch <- ev
			}
		}
		if err := st.Err(); err != nil {
			errVal.Store(err)
		}
	}()
	return ch, &errVal
}

// 4 与 7。WatchEvents 收到插件状态变化与 kernel.halt 事件；有活跃事件流时停机迅速完成并删除状态文件。
func TestDaemonAPIWatchEventsAndShutdownWithActiveStream(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	writePlugin(t, root, "stub", manifestFor("cn.duohelm.test.stub")) // 没有 .venv：启动即 failed，不依赖 Python
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: root, DataDir: dataDir})
	c := cliClient(t, h)
	ctx := context.Background()
	events, streamErr := watch(t, c, ctx)

	// 服务端在第一条消息才发响应头，客户端无法知道订阅何时完成：反复切换急停，直到收到第一条 kernel.halt 事件。
	var first *kernelv1.Event
	deadline := time.Now().Add(30 * time.Second)
	halted := false
	var lastSeq int64
	for first == nil {
		if time.Now().After(deadline) {
			t.Fatal("30 秒内没有收到 kernel.halt 事件")
		}
		var err error
		if halted {
			_, err = c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "e2e"}))
		} else {
			_, err = c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "e2e"}))
		}
		if err != nil {
			t.Fatal(err)
		}
		halted = !halted
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("事件流提前结束: %v", streamErr.Load())
			}
			if ev.GetSeq() <= lastSeq {
				t.Fatalf("seq 必须在流内严格递增: %d 之后收到 %d", lastSeq, ev.GetSeq())
			}
			lastSeq = ev.GetSeq()
			// 插件的启动期状态变化（off→starting→failed）经 statePump 异步写审计后才发布，可能晚于订阅建立而先到，不能假定首条必是 kernel.halt。
			if p := ev.GetPluginStateChanged(); p != nil {
				if ev.GetTopic() != "plugin.state" || p.GetName() != "stub" {
					t.Fatalf("意外的启动期插件事件: %v", ev)
				}
				continue
			}
			first = ev
		case <-time.After(100 * time.Millisecond):
		}
	}
	// 每轮切换后只等 100ms，慢速环境里读到的可能是上一轮的事件，所以只校验事件本身是合法的 kernel.halt，不与局部变量 halted 比较。
	if hc := first.GetHaltChanged(); hc == nil || first.GetTopic() != "kernel.halt" || hc.GetHalt().GetByClient() != "cli" || hc.GetHalt().GetReason() != "e2e" {
		t.Fatalf("第一条非插件事件应是 kernel.halt（by_client=cli、reason=e2e）: %v", first)
	}
	// 可能还有因多次切换而排队的 kernel.halt 事件；订阅已建立，接下来触发插件状态变化并读到它为止。
	if _, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "stub"})); err != nil {
		t.Fatalf("StopPlugin: %v", err)
	}
	for {
		ev := recvEvent(t, events)
		if ev.GetSeq() <= lastSeq {
			t.Fatalf("seq 必须在流内严格递增: %d 之后收到 %d", lastSeq, ev.GetSeq())
		}
		lastSeq = ev.GetSeq()
		if p := ev.GetPluginStateChanged(); p != nil {
			// 启动期事件（to 为 starting / failed）不是 StopPlugin 触发的，跳过直到出现 off。
			if p.GetName() == "stub" && p.GetTo() != kernelv1.PluginState_PLUGIN_STATE_OFF {
				continue
			}
			if p.GetName() != "stub" || p.GetPluginId() != "cn.duohelm.test.stub" || p.GetTo() != kernelv1.PluginState_PLUGIN_STATE_OFF || ev.GetTopic() != "plugin.state" {
				t.Fatalf("插件状态事件不符: %v", ev)
			}
			break
		}
		if ev.GetHaltChanged() == nil {
			t.Fatalf("意外的事件: %v", ev)
		}
	}

	// 有活跃流时停机：流被结束，停机不等到超时，状态文件被删除。
	start := time.Now()
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("有活跃事件流时停机耗时 %v，应远小于 %v 的收尾预算", d, shutdownTimeout)
	}
	for range events { // 流必须已结束：通道被关闭
	}
	if _, err := os.Stat(apistate.Path(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("停机后状态文件应已删除: %v", err)
	}
}

// 7（残留）。状态文件残留但进程已退出：新实例覆盖写入。
func TestDaemonAPIOverwritesStaleStateFile(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	// 数据目录必须由 store 创建（Windows 上它会设置受限的 DACL），所以先让一个 daemon 启动并正常停机。
	if err := runOnce(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}); err != nil {
		t.Fatal(err)
	}
	stale := apistate.State{Addr: "127.0.0.1:1", Token: strings.Repeat("A", 43), PID: 1, StartedAtNs: 1}
	if err := apistate.Write(dataDir, stale); err != nil {
		t.Fatal(err)
	}
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	got, err := apistate.Read(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if got == stale || got != h.ready.APIState {
		t.Fatalf("残留的状态文件应被新实例覆盖: 读到 %v，期望 %v", got, h.ready.APIState)
	}
	if _, err := cliClient(t, h).GetStatus(context.Background(), connect.NewRequest(&kernelv1.GetStatusRequest{})); err != nil {
		t.Fatalf("新实例的 API 应可用: %v", err)
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	if _, err := apistate.Read(dataDir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Errorf("正常停机后状态文件应已删除: %v", err)
	}
}

// seedConfig 在数据目录里预置 kernel 命名空间的配置项（要求没有 daemon 在使用它）。
func seedConfig(t *testing.T, dataDir, key, value string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := config.New(st, audit.New(st, nil), nil).Set(ctx, "user", config.KernelNamespace, key, json.RawMessage(value)); err != nil {
		t.Fatal(err)
	}
}

// 6. plugins.disabled 写入非法值后启动失败，错误指明配置键；启动失败也留下 kernel.stop，且不留状态文件。
func TestDaemonRefusesInvalidDisabledList(t *testing.T) {
	for _, bad := range []string{`"sim-echo"`, `{"a":1}`, `null`, `[1]`, `["a",null]`, `[""]`, `7`} {
		t.Run(bad, func(t *testing.T) {
			testsandbox.New(t)
			dataDir := filepath.Join(t.TempDir(), "data")
			seedConfig(t, dataDir, disabledKey, bad)
			err := runRefused(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
			if !strings.Contains(err.Error(), "kernel/plugins.disabled") {
				t.Errorf("错误应指明配置键 kernel/plugins.disabled: %v", err)
			}
			if _, e := os.Stat(apistate.Path(dataDir)); !errors.Is(e, os.ErrNotExist) {
				t.Errorf("拒绝启动不应写状态文件: %v", e)
			}
			rows := readAudit(t, dataDir)
			if countAction(rows, "kernel.start") != 1 || countAction(rows, "kernel.stop") != 1 {
				t.Errorf("kernel.start 已写入，拒绝启动也必须写 kernel.stop: %v", actions(rows))
			}
		})
	}
}

// plugins.disabled 里有插件目录中不存在的名字：只记日志，不影响启动；列表是合法的空数组或键不存在也都正常启动。
func TestDaemonDisabledListUnknownNameOnlyLogs(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	seedConfig(t, dataDir, disabledKey, `["ghost"]`)
	logs := &logBuf{}
	h := startDaemonLogged(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}, logs.logger())
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "ghost") {
		t.Errorf("日志应提到不存在的插件名 ghost:\n%s", logs.String())
	}
}

// halt_state 的行不合法时拒绝启动（Fail-Closed），而不是当作“未急停”。
func TestDaemonRefusesCorruptHaltState(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	err = st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 0, '', 'cli')`)
		return e
	})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	err = runRefused(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	if !strings.Contains(err.Error(), "急停") {
		t.Errorf("错误应指明全局急停状态: %v", err)
	}
	if _, e := os.Stat(apistate.Path(dataDir)); !errors.Is(e, os.ErrNotExist) {
		t.Errorf("拒绝启动不应写状态文件: %v", e)
	}
}

func TestParseDaemonArgsAPIFlag(t *testing.T) {
	cfg, err := parseDaemonArgs([]string{"--plugins-dir", "p"})
	if err != nil || cfg.DisableAPI {
		t.Fatalf("默认应开启控制 API: %+v, %v", cfg, err)
	}
	cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--api=false"})
	if err != nil || !cfg.DisableAPI {
		t.Fatalf("--api=false 应关闭控制 API: %+v, %v", cfg, err)
	}
	cfg, err = parseDaemonArgs([]string{"--plugins-dir", "p", "--api=true"})
	if err != nil || cfg.DisableAPI {
		t.Fatalf("--api=true 应开启控制 API: %+v, %v", cfg, err)
	}
	for _, bad := range [][]string{{"--api=maybe"}, {"--api", "false"}} {
		_, err := parseDaemonArgs(append([]string{"--plugins-dir", "p"}, bad...))
		var u *usageError
		if !errors.As(err, &u) {
			t.Errorf("%v 应是用法错误: %v", bad, err)
		}
	}
}

func TestParseDisabled(t *testing.T) {
	ok := map[string][]string{`[]`: {}, `["a"]`: {"a"}, ` [ "b" , "a" ] `: {"b", "a"}, "[\"a\"]\n": {"a"}}
	for in, want := range ok {
		got, err := parseDisabled(json.RawMessage(in))
		if err != nil || strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("parseDisabled(%q) = %v, %v，期望 %v", in, got, err, want)
		}
	}
	for _, in := range []string{``, `null`, `"a"`, `{}`, `[1]`, `["a",1]`, `[null]`, `[""]`, `["a"]]`, `["a"] ["b"]`, `[`} {
		if got, err := parseDisabled(json.RawMessage(in)); err == nil {
			t.Errorf("parseDisabled(%q) = %v，期望错误", in, got)
		}
	}
}

// 适配器的错误映射经真实 daemon 端到端生效：supervisor 的可预期错误映射为 FailedPrecondition，不存在的插件是 NotFound，非法 reason 是 InvalidArgument。
func TestDaemonAPIErrorMapping(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	writePlugin(t, root, "stub", manifestFor("cn.duohelm.test.stub")) // 没有 .venv：启动失败，停在 failed
	writePlugin(t, root, "broken", "这不是 toml [[[")                    // 清单损坏：Start 的静态判定失败
	h := startDaemon(t, daemonConfig{PluginsDir: root})
	c := cliClient(t, h)
	ctx := context.Background()
	waitState(t, h.mgr, "stub", supervisor.StateFailed, 30*time.Second)
	waitState(t, h.mgr, "broken", supervisor.StateFailed, 30*time.Second)

	_, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: "broken"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "插件未能启动") {
		t.Errorf("静态判定失败的 StartPlugin 应是 FailedPrecondition 并带原因: %v", err)
	}
	if p := listPlugins(t, c)["broken"]; p.GetDisabled() || p.GetState() != kernelv1.PluginState_PLUGIN_STATE_FAILED {
		t.Errorf("ErrNotStarted 时不得改动停用列表，状态保持 failed: %v", p)
	}
	_, err = c.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{Name: "stub"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("暂停未在运行的插件应是 FailedPrecondition: %v", err)
	}
	for name, call := range map[string]func() error{
		"Start": func() error {
			_, e := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: "nope"}))
			return e
		},
		"Stop": func() error {
			_, e := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "nope"}))
			return e
		},
		"Pause": func() error {
			_, e := c.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{Name: "nope"}))
			return e
		},
	} {
		if got := connect.CodeOf(call()); got != connect.CodeNotFound {
			t.Errorf("%s 不存在的插件应是 NotFound，实际 %v", name, got)
		}
	}
	_, err = c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "含控制字符\n"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("含控制字符的 reason 应是 InvalidArgument: %v", err)
	}
	if st, err := c.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{})); err != nil || st.Msg.GetHalt().GetHalted() {
		t.Errorf("被拒绝的 Halt 不得改变急停状态: %v, %v", st, err)
	}
	// 失败的操作与 NotFound 不写审计：只有 kernel.start、plugin.state 与 kernel.stop。
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	for _, r := range readAudit(t, h.ready.DataDir) {
		if r.Actor == "user" {
			t.Errorf("失败的写操作不得写审计: %+v", r)
		}
	}
}

// SaveDisabled 对空列表写入 []：nil 切片会被编码成 null，下次启动会把它当作非法值而拒绝启动。
func TestDisabledListSaveEmptyWritesArray(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.New(st, audit.New(st, nil), nil)
	d := newDisabledList(cfg, []string{"a"})
	if err := d.SaveDisabled(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if d.has("a") {
		t.Error("保存成功之后内存副本应已更新")
	}
	_ = st.Close()
	if got := storedDisabled(t, dataDir); got != `[]` {
		t.Fatalf("空列表应写成 []，实际 %s", got)
	}
	st, err = store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if names, err := loadDisabled(ctx, config.New(st, audit.New(st, nil), nil)); err != nil || len(names) != 0 {
		t.Fatalf("写出的 [] 必须能被下次启动读回: %v, %v", names, err)
	}
}
