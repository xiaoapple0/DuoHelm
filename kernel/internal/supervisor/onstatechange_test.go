package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// 这些测试覆盖 Options.OnStateChange：状态转换触发、不持有内部锁、回调 panic 隔离、
// 损坏清单时 pluginID 为空串且 to = failed。全部用 TestHelperProcess 模拟插件，离线运行。

type stateEvent struct {
	pluginID string
	from, to State
	reason   string
}

// stateRecorder 记录回调收到的事件。回调来自运行协程与调用 Start / Stop / Pause 的协程，所以要加锁。
type stateRecorder struct {
	mu  sync.Mutex
	evs []stateEvent
}

func (r *stateRecorder) record(pluginID string, from, to State, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, stateEvent{pluginID, from, to, reason})
}

func (r *stateRecorder) events() []stateEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stateEvent(nil), r.evs...)
}

// waitEvents 等到至少收到 n 个事件：运行协程触发的回调在 WaitFor 被唤醒之后才执行（回调在 mu 之外调用），
// 所以看到状态变化不等于已收到对应事件。
func (r *stateRecorder) waitEvents(t *testing.T, n int) []stateEvent {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if evs := r.events(); len(evs) >= n {
			return evs
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("30s 内只收到 %d 个事件，期望至少 %d：%+v", len(r.events()), n, r.events())
	return nil
}

func transitions(evs []stateEvent) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = string(e.from) + "->" + string(e.to)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// assertChain 断言事件构成连续的状态链：第一个 from 是 off，每个 from 等于上一个 to，且没有“同状态”事件。
func assertChain(t *testing.T, evs []stateEvent) {
	t.Helper()
	prev := StateOff
	for i, e := range evs {
		if e.from == e.to {
			t.Errorf("第 %d 个事件 %s->%s 不是状态变化：%+v", i, e.from, e.to, evs)
		}
		if e.from != prev {
			t.Errorf("第 %d 个事件的 from = %s，期望等于上一个事件的 to = %s：%+v", i, e.from, prev, evs)
		}
		prev = e.to
	}
}

func TestOnStateChangeReportsLifecycleTransitions(t *testing.T) {
	f := newFixture(t, "")
	rec := &stateRecorder{}
	o := f.opts(modeOK)
	o.OnStateChange = rec.record
	s := f.newSupervisor(o)

	mustStart(t, s)
	f.waitState(s, StateActive)
	rec.waitEvents(t, 2)
	if err := s.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	mustStart(t, s)
	f.waitState(s, StateActive)
	rec.waitEvents(t, 5)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	evs := rec.events()
	want := []string{
		"off->starting", "starting->active", "active->paused", "paused->starting", "starting->active", "active->off",
	}
	if got := transitions(evs); !equalStrings(got, want) {
		t.Fatalf("转换序列 = %v，期望 %v", got, want)
	}
	assertChain(t, evs)
	for i, e := range evs {
		if e.pluginID != testPluginID {
			t.Errorf("第 %d 个事件的 pluginID = %q，期望 %q", i, e.pluginID, testPluginID)
		}
		if e.reason == "" {
			t.Errorf("第 %d 个事件（%s->%s）的 reason 为空", i, e.from, e.to)
		}
	}
	if evs[2].reason != "用户暂停" || evs[5].reason != "已停用" {
		t.Errorf("Pause / Stop 的 reason = %q / %q，期望 用户暂停 / 已停用", evs[2].reason, evs[5].reason)
	}
}

// 运行期崩溃后重启：退避中的 starting -> starting、LauncherPID 更新等同状态内的字段变化不触发回调，
// 且事件构成连续的链（回调串行、顺序与状态变化一致）。
func TestOnStateChangeSkipsSameStateUpdatesAndKeepsChain(t *testing.T) {
	f := newFixture(t, "")
	rec := &stateRecorder{}
	o := f.opts(modeCrashWhenLive, modeOK)
	o.OnStateChange = rec.record
	s := f.newSupervisor(o)

	mustStart(t, s)
	f.waitWithin(s, 30*time.Second, "第 2 次拉起 active", func(st Status) bool { return st.State == StateActive && st.Launches == 2 })
	rec.waitEvents(t, 4)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	evs := rec.events()
	want := []string{
		"off->starting", "starting->active", "active->starting", "starting->active", "active->off",
	}
	if got := transitions(evs); !equalStrings(got, want) {
		t.Fatalf("转换序列 = %v，期望 %v（退避中的 starting 不应再触发事件）", got, want)
	}
	assertChain(t, evs)
}

// 回调被调用时不持有 mu：回调里（在另一个协程里）调用 Status / WaitFor 必须能及时返回。
// 用带超时的协程而不是直接调用，这样违反约定时测试以断言失败收场，而不是死锁到 go test 超时。
func TestOnStateChangeIsCalledWithoutHoldingStateLock(t *testing.T) {
	f := newFixture(t, "")
	var sup atomic.Pointer[Supervisor]
	var calls, blocked atomic.Int32
	o := f.opts(modeOK)
	o.OnStateChange = func(_ string, _, to State, _ string) {
		calls.Add(1)
		done := make(chan struct{})
		go func() {
			sup.Load().Status()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// WaitFor 同样取 mu：谓词恒真，立即返回。
			if _, err := sup.Load().WaitFor(ctx, func(Status) bool { return true }); err != nil {
				return
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			blocked.Add(1)
			t.Errorf("回调（to=%s）里调用 Status / WaitFor 阻塞超过 5s：回调被调用时仍持有内部锁", to)
		}
	}
	s := f.newSupervisor(o)
	sup.Store(s)

	mustStart(t, s)
	f.waitState(s, StateActive)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if calls.Load() < 3 {
		t.Errorf("回调只被调用了 %d 次，期望至少 3 次（starting / active / off）", calls.Load())
	}
	if blocked.Load() != 0 {
		t.Errorf("有 %d 次回调被内部锁阻塞", blocked.Load())
	}
}

// 回调 panic 不得影响托管：握手成功转 active（运行协程里触发）、Start 与 Stop（调用方协程里触发）都照常完成。
func TestOnStateChangePanicDoesNotAffectSupervision(t *testing.T) {
	t.Run("每次状态变化都 panic，插件仍能 active 并正常停用", func(t *testing.T) {
		f := newFixture(t, "")
		var calls atomic.Int32
		o := f.opts(modeOK)
		o.OnStateChange = func(_ string, from, to State, _ string) {
			calls.Add(1)
			panic("订阅者炸了 " + string(from) + "->" + string(to))
		}
		s := f.newSupervisor(o)

		if err := s.Start(); err != nil {
			t.Fatalf("回调在 Start 路径 panic 不应让 Start 失败：%v", err)
		}
		st := f.waitState(s, StateActive)
		if st.Launches != 1 || st.ConsecutiveFailures != 0 {
			t.Errorf("回调 panic 不应造成重启或失败计数：%+v", st)
		}
		if err := s.Stop(); err != nil {
			t.Fatalf("回调在 Stop 路径 panic 不应让 Stop 失败：%v", err)
		}
		if st := s.Status(); st.State != StateOff {
			t.Errorf("Stop 后状态 = %s，期望 off", st.State)
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("回调被调用 %d 次，期望 3 次（off->starting、starting->active、active->off）", got)
		}
		if n := strings.Count(f.logs.String(), "OnStateChange 回调 panic"); n != 3 {
			t.Errorf("日志里的回调 panic 记录 = %d 条，期望 3 条：\n%s", n, f.logs.String())
		}
	})

	t.Run("转 failed 的回调 panic 不影响永久错误处理", func(t *testing.T) {
		f := newFixture(t, "")
		o := f.opts(modeBadID)
		o.OnStateChange = func(_ string, _, to State, _ string) {
			if to == StateFailed {
				panic("failed 订阅者炸了")
			}
		}
		s := f.newSupervisor(o)
		mustStart(t, s)
		f.waitState(s, StateFailed)
		// 没有 recover 时 panic 会逃逸到运行协程，被 loop 的恢复路径兜底成 failed（终态相同）：
		// 所以不能只看终态，要等 notify 的 recover 写出日志，并确认原因没有被改写成“内部错误”。
		deadline := time.Now().Add(30 * time.Second)
		for !strings.Contains(f.logs.String(), "OnStateChange 回调 panic") {
			if time.Now().After(deadline) {
				t.Fatalf("30s 内没有看到回调 panic 被捕获的日志：\n%s", f.logs.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
		st := s.Status()
		if !strings.Contains(st.Reason, "plugin_id") || strings.Contains(st.Reason, "内部错误") {
			t.Errorf("原因 = %q，期望保留握手 plugin_id 不符的永久错误原因，而不是 supervisor 内部错误", st.Reason)
		}
		if st.Launches != 1 {
			t.Errorf("永久错误不重试，Launches = %d，期望 1", st.Launches)
		}
		if err := s.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})

	t.Run("运行协程内部 panic 转 failed 时回调再 panic，进程不崩溃", func(t *testing.T) {
		f := newFixture(t, "")
		rec := &stateRecorder{}
		o := f.opts(modeOK)
		o.CommandBuilder = func(LaunchSpec) (*exec.Cmd, error) { panic("构造器炸了") }
		o.OnStateChange = func(id string, from, to State, reason string) {
			rec.record(id, from, to, reason)
			if to == StateFailed {
				panic("failed 订阅者炸了")
			}
		}
		s := f.newSupervisor(o)
		mustStart(t, s)
		st := f.waitState(s, StateFailed)
		if !strings.Contains(st.Reason, "内部错误") {
			t.Errorf("原因 = %q，期望含“内部错误”", st.Reason)
		}
		evs := rec.waitEvents(t, 2)
		if got := transitions(evs); !equalStrings(got, []string{"off->starting", "starting->failed"}) {
			t.Errorf("转换序列 = %v", got)
		}
		if err := s.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
}

// 清单读取 / 解析失败时没有插件 ID：pluginID 为空串、to = failed；其他静态判定失败（清单已读出）带着 ID。
func TestOnStateChangeBrokenManifestHasEmptyPluginID(t *testing.T) {
	t.Run("清单损坏", func(t *testing.T) {
		f := newFixture(t, "this is = not [valid toml")
		rec := &stateRecorder{}
		o := f.opts(modeOK)
		o.OnStateChange = rec.record
		s := f.newSupervisor(o)
		if err := s.Start(); err == nil {
			t.Fatal("坏清单应启动失败")
		}
		evs := rec.events() // Start 同步触发，已经收到
		if len(evs) != 1 {
			t.Fatalf("期望恰好 1 个事件，实际 %+v", evs)
		}
		e := evs[0]
		if e.pluginID != "" || e.from != StateOff || e.to != StateFailed || !strings.Contains(e.reason, "读取清单") {
			t.Errorf("事件 = %+v，期望 pluginID 为空串、off->failed、reason 含“读取清单”", e)
		}
	})
	t.Run("清单修复后再 Start：重新拿到插件 ID", func(t *testing.T) {
		f := newFixture(t, "broken [")
		rec := &stateRecorder{}
		o := f.opts(modeOK)
		o.OnStateChange = rec.record
		s := f.newSupervisor(o)
		if err := s.Start(); err == nil {
			t.Fatal("坏清单应启动失败")
		}
		if err := os.WriteFile(filepath.Join(f.dir, manifest.FileName), []byte(fixtureManifest), 0o600); err != nil {
			t.Fatal(err)
		}
		mustStart(t, s)
		f.waitState(s, StateActive)
		evs := rec.waitEvents(t, 3)
		if got := transitions(evs); !equalStrings(got, []string{"off->failed", "failed->starting", "starting->active"}) {
			t.Fatalf("转换序列 = %v", got)
		}
		if evs[0].pluginID != "" || evs[1].pluginID != testPluginID || evs[2].pluginID != testPluginID {
			t.Errorf("pluginID 序列 = %q / %q / %q，期望 空串 / %s / %s", evs[0].pluginID, evs[1].pluginID, evs[2].pluginID, testPluginID, testPluginID)
		}
	})
	t.Run("平台不兼容：清单已读出，pluginID 非空", func(t *testing.T) {
		f := newFixture(t, strings.Replace(fixtureManifest, `native = ["windows", "macos", "linux"]`, `native = ["linux"]`, 1))
		rec := &stateRecorder{}
		o := f.opts(modeOK)
		o.GOOS = "windows"
		o.OnStateChange = rec.record
		s := f.newSupervisor(o)
		if err := s.Start(); err == nil {
			t.Fatal("平台不兼容应启动失败")
		}
		evs := rec.events()
		if len(evs) != 1 || evs[0].pluginID != testPluginID || evs[0].to != StateIncompatible {
			t.Errorf("事件 = %+v，期望 1 个 pluginID=%s、to=incompatible 的事件", evs, testPluginID)
		}
	})
}
