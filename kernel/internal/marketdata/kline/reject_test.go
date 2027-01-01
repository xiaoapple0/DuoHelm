package kline

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
)

func (h *harness) reject(s marketdata.Snapshot, want error) {
	h.t.Helper()
	if err := h.b.Add(s); !errors.Is(err, want) {
		h.t.Fatalf("Add = %v，期望 %v", err, want)
	}
}

func noPrice(s marketdata.Snapshot) marketdata.Snapshot {
	s.LastPrice, s.OpenPrice, s.Volume = 0, 0, 0
	return s
}

// 某分钟的快照全部被拒收：不补平线、列入 Gaps；下一分钟不包含它的成交量并标记。
func TestWholeMinuteRejected(t *testing.T) {
	testsandbox.New(t)
	cases := map[string]struct {
		mutate func(*marketdata.Snapshot)
		want   error // nil 表示不算错误
	}{
		"校验不过":   {func(s *marketdata.Snapshot) { s.PrevClose = -1 }, ErrInvalidSnapshot},
		"来源时刻过晚": {func(s *marketdata.Snapshot) { s.SourceTime = at("10:01:30").Add(61 * time.Second) }, ErrSourceAhead},
		"日期不符":   {func(s *marketdata.Snapshot) { s.SourceTime = s.SourceTime.AddDate(0, 0, -1) }, ErrWrongDate},
		"没有最新价":  {func(s *marketdata.Snapshot) { *s = noPrice(*s) }, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := connected(t)
			s := h.snapshot("10:01:30", 500, 1400)
			tc.mutate(&s)
			h.reject(s, tc.want)
			h.add("10:03:30", 102, 1500)
			h.expect("10:04:03", map[string]string{"10:00": "100/101/100/101 1000", "10:01": "", "10:02": ""})
			if b, _ := find(h.bars("10:04:03"), "10:03"); b.Volume != 0 || !b.Incomplete || b.High != 102 {
				t.Errorf("10:03 = %s", show(b))
			}
			h.expectGaps("10:04:03", "10:00", "10:01", "10:01")
		})
	}
}

// 本机快 2 分钟时，只能靠收到时刻定位的拒收标到真实所在的分钟。
func TestRejectLocatedByReceiveTime(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.skew = 2 * time.Minute
	h.resume("09:00:00")
	h.add("10:00:30", 101, 1000)
	s := h.snapshot("10:01:30", 500, 1400)
	s.SourceTime = s.SourceTime.AddDate(0, 0, -1)
	h.reject(s, ErrWrongDate)
	h.add("10:02:30", 102, 1500)
	h.expect("10:03:00", map[string]string{"10:01": ""})
	h.expectGaps("10:03:00", "10:00", "10:01", "10:01")
}

// 本机慢 2 分钟：从第一份被拒收起不产生看似完整的平线，恢复后第二个分钟起正确。
func TestSlowLocalClock(t *testing.T) {
	testsandbox.New(t)
	h := connected(t)
	h.skew = -2 * time.Minute
	for _, clock := range []string{"10:01:30", "10:04:30", "10:06:30"} {
		h.reject(h.snapshot(clock, 500, 1400), ErrSourceAhead)
		for _, b := range h.bars("10:08:00") {
			if b.Start.After(at("10:00:00")) && !b.Incomplete {
				t.Fatalf("%s 之后出现看似完整的 %s %s", clock, b.Start.Format("15:04"), show(b))
			}
		}
	}
	h.skew = 0
	h.add("10:08:30", 102, 2000)
	h.add("10:09:30", 103, 2200)
	h.expect("10:10:03", map[string]string{"10:09": "103/103/103/103 200"})
	h.expectGaps("10:10:03", "10:09", "10:09", "")
}

func TestRejectedAuctionSnapshot(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.resume("09:00:00")
	h.reject(h.snapshot("09:25:05", 100, -1), ErrInvalidSnapshot)
	h.expectGaps("09:31:03", "09:30", "09:30", "09:30")
}

// 停牌证券全天报前一天的数据或没有最新价：没有 K 线也没有缺口。
func TestSuspendedStock(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.resume("09:00:00")
	for _, clock := range []string{"09:25:03", "10:00:00", "14:00:00"} {
		old := h.snapshot(clock, 100, 500)
		old.SourceTime = old.SourceTime.AddDate(0, 0, -1)
		h.reject(old, ErrWrongDate)
		h.addSnapshot(noPrice(h.snapshot(clock, 0, 0)))
	}
	if bars, gaps := h.bars("16:00:00"), h.b.Gaps(at("16:00:00")); len(bars) != 0 || len(gaps) != 0 {
		t.Fatalf("应为空，得到 %v %v", bars, gaps)
	}
}

