package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	tea "github.com/charmbracelet/bubbletea"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// program 是一个跑在注入输入输出上的 TUI 程序：不需要 TTY。
type program struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *syncBuf
	done chan error
	ctx  context.Context
}

func startProgram(t *testing.T, opts client.Options, after func(time.Duration, tea.Msg) tea.Cmd) *program {
	t.Helper()
	in, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = in.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	p := &program{t: t, in: inW, out: &syncBuf{}, done: make(chan error, 1), ctx: ctx}
	go func() {
		p.done <- run(ctx, opts, after, tea.WithInput(in), tea.WithOutput(p.out), tea.WithoutSignalHandler())
	}()
	return p
}

func (p *program) press(keys string) {
	p.t.Helper()
	if _, err := p.in.Write([]byte(keys)); err != nil {
		p.t.Fatal(err)
	}
}

// waitCh 等待 ch 收到值；程序提前结束或超时都算失败。
func (p *program) waitCh(ch <-chan struct{}, what string) {
	p.t.Helper()
	select {
	case <-ch:
	case err := <-p.done:
		p.t.Fatalf("%s前程序已结束: %v", what, err)
	case <-time.After(15 * time.Second):
		p.t.Fatalf("等待%s超时", what)
	}
}

// waitCount 等待输出里 sub 的出现次数达到 n（Bubble Tea 只重绘变化的行，所以“消失”要靠“再次出现”的次数判断）。
func (p *program) waitCount(sub string, n int) {
	p.t.Helper()
	for p.out.Count(sub) < n {
		select {
		case err := <-p.done:
			p.t.Fatalf("等待 %q 出现 %d 次时程序已结束: %v", sub, n, err)
		case <-time.After(5 * time.Millisecond):
		case <-p.ctx.Done():
			p.t.Fatalf("等待 %q 出现 %d 次超时", sub, n)
		}
	}
}

func (p *program) quit() {
	p.t.Helper()
	p.press("q")
	select {
	case err := <-p.done:
		if err != nil {
			p.t.Fatalf("Run = %v，期望 nil", err)
		}
	case <-time.After(15 * time.Second):
		p.t.Fatal("按 q 后程序没有退出")
	}
}

// TestRunHaltAndResumeEndToEnd 真实程序循环 + 真实 kernel/client + 假内核：H 立即急停（状态栏出现固定文字），
// R 弹出确认、再按 y 才解除，全程没有定时轮询。
// 假内核不发布 HaltChanged 事件、并推迟 RPC 响应：界面只能经响应得知结果，所以“状态栏出现 HALTED”一定发生在 haltBusy 清除之后。
// 否则事件与快照刷新可能先于响应把状态栏刷成 HALTED，此时按 R 会被正确地拒绝（“急停请求尚未完成”），测试在 CI 上就会随调度时序间歇性超时。
// 事件驱动的界面更新由 TestRunEventsDriveRefreshWithoutPolling 覆盖。
func TestRunHaltAndResumeEndToEnd(t *testing.T) {
	testsandbox.New(t)
	fk, dir := startKernel(t)
	fk.noHaltEvents = true
	fk.haltDelay = 300 * time.Millisecond // 注入延迟，把“响应晚到”固定为确定性时序而不是碰运气
	p := startProgram(t, client.Options{DataDir: dir}, noRetry)
	p.waitCh(fk.listed, "启动快照")
	p.waitCh(fk.watchEntered, "订阅事件流")
	p.waitCount("alpha", 1)

	p.press("H")
	p.waitCount(haltedText, 1)
	if got := fk.callCount("Halt"); got != 1 {
		t.Fatalf("Halt 调用 %d 次，期望 1", got)
	}
	// 解除：先确认提示，在按 y 之前内核没有收到 Resume。
	before := p.out.Count("未急停")
	p.press("R")
	p.waitCount("确认解除急停？按 y 确认", 1)
	if fk.callCount("Resume") != 0 {
		t.Fatal("确认之前不得调用 Resume")
	}
	p.press("y")
	p.waitCount("未急停", before+1)
	if got := fk.callCount("Resume"); got != 1 {
		t.Errorf("Resume 调用 %d 次，期望 1", got)
	}
	p.quit()
	fk.mu.Lock()
	defer fk.mu.Unlock()
	if len(fk.clients) != 1 || !fk.clients["tui"] {
		t.Errorf("客户端类型 = %v，期望只有 tui", fk.clients)
	}
	if n := slices.Index(fk.calls, "Halt"); n < 0 || slices.Index(fk.calls, "WatchEvents") > n {
		t.Errorf("RPC 顺序 = %v，事件流应在急停之前已订阅", fk.calls)
	}
}

