package supervisor

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// 本文件是 PR #32 审核意见的回归测试：Terminate 失败后的重试契约、停用后不再拉起、插件可控文本的脱敏、
// Options 的隔离拷贝，以及 Health 失败计数的重置。

// flakyProc 包一层真正的进程树句柄：前 fails 次 Terminate 返回注入的错误，之后才真正终止。
type flakyProc struct {
	procHandle
	fails *atomic.Int32
	calls *atomic.Int32
}

func (p *flakyProc) Terminate(grace time.Duration) error {
	p.calls.Add(1)
	if p.fails.Add(-1) >= 0 {
		return errors.New("注入的 Terminate 失败")
	}
	return p.procHandle.Terminate(grace)
}

// flakyStart 返回 startProc 注入函数；starts 统计 proctree 被真正拉起的次数。
func flakyStart(fails, calls, starts *atomic.Int32) func(context.Context, *exec.Cmd) (procHandle, error) {
	return func(ctx context.Context, cmd *exec.Cmd) (procHandle, error) {
		starts.Add(1)
		p, err := startProctree(ctx, cmd)
		if err != nil {
			return nil, err
		}
		return &flakyProc{procHandle: p, fails: fails, calls: calls}, nil
	}
}

func waitDead(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s：进程 %d 仍然存活", what, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Terminate 失败后 Supervisor 必须保留进程树句柄：再次 Stop 真正重试，成功才转 off；
// 清理完成之前 Start 被拒绝，不会在旧进程树还活着时拉起第二个实例。
func TestTerminateFailureKeepsHandleAndStopRetries(t *testing.T) {
	f := newFixture(t, "")
	var fails, calls, starts atomic.Int32
	fails.Store(4) // finish 内 2 次 + 第一次 Stop 的重试 1 次 + Start 的重试 1 次，第 5 次才成功
	o := f.opts(modeHangShutdown)
	o.ShutdownTimeout = 300 * time.Millisecond
	o.DrainTimeout = 200 * time.Millisecond
	o.startProc = flakyStart(&fails, &calls, &starts)
	s := f.newSupervisor(o)
	t.Cleanup(func() { fails.Store(0) }) // 先于 fixture 的 Stop 清理运行：测试中途失败也不泄漏进程
	mustStart(t, s)
	f.waitState(s, StateActive)
	pid := f.pluginPID(1)

	err := s.Stop()
	if err == nil || !strings.Contains(err.Error(), "清理进程树失败") {
		t.Fatalf("Terminate 全部失败时 Stop 应返回清理错误，实际 %v", err)
	}
	if st := s.Status(); st.State != StateFailed || !strings.Contains(st.Reason, "进程树清理失败") {
		t.Errorf("状态 = %+v，期望 failed 且原因指出清理失败", st)
	}
	if !pidAlive(pid) {
		t.Fatal("注入的 Terminate 失败时进程应仍存活（测试前提）")
	}

	// 清理未完成：Start 先重试清理，失败则拒绝拉起。
	if err := s.Start(); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("清理未完成时 Start 应返回 ErrNotStarted，实际 %v", err)
	}
	if got := starts.Load(); got != 1 {
		t.Errorf("进程树被拉起 %d 次，旧进程树未清理时不得拉起新实例", got)
	}
	if st := s.Status(); st.State != StateFailed || st.Launches != 1 {
		t.Errorf("状态 = %+v，期望仍为 failed 且 Launches=1", st)
	}
	if !pidAlive(pid) {
		t.Fatal("进程仍应存活")
	}

	// 再次 Stop：真正重试 Terminate，成功后才转 off。
	if err := s.Stop(); err != nil {
		t.Fatalf("第二次 Stop 应重试并成功：%v", err)
	}
	if st := s.Status(); st.State != StateOff {
		t.Errorf("状态 = %s，期望 off", st.State)
	}
	waitDead(t, pid, "重试 Terminate 成功后")
	if got := calls.Load(); got != 5 {
		t.Errorf("Terminate 被调用 %d 次，期望 5（2 + 1 + 1 + 1）", got)
	}
	noSessionDirs(t, f)
}

