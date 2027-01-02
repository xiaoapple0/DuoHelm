package backfill

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
)

var (
	symC = mustSymbol("000001.SZ")
	symD = mustSymbol("000002.SZ")
	symE = mustSymbol("601000.SH")
)

func want[T any](t *testing.T, what string, got, exp T) {
	t.Helper()
	if !reflect.DeepEqual(got, exp) {
		t.Errorf("%s = %v，期望 %v", what, got, exp)
	}
}

func minuteKeys(starts ...time.Time) []string {
	var out []string
	for _, at := range starts {
		out = append(out, at.Format("15:04"))
	}
	return out
}

// 盘中重启：库里已有 09:30 到 10:14，10:30:20 恢复。补上 10:15 到 10:30，已有的数据逐字段不变，每只只查一次。
func TestFillAfterRestart(t *testing.T) {
	db := newStore(t)
	had := span(bj(9, 30, 0), bj(10, 14, 0))
	for _, sym := range []marketdata.Symbol{symA, symB} {
		if err := db.PutMinuteBars(ctx, barstore.StatusComputed, barsAt(sym, 100_000, had...)); err != nil {
			t.Fatal(err)
		}
	}
	before := rows(t, db, symA)

	h := newHarness(t, bj(10, 31, 0), db, active(symA, bj(10, 30, 20)), active(symB, bj(10, 30, 20)))
	for _, sym := range []marketdata.Symbol{symA, symB} {
		h.ledger.gaps[sym] = span(bj(9, 30, 0), bj(10, 30, 0))
	}
	h.start()
	h.runTo(40)

	want(t, "symA 的查询轮次", h.src.roundsOf(symA), []int{1})
	want(t, "symB 的查询轮次", h.src.roundsOf(symB), []int{1})
	for _, sym := range []marketdata.Symbol{symA, symB} {
		got := rows(t, db, sym)
		want(t, "库里的分钟", keys(got), minuteKeys(span(bj(9, 30, 0), bj(10, 30, 0))...))
		for _, b := range barsAt(sym, 200_000, span(bj(10, 15, 0), bj(10, 30, 0))...) {
			r := got[b.Start.Format("15:04")]
			if r.Status != barstore.StatusCorrected || r.Open != b.Open || r.High != b.High || r.Low != b.Low ||
				r.Close != b.Close || r.Volume != b.Volume {
				t.Errorf("%s %s = %+v", sym, b.Start.Format("15:04"), r)
			}
		}
	}
	after := rows(t, db, symA)
	for minute, b := range before {
		want(t, "原有的 "+minute, after[minute], b)
	}
	want(t, "日志里的分钟数", h.logs.attr("backfill: 补缺", "minutes"), []string{"32"})
	want(t, "日志里的证券数", h.logs.attr("backfill: 补缺", "symbols"), []string{"2"})
}

// 恢复时正在走的那一分钟没走完、或结束不满 30 秒时不查询；满足后一次补齐整段缺口。
func TestWaitsForRecoveryMinute(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start time.Time
		round int
	}{
		{"结束恰好 30 秒", bj(10, 31, 0), 1},
		{"结束 29 秒时还不查", bj(10, 30, 59), 2},
		{"分钟还没走完", bj(10, 30, 30), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.start, nil, active(symA, bj(10, 30, 20)))
			h.ledger.gaps[symA] = span(bj(10, 20, 0), bj(10, 30, 0))
			h.start()
			h.runTo(12)
			want(t, "查询轮次", h.src.roundsOf(symA), []int{tc.round})
			want(t, "写入的分钟", keys(rows(t, h.db, symA)), minuteKeys(h.ledger.gaps[symA]...))
		})
	}
}

