package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// testToken 是测试用会话 Token；每个场景的 stdout / stderr / 错误信息都断言不含它。
var testToken = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x3c}, apistate.TokenBytes))

// testNow 是注入的“当前时间”；假内核的启动时刻据此偏移，使已运行时长是确定值。
var testNow = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

// fixedClock 是固定时间的假时钟，cli 只用 Now；NewTimer 不会被调用。
type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }
func (c fixedClock) NewTimer(time.Time) client.Timer {
	panic("cli 不应创建定时器")
}

// fakeKernel 是进程内假 KernelService：只监听 127.0.0.1，只实现 GetStatus，并记录收到的 DuoHelm-Client 与 Authorization 头。
type fakeKernel struct {
	kernelv1connect.UnimplementedKernelServiceHandler
	srv *httptest.Server

	mu      sync.Mutex
	clients []string
	auths   []string

	status    *kernelv1.GetStatusResponse
	statusErr error

	// 查询与插件操作（query_test.go 里的方法使用）；rpcErr 非 nil 时这些 RPC 都返回它。
	plugins []*kernelv1.PluginInfo
	tasks   []*kernelv1.TaskInfo
	runs    []*kernelv1.TaskRun
	audit   []*kernelv1.AuditRecord // 按 seq 升序存放
	verify  *kernelv1.VerifyAuditResponse
	rpcErr  error
	reqs    []proto.Message // 按到达顺序记录这些 RPC 收到的请求

	// 急停（halt_test.go）：Halt / Resume 返回的急停状态；事件流（events_test.go）：WatchEvents 的行为。
	haltResp *kernelv1.HaltState

	// 停机（shutdown_test.go）：Shutdown 的行为；nil 时返回空响应。
	onShutdown func(*kernelv1.ShutdownRequest) (*kernelv1.ShutdownResponse, error)

	// 网关（gateway_test.go）：ListGateways 的数据，PairGateway 返回的响应。
	gateways []*kernelv1.GatewayInfo
	pairResp *kernelv1.PairGatewayResponse

	// 自选名单（watchlist_test.go）：ListWatchlist 与 UpdateWatchlist 返回的响应。
	watchlist       *kernelv1.ListWatchlistResponse
	watchlistUpdate *kernelv1.UpdateWatchlistResponse
	watch           func(ctx context.Context, req *kernelv1.WatchEventsRequest, send func(*kernelv1.WatchEventsResponse) error) error
}

func startFakeKernel(t *testing.T) *fakeKernel {
	t.Helper()
	fk := &fakeKernel{status: &kernelv1.GetStatusResponse{
		KernelVersion: "1.2.3",
		ApiVersion:    1,
		StartedAtNs:   testNow.Add(-(26*time.Hour + 3*time.Minute + 4*time.Second)).UnixNano(),
		Halt:          &kernelv1.HaltState{},
		Plugins:       &kernelv1.PluginCounts{Active: 2, Off: 1},
		TaskCount:     3,
	}}
	_, h := kernelv1connect.NewKernelServiceHandler(fk)
	fk.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fk.mu.Lock()
		fk.clients = append(fk.clients, r.Header.Get("DuoHelm-Client"))
		fk.auths = append(fk.auths, r.Header.Get("Authorization"))
		fk.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(fk.srv.Close)
	return fk
}

func (f *fakeKernel) GetStatus(context.Context, *connect.Request[kernelv1.GetStatusRequest]) (*connect.Response[kernelv1.GetStatusResponse], error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return connect.NewResponse(f.status), nil
}

// writeState 把 addr 与 testToken 写成 dir 里的状态文件。
func writeState(t *testing.T, dir, addr string) {
	t.Helper()
	if err := apistate.Write(dir, apistate.State{Addr: addr, Token: testToken, PID: os.Getpid(), StartedAtNs: 1_700_000_000_000_000_000}); err != nil {
		t.Fatal(err)
	}
}

// stateDir 启动假内核并返回写好状态文件的数据目录。
func stateDir(t *testing.T) (string, *fakeKernel) {
	t.Helper()
	fk := startFakeKernel(t)
	dir := t.TempDir()
	writeState(t, dir, fk.srv.Listener.Addr().String())
	return dir, fk
}

// result 是一次 Execute 的全部可观察结果。
type result struct {
	stdout, stderr string
	err            error
	code           int
}

// exec 用固定时钟运行一次命令行，并断言 Token 没有出现在 stdout、stderr 与错误信息里。
func exec(t *testing.T, env Env, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	env.Stdout, env.Stderr = &stdout, &stderr
	if env.Version == "" {
		env.Version = "dev"
	}
	if env.Clock == nil {
		env.Clock = fixedClock{testNow}
	}
	err := Execute(context.Background(), args, env)
	r := result{stdout: stdout.String(), stderr: stderr.String(), err: err, code: ExitCode(err)}
	for name, s := range map[string]string{"stdout": r.stdout, "stderr": r.stderr, "error": errString(err)} {
		if bytes.Contains([]byte(s), []byte(testToken)) {
			t.Errorf("%v 的 %s 含 Token", args, name)
		}
	}
	return r
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var _ io.Writer = (*bytes.Buffer)(nil)