// 运行期崩溃后清理失败转 failed；人工 Start 先重试清理，成功后正常拉起新实例。
func TestStartRetriesLeftoverCleanupThenLaunches(t *testing.T) {
	f := newFixture(t, "")
	var fails, calls, starts atomic.Int32
	fails.Store(2) // 崩溃收尾时 finish 的两次尝试都失败
	o := f.opts(modeCrashWhenLive, modeOK)
	o.startProc = flakyStart(&fails, &calls, &starts)
	s := f.newSupervisor(o)
	t.Cleanup(func() { fails.Store(0) })
	mustStart(t, s)
	f.waitWithin(s, 30*time.Second, "清理失败转 failed", func(st Status) bool { return st.State == StateFailed })
	if st := s.Status(); !strings.Contains(st.Reason, "进程树清理失败") {
		t.Errorf("原因 = %q，应指出清理失败", st.Reason)
	}
	mustStart(t, s) // 先 reap（第 3 次 Terminate，真正执行），再拉起
	st := f.waitState(s, StateActive)
	if st.Launches != 2 || starts.Load() != 2 {
		t.Errorf("Launches=%d starts=%d，期望 2 / 2", st.Launches, starts.Load())
	}
	if got := calls.Load(); got < 3 {
		t.Errorf("Terminate 只被调用 %d 次，Start 应重试清理", got)
	}
}

// 构造命令期间（耗时的环境准备）被 Stop：构造器返回后不得创建会话、拉起进程。
func TestStopDuringCommandBuildDoesNotLaunch(t *testing.T) {
	f := newFixture(t, "")
	var fails, calls, starts atomic.Int32
	inner := f.builderFor(modeOK)
	entered := make(chan struct{}, 1)
	o := f.opts(modeOK)
	o.startProc = flakyStart(&fails, &calls, &starts)
	o.CommandBuilder = func(spec LaunchSpec) (*exec.Cmd, error) {
		entered <- struct{}{}
		<-spec.Ctx.Done() // 模拟忽略取消语义的耗时准备：取消后仍返回一条合法命令
		return inner(spec)
	}
	s := f.newSupervisor(o)
	mustStart(t, s)
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("构造器没有被调用")
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := starts.Load(); got != 0 {
		t.Errorf("Stop 之后仍拉起了 %d 个进程", got)
	}
	if st := s.Status(); st.State != StateOff || st.LauncherPID != 0 {
		t.Errorf("状态 = %+v，期望 off", st)
	}
	noSessionDirs(t, f)
}

// 插件可控的文本（Health 状态消息、gRPC 错误、Shutdown 错误、握手字段）回显 Token 时，
// Status.Reason 与 slog 日志里都不得出现 Token 明文。
func TestPluginControlledTextIsRedacted(t *testing.T) {
	t.Run("Health 失败文本", func(t *testing.T) {
		f := newFixture(t, "")
		o := f.opts(modeLeakHealth)
		o.BackoffInitial, o.BackoffMax = 5*time.Second, 5*time.Second // 让“退避中”的快照停留足够久
		s := f.newSupervisor(o)
		mustStart(t, s)
		st := f.waitWithin(s, 30*time.Second, "Health 失败后进入退避", func(st Status) bool {
			return st.InBackoff && strings.Contains(st.Reason, "Health 连续")
		})
		tok := f.waitMarker("token-1")
		if strings.Contains(st.Reason, tok) {
			t.Errorf("Status.Reason 含 Token 明文：%q", st.Reason)
		}
		if !strings.Contains(st.Reason, redacted) {
			t.Errorf("Status.Reason 应含 %s（证明确实回显过被脱敏）：%q", redacted, st.Reason)
		}
		if err := s.Stop(); err != nil {
			t.Fatal(err)
		}
		if out := f.logs.String(); strings.Contains(out, tok) {
			t.Errorf("日志含 Token 明文")
		} else if !strings.Contains(out, "Health 探活失败") {
			t.Error("日志里应有 Health 探活失败记录（测试前提）")
		}
	})
	t.Run("Shutdown 错误", func(t *testing.T) {
		f := newFixture(t, "")
		o := f.opts(modeLeakHealth)
		o.HealthInterval = time.Hour // 不探活，保持 active 直到 Stop
		s := f.newSupervisor(o)
		mustStart(t, s)
		f.waitState(s, StateActive)
		tok := f.waitMarker("token-1")
		if err := s.Stop(); err != nil {
			t.Fatal(err)
		}
		out := f.logs.String()
		if strings.Contains(out, tok) {
			t.Error("日志含 Token 明文")
		}
		if !strings.Contains(out, "Shutdown RPC 失败") || !strings.Contains(out, redacted) {
			t.Errorf("应有脱敏后的 Shutdown RPC 失败记录")
		}
	})
	t.Run("握手字段", func(t *testing.T) {
		f := newFixture(t, "")
		s := f.newSupervisor(f.opts(modeLeakHandshake))
		mustStart(t, s)
		st := f.waitState(s, StateFailed)
		tok := f.waitMarker("token-1")
		if strings.Contains(st.Reason, tok) || strings.Contains(f.logs.String(), tok) {
			t.Errorf("Status.Reason 或日志含 Token 明文：%q", st.Reason)
		}
		if !strings.Contains(st.Reason, redacted) {
			t.Errorf("Status.Reason 应含 %s：%q", redacted, st.Reason)
		}
	})
}

