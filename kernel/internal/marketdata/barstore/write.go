package barstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// maxBatch 是单次写入的条数上限：装得下一次最大的 5 分钟线查询结果（366 天 × 48 根），又不让一次写入长时间占住
// 写锁。超过时由调用方分批，这里不拆成多个事务。
const maxBatch = 20000

const insertMinute = `INSERT INTO bar_1m (symbol, start_ns, status, open_e4, high_e4, low_e4, close_e4, volume)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

// “已校正不被自算覆盖”必须是写入语句自身的冲突条件：先查再写中间会有竞争。
const upsertMinute = insertMinute + `
ON CONFLICT (symbol, start_ns) DO UPDATE SET status = excluded.status, open_e4 = excluded.open_e4,
  high_e4 = excluded.high_e4, low_e4 = excluded.low_e4, close_e4 = excluded.close_e4, volume = excluded.volume
WHERE bar_1m.status <> 2 OR excluded.status = 2`

const upsert5Min = `INSERT INTO bar_5m_history (symbol, start_ns, open_e4, high_e4, low_e4, close_e4, volume)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (symbol, start_ns) DO UPDATE SET open_e4 = excluded.open_e4, high_e4 = excluded.high_e4,
  low_e4 = excluded.low_e4, close_e4 = excluded.close_e4, volume = excluded.volume`

const upsertDay = `INSERT INTO bar_1d (symbol, trade_date, open_e4, high_e4, low_e4, close_e4, volume)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (symbol, trade_date) DO UPDATE SET open_e4 = excluded.open_e4, high_e4 = excluded.high_e4,
  low_e4 = excluded.low_e4, close_e4 = excluded.close_e4, volume = excluded.volume`

const upsertFactor = `INSERT INTO adjust_factor (symbol, ex_date, back_factor_e8) VALUES (?, ?, ?)
ON CONFLICT (symbol, ex_date) DO UPDATE SET back_factor_e8 = excluded.back_factor_e8`

// PutMinuteBars 在一个事务里写入 1 分钟线，可以混合多只证券。目标分钟已有数据时以新值覆盖，唯一的例外是
// 已校正的数据不会被 [StatusComputed] 覆盖（保留原数据，不报错）。
//
// 整批先校验，任何一条不合规、主键重复或超过 20,000 条都返回 [ErrInvalid]，一条都不写入。空批次直接返回成功。
func (s *Store) PutMinuteBars(ctx context.Context, status Status, bars []marketdata.Bar) error {
	if !status.valid() {
		return fmt.Errorf("%w: 标记 %d 无效", ErrInvalid, status)
	}
	if err := checkBars(bars, isMinute); err != nil {
		return err
	}
	if len(bars) == 0 {
		return nil
	}
	return s.write(ctx, "写入 1 分钟线", func(tx *store.WriteTx) error {
		return execMinuteBars(ctx, tx, upsertMinute, status, bars)
	})
}

// ReplaceMinuteDay 在一个事务里删除 sym 在 day 的全部 1 分钟线，再写入 bars，全部标为已校正。bars 里没有的分钟
// 会被删除，数据是否完整由调用方在调用前检查。
//
// 每根都必须是 sym 在 day 的 1 分钟线。空批次返回 [ErrInvalid]：一次错误的空结果否则会清空一天的数据，而 1 分钟
// 历史补不回来。
func (s *Store) ReplaceMinuteDay(ctx context.Context, sym marketdata.Symbol, day civil.Date, bars []marketdata.Bar) error {
	if !sym.IsValid() {
		return fmt.Errorf("%w: 缺证券代码", ErrInvalid)
	}
	if !day.IsValid() {
		return fmt.Errorf("%w: 日期 %s 不合法", ErrInvalid, day)
	}
	start, ok1 := dayStartNs(day)
	end, ok2 := dayStartNs(day.AddDays(1))
	if !ok1 || !ok2 {
		return fmt.Errorf("%w: 日期 %s 超出可表示的时间范围", ErrInvalid, day)
	}
	if len(bars) == 0 {
		return fmt.Errorf("%w: 整天替换的数据不能为空", ErrInvalid)
	}
	if err := checkBars(bars, func(b marketdata.Bar) error {
		if b.Symbol != sym || b.TradeDate != day {
			return fmt.Errorf("%s %s 的 K 线不属于 %s %s", b.Symbol, b.TradeDate, sym, day)
		}
		return isMinute(b)
	}); err != nil {
		return err
	}
	return s.write(ctx, fmt.Sprintf("整天替换 %s %s 的 1 分钟线", sym, day), func(tx *store.WriteTx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM bar_1m WHERE symbol = ? AND start_ns >= ? AND start_ns < ?`,
			sym.String(), start, end); err != nil {
			return err
		}
		return execMinuteBars(ctx, tx, insertMinute, StatusCorrected, bars)
	})
}