// 首笔成交之后才算的记录：同一分钟里早于首笔成交的部分不算。
func TestConditionalRejectsAroundFirstTrade(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.resume("09:00:00")
	h.addSnapshot(noPrice(h.snapshot("10:00:10", 0, 0)))
	h.add("10:00:30", 101, 1000)
	h.expectGaps("10:01:03", "09:30", "14:59", "")
	h.addSnapshot(noPrice(h.snapshot("10:00:50", 0, 0)))
	h.expectGaps("10:01:03", "09:30", "14:59", "10:00")
}

func TestRejectErrors(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.reject(h.snapshot("10:00:00", 100, 10), ErrDisconnected)
	h.resume("09:00:00")

	tomorrow := h.snapshot("10:00:00", 100, 10)
	tomorrow.SourceTime, tomorrow.ReceivedAt = tomorrow.SourceTime.AddDate(0, 0, 1), tomorrow.ReceivedAt.AddDate(0, 0, 1)
	h.reject(tomorrow, ErrWrongDate)
	h.reject(tomorrow, ErrUnlocated)
	noReceive := h.snapshot("10:00:00", 100, 10)
	noReceive.SourceTime, noReceive.ReceivedAt = time.Time{}, time.Time{}
	h.reject(noReceive, ErrInvalidSnapshot)
	h.reject(noReceive, ErrUnlocated)
	located := h.snapshot("10:00:00", 100, -1)
	if err := h.b.Add(located); errors.Is(err, ErrUnlocated) {
		t.Errorf("能定位时不应返回 ErrUnlocated：%v", err)
	}
	edge := h.snapshot("10:10:00", 100, 10)
	edge.ReceivedAt = at("10:09:00") // 正好晚 1 分钟仍接受
	h.addSnapshot(edge)
}

// 证券不符与没有这次调用完全相同；其他拒收只增加缺失标记，价格、累计量和时差都不参与计算。
func TestRejectedDataNeverUsed(t *testing.T) {
	testsandbox.New(t)
	build := func(extra func(h *harness)) ([]Bar, []time.Time) {
		h := connected(t)
		h.add("10:05:30", 102, 2000)
		if extra != nil {
			extra(h)
		}
		h.interrupt("10:08:10")
		return h.bars("10:10:00"), h.b.Gaps(at("10:10:00"))
	}
	wantBars, wantGaps := build(nil)
	other := symbol(t, "000001.SZ")
	bars, gaps := build(func(h *harness) {
		s := h.snapshot("10:02:00", 999, -1)
		s.Symbol = other
		h.reject(s, ErrWrongSymbol)
	})
	if !slices.Equal(bars, wantBars) || !slices.Equal(gaps, wantGaps) {
		t.Errorf("证券不符改变了结果：%v %v", bars, gaps)
	}
	bars, gaps = build(func(h *harness) {
		s := h.snapshot("10:05:00", 999, 99999)
		s.PrevClose = -1
		// 时差 +180 秒，收到时刻与中断同一分钟：若被当作时差记录，缺口起点会前移到 10:05:10。
		s.ReceivedAt = at("10:08:00")
		h.reject(s, ErrInvalidSnapshot)
	})
	if len(gaps) <= len(wantGaps) {
		t.Fatalf("应增加缺失标记：%v %v", bars, gaps)
	}
	for _, b := range bars {
		if b.High >= 999 || b.Volume >= 99999 {
			t.Errorf("被拒收的数值参与了计算：%s", show(b))
		}
	}
	if b, ok := find(bars, "10:06"); !ok || show(b) != "102/102/102/102 0" {
		t.Errorf("10:06 应仍是完整的平线，得到 %v %s", ok, show(b))
	}
}

// 无条件记录不能并进同一分钟的条件记录里丢掉。
func TestUnconditionalRejectKeptBesideConditional(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.resume("09:00:00")
	h.reject(h.snapshot("10:00:10", 100, -1), ErrInvalidSnapshot)
	h.addSnapshot(noPrice(h.snapshot("10:00:50", 0, 0)))
	h.expectGaps("10:01:03", "10:00", "10:00", "10:00") // 没有时差记录，缺口两端各扩 60 秒
}
