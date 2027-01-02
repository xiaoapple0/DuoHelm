package intraday

import (
	"errors"
	"slices"
	"testing"
	"time"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
)

// liveBook 返回名单含 syms、全部在连接 1 上于 at 生效的账本。
func liveBook(at time.Time, syms ...marketdata.Symbol) *book {
	b := newBook(monday, at)
	b.setList(universe.Snapshot{IndexReady: true, Watchlist: syms}, at)
	for _, sym := range syms {
		b.activate(b.securities[sym], 1, at)
	}
	return b
}

func accept(t *testing.T, b *book, sym marketdata.Symbol, at time.Time, price, volume int64) {
	t.Helper()
	s := converted(t, sym, at, price, volume)
	b.connSeen[1] = s.ReceivedAt
	if err := b.accept(b.securities[sym], s); err != nil {
		t.Fatal(err)
	}
}

func TestQuoteTransitions(t *testing.T) {
	testsandbox.New(t)
	b := liveBook(bj(10, 0, 0), symA)
	sec := b.securities[symA]
	want := func(step string, state QuoteState, price marketdata.Price) {
		t.Helper()
		if q := sec.latest(); q.State != state || q.Snapshot.LastPrice != price {
			t.Errorf("%s: %s %d，期望 %s %d", step, q.State, q.Snapshot.LastPrice, state, price)
		}
	}
	want("还没有快照", QuoteWaiting, 0)
	accept(t, b, symA, bj(10, 0, 5), 100_000, 100)
	want("收到快照", QuoteLive, 100_000)
	b.deactivate(sec, bj(10, 0, 6))
	want("断开", QuoteInterrupted, 100_000)
	b.activate(sec, 1, bj(10, 0, 20))
	want("恢复但没有新快照", QuoteInterrupted, 100_000)
	accept(t, b, symA, bj(10, 0, 4), 90_000, 90)
	want("较旧的快照", QuoteInterrupted, 100_000)
	old := converted(t, symA, bj(10, 0, 30), 130_000, 130)
	old.SourceTime = clockAt(monday.AddDays(1), 10, 0, 0) // 被 Builder 拒收
	if err := b.accept(sec, old); err == nil {
		t.Fatal("应被拒收")
	}
	want("被拒收的快照", QuoteInterrupted, 100_000)
	accept(t, b, symA, bj(10, 0, 31), 110_000, 140)
	want("新快照", QuoteLive, 110_000)
	b.corrupt(sec, bj(10, 0, 40), bj(10, 0, 40))
	want("坏快照", QuoteInterrupted, 110_000)
	accept(t, b, symA, bj(10, 0, 50), 120_000, 150)
	b.closeQuotes()
	want("收盘", QuoteClosed, 120_000)

	q := sec.latest()
	q.Snapshot.Bids = append(q.Snapshot.Bids, marketdata.Level{})
	if len(sec.quote.Bids) != 0 {
		t.Error("Quote 应返回副本")
	}
}

// 时间跳变后行情先变为中断；缓冲里跳变前收到的快照不能让它恢复实时。时钟倒退后没有来源时刻的新快照不能一直
// 被旧快照挡住。
func TestQuoteAfterJump(t *testing.T) {
	testsandbox.New(t)
	b := liveBook(bj(10, 0, 0), symA)
	sec := b.securities[symA]
	accept(t, b, symA, bj(10, 0, 5), 100_000, 100)
	if n := b.jump(bj(10, 0, 6), bj(10, 20, 0)); n != 1 || sec.state != QuoteInterrupted {
		t.Fatalf("跳变后: affected=%d state=%s", n, sec.state)
	}
	accept(t, b, symA, bj(10, 0, 7), 101_000, 110)
	if sec.state != QuoteInterrupted {
		t.Errorf("跳变前收到的快照不应恢复实时: %s", sec.state)
	}
	accept(t, b, symA, bj(10, 20, 1), 102_000, 120)
	if sec.state != QuoteLive {
		t.Errorf("跳变后收到的快照应恢复实时: %s", sec.state)
	}

	b.jump(bj(10, 20, 2), bj(9, 40, 0))
	s := converted(t, symA, bj(9, 40, 1), 103_000, 130)
	s.SourceTime = time.Time{}
	sec.quote.SourceTime = time.Time{}
	sec.unordered = true
	if err := b.accept(sec, s); err != nil {
		t.Fatal(err)
	}
	if sec.state != QuoteLive || sec.quote.LastPrice != 103_000 {
		t.Errorf("时钟倒退后的新快照: %s %d", sec.state, sec.quote.LastPrice)
	}
}