// TestRunEventsDriveRefreshWithoutPolling 别的客户端触发的 HaltChanged 事件直接推到界面。
func TestRunEventsDriveRefreshWithoutPolling(t *testing.T) {
	testsandbox.New(t)
	fk, dir := startKernel(t)
	p := startProgram(t, client.Options{DataDir: dir}, noRetry)
	p.waitCh(fk.listed, "启动快照")
	p.waitCh(fk.watchEntered, "订阅事件流")
	p.waitCount("alpha", 1)
	fk.mu.Lock()
	fk.halted, fk.haltReason = true, "别处急停"
	fk.mu.Unlock()
	fk.publish(&kernelv1.Event{Topic: "kernel.halt", Payload: &kernelv1.Event_HaltChanged{HaltChanged: &kernelv1.HaltChanged{
		Halt: &kernelv1.HaltState{Halted: true, Reason: "别处急停", ByClient: "cli"}}}})
	p.waitCount("急停原因: 别处急停", 1)
	p.quit()
	if n := fk.callCount("GetStatus"); n < 2 {
		t.Errorf("事件之后应重取快照核对，GetStatus 调用 %d 次", n)
	}
}

// TestRunReconnectsToRestartedKernel 内核停机后重启（新地址、新 Token）：流中断 → 正在重连（1s、2s 退避）→
// 重新读取状态文件拨号 → 先取快照再重新订阅；全程不退出程序。
func TestRunReconnectsToRestartedKernel(t *testing.T) {
	testsandbox.New(t)
	fkA, dir := startKernel(t)
	delays := make(chan time.Duration, 16)
	gate := make(chan struct{})
	var ctxMu sync.Mutex
	var pctx context.Context
	after := func(d time.Duration, msg tea.Msg) tea.Cmd {
		delays <- d
		return func() tea.Msg {
			ctxMu.Lock()
			c := pctx
			ctxMu.Unlock()
			var done <-chan struct{} // pctx 尚未赋值（极早触发的重连）时为 nil channel，只等 gate
			if c != nil {
				done = c.Done()
			}
			select {
			case <-gate:
				return msg
			case <-done:
				return nil
			}
		}
	}
	p := startProgram(t, client.Options{DataDir: dir}, after)
	ctxMu.Lock()
	pctx = p.ctx
	ctxMu.Unlock()
	p.waitCh(fkA.listed, "启动快照")
	p.waitCh(fkA.watchEntered, "订阅事件流")
	p.waitCount("alpha", 1)

	// 内核停机：事件流中断，界面进入“正在重连”，数据仍在。
	fkA.srv.CloseClientConnections()
	fkA.srv.Close()
	p.waitCount("正在重连", 1)
	if d := <-delays; d != time.Second {
		t.Fatalf("第一次退避 = %v，期望 1s", d)
	}
	// 内核还没起来：重试失败，退避翻倍，状态文件仍指向已死的地址。
	gate <- struct{}{}
	if d := <-delays; d != 2*time.Second {
		t.Fatalf("第二次退避 = %v，期望 2s", d)
	}
	// 内核重启：新地址、新 Token 写进同一个状态文件。
	token2 := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x6b}, apistate.TokenBytes))
	fkB := startKernelAt(t, dir, token2)
	gate <- struct{}{}
	p.waitCh(fkB.listed, "新内核的快照")
	p.waitCh(fkB.watchEntered, "新内核的事件流订阅")
	p.quit()

	fkB.mu.Lock()
	defer fkB.mu.Unlock()
	if len(fkB.auths) != 1 || !fkB.auths["Bearer "+token2] {
		t.Errorf("重连应使用状态文件里的新 Token: %v", fkB.auths)
	}
	if want := []string{"GetStatus", "ListPlugins", "WatchEvents"}; !slices.Equal(fkB.calls[:3], want) {
		t.Errorf("新内核收到的前三个调用 = %v，期望先快照再订阅 %v", fkB.calls, want)
	}
	if len(fkB.clients) != 1 || !fkB.clients["tui"] {
		t.Errorf("客户端类型 = %v", fkB.clients)
	}
}

