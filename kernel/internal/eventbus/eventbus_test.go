package eventbus

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// failBackstop 只是“本该立刻完成的操作卡死了”时的失败兜底，不是被测的时序：
// 正常路径完全不等待它，所以取值很宽松，不会被高负载 CI 击穿。
const failBackstop = 30 * time.Second

// fakeClock 是手动推进的时钟：每次 Now 返回当前值，由测试用 set 推进。
type fakeClock struct {
	mu       sync.Mutex
	now      time.Time
	autoTick bool // 为真时每次 Now 先推进 1ns
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.autoTick {
		c.now = c.now.Add(time.Nanosecond)
	}
	return c.now
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// newBus 在沙箱里创建总线并在测试结束时关闭它。
func newBus(t *testing.T, opts Options) (*Bus, *testsandbox.Sandbox) {
	t.Helper()
	sb := testsandbox.New(t)
	b := New(opts)
	t.Cleanup(b.Close)
	return b, sb
}

// drain 取出通道中当前已缓冲的全部事件，不等待。
func drain(ch <-chan Event) []Event {
	var out []Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

func mustPanic(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s: 期望 panic，实际没有", name)
		}
	}()
	fn()
}

func TestPrefixMatchesOnDotBoundary(t *testing.T) {
	tests := []struct {
		prefix, topic string
		want          bool
	}{
		{"scheduler", "scheduler.run.finished", true},
		{"scheduler", "scheduler", true},
		{"scheduler", "schedulerx.a", false},
		{"scheduler", "schedulerx", false},
		{"scheduler", "sched", false},
		{"scheduler", "plugin.state", false},
		{"scheduler.run", "scheduler.run.finished", true},
		{"scheduler.run", "scheduler.runx", false},
		{"scheduler.run", "scheduler", false},
		{"scheduler.run", "scheduler.other.run", false},
		{"scheduler.run.finished", "scheduler.run", false},
		{"", "scheduler.run.finished", true},
		{"", "a", true},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%q/%q", tc.prefix, tc.topic), func(t *testing.T) {
			b, _ := newBus(t, Options{})
			sub := b.Subscribe(tc.prefix, 4)
			b.Publish(Event{Topic: tc.topic})
			got := len(drain(sub.C())) == 1
			if got != tc.want {
				t.Fatalf("前缀 %q 对 Topic %q：匹配=%v，期望 %v", tc.prefix, tc.topic, got, tc.want)
			}
			if sub.Dropped() != 0 {
				t.Fatalf("Dropped=%d，期望 0", sub.Dropped())
			}
		})
	}
}

func TestInvalidTopicAndPrefixPanic(t *testing.T) {
	bad := []string{
		"", ".", "a.", ".a", "a..b", "A", "Scheduler.run", "a b", "a-b", "a.b-c",
		"1a", "a.1b", "_a", "a._b", "中文", "a.中", "a\x00", "a/b",
	}
	b, _ := newBus(t, Options{})
	for _, s := range bad {
		mustPanic(t, fmt.Sprintf("Publish(%q)", s), func() { b.Publish(Event{Topic: s}) })
		if s != "" { // 空串是合法的订阅前缀（订阅全部）
			mustPanic(t, fmt.Sprintf("Subscribe(%q)", s), func() { b.Subscribe(s, 1) })
		}
	}
	mustPanic(t, "Subscribe buffer=0", func() { b.Subscribe("a", 0) })
	mustPanic(t, "Subscribe buffer=-1", func() { b.Subscribe("a", -1) })

	// 合法写法不得 panic。
	for _, s := range []string{"a", "a.b", "scheduler.run.finished", "a_b.c1.d_2", "plugin.state"} {
		b.Publish(Event{Topic: s})
		b.Subscribe(s, 1).Close()
	}

	// 非法 Topic 的 panic 先于“总线已关闭”的空操作：错误不能因关闭而被静默吞掉。
	b.Close()
	mustPanic(t, "关闭后 Publish(非法)", func() { b.Publish(Event{Topic: "A"}) })
	mustPanic(t, "关闭后 Subscribe(非法前缀)", func() { b.Subscribe("a.", 1) })
}

