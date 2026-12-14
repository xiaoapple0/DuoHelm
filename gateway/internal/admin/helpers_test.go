package admin

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/gateway/internal/auth"
	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/gateway/internal/server"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1/gatewayv1connect"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// fakeClock 是可手动推进的假时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// syncBuffer 是并发安全的日志缓冲。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// recIsolator 记录 Isolate 被调用的次数，并同时推进真实的 Safety（与 server.Server.Isolate 对 Safety 的效果一致）。
type recIsolator struct {
	safety *server.Safety
	calls  atomic.Int32
}

func (r *recIsolator) Isolate() {
	r.calls.Add(1)
	r.safety.Isolate()
}

// fixedPlugins 是固定返回（故意乱序）的插件列表。
type fixedPlugins []*gatewayv1.HostedPlugin

func (f fixedPlugins) Plugins() []*gatewayv1.HostedPlugin { return f }

// failPeers 让 ClearPeers 失败，其余委托给真实白名单。
type failPeers struct {
	inner Peers
	err   error
}

func (f failPeers) Peers() []state.PairedKernel { return f.inner.Peers() }

func (f failPeers) ClearPeers() (int, error) { return 0, f.err }

// failStore 可按开关让 SaveConfig 失败（错误里故意带路径，用来证明它不会回显给客户端）。
type failStore struct {
	guard.ConfigStore
	fail atomic.Bool
}

const secretPathErr = `写入 C:\secret-data-dir\guard.json 失败`

func (f *failStore) SaveConfig(c state.Config) error {
	if f.fail.Load() {
		return errors.New(secretPathErr)
	}
	return f.ConfigStore.SaveConfig(c)
}

// rig 是一套真实 state.Store + guard + Safety + 配对会话 + 管理服务的装置，时钟为假时钟。
type rig struct {
	t       *testing.T
	root    string // 沙箱根目录
	dir     string // 网关数据目录
	st      *state.Store
	g       *guard.Guard
	clk     *fakeClock
	safety  *server.Safety
	pairing *auth.Pairing
	id      state.Identity
	iso     *recIsolator
	logs    *syncBuffer
	srv     *Server
	hc      *http.Client
}

var testPlugins = fixedPlugins{
	{Name: "zeta", State: gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_FAILED},
	{Name: "sim-echo", PluginId: "com.duohelm.sim-echo", PluginVersion: "0.1.0", State: gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_ACTIVE},
}

// newRig 创建装置并启动管理服务；mutate 可在启动前改写 Options（注入失败的依赖等）。
func newRig(t *testing.T, mutate ...func(*Options)) *rig {
	t.Helper()
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "gw")
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	g, err := guard.New(st, clk)
	if err != nil {
		t.Fatal(err)
	}
	safety, err := server.New(server.Config{Guard: g, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.LoadOrCreateIdentity(state.DefaultCommonName, nil)
	if err != nil {
		t.Fatal(err)
	}
	pairing, err := auth.NewPairing(auth.PairingConfig{ServerFingerprint: id.Fingerprint, CACertPEM: id.CACertPEM, Peers: st, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, root: sb.Root, dir: dir, st: st, g: g, clk: clk, safety: safety, pairing: pairing, id: id,
		iso: &recIsolator{safety: safety}, logs: &syncBuffer{}}
	opts := Options{
		DataDir: dir, Pairing: pairing, Peers: st, Guard: g, Safety: safety, Plugins: testPlugins, Isolator: r.iso,
		GatewayID: id.GatewayID, ServerFingerprint: id.Fingerprint, ServerCertNotAfter: id.NotAfter,
		CrossMachineAddr: "0.0.0.0:7443", Version: "test", Clock: clk,
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	for _, m := range mutate {
		m(&opts)
	}
	srv, err := Serve(opts)
	if err != nil {
		t.Fatal(err)
	}
	r.srv = srv
	r.hc = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	t.Cleanup(func() {
		r.hc.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return r
}

func (r *rig) token() string { return r.srv.State().Token }
func (r *rig) base() string  { return "http://" + r.srv.Addr() }

// bearer 给每个请求加上正确的 Authorization 头。
func (r *rig) bearer() connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+r.token())
			return next(ctx, req)
		}
	})
}

