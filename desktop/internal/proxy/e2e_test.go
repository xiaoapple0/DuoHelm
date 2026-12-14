package proxy_test

// desktop ↔ 真实 duohelm daemon 联调端到端回归（Issue #84 的 D2e）。
//
// 与 proxy / loopback 各自的单元测试（假内核）不同，这里的内核是真实构建出来的 duohelm 二进制：
//
//	测试进程 ──HTTP──> 外壳替身进程（e2e_shell_test.go：daemonctl + proxy + loopback）──HTTP──> 真实 duohelm daemon（脱离外壳拉起）
//
// 全程离线：只用回环地址，数据目录、插件目录（空）与临时目录都在零污染沙箱里；测试结束时外壳替身与 daemon 都被终止并确认已退出。
// duohelm 二进制取自环境变量 DESKTOP_E2E_DUOHELM_BIN（CI 或本机预先构建时用），未设置时由测试用宿主环境在根模块里 `go build` 一份
// （必须在进入沙箱之前构建：沙箱会把 HOME / 缓存目录重定向，之后 go 找不到模块缓存）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	"github.com/xiaoapple0/duohelm/desktop/internal/loopback"
	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

const (
	binEnv = "DESKTOP_E2E_DUOHELM_BIN"

	rootModule   = "github.com/xiaoapple0/duohelm"
	buildTimeout = 8 * time.Minute
	readyTimeout = 2 * time.Minute
	// eventDeadline 是单次状态变化到事件到达事件流的容忍上限：远小于内核 30 秒的心跳间隔，
	// 所以事件若被代理 / 回环层缓冲到下一条心跳才放出，这个断言会失败。
	eventDeadline = 10 * time.Second
	exitDeadline  = 30 * time.Second
	haltedTopic   = "kernel.halt"
	rootModuleDoc = "module " + rootModule
)

var build struct {
	once sync.Once
	dir  string
	bin  string
	err  error
}

func TestMain(m *testing.M) {
	if os.Getenv(shellEnv) == "1" {
		os.Exit(shellMain())
	}
	code := m.Run()
	if build.dir != "" {
		_ = os.RemoveAll(build.dir)
	}
	os.Exit(code)
}

// duohelmBinary 返回真实 duohelm 二进制的绝对路径。必须在 testsandbox.New 之前调用（构建需要宿主的 Go 环境）。
func duohelmBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv(binEnv); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			t.Fatalf("%s 不是合法路径: %v", binEnv, err)
		}
		if fi, err := os.Stat(abs); err != nil || fi.IsDir() {
			t.Fatalf("%s 指向的 %s 不是可执行文件: %v", binEnv, abs, err)
		}
		return abs
	}
	build.once.Do(func() {
		root, err := moduleRoot()
		if err != nil {
			build.err = err
			return
		}
		if build.dir, err = os.MkdirTemp("", "desktop-e2e-duohelm-"); err != nil {
			build.err = err
			return
		}
		name := "duohelm"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		build.bin = filepath.Join(build.dir, name)
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "go", "build", "-o", build.bin, "./kernel/cmd/duohelm")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0") // 与内核“纯 Go、无 CGO”的发布口径一致
		if out, err := cmd.CombinedOutput(); err != nil {
			build.err = fmt.Errorf("构建 duohelm 失败: %w\n%s", err, out)
		}
	})
	if build.err != nil {
		t.Fatal(build.err)
	}
	return build.bin
}

// moduleRoot 从当前目录向上找根模块（desktop 是独立模块，根模块经 replace 指向它的上一级）。
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.TrimSpace(line) == rootModuleDoc {
					return dir, nil
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("找不到根模块 " + rootModule + " 的 go.mod")
		}
		dir = parent
	}
}

