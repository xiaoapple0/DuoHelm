package server

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
)

func TestNewValidation(t *testing.T) {
	r := newRig(t)
	if _, err := New(Config{}); err == nil {
		t.Fatal("缺少 Guard 应被拒绝")
	}
	if _, err := New(Config{Guard: r.guard, HeartbeatTimeout: -time.Second}); err == nil {
		t.Fatal("负超时应被拒绝")
	}
	if DefaultHeartbeatTimeout != 15*time.Second {
		t.Fatalf("默认超时 = %v", DefaultHeartbeatTimeout)
	}
	s, err := New(Config{Guard: r.guard}) // nil 时钟、0 超时用默认值
	if err != nil {
		t.Fatal(err)
	}
	if s.timeout != DefaultHeartbeatTimeout || !s.Snapshot().Isolated {
		t.Fatalf("默认值不对: %+v", s)
	}
}

func TestInitialStateIsIsolated(t *testing.T) {
	r := newRig(t)
	if got := r.s.Snapshot(); got != (Snapshot{Isolated: true}) {
		t.Fatalf("初始快照 = %+v", got)
	}
	// 初始保护态拒绝一切：包括白名单内与白名单外的方法。
	for _, m := range []string{mEcho, mEchoStream, mHealth, "/x.y.Z/Do", ""} {
		wantCode(t, r.s.Admit(m), codes.Unavailable, msgIsolated)
	}
}

func TestReleaseRequiresStreamAndSync(t *testing.T) {
	t.Run("只有心跳流没有同步仍是保护态", func(t *testing.T) {
		r := newRig(t)
		st := r.s.OpenHeartbeat()
		for range 3 {
			r.clock.Advance(5 * time.Second)
			if err := r.s.Beat(st); err != nil {
				t.Fatal(err)
			}
			r.wantIsolated(t, true)
		}
	})
	t.Run("没有心跳流的同步成功但不解除保护", func(t *testing.T) {
		r := newRig(t)
		if snap := r.s.Sync(false); snap != (Snapshot{Isolated: true}) {
			t.Fatalf("Sync = %+v", snap)
		}
		r.wantIsolated(t, true)
		// 无存活流的同步不能留下“已同步”：之后只建流仍是保护态。
		r.s.OpenHeartbeat()
		r.wantIsolated(t, true)
	})
	t.Run("没有心跳流的同步仍记录急停状态", func(t *testing.T) {
		r := newRig(t)
		if snap := r.s.Sync(true); snap != (Snapshot{Isolated: true, Halted: true}) {
			t.Fatalf("Sync = %+v", snap)
		}
		// 建流本身不清除急停；之后在流上同步 halted=false 才清除并解除保护。
		r.s.OpenHeartbeat()
		if got := r.s.Snapshot(); got != (Snapshot{Isolated: true, Halted: true}) {
			t.Fatalf("建流后快照 = %+v", got)
		}
		if snap := r.s.Sync(false); snap != (Snapshot{}) {
			t.Fatalf("Sync = %+v", snap)
		}
	})
	t.Run("建流后同步解除", func(t *testing.T) {
		r := newRig(t)
		r.s.OpenHeartbeat()
		if snap := r.s.Sync(false); snap != (Snapshot{}) {
			t.Fatalf("Sync = %+v", snap)
		}
		r.wantIsolated(t, false)
	})
}

