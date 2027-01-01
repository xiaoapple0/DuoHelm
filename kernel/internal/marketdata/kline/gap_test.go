package kline

import (
	"slices"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
)

// connected 返回 09:00 起能收到行情、10:00:30 有一份快照的场景。
func connected(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.resume("09:00:00")
	h.add("10:00:30", 101, 1000)
	return h
}

func TestGaps(t *testing.T) {
	testsandbox.New(t)
	t.Run("同一分钟内断线只标记", func(t *testing.T) {
		h := connected(t)
		h.add("10:01:05", 102, 1100)
		h.interrupt("10:01:10")
		h.resume("10:01:20")
		h.add("10:01:40", 103, 1300)
		h.add("10:02:10", 104, 1400)
		h.expect("10:03:00", map[string]string{"10:01": "102/103/102/103 300 缺", "10:02": "104/104/104/104 100"})
	})
	t.Run("跨分钟断线", func(t *testing.T) {
		h := connected(t)
		h.interrupt("10:00:50")
		h.resume("10:03:10")
		h.add("10:03:20", 103, 5000)
		h.add("10:03:50", 104, 5200)
		h.add("10:04:10", 105, 5300)
		h.expect("10:05:00", map[string]string{
			"10:00": "100/101/100/101 1000 缺", "10:01": "", "10:02": "",
			"10:03": "103/104/103/104 200 缺", "10:04": "105/105/105/105 100",
		})
		h.expectGaps("10:05:00", "09:30", "10:04", "10:00 10:01 10:02 10:03")
	})
	t.Run("仍在断线时正在走的一根立即标记", func(t *testing.T) {
		h := connected(t)
		h.interrupt("10:00:40")
		h.expect("10:00:45", map[string]string{"10:00": "100/101/100/101 1000 缺"})
		h.expectGaps("10:03:03", "09:30", "14:59", "10:00 10:01 10:02")
	})
	t.Run("午休断线不影响", func(t *testing.T) {
		h := connected(t)
		h.add("11:29:50", 102, 2000)
		h.interrupt("12:00:00")
		h.resume("12:50:00")
		h.add("13:00:10", 103, 2100)
		h.expect("13:00:20", map[string]string{"11:29": "102/102/102/102 1000", "13:00": "103/103/103/103 100"})
		h.expectGaps("13:00:20", "09:30", "14:59", "")
	})
	t.Run("09:20 开始接收不影响 09:30", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:20:00")
		h.add("09:30:10", 101, 500)
		h.expect("09:31:00", map[string]string{"09:30": "100/101/100/101 500"})
		h.expectGaps("09:31:03", "09:30", "14:59", "")
	})
	t.Run("09:30 中途开始仍从 0 求差但标记", func(t *testing.T) {
		h := newHarness(t)
		h.resume("09:30:30")
		h.add("09:30:40", 101, 500)
		h.expect("09:31:00", map[string]string{"09:30": "100/101/100/101 500 缺"})
	})
}

// 换算后的缺口是 10:01:00 至 10:02:03：正好在起点的快照算缺口之前，正好在终点的算缺口之后。
func TestGapBoundaries(t *testing.T) {
	testsandbox.New(t)
	run := func(beforeGap, afterGap string) *harness {
		h := connected(t)
		h.add(beforeGap, 102, 1200)
		h.interrupt("10:01:00")
		h.resume("10:02:00")
		h.add(afterGap, 103, 1500)
		h.add("10:03:10", 104, 1900)
		return h
	}
	onStart := run("10:01:00", "10:02:03")
	onStart.expect("10:04:00", map[string]string{
		"10:01": "102/102/102/102 200 缺",
		"10:02": "103/103/103/103 0 缺",
		"10:03": "104/104/104/104 400",
	})
	inside := run("10:01:00.001", "10:02:02.999")
	inside.expect("10:04:00", map[string]string{
		"10:01": "102/102/102/102 0 缺",
		"10:03": "104/104/104/104 0 缺", // 10:02 的快照落在缺口内部，与下一分钟不连续
	})
}

