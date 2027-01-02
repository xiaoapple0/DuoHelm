package intraday

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
)

func TestSessionSchedule(t *testing.T) {
	h := started(t, bj(8, 58, 30), symA)
	h.noStream()
	if _, err := h.svc.Quote(symA); !errors.Is(err, ErrNoSession) {
		t.Errorf("开盘前: %v", err)
	}
	h.run(bj(8, 59, 59))
	h.noStream()
	h.run(bj(9, 0, 0))
	s, list := h.stream()
	if !slices.Equal(list, []string{symA.String()}) {
		t.Errorf("订阅列表 = %v", list)
	}
	h.live(s)
	if st := h.svc.Status(); st.Phase != PhaseRunning || st.Date != monday || st.Final || !st.StreamOpen {
		t.Errorf("状态 = %+v", st)
	}
	h.run(bj(15, 4, 59))
	if st := h.svc.Status(); st.Phase != PhaseRunning || st.Final {
		t.Errorf("15:04:59 状态 = %+v", st)
	}
	h.run(bj(15, 5, 0))
	h.cancelled(s)
	if st := h.svc.Status(); st.Phase != PhaseClosed || !st.Final || st.StreamOpen {
		t.Errorf("15:05 状态 = %+v", st)
	}
	// 定稿后时间调回也不再开始。
	h.wake(bj(10, 0, 0), 2*time.Minute)
	h.noStream()
	if st := h.svc.Status(); st.Phase != PhaseClosed || !st.Final {
		t.Errorf("时间调回后状态 = %+v", st)
	}
	// 次日重新开始，替换前一天的账本。
	h.wake(clockAt(tuesday, 8, 59, 0), 2*time.Minute)
	h.stream()
	if st := h.svc.Status(); st.Phase != PhaseRunning || st.Date != tuesday || st.Final {
		t.Errorf("次日状态 = %+v", st)
	}
}

func TestSessionMiddayStartAndHoliday(t *testing.T) {
	t.Run("盘中启动立即开始", func(t *testing.T) {
		h := started(t, bj(10, 30, 0), symA)
		h.stream()
	})
	t.Run("节假日不开始", func(t *testing.T) {
		h := newHarness(t, bj(10, 30, 0), nil, symA)
		h.cal.holiday = nil
		saturday := clockAt(monday.AddDays(5), 10, 0, 0)
		h.clock.set(saturday)
		h.start()
		h.run(saturday.Add(3 * time.Minute))
		h.noStream()
		if st := h.svc.Status(); st.Phase != PhaseIdle || st.Date.IsValid() {
			t.Errorf("状态 = %+v", st)
		}
	})
}

func TestUnknownCalendarBlocksSession(t *testing.T) {
	h := newHarness(t, bj(10, 0, 0), nil, symA)
	if _, err := h.svc.Quote(symA); !errors.Is(err, ErrUnknown) {
		t.Errorf("没有启动: %v", err)
	}
	h.cal.setUnknown(errors.New("日历缺失"))
	h.start()
	h.run(bj(10, 10, 0))
	h.noStream()
	st := h.svc.Status()
	if st.Phase != PhaseCalendarUnknown || st.LastError == nil {
		t.Errorf("状态 = %+v", st)
	}
	if _, err := h.svc.Quote(symA); !errors.Is(err, ErrUnknown) {
		t.Errorf("日历未知: %v", err)
	}
	if n := h.logs.count("交易日历未知"); n != 1 {
		t.Errorf("同一天只告警一次，实际 %d 次", n)
	}
	h.cal.setUnknown(nil)
	h.run(bj(10, 11, 0))
	h.stream()
}

func TestQueryResultsByState(t *testing.T) {
	h := newHarness(t, bj(10, 0, 0), nil, symB)
	h.uni.snap.IndexReady = false
	h.start()
	s, _ := h.stream()
	h.live(s, symB)
	if _, err := h.svc.Quote(symB); err != nil {
		t.Errorf("名单里的证券: %v", err)
	}
	for name, call := range map[string]func() error{
		"Quote":      func() error { _, err := h.svc.Quote(symA); return err },
		"MinuteBars": func() error { _, _, err := h.svc.MinuteBars(symA); return err },
		"Gaps":       func() error { _, _, err := h.svc.Gaps(ctx, symA); return err },
	} {
		if err := call(); !errors.Is(err, ErrUnknown) {
			t.Errorf("%s 成分股未知: %v", name, err)
		}
	}
	h.universe(func(u *fakeUniverse) {
		u.update(universe.Snapshot{IndexReady: true, Index: []marketdata.Symbol{symC}, Watchlist: []marketdata.Symbol{symB}})
	})
	if _, err := h.svc.Quote(symA); !errors.Is(err, ErrNotSubscribed) {
		t.Errorf("不在名单: %v", err)
	}
	// 周末返回上一交易日的数据和日期。
	h.run(bj(10, 0, 30))
	h.wake(clockAt(monday.AddDays(5), 10, 0, 0), 2*time.Second)
	date, _, err := h.svc.Gaps(ctx, symB)
	if err != nil || date != monday {
		t.Errorf("周末 Gaps: %v %v", date, err)
	}
	if date, _, err := h.svc.MinuteBars(symB); err != nil || date != monday {
		t.Errorf("周末 MinuteBars: %v %v", date, err)
	}
	if st := h.svc.Status(); st.Phase != PhaseIdle || st.Date != monday || !st.Final {
		t.Errorf("周末状态 = %+v", st)
	}

	holiday := newHarness(t, bj(10, 0, 0), nil, symA)
	holiday.clock.set(clockAt(monday.AddDays(5), 10, 0, 0))
	holiday.start()
	if _, err := holiday.svc.Quote(symA); !errors.Is(err, ErrNoSession) {
		t.Errorf("非交易日: %v", err)
	}
}