// 只写缺口：已写入但后来不可信的自算数据被替换，同一返回里的其他分钟不写；之后自算数据不能覆盖补上的。
func TestOnlyGapsAreWritten(t *testing.T) {
	db := newStore(t)
	old := barsAt(symA, 100_000, bj(10, 0, 0), bj(10, 1, 0))
	if err := db.PutMinuteBars(ctx, barstore.StatusComputed, old); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, bj(11, 0, 0), db, active(symA, bj(9, 20, 0)))
	h.ledger.gaps[symA] = []time.Time{bj(10, 0, 0), bj(10, 1, 0), bj(10, 2, 0)}
	h.ledger.distrusted[bj(10, 0, 0).Unix()] = true
	h.src.answer(func(context.Context, marketdata.Symbol) ([]marketdata.Bar, error) {
		return barsAt(symA, 200_000, span(bj(9, 59, 0), bj(10, 3, 0))...), nil
	})
	h.start()

	got := rows(t, db, symA)
	want(t, "库里的分钟", keys(got), []string{"10:00", "10:01", "10:02"})
	for minute, status := range map[string]barstore.Status{
		"10:00": barstore.StatusCorrected, "10:01": barstore.StatusComputed, "10:02": barstore.StatusCorrected,
	} {
		want(t, minute+" 的标记", got[minute].Status, status)
	}
	want(t, "10:00 的开盘价", got["10:00"].Open, barsAt(symA, 200_000, bj(10, 0, 0))[0].Open)
	want(t, "10:01 的开盘价", got["10:01"].Open, old[1].Open)

	if err := db.PutMinuteBars(ctx, barstore.StatusComputed, old[:1]); err != nil {
		t.Fatal(err)
	}
	want(t, "自算不能覆盖补上的", rows(t, db, symA)["10:00"], got["10:00"])
}

