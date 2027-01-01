package kline

import (
	"fmt"
	"math"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
)

// periodMinutes 是可合成周期的分钟数，都能整除半天的 120 分钟，所以对齐各自开盘时刻且不跨午休。
func periodMinutes(i marketdata.Interval) (int, bool) {
	switch i {
	case marketdata.Interval5Min:
		return 5, true
	case marketdata.Interval15Min:
		return 15, true
	case marketdata.Interval30Min:
		return 30, true
	case marketdata.Interval60Min:
		return 60, true
	}
	return 0, false
}

// position 是一根 1 分钟线在交易时间里的位置。
type position struct {
	day  time.Time // 当天零点（+08:00）
	slot int
}

func (p position) after(o position) bool {
	return p.day.After(o.day) || p.day.Equal(o.day) && p.slot > o.slot
}

// locate 检查一根输入并返回它的位置。
func locate(b Bar) (position, error) {
	if err := b.Validate(); err != nil {
		return position{}, err
	}
	if b.Interval != marketdata.Interval1Min {
		return position{}, fmt.Errorf("kline: %s 输入必须是 1 分钟线", b.Symbol)
	}
	d := b.TradeDate
	p := position{day: time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, zone)}
	t := b.Start.Sub(p.day)
	slot, ok := slotOf(t)
	// slotOf 会把集合竞价与午休并入相邻分钟，这里要求开始时刻正好是该分钟的起点。
	if !ok || !slotStart(p.day, slot).Equal(b.Start) {
		return position{}, fmt.Errorf("kline: %s 开始时刻 %s 不在交易时段", b.Symbol, b.Start.Format(time.DateTime))
	}
	p.slot = slot
	return p, nil
}

// Aggregate 把 1 分钟线合成 5、15、30 或 60 分钟线。输入必须是同一证券、按时间严格升序，可以跨多天；
// 任何一根不合要求都返回错误，不自动修正，也不返回部分结果。
//
// 查询最近几根时要从完整周期的起点开始取 1 分钟线，否则开头那根会被标为不完整。
func Aggregate(minutes []Bar, to marketdata.Interval, now time.Time) ([]Bar, error) {
	n, ok := periodMinutes(to)
	if !ok {
		return nil, fmt.Errorf("kline: 不能合成周期 %d", to)
	}
	at := make([]position, len(minutes))
	for i, m := range minutes {
		p, err := locate(m)
		if err != nil {
			return nil, err
		}
		if i > 0 && m.Symbol != minutes[0].Symbol {
			return nil, fmt.Errorf("kline: 输入混有 %s 与 %s", minutes[0].Symbol, m.Symbol)
		}
		if i > 0 && !p.after(at[i-1]) {
			return nil, fmt.Errorf("kline: %s 输入没有按时间严格升序", m.Symbol)
		}
		at[i] = p
	}
	var out []Bar
	for i := 0; i < len(minutes); {
		day, first := at[i].day, at[i].slot/n*n
		last := position{day, first + n - 1}
		bar := minutes[i]
		bar.Interval, bar.Start, bar.Volume = to, slotStart(day, first), 0
		bar.Closed, bar.Incomplete = false, false
		var present [60]bool
		for ; i < len(minutes) && !at[i].after(last); i++ {
			m := minutes[i]
			if m.Volume > math.MaxInt64-bar.Volume {
				return nil, fmt.Errorf("kline: %s 成交量之和溢出", m.Symbol)
			}
			bar.Volume += m.Volume
			bar.High, bar.Low, bar.Close = max(bar.High, m.High), min(bar.Low, m.Low), m.Close
			bar.Incomplete = bar.Incomplete || m.Incomplete
			present[at[i].slot-first] = true
			bar.Closed = bar.Closed || at[i].slot == last.slot && m.Closed
		}
		latest := at[len(at)-1]
		bar.Closed = bar.Closed || latest.after(last) || !now.Before(closeAt(day, last.slot))
		for k := range n {
			p := position{day, first + k}
			// 尚未到来的分钟不算缺少。
			if !present[k] && (latest.after(p) || !now.Before(closeAt(day, p.slot))) {
				bar.Incomplete = true
			}
		}
		out = append(out, bar)
	}
	return out, nil
}