func TestPublishStampsTsNsFromInjectedClock(t *testing.T) {
	clk := &fakeClock{now: time.Unix(1_700_000_000, 123)}
	b, _ := newBus(t, Options{Clock: clk})
	sub := b.Subscribe("", 4)

	// 调用方传入的 TsNs 被覆盖。
	b.Publish(Event{Topic: "a", TsNs: 42, Payload: "p1"})
	clk.set(time.Unix(1_700_000_005, 999))
	b.Publish(Event{Topic: "a.b", Payload: "p2"})

	got := drain(sub.C())
	want := []Event{
		{Topic: "a", TsNs: 1_700_000_000*int64(time.Second) + 123, Payload: "p1"},
		{Topic: "a.b", TsNs: 1_700_000_005*int64(time.Second) + 999, Payload: "p2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("事件 = %+v，期望 %+v", got, want)
	}
}

func TestDefaultClockIsSystemClock(t *testing.T) {
	b, _ := newBus(t, Options{})
	sub := b.Subscribe("", 1)
	before := time.Now().UnixNano()
	b.Publish(Event{Topic: "a"})
	after := time.Now().UnixNano()
	got := drain(sub.C())
	if len(got) != 1 || got[0].TsNs < before || got[0].TsNs > after {
		t.Fatalf("默认时钟的 TsNs = %+v，期望落在 [%d, %d]", got, before, after)
	}
}

func TestPayloadIsSharedNotCopied(t *testing.T) {
	b, _ := newBus(t, Options{})
	s1, s2 := b.Subscribe("", 1), b.Subscribe("", 1)
	p := &struct{ n int }{n: 1}
	b.Publish(Event{Topic: "a", Payload: p})
	e1, e2 := <-s1.C(), <-s2.C()
	if e1.Payload != any(p) || e2.Payload != any(p) {
		t.Fatalf("Payload 应为同一个引用（总线不深拷贝）")
	}
}

// 永不读取的订阅者不拖慢发布者，也不影响其他订阅者；不靠 sleep：发布在后台协程里进行，
// 卡死则由 failBackstop 报失败。
func TestNeverReadingSubscriberDoesNotBlockPublish(t *testing.T) {
	const n = 1000
	b, sb := newBus(t, Options{})
	stuck := b.Subscribe("", 1) // 永不读取，缓冲 1
	healthy := b.Subscribe("", n)

	done := make(chan struct{})
	sb.Go("publisher", func(_ context.Context) {
		defer close(done)
		for i := 0; i < n; i++ {
			b.Publish(Event{Topic: "a.b", Payload: i})
		}
	})
	select {
	case <-done:
	case <-time.After(failBackstop):
		// 先把被卡住的发布协程放走，否则清理阶段的 Bus.Close 也会因锁被占而卡死，
		// 失败会变成整个测试进程超时而不是一条清晰的失败信息。
		go func() {
			for range stuck.C() {
			}
		}()
		<-done
		t.Fatalf("Publish 被永不读取的订阅者阻塞")
	}

	if got, want := stuck.Dropped(), uint64(n-1); got != want {
		t.Fatalf("永不读取的订阅 Dropped=%d，期望 %d", got, want)
	}
	if healthy.Dropped() != 0 {
		t.Fatalf("正常订阅 Dropped=%d，期望 0", healthy.Dropped())
	}
	evs := drain(healthy.C())
	if len(evs) != n {
		t.Fatalf("正常订阅收到 %d 条，期望 %d", len(evs), n)
	}
	for i, e := range evs {
		if e.Payload != i {
			t.Fatalf("正常订阅第 %d 条 Payload=%v，顺序被打乱", i, e.Payload)
		}
	}
}

func TestDroppedCountsNewestAndRecovers(t *testing.T) {
	b, _ := newBus(t, Options{})
	small := b.Subscribe("a", 3)
	big := b.Subscribe("a", 100)
	other := b.Subscribe("b", 1) // 前缀不匹配：不收到、也不计丢弃

	for i := 0; i < 10; i++ {
		b.Publish(Event{Topic: "a.x", Payload: i})
	}
	if small.Dropped() != 7 {
		t.Fatalf("Dropped=%d，期望 7", small.Dropped())
	}
	// 丢新保旧：缓冲里保留的是最早的 3 条。
	got := drain(small.C())
	if len(got) != 3 || got[0].Payload != 0 || got[1].Payload != 1 || got[2].Payload != 2 {
		t.Fatalf("缓冲内容 = %+v，期望 Payload 0,1,2", got)
	}
	if big.Dropped() != 0 || len(drain(big.C())) != 10 {
		t.Fatalf("大缓冲订阅不应受影响")
	}
	if other.Dropped() != 0 || len(drain(other.C())) != 0 {
		t.Fatalf("前缀不匹配的订阅不应收到事件或计入丢弃")
	}

	// 读空后恢复投递；累计数保持不变且继续累加。
	b.Publish(Event{Topic: "a", Payload: 10})
	got = drain(small.C())
	if len(got) != 1 || got[0].Payload != 10 || small.Dropped() != 7 {
		t.Fatalf("恢复后 got=%+v Dropped=%d，期望收到 Payload=10 且 Dropped 仍为 7", got, small.Dropped())
	}
}

// 多个发布者并发：每个订阅者内每个发布者的事件保持各自的发布顺序，且所有订阅者看到同一个全序。
func TestOrderPerPublisherAndSameTotalOrder(t *testing.T) {
	const pubs, per = 8, 200
	b, sb := newBus(t, Options{Clock: &fakeClock{now: time.Unix(1_700_000_000, 0), autoTick: true}})
	s1 := b.Subscribe("", pubs*per)
	s2 := b.Subscribe("job", pubs*per)

	type payload struct{ pub, seq int }
	var wg sync.WaitGroup
	for p := 0; p < pubs; p++ {
		wg.Add(1)
		sb.Go(fmt.Sprintf("pub-%d", p), func(_ context.Context) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				b.Publish(Event{Topic: "job.tick", Payload: payload{p, i}})
			}
		})
	}
	wg.Wait()

	e1, e2 := drain(s1.C()), drain(s2.C())
	if len(e1) != pubs*per || s1.Dropped() != 0 || s2.Dropped() != 0 {
		t.Fatalf("收到 %d 条，Dropped=%d/%d，期望 %d 条且无丢弃", len(e1), s1.Dropped(), s2.Dropped(), pubs*per)
	}
	if !reflect.DeepEqual(e1, e2) {
		t.Fatalf("两个订阅者看到的序列不一致")
	}
	next := make([]int, pubs)
	var last int64
	for _, e := range e1 {
		pl := e.Payload.(payload)
		if pl.seq != next[pl.pub] {
			t.Fatalf("发布者 %d 的事件乱序：得到 seq=%d，期望 %d", pl.pub, pl.seq, next[pl.pub])
		}
		next[pl.pub]++
		if e.TsNs <= last { // 假时钟每次严格递增，所以投递顺序上的 TsNs 必须严格递增
			t.Fatalf("TsNs 在投递顺序上未严格递增：%d <= %d", e.TsNs, last)
		}
		last = e.TsNs
	}
}