// 写入前重新核对：缺口变少、账本换天、读缺口失败、证券移出名单、账本没有了。
func TestRecheckBeforeWrite(t *testing.T) {
	gaps := []time.Time{bj(10, 0, 0), bj(10, 1, 0)}
	setup := func(t *testing.T, symbols ...marketdata.Symbol) *harness {
		var states []intraday.SymbolState
		for _, s := range symbols {
			states = append(states, active(s, bj(9, 20, 0)))
		}
		h := newHarness(t, bj(11, 0, 0), nil, states...)
		for _, s := range symbols {
			h.ledger.gaps[s] = gaps
		}
		return h
	}
	// during 让查询期间发生一件事，只发生一次。
	during := func(h *harness, fn func()) {
		h.src.answer(func(_ context.Context, sym marketdata.Symbol) ([]marketdata.Bar, error) {
			if fn != nil {
				fn()
				fn = nil
			}
			return allDay(sym), nil
		})
	}

	t.Run("缺口变少时只写仍缺的", func(t *testing.T) {
		h := setup(t, symA)
		pushed := barsAt(symA, 100_000, bj(10, 0, 0))
		during(h, func() { _ = h.db.PutMinuteBars(ctx, barstore.StatusComputed, pushed) })
		h.start()
		got := rows(t, h.db, symA)
		want(t, "10:00 保持自算", got["10:00"].Status, barstore.StatusComputed)
		want(t, "10:00 的开盘价", got["10:00"].Open, pushed[0].Open)
		want(t, "10:01 补上", got["10:01"].Status, barstore.StatusCorrected)
		want(t, "日志里的分钟数", h.logs.attr("backfill: 补缺", "minutes"), []string{"1"})
		want(t, "已经有数据的不算接口没有", h.logs.attr("backfill: 补缺", "absent_minutes"), []string{"0"})
	})

	t.Run("账本换天时丢弃结果", func(t *testing.T) {
		h := setup(t, symA)
		during(h, func() { h.ledger.set(func(l *fakeLedger) { l.view.Date = monday.AddDays(1) }) })
		h.start()
		want(t, "写入", keys(rows(t, h.db, symA)), []string(nil))
		want(t, "查询次数", h.src.total(), 1)
	})

	t.Run("读缺口失败时不写并重试", func(t *testing.T) {
		boom := errors.New("测试：读库失败")
		h := setup(t, symA)
		h.ledger.gapsErr[symA] = boom
		h.start()
		want(t, "查询前读失败时不查询", h.src.total(), 0)
		h.ledger.set(func(l *fakeLedger) { delete(l.gapsErr, symA) })
		during(h, func() { h.ledger.set(func(l *fakeLedger) { l.gapsErr[symA] = boom }) })
		h.next()
		want(t, "写入前读失败时不写", keys(rows(t, h.db, symA)), []string(nil))
		h.ledger.set(func(l *fakeLedger) { delete(l.gapsErr, symA) })
		h.runTo(2)
		want(t, "还没到重试时间", h.src.total(), 1)
		h.runTo(3)
		want(t, "查询轮次", h.src.roundsOf(symA), []int{1, 3})
		want(t, "写入", keys(rows(t, h.db, symA)), minuteKeys(gaps...))
		want(t, "失败日志只记一条", h.logs.count("补缺失败"), 1)
		want(t, "恢复日志只记一条", h.logs.count("补缺查询已恢复"), 1)
	})

	t.Run("移出名单时跳过、不算失败", func(t *testing.T) {
		h := setup(t, symA, symB, symC, symD)
		removed := map[marketdata.Symbol]bool{symA: true, symB: true, symC: true}
		h.src.answer(func(_ context.Context, sym marketdata.Symbol) ([]marketdata.Bar, error) {
			if removed[sym] {
				h.ledger.remove(sym) // 查询期间移出
			}
			return allDay(sym), nil
		})
		h.start()
		want(t, "第 4 只同一轮查到", h.src.in(0), []marketdata.Symbol{symA, symB, symC, symD})
		want(t, "写入", keys(rows(t, h.db, symD)), minuteKeys(gaps...))
		want(t, "移出的不写", keys(rows(t, h.db, symA)), []string(nil))
		want(t, "没有失败日志", h.logs.count("补缺失败"), 0)
	})

	t.Run("查询前就移出同样跳过", func(t *testing.T) {
		h := setup(t, symA, symB, symC, symD)
		for _, s := range []marketdata.Symbol{symA, symB, symC} {
			h.ledger.gapsErr[s] = intraday.ErrNotSubscribed
		}
		h.start()
		want(t, "只查第 4 只", h.src.in(0), []marketdata.Symbol{symD})
		want(t, "没有失败日志", h.logs.count("补缺失败"), 0)
	})

	for name, gone := range map[string]error{"没有账本": intraday.ErrNoSession, "状态未知": intraday.ErrUnknown} {
		t.Run(name+"时结束这一轮、不算失败", func(t *testing.T) {
			h := setup(t, symA, symB)
			during(h, func() { h.ledger.set(func(l *fakeLedger) { l.gapsErr[symA] = gone }) })
			h.start()
			want(t, "本轮只查第 1 只", h.src.in(0), []marketdata.Symbol{symA})
			h.ledger.set(func(l *fakeLedger) { delete(l.gapsErr, symA) })
			h.next()
			want(t, "下一轮照常", h.src.in(1), []marketdata.Symbol{symA, symB})
			want(t, "没有失败日志", h.logs.count("补缺失败"), 0)
		})
	}

	t.Run("查询期间缺口变多时新缺口留给下一次", func(t *testing.T) {
		h := setup(t, symA)
		grown := append(slices.Clone(gaps), bj(10, 2, 0))
		during(h, func() { h.ledger.set(func(l *fakeLedger) { l.gaps[symA] = grown }) })
		h.start()
		want(t, "只写请求里的", keys(rows(t, h.db, symA)), minuteKeys(gaps...))
		h.runTo(10)
		want(t, "查询轮次", h.src.roundsOf(symA), []int{0, 10})
		want(t, "之后补上", keys(rows(t, h.db, symA)), minuteKeys(grown...))
	})

	t.Run("查询期间账本定稿时 14:59 不写", func(t *testing.T) {
		h := newHarness(t, bj(15, 5, 0), nil, active(symA, bj(9, 20, 0)))
		h.ledger.gaps[symA] = []time.Time{bj(14, 58, 0), bj(14, 59, 0)}
		during(h, func() { h.ledger.set(func(l *fakeLedger) { l.view.Final = true }) })
		h.start()
		want(t, "定稿前发出的查询", keys(rows(t, h.db, symA)), []string{"14:58"})
		h.next()
		want(t, "定稿后再查", h.src.roundsOf(symA), []int{0, 1})
		want(t, "补上 14:59", keys(rows(t, h.db, symA)), []string{"14:58", "14:59"})
	})
}