// client 返回带正确 Token 的 Connect 客户端（二进制编码，HTTP/1.1）。
func (r *rig) client(opts ...connect.ClientOption) gatewayv1connect.GatewayAdminServiceClient {
	opts = append([]connect.ClientOption{connect.WithInterceptors(r.bearer())}, opts...)
	return gatewayv1connect.NewGatewayAdminServiceClient(r.hc, r.base(), opts...)
}

// rawClient 返回不带任何凭据的客户端。
func (r *rig) rawClient() gatewayv1connect.GatewayAdminServiceClient {
	return gatewayv1connect.NewGatewayAdminServiceClient(r.hc, r.base())
}

// do 发一个原始 HTTP 请求（Connect 一元 JSON 调用 GetGuard），headers 按原样设置；host 非空时覆盖 Host 头。
func (r *rig) do(headers http.Header, host string) (int, string) {
	r.t.Helper()
	req, err := http.NewRequest(http.MethodPost, r.base()+gatewayv1connect.GatewayAdminServiceGetGuardProcedure, strings.NewReader("{}"))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, vs := range headers {
		req.Header[k] = vs
	}
	if host != "" {
		req.Host = host
	}
	resp, err := r.hc.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (r *rig) authHeader() http.Header {
	return http.Header{"Authorization": {"Bearer " + r.token()}}
}

// addPeer 直接把一个内核写进白名单（等价于配对已完成）。
func (r *rig) addPeer(t *testing.T, fp, id string) {
	t.Helper()
	if err := r.st.AddPeer(state.PairedKernel{Fingerprint: fp, KernelID: id, PairedAtNs: 1_700_000_000_000_000_000}); err != nil {
		t.Fatal(err)
	}
}

const peerFP = "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"

// wantConnectErr 断言 err 是指定状态码的 Connect 错误并返回它（需要检查错误信息时使用）。
func wantConnectErr(t *testing.T, err error, code connect.Code) *connect.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("期望 %v，实际成功", code)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != code {
		t.Fatalf("err = %v，期望 Connect 状态码 %v", err, code)
	}
	return ce
}

// failReader 是总是失败的随机源。
type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, errors.New("随机源故障") }

func newTokenForTest(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func fmtAll(v any) string { return fmt.Sprintf("%v|%+v|%#v|%s", v, v, v, v) }

// newSandboxDir 返回沙箱里已存在的网关数据目录。
func newSandboxDir(t *testing.T) string {
	t.Helper()
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "gw")
	if _, err := state.Open(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// newRigErr 在已有数据目录 dir 上用最小依赖直接调用 Serve（不装配 rig），返回 Serve 的结果；成功时登记清理。
func newRigErr(t *testing.T, dir string, mutate func(*Options)) (*Server, error) {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	g, err := guard.New(st, clk)
	if err != nil {
		t.Fatal(err)
	}
	safety, err := server.New(server.Config{Guard: g, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.LoadOrCreateIdentity(state.DefaultCommonName, nil)
	if err != nil {
		t.Fatal(err)
	}
	pairing, err := auth.NewPairing(auth.PairingConfig{ServerFingerprint: id.Fingerprint, Peers: st, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		DataDir: dir, Pairing: pairing, Peers: st, Guard: g, Safety: safety, Plugins: testPlugins,
		Isolator: &recIsolator{safety: safety}, GatewayID: id.GatewayID, ServerFingerprint: id.Fingerprint,
		ServerCertNotAfter: id.NotAfter, Clock: clk,
	}
	mutate(&opts)
	srv, err := Serve(opts)
	if err == nil {
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	}
	return srv, err
}

// wantConnectCode 只断言状态码。
func wantConnectCode(t *testing.T, err error, code connect.Code) {
	t.Helper()
	_ = wantConnectErr(t, err, code)
}
