package daemonctl

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 自重入 helper：测试二进制自己充当“duohelm 可执行文件”。Ensure 以 `<DaemonBin> daemon --data-dir <目录> <DaemonArgs…>`
// 拉起它；TestMain 看到环境变量 helperEnv 与第一个参数 daemon，就进入 helperMain 而不是运行测试。
// 全程离线：它只监听 127.0.0.1 随机端口。helper 与真实 daemon 的共同点只有：数据目录单实例锁（后到者退出）、
// 写 api.json、提供带 Bearer 鉴权的 GetStatus、收到停止信号后删除 api.json 并退出。

const helperEnv = "DAEMONCTL_TEST_HELPER"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "daemon" && os.Getenv(helperEnv) == "1" {
		os.Exit(helperMain(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// helper 在数据目录里留下的文件（测试据此断言“有没有进程被拉起”“还有谁活着”）。
const (
	startMarkerPrefix = "helper-start-" // 每个 helper 进程一启动就写，不论后来是否抢到锁
	aliveMarkerPrefix = "helper-alive-" // 抢到锁后写，退出前删
	sidMarkerPrefix   = "helper-sid-"   // POSIX：helper 自己的会话 ID
	lockFile          = "helper.lock"
	stopFile          = "helper.stop"
)

func helperMain(args []string) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	dir := fs.String("data-dir", "", "")
	mode := fs.String("helper-mode", "serve", "serve（正常）| hold（抢锁但不写 api.json）| exit1（立刻失败退出）| handoff（写好指向 handoff-addr 的 api.json 后失败退出）")
	handoffAddr := fs.String("handoff-addr", "", "handoff 模式写进 api.json 的地址（测试进程里的假内核）")
	if err := fs.Parse(args); err != nil || *dir == "" {
		return 2
	}
	pid := os.Getpid()
	if err := touch(filepath.Join(*dir, fmt.Sprintf("%s%d", startMarkerPrefix, pid))); err != nil {
		return 2
	}
	if *mode == "exit1" {
		return 1
	}
	if *mode == "handoff" {
		if err := apistate.Write(*dir, apistate.State{Addr: *handoffAddr, Token: testToken, PID: os.Getppid(), StartedAtNs: time.Now().UnixNano()}); err != nil {
			return 2
		}
		return 1
	}
	lock, err := os.OpenFile(filepath.Join(*dir, lockFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return apistate.ExitDataDirLocked // 数据目录已被另一个实例占用
	}
	_ = lock.Close()
	defer func() { _ = os.Remove(filepath.Join(*dir, lockFile)) }()

	if sid := sessionID(); sid != "" {
		if err := os.WriteFile(filepath.Join(*dir, fmt.Sprintf("%s%d", sidMarkerPrefix, pid)), []byte(sid), 0o600); err != nil {
			return 2
		}
	}
	alive := filepath.Join(*dir, fmt.Sprintf("%s%d", aliveMarkerPrefix, pid))
	if err := touch(alive); err != nil {
		return 2
	}
	defer func() { _ = os.Remove(alive) }()

	failsafe := time.After(2 * time.Minute) // 测试的清理出了问题时也不会无限存活
	stopped := func() <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			defer close(ch)
			for {
				if _, err := os.Lstat(filepath.Join(*dir, stopFile)); err == nil {
					return
				}
				select {
				case <-failsafe:
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		}()
		return ch
	}()

	if *mode == "hold" {
		<-stopped
		return 0
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 2
	}
	raw := make([]byte, apistate.TokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return 2
	}
	st := apistate.State{
		Addr: ln.Addr().String(), Token: base64.RawURLEncoding.EncodeToString(raw),
		PID: pid, StartedAtNs: time.Now().UnixNano(),
	}
	srv := &http.Server{Handler: bearerGuard(st.Token, helperKernel{})}
	go func() { _ = srv.Serve(ln) }()
	if err := apistate.Write(*dir, st); err != nil {
		_ = srv.Close()
		return 2
	}
	<-stopped
	_ = srv.Close()
	_ = apistate.Remove(*dir, st)
	return 0
}

func touch(p string) error { return os.WriteFile(p, nil, 0o600) }

// helperKernel 只实现 GetStatus，其余方法由 Unimplemented 兜底。
type helperKernel struct {
	kernelv1connect.UnimplementedKernelServiceHandler
}

func (helperKernel) GetStatus(context.Context, *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	return connect.NewResponse(&kernelv1.GetStatusResponse{KernelVersion: "daemonctl-helper", ApiVersion: 1}), nil
}

// bearerGuard 用 Bearer Token 保护 Connect 处理器；不匹配返回 401。
func bearerGuard(token string, h kernelv1connect.KernelServiceHandler) http.Handler {
	_, next := kernelv1connect.NewKernelServiceHandler(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- 测试侧工具 ----

// helperEnvSet 让测试拉起的 daemonctl 子进程进入 helper 模式（子进程继承测试进程的环境）。
func helperEnvSet(t *testing.T) {
	t.Helper()
	t.Setenv(helperEnv, "1")
}

// launchRegistry 记录 Ensure 经 Options.onLaunch 登记的所有已拉起子进程（pid 与退出信号）。
// 清理以它为准而不是以 helper 自己写的标记文件为准：标记文件在子进程冷启动慢于测试时根本还没出现，
// 且 helper 的 defer 先删标记再退出进程，看到标记消失不等于进程已被回收。
type launchRegistry struct {
	mu    sync.Mutex
	procs []launchedProc
}

type launchedProc struct {
	pid  int
	done <-chan struct{}
}

func (r *launchRegistry) add(pid int, done <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.procs = append(r.procs, launchedProc{pid, done})
}

func (r *launchRegistry) snapshot() []launchedProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]launchedProc(nil), r.procs...)
}

// waitAll 等所有已登记的子进程退出并被回收；到 timeout 仍未退出的强杀并再等 killWait。
// killed 是被强杀的 pid，leaked 是强杀后仍没被回收的 pid。
func (r *launchRegistry) waitAll(timeout, killWait time.Duration) (killed, leaked []int) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	procs := r.snapshot()
	for i, p := range procs {
		select {
		case <-p.done:
			continue
		case <-deadline.C:
		}
		for _, q := range procs[i:] {
			select {
			case <-q.done:
			default:
				killed = append(killed, q.pid)
				if proc, err := os.FindProcess(q.pid); err == nil {
					_ = proc.Kill()
				}
			}
		}
		wait := time.NewTimer(killWait)
		defer wait.Stop()
		for _, q := range procs[i:] {
			select {
			case <-q.done:
			case <-wait.C:
				leaked = append(leaked, q.pid)
			}
		}
		break
	}
	return killed, leaked
}

var (
	registriesMu sync.Mutex
	registries   = map[string]*launchRegistry{} // 数据目录 -> 登记表
)

func registryFor(dir string) *launchRegistry {
	registriesMu.Lock()
	defer registriesMu.Unlock()
	r, ok := registries[dir]
	if !ok {
		r = &launchRegistry{}
		registries[dir] = r
	}
	return r
}

// stopHelpersOnCleanup 在测试结束前通知本目录里所有 helper 退出，并等 Ensure 登记过的每个子进程都真的退出并被回收；
// 超时则强杀并让测试失败。必须在创建数据目录（t.TempDir / testsandbox）之后调用：Cleanup 后进先出，这样它先于目录删除运行。
// 数据目录的 Options 必须经 testOptions 取得（它把 onLaunch 接到本目录的登记表）。
func stopHelpersOnCleanup(t *testing.T, dir string) {
	t.Helper()
	reg := registryFor(dir)
	t.Cleanup(func() {
		_ = touch(filepath.Join(dir, stopFile))
		killed, leaked := reg.waitAll(15*time.Second, 5*time.Second)
		if len(killed) > 0 {
			t.Errorf("helper 进程 %v 在停止信号后 15 秒内没有退出，已强杀", killed)
		}
		if len(leaked) > 0 {
			t.Errorf("helper 进程 %v 强杀后 5 秒内仍未被回收", leaked)
		}
		registriesMu.Lock()
		delete(registries, dir)
		registriesMu.Unlock()
	})
}

func aliveHelperPIDs(dir string) []int {
	var pids []int
	for _, name := range markerNames(dir, aliveMarkerPrefix) {
		var pid int
		if _, err := fmt.Sscanf(strings.TrimPrefix(name, aliveMarkerPrefix), "%d", &pid); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// markerNames 返回数据目录里以 prefix 开头的文件名。
func markerNames(dir, prefix string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// testToken 是假内核使用的会话 Token（32 字节的 Base64URL 无填充编码），用于断言它不出现在错误信息里。
var testToken = base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

// fakeKernel 是进程内假内核：监听 127.0.0.1，按 mode 响应 GetStatus，并记录请求头。
type fakeKernel struct {
	kernelv1connect.UnimplementedKernelServiceHandler
	srv  *http.Server
	addr string

	mu      sync.Mutex
	mode    string // ok | hang | http500 | http503 | unauth | garbage200
	headers []http.Header
}

func startFakeKernel(t *testing.T, mode string) *fakeKernel {
	t.Helper()
	fk := &fakeKernel{mode: mode}
	_, connectHandler := kernelv1connect.NewKernelServiceHandler(fk)
	fk.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fk.mu.Lock()
		fk.headers = append(fk.headers, r.Header.Clone())
		m := fk.mode
		fk.mu.Unlock()
		switch m {
		case "hang":
			<-r.Context().Done()
		case "http500":
			w.WriteHeader(http.StatusInternalServerError)
		case "http503":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "unauth":
			w.WriteHeader(http.StatusUnauthorized)
		case "garbage200":
			w.Header().Set("Content-Type", "application/proto")
			_, _ = w.Write([]byte("这不是 protobuf"))
		default:
			if r.Header.Get("Authorization") != "Bearer "+testToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			connectHandler.ServeHTTP(w, r)
		}
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fk.addr = ln.Addr().String()
	go func() { _ = fk.srv.Serve(ln) }()
	t.Cleanup(func() { _ = fk.srv.Close() })
	return fk
}

func (*fakeKernel) GetStatus(context.Context, *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	return connect.NewResponse(&kernelv1.GetStatusResponse{KernelVersion: "fake", ApiVersion: 1}), nil
}

func (f *fakeKernel) requests() []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]http.Header(nil), f.headers...)
}

// closedAddr 返回一个刚刚还在监听、现在没有任何进程监听的回环地址（连接会被拒绝）。
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// writeState 把 addr 与 token 写成 dir 里合法的状态文件。
func writeState(t *testing.T, dir, addr, token string, pid int) apistate.State {
	t.Helper()
	st := apistate.State{Addr: addr, Token: token, PID: pid, StartedAtNs: time.Now().UnixNano()}
	if err := apistate.Write(dir, st); err != nil {
		t.Fatal(err)
	}
	return st
}
