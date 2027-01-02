package intraday

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

var ctx = context.Background()

// 测试用的交易日：2027-03-01 是周一。
var (
	monday  = civil.Date{Year: 2027, Month: time.March, Day: 1}
	tuesday = monday.AddDays(1)

	symA = mustSymbol("600000.SH")
	symB = mustSymbol("600004.SH")
	symC = mustSymbol("000001.SZ")
)

func mustSymbol(s string) marketdata.Symbol {
	sym, err := marketdata.ParseSymbol(s)
	if err != nil {
		panic(err)
	}
	return sym
}

// manySymbols 返回 n 只编造的沪市股票。
func manySymbols(n int) []marketdata.Symbol {
	var out []marketdata.Symbol
	for i := range n {
		code := []byte("601000")
		code[3], code[4], code[5] = byte('0'+i/100), byte('0'+i/10%10), byte('0'+i%10)
		out = append(out, mustSymbol(string(code)+".SH"))
	}
	return out
}

// clockAt 返回 d 当天的某个北京时间。
func clockAt(d civil.Date, h, m, s int) time.Time {
	return timeOn(d, time.Duration(h)*time.Hour+time.Duration(m)*time.Minute+time.Duration(s)*time.Second)
}

// bj 是周一的某个时刻。
func bj(h, m, s int) time.Time { return clockAt(monday, h, m, s) }

// newBars 在沙箱里打开一个真实的行情库。
func newBars(t *testing.T) *barstore.Store {
	t.Helper()
	sb := testsandbox.New(t)
	st, err := store.Open(ctx, filepath.Join(sb.DataHome, "duohelm"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	m, err := st.OpenMarket(ctx)
	if err != nil {
		t.Fatalf("OpenMarket: %v", err)
	}
	return barstore.New(m)
}

// snapshot 编造一份契约快照：来源时刻与收到时刻都是 at，价格单位 0.0001 元，volume 是当天累计量。
func snapshot(sym marketdata.Symbol, at time.Time, price, volume int64) *realtimev1.Snapshot {
	ns, open := at.UnixNano(), int64(100_000)
	return &realtimev1.Snapshot{
		Symbol: sym.String(), ReceivedAtNs: ns, SourceTimeNs: &ns, LastPriceE4: &price, OpenPriceE4: &open, Volume: volume,
	}
}

// converted 是转换成内核类型的 [snapshot]。
func converted(t *testing.T, sym marketdata.Symbol, at time.Time, price, volume int64) marketdata.Snapshot {
	t.Helper()
	s, err := toSnapshot(sym, snapshot(sym, at, price, volume))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stored 返回库里一只证券某天的 1 分钟线，键是 "15:04"。
func stored(t *testing.T, bars Bars, sym marketdata.Symbol, d civil.Date) map[string]barstore.MinuteBar {
	t.Helper()
	rows, err := bars.MinuteBars(ctx, barstore.Range{Symbol: sym, From: d, To: d})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]barstore.MinuteBar{}
	for _, r := range rows {
		out[r.Start.In(beijing).Format("15:04")] = r
	}
	return out
}

func minutes(list []time.Time) []string {
	var out []string
	for _, at := range list {
		out = append(out, at.In(beijing).Format("15:04"))
	}
	return out
}
