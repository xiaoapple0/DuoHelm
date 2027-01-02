package calendar

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// errDamaged 表示本地日历的内容自相矛盾。它与读取出错不同：只有它允许整体替换。
var errDamaged = errors.New("calendar: 本地交易日历损坏")

// day 是一个自然日的结论。
type day struct {
	date    civil.Date
	trading bool
}

// snapshot 是一份完整的日历，构造之后不再修改。days 恰好覆盖 [first, last]。
type snapshot struct {
	first, last civil.Date
	days        map[civil.Date]bool
	updatedAt   time.Time
}

func (s *snapshot) covers(d civil.Date) bool {
	return d.Compare(s.first) >= 0 && d.Compare(s.last) <= 0
}

// sameContent 只比较覆盖范围与每天的结论，不比较更新时间。
func (s *snapshot) sameContent(o *snapshot) bool {
	return s.first == o.first && s.last == o.last && maps.Equal(s.days, o.days)
}

// parseDate 只接受恰好 YYYY-MM-DD 的合法日期。
func parseDate(text string) (civil.Date, error) {
	t, err := time.Parse(time.DateOnly, text)
	if err != nil || t.Format(time.DateOnly) != text || !civil.DateOf(t).IsValid() {
		return civil.Date{}, fmt.Errorf("非法日期 %q", text)
	}
	return civil.DateOf(t), nil
}

// querier 是 *sql.DB 与 *store.WriteTx 共有的读取方法。
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// load 读出并校验本地日历。两张表都空返回 (nil, nil)；内容自相矛盾返回包装了 errDamaged 的错误；
// 其他错误是读取出错，内容未知。
func load(ctx context.Context, q querier) (*snapshot, error) {
	var first, last string
	var updatedNs int64
	stateErr := q.QueryRowContext(ctx, `SELECT first_day, last_day, updated_at_ns FROM trading_calendar_state WHERE id = 1`).
		Scan(&first, &last, &updatedNs)
	if stateErr != nil && !errors.Is(stateErr, sql.ErrNoRows) {
		return nil, fmt.Errorf("calendar: 读取日历状态: %w", stateErr)
	}
	rows, err := q.QueryContext(ctx, `SELECT day, is_trading FROM trading_calendar_day ORDER BY day`)
	if err != nil {
		return nil, fmt.Errorf("calendar: 读取日历: %w", err)
	}
	defer func() { _ = rows.Close() }()

	if errors.Is(stateErr, sql.ErrNoRows) {
		if rows.Next() {
			return nil, fmt.Errorf("%w: 缺少状态行", errDamaged)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("calendar: 读取日历: %w", err)
		}
		return nil, nil
	}
	snap := &snapshot{days: map[civil.Date]bool{}, updatedAt: time.Unix(0, updatedNs)}
	if snap.first, err = parseDate(first); err != nil {
		return nil, fmt.Errorf("%w: first_day: %v", errDamaged, err)
	}
	if snap.last, err = parseDate(last); err != nil {
		return nil, fmt.Errorf("%w: last_day: %v", errDamaged, err)
	}
	if snap.last.Compare(snap.first) < 0 {
		return nil, fmt.Errorf("%w: last_day %s 早于 first_day %s", errDamaged, last, first)
	}
	next := snap.first
	for rows.Next() {
		var text string
		var trading int64
		if err := rows.Scan(&text, &trading); err != nil {
			return nil, fmt.Errorf("calendar: 读取日历: %w", err)
		}
		d, err := parseDate(text)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errDamaged, err)
		}
		if d != next || (trading != 0 && trading != 1) {
			return nil, fmt.Errorf("%w: 应是 %s，读到 %s（is_trading = %d）", errDamaged, next, d, trading)
		}
		snap.days[d] = trading == 1
		next = d.AddDays(1)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("calendar: 读取日历: %w", err)
	}
	if next != snap.last.AddDays(1) {
		return nil, fmt.Errorf("%w: 日期只到 %s，状态行写的是 %s", errDamaged, next.AddDays(-1), snap.last)
	}
	return snap, nil
}

// merge 用 fresh 覆盖 old 的同一天，保留 old 其余的日期。old 可以为 nil；结果必须一天不缺。
// fresh 非空且按日期连续（由 validate 保证）。
func merge(old *snapshot, fresh []day, now time.Time) (*snapshot, error) {
	out := &snapshot{first: fresh[0].date, last: fresh[len(fresh)-1].date, days: map[civil.Date]bool{}, updatedAt: now}
	if old != nil {
		maps.Copy(out.days, old.days)
		if old.first.Compare(out.first) < 0 {
			out.first = old.first
		}
		if old.last.Compare(out.last) > 0 {
			out.last = old.last
		}
	}
	for _, d := range fresh {
		out.days[d.date] = d.trading
	}
	for d := out.first; d.Compare(out.last) <= 0; d = d.AddDays(1) {
		if _, ok := out.days[d]; !ok {
			return nil, fmt.Errorf("calendar: 新旧日历之间有断档（缺 %s）", d)
		}
	}
	return out, nil
}

// save 在一个行情库事务里重新读出现有内容、合并 fresh 并写回。现有内容损坏时整体替换，读取出错时放弃写入。
// 返回写入后的完整日历；damaged 非 nil 表示原内容损坏、已被替换。
func save(ctx context.Context, market *store.Market, fresh []day, now time.Time) (merged *snapshot, damaged, err error) {
	err = market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		old, err := load(ctx, tx)
		switch {
		case errors.Is(err, errDamaged):
			old, damaged = nil, err
		case err != nil:
			return err
		}
		if merged, err = merge(old, fresh, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM trading_calendar_day`); err != nil {
			return fmt.Errorf("calendar: 清除旧日历: %w", err)
		}
		for d := merged.first; d.Compare(merged.last) <= 0; d = d.AddDays(1) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO trading_calendar_day (day, is_trading) VALUES (?, ?)`,
				d.String(), merged.days[d]); err != nil {
				return fmt.Errorf("calendar: 写入 %s: %w", d, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO trading_calendar_state (id, first_day, last_day, updated_at_ns) VALUES (1, ?, ?, ?)`,
			merged.first.String(), merged.last.String(), now.UnixNano()); err != nil {
			return fmt.Errorf("calendar: 写入日历状态: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("calendar: 保存交易日历: %w", err)
	}
	return merged, damaged, nil
}
