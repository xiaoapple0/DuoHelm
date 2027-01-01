package kline

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

var testDay = civil.Date{Year: 2026, Month: time.March, Day: 2}

// at 返回测试交易日里的时刻。
func at(clock string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05.999999999", testDay.String()+" "+clock, zone)
	if err != nil {
		panic(err)
	}
	return t
}

func symbol(t *testing.T, code string) marketdata.Symbol {
	t.Helper()
	s, err := marketdata.ParseSymbol(code)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// harness 用“来源时刻”书写快照；skew 是本机时钟减行情源时钟，延迟为 0。Resume、Interrupt 与 now
// 参数一律是本机时刻。
type harness struct {
	t    *testing.T
	b    *Builder
	skew time.Duration
	open marketdata.Price
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	b, err := NewBuilder(symbol(t, "600000.SH"), testDay)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, b: b, open: 100}
}

func (h *harness) resume(clock string) {
	h.t.Helper()
	if err := h.b.Resume(at(clock)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) interrupt(clock string) {
	h.t.Helper()
	if err := h.b.Interrupt(at(clock)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) snapshot(source string, price marketdata.Price, volume int64) marketdata.Snapshot {
	return marketdata.Snapshot{
		Symbol: h.b.symbol, SourceTime: at(source), ReceivedAt: at(source).Add(h.skew),
		LastPrice: price, OpenPrice: h.open, Volume: volume,
	}
}

func (h *harness) addSnapshot(s marketdata.Snapshot) {
	h.t.Helper()
	if err := h.b.Add(s); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) add(source string, price marketdata.Price, volume int64) {
	h.t.Helper()
	h.addSnapshot(h.snapshot(source, price, volume))
}

// checkBars 断言每根输出都通过 Validate。
func checkBars(t *testing.T, bars []Bar) {
	t.Helper()
	for _, b := range bars {
		if err := b.Validate(); err != nil {
			t.Fatalf("输出不合法：%v", err)
		}
	}
}

func (h *harness) bars(now string) []Bar {
	h.t.Helper()
	bars := h.b.Bars(at(now))
	checkBars(h.t, bars)
	return bars
}

// show 把一根 K 线写成“开/高/低/收 量”，不完整时加“ 缺”。
func show(b Bar) string {
	s := fmt.Sprintf("%d/%d/%d/%d %d", b.Open, b.High, b.Low, b.Close, b.Volume)
	if b.Incomplete {
		s += " 缺"
	}
	return s
}

func find(bars []Bar, start string) (Bar, bool) {
	for _, b := range bars {
		if b.Start.Format("15:04") == start {
			return b, true
		}
	}
	return Bar{}, false
}

// expect 断言 now 时各分钟的 K 线；空串表示没有这一根。
func (h *harness) expect(now string, want map[string]string) {
	h.t.Helper()
	bars := h.bars(now)
	for start, w := range want {
		var got string
		if b, ok := find(bars, start); ok {
			got = show(b)
		}
		if got != w {
			h.t.Errorf("%s = %q，期望 %q", start, got, w)
		}
	}
}

// gapList 返回 Gaps 里落在 [from, to] 的分钟。
func (h *harness) gapList(now, from, to string) string {
	h.t.Helper()
	var out []string
	for _, g := range h.b.Gaps(at(now)) {
		if s := g.Format("15:04"); s >= from && s <= to {
			out = append(out, s)
		}
	}
	return strings.Join(out, " ")
}

func (h *harness) expectGaps(now, from, to, want string) {
	h.t.Helper()
	if got := h.gapList(now, from, to); got != want {
		h.t.Errorf("Gaps[%s,%s] = %q，期望 %q", from, to, got, want)
	}
}

func TestMinuteBarExample(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.open = 100000
	h.resume("09:00:00")
	h.add("09:25:03", 100000, 1000)
	h.add("09:30:20", 100500, 1500)
	h.add("09:30:59", 100200, 1800)
	h.add("09:31:00", 100800, 2000)
	h.expect("09:31:01", map[string]string{
		"09:30": "100000/100500/100000/100200 1800",
		"09:31": "100800/100800/100800/100800 200",
	})
}

func TestDayFirstBar(t *testing.T) {
	testsandbox.New(t)
	t.Run("首笔成交晚于 09:30 也用当天开盘价", func(t *testing.T) {
		h := newHarness(t)
		h.open = 99
		h.resume("09:00:00")
		h.add("10:00:10", 101, 500)
		h.add("10:00:20", 102, 700)
		h.expect("10:00:30", map[string]string{"09:59": "", "10:00": "99/102/99/102 700"})
	})
	t.Run("开盘价取来源时刻最早的一份", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:00:00")
		h.open = 120
		h.add("09:30:20", 101, 500)
		h.open = 99
		h.add("09:30:10", 101, 400)
		h.expect("09:30:30", map[string]string{"09:30": "99/101/99/101 500"})
	})
	t.Run("中途开始接收不套用", func(t *testing.T) {
		h := newHarness(t)
		h.open = 99
		h.resume("10:00:00")
		h.add("10:00:10", 101, 50000)
		h.add("10:00:50", 103, 50400)
		h.add("10:01:10", 103, 50600)
		h.expect("10:02:00", map[string]string{
			"10:00": "101/103/101/103 400 缺",
			"10:01": "103/103/103/103 200",
		})
	})
}

func TestNoonAndClose(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.resume("09:00:00")
	h.add("11:29:30", 101, 1000)
	h.add("11:30:05", 102, 1100)
	h.add("13:00:10", 103, 1200)
	h.add("14:59:30", 104, 2000)
	h.add("15:00:03", 105, 2600)
	h.add("15:05:00", 200, 9000)
	h.expect("15:10:00", map[string]string{
		"11:29": "100/102/100/102 1100",
		"13:00": "103/103/103/103 100",
		"14:59": "104/105/104/105 1400", // 14:58 是平线，成交量从 13:00 的 1200 求差
	})
}

func TestMinutesWithoutSnapshot(t *testing.T) {
	testsandbox.New(t)
	t.Run("连续时补平线，首笔成交前不补", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:00:00")
		h.add("10:00:10", 101, 500)
		h.add("10:03:10", 103, 800)
		h.expect("10:03:20", map[string]string{
			"09:30": "", "09:59": "",
			"10:01": "101/101/101/101 0", "10:02": "101/101/101/101 0",
			"10:03": "103/103/103/103 300",
		})
		h.expectGaps("10:03:20", "09:30", "14:59", "")
	})
	t.Run("断过线不补并列入 Gaps", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:00:00")
		h.add("10:00:10", 101, 500)
		h.interrupt("10:02:10")
		h.resume("10:02:20")
		h.expect("10:05:03", map[string]string{"10:01": "101/101/101/101 0", "10:02": "", "10:03": "", "10:04": ""})
		h.expectGaps("10:05:03", "09:30", "14:59", "10:02 10:03 10:04")
	})
	t.Run("全天无成交没有 K 线也没有缺口", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:00:00")
		if bars, gaps := h.bars("16:00:00"), h.b.Gaps(at("16:00:00")); len(bars) != 0 || len(gaps) != 0 {
			t.Fatalf("应为空，得到 %d 根、%d 个缺口", len(bars), len(gaps))
		}
	})
}

