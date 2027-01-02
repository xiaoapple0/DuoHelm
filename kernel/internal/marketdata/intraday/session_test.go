package intraday

import (
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
)

func names(syms ...marketdata.Symbol) []string {
	var out []string
	for _, s := range syms {
		out = append(out, s.String())
	}
	return out
}

func TestSubscriptionFollowsUniverse(t *testing.T) {
	h := newHarness(t, bj(10, 0, 0), nil, symB)
	h.uni.snap.IndexReady = false
	h.start()
	s, list := h.stream()
	if !slices.Equal(list, names(symB)) {
		t.Errorf("成分股未知时只订阅自选: %v", list)
	}
	update := func(snap universe.Snapshot) []string {
		h.universe(func(u *fakeUniverse) { u.update(snap) })
		return h.sent(s) // 同一条流上发新列表
	}
	watch := []marketdata.Symbol{symA, symB}
	if got := update(universe.Snapshot{IndexReady: true, Index: []marketdata.Symbol{symC, symA}, Watchlist: watch}); !slices.Equal(got, names(symC, symA, symB)) {
		t.Errorf("先成分股后自选且不重复: %v", got)
	}
	if got := update(universe.Snapshot{Watchlist: watch}); !slices.Equal(got, names(symC, symA, symB)) {
		t.Errorf("成分股变为未知时不移出: %v", got)
	}
	h.live(s, symC, symA, symB)
	if got := update(universe.Snapshot{IndexReady: true, Index: []marketdata.Symbol{symC}}); !slices.Equal(got, names(symC)) {
		t.Errorf("移出: %v", got)
	}
	if _, err := h.svc.Quote(symB); !errors.Is(err, ErrNotSubscribed) {
		t.Errorf("移出后: %v", err)
	}
	// 移出后又加入、插件没有发新状态时，按最近一份状态恢复生效。
	update(universe.Snapshot{IndexReady: true, Index: []marketdata.Symbol{symC, symB}})
	if st := h.svc.Status(); st.Active != 2 {
		t.Errorf("状态 = %+v", st)
	}
	h.noStream()
}

func TestEmptyUniverseEndsStream(t *testing.T) {
	h := started(t, bj(10, 0, 0), symA)
	s, _ := h.stream()
	h.live(s, symA)
	h.run(bj(10, 0, 10))
	h.quoteNow(s, symA, 100_000, 100)
	h.run(bj(10, 5, 0))
	h.quoteNow(s, symA, 100_000, 200) // 移出时按连接最后一份快照推算中断时刻
	h.universe(func(u *fakeUniverse) { u.update(universe.Snapshot{IndexReady: true}) })
	h.cancelled(s)
	h.run(bj(10, 8, 0))
	h.noStream()
	if h.logs.count("订阅流结束") != 0 {
		t.Errorf("名单变空不算错误:\n%s", h.logs.String())
	}
	h.universe(func(u *fakeUniverse) {
		u.update(universe.Snapshot{IndexReady: true, Watchlist: []marketdata.Symbol{symA}})
	})
	s, _ = h.stream() // 立即打开，不用等待
	h.live(s, symA)
	if !h.gap(symA, "10:06") || h.gap(symA, "10:02") {
		t.Errorf("移出期间列为缺口: %v", h.gaps(symA))
	}
}

func TestQuoteStates(t *testing.T) {
	h := started(t, bj(10, 0, 0), symA)
	s, _ := h.stream()
	want := func(step string, state QuoteState) {
		t.Helper()
		if got := h.state(symA); got != state {
			t.Errorf("%s: %s，期望 %s", step, got, state)
		}
	}
	want("刚打开", QuoteWaiting)
	h.live(s, symA)
	h.quoteNow(s, symA, 100_000, 100)
	want("收到快照", QuoteLive)
	h.breaks(s, io.EOF)
	want("流断开", QuoteInterrupted)
	h.run(bj(10, 0, 2))
	s, _ = h.stream()
	h.live(s, symA)
	want("重新生效但没有新快照", QuoteInterrupted)
	h.push(s, snapMsg(snapshot(symA, bj(9, 59, 0), 90_000, 90)))
	want("较旧的快照", QuoteInterrupted)
	bad := snapshot(symA, h.clock.Now(), 100_000, 100)
	future := clockAt(tuesday, 10, 0, 0).UnixNano()
	bad.SourceTimeNs = &future
	h.push(s, snapMsg(bad))
	want("被拒收的快照", QuoteInterrupted)
	h.quoteNow(s, symA, 101_000, 200)
	want("新快照", QuoteLive)
	if q, err := h.svc.Quote(symA); err != nil || q.Snapshot.LastPrice != 101_000 {
		t.Errorf("最新行情 = %+v %v", q, err)
	}
}