func TestInterruptAt(t *testing.T) {
	testsandbox.New(t)
	b := liveBook(bj(10, 0, 0), symA, symB)
	sec := b.securities[symA]
	if at := b.interruptAt(sec, bj(10, 5, 0)); !at.Equal(bj(10, 0, 0)) {
		t.Errorf("没有快照时用生效时刻: %v", at)
	}
	accept(t, b, symB, bj(10, 0, 1), 100_000, 1) // 同一连接的另一只
	if at := b.interruptAt(sec, bj(10, 5, 0)); !at.Equal(bj(10, 0, 0)) {
		t.Errorf("早于生效时刻的用生效时刻: %v", at)
	}
	accept(t, b, symB, bj(10, 0, 30), 100_000, 2)
	if at := b.interruptAt(sec, bj(10, 5, 0)); !at.Equal(bj(10, 0, 27)) {
		t.Errorf("连接最近一份快照减 3 秒: %v", at)
	}
	if at := b.interruptAt(sec, bj(10, 0, 10)); !at.Equal(bj(10, 0, 10)) {
		t.Errorf("不晚于当前时刻: %v", at)
	}
}

func TestBookNeverActiveAndListChanges(t *testing.T) {
	testsandbox.New(t)
	b := newBook(monday, bj(10, 0, 0))
	// 成分股未知：只有自选，不在名单里的算未知。
	b.setList(universe.Snapshot{Watchlist: []marketdata.Symbol{symB}}, bj(10, 0, 0))
	if _, err := b.lookup(symA); !errors.Is(err, ErrUnknown) {
		t.Errorf("成分股未知: %v", err)
	}
	// 成分股到达：先成分股后只在自选里的，不重复。
	b.setList(universe.Snapshot{IndexReady: true, Index: []marketdata.Symbol{symC, symA}, Watchlist: []marketdata.Symbol{symA, symB}}, bj(10, 0, 0))
	if !slices.Equal(b.want, []marketdata.Symbol{symC, symA, symB}) {
		t.Errorf("名单顺序 = %v", b.want)
	}
	// 从未生效也列出已走完的全部分钟。
	b.seen = bj(15, 30, 0)
	sec, err := b.lookup(symA)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.gapQuery(symA, sec, b.asOf()).missing(nil); len(got) != 240 {
		t.Errorf("从未生效的缺口 = %d 分钟", len(got))
	}
	// 成分股变回未知时不移出；移出自选的按中断处理。
	b.activate(b.securities[symB], 1, bj(10, 0, 0))
	b.setList(universe.Snapshot{}, bj(10, 0, 5))
	if !slices.Equal(b.want, []marketdata.Symbol{symC, symA}) || b.securities[symB].active {
		t.Errorf("名单 = %v，symB 生效=%v", b.want, b.securities[symB].active)
	}
	if _, err := b.lookup(symB); !errors.Is(err, ErrNotSubscribed) {
		t.Errorf("移出后: %v", err)
	}
}

// 丢弃过的分钟后来写成功，就不再算缺口。
func TestRewrittenBarLeavesLost(t *testing.T) {
	testsandbox.New(t)
	b := newBook(monday, bj(10, 0, 0))
	b.setList(universe.Snapshot{IndexReady: true, Watchlist: []marketdata.Symbol{symA}}, bj(10, 0, 0))
	sec := b.securities[symA]
	lost := func() bool {
		return slices.Contains(minutes(b.gapQuery(symA, sec, bj(9, 0, 0)).gaps), "10:30")
	}
	batch := []marketdata.Bar{bar(symA, bj(10, 30, 0), 100_000)}
	b.abandon(batch)
	if !lost() {
		t.Fatal("放弃的分钟应是缺口")
	}
	b.done(batch, nil)
	if lost() {
		t.Error("写成功后应从缺口记录里去掉")
	}
}

func TestGapQuery(t *testing.T) {
	testsandbox.New(t)
	at := func(m int) time.Time { return bj(9, 30+m, 0) }
	q := gapQuery{sym: symA, date: monday, gaps: []time.Time{at(0), at(1), at(2), at(3)}, written: map[int64]bool{at(1).Unix(): true, at(2).Unix(): true}}
	rows := []barstore.MinuteBar{
		{Bar: marketdata.Bar{Start: at(0)}, Status: barstore.StatusComputed},  // 以前运行写的：不算缺口
		{Bar: marketdata.Bar{Start: at(1)}, Status: barstore.StatusComputed},  // 本次写入后又失效：仍是缺口
		{Bar: marketdata.Bar{Start: at(2)}, Status: barstore.StatusCorrected}, // 已校正：不算
	}
	if got := minutes(q.missing(rows)); !slices.Equal(got, []string{"09:31", "09:33"}) {
		t.Errorf("缺口 = %v", got)
	}
}