func TestHeartbeatTimeout(t *testing.T) {
	tests := []struct {
		name         string
		timeout      time.Duration // 0 = 默认 15s
		gaps         []time.Duration
		wantIsolated bool
	}{
		{"14.999s 未超时", 0, []time.Duration{15*time.Second - time.Nanosecond}, false},
		{"恰好 15s 超时", 0, []time.Duration{15 * time.Second}, true},
		{"远超 15s 超时", 0, []time.Duration{time.Hour}, true},
		{"按 5s 间隔持续心跳不超时", 0, []time.Duration{5 * time.Second, 5 * time.Second, 5 * time.Second, 5 * time.Second}, false},
		{"心跳后重新计时再超时", 0, []time.Duration{10 * time.Second, 15 * time.Second}, true},
		{"自定义 3s 超时", 3 * time.Second, []time.Duration{3 * time.Second}, true},
		{"自定义 3s 内未超时", 3 * time.Second, []time.Duration{2 * time.Second}, false},
		{"时钟回拨按超时处理", 0, []time.Duration{-time.Second}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, func(c *Config) { c.HeartbeatTimeout = tc.timeout })
			st := r.online(t)
			for i, gap := range tc.gaps {
				r.clock.Advance(gap)
				if i == len(tc.gaps)-1 {
					break
				}
				if err := r.s.Beat(st); err != nil {
					t.Fatalf("第 %d 次心跳: %v", i, err)
				}
			}
			r.wantIsolated(t, tc.wantIsolated)
		})
	}
}

func TestTimeoutIsLatched(t *testing.T) {
	r := newRig(t)
	st := r.online(t)
	r.clock.Advance(15 * time.Second)
	r.wantIsolated(t, true)
	// 迟到的心跳不能复活已超时的流。
	if err := r.s.Beat(st); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("迟到心跳 err = %v", err)
	}
	r.wantIsolated(t, true)
	// 在已超时的流上同步也不能解除保护，必须重建流。
	if snap := r.s.Sync(false); !snap.Isolated {
		t.Fatalf("超时后 Sync = %+v", snap)
	}
	r.wantIsolated(t, true)
	// 时钟再走也不会因为“间隔重新变小”而恢复。
	r.clock.Advance(-time.Hour)
	r.wantIsolated(t, true)
}

func TestLateBeatDetectedWithoutAnyReader(t *testing.T) {
	// 超时之后第一次接触状态机的就是迟到的心跳：Beat 自己必须识别超时而不是续命。
	r := newRig(t)
	st := r.online(t)
	r.clock.Advance(20 * time.Second)
	if err := r.s.Beat(st); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("err = %v", err)
	}
	r.wantIsolated(t, true)
}

func TestStreamBreakIsolatesImmediately(t *testing.T) {
	r := newRig(t)
	st := r.online(t)
	r.wantIsolated(t, false)
	r.s.Close(st) // 时钟没有推进：不等 15s
	r.wantIsolated(t, true)
	r.s.Close(st) // 重复关闭无害
	r.wantIsolated(t, true)
	if err := r.s.Beat(st); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("关闭后心跳 err = %v", err)
	}
}

func TestReconnectStaysIsolatedUntilSync(t *testing.T) {
	r := newRig(t)
	st := r.online(t)
	r.s.Close(st)
	st2 := r.s.OpenHeartbeat() // 重连：先建流
	r.wantIsolated(t, true)
	for range 3 { // 即使心跳正常，未同步前也不解除
		r.clock.Advance(5 * time.Second)
		if err := r.s.Beat(st2); err != nil {
			t.Fatal(err)
		}
		r.wantIsolated(t, true)
	}
	_ = r.s.Sync(false)
	r.wantIsolated(t, false)
}

func TestReconnectAfterTimeoutNeedsNewSync(t *testing.T) {
	r := newRig(t)
	r.online(t)
	r.clock.Advance(15 * time.Second)
	r.wantIsolated(t, true)
	r.s.OpenHeartbeat()
	r.wantIsolated(t, true) // 超时前的同步不再有效
	_ = r.s.Sync(false)
	r.wantIsolated(t, false)
}

func TestNewStreamSupersedesOld(t *testing.T) {
	r := newRig(t)
	a := r.online(t)
	b := r.s.OpenHeartbeat() // 内核在旧流尚未被发现断开时重连
	r.wantIsolated(t, true)  // 新流需要重新同步
	if err := r.s.Beat(a); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("旧流心跳 err = %v", err)
	}
	_ = r.s.Sync(false)
	r.wantIsolated(t, false)
	r.s.Close(a) // 旧流迟到的关闭不能误伤新流
	r.wantIsolated(t, false)
	if err := r.s.Beat(b); err != nil {
		t.Fatalf("新流心跳 err = %v", err)
	}
	r.s.Close(b)
	r.wantIsolated(t, true)
}

