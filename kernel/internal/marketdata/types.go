package marketdata

import (
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// Price 是价格，单位 0.0001 元。
type Price int64

// Interval 是 K 线周期。零值无效。
type Interval uint8

// 支持的周期。
const (
	Interval1Min Interval = iota + 1
	Interval5Min
	Interval15Min
	Interval30Min
	Interval60Min
	IntervalDay
)

// IsValid 报告 i 是否是支持的周期。
func (i Interval) IsValid() bool { return i >= Interval1Min && i <= IntervalDay }

// maxDepth 是买卖盘每边的最大档数。
const maxDepth = 5

// shanghaiOffset 是 Asia/Shanghai 相对 UTC 的偏移（秒）。这里只检查偏移，不引用调度器的 Location，
// 以免带入它的存储与审计依赖。
const shanghaiOffset = 8 * 60 * 60

// Level 是买卖盘的一档。
type Level struct {
	Price  Price
	Volume int64
}

// Snapshot 是某只证券在某一时刻的行情，字段含义同 realtime.proto 的 Snapshot。
type Snapshot struct {
	Symbol Symbol
	// ReceivedAt 是插件收到的时刻，必填。
	ReceivedAt time.Time
	// SourceTime 是来源自带的行情时刻，零值表示没有。
	SourceTime time.Time
	// LastPrice、OpenPrice、PrevClose 为 0 表示没有（当天还没有成交时没有最新价和开盘价）。
	LastPrice Price
	OpenPrice Price
	PrevClose Price
	// Volume 是当天累计成交量。
	Volume int64
	// Bids、Asks 从最优价开始排，各最多 5 档。
	Bids []Level
	Asks []Level
}

// Time 返回快照所属的时刻：有来源时刻就用它，否则用收到时刻。
// 这是判断快照属于哪一分钟的唯一依据。
func (s Snapshot) Time() time.Time {
	if !s.SourceTime.IsZero() {
		return s.SourceTime
	}
	return s.ReceivedAt
}

// Validate 检查单条快照。它不判断快照是否仍算实时价。
func (s Snapshot) Validate() error {
	if !s.Symbol.IsValid() {
		return errors.New("marketdata: 快照缺证券代码")
	}
	if s.ReceivedAt.IsZero() {
		return fmt.Errorf("marketdata: %s 快照缺收到时刻", s.Symbol)
	}
	if s.LastPrice < 0 || s.OpenPrice < 0 || s.PrevClose < 0 || s.Volume < 0 {
		return fmt.Errorf("marketdata: %s 快照的价格与成交量不能为负", s.Symbol)
	}
	if (s.LastPrice == 0) != (s.OpenPrice == 0) {
		return fmt.Errorf("marketdata: %s 快照的最新价与开盘价必须同时有或同时没有", s.Symbol)
	}
	if s.Volume > 0 && s.LastPrice == 0 {
		return fmt.Errorf("marketdata: %s 快照有成交量但没有最新价", s.Symbol)
	}
	// 只要求各边内部单调，不要求买一低于卖一：集合竞价时两者可以相等。
	if err := validateSide(s.Bids, func(prev, cur Price) bool { return cur < prev }); err != nil {
		return fmt.Errorf("marketdata: %s 快照的买档%w", s.Symbol, err)
	}
	if err := validateSide(s.Asks, func(prev, cur Price) bool { return cur > prev }); err != nil {
		return fmt.Errorf("marketdata: %s 快照的卖档%w", s.Symbol, err)
	}
	return nil
}

// validateSide 检查一边的档位；ordered 报告相邻两档的价格顺序是否正确。
func validateSide(levels []Level, ordered func(prev, cur Price) bool) error {
	if len(levels) > maxDepth {
		return fmt.Errorf("超过 %d 档", maxDepth)
	}
	for i, l := range levels {
		if l.Price <= 0 || l.Volume < 0 {
			return fmt.Errorf("第 %d 档的价格必须大于 0、挂单量不能为负", i+1)
		}
		if i > 0 && !ordered(levels[i-1].Price, l.Price) {
			return fmt.Errorf("第 %d 档没有按从最优价开始严格排列", i+1)
		}
	}
	return nil
}

// Bar 是一根 K 线。
type Bar struct {
	Symbol    Symbol
	Interval  Interval
	TradeDate civil.Date
	// Start 是分钟线的开始时刻；日线必须是零值。
	Start  time.Time
	Open   Price
	High   Price
	Low    Price
	Close  Price
	Volume int64
}

// Validate 检查单根 K 线。它不检查开始时刻是否落在交易时段内。
func (b Bar) Validate() error {
	if !b.Symbol.IsValid() {
		return errors.New("marketdata: K 线缺证券代码")
	}
	if !b.Interval.IsValid() {
		return fmt.Errorf("marketdata: %s K 线的周期 %d 不合法", b.Symbol, b.Interval)
	}
	if !b.TradeDate.IsValid() {
		return fmt.Errorf("marketdata: %s K 线的交易日 %s 不合法", b.Symbol, b.TradeDate)
	}
	if b.Low <= 0 || b.Open < b.Low || b.Open > b.High || b.Close < b.Low || b.Close > b.High {
		return fmt.Errorf("marketdata: %s K 线的价格不合法：最低价须大于 0，开、收须在最低价与最高价之间（开 %d 高 %d 低 %d 收 %d）",
			b.Symbol, b.Open, b.High, b.Low, b.Close)
	}
	if b.Volume < 0 {
		return fmt.Errorf("marketdata: %s K 线的成交量不能为负", b.Symbol)
	}
	if b.Interval == IntervalDay {
		if !b.Start.IsZero() {
			return fmt.Errorf("marketdata: %s 日线不设开始时刻", b.Symbol)
		}
		return nil
	}
	if b.Start.IsZero() || b.Start.Second() != 0 || b.Start.Nanosecond() != 0 {
		return fmt.Errorf("marketdata: %s 分钟线的开始时刻必须是整分钟", b.Symbol)
	}
	// 传入 UTC 时刻说明漏了时区换算，拒绝而不是代为换算。
	if _, offset := b.Start.Zone(); offset != shanghaiOffset {
		return fmt.Errorf("marketdata: %s 分钟线的开始时刻必须是 +08:00 时区", b.Symbol)
	}
	if civil.DateOf(b.Start) != b.TradeDate {
		return fmt.Errorf("marketdata: %s 分钟线的开始日期与交易日 %s 不一致", b.Symbol, b.TradeDate)
	}
	return nil
}

// AdjustFactor 是一次除权除息事件后的累计后复权因子。
type AdjustFactor struct {
	Symbol Symbol
	// ExDate 是除权除息日，因子从这一天起生效。
	ExDate civil.Date
	// BackFactorE8 是后复权因子，单位 1e-8。
	BackFactorE8 int64
}

// Validate 检查单条复权因子。
func (f AdjustFactor) Validate() error {
	if !f.Symbol.IsValid() {
		return errors.New("marketdata: 复权因子缺证券代码")
	}
	if !f.ExDate.IsValid() {
		return fmt.Errorf("marketdata: %s 复权因子的除权除息日 %s 不合法", f.Symbol, f.ExDate)
	}
	if f.BackFactorE8 <= 0 {
		return fmt.Errorf("marketdata: %s 复权因子必须大于 0", f.Symbol)
	}
	return nil
}
