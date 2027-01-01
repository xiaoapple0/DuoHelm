package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// DailyLimit 是每个北京自然日最多记账的请求次数：来源上限 5 万次，留 5,000 次余量。刻意不做成配置。
	DailyLimit = 45_000
	// MaxRequestsPerCall 是单次调用 max_upstream_requests 的最大值。
	MaxRequestsPerCall = 100
)

// beijing 是记账日期使用的固定时区。
var beijing = time.FixedZone("+08:00", 8*60*60)

// DailyLimitError 说明当天剩余次数放不下本次调用；errors.Is(err, [ErrDailyLimit]) 成立。
type DailyLimitError struct {
	Day   string    // 北京日期 YYYY-MM-DD
	Used  int64     // 当天已用次数，含尚未结算的预留
	Limit int64     // 每日上限
	Reset time.Time // 恢复时间：次日北京时间 0 点
}

func (e *DailyLimitError) Error() string {
	return fmt.Sprintf("%v（%s 已用 %d，上限 %d，%s 起恢复）", ErrDailyLimit, e.Day, e.Used, e.Limit, e.Reset.Format(time.RFC3339))
}

// Unwrap 让 errors.Is(err, ErrDailyLimit) 成立。
func (e *DailyLimitError) Unwrap() error { return ErrDailyLimit }

const addUsage = `INSERT INTO history_request_usage (day, used) VALUES (?, ?)
ON CONFLICT (day) DO UPDATE SET used = used + excluded.used`

// reserve 在一个行情库写事务里把 budget 次记到当天，返回记账的日期。返回错误时什么都没有记下，调用方不得发送。
// 日期在事务内读取：等待写锁跨过午夜时记在取得写锁的那一天。
func (c *Client) reserve(ctx context.Context, budget int64) (day string, err error) {
	err = c.market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		now := c.clock.Now().In(beijing)
		day = now.Format(time.DateOnly)
		var used int64
		err := tx.QueryRowContext(ctx, `SELECT used FROM history_request_usage WHERE day = ?`, day).Scan(&used)
		switch {
		case errors.Is(err, sql.ErrNoRows): // 当天还没有记录
		case err != nil:
			return fmt.Errorf("读取 %s 的请求次数: %w", day, err)
		case used < 0:
			return fmt.Errorf("%s 的请求次数 %d 不合法", day, used)
		}
		// 写成减法：used 异常大时相加会溢出成负数而放行。
		if used > DailyLimit-budget {
			y, m, d := now.Date()
			return &DailyLimitError{Day: day, Used: used, Limit: DailyLimit, Reset: time.Date(y, m, d+1, 0, 0, 0, 0, beijing)}
		}
		if _, err := tx.ExecContext(ctx, addUsage, day, budget); err != nil {
			return fmt.Errorf("预留 %s 的请求次数: %w", day, err)
		}
		return nil
	})
	return day, err
}

// settle 按来源报告的实际次数 used 修正 day（预留时的那一天）的计数：少用的退回，超出的补记（最多补 DailyLimit），
// 负数不退回。它不受调用方取消影响，单独限时；写库失败只记警告日志，预留保持原样（只会多算）。
func (c *Client) settle(ctx context.Context, day string, budget, used int64) {
	var query string
	var args []any
	switch {
	case used < 0 || used == budget:
		return
	case used < budget:
		// used >= ? 保证不会减成负数；没有匹配到行说明记录被改过，按失败记日志。
		query = `UPDATE history_request_usage SET used = used - ? WHERE day = ? AND used >= ?`
		args = []any{budget - used, day, budget - used}
	default:
		query = addUsage
		args = []any{day, min(used-budget, DailyLimit)}
	}
	ctx, stop := c.withLimit(context.WithoutCancel(ctx), settleTimeout, errSettleTimeout)
	defer stop()
	err := c.market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n != 1 {
			err = fmt.Errorf("修改了 %d 行，期望 1 行", n)
		}
		return err
	})
	if err != nil {
		c.logger.Warn("历史行情请求次数结算失败，计数保持预留值", "day", day, "reserved", budget, "reported", used, "error", err)
	}
}