func TestSubscriptionCloseBehaviour(t *testing.T) {
	b, _ := newBus(t, Options{})
	s := b.Subscribe("a", 2)
	keep := b.Subscribe("a", 16)

	b.Publish(Event{Topic: "a", Payload: 1})
	s.Close()
	s.Close() // 幂等

	// 关闭前已缓冲的事件仍可读完，之后通道已关闭。
	ev, ok := <-s.C()
	if !ok || ev.Payload != 1 {
		t.Fatalf("关闭前缓冲的事件应仍可读：%+v ok=%v", ev, ok)
	}
	if _, ok := <-s.C(); ok {
		t.Fatalf("缓冲读完后通道应已关闭")
	}

	// 关闭后不再投递，也不计入 Dropped（即使缓冲区本来也满了）。
	for i := 0; i < 10; i++ {
		b.Publish(Event{Topic: "a", Payload: i})
	}
	if s.Dropped() != 0 {
		t.Fatalf("关闭后的订阅 Dropped=%d，期望 0", s.Dropped())
	}
	if got := len(drain(keep.C())); got != 11 {
		t.Fatalf("其他订阅应不受影响，收到 %d 条，期望 11", got)
	}

	// 已丢弃的计数在关闭后仍可读取。
	full := b.Subscribe("", 1)
	b.Publish(Event{Topic: "x"})
	b.Publish(Event{Topic: "x"})
	full.Close()
	if full.Dropped() != 1 {
		t.Fatalf("关闭后 Dropped=%d，期望 1", full.Dropped())
	}
}

