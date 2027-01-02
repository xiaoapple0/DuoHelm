package intraday

import (
	"errors"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

func TestDayPlan(t *testing.T) {
	testsandbox.New(t)
	unknown := errors.New("日历未知")
	none := civil.Date{}
	prev := monday.AddDays(-3)
	for _, tc := range []struct {
		name    string
		now     time.Time
		trading bool
		err     error
		ledger  civil.Date
		final   bool
		want    action
	}{
		{"开盘前", bj(8, 59, 59), true, nil, none, false, actIdle},
		{"09:00 开始", bj(9, 0, 0), true, nil, none, false, actStart},
		{"盘中启动", bj(11, 45, 0), true, nil, none, false, actStart},
		{"15:05 之前启动", bj(15, 4, 59), true, nil, none, false, actStart},
		{"15:05 之后启动", bj(15, 5, 0), true, nil, none, false, actLate},
		{"非交易日", bj(10, 0, 0), false, nil, none, false, actIdle},
		{"非交易日收盘后", bj(16, 0, 0), false, nil, none, false, actIdle},
		{"日历未知", bj(10, 0, 0), false, unknown, none, false, actUnknown},
		{"日历未知且开盘前", bj(8, 0, 0), false, unknown, none, false, actUnknown},
		{"当日账本继续", bj(10, 0, 0), true, nil, monday, false, actContinue},
		{"开始后日历变未知不停", bj(10, 0, 0), false, unknown, monday, false, actContinue},
		{"开始后变成非交易日不停", bj(10, 0, 0), false, nil, monday, false, actContinue},
		{"当天时间调回开盘前", bj(8, 0, 0), true, nil, monday, false, actContinue},
		{"15:04:59 仍在运行", bj(15, 4, 59), true, nil, monday, false, actContinue},
		{"15:05 收尾", bj(15, 5, 0), true, nil, monday, false, actFinish},
		{"定稿后不再开始", bj(10, 0, 0), true, nil, monday, true, actClosed},
		{"定稿后时间调回开盘前", bj(8, 0, 0), true, nil, monday, true, actClosed},
		{"次日开始替换旧账本", bj(9, 0, 0), true, nil, prev, true, actStart},
		{"次日开盘前保留旧账本", bj(8, 0, 0), true, nil, prev, true, actIdle},
		{"周末保留旧账本", bj(10, 0, 0), false, nil, prev, true, actIdle},
		{"日期前进且未定稿", bj(10, 0, 0), true, nil, prev, false, actRollover},
		{"日期前进且日历未知仍先收尾", bj(10, 0, 0), false, unknown, prev, false, actRollover},
		{"日期倒退且未定稿", bj(10, 0, 0), true, nil, tuesday, false, actSuspend},
		{"日期倒退且已定稿", bj(10, 0, 0), true, nil, tuesday, true, actSuspend},
	} {
		got := decide(dayInput{now: tc.now, trading: tc.trading, calErr: tc.err, ledger: tc.ledger, final: tc.final})
		if got != tc.want {
			t.Errorf("%s: 动作 = %d，期望 %d", tc.name, got, tc.want)
		}
	}
}

func TestSessionStart(t *testing.T) {
	testsandbox.New(t)
	for _, tc := range []struct {
		now   time.Time
		start time.Time
	}{
		{bj(9, 29, 59), time.Time{}}, {bj(9, 30, 0), bj(9, 30, 0)}, {bj(11, 29, 59), bj(9, 30, 0)}, {bj(11, 30, 0), time.Time{}},
		{bj(12, 59, 59), time.Time{}}, {bj(13, 0, 0), bj(13, 0, 0)}, {bj(14, 56, 59), bj(13, 0, 0)}, {bj(14, 57, 0), time.Time{}},
	} {
		start, ok := sessionStart(tc.now)
		if ok != !tc.start.IsZero() || !start.Equal(tc.start) {
			t.Errorf("sessionStart(%s) = %v %v，期望 %v", tc.now.Format("15:04:05"), start, ok, tc.start)
		}
	}
}