// 可补条件：盘中只查已生效的；定稿后不看是否生效；第一轮看到的就是已定稿账本时也能查；14:59 只在定稿后补；定稿后
// 没有缺口的证券不再读库。
func TestEligibility(t *testing.T) {
	h := newHarness(t, bj(15, 1, 0), nil, active(symA, bj(9, 20, 0)), inactive(symB), active(symC, bj(9, 20, 0)))
	for _, s := range []marketdata.Symbol{symA, symB} {
		h.ledger.gaps[s] = []time.Time{bj(14, 58, 0), bj(14, 59, 0)}
	}
	h.start()
	h.runTo(3)
	want(t, "盘中查的证券", h.src.in(0), []marketdata.Symbol{symA})
	want(t, "盘中共查几次", h.src.total(), 1)
	want(t, "未生效的不读库", h.ledger.readCount(symB), 0)
	want(t, "14:59 不补", keys(rows(t, h.db, symA)), []string{"14:58"})

	h.ledger.set(func(l *fakeLedger) {
		l.view.Final = true
		l.view.Symbols = []intraday.SymbolState{inactive(symA), inactive(symB), inactive(symC)}
	})
	h.next()
	want(t, "定稿后", h.src.in(4), []marketdata.Symbol{symA, symB})
	for _, s := range []marketdata.Symbol{symA, symB} {
		want(t, "定稿后补齐", keys(rows(t, h.db, s)), []string{"14:58", "14:59"})
	}
	reads := h.ledger.readCount(symC)
	h.runTo(60)
	want(t, "没有缺口的定稿后不再读库", h.ledger.readCount(symC), reads)
	want(t, "补齐的定稿后只再确认一次", h.ledger.readCount(symB), 3)

	late := newHarness(t, bj(15, 20, 0), nil, inactive(symA), inactive(symB))
	late.ledger.view.Final = true
	late.ledger.gaps[symB] = []time.Time{bj(14, 59, 0)}
	late.start()
	want(t, "第一轮就是定稿账本", late.src.in(0), []marketdata.Symbol{symB})
}

// 没有账本、状态未知、账本不是今天时不发出查询；账本之后出现时下一轮开始补。
func TestIdleWithoutTodayBook(t *testing.T) {
	h := newHarness(t, bj(10, 30, 0), nil, active(symA, bj(9, 20, 0)))
	h.ledger.gaps[symA] = []time.Time{bj(10, 0, 0)}
	h.ledger.bookErr = intraday.ErrNoSession
	h.start()
	h.ledger.set(func(l *fakeLedger) { l.bookErr = intraday.ErrUnknown })
	h.next()
	h.ledger.set(func(l *fakeLedger) { l.bookErr, l.view.Date, l.view.Final = nil, monday.AddDays(-3), true })
	h.next()
	h.ledger.set(func(l *fakeLedger) { l.view.Date = monday.AddDays(1) })
	h.next()
	want(t, "查询次数", h.src.total(), 0)
	want(t, "读缺口次数", h.ledger.readCount(symA), 0)
	h.ledger.set(func(l *fakeLedger) { l.view.Date, l.view.Final = monday, false })
	h.next()
	want(t, "账本出现后", h.src.roundsOf(symA), []int{4})
}