func TestZeroStreamIsNeverValid(t *testing.T) {
	r := newRig(t)
	if err := r.s.Beat(Stream{}); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("零值流 Beat err = %v", err)
	}
	r.online(t)
	if err := r.s.Beat(Stream{}); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("零值流 Beat err = %v", err)
	}
	r.s.Close(Stream{})
	r.wantIsolated(t, false)
}

func TestIsolateDropsStream(t *testing.T) {
	r := newRig(t)
	st := r.online(t)
	r.s.Isolate() // 例如 unpair
	r.wantIsolated(t, true)
	if err := r.s.Beat(st); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("err = %v", err)
	}
	if snap := r.s.Sync(false); !snap.Isolated {
		t.Fatalf("Isolate 之后 Sync = %+v", snap)
	}
	r.wantIsolated(t, true)
}

func TestHaltedBlocksForwardingAfterRelease(t *testing.T) {
	r := newRig(t)
	r.s.OpenHeartbeat()
	snap := r.s.Sync(true)
	if want := (Snapshot{Halted: true}); snap != want {
		t.Fatalf("Sync 快照 = %+v，期望 %+v", snap, want)
	}
	// 失联保护已解除，但急停仍拒绝一切转发（含白名单内的方法）。
	for _, m := range []string{mEcho, mEchoStream, mHealth, "/x.y.Z/Do"} {
		wantCode(t, r.s.Admit(m), codes.FailedPrecondition, msgHalted)
	}
	// 急停状态变化时内核推送新的同步：解除急停后恢复转发。
	if snap = r.s.Sync(false); snap != (Snapshot{}) {
		t.Fatalf("Sync = %+v", snap)
	}
	r.wantIsolated(t, false)
	// 再次急停：已在线时同样立即生效，且不需要重新建流。
	_ = r.s.Sync(true)
	wantCode(t, r.s.Admit(mEcho), codes.FailedPrecondition, msgHalted)
}

// 内核可能对同一急停状态重复推送（docs/subsystems/gateway.md“常驻连接、心跳与对账”）：重复同步不改变快照与放行结果。
func TestRepeatedSyncIsIdempotent(t *testing.T) {
	r := newRig(t)
	r.s.OpenHeartbeat()
	for i := range 2 {
		if snap := r.s.Sync(true); snap != (Snapshot{Halted: true}) {
			t.Fatalf("第 %d 次 Sync(true) = %+v", i+1, snap)
		}
		wantCode(t, r.s.Admit(mEcho), codes.FailedPrecondition, msgHalted)
	}
	for i := range 2 {
		if snap := r.s.Sync(false); snap != (Snapshot{}) {
			t.Fatalf("第 %d 次 Sync(false) = %+v", i+1, snap)
		}
		if err := r.s.Admit(mEcho); err != nil {
			t.Fatalf("第 %d 次解除急停后应放行: %v", i+1, err)
		}
	}
}

func TestHaltedSurvivesDisconnectUntilNextSync(t *testing.T) {
	r := newRig(t)
	st := r.s.OpenHeartbeat()
	_ = r.s.Sync(true)
	r.s.Close(st)
	if got := r.s.Snapshot(); got != (Snapshot{Isolated: true, Halted: true}) {
		t.Fatalf("断线后快照 = %+v，已同步的急停状态应保留", got)
	}
	r.s.OpenHeartbeat()
	if got := r.s.Snapshot(); !got.Isolated || !got.Halted {
		t.Fatalf("重连未同步前快照 = %+v", got)
	}
	_ = r.s.Sync(false)
	r.wantIsolated(t, false)
}

func TestExecutionDisabledBlocksAfterRelease(t *testing.T) {
	r := newRig(t)
	r.online(t)
	r.wantIsolated(t, false)
	if err := r.guard.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	if got := r.s.Snapshot(); got != (Snapshot{ExecutionDisabled: true}) {
		t.Fatalf("快照 = %+v", got)
	}
	wantCode(t, r.s.Admit(mEcho), codes.FailedPrecondition, msgDisabled)
	if err := r.guard.SetExecutionDisabled(false); err != nil {
		t.Fatal(err)
	}
	r.wantIsolated(t, false)
}