// 同一组快照重复加入、打乱顺序后结果相同；场景含断线与时钟偏差。
func TestOrderAndDuplicatesDoNotMatter(t *testing.T) {
	testsandbox.New(t)
	for _, skew := range []time.Duration{0, 2 * time.Minute, -50 * time.Second} {
		build := func(order []int) ([]Bar, []time.Time) {
			h := newHarness(t)
			h.skew = skew
			h.resume("09:00:00")
			h.interrupt("10:01:00")
			h.resume("10:03:00")
			var snaps []marketdata.Snapshot
			for i := range 60 {
				clock := at("10:00:00").Add(time.Duration(i) * 7 * time.Second).Format("15:04:05")
				snaps = append(snaps, h.snapshot(clock, marketdata.Price(100+i%7), int64(1000+i*10-i%11*15)))
			}
			for _, i := range order {
				h.addSnapshot(snaps[i])
			}
			return h.bars("10:10:00"), h.b.Gaps(at("10:10:00"))
		}
		order := make([]int, 60)
		for i := range order {
			order[i] = i
		}
		wantBars, wantGaps := build(order)
		if len(wantBars) == 0 || len(wantGaps) == 0 {
			t.Fatalf("场景没有产生 K 线或缺口")
		}
		r := rand.New(rand.NewPCG(1, 2))
		for range 20 {
			shuffled := append(slices.Clone(order), order[:30]...)
			r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
			bars, gaps := build(shuffled)
			if !slices.Equal(bars, wantBars) || !slices.Equal(gaps, wantGaps) {
				t.Fatalf("skew %s：打乱顺序后结果不同\n%v %v\n%v %v", skew, bars, gaps, wantBars, wantGaps)
			}
		}
	}
}