func TestInterruptUsesLastConfirmedTime(t *testing.T) {
	h := started(t, bj(10, 29, 0), symA, symB)
	s, _ := h.stream()
	h.live(s, symA, symB)
	feed(h, s, symA, bj(10, 29, 5))
	feed(h, s, symB, bj(10, 29, 30), bj(10, 30, 10))
	// 10:31:10 才上报失效（约 60 秒的发现延迟之内），这时 10:30 的平线已经写入。按上报时刻中断的话它不会被撤销。
	h.run(bj(10, 31, 10))
	if _, ok := h.stored(symA)["10:30"]; !ok {
		t.Fatalf("前提：10:30 的平线应已写入: %v", h.stored(symA))
	}
	h.push(s, statusMsg(conn(1, []marketdata.Symbol{symA, symB})))
	h.run(bj(10, 32, 3))
	for _, m := range []string{"10:30", "10:31"} {
		if !h.gap(symA, m) {
			t.Errorf("%s 应在缺口里: %v", m, h.gaps(symA))
		}
	}
	if _, ok := h.stored(symA)["10:31"]; ok {
		t.Error("10:31 不应写成平线")
	}
}

func TestOneConnectionLossIsIsolated(t *testing.T) {
	h := started(t, bj(10, 0, 0), symA, symB, symC)
	s, _ := h.stream()
	c1, c2, c3 := []marketdata.Symbol{symA}, []marketdata.Symbol{symB}, []marketdata.Symbol{symC}
	h.push(s, statusMsg(conn(1, c1, symA), conn(2, c2, symB), conn(3, c3, symC)))
	for _, sym := range []marketdata.Symbol{symA, symB, symC} {
		h.quoteNow(s, sym, 100_000, 100)
	}
	down := conn(1, c1)
	down.State = realtimev1.ConnectionState_CONNECTION_STATE_INTERRUPTED
	broken := conn(3, c3, symC, symA) // live 不是 assigned 的子集
	h.push(s, statusMsg(down, conn(2, c2, symB), broken))
	for sym, want := range map[marketdata.Symbol]QuoteState{symA: QuoteInterrupted, symB: QuoteLive, symC: QuoteInterrupted} {
		if got := h.state(sym); got != want {
			t.Errorf("%s = %s，期望 %s", sym, got, want)
		}
	}
	unspecified := conn(2, c2, symB)
	unspecified.State = realtimev1.ConnectionState_CONNECTION_STATE_UNSPECIFIED
	h.push(s, statusMsg(unspecified))
	if got := h.state(symB); got != QuoteInterrupted {
		t.Errorf("状态未指定: %s", got)
	}
	st := h.svc.Status()
	if st.Active != 0 || len(st.Connections) != 1 || st.Wanted != 3 {
		t.Errorf("状态 = %+v", st)
	}
	h.noStream()
}

// reconnectsAfter 断言下一条流恰好在 d 之后打开。
func reconnectsAfter(h *harness, d time.Duration) *fakeStream {
	h.t.Helper()
	at := h.clock.Now()
	if d > time.Second {
		h.run(at.Add(d - time.Second))
		h.noStream()
	}
	h.run(at.Add(d))
	s, _ := h.stream()
	return s
}

