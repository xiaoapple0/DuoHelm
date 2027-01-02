// Package histupdate 取一只证券的一类历史数据（日线、5 分钟线或复权因子），写入行情库，再推进进度。
// 每只证券的每类数据各有一条进度（行情迁移 0050_history_update_progress.sql 的 history_update_progress），
// 中断、重启或达到每日上限后，已完成的项不重做，没完成的那一项从它上次确认的日期重新查。
//
// 取哪一段、怎样推进：
//   - 首次取数：日线 5 年，5 分钟线 1 年，复权因子自 1990-01-01 起的全部历史。
//   - K 线从进度的 through_day 当天查到 target，按最多 366 天分段；全部分段成功后才写一次进度，推进到本轮返回的
//     最后一个完整日（日线：有数据的那一天；5 分钟线：含 14:55 这一根的那一天）。空结果不得出任何结论。
//   - 复权因子每次查全部历史。进度里的 through_day 只表示“已按这个 target 查过”，不保证来源当时已经发布当天的
//     因子；晚到的因子在下一个 target 补上。
//
// 写入顺序是先行情、后进度（两个写事务），中间退出时下次重做这一轮，行情按主键覆盖、不会重复。
//
// 调用方约定：同一只证券的同一类数据不得并发调用 [Updater.Update]；target 应是“数据应当已经发布的最近一个
// 交易日”，本包不判断交易日；[StatePending] 当晚不因为这一只证券反复重查；失败后退避再试。
//
// 已知限制：推进规则假定来源对同一只证券按日期顺序、整天发布。先发布较晚日期、再补较早日期，较早那天会被
// 当成无交易；中间某天缺失或只入库了半天、而更晚的一天完整时，进度会越过它，之后不再重取。
//
// 非测试代码只依赖标准库、历史契约的生成类型、store、marketdata、barstore 与 scheduler/civil；不读系统时间、
// 不启动协程、不重试、不写审计。
package histupdate