func TestVolumeRegression(t *testing.T) {
	testsandbox.New(t)
	t.Run("跨分钟回退", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:00:00")
		h.add("10:00:10", 100, 2000)
		h.add("10:01:10", 100, 1500)
		h.add("10:02:10", 100, 1800)
		h.expect("10:03:00", map[string]string{
			"10:00": "100/100/100/100 2000 缺",
			"10:01": "100/100/100/100 0 缺",
			"10:02": "100/100/100/100 300",
		})
	})
	t.Run("首份回退但末值更大时两根都标记", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:00:00")
		h.add("10:00:10", 100, 2000)
		h.add("10:01:10", 100, 1500)
		h.add("10:01:50", 100, 2100)
		h.expect("10:03:00", map[string]string{"10:00": "100/100/100/100 2000 缺", "10:01": "100/100/100/100 100 缺"})
	})
	t.Run("分钟内回退", func(t *testing.T) {
		for name, volumes := range map[string][3]int64{"末份小于最大值": {1100, 1300, 1200}, "中间小于首份": {1200, 1100, 1300}} {
			h := newHarness(t)
			h.resume("09:00:00")
			h.add("10:00:10", 100, 1000)
			for i, v := range volumes {
				h.add(fmt.Sprintf("10:01:%d0", i+1), 100, v)
			}
			h.add("10:02:10", 100, volumes[2]+50)
			want := fmt.Sprintf("100/100/100/100 %d 缺", volumes[2]-1000)
			if got, _ := find(h.bars("10:03:00"), "10:01"); show(got) != want {
				t.Errorf("%s：10:01 = %q，期望 %q", name, show(got), want)
			}
			h.expect("10:03:00", map[string]string{"10:02": "100/100/100/100 50"})
		}
	})
}

func TestOngoingBar(t *testing.T) {
	testsandbox.New(t)
	closed := func(h *harness, now, start string) (exists, isClosed bool) {
		b, ok := find(h.bars(now), start)
		return ok, b.Closed
	}
	h := newHarness(t)
	h.resume("09:00:00")
	h.add("10:00:10", 101, 500)
	h.expect("10:00:20", map[string]string{"10:00": "100/101/100/101 500"})
	h.add("10:00:30", 103, 600)
	h.expect("10:00:40", map[string]string{"10:00": "100/103/100/103 600"})
	if _, c := closed(h, "10:01:02.999", "10:00"); c {
		t.Error("分钟结束后不足 3 秒就走完了")
	}
	if _, c := closed(h, "10:01:03", "10:00"); !c {
		t.Error("分钟结束 3 秒后应走完")
	}
	if ok, _ := closed(h, "10:01:02", "10:01"); ok {
		t.Error("正在走且没有快照的分钟不应返回")
	}

	// 没有最新价的、被拒收的快照都不算后面分钟的快照。
	noPrice := h.snapshot("10:01:05", 0, 0)
	noPrice.OpenPrice = 0
	h.addSnapshot(noPrice)
	bad := h.snapshot("10:01:06", 100, -1)
	if err := h.b.Add(bad); err == nil {
		t.Fatal("应拒收")
	}
	if _, c := closed(h, "10:00:40", "10:00"); c {
		t.Error("被拒收或没有最新价的快照让前面的分钟提前走完")
	}
	h.add("10:02:00", 104, 700)
	if _, c := closed(h, "10:00:40", "10:00"); !c {
		t.Error("收到后面分钟的快照后应走完")
	}

	h.add("11:29:10", 104, 800)
	if _, c := closed(h, "11:30:59", "11:29"); c {
		t.Error("11:29 应在结束后 60 秒才走完")
	}
	if _, c := closed(h, "11:31:00", "11:29"); !c {
		t.Error("11:29 结束 60 秒后应走完")
	}
}

