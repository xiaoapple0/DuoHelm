package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

func (f *fakeKernel) Shutdown(_ context.Context, r *connect.Request[kernelv1.ShutdownRequest]) (*connect.Response[kernelv1.ShutdownResponse], error) {
	f.mu.Lock()
	f.shutdownReq = r.Msg
	f.mu.Unlock()
	if f.shutdownErr != nil {
		return nil, f.shutdownErr
	}
	return connect.NewResponse(&kernelv1.ShutdownResponse{AlreadyInProgress: true}), nil
}

func TestRequestShutdownForwardsFields(t *testing.T) {
	c, fk := dialFake(t, false, Options{})
	sum := strings.Repeat("ab", 32)
	resp, err := c.RequestShutdown(context.Background(), ShutdownOptions{Reason: "更新", UpdateToVersion: "2.0.0", ArtifactSHA256: sum})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetAlreadyInProgress() {
		t.Error("响应应原样返回 already_in_progress")
	}
	fk.mu.Lock()
	got := fk.shutdownReq
	fk.mu.Unlock()
	if got.GetReason() != "更新" || got.GetUpdateToVersion() != "2.0.0" || got.GetArtifactSha256() != sum {
		t.Errorf("请求 = %v", got)
	}
	reqs := fk.Requests()
	last := reqs[len(reqs)-1]
	if last.Auth != "Bearer "+testToken || last.Client != TypeCLI {
		t.Errorf("Shutdown 应带 Token 与客户端类型: %+v", last)
	}
}

func TestRequestShutdownErrors(t *testing.T) {
	c, fk := dialFake(t, false, Options{})
	fk.shutdownErr = connect.NewError(connect.CodePermissionDenied, errors.New("拒绝"))
	if _, err := c.RequestShutdown(context.Background(), ShutdownOptions{}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("err = %v，期望 PermissionDenied", err)
	}
}

// waitStoppedAsync 在 goroutine 里运行 WaitStopped，结果经通道返回。
func waitStoppedAsync(t *testing.T, ctx context.Context, c *Client) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	ch := make(chan error, 1)
	done := make(chan struct{})
	go func() { defer close(done); ch <- c.WaitStopped(ctx) }()
	// 前置断言提前 Fatalf 时也要让 goroutine 在测试结束前退出：先取消 ctx 再等它返回。
	t.Cleanup(func() { cancel(); <-done })
	return ch
}

func mustPending(t *testing.T, ch <-chan error, what string) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("%s：WaitStopped 不应返回，实际 %v", what, err)
	case <-time.After(50 * time.Millisecond):
	}
}

func mustReturn(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s：WaitStopped 10 秒内没有返回", what)
		return nil
	}
}

// 完整流程：状态文件在 → 文件删了但端口仍开 → 端口关闭，三个阶段只有最后一个才算已退出。
func TestWaitStoppedRequiresFileGoneAndPortClosed(t *testing.T) {
	clk := newFakeClock()
	c, fk := dialFake(t, false, Options{Clock: clk})
	dir := filepath.Dir(c.StatePath())
	ch := waitStoppedAsync(t, context.Background(), c)

	clk.waitTimers(t, 1, 1)
	mustPending(t, ch, "状态文件仍在")

	if err := os.Remove(c.StatePath()); err != nil {
		t.Fatal(err)
	}
	clk.Advance(stopPollInterval)
	clk.waitTimers(t, 2, 1)
	mustPending(t, ch, "状态文件已删但端口仍在监听")

	fk.srv.Close() // 端口关闭
	clk.Advance(stopPollInterval)
	if err := mustReturn(t, ch, "端口关闭后"); err != nil {
		t.Fatalf("WaitStopped = %v", err)
	}
	if _, err := apistate.Read(dir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Fatalf("前置条件：状态文件应已不存在: %v", err)
	}
}

// 状态文件被另一个内核实例（不同 Token / 启动时刻）替换：我们连接的实例已退出，立即返回，不要求端口关闭。
func TestWaitStoppedAcceptsReplacedInstance(t *testing.T) {
	clk := newFakeClock()
	c, fk := dialFake(t, false, Options{Clock: clk})
	other := apistate.State{Addr: fk.srv.Listener.Addr().String(), Token: strings.Repeat("A", len(testToken)), PID: os.Getpid() + 1, StartedAtNs: 1_800_000_000_000_000_000}
	if err := apistate.Write(filepath.Dir(c.StatePath()), other); err != nil {
		t.Fatal(err)
	}
	if err := mustReturn(t, waitStoppedAsync(t, context.Background(), c), "状态文件已换成新实例"); err != nil {
		t.Fatalf("WaitStopped = %v", err)
	}
}

// 状态文件不可信（Fail-Closed）：不能当作“已退出”，等到 ctx 结束并在错误里写明原因。
func TestWaitStoppedInvalidStateFileIsNotStopped(t *testing.T) {
	clk := newFakeClock()
	c, _ := dialFake(t, false, Options{Clock: clk})
	if err := os.WriteFile(c.StatePath(), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := waitStoppedAsync(t, ctx, c)
	clk.waitTimers(t, 1, 1)
	cancel()
	err := mustReturn(t, ch, "状态文件无效")
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "读取失败") {
		t.Errorf("err = %v，期望包装 context.Canceled 且写明读取失败", err)
	}
}

// 超时的错误写明最后一次观察到的状态。
func TestWaitStoppedTimeoutReportsLastObservation(t *testing.T) {
	clk := newFakeClock()
	c, _ := dialFake(t, false, Options{Clock: clk})
	ctx, cancel := context.WithCancel(context.Background())
	ch := waitStoppedAsync(t, ctx, c)
	clk.waitTimers(t, 1, 1)
	cancel()
	err := mustReturn(t, ch, "取消")
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "仍然存在") {
		t.Errorf("err = %v", err)
	}
}

// Windows 对已关闭回环端口的 SYN 重试约 2 秒才返回“拒绝连接”：单次拨号上限短于它，
// WaitStopped 会因 DeadlineExceeded 把“已关闭”误判为“尚未确认”。口径与 desktop 的 DefaultProbeTimeout（5 秒）一致。
func TestStopDialTimeoutCoversWindowsRefusalDelay(t *testing.T) {
	if stopDialTimeout < 5*time.Second {
		t.Fatalf("stopDialTimeout = %v，不得短于 5s", stopDialTimeout)
	}
}