// testClock 是 kernel/client 看门狗用的假时钟：只在 Advance 时前进，到点的定时器随之触发。
type testClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*testTimer
	created chan struct{} // 每创建一个定时器送一个值
}

type testTimer struct {
	clock   *testClock
	c       chan time.Time
	at      time.Time
	stopped bool // 受 clock.mu 保护
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) NewTimer(at time.Time) client.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &testTimer{clock: c, c: make(chan time.Time, 1), at: at}
	c.timers = append(c.timers, tm)
	if !at.After(c.now) {
		tm.c <- c.now
	}
	select {
	case c.created <- struct{}{}:
	default:
	}
	return tm
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, tm := range c.timers {
		if !tm.stopped && !tm.at.After(c.now) {
			tm.stopped = true // 到点后只触发一次
			tm.c <- c.now
		}
	}
}

func (t *testTimer) C() <-chan time.Time { return t.c }
func (t *testTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

// TestRunWatchdogTimeoutReconnects 看门狗超时 → 重连：内核接受了事件流但 90 秒（假时钟）没有任何消息，
// kernel/client 报 ErrStreamIdle，TUI 进入“正在重连”，重试时先取快照再重新订阅。
func TestRunWatchdogTimeoutReconnects(t *testing.T) {
	testsandbox.New(t)
	fk, dir := startKernel(t)
	var first sync.Once
	fk.mu.Lock()
	fk.watchHook = func(ctx context.Context, stream *connect.ServerStream[kernelv1.WatchEventsResponse]) error {
		hang := false
		first.Do(func() { hang = true })
		if !hang {
			return fk.defaultWatch(ctx, stream)
		}
		<-ctx.Done() // 第一次订阅：什么都不发（连响应头都没有），模拟半开的死连接
		return nil
	}
	fk.mu.Unlock()
	tc := &testClock{now: testNow, created: make(chan struct{}, 16)}
	gate := make(chan struct{})
	stop := make(chan struct{}) // 测试结束时关闭，让还在等 gate 的退避命令退出，不靠挂钟超时
	t.Cleanup(func() { close(stop) })
	after := func(_ time.Duration, msg tea.Msg) tea.Cmd {
		return func() tea.Msg {
			select {
			case <-gate:
				return msg
			case <-stop:
				return nil
			}
		}
	}
	p := startProgram(t, client.Options{DataDir: dir, Clock: tc}, after)
	p.waitCh(fk.listed, "启动快照")
	p.waitCh(fk.watchEntered, "第一次订阅")
	p.waitCh(tc.created, "看门狗定时器")

	tc.Advance(client.StreamIdleTimeout)
	p.waitCount("正在重连", 1)
	p.waitCount("看门狗超时", 1)
	gate <- struct{}{}
	p.waitCh(fk.watchEntered, "重连后的订阅")
	p.quit()

	fk.mu.Lock()
	defer fk.mu.Unlock()
	want := []string{"GetStatus", "ListPlugins", "WatchEvents", "GetStatus", "ListPlugins", "WatchEvents"}
	if !slices.Equal(fk.calls, want) {
		t.Errorf("RPC 顺序 = %v，期望 %v（重连先取快照、再重新订阅）", fk.calls, want)
	}
}
