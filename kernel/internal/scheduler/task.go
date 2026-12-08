package scheduler

import (
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// Task 是一个调度任务的规格。
type Task struct {
	// ID 是任务标识，格式由 manifest.ValidateIdentifier 决定（不复制正则）。
	ID      string
	Trigger Trigger
	Misfire MisfirePolicy
	// Handler 是进程内注册的回调名，格式同 ID。
	Handler string
	Enabled bool
}

// Trigger 描述任务何时触发。只有两种实现：TradingDayAt 与 Once（按值使用；指针、nil 与其他实现都被拒绝）。
type Trigger interface{ isTrigger() }

// TradingDayAt 是“指定交易所的每个交易日的某个时刻（Asia/Shanghai）”。
type TradingDayAt struct {
	// Exchange 是交易所标识，必须是合法标识符（manifest.ValidateIdentifier）。
	Exchange string
	At       civil.TimeOfDay
}

// Once 是只触发一次的绝对时刻，不查询日历。
type Once struct {
	At time.Time
}

func (TradingDayAt) isTrigger() {}
func (Once) isTrigger()         {}

// MisfirePolicy 描述内核停机期间错过触发时刻后的补偿方式。只有 MisfireSkip 与 MisfireRunUntil 两种（按值使用）。
type MisfirePolicy interface{ isMisfirePolicy() }

// MisfireSkip：错过即记 missed，不补执行。
type MisfireSkip struct{}

// MisfireRunUntil：本应触发时刻所在的 Asia/Shanghai 自然日内、Deadline 之前恢复则补执行一次，
// 过了 Deadline 记 missed。Deadline 必须严格晚于同一天的触发时刻。
type MisfireRunUntil struct {
	Deadline civil.TimeOfDay
}

func (MisfireSkip) isMisfirePolicy()     {}
func (MisfireRunUntil) isMisfirePolicy() {}

// Validate 校验任务规格，返回合并后的全部问题（nil 表示合法）。任务持久化前必须先调用它：
//   - ID、Handler 是合法标识符（manifest.ValidateIdentifier，因此非空）；
//   - Trigger、Misfire 非 nil 且是受支持的值类型；
//   - TradingDayAt 的 Exchange 是合法标识符、At 在 00:00:00 至 23:59:59；Once.At 不是零值；
//   - MisfireRunUntil.Deadline 合法，且严格晚于同一天的触发时刻（Once 按 Asia/Shanghai 的日期与时刻比较，
//     相等也拒绝）。
func (t Task) Validate() error {
	var errs []error
	if err := manifest.ValidateIdentifier(t.ID); err != nil {
		errs = append(errs, fmt.Errorf("字段 ID: %w", err))
	}
	if err := manifest.ValidateIdentifier(t.Handler); err != nil {
		errs = append(errs, fmt.Errorf("字段 Handler: %w", err))
	}
	trigErr := validateTrigger(t.Trigger)
	if trigErr != nil {
		errs = append(errs, fmt.Errorf("字段 Trigger: %w", trigErr))
	}
	switch m := t.Misfire.(type) {
	case MisfireSkip:
	case MisfireRunUntil:
		switch {
		case !m.Deadline.IsValid():
			errs = append(errs, fmt.Errorf("字段 Misfire: Deadline %s 不在 00:00:00 至 23:59:59 内", m.Deadline))
		case trigErr == nil:
			if err := checkDeadlineAfterTrigger(t.Trigger, m.Deadline); err != nil {
				errs = append(errs, fmt.Errorf("字段 Misfire: %w", err))
			}
		}
	case nil:
		errs = append(errs, errors.New("字段 Misfire: 必填（MisfireSkip 或 MisfireRunUntil）"))
	default:
		errs = append(errs, fmt.Errorf("字段 Misfire: 不支持的补偿策略类型 %T（只接受 MisfireSkip、MisfireRunUntil 的值）", t.Misfire))
	}
	return errors.Join(errs...)
}

// validateTrigger 校验触发器本身（Next / Prev 也先调用它：非法触发器一律报错，不猜测）。
func validateTrigger(tr Trigger) error {
	switch v := tr.(type) {
	case TradingDayAt:
		var errs []error
		if err := manifest.ValidateIdentifier(v.Exchange); err != nil {
			errs = append(errs, fmt.Errorf("字段 Exchange: %w", err))
		}
		if !v.At.IsValid() {
			errs = append(errs, fmt.Errorf("触发时刻 At %s 不在 00:00:00 至 23:59:59 内", v.At))
		}
		return errors.Join(errs...)
	case Once:
		if v.At.IsZero() {
			return errors.New("Once.At 不得为零值")
		}
		return nil
	case nil:
		return errors.New("必填（TradingDayAt 或 Once）")
	default:
		return fmt.Errorf("不支持的触发器类型 %T（只接受 TradingDayAt、Once 的值）", tr)
	}
}

// checkDeadlineAfterTrigger 要求 deadline 严格晚于 tr 在同一个 Asia/Shanghai 自然日内的触发时刻。tr 必须已通过 validateTrigger。
func checkDeadlineAfterTrigger(tr Trigger, deadline civil.TimeOfDay) error {
	switch v := tr.(type) {
	case TradingDayAt:
		if deadline.Compare(v.At) <= 0 {
			return fmt.Errorf("截止时刻 Deadline %s 必须严格晚于触发时刻 %s", deadline, v.At)
		}
	case Once:
		l, err := Location()
		if err != nil {
			return err
		}
		at := v.At.In(l)
		dl := time.Date(at.Year(), at.Month(), at.Day(), deadline.Hour, deadline.Minute, deadline.Second, 0, l)
		if !dl.After(at) {
			return fmt.Errorf("截止时刻 Deadline %s 必须严格晚于 Once.At 在 %s 的触发时刻 %s", deadline, ExchangeTimeZone, at.Format("2006-01-02 15:04:05.999999999"))
		}
	}
	return nil
}
