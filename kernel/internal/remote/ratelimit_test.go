package remote

import (
	"sync"
	"testing"
	"time"
)

type lockRecorder struct {
	mu  sync.Mutex
	evs []LockoutEvent
}

func (r *lockRecorder) on(ev LockoutEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, ev)
}

func (r *lockRecorder) get() []LockoutEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]LockoutEvent(nil), r.evs...)
}

func newLimiter(cfg LimiterConfig) (*Limiter, *fakeClock, *lockRecorder) {
	clk := &fakeClock{t: time.Unix(0, startNs).UTC()}
	rec := &lockRecorder{}
	cfg.OnLockout = rec.on
	return NewLimiter(clk, cfg), clk, rec
}

func TestLimiterLocksSourceAtThresholdAndRecovers(t *testing.T) {
	l, clk, rec := newLimiter(LimiterConfig{})
	for i := 0; i < DefaultIPThreshold-1; i++ {
		l.Fail("1.1.1.1")
		if _, locked := l.Check("1.1.1.1"); locked {
			t.Fatalf("第 %d 次失败后不应锁定", i+1)
		}
	}
	l.Fail("1.1.1.1")
	wait, locked := l.Check("1.1.1.1")
	if !locked || wait != DefaultLockout {
		t.Fatalf("达到阈值后应锁定 %v，得到 %v / %v", DefaultLockout, wait, locked)
	}
	evs := rec.get()
	if len(evs) != 1 || evs[0].Scope != ScopeIP || evs[0].Source != "1.1.1.1" || evs[0].Failures != DefaultIPThreshold || evs[0].Duration != DefaultLockout {
		t.Fatalf("锁定事件 = %+v", evs)
	}
	if _, locked := l.Check("2.2.2.2"); locked {
		t.Fatal("别的来源不应被锁")
	}
	// 锁定期间的失败不累计、不续期。
	clk.Advance(10 * time.Minute)
	for i := 0; i < 20; i++ {
		l.Fail("1.1.1.1")
	}
	if wait, _ := l.Check("1.1.1.1"); wait != 5*time.Minute {
		t.Fatalf("锁定被续期了：剩余 %v，期望 5m", wait)
	}
	if len(rec.get()) != 1 {
		t.Fatalf("锁定期间不应再触发事件: %+v", rec.get())
	}
	// 时间推进后恢复。
	clk.Advance(5*time.Minute - time.Nanosecond)
	if _, locked := l.Check("1.1.1.1"); !locked {
		t.Fatal("锁定到期前一刻应仍锁定")
	}
	clk.Advance(time.Nanosecond)
	if _, locked := l.Check("1.1.1.1"); locked {
		t.Fatal("锁定到期后应恢复")
	}
	// 恢复后重新从 0 计数：再失败 4 次不锁，第 5 次锁。
	for i := 0; i < DefaultIPThreshold-1; i++ {
		l.Fail("1.1.1.1")
	}
	if _, locked := l.Check("1.1.1.1"); locked {
		t.Fatal("恢复后计数应从 0 开始")
	}
	l.Fail("1.1.1.1")
	if _, locked := l.Check("1.1.1.1"); !locked {
		t.Fatal("恢复后再次达到阈值应再次锁定")
	}
	if len(rec.get()) != 2 {
		t.Fatalf("应有 2 次锁定事件: %+v", rec.get())
	}
}

func TestLimiterFailuresOutsideWindowDoNotCount(t *testing.T) {
	l, clk, _ := newLimiter(LimiterConfig{})
	for i := 0; i < DefaultIPThreshold-1; i++ {
		l.Fail("1.1.1.1")
	}
	clk.Advance(DefaultFailWindow)
	l.Fail("1.1.1.1")
	if _, locked := l.Check("1.1.1.1"); locked {
		t.Fatal("窗口外的旧失败不应计入")
	}
}

