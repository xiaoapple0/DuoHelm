package intraday

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
)

func bar(sym marketdata.Symbol, start time.Time, price marketdata.Price) marketdata.Bar {
	return marketdata.Bar{
		Symbol: sym, Interval: marketdata.Interval1Min, TradeDate: monday, Start: start,
		Open: price, High: price, Low: price, Close: price, Volume: 1,
	}
}

// drain 像主循环那样一批一批写完。
func drain(t *testing.T, w *writer, bars Bars) (dropped []marketdata.Symbol, failed bool) {
	t.Helper()
	for range 100 {
		batch := w.batch()
		if len(batch) == 0 {
			return dropped, false
		}
		sym, fail := w.done(batch, bars.PutMinuteBars(ctx, barstore.StatusComputed, batch))
		if sym.IsValid() {
			dropped = append(dropped, sym)
		}
		if fail {
			return dropped, true
		}
	}
	t.Fatal("写入没有收敛")
	return nil, false
}

func TestWriterIsolatesInvalidSymbol(t *testing.T) {
	bars := newBars(t)
	var w writer
	w.put(bar(symA, bj(10, 30, 0), 100_000))
	w.put(bar(symB, bj(10, 30, 0), -1)) // 不合规
	w.put(bar(symC, bj(10, 30, 0), 100_000))
	dropped, failed := drain(t, &w, bars)
	if failed || !slices.Equal(dropped, []marketdata.Symbol{symB}) || len(w.pending) != 0 {
		t.Fatalf("dropped=%v failed=%v 剩余=%d", dropped, failed, len(w.pending))
	}
	for sym, want := range map[marketdata.Symbol]int{symA: 1, symB: 0, symC: 1} {
		if got := stored(t, bars, sym, monday); len(got) != want {
			t.Errorf("%s 写入 %d 根，期望 %d", sym, len(got), want)
		}
	}
}

func TestWriterKeepsDataOnFailureAndNeverOverwritesCorrected(t *testing.T) {
	bars := newBars(t)
	if err := bars.PutMinuteBars(ctx, barstore.StatusCorrected, []marketdata.Bar{bar(symA, bj(10, 30, 0), 120_000)}); err != nil {
		t.Fatal(err)
	}
	var w writer
	w.put(bar(symA, bj(10, 30, 0), 100_000))
	w.put(bar(symA, bj(10, 31, 0), 100_000))
	w.put(bar(symA, bj(10, 31, 0), 110_000)) // 后来的覆盖先来的
	batch := w.batch()
	if _, failed := w.done(batch, errors.New("库忙")); !failed || len(w.pending) != 2 {
		t.Fatalf("写入失败时应保留待写数据: failed=%v 剩余=%d", failed, len(w.pending))
	}
	drain(t, &w, bars)
	got := stored(t, bars, symA, monday)
	if got["10:30"].Close != 120_000 || got["10:30"].Status != barstore.StatusCorrected {
		t.Errorf("已校正的数据被覆盖: %+v", got["10:30"])
	}
	if got["10:31"].Close != 110_000 || got["10:31"].Status != barstore.StatusComputed || len(got) != 2 {
		t.Errorf("10:31 = %+v，共 %d 根", got["10:31"], len(got))
	}
}

func TestWriterBatchSize(t *testing.T) {
	testsandbox.New(t)
	var w writer
	syms := manySymbols(30)
	for _, sym := range syms {
		for i := range 200 {
			w.put(bar(sym, bj(9, 30, 0).Add(time.Duration(i)*time.Minute), 100_000))
		}
	}
	if n := len(w.batch()); n != maxWriteBatch {
		t.Errorf("一批 %d 条，期望 %d", n, maxWriteBatch)
	}
}

// 一分钟走完（结束后满 3 秒）才进入待写列表；后来被撤销的平线与不完整的分钟从待写列表删掉。
func TestCollectTakesOnlyClosedCompleteBars(t *testing.T) {
	testsandbox.New(t)
	b := newBook(monday, bj(10, 29, 50))
	b.setList(universe.Snapshot{IndexReady: true, Watchlist: []marketdata.Symbol{symA}}, bj(10, 29, 50))
	sec := b.securities[symA]
	b.activate(sec, 1, bj(10, 29, 50))
	for _, s := range []marketdata.Snapshot{
		converted(t, symA, bj(10, 29, 56), 100_000, 100),
		converted(t, symA, bj(10, 30, 10), 101_000, 300),
	} {
		if err := b.accept(sec, s); err != nil {
			t.Fatal(err)
		}
	}
	has := func(at time.Time) bool { _, ok := b.w.pending[barKey{symA, at.Unix()}]; return ok }
	b.collect(bj(10, 31, 2))
	if has(bj(10, 30, 0)) {
		t.Error("10:31:02 时 10:30 还没走完")
	}
	b.collect(bj(10, 31, 3))
	if !has(bj(10, 30, 0)) {
		t.Fatal("10:31:03 时 10:30 应已走完")
	}
	if got := b.w.pending[barKey{symA, bj(10, 30, 0).Unix()}]; got.Volume != 200 || got.Open != 101_000 {
		t.Errorf("10:30 = %+v", got)
	}
	// 10:29 是生效时正在走的那一分钟，不完整。
	if has(bj(10, 29, 0)) {
		t.Error("不完整的分钟不应写入")
	}
	b.collect(bj(10, 33, 3)) // 10:31、10:32 补平线
	if !has(bj(10, 31, 0)) || !has(bj(10, 32, 0)) {
		t.Fatal("没有成交的分钟应补平线")
	}
	b.deactivate(sec, bj(10, 31, 30)) // 事后得知 10:31:30 起收不到
	b.collect(bj(10, 33, 4))
	if has(bj(10, 31, 0)) || has(bj(10, 32, 0)) || !has(bj(10, 30, 0)) {
		t.Errorf("撤销的平线应从待写列表删掉、更早的保留: 10:30=%v 10:31=%v 10:32=%v",
			has(bj(10, 30, 0)), has(bj(10, 31, 0)), has(bj(10, 32, 0)))
	}
}