func TestClosedMinutesAreSaved(t *testing.T) {
	h := started(t, bj(10, 29, 50), symA)
	s, _ := h.stream()
	h.live(s, symA)
	h.run(bj(10, 29, 56))
	h.quoteNow(s, symA, 100_000, 100)
	h.run(bj(10, 30, 10))
	h.quoteNow(s, symA, 101_000, 300)
	h.run(bj(10, 31, 2))
	if _, ok := h.stored(symA)["10:30"]; ok {
		t.Fatal("10:31:02 时 10:30 还没走完，不应写入")
	}
	h.run(bj(10, 31, 3))
	got := h.stored(symA)
	bar, ok := got["10:30"]
	if !ok {
		t.Fatalf("10:31:03 应写入 10:30: %v", got)
	}
	if bar.Status != barstore.StatusComputed || bar.Open != 101_000 || bar.Close != 101_000 || bar.Volume != 200 {
		t.Errorf("10:30 = %+v", bar)
	}
	if _, ok := got["10:29"]; ok || len(got) != 1 {
		t.Errorf("不完整的分钟不应写入: %v", got)
	}
}

// closing 把证券带到 at 附近的收盘或停机场景：from 起生效，依次在给定时刻推快照。
func feed(h *harness, s *fakeStream, sym marketdata.Symbol, at ...time.Time) {
	h.t.Helper()
	for i, when := range at {
		h.run(when)
		h.quoteNow(s, sym, 100_000+int64(i)*100, 100*int64(i+1))
	}
}

func TestPlannedCloseKeepsLastMinute(t *testing.T) {
	h := started(t, bj(14, 57, 50), symA, symB, symC)
	s, _ := h.stream()
	all := []marketdata.Symbol{symA, symB, symC}
	h.push(s, statusMsg(conn(1, all, symA, symB)))
	feed(h, s, symB, bj(14, 58, 0))
	h.push(s, statusMsg(conn(1, all, symA))) // symB 中断
	feed(h, s, symA, bj(14, 58, 30), bj(14, 59, 58))
	h.run(bj(15, 5, 0))
	h.cancelled(s)
	h.noStream()
	if _, ok := h.stored(symA)["14:59"]; !ok {
		t.Errorf("14:59 应完整落库: %v", h.stored(symA))
	}
	if h.gap(symA, "14:59") {
		t.Errorf("14:59 不应是缺口: %v", h.gaps(symA))
	}
	for sym, want := range map[marketdata.Symbol]QuoteState{symA: QuoteClosed, symB: QuoteInterrupted, symC: QuoteWaiting} {
		if got := h.state(sym); got != want {
			t.Errorf("%s 收盘状态 = %s，期望 %s", sym, got, want)
		}
	}
	if st := h.svc.Status(); !st.Final || st.Unsaved != 0 {
		t.Errorf("状态 = %+v", st)
	}
}

