package barstore

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// MinuteBars 按时间升序返回 r 选中的 1 分钟线。没有数据时返回空切片；有一行损坏时返回 [ErrCorrupt]，不返回部分结果。
func (s *Store) MinuteBars(ctx context.Context, r Range) ([]MinuteBar, error) {
	f, err := timeFilter(r)
	if err != nil {
		return nil, err
	}
	const columns = "start_ns, open_e4, high_e4, low_e4, close_e4, volume, status"
	return query(ctx, s, "bar_1m", columns, "start_ns", f, func(rows *sql.Rows) (MinuteBar, error) {
		var out MinuteBar
		bar, err := scanTimedBar(rows, r.Symbol, marketdata.Interval1Min, &out.Status)
		if err != nil {
			return MinuteBar{}, err
		}
		out.Bar = bar
		if !out.Status.valid() {
			return MinuteBar{}, fmt.Errorf("%w: %s %s 的标记 %d 无效", ErrCorrupt, r.Symbol, bar.Start.Format(time.RFC3339), out.Status)
		}
		return out, nil
	})
}

// HistoryBars 按时间升序返回 r 选中的 5 分钟历史线或日线。其他周期返回 [ErrInvalid] 而不是空结果，避免被当成
// “没有数据”。其余约定同 [Store.MinuteBars]。
func (s *Store) HistoryBars(ctx context.Context, iv marketdata.Interval, r Range) ([]marketdata.Bar, error) {
	switch iv {
	case marketdata.Interval5Min:
		f, err := timeFilter(r)
		if err != nil {
			return nil, err
		}
		const columns = "start_ns, open_e4, high_e4, low_e4, close_e4, volume"
		return query(ctx, s, "bar_5m_history", columns, "start_ns", f, func(rows *sql.Rows) (marketdata.Bar, error) {
			return scanTimedBar(rows, r.Symbol, iv)
		})
	case marketdata.IntervalDay:
		f, err := dateFilter(r, "trade_date")
		if err != nil {
			return nil, err
		}
		const columns = "trade_date, open_e4, high_e4, low_e4, close_e4, volume"
		return query(ctx, s, "bar_1d", columns, "trade_date", f, func(rows *sql.Rows) (marketdata.Bar, error) {
			return scanDayBar(rows, r.Symbol)
		})
	}
	return nil, fmt.Errorf("%w: 只保存 5 分钟历史线和日线，不能查周期 %d", ErrInvalid, iv)
}

// AdjustFactors 按除权除息日升序返回 r 选中的复权因子。其余约定同 [Store.MinuteBars]。
func (s *Store) AdjustFactors(ctx context.Context, r Range) ([]marketdata.AdjustFactor, error) {
	f, err := dateFilter(r, "ex_date")
	if err != nil {
		return nil, err
	}
	return query(ctx, s, "adjust_factor", "ex_date, back_factor_e8", "ex_date", f, func(rows *sql.Rows) (marketdata.AdjustFactor, error) {
		out := marketdata.AdjustFactor{Symbol: r.Symbol}
		var text string
		if err := rows.Scan(&text, &out.BackFactorE8); err != nil {
			return marketdata.AdjustFactor{}, fmt.Errorf("barstore: 读取复权因子: %w", err)
		}
		date, ok := parseDate(text)
		if !ok {
			return marketdata.AdjustFactor{}, fmt.Errorf("%w: %s 复权因子的除权除息日 %q 不合法", ErrCorrupt, r.Symbol, text)
		}
		out.ExDate = date
		if err := out.Validate(); err != nil {
			return marketdata.AdjustFactor{}, fmt.Errorf("%w: %s %s 的复权因子: %w", ErrCorrupt, r.Symbol, text, err)
		}
		return out, nil
	})
}

// filter 是一次查询的 WHERE 条件与最近条数。
type filter struct {
	conds []string
	args  []any
	last  int
}

func (f *filter) add(cond string, arg any) {
	f.conds = append(f.conds, cond)
	f.args = append(f.args, arg)
}

// check 在读库前校验查询参数。
func (r Range) check() error {
	if !r.Symbol.IsValid() {
		return fmt.Errorf("%w: 缺证券代码", ErrInvalid)
	}
	if r.Last < 0 {
		return fmt.Errorf("%w: Last 不能为负", ErrInvalid)
	}
	for _, d := range []civil.Date{r.From, r.To} {
		if d != (civil.Date{}) && !d.IsValid() {
			return fmt.Errorf("%w: 日期 %s 不合法", ErrInvalid, d)
		}
	}
	hasFrom, hasTo := r.From != (civil.Date{}), r.To != (civil.Date{})
	if hasFrom && hasTo && r.From.Compare(r.To) > 0 {
		return fmt.Errorf("%w: 起始日期 %s 晚于结束日期 %s", ErrInvalid, r.From, r.To)
	}
	if r.Last == 0 && (!hasFrom || !hasTo) {
		return fmt.Errorf("%w: 不限条数时起止日期都必须给出", ErrInvalid)
	}
	return nil
}

