package server

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

const (
	mEcho       = "/duohelm.echo.v1.EchoService/Echo"
	mEchoStream = "/duohelm.echo.v1.EchoService/EchoStream"
	mHealth     = "/duohelm.plugin.v1.PluginLifecycle/Health"

	msgIsolated = "gateway: 处于失联保护，拒绝新调用"
	msgHalted   = "gateway: 内核处于急停状态"
	msgDisabled = "gateway: 本地已禁止执行"
)

// fakeClock 是可手动推进（含回拨）的假时钟，没有单调时间读数。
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

// rig 是一套真实 state.Store + guard + Safety 的测试装置，时钟为假时钟。
type rig struct {
	st    *state.Store
	guard *guard.Guard
	clock *fakeClock
	s     *Safety
}

func newRig(t *testing.T, mutate ...func(*Config)) *rig {
	t.Helper()
	sb := testsandbox.New(t)
	st, err := state.Open(filepath.Join(sb.Root, "gw"))
	if err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	g, err := guard.New(st, clk)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Guard: g, Clock: clk}
	for _, m := range mutate {
		m(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &rig{st: st, guard: g, clock: clk, s: s}
}

// online 建立心跳流并完成同步，返回流标识。
func (r *rig) online(t *testing.T) Stream {
	t.Helper()
	st := r.s.OpenHeartbeat()
	if _, err := r.s.Sync(false); err != nil {
		t.Fatal(err)
	}
	return st
}

// wantCode 断言 err 的 gRPC 状态码；wantMsg 非空时同时断言信息。
func wantCode(t *testing.T, err error, code codes.Code, wantMsg string) {
	t.Helper()
	if code == codes.OK {
		if err != nil {
			t.Fatalf("期望放行，得到 %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("期望 %v，实际放行", code)
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != code {
		t.Fatalf("状态码 = %v (%v)，期望 %v", st.Code(), err, code)
	}
	if wantMsg != "" && st.Message() != wantMsg {
		t.Fatalf("信息 = %q，期望 %q", st.Message(), wantMsg)
	}
}

func (r *rig) wantIsolated(t *testing.T, want bool) {
	t.Helper()
	if got := r.s.Snapshot().Isolated; got != want {
		t.Fatalf("Isolated = %v，期望 %v", got, want)
	}
	if want {
		wantCode(t, r.s.Admit(mEcho), codes.Unavailable, msgIsolated)
	} else {
		wantCode(t, r.s.Admit(mEcho), codes.OK, "")
	}
}
