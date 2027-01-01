package kline

import (
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// Add 返回的错误，用 errors.Is 区分。
var (
	ErrWrongSymbol     = errors.New("kline: 证券不符")
	ErrInvalidSnapshot = errors.New("kline: 快照校验不过")
	ErrWrongDate       = errors.New("kline: 快照日期不是本交易日")
	ErrDisconnected    = errors.New("kline: 当前收不到行情")
	ErrSourceAhead     = errors.New("kline: 来源时刻比收到时刻晚超过 1 分钟")
	// ErrUnlocated 与上面的错误一起返回：来源时刻与收到时刻都不在当天，没有可标记缺失的分钟。
	ErrUnlocated = errors.New("kline: 无法定位到当天的分钟")
)

// maxSourceAhead 是来源时刻允许比收到时刻晚的最大量。
const maxSourceAhead = time.Minute

// Bar 在基础 K 线上加两个标记，1 分钟和更大周期共用。
type Bar struct {
	marketdata.Bar
	Closed     bool // 已走完
	Incomplete bool // 可能缺快照或成交量不可信，不能当成完整 K 线
}

// tick 是快照里参与计算的部分。
type tick struct {
	at          time.Time
	price, open marketdata.Price
	volume      int64
}

// before 按来源时刻比较，时刻相同时累计量大的算较晚。
func (t tick) before(o tick) bool {
	if !t.at.Equal(o.at) {
		return t.at.Before(o.at)
	}
	return t.volume < o.volume
}

// minute 是一个分钟的快照摘要，与加入顺序无关。
type minute struct {
	first, last    tick
	high, low      marketdata.Price
	minVol, maxVol int64
}

// Builder 只负责一只证券的一个交易日，不支持并发调用。
type Builder struct {
	symbol marketdata.Symbol
	date   civil.Date
	day    time.Time // 当天零点（+08:00）

	connected bool
	outages   []outage
	offsets   offsets
	// sourceless 表示接受过没有来源时刻的快照。
	sourceless bool
	rejects    map[rejectKey]timeRange
	minutes    [slots]*minute
	// 已接受的有成交快照里最早的来源时刻与最早的收到时刻。
	firstSource, firstReceived time.Time
	delivered                  [slots]*Bar
}

// NewBuilder 返回处于“收不到行情”状态的 Builder，必须先 Resume。
func NewBuilder(symbol marketdata.Symbol, day civil.Date) (*Builder, error) {
	if !symbol.IsValid() {
		return nil, errors.New("kline: 缺证券代码")
	}
	if !day.IsValid() {
		return nil, fmt.Errorf("kline: 交易日 %s 不合法", day)
	}
	start := time.Date(day.Year, day.Month, day.Day, 0, 0, 0, 0, zone)
	return &Builder{
		symbol: symbol, date: day, day: start,
		outages: []outage{{start: start}},
		rejects: map[rejectKey]timeRange{},
	}, nil
}

// Resume 表示从 at 起能收到行情。at 是本机时刻，必须与快照的收到时刻、各方法的 now 取自同一个时钟。
// 已经能收到时是空操作；at 早于中断时刻时按中断时刻算。
func (b *Builder) Resume(at time.Time) error {
	if at.IsZero() {
		return errors.New("kline: Resume 缺时刻")
	}
	if b.connected {
		return nil
	}
	last := &b.outages[len(b.outages)-1]
	last.end = at
	if at.Before(last.start) {
		last.end = last.start
	}
	b.connected = true
	return nil
}

// Interrupt 表示从 at 起收不到行情。at 是最后确知连接正常的本机时刻（不是发现断线的时刻），可以早于
// 已处理的快照；时钟要求同 Resume。已经收不到时是空操作。
func (b *Builder) Interrupt(at time.Time) error {
	if at.IsZero() {
		return errors.New("kline: Interrupt 缺时刻")
	}
	if b.connected {
		b.outages = append(b.outages, outage{start: at})
		b.connected = false
	}
	return nil
}

// Add 处理一份快照。被拒收的快照返回错误，它的价格与累计量绝不参与计算，但相关分钟可能被标为有缺失。
// 没有最新价的快照和交易时段外的快照不参与 K 线计算，不算错误。
//
// 检查顺序固定：证券、校验、连接状态、来源时刻过晚、日期、有无最新价。
func (b *Builder) Add(s marketdata.Snapshot) error {
	if s.Symbol != b.symbol {
		return fmt.Errorf("%w：需要 %s，收到 %s", ErrWrongSymbol, b.symbol, s.Symbol)
	}
	if err := s.Validate(); err != nil {
		return b.reject(s, false, fmt.Errorf("%w: %w", ErrInvalidSnapshot, err))
	}
	if !b.connected {
		return b.reject(s, false, ErrDisconnected)
	}
	at := s.Time()
	if at.Sub(s.ReceivedAt) > maxSourceAhead {
		return b.reject(s, false, ErrSourceAhead)
	}
	if c := civil.DateOf(at.In(zone)).Compare(b.date); c != 0 {
		// 停牌证券一直报前一天的数据，首笔成交之前不算异常。
		return b.reject(s, c < 0, ErrWrongDate)
	}
	if s.LastPrice == 0 {
		b.record(rejectKey{minute: unixMinute(at), conditional: true}, at)
		return nil
	}
	if s.SourceTime.IsZero() {
		b.sourceless = true
	} else if s.ReceivedAt.Before(b.day.Add(offsetHorizon)) {
		b.offsets.add(s.ReceivedAt, s.ReceivedAt.Sub(s.SourceTime))
	}
	slot, ok := slotOf(at.Sub(b.day))
	if !ok {
		return nil
	}
	if b.firstSource.IsZero() || at.Before(b.firstSource) {
		b.firstSource = at
	}
	if b.firstReceived.IsZero() || s.ReceivedAt.Before(b.firstReceived) {
		b.firstReceived = s.ReceivedAt
	}
	t := tick{at: at, price: s.LastPrice, open: s.OpenPrice, volume: s.Volume}
	m := b.minutes[slot]
	if m == nil {
		b.minutes[slot] = &minute{first: t, last: t, high: t.price, low: t.price, minVol: t.volume, maxVol: t.volume}
		return nil
	}
	if t.before(m.first) {
		m.first = t
	}
	if !t.before(m.last) {
		m.last = t
	}
	m.high, m.low = max(m.high, t.price), min(m.low, t.price)
	m.minVol, m.maxVol = min(m.minVol, t.volume), max(m.maxVol, t.volume)
	return nil
}

func (b *Builder) onDay(t time.Time) bool {
	return !t.Before(b.day) && t.Before(b.day.Add(24*time.Hour))
}

func (b *Builder) record(k rejectKey, at time.Time) { b.rejects[k] = b.rejects[k].extend(at) }

// reject 为拒收的快照留下记录并返回 err。来源时刻可能不可信、数据可能属于上一分钟，所以来源时刻与收到
// 时刻都记。conditional 的记录只在当天已有成交之后才算。
func (b *Builder) reject(s marketdata.Snapshot, conditional bool, err error) error {
	source, local := b.onDay(s.Time()), b.onDay(s.ReceivedAt)
	if source {
		b.record(rejectKey{minute: unixMinute(s.Time()), conditional: conditional}, s.Time())
	}
	if local {
		b.record(rejectKey{minute: unixMinute(s.ReceivedAt), local: true, conditional: conditional}, s.ReceivedAt)
	}
	if !source && !local {
		return fmt.Errorf("%w（%w）", err, ErrUnlocated)
	}
	return err
}

// toSource 把一段本机时间换算成来源时钟上的缺口；end 为零值表示尚未恢复。延迟不会是负数，所以时差不小于
// 本机比行情源快的量：起点只前移，终点只后移。
func (b *Builder) toSource(start, end time.Time) span {
	var startShift, endShift time.Duration
	switch {
	case len(b.offsets) > 0:
		startShift = max(0, b.offsets.near(start, true))
		if !end.IsZero() {
			endShift = max(0, -b.offsets.near(end, false)) + latencyMargin
		}
	case b.sourceless: // 全部快照用的都是本机时钟
		endShift = latencyMargin
	default:
		startShift, endShift = noOffsetMargin, noOffsetMargin
	}
	if end.IsZero() {
		return span{start.Add(-startShift), openEnd}
	}
	return span{start.Add(-startShift), end.Add(endShift)}
}

// gaps 返回来源时钟上的全部有效缺口。换算在查询时进行，后来的快照能让位置更准。
func (b *Builder) gaps() []span {
	var out []span
	add := func(s span) {
		if s.effective(b.day) {
			out = append(out, s)
		}
	}
	for _, o := range b.outages {
		add(b.toSource(o.start, o.end))
	}
	for k, r := range b.rejects {
		if k.conditional {
			traded := b.firstSource
			if k.local {
				traded = b.firstReceived
			}
			if traded.IsZero() || !r.last.After(traded) {
				continue
			}
			if r.first.Before(traded) {
				r.first = traded
			}
		}
		if k.local {
			add(b.toSource(r.first.Add(-rejectLead), r.last))
		} else {
			add(span{r.first, r.last})
		}
	}
	return out
}

// view 是某一时刻各分钟位置的计算结果。
type view struct {
	bars    [slots]*Bar
	closed  [slots]bool
	missing [slots]bool // 走完了但没有可用的 K 线
}

func (b *Builder) compute(now time.Time) (v view) {
	gaps := b.gaps()
	latest := -1 // 有快照的最后一个分钟
	for i, m := range b.minutes {
		if m != nil {
			latest = i
		}
	}
	var prev *minute
	var prevBar *Bar
	for i, m := range b.minutes {
		v.closed[i] = i < latest || !now.Before(closeAt(b.day, i))
		from, to := window(b.day, i)
		bar := &Bar{
			Bar:    marketdata.Bar{Symbol: b.symbol, Interval: marketdata.Interval1Min, TradeDate: b.date, Start: slotStart(b.day, i)},
			Closed: v.closed[i],
		}
		if m == nil {
			if !v.closed[i] {
				continue
			}
			if prev == nil {
				v.missing[i] = anyTouches(gaps, b.day.Add(auctionStart), to)
				continue
			}
			if anyTouches(gaps, prev.last.at, to) {
				v.missing[i] = true
				continue
			}
			c := prev.last.price
			bar.Open, bar.High, bar.Low, bar.Close = c, c, c, c
			v.bars[i] = bar
			continue
		}
		bar.Open, bar.High, bar.Low, bar.Close = m.first.price, m.high, m.low, m.last.price
		bar.Incomplete = anyTouches(gaps, from, to) || m.first.volume > m.minVol || m.last.volume < m.maxVol
		switch {
		case prev == nil && (i == 0 || !anySeparates(gaps, b.day.Add(auctionStart), m.first.at)):
			// 当天第一根：开盘价用快照自带的当天开盘价，成交量从 0 减起。
			bar.Open, bar.High, bar.Low = m.first.open, max(m.high, m.first.open), min(m.low, m.first.open)
			bar.Volume = m.last.volume
		case prev == nil || anySeparates(gaps, prev.last.at, m.first.at):
			// 差值跨越缺口，不知道属于哪几分钟，只算本分钟内部的。
			bar.Volume, bar.Incomplete = m.last.volume-m.first.volume, true
		default:
			bar.Volume = m.last.volume - prev.last.volume
		}
		if prev != nil && m.minVol < prev.last.volume {
			// 累计量回退，无法判断是哪一边错。
			bar.Incomplete, prevBar.Incomplete = true, true
		}
		bar.Volume = max(bar.Volume, 0)
		v.bars[i], prev, prevBar = bar, m, bar
	}
	return v
}

// Bars 返回当天到 now 为止的全部 1 分钟 K 线，含正在走的。有已接受快照的分钟一律返回，即使本机偏慢使它
// 晚于 now；还没有快照的分钟走完后才可能补平线。
func (b *Builder) Bars(now time.Time) []Bar {
	var out []Bar
	for _, bar := range b.compute(now).bars {
		if bar != nil {
			out = append(out, *bar)
		}
	}
	return out
}

// TakeClosed 返回上次取走后新走完或有改动的 K 线。取走即视为已交付，调用方落库失败时要自己保留重试。
// 被撤销的平线不会在这里返回，从 Gaps 里查。
func (b *Builder) TakeClosed(now time.Time) []Bar {
	var out []Bar
	v := b.compute(now)
	for i, bar := range v.bars {
		switch {
		case v.missing[i]:
			b.delivered[i] = nil // 撤销后如果再出现，要重新交付
		// now 回退时末尾平线只是暂时算作没走完，bar 为 nil，但保留交付记录。
		case bar != nil && bar.Closed && (b.delivered[i] == nil || *b.delivered[i] != *bar):
			b.delivered[i] = bar
			out = append(out, *bar)
		}
	}
	return out
}

// Gaps 返回已走完但缺少或不完整的分钟的开始时刻。
func (b *Builder) Gaps(now time.Time) []time.Time {
	v := b.compute(now)
	var out []time.Time
	for i, bar := range v.bars {
		if v.closed[i] && (v.missing[i] || bar != nil && bar.Incomplete) {
			out = append(out, slotStart(b.day, i))
		}
	}
	return out
}
