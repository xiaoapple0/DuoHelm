package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// 这些测试用 TestHelperProcess 模拟插件，覆盖六状态机、永久/瞬态分流、退避、稳定窗口、Health 与停用。
// 全部在 testsandbox 沙箱里运行，不访问外网；子进程由 Stop 经 proctree 回收，t.Cleanup 里再 Stop 兜底。

// noSessionDirs 断言运行时目录下没有遗留的会话目录（Stop / 失败后会话私有目录必须被清理）。
func noSessionDirs(t *testing.T, f *fixture) {
	t.Helper()
	ents, err := os.ReadDir(f.sb.Tmp)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if len(names) != 0 {
		t.Errorf("运行时目录 %s 下遗留了会话目录：%v", f.sb.Tmp, names)
	}
}

func mustStart(t *testing.T, s *Supervisor) {
	t.Helper()
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func TestLifecycleActiveThenGracefulStop(t *testing.T) {
	f := newFixture(t, "")
	s := f.newSupervisor(f.opts(modeOK))
	if st := s.Status(); st.State != StateOff {
		t.Fatalf("初始状态 = %s，期望 off", st.State)
	}
	mustStart(t, s)
	if err := s.Start(); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("重复 Start 应返回 ErrAlreadyRunning，实际 %v", err)
	}
	st := f.waitState(s, StateActive)
	if st.PluginID != testPluginID || st.LauncherPID <= 0 || st.Launches != 1 || st.ConsecutiveFailures != 0 {
		t.Errorf("active 快照不对：%+v", st)
	}
	pid := f.pluginPID(1)
	if !pidAlive(pid) {
		t.Fatalf("active 时插件进程 %d 应存活", pid)
	}

	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st = s.Status()
	if st.State != StateOff || st.LauncherPID != 0 {
		t.Errorf("Stop 后状态 = %+v，期望 off 且无进程", st)
	}
	if f.readMarker("shutdown-rpc-1") == "" {
		t.Error("active 的插件应先收到 Shutdown RPC（优雅停用），而不是直接被强杀")
	}
	if pidAlive(pid) {
		t.Errorf("Stop 返回后插件进程 %d 仍存活", pid)
	}
	noSessionDirs(t, f)
	if err := s.Stop(); err != nil {
		t.Errorf("对 off 的插件再次 Stop 应无害，实际 %v", err)
	}
}