func TestCloseIsNotAnInterruption(t *testing.T) {
	// upTo1030 让 symA 从 10:28:50 起生效，10:29 完整，最后一份快照在 10:30:58。
	upTo1030 := func(t *testing.T) (*harness, *fakeStream) {
		h := started(t, bj(10, 28, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 30), bj(10, 30, 58))
		return h, s
	}
	absent := func(t *testing.T, h *harness, minute string) {
		t.Helper()
		if _, ok := h.stored(symA)[minute]; ok {
			t.Errorf("%s 不应落库: %v", minute, h.stored(symA))
		}
	}
	present := func(t *testing.T, h *harness, minute string) {
		t.Helper()
		if _, ok := h.stored(symA)[minute]; !ok {
			t.Errorf("%s 应落库: %v", minute, h.stored(symA))
		}
	}
	t.Run("走完后停机", func(t *testing.T) {
		h, _ := upTo1030(t)
		h.clock.set(bj(10, 31, 4))
		absent(t, h, "10:30")
		if err := h.close(); err != nil {
			t.Fatal(err)
		}
		present(t, h, "10:30")
		absent(t, h, "10:31")
		if st := h.svc.Status(); st.Unsaved != 0 {
			t.Errorf("状态 = %+v", st)
		}
	})
	t.Run("对方断线", func(t *testing.T) {
		h, s := upTo1030(t)
		h.clock.set(bj(10, 31, 4))
		h.breaks(s, io.EOF)
		if !h.gap(symA, "10:30") {
			t.Errorf("断线后 10:30 应是缺口: %v", h.gaps(symA))
		}
		if err := h.close(); err != nil {
			t.Fatal(err)
		}
		absent(t, h, "10:30")
		present(t, h, "10:29")
	})
	t.Run("没走完就停机", func(t *testing.T) {
		h, _ := upTo1030(t)
		h.clock.set(bj(10, 31, 1))
		if err := h.close(); err != nil {
			t.Fatal(err)
		}
		absent(t, h, "10:30")
		present(t, h, "10:29")

		again := newHarness(t, bj(10, 31, 10), h.bars.Bars, symA)
		again.start()
		again.stream()
		if !again.gap(symA, "10:30") || again.gap(symA, "10:29") {
			t.Errorf("重启后缺口应含 10:30、不含库里已有的 10:29: %v", again.gaps(symA))
		}
	})
	t.Run("下一分钟已有成交", func(t *testing.T) {
		h, s := upTo1030(t)
		h.run(bj(10, 31, 0).Add(500 * time.Millisecond))
		h.quoteNow(s, symA, 102_000, 900)
		h.clock.set(bj(10, 31, 1))
		absent(t, h, "10:30")
		if err := h.close(); err != nil {
			t.Fatal(err)
		}
		present(t, h, "10:30")
		absent(t, h, "10:31")
	})
}

func TestPlannedCloseHonorsPendingDisconnect(t *testing.T) {
	h := started(t, bj(14, 57, 50), symA, symB)
	s, _ := h.stream()
	h.live(s, symA, symB)
	feed(h, s, symA, bj(14, 58, 0), bj(14, 59, 30))
	h.run(bj(15, 4, 55))
	// 让主循环停在 15:04:59 的那次检查之后，断线消息在缓冲里等着，时间到 15:05。
	reached, release := h.hold("tick")
	h.clock.advance(4 * time.Second)
	receive(t, reached)
	for len(s.waiting) > 0 {
		<-s.waiting
	}
	h.offer(s, statusMsg(conn(1, []marketdata.Symbol{symA, symB}, symB)))
	<-s.waiting // 接收协程已经把消息放进缓冲
	h.clock.set(bj(15, 5, 0))
	release()
	h.cancelled(s)
	// 消息可能由事件分支处理，也可能在收尾里处理掉，等定稿即可。
	h.until("账本定稿", func() bool { return h.svc.Status().Final })
	if got := h.state(symA); got != QuoteInterrupted {
		t.Errorf("等待中的真实断线应仍标为中断: %s", got)
	}
	if got := h.state(symB); got != QuoteWaiting {
		t.Errorf("symB = %s", got)
	}
}

func TestLateStartReportsGaps(t *testing.T) {
	saved := func(sym marketdata.Symbol, at time.Time) marketdata.Bar { return bar(sym, at, 100_000) }
	check := func(t *testing.T, h *harness) {
		t.Helper()
		h.noStream()
		st := h.svc.Status()
		if st.Phase != PhaseClosed || !st.Final || h.bars.putCount() != 0 {
			t.Errorf("状态 = %+v，写入 %d 次", st, h.bars.putCount())
		}
		if got := h.gaps(symA); len(got) != 238 || slices.Contains(got, "10:30") || slices.Contains(got, "10:31") {
			t.Errorf("缺口应是 240 分钟去掉库里已有的: %d 个", len(got))
		}
		h.universe(func(u *fakeUniverse) {
			u.update(universe.Snapshot{IndexReady: true, Index: []marketdata.Symbol{symC}, Watchlist: []marketdata.Symbol{symA}})
		})
		if got := h.gaps(symC); len(got) != 240 {
			t.Errorf("稍后到达的成分股缺口 = %d", len(got))
		}
		if h.bars.putCount() != 0 {
			t.Errorf("定稿后不应写库")
		}
	}
	prepare := func(t *testing.T, at time.Time) *harness {
		bars := newBars(t)
		if err := bars.PutMinuteBars(ctx, barstore.StatusComputed, []marketdata.Bar{saved(symA, bj(10, 30, 0))}); err != nil {
			t.Fatal(err)
		}
		if err := bars.PutMinuteBars(ctx, barstore.StatusCorrected, []marketdata.Bar{saved(symA, bj(10, 31, 0))}); err != nil {
			t.Fatal(err)
		}
		h := newHarness(t, at, bars, symA)
		h.uni.snap.IndexReady = false
		return h
	}
	t.Run("15:05 之后启动", func(t *testing.T) {
		h := prepare(t, bj(16, 0, 0))
		h.start()
		check(t, h)
		if h.logs.count("成分股未知，只统计了自选") != 1 || h.logs.count("缺口汇总") != 2 {
			t.Errorf("汇总日志应写两次、第一次注明成分股未知:\n%s", h.logs.String())
		}
	})
	t.Run("日历在 15:05 之后才补上", func(t *testing.T) {
		h := prepare(t, bj(14, 0, 0))
		h.cal.setUnknown(errors.New("日历缺失"))
		h.start()
		h.run(bj(15, 30, 0))
		h.cal.setUnknown(nil)
		h.run(bj(15, 31, 0))
		check(t, h)
	})
}

