package histupdate

import (
	"errors"
	"fmt"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// shanghai 是分钟线开始时刻换算用的固定 +08:00 时区，口径与 marketdata.Bar.Validate 一致。
var shanghai = time.FixedZone("+08:00", 8*60*60)

// parseDate 解析严格的 YYYY-MM-DD，日期必须真实存在。口径与 barstore 的同名函数相同。
func parseDate(s string) (civil.Date, bool) {
	t, err := time.Parse(time.DateOnly, s)
	d := civil.DateOf(t)
	if err != nil || !d.IsValid() || d.String() != s {
		return civil.Date{}, false
	}
	return d, true
}

// convertBars 把一份 K 线响应转换为内核类型并整份校验：任何一条不合格就整份拒绝。日期须在 [from, to] 内，
// 按日期、开始时刻严格升序。不检查每天是否满 48 根：契约允许来源缺分钟。
func convertBars(sym marketdata.Symbol, kind Kind, from, to civil.Date, in []*historyv1.Bar) ([]marketdata.Bar, error) {
	out := make([]marketdata.Bar, 0, len(in))
	for i, b := range in {
		bar, err := convertBar(sym, kind, b)
		if err != nil {
			return nil, fmt.Errorf("第 %d 根: %w", i+1, err)
		}
		if bar.TradeDate.Compare(from) < 0 || bar.TradeDate.Compare(to) > 0 {
			return nil, fmt.Errorf("第 %d 根: 日期 %s 不在请求范围内", i+1, bar.TradeDate)
		}
		if i > 0 {
			prev := out[i-1]
			if c := bar.TradeDate.Compare(prev.TradeDate); c < 0 || (c == 0 && !bar.Start.After(prev.Start)) {
				return nil, fmt.Errorf("第 %d 根: 重复或没有按日期、开始时刻升序", i+1)
			}
		}
		out = append(out, bar)
	}
	return out, nil
}

func convertBar(sym marketdata.Symbol, kind Kind, b *historyv1.Bar) (marketdata.Bar, error) {
	date, ok := parseDate(b.GetTradeDate())
	if !ok {
		return marketdata.Bar{}, fmt.Errorf("日期 %q 不合法", b.GetTradeDate())
	}
	bar := marketdata.Bar{
		Symbol: sym, Interval: marketdata.IntervalDay, TradeDate: date,
		Open: marketdata.Price(b.GetOpenPriceE4()), High: marketdata.Price(b.GetHighPriceE4()),
		Low: marketdata.Price(b.GetLowPriceE4()), Close: marketdata.Price(b.GetClosePriceE4()),
		Volume: b.GetVolume(),
	}
	switch {
	case kind == KindDay && b.StartTimeNs != nil:
		return marketdata.Bar{}, errors.New("日线带了开始时刻")
	case kind == Kind5Min:
		if b.StartTimeNs == nil {
			return marketdata.Bar{}, errors.New("5 分钟线缺开始时刻")
		}
		bar.Interval = marketdata.Interval5Min
		bar.Start = time.Unix(0, b.GetStartTimeNs()).In(shanghai)
		if !isFiveMinuteSlot(bar.Start) {
			return marketdata.Bar{}, fmt.Errorf("开始时刻 %s 不在 5 分钟线的位置上", bar.Start.Format(time.RFC3339Nano))
		}
	}
	// Validate 还会检查开始时刻的日期与交易日一致、价格关系与成交量。
	if err := bar.Validate(); err != nil {
		return marketdata.Bar{}, err
	}
	return bar, nil
}

// isFiveMinuteSlot 报告 t（+08:00）是否是 48 个位置之一：09:30 至 11:25、13:00 至 14:55，间隔 5 分钟。
func isFiveMinuteSlot(t time.Time) bool {
	m := t.Hour()*60 + t.Minute()
	inSession := (m >= 9*60+30 && m <= 11*60+25) || (m >= 13*60 && m <= 14*60+55)
	return inSession && m%5 == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

// lastFullDay 返回 bars（同一周期、按时间升序）里最后一个完整日：日线是有数据的那一天；5 分钟线是含 14:55
// 这一根的那一天，防止来源只入库了半天。
func lastFullDay(bars []marketdata.Bar) (civil.Date, bool) {
	for i := len(bars) - 1; i >= 0; i-- {
		b := bars[i]
		if b.Interval == marketdata.IntervalDay || (b.Start.Hour() == 14 && b.Start.Minute() == 55) {
			return b.TradeDate, true
		}
	}
	return civil.Date{}, false
}

// convertFactors 把一份复权因子响应转换为内核类型并整份校验。不要求因子递增：份额合并会让它变小。
func convertFactors(sym marketdata.Symbol, from, to civil.Date, in []*historyv1.AdjustFactor) ([]marketdata.AdjustFactor, error) {
	out := make([]marketdata.AdjustFactor, 0, len(in))
	for i, f := range in {
		date, ok := parseDate(f.GetExDate())
		if !ok {
			return nil, fmt.Errorf("第 %d 条: 除权除息日 %q 不合法", i+1, f.GetExDate())
		}
		if date.Compare(from) < 0 || date.Compare(to) > 0 {
			return nil, fmt.Errorf("第 %d 条: 除权除息日 %s 不在请求范围内", i+1, date)
		}
		if i > 0 && date.Compare(out[i-1].ExDate) <= 0 {
			return nil, fmt.Errorf("第 %d 条: 重复或没有按除权除息日升序", i+1)
		}
		factor := marketdata.AdjustFactor{Symbol: sym, ExDate: date, BackFactorE8: f.GetBackFactorE8()}
		if err := factor.Validate(); err != nil {
			return nil, fmt.Errorf("第 %d 条: %w", i+1, err)
		}
		out = append(out, factor)
	}
	return out, nil
}

// compareFactors 要求本地已有的除权除息日在 fresh 里都有（缺了说明响应不完整），返回数值不同的条数。
func compareFactors(local, fresh []marketdata.AdjustFactor) (revised int, err error) {
	values := make(map[civil.Date]int64, len(fresh))
	for _, f := range fresh {
		values[f.ExDate] = f.BackFactorE8
	}
	for _, old := range local {
		v, ok := values[old.ExDate]
		if !ok {
			return 0, fmt.Errorf("缺少本地已有的除权除息日 %s", old.ExDate)
		}
		if v != old.BackFactorE8 {
			revised++
		}
	}
	return revised, nil
}