func TestPauseAndResume(t *testing.T) {
	f := newFixture(t, "")
	s := f.newSupervisor(f.opts(modeOK))
	if err := s.Pause(); !errors.Is(err, ErrNotRunning) {
		t.Errorf("对 off 的插件 Pause 应返回 ErrNotRunning，实际 %v", err)
	}
	mustStart(t, s)
	f.waitState(s, StateActive)
	pid := f.pluginPID(1)
	if err := s.Pause(); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	st := s.Status()
	if st.State != StatePaused || st.AutoPaused {
		t.Errorf("用户暂停后 = %+v，期望 paused 且 AutoPaused=false", st)
	}
	if pidAlive(pid) {
		t.Error("暂停后插件进程应已被回收")
	}
	time.Sleep(100 * time.Millisecond)
	if got := s.Status().Launches; got != 1 {
		t.Errorf("paused 不得自动重启，Launches = %d", got)
	}
	mustStart(t, s) // 人工恢复
	st = f.waitState(s, StateActive)
	if st.Launches != 2 {
		t.Errorf("恢复后 Launches = %d，期望 2", st.Launches)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestStaticRejections(t *testing.T) {
	t.Run("清单损坏 -> failed，且不拉起进程", func(t *testing.T) {
		f := newFixture(t, "this is = not [valid toml")
		called := false
		o := f.opts(modeOK)
		o.CommandBuilder = func(LaunchSpec) (*exec.Cmd, error) { called = true; return nil, errors.New("不应被调用") }
		s := f.newSupervisor(o)
		err := s.Start()
		if !errors.Is(err, ErrNotStarted) {
			t.Fatalf("期望 ErrNotStarted，实际 %v", err)
		}
		if st := s.Status(); st.State != StateFailed || st.Incompatible != IncompatibleNone {
			t.Errorf("状态 = %+v，期望 failed（非 incompatible）", st)
		}
		if called {
			t.Error("清单损坏时不应调用 CommandBuilder")
		}
	})
	t.Run("清单缺失 -> failed", func(t *testing.T) {
		f := newFixture(t, "")
		if err := os.Remove(filepath.Join(f.dir, manifest.FileName)); err != nil {
			t.Fatal(err)
		}
		s := f.newSupervisor(f.opts(modeOK))
		if err := s.Start(); !errors.Is(err, ErrNotStarted) {
			t.Fatalf("期望 ErrNotStarted，实际 %v", err)
		}
		if st := s.Status(); st.State != StateFailed {
			t.Errorf("状态 = %s，期望 failed", st.State)
		}
	})
	t.Run("平台不兼容 -> incompatible(platform)", func(t *testing.T) {
		f := newFixture(t, strings.Replace(fixtureManifest, `native = ["windows", "macos", "linux"]`, `native = ["linux"]`, 1))
		called := false
		o := f.opts(modeOK)
		o.GOOS = "windows"
		o.CommandBuilder = func(LaunchSpec) (*exec.Cmd, error) { called = true; return nil, errors.New("不应被调用") }
		s := f.newSupervisor(o)
		if err := s.Start(); !errors.Is(err, ErrNotStarted) {
			t.Fatalf("期望 ErrNotStarted，实际 %v", err)
		}
		st := s.Status()
		if st.State != StateIncompatible || st.Incompatible != IncompatiblePlatform || st.PluginID != testPluginID {
			t.Errorf("状态 = %+v，期望 incompatible/platform", st)
		}
		if called || st.Launches != 0 {
			t.Errorf("平台不兼容不得拉起进程（called=%v launches=%d）", called, st.Launches)
		}
	})
	t.Run("契约不兼容 -> incompatible(contract)", func(t *testing.T) {
		f := newFixture(t, "")
		o := f.opts(modeOK)
		o.KernelContracts = map[string]manifest.SemVer{"duohelm.plugin.v1": {Major: 1}} // 内核不支持 echo 契约
		s := f.newSupervisor(o)
		if err := s.Start(); !errors.Is(err, ErrNotStarted) {
			t.Fatalf("期望 ErrNotStarted，实际 %v", err)
		}
		st := s.Status()
		if st.State != StateIncompatible || st.Incompatible != IncompatibleContract {
			t.Errorf("状态 = %+v，期望 incompatible/contract（与平台不兼容可区分）", st)
		}
		if !strings.Contains(st.Reason, "duohelm.echo.v1") {
			t.Errorf("原因应指出不满足的契约：%q", st.Reason)
		}
	})
	t.Run("清单修复后可重新 Start", func(t *testing.T) {
		f := newFixture(t, "broken [")
		s := f.newSupervisor(f.opts(modeOK))
		if err := s.Start(); err == nil {
			t.Fatal("坏清单应启动失败")
		}
		if err := os.WriteFile(filepath.Join(f.dir, manifest.FileName), []byte(fixtureManifest), 0o600); err != nil {
			t.Fatal(err)
		}
		mustStart(t, s)
		f.waitState(s, StateActive)
	})
}

// 永久错误：直接 failed，不退避、不重试；进程已被回收。
func TestPermanentErrorsGoStraightToFailed(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		builder CommandBuilder // 非 nil 时替换默认的 mock builder
		reason  string
		spawned bool // 是否真的拉起了进程
	}{
		{"握手 plugin_id 与清单不符", modeBadID, nil, "plugin_id", true},
		{"握手 plugin_version 与清单不符", modeBadVersion, nil, "plugin_version", true},
		{"握手契约版本不符", modeBadContract, nil, "契约", true},
		{"握手漏报清单声明的契约", modeMissContract, nil, "没有报告", true},
		{"握手被 UNAUTHENTICATED 拒绝", modeBadToken, nil, "鉴权", true},
		{"CommandBuilder 返回错误（如 .venv 缺失）", modeOK, func(LaunchSpec) (*exec.Cmd, error) {
			return nil, errors.New("插件 .venv 解释器不存在")
		}, "解释器不存在", false},
		{"CommandBuilder 设置了 Stdout", modeOK, func(LaunchSpec) (*exec.Cmd, error) {
			c := exec.Command(os.Args[0])
			c.Stdout = os.Stdout
			return c, nil
		}, "Stdout", false},
		{"CommandBuilder 返回 nil 命令", modeOK, func(LaunchSpec) (*exec.Cmd, error) { return nil, nil }, "空命令", false},
		{"解释器可执行文件不存在", modeOK, func(LaunchSpec) (*exec.Cmd, error) {
			return exec.Command(filepath.Join(os.TempDir(), "duohelm-no-such-python-xyz")), nil
		}, "拉起插件进程", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "")
			o := f.opts(tc.mode)
			if tc.builder != nil {
				o.CommandBuilder = tc.builder
			}
			s := f.newSupervisor(o)
			mustStart(t, s)
			st := f.waitState(s, StateFailed)
			if !strings.Contains(st.Reason, tc.reason) {
				t.Errorf("原因 %q 应含 %q", st.Reason, tc.reason)
			}
			if st.Launches != 1 || st.ConsecutiveFailures != 0 || st.InBackoff || st.LauncherPID != 0 {
				t.Errorf("永久错误不得计入连续失败或退避：%+v", st)
			}
			// 退避起点只有 10ms：若实现错误地走了重试，这里足够久，Launches 会增长。
			time.Sleep(300 * time.Millisecond)
			if got := s.Status(); got.State != StateFailed || got.Launches != 1 {
				t.Errorf("永久错误后不得重试：%+v", got)
			}
			if tc.spawned {
				if pid := f.pluginPID(1); pidAlive(pid) {
					t.Errorf("永久失败后插件进程 %d 必须已被回收", pid)
				}
			}
			noSessionDirs(t, f)
		})
	}
}