// 单只失败按 1、2、4、8、10 轮重试、不挡住其他证券；连续 3 只失败结束本轮；写库失败后重试；整体故障等待在证券
// 恢复或账本定稿时清零。
func TestRetryAndBackoff(t *testing.T) {
	only := func(syms ...marketdata.Symbol) func(context.Context, marketdata.Symbol) ([]marketdata.Bar, error) {
		return func(ctx context.Context, sym marketdata.Symbol) ([]marketdata.Bar, error) {
			if slices.Contains(syms, sym) {
				return broken(ctx, sym)
			}
			return allDay(sym), nil
		}
	}
	setup := func(t *testing.T, symbols ...marketdata.Symbol) *harness {
		var states []intraday.SymbolState
		for _, s := range symbols {
			states = append(states, active(s, bj(9, 20, 0)))
		}
		h := newHarness(t, bj(11, 0, 0), nil, states...)
		for _, s := range symbols {
			h.ledger.gaps[s] = []time.Time{bj(10, 0, 0)}
		}
		return h
	}

	t.Run("单只", func(t *testing.T) {
		h := setup(t, symA, symB)
		h.src.answer(only(symA))
		h.start()
		h.runTo(35)
		want(t, "失败的证券", h.src.roundsOf(symA), []int{0, 1, 3, 7, 15, 25, 35})
		want(t, "其他证券", h.src.roundsOf(symB), []int{0})
		want(t, "其他证券写入", keys(rows(t, h.db, symB)), []string{"10:00"})
		want(t, "失败日志只记一条", h.logs.count("补缺失败"), 1)

		h.src.answer(nil)
		h.runTo(45)
		want(t, "成功后写入", keys(rows(t, h.db, symA)), []string{"10:00"})
		h.ledger.set(func(l *fakeLedger) { l.gaps[symA] = []time.Time{bj(10, 0, 0), bj(10, 1, 0)} })
		h.src.answer(only(symA))
		h.runTo(58)
		// 成功清零了失败次数：下一次失败又从隔 1 轮开始。
		want(t, "成功后失败次数清零", h.src.roundsOf(symA)[7:], []int{45, 55, 56, 58})
	})

	t.Run("连续 3 只失败结束本轮", func(t *testing.T) {
		h := setup(t, symA, symB, symC, symD)
		h.src.answer(broken)
		h.start()
		h.runTo(35)
		for round := range 36 {
			n := 0
			if slices.Contains([]int{0, 1, 3, 7, 15, 25, 35}, round) {
				n = 3
			}
			if got := h.src.in(round); len(got) != n {
				t.Errorf("第 %d 轮查了 %v，期望 %d 只", round, got, n)
			}
		}
		want(t, "没试过的先查", h.src.in(1), []marketdata.Symbol{symD, symA, symB})
		want(t, "失败少的先查", h.src.in(3), []marketdata.Symbol{symC, symD, symA})
	})

	t.Run("成功打断连续失败", func(t *testing.T) {
		h := setup(t, symA, symB, symC, symD, symE)
		h.src.answer(only(symA, symB, symD, symE))
		h.start()
		// 第 3 只成功，前后各两只失败：不算整体故障。下一轮成功的那只在等待期里，失败的三只连续，结束本轮。
		want(t, "第 0 轮", h.src.in(0), []marketdata.Symbol{symA, symB, symC, symD, symE})
		h.next()
		want(t, "第 1 轮", h.src.in(1), []marketdata.Symbol{symA, symB, symD})
	})

	t.Run("写库失败后重试", func(t *testing.T) {
		h := setup(t, symA)
		h.db.putErr = errors.New("测试：写库失败")
		h.start()
		want(t, "没写进去", keys(rows(t, h.db, symA)), []string(nil))
		h.next()
		want(t, "查询轮次", h.src.roundsOf(symA), []int{0, 1})
		want(t, "写入", keys(rows(t, h.db, symA)), []string{"10:00"})
	})

	t.Run("恢复时清零整体故障等待，只清一次", func(t *testing.T) {
		h := setup(t, symA, symB, symC)
		h.src.answer(broken)
		h.start()
		h.runTo(3) // 第 3 次整体故障，本应到第 7 轮才再开始
		h.ledger.since(symC, bj(10, 30, 0))
		h.runTo(7)
		want(t, "恢复的证券立即查、之后按自己的次数退避", h.src.roundsOf(symC), []int{0, 1, 3, 4, 5, 7})
		want(t, "其他证券照旧", h.src.roundsOf(symA), []int{0, 1, 3, 7})
	})

	t.Run("定稿时清零整体故障等待", func(t *testing.T) {
		h := setup(t, symA, symB, symC)
		h.src.answer(broken)
		h.start()
		h.runTo(3)
		h.ledger.set(func(l *fakeLedger) { l.view.Final = true })
		h.next()
		want(t, "定稿后立即全查", h.src.in(4), []marketdata.Symbol{symA, symB, symC})
		h.runTo(5)
		want(t, "重新从隔 1 轮开始", h.src.in(5), []marketdata.Symbol{symA, symB, symC})
	})

	t.Run("换天清空全部状态", func(t *testing.T) {
		h := setup(t, symA)
		h.src.answer(broken)
		h.start()
		h.runTo(3)
		h.ledger.set(func(l *fakeLedger) { l.view.Date = monday.AddDays(1) })
		h.clock.set(bj(11, 0, 0).AddDate(0, 0, 1))
		h.next()
		want(t, "换天后立即查", h.src.roundsOf(symA), []int{0, 1, 3, 4})
	})
}