func TestAdmitPrecedence(t *testing.T) {
	// 失联保护 > 急停 > 本地禁止执行 > 白名单 > 频次。
	tests := []struct {
		name     string
		isolated bool
		halted   bool
		disabled bool
		method   string
		want     codes.Code
		wantMsg  string
	}{
		{"全部成立取失联保护", true, true, true, "/x.y.Z/Do", codes.Unavailable, msgIsolated},
		{"急停与禁止执行取急停", false, true, true, "/x.y.Z/Do", codes.FailedPrecondition, msgHalted},
		{"禁止执行优先于白名单", false, false, true, "/x.y.Z/Do", codes.FailedPrecondition, msgDisabled},
		{"只剩白名单", false, false, false, "/x.y.Z/Do", codes.PermissionDenied, ""},
		{"全部通过", false, false, false, mEchoStream, codes.OK, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			if !tc.isolated {
				r.s.OpenHeartbeat()
				_ = r.s.Sync(tc.halted)
			}
			if tc.isolated && tc.halted { // 先同步出急停再断线，保护态与急停同时成立
				st := r.s.OpenHeartbeat()
				_ = r.s.Sync(true)
				r.s.Close(st)
			}
			if err := r.guard.SetExecutionDisabled(tc.disabled); err != nil {
				t.Fatal(err)
			}
			wantCode(t, r.s.Admit(tc.method), tc.want, tc.wantMsg)
		})
	}
}

func TestAdmitConsumesGuardQuotaOnlyWhenForwarded(t *testing.T) {
	r := newRig(t)
	if _, err := r.guard.Lower(guard.Lowering{MaxCallsPerMinute: ptr(uint32(2))}); err != nil {
		t.Fatal(err)
	}
	// 失联保护期间的调用不占额度。
	for range 10 {
		wantCode(t, r.s.Admit(mEcho), codes.Unavailable, msgIsolated)
	}
	st := r.online(t) // online 内部没有调用 Admit
	wantCode(t, r.s.Admit(mEcho), codes.OK, "")
	wantCode(t, r.s.Admit(mEchoStream), codes.OK, "")
	wantCode(t, r.s.Admit(mHealth), codes.PermissionDenied, "gateway: 超过每分钟调用上限")
	for range int(guard.Window / (5 * time.Second)) { // 一分钟内按 5s 间隔保持心跳，不触发失联保护
		r.clock.Advance(5 * time.Second)
		if err := r.s.Beat(st); err != nil {
			t.Fatal(err)
		}
	}
	wantCode(t, r.s.Admit(mEcho), codes.OK, "")
}

func ptr[T any](v T) *T { return &v }