func TestTransientStartFailuresRetryWithRotatedToken(t *testing.T) {
	f := newFixture(t, "")
	s := f.newSupervisor(f.opts(modeCrashAtStart, modeCrashAtStart, modeOK))
	mustStart(t, s)
	st := f.waitState(s, StateActive)
	if st.Launches != 3 || st.ConsecutiveFailures != 2 {
		t.Errorf("两次瞬态失败后成功：Launches=%d failures=%d，期望 3 / 2", st.Launches, st.ConsecutiveFailures)
	}
	seen := map[string]int{}
	for n := 1; n <= 3; n++ {
		tok := f.waitMarker("token-" + strconv.Itoa(n))
		if len(tok) != 43 {
			t.Fatalf("第 %d 次的 Token 长度 %d，期望 43", n, len(tok))
		}
		if prev, dup := seen[tok]; dup {
			t.Errorf("第 %d 次与第 %d 次使用了同一个 Token：每次重启都必须轮换", n, prev)
		}
		seen[tok] = n
	}
}

func TestBackoffGrowsThenAutoPausesAndManualStartRecovers(t *testing.T) {
	f := newFixture(t, "")
	o := f.opts(modeCrashAtStart, modeCrashAtStart, modeCrashAtStart, modeCrashAtStart, modeCrashAtStart, modeOK)
	o.BackoffInitial, o.BackoffMax = 100*time.Millisecond, 400*time.Millisecond
	s := f.newSupervisor(o)

	// 观察者记录“第 n 次失败之后”的退避时长。退避期间状态会持续数百毫秒，观察者不会错过。
	delays := map[int]time.Duration{}
	var mu sync.Mutex
	obsDone := make(chan struct{})
	obsCtx, stopObs := context.WithCancel(context.Background())
	go func() {
		defer close(obsDone)
		for {
			st, err := s.WaitFor(obsCtx, func(st Status) bool { return st.InBackoff && st.ConsecutiveFailures > 0 })
			if err != nil {
				return
			}
			mu.Lock()
			delays[st.ConsecutiveFailures] = st.BackoffDelay
			mu.Unlock()
			// 等这一轮退避结束（计数变化或不再退避），再观察下一轮。
			if _, err := s.WaitFor(obsCtx, func(c Status) bool { return !c.InBackoff || c.ConsecutiveFailures != st.ConsecutiveFailures }); err != nil {
				return
			}
		}
	}()

	begin := time.Now()
	mustStart(t, s)
	st := f.waitState(s, StatePaused)
	elapsed := time.Since(begin)
	stopObs()
	<-obsDone
	mu.Lock()
	for n, want := range map[int]time.Duration{1: 100 * time.Millisecond, 2: 200 * time.Millisecond, 3: 400 * time.Millisecond, 4: 400 * time.Millisecond} {
		if got := delays[n]; got != want {
			t.Errorf("第 %d 次失败后的退避 = %v，期望 %v（实际观察到 %v）", n, got, want, delays)
		}
	}
	mu.Unlock()
	if !st.AutoPaused || st.ConsecutiveFailures != 5 || st.Launches != 5 {
		t.Errorf("5 次连续失败应自动暂停：%+v", st)
	}
	if !strings.Contains(st.Reason, "自动暂停") {
		t.Errorf("原因应说明自动暂停：%q", st.Reason)
	}
	// 退避 100 + 200 + 400 + 400（封顶）= 1100ms：定时器不会提前触发，所以总耗时不可能更短。
	if elapsed < 1100*time.Millisecond {
		t.Errorf("5 次失败总耗时 %v < 1.1s：退避没有按 100/200/400/400 指数增长并封顶", elapsed)
	}
	time.Sleep(150 * time.Millisecond)
	if got := s.Status(); got.Launches != 5 || got.State != StatePaused {
		t.Errorf("paused 后不得自动重启：%+v", got)
	}
	mustStart(t, s) // 人工 Start：失败计数清零，第 6 次拉起是 ok
	st = f.waitState(s, StateActive)
	if st.ConsecutiveFailures != 0 || st.AutoPaused {
		t.Errorf("人工恢复后应清零失败计数：%+v", st)
	}
}