// 方案第 5 节的三个换算例子。
func TestClockSkew(t *testing.T) {
	testsandbox.New(t)
	t.Run("本机快 2 分钟", func(t *testing.T) {
		h := newHarness(t)
		h.skew = 2 * time.Minute
		h.resume("09:00:00")
		h.add("10:28:59", 101, 1000)
		h.interrupt("10:31:00")
		h.resume("10:32:00")
		h.add("10:30:01", 102, 5000)
		h.expect("10:35:00", map[string]string{"10:28": "100/101/100/101 1000", "10:29": "", "10:30": "102/102/102/102 0 缺"})
		h.expectGaps("10:35:00", "10:28", "10:30", "10:29 10:30")
	})
	t.Run("本机快 5 秒", func(t *testing.T) {
		h := newHarness(t)
		h.skew = 5 * time.Second
		h.resume("09:00:00")
		h.add("10:29:57", 101, 1000)
		h.interrupt("10:30:03")
		h.resume("10:30:06")
		h.add("10:30:02", 102, 5000)
		h.expect("10:35:00", map[string]string{"10:29": "100/101/100/101 1000 缺", "10:30": "102/102/102/102 0 缺"})
	})
	t.Run("本机慢 50 秒", func(t *testing.T) {
		h := newHarness(t)
		h.skew = -50 * time.Second
		h.resume("09:00:00")
		h.add("10:28:59", 101, 1000)
		h.interrupt("10:28:10")
		h.resume("10:28:30")
		h.add("10:30:01", 102, 5000)
		// 10:28:59 落在换算后的缺口内，不能认定为当天第一根。
		h.expect("10:35:00", map[string]string{"10:28": "101/101/101/101 0 缺", "10:29": "", "10:30": "102/102/102/102 0 缺"})
		h.expectGaps("10:35:00", "10:28", "10:30", "10:28 10:29 10:30")
	})
}

func TestEarlyFlatBarRevoked(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.skew = 2 * time.Minute
	h.resume("09:00:00")
	h.add("10:00:00", 101, 1000)
	delivered := h.b.TakeClosed(at("10:05:00"))
	if b, ok := find(delivered, "10:02"); !ok || show(b) != "101/101/101/101 0" {
		t.Fatalf("应先提早交付平线：%v", delivered)
	}
	h.interrupt("10:04:00")
	h.expect("10:05:00", map[string]string{"10:01": "101/101/101/101 0", "10:02": ""})
	h.expectGaps("10:05:00", "10:01", "10:02", "10:02")
}

// 当天中途校时：先快 2 分钟，之后准确，两处缺口位置都正确。
func TestClockCorrectedDuringDay(t *testing.T) {
	testsandbox.New(t)
	h := newHarness(t)
	h.skew = 2 * time.Minute
	h.resume("09:00:00")
	h.add("09:59:50", 101, 1000)
	h.interrupt("10:02:10") // 来源 10:00:10
	h.resume("10:02:20")
	h.add("10:00:30", 101, 1100)
	h.add("10:02:30", 101, 1200) // 偏快时终点不前移：10:00:10 至 10:02:23 都算缺口
	h.skew = 0
	h.add("10:30:10", 101, 2000)
	h.interrupt("10:31:10")
	h.resume("10:31:20")
	h.add("10:32:10", 101, 2500)
	h.expectGaps("10:33:03", "09:58", "14:59", "10:00 10:01 10:02 10:31 10:32") // 10:32 的成交量跨过第二段缺口
}

// 清淡证券长时间没有推送后断线：断线之前确认连接正常的平线保留。
func TestQuietStockKeepsFlatBars(t *testing.T) {
	testsandbox.New(t)
	h := connected(t)
	h.interrupt("10:30:00")
	h.expect("10:32:00", map[string]string{"10:01": "101/101/101/101 0", "10:29": "101/101/101/101 0", "10:30": ""})
	h.expectGaps("10:31:03", "09:30", "14:59", "10:30")
}

func TestGapEndWithoutUsableOffset(t *testing.T) {
	testsandbox.New(t)
	t.Run("只有一份很旧的快照时终点不前移", func(t *testing.T) {
		h := newHarness(t)
		h.resume("10:05:00")
		old := h.snapshot("10:00:00", 101, 1000)
		old.ReceivedAt = at("10:05:01")
		h.addSnapshot(old)
		h.add("10:05:30", 102, 1500)
		h.expect("10:05:40", map[string]string{"10:05": "102/102/102/102 0 缺"})
		h.expectGaps("10:06:03", "10:04", "10:05", "10:04 10:05")
	})
	t.Run("没有时差记录时两端各扩 60 秒", func(t *testing.T) {
		for _, tc := range []struct{ resume, want string }{{"09:23:59", ""}, {"09:24:00", ""}, {"09:24:01", "09:30"}} {
			h := newHarness(t)
			h.resume(tc.resume)
			h.expectGaps("09:31:03", "09:30", "09:30", tc.want)
		}
		h := newHarness(t)
		h.resume("09:00:00")
		h.interrupt("10:01:30")
		h.resume("10:02:30")
		h.expectGaps("10:05:00", "09:30", "10:01", "10:00 10:01") // 起点扩到 10:00:30；没有价格也要列出
	})
}