func TestSanitizeTextAndScrubbedError(t *testing.T) {
	tok := strings.Repeat("T", 43)
	if got := sanitizeText("x"+tok+"y", tok); got != "x"+redacted+"y" {
		t.Errorf("整串脱敏 = %q", got)
	}
	long := strings.Repeat("中", 1000) + tok // 3000+ 字节，Token 在被截断的尾部之外
	out := sanitizeText(long, tok)
	if strings.Contains(out, tok) || !utf8.ValidString(out) || !strings.HasSuffix(out, truncatedMark) {
		t.Errorf("超长文本应脱敏、保持 UTF-8 合法并带截断标记：len=%d valid=%v", len(out), utf8.ValidString(out))
	}
	if len(out) > maxStatusText+len(truncatedMark) {
		t.Errorf("长度 %d 超过上限 %d", len(out), maxStatusText+len(truncatedMark))
	}
	// Token 恰好跨在截断边界上：先脱敏后截断，不能残留前半截。
	edge := strings.Repeat("a", maxStatusText-10) + tok
	if got := sanitizeText(edge, tok); strings.Contains(got, tok[:10]) {
		t.Errorf("跨截断边界的 Token 残留了前缀：%q", got[len(got)-30:])
	}
	// 净化后的错误保持原始错误链：permanent / errStopped 判定不受影响。
	perm := permanent(errors.New("坏 " + tok))
	se := &scrubbedError{msg: sanitizeText(perm.Error(), tok), err: perm}
	if strings.Contains(se.Error(), tok) || !isPermanent(se) {
		t.Errorf("scrubbedError：Error()=%q permanent=%v", se.Error(), isPermanent(se))
	}
	if !errors.Is(&scrubbedError{msg: "x", err: errStopped}, errStopped) {
		t.Error("scrubbedError 应保留 errors.Is 语义")
	}
}

// 调用方在 New 之后修改自己的契约表，不得影响已创建的 Supervisor。
func TestNewClonesKernelContracts(t *testing.T) {
	f := newFixture(t, "")
	contracts := manifest.KernelContracts()
	o := f.opts(modeOK)
	o.KernelContracts = contracts
	s := f.newSupervisor(o)
	clear(contracts)
	mustStart(t, s)
	f.waitState(s, StateActive)
}

// Health 失败不连续（失败 2 次、成功 1 次、再失败 2 次）不应触发重启：计数遇到成功必须清零。
func TestNonConsecutiveHealthFailuresDoNotRestart(t *testing.T) {
	f := newFixture(t, "")
	s := f.newSupervisor(f.opts(modeHealthFlap))
	mustStart(t, s)
	f.waitState(s, StateActive)
	f.waitMarker("health-1-8") // 序列 失败 失败 成功 失败 失败 成功… 已走完并继续
	if st := s.Status(); st.State != StateActive || st.Launches != 1 {
		t.Errorf("状态 = %+v，非连续失败不得重启", st)
	}
}

func TestGraceMillisRoundsUpAndNeverZero(t *testing.T) {
	for d, want := range map[time.Duration]int64{
		time.Nanosecond: 1, 500 * time.Microsecond: 1, time.Millisecond: 1,
		1500 * time.Microsecond: 2, 2 * time.Second: 2000,
	} {
		if got := graceMillis(d); got != want {
			t.Errorf("graceMillis(%v) = %d，期望 %d", d, got, want)
		}
	}
}

func TestDefaultCommandBuilderRejectsEmptyEntrypoint(t *testing.T) {
	m := *mustManifest(t, fixtureManifest)
	m.Plugin.Entrypoint = ""
	_, err := DefaultCommandBuilder(LaunchSpec{PluginDir: t.TempDir(), Manifest: &m})
	if err == nil || !isPermanent(err) || !strings.Contains(err.Error(), "entrypoint") {
		t.Fatalf("空 entrypoint 应是指出 entrypoint 的永久错误，实际 %v", err)
	}
}