func TestBusCloseBehaviour(t *testing.T) {
	b, _ := newBus(t, Options{})
	s1, s2 := b.Subscribe("", 2), b.Subscribe("a", 2)
	b.Publish(Event{Topic: "a", Payload: 1})

	b.Close()
	b.Close() // 幂等

	for _, s := range []*Subscription{s1, s2} {
		if ev, ok := <-s.C(); !ok || ev.Payload != 1 {
			t.Fatalf("总线关闭前缓冲的事件应仍可读：%+v ok=%v", ev, ok)
		}
		if _, ok := <-s.C(); ok {
			t.Fatalf("总线关闭后通道应已关闭")
		}
		s.Close() // 总线关闭之后关闭订阅：不 panic，幂等
	}

	b.Publish(Event{Topic: "a", Payload: 2}) // 空操作：不 panic、不投递
	if s1.Dropped() != 0 || s2.Dropped() != 0 {
		t.Fatalf("总线关闭后 Publish 不应计入 Dropped")
	}

	// 关闭后订阅得到一个已关闭的订阅，而不是永远等不到事件的通道。
	late := b.Subscribe("", 1)
	select {
	case _, ok := <-late.C():
		if ok {
			t.Fatalf("总线关闭后的订阅不应收到事件")
		}
	default:
		t.Fatalf("总线关闭后的订阅通道应已关闭")
	}
	late.Close()
}

func TestSubscribeAfterPublishSeesOnlyLaterEvents(t *testing.T) {
	b, _ := newBus(t, Options{})
	b.Publish(Event{Topic: "a", Payload: 1})
	s := b.Subscribe("", 4)
	b.Publish(Event{Topic: "a", Payload: 2})
	got := drain(s.C())
	if len(got) != 1 || got[0].Payload != 2 {
		t.Fatalf("got=%+v，晚到订阅者只应看到订阅之后的事件", got)
	}
}

// 多 goroutine 同时 Publish / Subscribe / Close / Bus.Close：-race 下无数据竞争、无 panic、无死锁。
func TestConcurrentUse(t *testing.T) {
	const workers, rounds = 8, 200
	b, sb := newBus(t, Options{})

	var wg sync.WaitGroup
	start := make(chan struct{})
	spawn := func(name string, fn func()) {
		wg.Add(1)
		sb.Go(name, func(_ context.Context) {
			defer wg.Done()
			<-start
			fn()
		})
	}
	for w := 0; w < workers; w++ {
		spawn(fmt.Sprintf("publish-%d", w), func() {
			for i := 0; i < rounds; i++ {
				b.Publish(Event{Topic: "a.b", Payload: i})
				b.Publish(Event{Topic: "c", Payload: i})
			}
		})
		spawn(fmt.Sprintf("subscribe-%d", w), func() {
			for i := 0; i < rounds; i++ {
				s := b.Subscribe([]string{"", "a", "a.b", "c"}[i%4], 1+i%3)
				drain(s.C())
				_ = s.Dropped()
				s.Close()
				s.Close()
			}
		})
		spawn(fmt.Sprintf("reader-%d", w), func() {
			s := b.Subscribe("", 4)
			defer s.Close()
			for range s.C() { // 读到总线关闭为止
			}
		})
	}
	spawn("closer", func() { b.Close() })
	close(start)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(failBackstop):
		t.Fatalf("并发使用死锁")
	}
}