func TestStaleSnapshotsAfterRecovery(t *testing.T) {
	testsandbox.New(t)
	scene := func(t *testing.T) (*harness, func(string, marketdata.Price, int64)) {
		h := newHarness(t)
		h.resume("09:00:00")
		h.add("10:30:50", 101, 1000)
		h.interrupt("10:31:00")
		h.resume("10:35:00")
		return h, func(source string, price marketdata.Price, volume int64) {
			s := h.snapshot(source, price, volume)
			s.ReceivedAt = at("10:35:05")
			h.addSnapshot(s)
		}
	}
	t.Run("重复收到断线前最后一份", func(t *testing.T) {
		h, late := scene(t)
		late("10:30:50", 101, 1000)
		h.add("10:35:10", 103, 9000)
		h.expect("10:36:00", map[string]string{"10:30": "100/101/100/101 1000", "10:35": "103/103/103/103 0 缺"})
	})
	t.Run("来源时刻在缺口内", func(t *testing.T) {
		h, late := scene(t)
		late("10:33:20", 102, 4000)
		h.add("10:35:10", 103, 9000)
		h.expect("10:36:00", map[string]string{"10:33": "102/102/102/102 0 缺", "10:35": "103/103/103/103 0 缺"})
	})
	t.Run("中断时刻早于已处理的快照", func(t *testing.T) {
		build := func(reportFirst bool) ([]Bar, []time.Time) {
			h := connected(t)
			feed := func() {
				h.add("10:32:10", 102, 4000)
				h.add("10:33:10", 103, 4500)
			}
			if !reportFirst {
				feed()
			}
			h.interrupt("10:31:00")
			h.resume("10:35:00")
			if reportFirst {
				feed()
			}
			h.add("10:35:10", 104, 9000)
			h.expect("10:36:00", map[string]string{"10:32": "102/102/102/102 0 缺", "10:35": "104/104/104/104 0 缺"})
			return h.bars("10:36:00"), h.b.Gaps(at("10:36:00"))
		}
		lateBars, lateGaps := build(false)
		bars, gaps := build(true)
		if !slices.Equal(lateBars, bars) || !slices.Equal(lateGaps, gaps) {
			t.Errorf("结果不同：\n%v %v\n%v %v", lateBars, lateGaps, bars, gaps)
		}
	})
}

func TestTakeClosed(t *testing.T) {
	testsandbox.New(t)
	take := func(h *harness, now string) map[string]string {
		bars := h.b.TakeClosed(at(now))
		checkBars(h.t, bars)
		out := map[string]string{}
		for _, b := range bars {
			if !b.Closed {
				t.Errorf("TakeClosed 返回了没走完的 %s", b.Start)
			}
			out[b.Start.Format("15:04")] = show(b)
		}
		return out
	}
	h := connected(t)
	if got := take(h, "10:00:50"); len(got) != 0 {
		t.Fatalf("还没走完：%v", got)
	}
	if got := take(h, "10:02:03"); len(got) != 2 || got["10:00"] == "" || got["10:01"] != "101/101/101/101 0" {
		t.Fatalf("首次取走：%v", got)
	}
	if got := take(h, "10:02:03"); len(got) != 0 {
		t.Fatalf("未变化的重复返回：%v", got)
	}
	h.add("10:00:40", 105, 1200) // 迟到，改变 10:00，10:01 的平线价随之改变
	if got := take(h, "10:02:03"); len(got) != 2 || got["10:00"] != "100/105/100/105 1200" {
		t.Fatalf("迟到修正：%v", got)
	}

	h.interrupt("10:01:30")
	if got := take(h, "10:02:03"); len(got) != 0 { // 10:00 不受影响，10:01 撤销
		t.Fatalf("撤销后不应返回：%v", got)
	}
	h.expectGaps("10:02:03", "10:00", "10:01", "10:01")

	// 迟到的异常快照同样撤销平线。
	h = connected(t)
	take(h, "10:03:03")
	bad := h.snapshot("10:02:10", 100, -1)
	if err := h.b.Add(bad); err == nil {
		t.Fatal("应拒收")
	}
	h.expect("10:03:03", map[string]string{"10:01": "101/101/101/101 0", "10:02": ""})
	h.expectGaps("10:03:03", "10:01", "10:02", "10:02")

	// now 回退（本机往回校时）时末尾平线暂时算作没走完，不是撤销，之后不重复交付。
	h = connected(t)
	take(h, "10:02:03")
	take(h, "10:01:00")
	if got := take(h, "10:02:03"); len(got) != 0 {
		t.Fatalf("now 回退后重复交付：%v", got)
	}

	// 真正撤销过的平线再出现时要重新交付：校时后缺口变窄。
	h = newHarness(t)
	h.skew = 2 * time.Minute
	h.resume("09:00:00")
	h.add("10:00:00", 101, 1000)
	take(h, "10:05:00")
	h.interrupt("10:04:00")
	h.resume("10:04:10")
	take(h, "10:05:00")
	h.expectGaps("10:05:00", "10:02", "10:03", "10:02 10:03")
	h.skew = 0
	h.add("10:04:20", 101, 1000)
	if got := take(h, "10:05:00"); len(got) != 2 || got["10:02"] == "" || got["10:03"] == "" {
		t.Fatalf("撤销后再出现：%v", got)
	}
}