func TestReadStatus(t *testing.T) {
	testsandbox.New(t)
	connected := realtimev1.ConnectionState_CONNECTION_STATE_CONNECTED
	got := readStatus(&realtimev1.SourceStatus{Connections: []*realtimev1.Connection{
		{Id: 1, State: connected, AssignedSymbols: []string{"a", "b"}, LiveSymbols: []string{"a"}},
		{Id: 2, State: connected, AssignedSymbols: []string{"c"}, LiveSymbols: []string{"c", "x"}}, // 不是子集
		{Id: 3, AssignedSymbols: []string{"d"}, LiveSymbols: []string{"d"}},                        // 状态未指定
		{Id: 4, State: realtimev1.ConnectionState_CONNECTION_STATE_CONNECTING, AssignedSymbols: []string{"e"}, LiveSymbols: []string{"e"}},
	}})
	if len(got.live) != 1 || got.live["a"] != 1 {
		t.Errorf("生效 = %v", got.live)
	}
	if len(got.assigned) != 5 || got.connections[0].Live != 1 || got.connections[1].Live != 0 {
		t.Errorf("连接 = %+v", got.connections)
	}
}

func TestToSnapshot(t *testing.T) {
	testsandbox.New(t)
	good := snapshot(symA, bj(10, 0, 0), 100_000, 10)
	if _, err := toSnapshot(symA, good); err != nil {
		t.Fatal(err)
	}
	zero, negative := int64(0), int64(-1)
	for name, mutate := range map[string]func(*realtimev1.Snapshot){
		"缺收到时刻":    func(s *realtimev1.Snapshot) { s.ReceivedAtNs = 0 },
		"来源时刻为 0":  func(s *realtimev1.Snapshot) { s.SourceTimeNs = &zero },
		"显式的 0 价格": func(s *realtimev1.Snapshot) { s.LastPriceE4, s.OpenPriceE4 = &zero, &zero; s.Volume = 0 },
		"显式的 0 昨收": func(s *realtimev1.Snapshot) { s.PrevCloseE4 = &zero },
		"负价格":      func(s *realtimev1.Snapshot) { s.PrevCloseE4 = &negative },
		"缺开盘价":     func(s *realtimev1.Snapshot) { s.OpenPriceE4 = nil },
		"负成交量":     func(s *realtimev1.Snapshot) { s.Volume = -1 },
		"空档位":      func(s *realtimev1.Snapshot) { s.Bids = []*realtimev1.Level{nil} },
		"档位乱序": func(s *realtimev1.Snapshot) {
			s.Asks = []*realtimev1.Level{{PriceE4: 2, Volume: 1}, {PriceE4: 1, Volume: 1}}
		},
	} {
		s := snapshot(symA, bj(10, 0, 0), 100_000, 10)
		mutate(s)
		if _, err := toSnapshot(symA, s); err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
}

// Book 给出账本日期、定稿标记和按订阅顺序排列的生效状态：从未生效的也列出，失效后生效时刻为零值，返回的是副本。
func TestBookView(t *testing.T) {
	testsandbox.New(t)
	idle := newHarness(t, bj(10, 0, 0), nil, symA)
	if _, err := idle.svc.Book(); !errors.Is(err, ErrUnknown) {
		t.Errorf("没有 Start: %v", err)
	}
	early := started(t, bj(8, 0, 0), symA)
	if _, err := early.svc.Book(); !errors.Is(err, ErrNoSession) {
		t.Errorf("还没到 09:00: %v", err)
	}
	unknown := newHarness(t, bj(10, 0, 0), nil, symA)
	unknown.cal.setUnknown(errors.New("测试：日历未知"))
	unknown.start()
	if _, err := unknown.svc.Book(); !errors.Is(err, ErrUnknown) {
		t.Errorf("日历未知: %v", err)
	}

	h := started(t, bj(10, 0, 0), symB, symA)
	view := func() BookView {
		t.Helper()
		v, err := h.svc.Book()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	want := func(step string, final bool, symbols ...SymbolState) {
		t.Helper()
		v := view()
		if v.Date != monday || v.Final != final || !slices.Equal(v.Symbols, symbols) {
			t.Errorf("%s: %+v，期望 定稿=%v %+v", step, v, final, symbols)
		}
	}
	want("还没有生效", false, SymbolState{Symbol: symB}, SymbolState{Symbol: symA})

	s, _ := h.stream()
	h.live(s, symB)
	since := h.clock.Now()
	want("symB 生效", false, SymbolState{Symbol: symB, Active: true, ActiveSince: since}, SymbolState{Symbol: symA})

	v := view()
	v.Symbols[0] = SymbolState{Symbol: symC}
	want("改返回值不影响账本", false, SymbolState{Symbol: symB, Active: true, ActiveSince: since}, SymbolState{Symbol: symA})

	h.breaks(s, errors.New("测试：断开"))
	want("失效后生效时刻为零值", false, SymbolState{Symbol: symB}, SymbolState{Symbol: symA})

	h.wake(bj(15, 6, 0), 2*time.Second)
	h.until("账本定稿", func() bool { return view().Final })
	want("定稿", true, SymbolState{Symbol: symB}, SymbolState{Symbol: symA})
}
