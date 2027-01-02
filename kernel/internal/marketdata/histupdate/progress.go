package histupdate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

func (p Progress) valid() bool {
	return p.From.IsValid() && p.Through.IsValid() && p.From.Compare(p.Through) <= 0
}

// Progress 返回 sym 的 kind 类数据的进度；ok 为 false 表示从没确认过。进度行不合法返回 [ErrCorrupt]。
func (u *Updater) Progress(ctx context.Context, sym marketdata.Symbol, kind Kind) (p Progress, ok bool, err error) {
	if err := checkItem(sym, kind); err != nil {
		return Progress{}, false, err
	}
	return u.readProgress(ctx, sym, kind)
}

// readProgress 读出并校验一条进度。读不出或内容不合法都返回错误，不能当作没有进度。
func (u *Updater) readProgress(ctx context.Context, sym marketdata.Symbol, kind Kind) (Progress, bool, error) {
	var from, through string
	err := u.market.DB().QueryRowContext(ctx,
		`SELECT from_day, through_day FROM history_update_progress WHERE symbol = ? AND kind = ?`, sym.String(), int(kind)).
		Scan(&from, &through)
	if errors.Is(err, sql.ErrNoRows) {
		return Progress{}, false, nil
	}
	if err != nil {
		return Progress{}, false, fmt.Errorf("histupdate: 读取 %s %s的进度: %w", sym, kind, err)
	}
	var p Progress
	var okFrom, okThrough bool
	p.From, okFrom = parseDate(from)
	p.Through, okThrough = parseDate(through)
	if !okFrom || !okThrough || !p.valid() {
		return Progress{}, false, fmt.Errorf("%w: %s %s的进度是 %q 至 %q", ErrCorrupt, sym, kind, from, through)
	}
	return p, true, nil
}

// saveProgress 写入一条进度。已有行时只改 through_day，from_day 保持首次写入的值。
func (u *Updater) saveProgress(ctx context.Context, sym marketdata.Symbol, kind Kind, p Progress) error {
	if !p.valid() {
		return fmt.Errorf("%w: 不能写入 %s %s的进度 %s 至 %s", ErrCorrupt, sym, kind, p.From, p.Through)
	}
	err := u.market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO history_update_progress (symbol, kind, from_day, through_day) VALUES (?, ?, ?, ?)
			 ON CONFLICT (symbol, kind) DO UPDATE SET through_day = excluded.through_day`,
			sym.String(), int(kind), p.From.String(), p.Through.String())
		return err
	})
	if err != nil {
		return fmt.Errorf("histupdate: 写入 %s %s的进度: %w", sym, kind, err)
	}
	return nil
}