// PutHistoryBars 在一个事务里写入 5 分钟历史线和日线（可以混合），主键相同时以新值覆盖。其他周期返回
// [ErrInvalid]。整批校验与数量上限同 [Store.PutMinuteBars]。
func (s *Store) PutHistoryBars(ctx context.Context, bars []marketdata.Bar) error {
	if err := checkBars(bars, isHistory); err != nil {
		return err
	}
	if len(bars) == 0 {
		return nil
	}
	return s.write(ctx, "写入历史 K 线", func(tx *store.WriteTx) error {
		for _, b := range bars {
			var err error
			if b.Interval == marketdata.IntervalDay {
				_, err = tx.ExecContext(ctx, upsertDay,
					b.Symbol.String(), b.TradeDate.String(), b.Open, b.High, b.Low, b.Close, b.Volume)
			} else {
				_, err = tx.ExecContext(ctx, upsert5Min,
					b.Symbol.String(), b.Start.UnixNano(), b.Open, b.High, b.Low, b.Close, b.Volume)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// PutAdjustFactors 在一个事务里写入复权因子，主键相同时以新值覆盖。整批校验与数量上限同 [Store.PutMinuteBars]。
func (s *Store) PutAdjustFactors(ctx context.Context, factors []marketdata.AdjustFactor) error {
	if err := checkBatchSize(len(factors)); err != nil {
		return err
	}
	type key struct {
		symbol marketdata.Symbol
		exDate civil.Date
	}
	seen := make(map[key]bool, len(factors))
	for i, f := range factors {
		if err := f.Validate(); err != nil {
			return fmt.Errorf("%w: 第 %d 条: %w", ErrInvalid, i+1, err)
		}
		k := key{f.Symbol, f.ExDate}
		if seen[k] {
			return fmt.Errorf("%w: 第 %d 条与前面的主键重复（%s %s）", ErrInvalid, i+1, f.Symbol, f.ExDate)
		}
		seen[k] = true
	}
	if len(factors) == 0 {
		return nil
	}
	return s.write(ctx, "写入复权因子", func(tx *store.WriteTx) error {
		for _, f := range factors {
			if _, err := tx.ExecContext(ctx, upsertFactor, f.Symbol.String(), f.ExDate.String(), f.BackFactorE8); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) write(ctx context.Context, what string, fn func(*store.WriteTx) error) error {
	if err := s.m.WithWriteTx(ctx, fn); err != nil {
		return fmt.Errorf("barstore: %s: %w", what, err)
	}
	return nil
}

func execMinuteBars(ctx context.Context, tx *store.WriteTx, query string, status Status, bars []marketdata.Bar) error {
	for _, b := range bars {
		if _, err := tx.ExecContext(ctx, query,
			b.Symbol.String(), b.Start.UnixNano(), status, b.Open, b.High, b.Low, b.Close, b.Volume); err != nil {
			return err
		}
	}
	return nil
}

func checkBatchSize(n int) error {
	if n > maxBatch {
		return fmt.Errorf("%w: 单次最多写入 %d 条，实际 %d 条", ErrInvalid, maxBatch, n)
	}
	return nil
}

// checkBars 整批校验 K 线：数量上限、逐条 Validate 与 accept（各方法自己的条件）、分钟线的日期可换算、主键不重复。
func checkBars(bars []marketdata.Bar, accept func(marketdata.Bar) error) error {
	if err := checkBatchSize(len(bars)); err != nil {
		return err
	}
	type key struct {
		symbol   marketdata.Symbol
		interval marketdata.Interval
		day      civil.Date
		startNs  int64 // 日线为 0
	}
	seen := make(map[key]bool, len(bars))
	for i, b := range bars {
		if err := b.Validate(); err != nil {
			return fmt.Errorf("%w: 第 %d 条: %w", ErrInvalid, i+1, err)
		}
		if err := accept(b); err != nil {
			return fmt.Errorf("%w: 第 %d 条: %w", ErrInvalid, i+1, err)
		}
		k := key{symbol: b.Symbol, interval: b.Interval, day: b.TradeDate}
		if b.Interval != marketdata.IntervalDay {
			// 与按日期查询同一口径：当天首尾都能换算成纳秒，UnixNano 才不会溢出，写进去的数据也才查得到。
			_, ok1 := dayStartNs(b.TradeDate)
			_, ok2 := dayStartNs(b.TradeDate.AddDays(1))
			if !ok1 || !ok2 {
				return fmt.Errorf("%w: 第 %d 条: 日期 %s 超出可表示的时间范围", ErrInvalid, i+1, b.TradeDate)
			}
			k.startNs = b.Start.UnixNano()
		}
		if seen[k] {
			return fmt.Errorf("%w: 第 %d 条与前面的主键重复（%s %s）", ErrInvalid, i+1, b.Symbol, b.TradeDate)
		}
		seen[k] = true
	}
	return nil
}

func isMinute(b marketdata.Bar) error {
	if b.Interval != marketdata.Interval1Min {
		return errors.New("这里只收 1 分钟线")
	}
	return nil
}

func isHistory(b marketdata.Bar) error {
	switch b.Interval {
	case marketdata.Interval5Min, marketdata.IntervalDay:
		return nil
	case marketdata.Interval1Min:
		return errors.New("1 分钟线请用 PutMinuteBars 或 ReplaceMinuteDay")
	}
	return errors.New("15、30、60 分钟线由 1 分钟线合成，不保存")
}