// timeFilter 把日期范围换算成开始时刻的范围：From 当天 00:00 起，到 To 次日 00:00 前。
func timeFilter(r Range) (filter, error) {
	if err := r.check(); err != nil {
		return filter{}, err
	}
	f := filter{last: r.Last}
	f.add("symbol = ?", r.Symbol.String())
	if r.From != (civil.Date{}) {
		ns, ok := dayStartNs(r.From)
		if !ok {
			return filter{}, fmt.Errorf("%w: 日期 %s 超出可表示的时间范围", ErrInvalid, r.From)
		}
		f.add("start_ns >= ?", ns)
	}
	if r.To != (civil.Date{}) {
		ns, ok := dayStartNs(r.To.AddDays(1))
		if !ok {
			return filter{}, fmt.Errorf("%w: 日期 %s 超出可表示的时间范围", ErrInvalid, r.To)
		}
		f.add("start_ns < ?", ns)
	}
	return f, nil
}

// dateFilter 直接按日期文本比较：YYYY-MM-DD 的字节顺序就是日期顺序。
func dateFilter(r Range, column string) (filter, error) {
	if err := r.check(); err != nil {
		return filter{}, err
	}
	f := filter{last: r.Last}
	f.add("symbol = ?", r.Symbol.String())
	if r.From != (civil.Date{}) {
		f.add(column+" >= ?", r.From.String())
	}
	if r.To != (civil.Date{}) {
		f.add(column+" <= ?", r.To.String())
	}
	return f, nil
}

// query 用一条 SELECT 读出结果（所以看到的是同一时刻的数据）：按 key 倒序取最近的若干条，逐行经 scan 还原校验，
// 再翻转成升序。任何一行出错都使整次查询失败。table、columns、key 只取本包内的常量。
func query[T any](ctx context.Context, s *Store, table, columns, key string, f filter, scan func(*sql.Rows) (T, error)) ([]T, error) {
	limit := -1 // SQLite 的 LIMIT -1 表示不限
	if f.last > 0 {
		limit = f.last
	}
	stmt := "SELECT " + columns + " FROM " + table + " WHERE " + strings.Join(f.conds, " AND ") +
		" ORDER BY " + key + " DESC LIMIT ?"
	rows, err := s.m.DB().QueryContext(ctx, stmt, append(f.args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("barstore: 查询 %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("barstore: 查询 %s: %w", table, err)
	}
	slices.Reverse(out)
	return out, nil
}

// scanTimedBar 还原一根分钟级 K 线；列顺序是 start_ns、开、高、低、收、量，再接 extra。
func scanTimedBar(rows *sql.Rows, sym marketdata.Symbol, iv marketdata.Interval, extra ...any) (marketdata.Bar, error) {
	b := marketdata.Bar{Symbol: sym, Interval: iv}
	var startNs int64
	dest := append([]any{&startNs, &b.Open, &b.High, &b.Low, &b.Close, &b.Volume}, extra...)
	if err := rows.Scan(dest...); err != nil {
		return marketdata.Bar{}, fmt.Errorf("barstore: 读取 %s 的分钟线: %w", sym, err)
	}
	b.Start = time.Unix(0, startNs).In(shanghai)
	b.TradeDate = civil.DateOf(b.Start)
	if err := b.Validate(); err != nil {
		return marketdata.Bar{}, fmt.Errorf("%w: %s %s 的分钟线: %w", ErrCorrupt, sym, b.Start.Format(time.RFC3339Nano), err)
	}
	return b, nil
}

func scanDayBar(rows *sql.Rows, sym marketdata.Symbol) (marketdata.Bar, error) {
	b := marketdata.Bar{Symbol: sym, Interval: marketdata.IntervalDay}
	var text string
	if err := rows.Scan(&text, &b.Open, &b.High, &b.Low, &b.Close, &b.Volume); err != nil {
		return marketdata.Bar{}, fmt.Errorf("barstore: 读取 %s 的日线: %w", sym, err)
	}
	date, ok := parseDate(text)
	if !ok {
		return marketdata.Bar{}, fmt.Errorf("%w: %s 日线的交易日 %q 不合法", ErrCorrupt, sym, text)
	}
	b.TradeDate = date
	if err := b.Validate(); err != nil {
		return marketdata.Bar{}, fmt.Errorf("%w: %s %s 的日线: %w", ErrCorrupt, sym, text, err)
	}
	return b, nil
}