// 系统时间倒退一小时后仍按原来的轮数重试。
func TestRetryIgnoresClockChange(t *testing.T) {
	h := newHarness(t, bj(11, 0, 0), nil, active(symA, bj(9, 29, 0)))
	h.ledger.gaps[symA] = span(bj(9, 30, 0), bj(9, 40, 0)) // 早于倒退后的时刻
	h.src.answer(broken)
	h.start()
	h.runTo(3)
	h.clock.set(bj(10, 0, 0))
	h.runTo(25)
	want(t, "查询轮次", h.src.roundsOf(symA), []int{0, 1, 3, 7, 15, 25})
}

// growing 让缺口随时间增加：09:30 起每走完一分钟多一个。
func growing(h *harness) func() []time.Time {
	return func() []time.Time {
		return span(bj(9, 30, 0), h.clock.Now().Truncate(time.Minute).Add(-time.Minute))
	}
}

// 接口一直没有的分钟：不编造，按“没补齐”的次数拉长间隔；停牌的 NOT_FOUND 与空结果不算失败。
func TestAbsentMinutes(t *testing.T) {
	t.Run("缺口固定只查 3 次", func(t *testing.T) {
		h := newHarness(t, bj(11, 0, 0), nil, active(symA, bj(9, 20, 0)))
		h.ledger.gaps[symA] = []time.Time{bj(10, 0, 0), bj(10, 1, 0)}
		h.src.answer(empty)
		h.start()
		h.runTo(300)
		want(t, "查询轮次", h.src.roundsOf(symA), []int{0, 10, 30})
		want(t, "不编造", keys(rows(t, h.db, symA)), []string(nil))
		want(t, "日志里接口没有的分钟数", h.logs.attr("backfill: 补缺", "absent_minutes"), []string{"2", "2", "2"})
	})

	for name, answer := range map[string]error{"停牌返回 NOT_FOUND": status.Error(codes.NotFound, "测试"), "成功的空结果": nil} {
		t.Run(name+"不算失败", func(t *testing.T) {
			symbols := []marketdata.Symbol{symA, symB, symC, symD, symE}
			h := newHarness(t, bj(11, 0, 0), nil)
			for _, s := range symbols {
				h.ledger.view.Symbols = append(h.ledger.view.Symbols, active(s, bj(9, 20, 0)))
				h.ledger.gaps[s] = []time.Time{bj(10, 0, 0)}
			}
			var asked []call
			q := querier(func(_ context.Context, r *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error) {
				asked = append(asked, call{mustSymbol(r.GetSymbol()), h.n}) // 只在补缺协程里追加，测试在轮与轮之间读
				resp := &realtimev1.GetIntradayBarsResponse{AsOfNs: bj(11, 0, 0).UnixNano()}
				if r.GetSymbol() == symE.String() {
					resp.Bars = []*realtimev1.Bar{wireBar(bj(10, 0, 0), 100_000, 10)}
					return resp, nil
				}
				if answer != nil {
					return nil, answer
				}
				return resp, nil
			})
			h.svc.fetcher = newFetcher(t, FetcherOptions{Connect: connectTo(q), Interval: time.Nanosecond})
			h.start()
			want(t, "第 5 只同一轮写回", keys(rows(t, h.db, symE)), []string{"10:00"})
			h.runTo(100)
			got := map[marketdata.Symbol][]int{}
			for _, c := range asked {
				got[c.sym] = append(got[c.sym], c.round)
			}
			for _, s := range symbols[:4] {
				want(t, s.String()+" 的查询轮次", got[s], []int{0, 10, 30})
			}
			want(t, "第 5 只只查一次", got[symE], []int{0})
			want(t, "没有失败日志", h.logs.count("补缺失败"), 0)
		})
	}

	t.Run("缺口每分钟增加", func(t *testing.T) {
		h := newHarness(t, bj(9, 31, 0), nil, active(symA, bj(9, 30, 10)))
		h.ledger.grow = growing(h)
		var sizes []int // 每次查询时可以补的缺口数（14:59 要等定稿）
		h.src.answer(func(context.Context, marketdata.Symbol) ([]marketdata.Bar, error) {
			sizes = append(sizes, len(requestable(h.ledger.grow(), false, h.clock.Now())))
			return nil, nil
		})
		h.start()
		for h.clock.Now().Before(bj(15, 4, 30)) {
			h.next()
		}
		var offsets []int
		for _, r := range h.src.roundsOf(symA) {
			offsets = append(offsets, r-1) // 首次查询在第 1 轮
		}
		if len(offsets) < 6 || !slices.Equal(offsets[:6], []int{0, 10, 30, 90, 150, 210}) {
			t.Errorf("上午的查询 = %v", offsets)
		}
		if len(offsets) > 13 {
			t.Errorf("盘中查了 %d 次，最多 13 次: %v", len(offsets), offsets)
		}
		var merged []string
		for _, n := range sizes {
			merged = append(merged, strconv.Itoa(n))
		}
		// 接口一条也没给，日志里“接口没有的分钟数”就是这次请求集合的大小。
		want(t, "每次查询都合并了新增的缺口", h.logs.attr("backfill: 补缺", "absent_minutes"), merged)
	})

	t.Run("恢复和定稿后重新计数", func(t *testing.T) {
		h := newHarness(t, bj(11, 0, 0), nil, active(symA, bj(9, 20, 0)))
		h.ledger.gaps[symA] = []time.Time{bj(10, 0, 0)}
		h.src.answer(empty)
		h.start()
		h.runTo(39)
		h.ledger.since(symA, bj(11, 10, 0))
		h.runTo(79)
		h.ledger.set(func(l *fakeLedger) { l.view.Final = true })
		h.runTo(300)
		want(t, "查询轮次", h.src.roundsOf(symA), []int{0, 10, 30, 40, 50, 70, 80, 90, 110})
	})

	t.Run("第 3 次之后有新缺口才查", func(t *testing.T) {
		h := newHarness(t, bj(11, 0, 0), nil, active(symA, bj(9, 20, 0)))
		h.ledger.gaps[symA] = []time.Time{bj(10, 0, 0)}
		h.src.answer(empty)
		h.start()
		h.runTo(200)
		h.ledger.set(func(l *fakeLedger) { l.gaps[symA] = []time.Time{bj(10, 0, 0), bj(10, 1, 0)} })
		h.runTo(260)
		want(t, "查询轮次", h.src.roundsOf(symA), []int{0, 10, 30, 201})
		want(t, "新旧缺口一起查", h.logs.attr("backfill: 补缺", "absent_minutes")[3], "2")
	})
}