func TestNeverActiveSymbolsHaveGaps(t *testing.T) {
	t.Run("一个连接全天未生效", func(t *testing.T) {
		h := started(t, bj(9, 0, 0), symA, symB)
		s, _ := h.stream()
		down := conn(1, []marketdata.Symbol{symA})
		down.State = 1 // CONNECTING
		h.push(s, statusMsg(down, conn(2, []marketdata.Symbol{symB}, symB)))
		feed(h, s, symB, bj(9, 20, 0))
		h.run(bj(15, 5, 0))
		if got := h.gaps(symA); len(got) != 240 {
			t.Errorf("从未生效的缺口 = %d", len(got))
		}
		if got := h.gaps(symB); len(got) >= 240 {
			t.Errorf("另一个连接不受影响: %d", len(got))
		}
		if h.logs.count("never_active=1") != 1 {
			t.Errorf("汇总应计入从未生效的证券:\n%s", h.logs.String())
		}
	})
	t.Run("流全天打不开", func(t *testing.T) {
		h := newHarness(t, bj(9, 0, 0), nil, symA, symB)
		h.setOpenErr(errors.New("插件没有启用"))
		h.start()
		h.run(bj(15, 5, 0))
		for _, sym := range []marketdata.Symbol{symA, symB} {
			if got := h.gaps(sym); len(got) != 240 {
				t.Errorf("%s 缺口 = %d", sym, len(got))
			}
		}
		st := h.svc.Status()
		if st.LastError == nil || h.logs.count("symbols_with_gaps=2") != 1 || h.logs.count("minutes=480") != 1 {
			t.Errorf("状态 = %+v\n%s", st, h.logs.String())
		}
		// 每天同一原因只告警一次；09:25 仍没有生效时告警。
		if h.logs.count("订阅流结束") != 1 || h.logs.count("09:25 仍没有任何代码生效") != 1 {
			t.Errorf("告警次数不对:\n%s", h.logs.String())
		}
	})
}

