package guard

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

const (
	mEcho       = "/duohelm.echo.v1.EchoService/Echo"
	mEchoStream = "/duohelm.echo.v1.EchoService/EchoStream"
	mHealth     = "/duohelm.plugin.v1.PluginLifecycle/Health"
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

// openStore 在沙箱里打开一个真实的网关状态仓库。
func openStore(t *testing.T) (*state.Store, string) {
	t.Helper()
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "gw")
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st, dir
}

// failingStore 在 fail 为 true 时让 SaveConfig 失败，并记录成功写盘次数。
type failingStore struct {
	ConfigStore
	mu    sync.Mutex
	fail  bool
	saves int
}

func (f *failingStore) setFail(v bool) {
	f.mu.Lock()
	f.fail = v
	f.mu.Unlock()
}

func (f *failingStore) SaveConfig(c state.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("磁盘已满")
	}
	f.saves++
	return f.ConfigStore.SaveConfig(c)
}

func (f *failingStore) saveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saves
}

func newGuard(t *testing.T, st ConfigStore, clock *fakeClock) *Guard {
	t.Helper()
	g, err := New(st, clock)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// wantCode 断言 err 是指定 gRPC 状态码；wantMsg 非空时同时断言信息。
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
