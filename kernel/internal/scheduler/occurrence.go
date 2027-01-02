package scheduler

import (
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// MaxScanDays 是 Next / Prev 为 TradingDayAt 最多检查的自然日个数（只数会向日历提问的日子）。
// 连续这么多天都不是交易日（日历返回 false, nil）就返回 ErrScanLimit，防止稀疏日历让扫描无限循环。
const MaxScanDays = 400

var (
	// ErrNoOccurrence 表示没有符合条件的触发时刻（只会由 Once 返回）。
	ErrNoOccurrence = errors.New("scheduler: 没有符合条件的触发时刻")
	// ErrScanLimit 表示连续 MaxScanDays 个自然日都不是交易日，放弃扫描。
	ErrScanLimit = errors.New("scheduler: 触发时刻扫描超过上限")
)

// Occurrence 是一次计划触发。
//
// CalendarErr 非 nil 表示日历在该自然日返回了错误（含 ErrOutOfRange）：At 仍是该自然日的触发时刻，
// 调用方必须按 fail-closed 处理：带着错误时绝不直接执行，也不能当作非交易日跳过这一天。[Engine] 到点时
// 会再查一次日历，仍然出错才记 skipped / calendar_unavailable。
type Occurrence struct {
	At          time.Time // 恒为 Asia/Shanghai 时区
	CalendarErr error
}

// Next 返回严格晚于 after 的下一次触发。纯函数，不读系统时间。
//
// TradingDayAt 按 Asia/Shanghai 的自然日逐日检查：日历判定为交易日则返回该日的触发时刻；非交易日跳过；
// 日历返回错误则返回该日的触发时刻并把错误放进 CalendarErr（不跳过、不报错），让调用方在该时刻留下记录。
// 连续 MaxScanDays 个自然日都不是交易日返回 ErrScanLimit。Once 不查询日历（cal 可为 nil），
// 其时刻不晚于 after 时返回 ErrNoOccurrence。
// 触发器非法、需要日历却传入 nil、或时区加载失败时返回错误。
func Next(cal Calendar, task Task, after time.Time) (Occurrence, error) {
	return find(cal, task.Trigger, after, +1)
}

// Prev 返回不晚于 notAfter 的最近一次触发（与 Next 对称，向过去逐日扫描；供重启恢复使用）。纯函数。
func Prev(cal Calendar, task Task, notAfter time.Time) (Occurrence, error) {
	return find(cal, task.Trigger, notAfter, -1)
}

// find 的 dir 为 +1 时找严格晚于 ref 的最早触发，为 -1 时找不晚于 ref 的最晚触发。
func find(cal Calendar, tr Trigger, ref time.Time, dir int) (Occurrence, error) {
	if err := validateTrigger(tr); err != nil {
		return Occurrence{}, fmt.Errorf("scheduler: 触发器非法: %w", err)
	}
	l, err := Location()
	if err != nil {
		return Occurrence{}, err
	}
	switch v := tr.(type) {
	case Once:
		if qualifies(v.At, ref, dir) {
			return Occurrence{At: v.At.In(l)}, nil
		}
		return Occurrence{}, ErrNoOccurrence
	case TradingDayAt:
		if cal == nil {
			return Occurrence{}, errors.New("scheduler: TradingDayAt 需要日历，收到 nil")
		}
		return scan(cal, v, l, ref, dir)
	}
	return Occurrence{}, fmt.Errorf("scheduler: 不支持的触发器类型 %T", tr)
}

func qualifies(at, ref time.Time, dir int) bool {
	if dir > 0 {
		return at.After(ref)
	}
	return !at.After(ref)
}

func scan(cal Calendar, tr TradingDayAt, l *time.Location, ref time.Time, dir int) (Occurrence, error) {
	d := civil.DateOf(ref.In(l))
	examined := 0
	// 只有 ref 所在的那一天可能整天都不合格（触发时刻已过 / 尚未到），所以多走两步就足以防止循环失控。
	for step := 0; examined < MaxScanDays && step < MaxScanDays+2; step++ {
		at := time.Date(d.Year, d.Month, d.Day, tr.At.Hour, tr.At.Minute, tr.At.Second, 0, l)
		if qualifies(at, ref, dir) {
			examined++
			ok, err := cal.IsTradingDay(tr.Exchange, d)
			if err != nil {
				return Occurrence{At: at, CalendarErr: err}, nil
			}
			if ok {
				return Occurrence{At: at}, nil
			}
		}
		d = d.AddDays(dir)
	}
	return Occurrence{}, fmt.Errorf("%w（%s，%s %s，连续 %d 个自然日均不是交易日）", ErrScanLimit, tr.Exchange, ExchangeTimeZone, tr.At, MaxScanDays)
}