func TestReconnect(t *testing.T) {
	t.Run("间隔与重置", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), symA)
		s, _ := h.stream()
		for _, d := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
			h.breaks(s, errors.New("连不上"))
			h.cancelled(s)
			s = reconnectsAfter(h, d*time.Second)
		}
		h.live(s, symA)
		h.run(h.clock.Now().Add(61 * time.Second))
		h.breaks(s, io.EOF)
		reconnectsAfter(h, time.Second)
	})
	t.Run("首条状态超时", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), symA)
		s, _ := h.stream()
		h.run(bj(10, 0, 29))
		if s.ctx.Err() != nil {
			t.Fatal("29 秒时不应超时")
		}
		h.run(bj(10, 0, 30))
		h.cancelled(s)
		reconnectsAfter(h, time.Second)
	})
	t.Run("发送出错", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), symA)
		s, _ := h.stream()
		h.live(s, symA)
		s.sendErr = errors.New("发送失败")
		h.universe(func(u *fakeUniverse) {
			u.update(universe.Snapshot{IndexReady: true, Watchlist: []marketdata.Symbol{symA, symB}})
		})
		h.sent(s)
		h.events++
		h.await("event", h.events)
		h.cancelled(s)
		reconnectsAfter(h, time.Second)
	})
	t.Run("旧流迟到的事件被丢弃", func(t *testing.T) {
		h := newHarness(t, bj(10, 0, 0), nil, symA)
		b := h.svc.newDay(monday, bj(10, 0, 0))
		h.svc.link = &link{}
		h.svc.handle(streamEvent{from: &link{}, msg: statusMsg(conn(1, []marketdata.Symbol{symA}, symA)).msg}, bj(10, 0, 0))
		if b.activeCount() != 0 {
			t.Error("旧连接的事件应丢弃")
		}
		h.svc.link = nil
	})
	t.Run("被新流取代后当天不再订阅", func(t *testing.T) {
		h := started(t, bj(14, 0, 0), symA)
		s, _ := h.stream()
		h.live(s, symA)
		h.quoteNow(s, symA, 100_000, 100)
		h.breaks(s, status.Error(codes.Aborted, "被新的订阅流取代"))
		h.cancelled(s)
		if got := h.state(symA); got != QuoteInterrupted {
			t.Errorf("应标为中断: %s", got)
		}
		h.run(bj(15, 5, 0))
		h.noStream()
		if st := h.svc.Status(); !st.Final || h.logs.count("今天不再订阅") == 0 {
			t.Errorf("15:05 照常收尾: %+v", st)
		}
		h.wake(clockAt(tuesday, 8, 59, 30), time.Minute)
		h.stream()
	})
}