// 本机偏慢时已接受快照所在的分钟可能晚于 now，仍要返回。
func TestBarsBeyondNow(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.skew = -50 * time.Second
	h.resume("09:00:00")
	h.add("10:00:10", 101, 500)
	h.expect("09:59:20", map[string]string{"10:00": "100/101/100/101 500"})
}

// 没有来源时刻的快照不提供时差：混合来源时不能把真实时差冲成 0，全部没有时按 0 算。
func TestSnapshotsWithoutSourceTime(t *testing.T) {
	testsandbox.New(t)
	sourceless := func(h *harness, clock string, volume int64) marketdata.Snapshot {
		s := h.snapshot(clock, 100, volume)
		s.SourceTime, s.ReceivedAt = time.Time{}, at(clock)
		return s
	}
	t.Run("全部没有来源时刻", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:00:00")
		h.addSnapshot(sourceless(h, "10:00:10", 500))
		h.interrupt("10:01:30")
		h.resume("10:01:40")
		h.addSnapshot(sourceless(h, "10:02:10", 900))
		h.expectGaps("10:04:00", "09:30", "14:59", "10:01 10:02")
	})
	t.Run("混合", func(t *testing.T) {
		h := newHarness(t)
		h.skew = 2 * time.Minute
		h.resume("09:00:00")
		h.add("10:28:59", 100, 500)
		h.addSnapshot(sourceless(h, "10:31:00", 500)) // 与上一份的收到时刻同一分钟
		h.interrupt("10:31:00")
		h.resume("10:32:00")
		h.expectGaps("10:33:00", "10:29", "10:29", "10:29")
	})
}

func TestStateCalls(t *testing.T) {
	testsandbox.New(t)
	sym := symbol(t, "600000.SH")
	if _, err := NewBuilder(marketdata.Symbol{}, testDay); err == nil {
		t.Error("缺证券代码应报错")
	}
	if _, err := NewBuilder(sym, civil.Date{Year: 2026, Month: 2, Day: 30}); err == nil {
		t.Error("非法日期应报错")
	}
	h := newHarness(t)
	if h.b.Resume(time.Time{}) == nil || h.b.Interrupt(time.Time{}) == nil {
		t.Error("零时刻应报错")
	}
	h.resume("09:00:00")
	h.resume("10:00:00") // 空操作
	h.add("10:00:10", 101, 500)
	h.interrupt("10:05:00")
	h.interrupt("09:00:00") // 空操作
	h.resume("10:04:00")    // 早于中断时刻，按中断时刻算
	h.expect("10:04:30", map[string]string{"10:01": "101/101/101/101 0"})
	h.expectGaps("10:07:00", "09:30", "14:59", "10:05")

	bars := h.bars("10:07:00")
	bars[0].Close = 1
	gaps := h.b.Gaps(at("10:07:00"))
	gaps[0] = time.Time{}
	if h.bars("10:07:00")[0].Close == 1 || h.b.Gaps(at("10:07:00"))[0].IsZero() {
		t.Error("返回的切片与内部状态共享")
	}
}
