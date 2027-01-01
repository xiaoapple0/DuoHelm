// Package barstore 在行情库 marketdata.db 里保存和查询 K 线与复权因子，表由行情迁移 0010_bars.sql 创建。
//
// 数据与来源分表保存：
//   - 1 分钟线（bar_1m）：长期保存，每根带 [Status]；
//   - 5 分钟历史线（bar_5m_history）：baostock 的历史数据，与由 1 分钟线合成的 5 分钟线来源不同，后者不保存；
//   - 日线（bar_1d）与复权因子（adjust_factor）。
//
// 15、30、60 分钟线由 1 分钟线合成，不保存。
//
// 标记的含义，调用方须遵守：
//   - [Status] 只说明这一根的值从哪里来，不说明当天是否已经做完收盘校正；盘中用接口补回的缺失分钟也标为已校正。
//   - 本包不判断一分钟是否走完、是否因断线而不完整。调用方只能写入已走完且完整的 K 线，否则缺口会被当成已有数据。
//   - 已校正的一天里原本没有的分钟，之后再写自算值会新增一行，所以收盘校正开始后不得再写当天的自算数据。
//
// 覆盖规则：已校正的 1 分钟线不会被自算值覆盖；其他情况下主键相同时以新值为准。主键是证券代码加开始时刻
// （分钟线）、交易日（日线）或除权除息日（复权因子）。
//
// 复权价要用到区间起点当天或之前最近的一个因子，用 AdjustFactors(ctx, Range{Symbol: 代码, To: 起点, Last: 1}) 取得。
//
// 号段表（kernel/internal/marketdata）只应增加号段：删除号段后无法再构造该号段的 Symbol，旧数据仍在库里但读不出来，
// 恢复号段后可以重新读出。
//
// 非测试代码只依赖标准库、store、marketdata 与 scheduler/civil（archtest 规则 R39）；不读系统时间、不联网、
// 不写审计、不发事件。
package barstore

import (
	"errors"
	"math"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// Status 说明一根 1 分钟 K 线的值从哪里来。零值无效。
type Status int

const (
	// StatusComputed 表示盘中用推送快照自算。
	StatusComputed Status = 1
	// StatusCorrected 表示取自行情源的 K 线查询接口。
	StatusCorrected Status = 2
)

func (s Status) valid() bool { return s == StatusComputed || s == StatusCorrected }

// MinuteBar 是库里的一根 1 分钟 K 线。
type MinuteBar struct {
	marketdata.Bar
	Status Status
}

// Range 选出一只证券的一段数据，From 和 To 都包含在内。
type Range struct {
	Symbol   marketdata.Symbol
	From, To civil.Date // 零值表示这一侧不限
	Last     int        // 0 表示取全部（此时 From 和 To 都必须给出）；大于 0 表示只取范围内最近的若干条
}

var (
	// ErrInvalid 表示参数或数据不合规；没有发生任何写入。
	ErrInvalid = errors.New("barstore: 非法参数")
	// ErrCorrupt 表示查询读到的行，时间、日期或数值无法还原成合法数据。
	ErrCorrupt = errors.New("barstore: 行情库里有损坏的数据")
)

// Store 是 K 线与复权因子的存取句柄。零值不可用，用 [New] 构造；可被多个 goroutine 并发使用。
type Store struct {
	m *store.Market
}

// New 构造绑定到行情库 m 的 Store。m 为 nil 属编程错误，panic。
func New(m *store.Market) *Store {
	if m == nil {
		panic("barstore: New 的行情库不能为空")
	}
	return &Store{m: m}
}

// shanghai 是分钟线日期与开始时刻之间换算用的固定 +08:00 时区，口径与 marketdata.Bar.Validate 一致。
var shanghai = time.FixedZone("+08:00", 8*60*60)

// dayStartNs 返回 d 当天 00:00（+08:00）的 Unix 纳秒；超出 UnixNano 能表示的范围时 ok 为 false。
func dayStartNs(d civil.Date) (ns int64, ok bool) {
	t := time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, shanghai)
	if t.Before(time.Unix(0, math.MinInt64)) || t.After(time.Unix(0, math.MaxInt64)) {
		return 0, false
	}
	return t.UnixNano(), true
}

// parseDate 解析严格的 YYYY-MM-DD，日期必须真实存在。
func parseDate(s string) (civil.Date, bool) {
	t, err := time.Parse(time.DateOnly, s)
	d := civil.DateOf(t)
	// 往返比对挡住 time.Parse 可能容忍的其他写法。
	if err != nil || !d.IsValid() || d.String() != s {
		return civil.Date{}, false
	}
	return d, true
}