import (
	"context"
	"errors"
	"fmt"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// Kind 是数据类别。零值无效。取值写进进度表，不得改动。
type Kind int

// 支持的类别。
const (
	KindDay          Kind = 1
	Kind5Min         Kind = 2
	KindAdjustFactor Kind = 3
)

func (k Kind) valid() bool { return k >= KindDay && k <= KindAdjustFactor }

// String 返回类别的中文名，用于错误信息。
func (k Kind) String() string {
	switch k {
	case KindDay:
		return "日线"
	case Kind5Min:
		return "5 分钟线"
	case KindAdjustFactor:
		return "复权因子"
	}
	return fmt.Sprintf("类别 %d", int(k))
}

// Source 是历史行情的来源，由 history.Client 满足。
type Source interface {
	ListBars(ctx context.Context, req *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error)
	ListAdjustFactors(ctx context.Context, req *historyv1.ListAdjustFactorsRequest) (*historyv1.ListAdjustFactorsResponse, error)
}

// State 是一轮更新的结果。零值无效。
type State int

const (
	// StateDone 表示 K 线已确认到 target，或复权因子已按这个 target 查过。调用方结束这一项。
	StateDone State = iota + 1
	// StatePending 表示这一轮查询都成功，但来源没有 target 当天的完整 K 线（停牌，或还没发布）。
	// 不算失败；当晚不因为这一只证券反复重查，下次更新再调。
	StatePending
	// StateUnsupported 表示这类数据不请求（原因见 [Unsupported]）。不算失败。
	StateUnsupported
)

// Progress 是一条进度。
type Progress struct {
	// From 是首次取数的开始日，之后不变。
	From civil.Date
	// Through 对 K 线表示从 From 到这一天都已确认，且这一天有该证券自己的 K 线；对复权因子表示最近一次按哪个
	// target 查过全部历史。
	Through civil.Date
}

// Result 是 [Updater.Update] 成功时的结果。
type Result struct {
	State   State
	Through civil.Date // 进度里的 through_day，零值表示还没有
	Rows    int        // 本次写入的条数
	Revised int        // 数值与本地不同的旧复权因子条数
}

var (
	// ErrInvalid 表示证券、类别或 target 不合法；没有发出请求。
	ErrInvalid = errors.New("histupdate: 非法参数")
	// ErrCorrupt 表示进度行不合法；没有发出请求，也不改这一行。
	ErrCorrupt = errors.New("histupdate: 更新进度损坏")
	// ErrBadResponse 表示来源返回的内容不合格；这一份没有写入，进度不变。
	ErrBadResponse = errors.New("histupdate: 来源返回的内容不合格")
)

const (
	// dayYears 与 minuteYears 是首次取数的范围（年）。
	dayYears    = 5
	minuteYears = 1
	// maxSegmentDays 是一次 K 线查询的最大天数（含两端），与历史契约一致。
	maxSegmentDays = 366

	// 单次查询允许的来源请求次数。冷启动查一次是登录加一页；失败的调用按上限计数，所以不给过大的值。
	// 5 分钟线查满 366 天约 6 页，超过 shortSegmentDays 天时用 largeBudget。
	smallBudget      = 5
	largeBudget      = 10
	shortSegmentDays = 30
)

// factorFirstDay 是复权因子查询的开始日，也是 target 的下限。
var factorFirstDay = civil.Date{Year: 1990, Month: time.January, Day: 1}

// Updater 执行历史更新。零值不可用，用 [New] 构造。
type Updater struct {
	market *store.Market
	bars   *barstore.Store
	source Source
	// unsupported 是查不支持表的函数，只供同包测试替换。
	unsupported func(marketdata.Symbol, Kind) (string, bool)
}

// New 构造绑定到行情库 m 与来源 src 的 Updater。任一为 nil 属编程错误，panic。
func New(m *store.Market, src Source) *Updater {
	if m == nil || src == nil {
		panic("histupdate: New 的行情库与来源不能为空")
	}
	return &Updater{market: m, bars: barstore.New(m), source: src, unsupported: Unsupported}
}

// Update 对 sym 的 kind 类数据执行完整的一轮：从上次确认的日期查到 target，写入数据，全部成功后推进进度。
// 一轮里的查询依次执行。
//
// 任何错误都返回零值的 Result、不推进进度（本轮前面已写入的合格数据保留）。用 errors.Is 区分 [ErrInvalid]、
// [ErrCorrupt] 与 [ErrBadResponse]；来源与行情库的错误经 %w 包装后返回。
func (u *Updater) Update(ctx context.Context, sym marketdata.Symbol, kind Kind, target civil.Date) (Result, error) {
	if err := checkItem(sym, kind); err != nil {
		return Result{}, err
	}
	if !target.IsValid() || target.Compare(factorFirstDay) < 0 {
		return Result{}, fmt.Errorf("%w: 日期 %s 不合法或早于 %s", ErrInvalid, target, factorFirstDay)
	}
	if _, ok := u.unsupported(sym, kind); ok {
		return Result{State: StateUnsupported}, nil
	}
	p, found, err := u.readProgress(ctx, sym, kind)
	if err != nil {
		return Result{}, err
	}
	if kind == KindAdjustFactor {
		return u.updateFactors(ctx, sym, target, p, found)
	}
	return u.updateBars(ctx, sym, kind, target, p, found)
}

func checkItem(sym marketdata.Symbol, kind Kind) error {
	if !sym.IsValid() {
		return fmt.Errorf("%w: 缺证券代码", ErrInvalid)
	}
	if !kind.valid() {
		return fmt.Errorf("%w: 类别 %d 无效", ErrInvalid, int(kind))
	}
	return nil
}

// updateBars 执行一轮日线或 5 分钟线更新。found 为 false 时 p 是零值。
func (u *Updater) updateBars(ctx context.Context, sym marketdata.Symbol, kind Kind, target civil.Date, p Progress, found bool) (Result, error) {
	if found && p.Through.Compare(target) >= 0 {
		return Result{State: StateDone, Through: p.Through}, nil
	}
	// 从 through_day 当天查起：它不会晚于本地最后一根 K 线。本地可能有更晚的 K 线（上一轮中途失败或只入库了
	// 半天），所以不能用本地最后一根代替进度。
	start := p.Through
	if !found {
		start = firstDay(kind, target)
		p.From = start
	}
	var full civil.Date // 本轮返回的最后一个完整日
	rows := 0
	for from := start; from.Compare(target) <= 0; {
		to := from.AddDays(maxSegmentDays - 1)
		if to.Compare(target) > 0 {
			to = target
		}
		bars, err := u.fetchBars(ctx, sym, kind, from, to)
		if err != nil {
			return Result{}, err
		}
		if len(bars) > 0 {
			if err := u.bars.PutHistoryBars(ctx, bars); err != nil {
				return Result{}, fmt.Errorf("histupdate: 写入 %s 的%s: %w", sym, kind, err)
			}
			rows += len(bars)
			if d, ok := lastFullDay(bars); ok {
				full = d
			}
		}
		from = to.AddDays(1)
	}
	// 只在所有分段都成功之后写一次。没有可确认的日期就不写行；进度不倒退。
	if full != (civil.Date{}) && (!found || full.Compare(p.Through) > 0) {
		p.Through = full
		if err := u.saveProgress(ctx, sym, kind, p); err != nil {
			return Result{}, err
		}
	}
	res := Result{State: StatePending, Through: p.Through, Rows: rows}
	if p.Through == target {
		res.State = StateDone
	}
	return res, nil
}

// fetchBars 查一段 K 线并整份校验。
func (u *Updater) fetchBars(ctx context.Context, sym marketdata.Symbol, kind Kind, from, to civil.Date) ([]marketdata.Bar, error) {
	interval, budget := historyv1.BarInterval_BAR_INTERVAL_DAY, int32(smallBudget)
	if kind == Kind5Min {
		interval = historyv1.BarInterval_BAR_INTERVAL_FIVE_MINUTES
		if to.Compare(from.AddDays(shortSegmentDays-1)) > 0 {
			budget = largeBudget
		}
	}
	resp, err := u.source.ListBars(ctx, &historyv1.ListBarsRequest{
		Symbol: sym.String(), Interval: interval,
		StartDate: from.String(), EndDate: to.String(), MaxUpstreamRequests: budget,
	})
	if err != nil {
		return nil, fmt.Errorf("histupdate: 查询 %s 的%s（%s 至 %s）: %w", sym, kind, from, to, err)
	}
	bars, err := convertBars(sym, kind, from, to, resp.GetBars())
	if err != nil {
		return nil, fmt.Errorf("%w: %s 的%s（%s 至 %s）: %w", ErrBadResponse, sym, kind, from, to, err)
	}
	return bars, nil
}

// updateFactors 重新取全部复权因子。found 为 false 时 p 是零值。
func (u *Updater) updateFactors(ctx context.Context, sym marketdata.Symbol, target civil.Date, p Progress, found bool) (Result, error) {
	// 只有正好相等才跳过：进度晚于 target 说明以前用过偏快的系统时间，要重新取。
	if found && p.Through == target {
		return Result{State: StateDone, Through: p.Through}, nil
	}
	// 先读本地再请求：本地读不出来时不白白消耗请求次数。
	local, err := u.bars.AdjustFactors(ctx, barstore.Range{
		Symbol: sym, From: civil.Date{Year: 1, Month: time.January, Day: 1}, To: target,
	})
	if err != nil {
		return Result{}, fmt.Errorf("histupdate: 读取 %s 本地的复权因子: %w", sym, err)
	}
	resp, err := u.source.ListAdjustFactors(ctx, &historyv1.ListAdjustFactorsRequest{
		Symbol: sym.String(), StartDate: factorFirstDay.String(), EndDate: target.String(),
		MaxUpstreamRequests: smallBudget,
	})
	if err != nil {
		return Result{}, fmt.Errorf("histupdate: 查询 %s 的复权因子（%s 至 %s）: %w", sym, factorFirstDay, target, err)
	}
	factors, err := convertFactors(sym, factorFirstDay, target, resp.GetFactors())
	var revised int
	if err == nil {
		revised, err = compareFactors(local, factors)
	}
	if err != nil {
		return Result{}, fmt.Errorf("%w: %s 的复权因子（%s 至 %s）: %w", ErrBadResponse, sym, factorFirstDay, target, err)
	}
	if err := u.bars.PutAdjustFactors(ctx, factors); err != nil {
		return Result{}, fmt.Errorf("histupdate: 写入 %s 的复权因子: %w", sym, err)
	}
	if !found {
		p.From = factorFirstDay
	}
	p.Through = target
	if err := u.saveProgress(ctx, sym, KindAdjustFactor, p); err != nil {
		return Result{}, err
	}
	return Result{State: StateDone, Through: target, Rows: len(factors), Revised: revised}, nil
}

// firstDay 返回 K 线首次取数的开始日：target 减整年再加 1 天。
func firstDay(kind Kind, target civil.Date) civil.Date {
	years := dayYears
	if kind == Kind5Min {
		years = minuteYears
	}
	d := civil.Date{Year: target.Year - years, Month: target.Month, Day: target.Day}
	if !d.IsValid() { // 只有 2 月 29 日减整年后可能不存在
		d.Day = 28
	}
	return d.AddDays(1)
}