func TestBackoffStateIsObservable(t *testing.T) {
	f := newFixture(t, "")
	o := f.opts(modeCrashAtStart)
	o.BackoffInitial, o.BackoffMax = 30*time.Second, 30*time.Second
	s := f.newSupervisor(o)
	mustStart(t, s)
	st := f.waitWithin(s, 30*time.Second, "进入退避", func(st Status) bool { return st.InBackoff })
	if st.State != StateStarting || st.BackoffDelay != 30*time.Second || st.ConsecutiveFailures != 1 || st.LauncherPID != 0 {
		t.Errorf("退避期间状态不对：%+v", st)
	}
}

// Stop 必须立即取消退避定时器：不能等退避走完才返回。
func TestStopCancelsBackoffTimer(t *testing.T) {
	f := newFixture(t, "")
	o := f.opts(modeCrashAtStart)
	o.BackoffInitial, o.BackoffMax = 30*time.Second, 30*time.Second
	s := f.newSupervisor(o)
	mustStart(t, s)
	f.waitWithin(s, 30*time.Second, "进入退避", func(st Status) bool { return st.InBackoff })

	done := make(chan error, 1)
	begin := time.Now()
	go func() { done <- s.Stop() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop 没有在 5s 内返回：退避定时器没有被取消")
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("Stop 耗时 %v，应立即返回", d)
	}
	st := s.Status()
	if st.State != StateOff || st.InBackoff || st.Launches != 1 {
		t.Errorf("退避中 Stop 后状态 = %+v，期望 off、无退避、没有再次拉起", st)
	}
}

func TestStableWindowResetsFailureCount(t *testing.T) {
	f := newFixture(t, "")
	o := f.opts(modeCrashAtStart, modeOK)
	o.StableWindow = 400 * time.Millisecond
	s := f.newSupervisor(o)
	mustStart(t, s)
	st := f.waitState(s, StateActive)
	if st.ConsecutiveFailures != 1 {
		t.Fatalf("刚 active 时连续失败应为 1（尚未稳定），实际 %+v", st)
	}
	st = f.waitWithin(s, 10*time.Second, "稳定窗口清零", func(st Status) bool { return st.ConsecutiveFailures == 0 })
	if st.State != StateActive {
		t.Errorf("清零时应仍是 active：%+v", st)
	}
}

func TestRuntimeCrashRestartsAndStaysWithinWindowCounts(t *testing.T) {
	f := newFixture(t, "")
	s := f.newSupervisor(f.opts(modeCrashWhenLive, modeOK))
	mustStart(t, s)
	// 第 1 次 active 后 150ms 崩溃（稳定窗口 1 分钟内），退避后第 2 次拉起。
	st := f.waitWithin(s, 30*time.Second, "崩溃后重启并再次 active", func(st Status) bool {
		return st.State == StateActive && st.Launches == 2
	})
	if st.ConsecutiveFailures != 1 {
		t.Errorf("运行期崩溃应计 1 次连续失败：%+v", st)
	}
	if pid := f.pluginPID(1); pidAlive(pid) {
		t.Errorf("崩溃的旧插件进程 %d 必须已被回收", pid)
	}
}

func TestHealthFailuresTriggerRestart(t *testing.T) {
	for _, mode := range []string{modeHealthFail, modeHealthHang} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, "")
			o := f.opts(mode, modeOK)
			o.HealthTimeout = 100 * time.Millisecond
			o.HealthFailureThreshold = 3
			s := f.newSupervisor(o)
			mustStart(t, s)
			f.waitWithin(s, 30*time.Second, "Health 失败后重启并再次 active", func(st Status) bool {
				return st.State == StateActive && st.Launches == 2
			})
			// 连续失败计数 1、2、3 都被记录过：达到阈值才重启，不是第一次失败就重启。
			got := map[int]bool{}
			for _, r := range f.logs.records() {
				if r.Msg == "Health 探活失败" {
					got[r.Consecutive] = true
				}
			}
			for n := 1; n <= 3; n++ {
				if !got[n] {
					t.Errorf("缺少连续失败 %d 次的 Health 日志（日志：%v）", n, got)
				}
			}
			if pid := f.pluginPID(1); pidAlive(pid) {
				t.Errorf("被重启的旧进程 %d 必须已被回收", pid)
			}
		})
	}
}