func TestSessionAcrossDays(t *testing.T) {
	// asleep 让 symA 从 10:28:50 起生效，最后在 10:30:20 停下。
	asleep := func(t *testing.T) (*harness, *fakeStream) {
		h := started(t, bj(10, 28, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 15))
		h.run(bj(10, 30, 20))
		return h, s
	}
	monFull := func(t *testing.T, h *harness) {
		t.Helper()
		got := h.stored(symA)
		if _, ok := got["10:29"]; !ok {
			t.Errorf("10:29 应落库: %v", got)
		}
		if _, ok := got["10:30"]; ok {
			t.Errorf("10:30 不应落库: %v", got)
		}
	}
	t.Run("次日盘中唤醒", func(t *testing.T) {
		h, s := asleep(t)
		h.wake(clockAt(tuesday, 10, 0, 0), 2*time.Second)
		h.cancelled(s)
		next, _ := h.stream()
		monFull(t, h)
		st := h.svc.Status()
		if st.Date != tuesday || st.Final || st.Phase != PhaseRunning {
			t.Fatalf("状态 = %+v", st)
		}
		h.run(clockAt(tuesday, 10, 0, 5)) // 09:59 到 10:00:03 才走完
		got := h.gaps(symA)
		if len(got) == 0 || got[0] != "09:30" || !slices.Contains(got, "09:59") || slices.Contains(got, "10:30") {
			t.Errorf("新账本的缺口 = %v", got)
		}
		if got := h.state(symA); got != QuoteWaiting {
			t.Errorf("新账本的行情状态 = %s", got)
		}
		h.live(next, symA)
		h.quoteNow(next, symA, 100_000, 50)
		if _, bars, err := h.svc.MinuteBars(symA); err != nil || len(bars) != 1 || bars[0].TradeDate != tuesday {
			t.Errorf("新账本只含次日数据: %v %v", bars, err)
		}
	})
	for _, tc := range []struct {
		name  string
		wake  time.Time
		date  int // 唤醒后账本日期相对周一的天数
		phase Phase
	}{
		{"次日 09:00 前", clockAt(tuesday, 8, 0, 0), 0, PhaseIdle},
		{"非交易日", clockAt(monday.AddDays(5), 10, 0, 0), 0, PhaseIdle},
		{"次日 15:05 之后", clockAt(tuesday, 16, 0, 0), 1, PhaseClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s := asleep(t)
			h.wake(tc.wake, 2*time.Second)
			h.cancelled(s)
			h.noStream()
			monFull(t, h)
			st := h.svc.Status()
			if st.Date != monday.AddDays(tc.date) || !st.Final || st.Phase != tc.phase {
				t.Errorf("状态 = %+v", st)
			}
			if tc.date == 0 {
				if got := h.state(symA); got != QuoteInterrupted {
					t.Errorf("跨日的实时行情应变为中断: %s", got)
				}
				if !h.gap(symA, "10:30") || !h.gap(symA, "14:59") {
					t.Errorf("前一天账本仍可查询: %v", h.gaps(symA))
				}
			}
		})
	}
	t.Run("收尾写入重试期间跨日", func(t *testing.T) {
		h := started(t, bj(14, 57, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(14, 58, 0), bj(14, 59, 30))
		h.bars.set(func(b *testBars) { b.putErr = func([]marketdata.Bar) error { return errors.New("库忙") } })
		h.run(bj(15, 5, 30))
		if st := h.svc.Status(); st.Final || st.Unsaved == 0 || st.Phase != PhaseRunning {
			t.Fatalf("写入结束之前仍是运行中: %+v", st)
		}
		h.wake(clockAt(tuesday, 10, 0, 0), 2*time.Second)
		h.stream()
		if st := h.svc.Status(); st.Date != tuesday || st.Unsaved != 0 {
			t.Errorf("前一天写入失败时当天仍能开始: %+v", st)
		}
		if h.logs.count("前一天的 1 分钟线写入失败，放弃") != 1 {
			t.Errorf("应写明放弃:\n%s", h.logs.String())
		}
	})
	t.Run("放弃写入的分钟仍是缺口", func(t *testing.T) {
		h := started(t, bj(14, 57, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(14, 58, 0), bj(14, 59, 30))
		h.bars.set(func(b *testBars) { b.putErr = func([]marketdata.Bar) error { return errors.New("库忙") } })
		h.run(bj(15, 5, 30))
		h.wake(clockAt(tuesday, 8, 0, 0), 2*time.Second) // 前一天的账本仍可查询
		if st := h.svc.Status(); st.Date != monday || !st.Final || !h.gap(symA, "14:59") {
			t.Errorf("状态 = %+v，缺口 = %v", st, h.gaps(symA))
		}
	})
	t.Run("前一天写入失败", func(t *testing.T) {
		h, _ := asleep(t)
		h.bars.set(func(b *testBars) { b.putErr = func([]marketdata.Bar) error { return errors.New("库忙") } })
		h.run(bj(10, 30, 59))
		h.wake(clockAt(tuesday, 10, 0, 0), 2*time.Second)
		h.stream()
		if st := h.svc.Status(); st.Date != tuesday || st.Unsaved != 0 {
			t.Errorf("状态 = %+v", st)
		}
	})
}

func TestDateRollbackSuspends(t *testing.T) {
	sunday := clockAt(monday.AddDays(-1), 10, 30, 0)
	running := func(t *testing.T) (*harness, *fakeStream) {
		h := started(t, bj(10, 28, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 15))
		return h, s
	}
	t.Run("恢复后用原账本继续", func(t *testing.T) {
		h, s := running(t)
		h.wake(sunday, 2*time.Second)
		h.cancelled(s)
		puts := h.bars.putCount()
		h.run(sunday.Add(time.Minute))
		h.noStream()
		st := h.svc.Status()
		if st.Date != monday || st.Final || st.Phase != PhaseIdle || st.LastError == nil || h.bars.putCount() != puts {
			t.Errorf("挂起状态 = %+v，写入 %d→%d", st, puts, h.bars.putCount())
		}
		if got := h.state(symA); got != QuoteInterrupted {
			t.Errorf("行情应中断: %s", got)
		}
		if got := stored(t, h.bars.Bars, symA, monday.AddDays(-1)); len(got) != 0 {
			t.Errorf("不应为更早的日期写库: %v", got)
		}
		h.universe(func(u *fakeUniverse) {
			u.update(universe.Snapshot{IndexReady: true, Watchlist: []marketdata.Symbol{symA, symB}})
		})
		h.wake(bj(10, 40, 0), 2*time.Second)
		next, list := h.stream()
		if !slices.Equal(list, names(symA, symB)) {
			t.Errorf("挂起期间的名单变化应在恢复时生效: %v", list)
		}
		st = h.svc.Status()
		if st.Date != monday || st.Phase != PhaseRunning || st.LastError != nil {
			t.Errorf("恢复状态 = %+v", st)
		}
		h.live(next, symA)
		h.run(bj(10, 40, 5))
		if !h.gap(symA, "10:30") || !h.gap(symA, "10:39") || h.gap(symA, "10:29") {
			t.Errorf("中间的分钟应是缺口: %v", h.gaps(symA))
		}
	})
	t.Run("恢复时已过 15:05", func(t *testing.T) {
		h, s := running(t)
		h.wake(sunday, 2*time.Second)
		h.cancelled(s)
		h.wake(bj(15, 30, 0), 2*time.Second)
		h.noStream()
		st := h.svc.Status()
		if st.Date != monday || !st.Final || st.Phase != PhaseClosed || st.LastError != nil {
			t.Errorf("应正常收尾: %+v", st)
		}
		// 定稿的账本不重开，也不被更早的日期替换。
		h.wake(sunday, 2*time.Minute)
		h.universe(func(u *fakeUniverse) {
			u.update(universe.Snapshot{IndexReady: true, Watchlist: []marketdata.Symbol{symA, symB}})
		})
		h.noStream()
		if st := h.svc.Status(); st.Date != monday || !st.Final || st.Phase != PhaseIdle || st.LastError == nil {
			t.Errorf("定稿后日期倒退: %+v", st)
		}
		h.wake(bj(15, 40, 0), 2*time.Minute)
		h.noStream()
		if st := h.svc.Status(); st.Phase != PhaseClosed || st.LastError != nil || st.Wanted != 2 {
			t.Errorf("时间恢复: %+v", st)
		}
	})
}

func TestNoWritesAfterClosed(t *testing.T) {
	h := started(t, bj(14, 57, 50), symA)
	s, _ := h.stream()
	h.live(s, symA)
	feed(h, s, symA, bj(14, 58, 0), bj(14, 59, 30))
	h.bars.set(func(b *testBars) { b.putErr = func([]marketdata.Bar) error { return errors.New("库忙") } })
	h.run(bj(15, 9, 0))
	if st := h.svc.Status(); st.Final || st.Unsaved == 0 {
		t.Fatalf("15:10 之前应继续重试: %+v", st)
	}
	puts := h.bars.putCount()
	h.run(bj(15, 10, 30))
	st := h.svc.Status()
	if !st.Final || st.Unsaved != 0 || h.logs.count("仍写入失败，放弃") != 1 {
		t.Fatalf("15:10 之后应放弃并定稿: %+v\n%s", st, h.logs.String())
	}
	if !h.gap(symA, "14:59") {
		t.Errorf("放弃写入的分钟应列为缺口: %v", h.gaps(symA))
	}
	if h.bars.putCount() <= 2 || puts == 0 {
		t.Errorf("应重试过: %d 次", h.bars.putCount())
	}
	puts = h.bars.putCount()
	h.bars.set(func(b *testBars) { b.putErr = nil })
	h.universe(func(u *fakeUniverse) {
		u.update(universe.Snapshot{IndexReady: true, Watchlist: []marketdata.Symbol{symA, symB}})
	})
	h.run(bj(15, 15, 0))
	if err := h.close(); err != nil {
		t.Fatal(err)
	}
	if h.bars.putCount() != puts {
		t.Errorf("定稿后不应写库: %d → %d", puts, h.bars.putCount())
	}
	if got := h.gaps(symB); len(got) != 240 {
		t.Errorf("定稿后新增证券的缺口 = %d", len(got))
	}
}

func TestWriterRetriesAndFilters(t *testing.T) {
	h := started(t, bj(10, 28, 50), symA)
	s, _ := h.stream()
	h.live(s, symA)
	feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 30))
	h.bars.set(func(b *testBars) { b.putErr = func([]marketdata.Bar) error { return errors.New("库忙") } })
	h.run(bj(10, 31, 30))
	if st := h.svc.Status(); st.Unsaved == 0 || st.LastError == nil {
		t.Fatalf("应有未落库的数据: %+v", st)
	}
	// 写入失败期间仍能接收。
	h.quoteNow(s, symA, 105_000, 700)
	if got := h.state(symA); got != QuoteLive {
		t.Errorf("行情状态 = %s", got)
	}
	h.run(bj(10, 32, 10))
	h.quoteNow(s, symA, 106_000, 800)
	h.run(bj(10, 34, 30)) // 10:33 补平线，进待写列表
	// 事后得知 10:32:07 起收不到：10:33 这根撤销的平线不能写入。
	h.push(s, statusMsg(conn(1, []marketdata.Symbol{symA})))
	h.bars.set(func(b *testBars) { b.putErr = nil })
	h.run(bj(10, 35, 30))
	got := h.stored(symA)
	for _, m := range []string{"10:29", "10:30", "10:31"} {
		if _, ok := got[m]; !ok {
			t.Errorf("重试后 %s 应落库: %v", m, got)
		}
	}
	for _, m := range []string{"10:32", "10:33"} {
		if _, ok := got[m]; ok {
			t.Errorf("撤销的分钟 %s 不应写入: %v", m, got)
		}
	}
	if st := h.svc.Status(); st.Unsaved != 0 {
		t.Errorf("状态 = %+v", st)
	}
	if h.logs.count("写入 1 分钟线失败，稍后重试") != 1 || h.logs.count("写入 1 分钟线已恢复") != 1 {
		t.Errorf("失败与恢复各记一条:\n%s", h.logs.String())
	}
}