func TestRejectionCounters(t *testing.T) {
	r := newRig(t)
	_ = r.s.Admit(mEcho) // 保护态 ×2
	_ = r.s.Admit(mEcho)
	r.s.OpenHeartbeat()
	_ = r.s.Sync(true)
	_ = r.s.Admit(mEcho) // 急停 ×1
	_ = r.s.Sync(false)
	_ = r.s.Admit("/x.y.Z/Do") // 白名单 ×1
	if err := r.guard.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	_ = r.s.Admit(mEcho) // 禁止执行 ×1
	if err := r.guard.SetExecutionDisabled(false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.guard.Lower(guard.Lowering{MaxCallsPerMinute: ptr(uint32(1))}); err != nil {
		t.Fatal(err)
	}
	_ = r.s.Admit(mEcho) // 放行
	_ = r.s.Admit(mEcho) // 频次 ×1
	want := Rejections{Isolated: 2, Halted: 1, ExecutionDisabled: 1, NotAllowed: 1, RateLimited: 1}
	if got := r.s.Rejections(); got != want {
		t.Fatalf("Rejections = %+v，期望 %+v", got, want)
	}
}

func TestExecutionDisabledPersistsIntoNewSafety(t *testing.T) {
	// 网关重启后开关保持：用同一份落盘配置重建 Guard 与 Safety，仍拒绝，且重启后初始仍是保护态。
	r := newRig(t)
	r.online(t)
	if err := r.guard.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	g2, err := guard.New(r.st, r.clock)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := New(Config{Guard: g2, Clock: r.clock})
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.Snapshot(); got != (Snapshot{Isolated: true, ExecutionDisabled: true}) {
		t.Fatalf("重启后快照 = %+v", got)
	}
	s2.OpenHeartbeat()
	_ = s2.Sync(false)
	wantCode(t, s2.Admit(mEcho), codes.FailedPrecondition, msgDisabled)
}

// 并发：状态变化返回之后到达的调用一定按新状态裁决（Isolate / Close 之后不会再有放行）。
func TestNoAdmitAfterIsolateReturns(t *testing.T) {
	for range 20 {
		r := newRig(t)
		r.online(t)
		var isolated atomic.Bool
		var leaked atomic.Int64
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					after := isolated.Load() // 先读标志：标志为真则 Isolate 已返回，之后的 Admit 必须被拒
					err := r.s.Admit(mHealth)
					if after && err == nil {
						leaked.Add(1)
					}
				}
			}()
		}
		r.s.Isolate()
		isolated.Store(true)
		time.Sleep(time.Millisecond) // 让 Admit 协程在 Isolate 之后实际跑几轮；断言不依赖这段时间
		close(stop)
		wg.Wait()
		if n := leaked.Load(); n != 0 {
			t.Fatalf("Isolate 返回之后仍放行了 %d 次调用", n)
		}
	}
}

func TestConcurrentLifecycleIsRaceFree(t *testing.T) {
	r := newRig(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				st := r.s.OpenHeartbeat()
				_ = r.s.Beat(st)
				_ = r.s.Sync(i%2 == 0)
				_ = r.s.Admit(mEcho)
				_ = r.s.Snapshot()
				_ = r.s.Rejections()
				r.clock.Advance(time.Millisecond)
				r.s.Close(st)
				if i%10 == 0 {
					r.s.Isolate()
				}
			}
		}()
	}
	wg.Wait()
	r.s.Isolate()
	r.wantIsolated(t, true)
}

// LastHeartbeat 是 gateway 本机管理服务（GetLocalStatus）展示“最近心跳”的来源：
// 从未有过心跳流时不返回时刻；建流与每次心跳都刷新；流超时或关闭后仍保留最近一次的时刻（只是诊断信息）。
func TestLastHeartbeat(t *testing.T) {
	r := newRig(t)
	if at, ok := r.s.LastHeartbeat(); ok || !at.IsZero() {
		t.Fatalf("从未建流时 LastHeartbeat = (%v, %v), 期望 (零值, false)", at, ok)
	}
	st := r.s.OpenHeartbeat()
	opened := r.clock.Now()
	if at, ok := r.s.LastHeartbeat(); !ok || !at.Equal(opened) {
		t.Fatalf("建流后 LastHeartbeat = (%v, %v), 期望 (%v, true)", at, ok, opened)
	}
	r.clock.Advance(5 * time.Second)
	if err := r.s.Beat(st); err != nil {
		t.Fatal(err)
	}
	beat := r.clock.Now()
	if at, ok := r.s.LastHeartbeat(); !ok || !at.Equal(beat) {
		t.Fatalf("心跳后 LastHeartbeat = (%v, %v), 期望 (%v, true)", at, ok, beat)
	}
	r.clock.Advance(time.Hour) // 超时：进入失联保护，但最近一次心跳时刻仍然保留
	r.s.Close(st)
	if at, ok := r.s.LastHeartbeat(); !ok || !at.Equal(beat) {
		t.Fatalf("断开后 LastHeartbeat = (%v, %v), 期望仍为 (%v, true)", at, ok, beat)
	}
	if !r.s.Snapshot().Isolated {
		t.Fatal("断开后应处于失联保护")
	}
}