func TestHandshakeTimeoutIsTransientAndExcludesEnvPreparation(t *testing.T) {
	t.Run("握手超时按瞬态重试", func(t *testing.T) {
		f := newFixture(t, "")
		o := f.opts(modeNeverReady, modeOK)
		o.HandshakeTimeout = 1500 * time.Millisecond
		o.BackoffInitial, o.BackoffMax = 500*time.Millisecond, 500*time.Millisecond // 留出观察退避原因的时间
		s := f.newSupervisor(o)
		mustStart(t, s)
		f.waitWithin(s, 30*time.Second, "握手超时后进入退避", func(st Status) bool {
			return st.InBackoff && strings.Contains(st.Reason, "握手超时")
		})
		st := f.waitState(s, StateActive)
		if st.Launches != 2 || st.ConsecutiveFailures != 1 {
			t.Errorf("握手超时一次后成功：%+v", st)
		}
		if pid := f.pluginPID(1); pidAlive(pid) {
			t.Errorf("握手超时的进程 %d 必须被回收", pid)
		}
	})
	t.Run("环境准备耗时不计入握手时限", func(t *testing.T) {
		f := newFixture(t, "")
		o := f.opts(modeOK)
		o.HandshakeTimeout = 3 * time.Second
		inner := o.CommandBuilder
		// 模拟 uv sync 之类的环境准备：耗时 4s，超过握手时限，但发生在时限开始计时之前。
		o.CommandBuilder = func(spec LaunchSpec) (*exec.Cmd, error) {
			time.Sleep(4 * time.Second)
			return inner(spec)
		}
		s := f.newSupervisor(o)
		mustStart(t, s)
		st := f.waitState(s, StateActive)
		if st.Launches != 1 || st.ConsecutiveFailures != 0 {
			t.Errorf("环境准备再慢也不应造成握手超时：%+v", st)
		}
	})
}

func TestStopDuringStartingKillsProcess(t *testing.T) {
	f := newFixture(t, "")
	o := f.opts(modeNeverReady)
	o.HandshakeTimeout = 30 * time.Second
	s := f.newSupervisor(o)
	mustStart(t, s)
	pid := f.pluginPID(1)
	begin := time.Now()
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if d := time.Since(begin); d > 10*time.Second {
		t.Errorf("starting 期间 Stop 耗时 %v", d)
	}
	if pidAlive(pid) {
		t.Error("starting 期间 Stop 后进程必须被回收")
	}
	if st := s.Status(); st.State != StateOff {
		t.Errorf("状态 = %s，期望 off", st.State)
	}
	noSessionDirs(t, f)
}

// Shutdown RPC 无效时必须在 Shutdown 时限后强杀整棵进程树，而不是无限等待。
func TestShutdownTimeoutFallsBackToForcedTermination(t *testing.T) {
	for _, mode := range []string{modeHangShutdown, modeHangAll} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, "")
			o := f.opts(mode)
			o.ShutdownTimeout = 400 * time.Millisecond
			s := f.newSupervisor(o)
			mustStart(t, s)
			f.waitState(s, StateActive)
			pid := f.pluginPID(1)
			begin := time.Now()
			if err := s.Stop(); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			d := time.Since(begin)
			if mode == modeHangShutdown && d < 350*time.Millisecond {
				t.Errorf("Shutdown 成功但进程不退出时应等满 Shutdown 时限再强杀，实际只等了 %v", d)
			}
			if d > 10*time.Second {
				t.Errorf("强杀兜底耗时 %v，应在 Shutdown 时限附近完成", d)
			}
			if pidAlive(pid) {
				t.Error("Shutdown 超时后进程必须被强杀")
			}
			if st := s.Status(); st.State != StateOff {
				t.Errorf("状态 = %s，期望 off", st.State)
			}
			noSessionDirs(t, f)
		})
	}
}

func TestPanicInOnePluginBecomesFailedNotCrash(t *testing.T) {
	f := newFixture(t, "")
	o := f.opts(modeOK)
	o.CommandBuilder = func(LaunchSpec) (*exec.Cmd, error) { panic("构造器炸了") }
	s := f.newSupervisor(o)
	mustStart(t, s)
	st := f.waitState(s, StateFailed)
	if !strings.Contains(st.Reason, "内部错误") {
		t.Errorf("原因 = %q，期望含“内部错误”", st.Reason)
	}
	if err := s.Stop(); err != nil {
		t.Errorf("panic 后仍应可 Stop：%v", err)
	}
}

func TestNewRejectsBadOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("空 Options 应被拒绝")
	}
}