// 全部补齐后同一只证券至少隔 10 轮再查，期间新增的缺口一次补齐。
func TestQuerySpacingAfterSuccess(t *testing.T) {
	h := newHarness(t, bj(9, 31, 0), nil, active(symA, bj(9, 30, 10)))
	h.ledger.grow = growing(h)
	h.start()
	h.runTo(41)
	want(t, "查询轮次", h.src.roundsOf(symA), []int{1, 11, 21, 31, 41})
	// 第 41 轮是 09:51:30，09:50 刚结束满 30 秒。
	want(t, "一次补齐期间的缺口", keys(rows(t, h.db, symA)), minuteKeys(span(bj(9, 30, 0), bj(9, 50, 0))...))
}

// 失败次数相同时，清零后还没成功查过的排在例行再查的前面。
func TestQueryOrder(t *testing.T) {
	h := newHarness(t, bj(11, 0, 0), nil, active(symA, bj(9, 20, 0)), active(symB, bj(9, 20, 0)))
	gaps := func(n int) {
		h.ledger.set(func(l *fakeLedger) {
			l.gaps[symA], l.gaps[symB] = span(bj(10, 0, 0), bj(10, n, 0)), span(bj(10, 0, 0), bj(10, n, 0))
		})
	}
	gaps(0)
	h.start()
	want(t, "首轮按名单顺序", h.src.in(0), []marketdata.Symbol{symA, symB})
	gaps(1)
	h.runTo(9)
	h.ledger.since(symB, bj(10, 30, 0))
	h.next()
	want(t, "刚恢复的在前", h.src.in(10), []marketdata.Symbol{symB, symA})
}