func TestSilentConnectionReconnects(t *testing.T) {
	many := manySymbols(51)
	other := []marketdata.Symbol{symA}
	all := append(slices.Clone(many), symA)
	full := statusMsg(conn(1, many, many...))
	both := func(first ...marketdata.Symbol) recvItem {
		return statusMsg(conn(1, many, first...), conn(2, other, symA))
	}
	alive := func(t *testing.T, h *harness, s *fakeStream) {
		t.Helper()
		if s.ctx.Err() != nil {
			t.Fatalf("不应重连\n%s", h.logs.String())
		}
		h.noStream()
	}
	t.Run("60 秒没有快照时重连", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), many...)
		s, _ := h.stream()
		h.push(s, full)
		h.run(bj(10, 0, 5))
		h.quoteNow(s, many[0], 100_000, 1)
		h.run(bj(10, 1, 4))
		alive(t, h, s)
		h.run(bj(10, 1, 5))
		h.cancelled(s)
		if h.logs.count("没有任何快照") != 1 {
			t.Errorf("应记原因:\n%s", h.logs.String())
		}
	})
	t.Run("午休、收盘集合竞价和少量代码不重连", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			from, to time.Time
			n        int
		}{
			{"午休", bj(11, 30, 0), bj(13, 0, 59), 50},
			{"收盘集合竞价", bj(14, 57, 0), bj(15, 0, 0), 50},
			{"少量代码", bj(10, 0, 0), bj(10, 5, 0), 49},
		} {
			h := started(t, tc.from, many...)
			s, _ := h.stream()
			h.push(s, statusMsg(conn(1, many, many[:tc.n]...)))
			h.run(tc.to)
			if s.ctx.Err() != nil {
				t.Errorf("%s: 不应重连\n%s", tc.name, h.logs.String())
			}
		}
	})
	t.Run("盘中启动", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), many...)
		s, _ := h.stream()
		h.push(s, full)
		h.advance(time.Second)
		h.quoteNow(s, many[0], 100_000, 1)
		h.advance(time.Second)
		alive(t, h, s)
		if st := h.svc.Status(); st.Active != len(many) {
			t.Errorf("不应调用 Interrupt: %+v", st)
		}
		if got := h.state(many[0]); got != QuoteLive {
			t.Errorf("状态 = %s", got)
		}
	})
	t.Run("生效后一直没有快照", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), many...)
		s, _ := h.stream()
		h.push(s, full)
		h.run(bj(10, 0, 59))
		alive(t, h, s)
		h.run(bj(10, 1, 0))
		h.cancelled(s)
	})
	t.Run("生效数降到 49 再回到 50 重新计时", func(t *testing.T) {
		h := started(t, bj(10, 0, 0), many...)
		s, _ := h.stream()
		h.push(s, statusMsg(conn(1, many, many[:50]...)))
		h.run(bj(10, 0, 40))
		h.push(s, statusMsg(conn(1, many, many[:49]...)))
		h.run(bj(10, 0, 45))
		h.push(s, statusMsg(conn(1, many, many[:50]...)))
		h.run(bj(10, 1, 44))
		alive(t, h, s)
		h.run(bj(10, 1, 45))
		h.cancelled(s)
	})
	// recovered 让连接 1 收到过快照后失效超过 60 秒，期间连接 2 一直有快照，然后连接 1 恢复生效状态。
	recovered := func(t *testing.T) (*harness, *fakeStream) {
		h := started(t, bj(10, 0, 0), all...)
		s, _ := h.stream()
		h.push(s, both(many...))
		h.quoteNow(s, many[0], 100_000, 1)
		h.push(s, both())
		for i := range 20 {
			h.run(bj(10, 0, 5*(i+1)))
			h.quoteNow(s, symA, 100_000, int64(i+1))
		}
		h.push(s, both(many...))
		return h, s
	}
	t.Run("失效后恢复", func(t *testing.T) {
		h, s := recovered(t)
		h.advance(time.Second)
		h.quoteNow(s, many[0], 100_000, 2)
		h.advance(time.Second)
		alive(t, h, s)
		if got := h.state(symA); got != QuoteLive {
			t.Errorf("连接 2 的证券不应中断: %s", got)
		}
	})
	t.Run("恢复后一直没有快照", func(t *testing.T) {
		h, s := recovered(t)
		from := h.clock.Now()
		for i := range 5 {
			h.run(from.Add(time.Duration(i+1) * 10 * time.Second))
			h.quoteNow(s, symA, 100_000, int64(100+i))
		}
		h.run(from.Add(59 * time.Second))
		alive(t, h, s)
		h.run(from.Add(60 * time.Second))
		h.cancelled(s)
	})
}

func TestBadSnapshotIsReported(t *testing.T) {
	h := started(t, bj(10, 28, 50), symA)
	s, _ := h.stream()
	h.live(s, symA)
	feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 10))
	bad := snapshot(symA, h.clock.Now(), 100_000, 400)
	bad.Volume = -1
	h.push(s, snapMsg(bad))
	h.run(bj(10, 31, 10))
	if !h.gap(symA, "10:30") || h.gap(symA, "10:29") {
		t.Errorf("坏快照所在分钟应是缺口: %v", h.gaps(symA))
	}
	if _, ok := h.stored(symA)["10:30"]; ok {
		t.Error("不完整的分钟不应写入")
	}
	if h.logs.count("丢弃不合规的快照") != 1 {
		t.Errorf("应限频告警:\n%s", h.logs.String())
	}
	unknown := snapshot(symA, h.clock.Now(), 100_000, 500)
	unknown.Symbol = "不是代码"
	h.push(s, snapMsg(unknown))
	h.cancelled(s)
	reconnectsAfter(h, time.Second)
}