func TestDroppedBarsStayGaps(t *testing.T) {
	h := started(t, bj(10, 28, 50), symA, symB)
	s, _ := h.stream()
	h.live(s, symA, symB)
	h.bars.set(func(b *testBars) {
		b.putErr = func(batch []marketdata.Bar) error {
			if slices.ContainsFunc(batch, func(bar marketdata.Bar) bool { return bar.Symbol == symB }) {
				return errInvalidBatch
			}
			return nil
		}
	})
	for i, at := range []time.Time{bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 0)} {
		h.run(at)
		h.quoteNow(s, symA, 100_000, 100*int64(i+1))
		h.quoteNow(s, symB, 100_000, 100*int64(i+1))
	}
	h.run(bj(10, 30, 5))
	if h.logs.count("丢弃不合规的 1 分钟线") != 1 {
		t.Fatalf("前提：symB 应被丢弃:\n%s", h.logs.String())
	}
	if h.gap(symA, "10:29") || !h.gap(symB, "10:29") {
		t.Errorf("只有丢弃的分钟是缺口: %v %v", h.gaps(symA), h.gaps(symB))
	}
}

// 每秒检查决定写入之后、取批之前又处理了一个代码失效事件：撤销的平线不能进这一批。
func TestRevokedFlatBarIsNotWrittenLate(t *testing.T) {
	h := newHarness(t, bj(10, 31, 10), nil, symA)
	svc := h.svc // 不启动主循环，按主循环的顺序手工推进
	b := svc.newDay(monday, bj(10, 28, 50))
	b.setList(h.uni.snap, bj(10, 28, 50))
	sec := b.securities[symA]
	b.activate(sec, 1, bj(10, 28, 50))
	for i, at := range []time.Time{bj(10, 28, 56), bj(10, 29, 30)} {
		if err := b.accept(sec, converted(t, symA, at, 100_000, 100*int64(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	b.collect(bj(10, 31, 10)) // 10:30 补的平线进了待写列表
	svc.writing = true
	b.deactivate(sec, bj(10, 30, 7))
	svc.work()
	got := h.stored(symA)
	if _, ok := got["10:29"]; !ok {
		t.Errorf("没被撤销的 10:29 应写入: %v", got)
	}
	if _, ok := got["10:30"]; ok {
		t.Errorf("撤销的平线不应写入: %v", got)
	}
}

func TestGapsAfterRestart(t *testing.T) {
	first := started(t, bj(10, 28, 50), symA)
	s, _ := first.stream()
	first.live(s, symA)
	feed(first, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 30))
	first.run(bj(10, 31, 10))
	if err := first.close(); err != nil {
		t.Fatal(err)
	}

	h := newHarness(t, bj(10, 40, 0), first.bars.Bars, symA)
	h.start()
	next, _ := h.stream()
	if h.gap(symA, "10:29") || h.gap(symA, "10:30") || !h.gap(symA, "10:28") || !h.gap(symA, "10:35") {
		t.Errorf("缺口只应包含库里没有的分钟: %v", h.gaps(symA))
	}
	if _, ok := h.stored(symA)["10:30"]; !ok {
		t.Error("已存的 K 线应还在")
	}
	h.live(next, symA)
	feed(h, next, symA, bj(10, 40, 5), bj(10, 41, 30))
	h.run(bj(10, 43, 10)) // 10:42 补平线并写入
	if h.gap(symA, "10:42") {
		t.Fatalf("平线应已写入: %v", h.gaps(symA))
	}
	h.push(next, statusMsg(conn(1, []marketdata.Symbol{symA}))) // 事后失效
	h.run(bj(10, 44, 10))
	if !h.gap(symA, "10:42") {
		t.Errorf("本次写入后又失效的分钟仍是缺口: %v", h.gaps(symA))
	}
	h.bars.set(func(b *testBars) { b.getErr = errors.New("读库失败") })
	if _, _, err := h.svc.Gaps(ctx, symA); err == nil || !strings.Contains(err.Error(), "读库失败") {
		t.Errorf("读库失败应返回错误: %v", err)
	}
}

func TestCloseStopsEverything(t *testing.T) {
	stopped := func(t *testing.T, h *harness) {
		t.Helper()
		if err := h.close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		select {
		case <-h.svc.done:
		default:
			t.Error("主循环没有退出")
		}
		if err := h.close(); err != nil {
			t.Errorf("重复 Close: %v", err)
		}
		if err := h.svc.Start(); err == nil {
			t.Error("关闭后不能 Start")
		}
	}
	t.Run("没有启动", func(t *testing.T) {
		h := newHarness(t, bj(10, 0, 0), nil, symA)
		if err := h.close(); err != nil || h.close() != nil {
			t.Errorf("Close: %v", err)
		}
	})
	t.Run("等连接", func(t *testing.T) {
		testsandbox.New(t)
		entered := make(chan struct{})
		exited := make(chan struct{})
		h := newHarness(t, bj(10, 0, 0), nil, symA)
		h.svc.open = func(ctx context.Context) (Stream, error) {
			close(entered)
			<-ctx.Done()
			close(exited)
			return nil, ctx.Err()
		}
		h.start()
		<-entered
		stopped(t, h)
		select {
		case <-exited:
		default:
			t.Error("连接协程没有退出")
		}
	})
	t.Run("接收中", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), symA)
		s, _ := h.stream()
		h.live(s, symA)
		stopped(t, h)
		h.cancelled(s)
	})
	t.Run("写入中", func(t *testing.T) {
		h := started(t, bj(10, 28, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 0))
		gate, onPut := make(chan struct{}), make(chan struct{}, 16)
		h.bars.set(func(b *testBars) { b.gate, b.onPut = gate, onPut })
		h.clock.advance(9 * time.Second)
		receive(t, onPut)
		// 进行中的写入被取消，Close 再写一次；这次放行。
		done := make(chan error, 1)
		go func() { done <- h.close() }()
		receive(t, onPut)
		close(gate)
		if err := receive(t, done); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, ok := h.stored(symA)["10:29"]; !ok {
			t.Errorf("停机应写入 10:29: %v", h.stored(symA))
		}
	})
	for _, tc := range []struct {
		name  string
		retry error // 停机重写的结果
	}{{"跨日收尾写入中", nil}, {"跨日收尾写入中且重写失败", errors.New("库忙")}} {
		t.Run(tc.name, func(t *testing.T) {
			h := started(t, bj(10, 28, 50), symA)
			s, _ := h.stream()
			h.live(s, symA)
			feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 0))
			gate, onPut := make(chan struct{}), make(chan struct{}, 16)
			h.bars.set(func(b *testBars) {
				b.gate, b.onPut = gate, onPut
				b.putErr = func([]marketdata.Bar) error { return tc.retry }
			})
			h.clock.set(clockAt(tuesday, 10, 0, 0))
			h.clock.advance(9 * time.Second)
			receive(t, onPut)
			done := make(chan error, 1)
			go func() { done <- h.close() }()
			select {
			case <-onPut:
			case err := <-done:
				t.Fatalf("Close 没有重写被取消的这一批就返回了: %v", err)
			}
			close(gate)
			err := receive(t, done)
			_, ok := h.stored(symA)["10:29"]
			if tc.retry == nil && (err != nil || !ok) {
				t.Errorf("前一天的 10:29 应落库: %v %v", err, h.stored(symA))
			}
			if tc.retry != nil && (err == nil || !strings.Contains(err.Error(), "剩余 1 根") || !h.gap(symA, "10:29")) {
				t.Errorf("应返回错误、写明剩余根数并列为缺口: %v %v", err, h.gaps(symA))
			}
		})
	}
	t.Run("停机写入失败", func(t *testing.T) {
		h := started(t, bj(10, 28, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 0))
		h.bars.set(func(b *testBars) { b.putErr = func([]marketdata.Bar) error { return errors.New("库忙") } })
		h.clock.set(bj(10, 30, 5))
		if err := h.close(); err == nil || !strings.Contains(err.Error(), "剩余 1 根") {
			t.Errorf("应返回错误并写明剩余根数: %v", err)
		}
		if !h.gap(symA, "10:29") {
			t.Errorf("没写进库的分钟应列为缺口: %v", h.gaps(symA))
		}
	})
	t.Run("挂起", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), symA)
		s, _ := h.stream()
		h.live(s, symA)
		h.wake(clockAt(monday.AddDays(-1), 10, 0, 0), 2*time.Second)
		stopped(t, h)
	})
}