// startShell 启动外壳替身并等到它写出就绪文件。外壳替身的日志写进 shell.log，失败时随错误一并给出。
func startShell(t *testing.T, sb *testsandbox.Sandbox, bin, dataDir, pluginsDir string) (*testsandbox.Proc, shellReady) {
	t.Helper()
	readyFile := filepath.Join(sb.Root, "shell-ready.json")
	logPath := filepath.Join(sb.Root, "shell.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }() // 子进程已继承句柄，父进程这份可以关
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(),
		shellEnv+"=1", shellDataDirEnv+"="+dataDir, shellBinEnv+"="+bin, shellPluginsEnv+"="+pluginsDir, shellReadyEnv+"="+readyFile)
	cmd.Stderr = logFile
	proc, err := sb.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	shellLog := func() string {
		b, _ := os.ReadFile(logPath)
		return string(b)
	}
	deadline := time.NewTimer(readyTimeout)
	defer deadline.Stop()
	for {
		if data, err := os.ReadFile(readyFile); err == nil {
			var info shellReady
			if err := json.Unmarshal(data, &info); err != nil {
				t.Fatalf("就绪文件损坏: %v", err)
			}
			return proc, info
		}
		select {
		case <-proc.Done():
			t.Fatalf("外壳替身在就绪前退出: %v\n%s", proc.Wait(), shellLog())
		case <-deadline.C:
			t.Fatalf("外壳替身 %v 内没有就绪\n%s", readyTimeout, shellLog())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// stopDaemon 终止数据目录里记录的内核并等它彻底退出；没有状态文件视为没有内核。可重复调用。
func stopDaemon(t *testing.T, dataDir string) {
	t.Helper()
	st, err := apistate.Read(dataDir)
	if err != nil {
		return
	}
	if err := terminate(st.PID); err != nil && pidAlive(st.PID) {
		t.Errorf("终止 daemon %d 失败: %v", st.PID, err)
	}
	if !waitGone(st.PID, exitDeadline) {
		_ = forceKill(st.PID)
		if !waitGone(st.PID, exitDeadline) {
			t.Errorf("daemon %d 被强杀后 %v 内仍未退出", st.PID, exitDeadline)
		}
	}
}

func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// watcher 是一条 WatchEvents 流：后台读取，把事件按到达顺序放进 events；流结束后关闭 done。
type watcher struct {
	name   string
	events chan *kernelv1.Event
	done   chan struct{}
	cancel context.CancelFunc

	mu      sync.Mutex
	err     error
	first   chan struct{} // 收到第一条事件后关闭（此时流一定已建立）
	lastSeq int64
}

func startWatch(t *testing.T, name string, c kernelv1connect.KernelServiceClient) *watcher {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	w := &watcher{name: name, events: make(chan *kernelv1.Event, 1024), done: make(chan struct{}), cancel: cancel, first: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer close(w.events)
		// 内核到第一条消息才写响应头，所以这个调用在有事件之前不会返回。
		stream, err := c.WatchEvents(ctx, connect.NewRequest(&kernelv1.WatchEventsRequest{TopicPrefixes: []string{haltedTopic}}))
		if err != nil {
			w.setErr(err)
			return
		}
		defer func() { _ = stream.Close() }()
		once := sync.Once{}
		for stream.Receive() {
			ev := stream.Msg().GetEvent()
			once.Do(func() { close(w.first) })
			select {
			case w.events <- ev:
			case <-ctx.Done():
				return
			}
		}
		w.setErr(stream.Err())
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-w.done:
		case <-time.After(exitDeadline):
			t.Errorf("事件流 %s 在取消后 %v 内仍未退出", name, exitDeadline)
		}
	})
	return w
}

func (w *watcher) setErr(err error) {
	w.mu.Lock()
	w.err = err
	w.mu.Unlock()
}

func (w *watcher) streamErr() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// expectHalt 等一条 HaltChanged：halted 与 reason 都匹配（reason 为空表示不比较）；更早的、不匹配的事件被跳过。
// 每条收到的事件都检查 seq 在本流内严格递增。
func (w *watcher) expectHalt(t *testing.T, halted bool, reason string) *kernelv1.HaltState {
	t.Helper()
	timer := time.NewTimer(eventDeadline)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-w.events:
			if !ok {
				t.Fatalf("[%s] 事件流在等到 halted=%v reason=%q 之前结束: %v", w.name, halted, reason, w.streamErr())
			}
			if ev.GetSeq() <= w.lastSeq {
				t.Fatalf("[%s] seq 没有严格递增: %d 之后又收到 %d", w.name, w.lastSeq, ev.GetSeq())
			}
			w.lastSeq = ev.GetSeq()
			hc := ev.GetHaltChanged()
			if hc == nil {
				continue // 心跳等
			}
			h := hc.GetHalt()
			if h.GetHalted() == halted && (reason == "" || h.GetReason() == reason) {
				return h
			}
		case <-timer.C:
			t.Fatalf("[%s] %v 内没有收到 halted=%v reason=%q 的 HaltChanged（事件被缓冲或丢失；内核心跳间隔为 30 秒）", w.name, eventDeadline, halted, reason)
		}
	}
}

func rpcCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func getStatus(t *testing.T, name string, c kernelv1connect.KernelServiceClient) *kernelv1.GetStatusResponse {
	t.Helper()
	resp, err := c.GetStatus(rpcCtx(t), connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		t.Fatalf("[%s] GetStatus 失败: %v", name, err)
	}
	return resp.Msg
}

func halt(t *testing.T, name string, c kernelv1connect.KernelServiceClient, reason string) *kernelv1.HaltState {
	t.Helper()
	resp, err := c.Halt(rpcCtx(t), connect.NewRequest(&kernelv1.HaltRequest{Reason: reason}))
	if err != nil {
		t.Fatalf("[%s] Halt 失败: %v", name, err)
	}
	return resp.Msg.GetHalt()
}

func resume(t *testing.T, name string, c kernelv1connect.KernelServiceClient) *kernelv1.HaltState {
	t.Helper()
	resp, err := c.Resume(rpcCtx(t), connect.NewRequest(&kernelv1.ResumeRequest{Reason: "e2e"}))
	if err != nil {
		t.Fatalf("[%s] Resume 失败: %v", name, err)
	}
	return resp.Msg.GetHalt()
}

// TestDesktopDaemonE2E 按真实使用顺序走一遍：外壳拉起内核 → 经 proxy 与 loopback 两条路径转发一元调用与事件流 →
// 外壳被强杀 → 内核仍在运行并可被新外壳复用 → 清理后没有任何残留进程。各步骤互相依赖，任一步失败即终止。
func TestDesktopDaemonE2E(t *testing.T) {
	bin := duohelmBinary(t) // 在沙箱之前：构建要用宿主的 Go 环境
	sb := testsandbox.New(t)
	dataDir := filepath.Join(sb.Root, "data") // 由 daemon 以私有权限创建，与外壳的真实用法一致
	pluginsDir := filepath.Join(sb.Root, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Cleanup 后进先出：本函数先于沙箱的清理运行，保证 daemon 先退出再删目录。
	// daemonStopped 防止 daemon 已被本测试终止后，清理阶段按残留的 api.json 误杀复用了同一 PID 的无关进程。
	var shell *testsandbox.Proc
	daemonStopped := false
	t.Cleanup(func() {
		if shell != nil {
			_ = shell.Cmd.Process.Kill() // 先杀外壳替身，避免它在清理期间又拉起新的 daemon
			_ = shell.Wait()
		}
		if !daemonStopped {
			stopDaemon(t, dataDir)
		}
	})

	t.Log("步骤 1：外壳经 daemonctl 拉起真实 duohelm daemon")
	var info shellReady
	shell, info = startShell(t, sb, bin, dataDir, pluginsDir)
	shellPID := shell.Cmd.Process.Pid
	if daemonctl.Outcome(info.Outcome) != daemonctl.Started {
		t.Fatalf("空数据目录里的内核应由外壳拉起，实际 Outcome=%v", daemonctl.Outcome(info.Outcome))
	}
	st, err := apistate.Read(dataDir)
	if err != nil {
		t.Fatalf("daemon 就绪后读不到 api.json: %v", err)
	}
	daemonPID := st.PID
	if daemonPID <= 0 || daemonPID == shellPID || daemonPID == os.Getpid() {
		t.Fatalf("daemon PID %d 应是独立进程（外壳 %d，测试 %d）", daemonPID, shellPID, os.Getpid())
	}
	if !pidAlive(daemonPID) {
		t.Fatalf("daemon %d 不在运行", daemonPID)
	}

	httpc := netguard.NewHTTPClient() // 只能拨回环
	t.Cleanup(httpc.CloseIdleConnections)
	direct, err := client.Dial(t.Context(), client.Options{DataDir: dataDir, ClientType: client.TypeCLI})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(direct.Close)

	// 不带 Token 直接访问内核必须被拒：之后经外壳成功，就说明是代理注入了 Token。
	bare := kernelv1connect.NewKernelServiceClient(httpc, "http://"+st.Addr)
	if _, err := bare.GetStatus(rpcCtx(t), connect.NewRequest(&kernelv1.GetStatusRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("不带 Token 访问真实内核应为 Unauthenticated，实际: %v", err)
	}

	// proxy 直连入口（Wails 口径）。
	viaProxy := kernelv1connect.NewKernelServiceClient(httpc, "http://"+info.ProxyAddr+"/api")

	// loopback 入口：像 WebView 那样先导航到一次性入口 URL 换取会话 Cookie。
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	lbHTTP := netguard.NewHTTPClient()
	lbHTTP.Jar = jar
	t.Cleanup(lbHTTP.CloseIdleConnections)
	entry, err := url.Parse(info.EntryURL)
	if err != nil || entry.Host != info.LoopbackAddr {
		t.Fatalf("入口 URL 与回环地址 %q 不一致: %v", info.LoopbackAddr, err)
	}
	if page := get(t, lbHTTP, info.EntryURL); page.StatusCode != http.StatusOK {
		t.Fatalf("入口导航后（303 → /）应返回静态页面 200，实际 %d", page.StatusCode)
	}
	hasCookie := false
	for _, c := range jar.Cookies(entry) {
		hasCookie = hasCookie || c.Name == loopback.CookieName
	}
	if !hasCookie {
		t.Fatal("入口导航没有换到会话 Cookie")
	}
	lbBase := "http://" + info.LoopbackAddr
	viaLoopback := kernelv1connect.NewKernelServiceClient(lbHTTP, lbBase+"/api")

	t.Log("步骤 2：回环服务的访问控制对真实内核同样生效")
	loopbackRejects(t, lbBase, jar)

	t.Log("步骤 3：GetStatus 经 proxy 与 loopback 与直连一致")
	ref := getStatus(t, "direct", direct)
	if ref.GetApiVersion() != 1 || ref.GetKernelVersion() == "" || ref.GetStartedAtNs() != st.StartedAtNs || ref.GetHalt().GetHalted() {
		t.Fatalf("直连状态不符合预期: %v", ref)
	}
	for name, c := range map[string]kernelv1connect.KernelServiceClient{"proxy": viaProxy, "loopback": viaLoopback} {
		got := getStatus(t, name, c)
		if got.GetApiVersion() != ref.GetApiVersion() || got.GetKernelVersion() != ref.GetKernelVersion() || got.GetStartedAtNs() != ref.GetStartedAtNs() {
			t.Errorf("[%s] 与直连不一致: %v vs %v", name, got, ref)
		}
		if p := got.GetPlugins(); p.GetActive()+p.GetOff()+p.GetStarting()+p.GetPaused()+p.GetFailed()+p.GetIncompatible() != 0 {
			t.Errorf("[%s] 空插件目录下插件计数应全为 0: %v", name, p)
		}
	}
	// 页面自带的 Authorization 必须被丢弃，换成代理注入的真 Token。
	forged := connect.NewRequest(&kernelv1.GetStatusRequest{})
	forged.Header().Set("Authorization", "Bearer forged-by-page")
	if _, err := viaProxy.GetStatus(rpcCtx(t), forged); err != nil {
		t.Errorf("页面伪造的 Authorization 应被代理替换，实际失败: %v", err)
	}

	t.Log("步骤 4：Halt / Resume 经两条路径互为发起与观察")
	for _, tc := range []struct {
		name           string
		haltC, resumeC kernelv1connect.KernelServiceClient
	}{
		{"proxy 急停 / loopback 解除", viaProxy, viaLoopback},
		{"loopback 急停 / proxy 解除", viaLoopback, viaProxy},
	} {
		reason := "e2e-" + tc.name
		h := halt(t, tc.name, tc.haltC, reason)
		if !h.GetHalted() || h.GetReason() != reason || h.GetByClient() != client.TypeDesktop {
			t.Fatalf("[%s] Halt 响应不符合预期（by_client 应为代理注入的 desktop）: %v", tc.name, h)
		}
		// 直连读到的是内核真实状态，另一条路径也必须看到。
		if d := getStatus(t, "direct", direct).GetHalt(); !d.GetHalted() || d.GetReason() != reason {
			t.Fatalf("[%s] 内核没有进入急停: %v", tc.name, d)
		}
		if o := getStatus(t, tc.name, tc.resumeC).GetHalt(); !o.GetHalted() || o.GetReason() != reason {
			t.Fatalf("[%s] 另一条路径看不到急停: %v", tc.name, o)
		}
		if r := resume(t, tc.name, tc.resumeC); r.GetHalted() {
			t.Fatalf("[%s] Resume 后仍在急停: %v", tc.name, r)
		}
		if d := getStatus(t, "direct", direct).GetHalt(); d.GetHalted() {
			t.Fatalf("[%s] 内核没有解除急停: %v", tc.name, d)
		}
	}

	t.Log("步骤 5：WatchEvents 经两条路径实时收到 HaltChanged")
	wp := startWatch(t, "proxy", viaProxy)
	wl := startWatch(t, "loopback", viaLoopback)
	// 服务端到第一条消息才写响应头，客户端无从得知订阅何时建立：反复切换急停（直连内核，不经被测路径），
	// 直到两条流都收到过事件，此时两条流一定已经建立。
	warmDeadline := time.Now().Add(readyTimeout)
	for i := 0; !chanClosed(wp.first) || !chanClosed(wl.first); i++ {
		if time.Now().After(warmDeadline) {
			t.Fatalf("两条事件流在 %v 内没有建立（proxy=%v loopback=%v）", readyTimeout, chanClosed(wp.first), chanClosed(wl.first))
		}
		if i%2 == 0 {
			halt(t, "direct", direct, "e2e-warmup")
		} else {
			resume(t, "direct", direct)
		}
		time.Sleep(100 * time.Millisecond)
	}
	resume(t, "direct", direct) // 无论预热停在哪一步，回到未急停

	// 实时性：流已建立，此后每一次单独的状态变化都必须在远小于 30 秒心跳间隔的时间内到达。
	for _, tc := range []struct {
		name           string
		haltC, resumeC kernelv1connect.KernelServiceClient
		reason         string
	}{
		{"经 loopback 急停、经 proxy 解除", viaLoopback, viaProxy, "e2e-realtime-1"},
		{"经 proxy 急停、经 loopback 解除", viaProxy, viaLoopback, "e2e-realtime-2"},
	} {
		start := time.Now()
		halt(t, tc.name, tc.haltC, tc.reason)
		for _, w := range []*watcher{wp, wl} {
			if h := w.expectHalt(t, true, tc.reason); h.GetByClient() != client.TypeDesktop {
				t.Errorf("[%s] 急停事件的 by_client 应为 desktop: %v", w.name, h)
			}
		}
		resume(t, tc.name, tc.resumeC)
		for _, w := range []*watcher{wp, wl} {
			w.expectHalt(t, false, "")
		}
		t.Logf("%s：两条流在 %v 内收到急停与解除事件", tc.name, time.Since(start).Round(time.Millisecond))
	}

	t.Log("步骤 6：强杀外壳后 daemon 继续存活，外壳侧入口与事件流随之消失")
	if err := shell.Cmd.Process.Kill(); err != nil {
		t.Fatalf("强杀外壳替身失败: %v", err)
	}
	_ = shell.Wait() // 被杀，退出错误是预期的
	if pidAlive(shellPID) {
		t.Fatalf("外壳替身 %d 被强杀后仍存活", shellPID)
	}
	for name, addr := range map[string]string{"proxy": info.ProxyAddr, "loopback": info.LoopbackAddr} {
		c := netguard.NewHTTPClient()
		req, err := http.NewRequestWithContext(rpcCtx(t), http.MethodGet, "http://"+addr+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := c.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Errorf("外壳被强杀后 %s 入口 %s 仍可访问", name, addr)
		}
		c.CloseIdleConnections()
	}
	for _, w := range []*watcher{wp, wl} {
		select {
		case <-w.done:
		case <-time.After(exitDeadline):
			t.Errorf("[%s] 外壳被强杀后事件流 %v 内没有结束", w.name, exitDeadline)
		}
	}
	if !pidAlive(daemonPID) {
		t.Fatalf("外壳被强杀后 daemon %d 也退出了", daemonPID)
	}
	after, err := apistate.Read(dataDir)
	if err != nil || after.PID != daemonPID || after.StartedAtNs != st.StartedAtNs {
		t.Fatalf("api.json 应保持原样，实际 %v（%v）", after, err)
	}
	if s := getStatus(t, "direct", direct); s.GetStartedAtNs() != st.StartedAtNs || s.GetHalt().GetHalted() {
		t.Fatalf("内核应仍是同一次启动且未急停: %v", s)
	}

	t.Log("步骤 7：新外壳启动时复用仍在运行的 daemon，不再拉起第二个")
	// DaemonBin 故意留空：若误判需要拉起，Ensure 会报错而不是真的再起一个进程。
	again, err := daemonctl.Ensure(rpcCtx(t), daemonctl.Options{DataDir: dataDir})
	if err != nil {
		t.Fatalf("新外壳复用 daemon 失败: %v", err)
	}
	if again.Outcome != daemonctl.Reused || again.State.PID != daemonPID {
		t.Fatalf("应复用 PID %d 的 daemon，实际 %v PID=%d", daemonPID, again.Outcome, again.State.PID)
	}

	t.Log("步骤 8：清理——终止 daemon，确认没有残留进程与监听")
	stopDaemon(t, dataDir)
	daemonStopped = true
	if pidAlive(daemonPID) {
		t.Fatalf("daemon %d 终止后仍存活", daemonPID)
	}
	if _, err := bare.GetStatus(rpcCtx(t), connect.NewRequest(&kernelv1.GetStatusRequest{})); err == nil {
		t.Error("daemon 退出后其监听地址仍可访问")
	}
	if stopIsGraceful {
		if _, err := apistate.Read(dataDir); err == nil {
			t.Error("有序停机后 api.json 应已删除")
		}
	}
}

// loopbackRejects 断言回环服务拒绝没有会话 Cookie、跨站 Origin、跨站 Sec-Fetch-Site 与伪造 Host 的 /api/ 请求。
func loopbackRejects(t *testing.T, base string, jar http.CookieJar) {
	t.Helper()
	const statusPath = "/api/duohelm.kernel.v1.KernelService/GetStatus"
	cases := []struct {
		name   string
		cookie bool
		hdr    map[string]string
		host   string
	}{
		{"没有会话 Cookie", false, nil, ""},
		{"跨站 Origin", true, map[string]string{"Origin": "http://evil.example"}, ""},
		{"跨站 Sec-Fetch-Site", true, map[string]string{"Sec-Fetch-Site": "cross-site"}, ""},
		{"伪造 Host（DNS 重绑定）", true, nil, "rebind.example:80"},
	}
	for _, tc := range cases {
		c := netguard.NewHTTPClient()
		if tc.cookie {
			c.Jar = jar
		}
		req, err := http.NewRequestWithContext(rpcCtx(t), http.MethodPost, base+statusPath, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range tc.hdr {
			req.Header.Set(k, v)
		}
		if tc.host != "" {
			req.Host = tc.host
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_ = resp.Body.Close()
		c.CloseIdleConnections()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: 应返回 403，实际 %d", tc.name, resp.StatusCode)
		}
	}
}

func chanClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// get 发一次 GET（跟随重定向），响应体在测试结束时关闭。
func get(t *testing.T, c *http.Client, rawURL string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(rpcCtx(t), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET 失败: %v", err) // 不带 URL：入口 URL 含一次性钥匙
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}