// 等待、查询、写入中关闭都能及时返回，协程全部退出；重复关闭和没有启动就关闭都正常。
func TestCloseStopsBackfill(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := newHarness(t, bj(11, 0, 0), nil, active(symA, bj(9, 20, 0)))
		h.ledger.gaps[symA] = []time.Time{bj(10, 0, 0)}
		return h
	}
	closing := func(h *harness, cctx context.Context) <-chan error {
		out := make(chan error, 1)
		go func() { out <- h.svc.Close(cctx) }()
		return out
	}

	t.Run("没有启动", func(t *testing.T) {
		h := setup(t)
		for range 2 {
			if err := h.svc.Close(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.svc.Start(); err == nil {
			t.Error("关闭后不能 Start")
		}
		if _, err := New(Options{}); err == nil {
			t.Error("缺依赖应报错")
		}
	})

	t.Run("等待中", func(t *testing.T) {
		h := setup(t)
		h.start()
		if err := h.svc.Start(); err == nil {
			t.Error("只能 Start 一次")
		}
		for range 2 {
			if err := receive(t, closing(h, ctx)); err != nil {
				t.Fatal(err)
			}
		}
		receive(t, h.svc.done)
	})

	t.Run("查询中", func(t *testing.T) {
		h := setup(t)
		asked := make(chan struct{})
		h.src.answer(func(ctx context.Context, _ marketdata.Symbol) ([]marketdata.Bar, error) {
			close(asked)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		if err := h.svc.Start(); err != nil {
			t.Fatal(err)
		}
		receive(t, asked)
		if err := receive(t, closing(h, ctx)); err != nil {
			t.Fatal(err)
		}
		receive(t, h.svc.done)
		want(t, "不写入", keys(rows(t, h.db, symA)), []string(nil))
		want(t, "取消不算失败", h.logs.count("补缺失败"), 0)
	})

	t.Run("查询返回了结果也丢弃", func(t *testing.T) {
		h := setup(t)
		asked := make(chan struct{})
		h.src.answer(func(ctx context.Context, sym marketdata.Symbol) ([]marketdata.Bar, error) {
			close(asked)
			<-ctx.Done()
			return allDay(sym), nil
		})
		if err := h.svc.Start(); err != nil {
			t.Fatal(err)
		}
		receive(t, asked)
		if err := receive(t, closing(h, ctx)); err != nil {
			t.Fatal(err)
		}
		want(t, "不写入", keys(rows(t, h.db, symA)), []string(nil))
	})

	t.Run("写入中", func(t *testing.T) {
		h := setup(t)
		h.db.gate, h.db.onPut = make(chan struct{}), make(chan context.Context, 1)
		if err := h.svc.Start(); err != nil {
			t.Fatal(err)
		}
		writeCtx := receive(t, h.db.onPut)
		closed := closing(h, ctx)
		receive(t, h.svc.ctx.Done())
		select {
		case err := <-closed:
			t.Fatalf("写入还没结束，Close 不应返回: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		if writeCtx.Err() != nil {
			t.Errorf("Close 不应立即取消进行中的写入: %v", writeCtx.Err())
		}
		close(h.db.gate)
		if err := receive(t, closed); err != nil {
			t.Fatal(err)
		}
		want(t, "写入完成", keys(rows(t, h.db, symA)), []string{"10:00"})
	})

	t.Run("写入中超过时限", func(t *testing.T) {
		h := setup(t)
		h.db.gate, h.db.onPut = make(chan struct{}), make(chan context.Context, 1)
		h.svc.trace = nil
		if err := h.svc.Start(); err != nil {
			t.Fatal(err)
		}
		receive(t, h.db.onPut)
		expired, cancel := context.WithCancel(ctx)
		cancel()
		if err := receive(t, closing(h, expired)); !errors.Is(err, context.Canceled) {
			t.Errorf("Close = %v", err)
		}
		receive(t, h.svc.done) // 写入随之取消，协程退出
		want(t, "没写进去", keys(rows(t, h.db, symA)), []string(nil))
	})
}