func TestClockJumpInterrupts(t *testing.T) {
	running := func(t *testing.T) (*harness, *fakeStream) {
		h := started(t, bj(10, 28, 50), symA)
		s, _ := h.stream()
		h.live(s, symA)
		feed(h, s, symA, bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 10))
		return h, s
	}
	t.Run("前跳", func(t *testing.T) {
		h, s := running(t)
		h.wake(bj(10, 32, 0), time.Second)
		if got := h.state(symA); got != QuoteInterrupted {
			t.Errorf("跳变后应先变为中断: %s", got)
		}
		// 缓冲里跳变前收到的快照不恢复实时。
		h.push(s, snapMsg(snapshot(symA, bj(10, 30, 11), 100_000, 400)))
		if got := h.state(symA); got != QuoteInterrupted {
			t.Errorf("旧快照不应恢复实时: %s", got)
		}
		h.quoteNow(s, symA, 100_000, 500)
		if got := h.state(symA); got != QuoteLive {
			t.Errorf("新快照应恢复实时: %s", got)
		}
		h.run(bj(10, 33, 10))
		for _, m := range []string{"10:30", "10:31", "10:32"} {
			if !h.gap(symA, m) {
				t.Errorf("%s 应是缺口: %v", m, h.gaps(symA))
			}
		}
	})
	t.Run("倒退", func(t *testing.T) {
		h, _ := running(t)
		h.run(bj(10, 30, 30))
		h.wake(bj(10, 29, 58), time.Second)
		h.run(bj(10, 31, 10))
		if !h.gap(symA, "10:30") || h.logs.count("时间跳变") != 1 {
			t.Errorf("倒退超过 1 秒应列缺口: %v\n%s", h.gaps(symA), h.logs.String())
		}
	})
	t.Run("10 秒以内不处理", func(t *testing.T) {
		h, _ := running(t)
		h.wake(bj(10, 30, 19), time.Second)
		if h.logs.count("时间跳变") != 0 {
			t.Errorf("10 秒以内不是跳变:\n%s", h.logs.String())
		}
	})
	t.Run("等待重连时时间倒退一小时", func(t *testing.T) {
		h, s := running(t)
		for _, d := range []time.Duration{1, 2, 4, 8} {
			h.breaks(s, io.EOF)
			s = reconnectsAfter(h, d*time.Second)
		}
		h.breaks(s, io.EOF) // 正在等 16 秒
		h.clock.set(h.clock.Now().Add(-time.Hour))
		h.advance(time.Second)
		reconnectsAfter(h, 16*time.Second)
	})
	t.Run("前跳后不立即误判静默", func(t *testing.T) {
		many := manySymbols(50)
		h := started(t, bj(10, 0, 0), many...)
		s, _ := h.stream()
		h.live(s, many...)
		h.quoteNow(s, many[0], 100_000, 1)
		h.wake(bj(10, 30, 0), time.Second)
		h.run(bj(10, 30, 59))
		if s.ctx.Err() != nil {
			t.Fatalf("不应重连:\n%s", h.logs.String())
		}
		h.run(bj(10, 31, 2))
		h.cancelled(s)
	})
	t.Run("前跳过 15:05 先标中断再收盘", func(t *testing.T) {
		h, s := running(t)
		h.wake(bj(15, 6, 0), time.Second)
		h.cancelled(s)
		st := h.svc.Status()
		if !st.Final || h.state(symA) != QuoteInterrupted || !h.gap(symA, "10:30") || !h.gap(symA, "14:59") {
			t.Errorf("状态 = %+v %s", st, h.state(symA))
		}
	})
	t.Run("慢读写不当成跳变", func(t *testing.T) {
		syms := []marketdata.Symbol{symA, symB, symC}
		h := started(t, bj(10, 28, 50), syms...)
		s, _ := h.stream()
		h.live(s, syms...)
		for i, at := range []time.Time{bj(10, 28, 56), bj(10, 29, 30), bj(10, 30, 10)} {
			h.run(at)
			for _, sym := range syms {
				h.quoteNow(s, sym, 100_000, int64(i+1))
			}
		}
		// 整批被判不合规后按证券拆开重写，每次写 4 秒：合起来超过 10 秒，但每一步之间都看过时间。
		h.run(bj(10, 30, 20))
		first := true
		h.bars.set(func(b *testBars) {
			b.putErr = func([]marketdata.Bar) error {
				h.clock.set(h.clock.Now().Add(4 * time.Second))
				if first {
					first = false
					return errInvalidBatch
				}
				return nil
			}
		})
		h.run(bj(10, 31, 2))
		puts := h.bars.putCount()
		h.advance(time.Second) // 三只证券的 10:30 在 10:31:03 的同一次检查里取出
		if h.bars.putCount()-puts < 4 {
			t.Fatalf("前提不成立：只写了 %d 次", h.bars.putCount()-puts)
		}
		if h.logs.count("时间跳变") != 0 {
			t.Errorf("慢读写不应当成跳变:\n%s", h.logs.String())
		}
	})
}