func TestLimiterSucceedClearsSourceFailures(t *testing.T) {
	l, _, _ := newLimiter(LimiterConfig{})
	for i := 0; i < DefaultIPThreshold-1; i++ {
		l.Fail("1.1.1.1")
	}
	l.Succeed("1.1.1.1")
	l.Fail("1.1.1.1")
	if _, locked := l.Check("1.1.1.1"); locked {
		t.Fatal("成功应清掉来源的失败计数")
	}
}

func TestLimiterGlobalBucketLocksEveryone(t *testing.T) {
	l, clk, rec := newLimiter(LimiterConfig{IPThreshold: 5, GlobalThreshold: 12})
	// 分散到多个来源，每个来源都低于自己的阈值，总数达到全局阈值。
	for i := 0; i < 12; i++ {
		l.Fail(SourceKey("10.0.0." + string(rune('1'+i%6)) + ":1000"))
	}
	if _, locked := l.Check("203.0.113.9"); !locked {
		t.Fatal("全局桶达到阈值后，从未失败过的来源也应被锁")
	}
	var global int
	for _, ev := range rec.get() {
		if ev.Scope == ScopeGlobal {
			global++
			if ev.Source != "" || ev.Failures != 12 {
				t.Fatalf("全局事件 = %+v", ev)
			}
		}
	}
	if global != 1 {
		t.Fatalf("全局锁定事件 %d 个，期望 1: %+v", global, rec.get())
	}
	clk.Advance(DefaultLockout)
	if _, locked := l.Check("203.0.113.9"); locked {
		t.Fatal("全局锁定到期后应恢复")
	}
}

func TestSourceKey(t *testing.T) {
	cases := map[string]string{
		"1.2.3.4:5678":                   "1.2.3.4",
		"1.2.3.4":                        "1.2.3.4",
		"[::ffff:1.2.3.4]:80":            "1.2.3.4",
		"[2001:db8:1:2:aaaa:bbbb:c:d]:1": "2001:db8:1:2::/64",
		"[2001:db8:1:2:1:2:3:4]:9":       "2001:db8:1:2::/64",
		"[fe80::1%eth0]:1":               "fe80::/64",
		"":                               "unknown",
		"garbage":                        "unknown",
		"example.com:80":                 "unknown",
	}
	for in, want := range cases {
		if got := SourceKey(in); got != want {
			t.Errorf("SourceKey(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 同一 /64 内换地址不能绕过限速；追踪来源数有上限且 Fail-Closed。
func TestLimiterIPv6PrefixAndTrackingCap(t *testing.T) {
	l, _, _ := newLimiter(LimiterConfig{})
	for i := 0; i < DefaultIPThreshold; i++ {
		l.Fail(SourceKey("[2001:db8:5:5::" + string(rune('1'+i)) + "]:1"))
	}
	if _, locked := l.Check(SourceKey("[2001:db8:5:5::ffff]:1")); !locked {
		t.Fatal("同一 /64 内的其他地址也应被锁")
	}

	l2, _, _ := newLimiter(LimiterConfig{MaxTrackedIPs: 2})
	l2.Fail("a")
	l2.Fail("b")
	for i := 0; i < DefaultIPThreshold; i++ {
		l2.Fail("c") // 满了：落入共享的 overflow 桶
	}
	if _, locked := l2.Check("d"); !locked {
		t.Fatal("追踪数满后新来源应共用 overflow 桶并可被锁定")
	}
	if len(l2.ips) > 3 {
		t.Fatalf("追踪表无界增长: %d", len(l2.ips))
	}
}

func TestLimiterConcurrent(t *testing.T) {
	l, _, _ := newLimiter(LimiterConfig{})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				l.Check("1.1.1.1")
				l.Fail("1.1.1.1")
				l.Succeed("2.2.2.2")
			}
		}()
	}
	wg.Wait()
	if _, locked := l.Check("1.1.1.1"); !locked {
		t.Fatal("并发失败后应锁定")
	}
}
