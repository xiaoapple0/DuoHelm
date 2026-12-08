package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestTaskValidateAccepts(t *testing.T) {
	testsandbox.New(t)
	// 2026-12-07T01:30Z = 周一 09:30（上海）；2026-12-06T17:00Z = 周一 01:00（上海）。
	cases := map[string]Task{
		"交易日 + 跳过":                     tradingTask("XSHG", tod(9, 30, 0)),
		"禁用的任务同样要合法":                   {ID: "t1", Handler: "h1", Enabled: false, Trigger: TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)}, Misfire: MisfireSkip{}},
		"00:00:00 与 23:59:59":          {ID: "t1", Handler: "h1", Trigger: TradingDayAt{Exchange: "XSHG", At: tod(0, 0, 0)}, Misfire: MisfireRunUntil{Deadline: tod(23, 59, 59)}},
		"Deadline 晚 1 秒":               {ID: "t1", Handler: "h1", Trigger: TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)}, Misfire: MisfireRunUntil{Deadline: tod(9, 30, 1)}},
		"Once + 跳过":                    onceTask(time.Date(2026, 12, 7, 1, 30, 0, 0, time.UTC)),
		"Once（UTC）Deadline 晚 1 秒":      {ID: "t1", Handler: "h1", Trigger: Once{At: time.Date(2026, 12, 7, 1, 30, 0, 0, time.UTC)}, Misfire: MisfireRunUntil{Deadline: tod(9, 30, 1)}},
		"Once 小数秒触发，Deadline 取整后晚 1 秒": {ID: "t1", Handler: "h1", Trigger: Once{At: time.Date(2026, 12, 7, 1, 30, 0, 500_000_000, time.UTC)}, Misfire: MisfireRunUntil{Deadline: tod(9, 30, 1)}},
		// UTC 是 12-06 17:00，上海已是 12-07 01:00：同一上海自然日里 12:00 晚于触发时刻。按 UTC 日期比较会误拒。
		"Once 跨 UTC 日界按上海日期比较": {ID: "t1", Handler: "h1", Trigger: Once{At: time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)}, Misfire: MisfireRunUntil{Deadline: tod(12, 0, 0)}},
		"最长合法 ID（128）":         {ID: strings.Repeat("a", 128), Handler: "h1", Trigger: Once{At: time.Date(2026, 12, 7, 1, 30, 0, 0, time.UTC)}, Misfire: MisfireSkip{}},
	}
	for name, task := range cases {
		if err := task.Validate(); err != nil {
			t.Errorf("%s: 应合法，得到 %v", name, err)
		}
	}
}

func TestTaskValidateRejects(t *testing.T) {
	testsandbox.New(t)
	okAt := time.Date(2026, 12, 7, 1, 30, 0, 0, time.UTC) // 周一 09:30（上海）
	base := tradingTask("XSHG", tod(9, 30, 0))
	with := func(f func(*Task)) Task {
		task := base
		f(&task)
		return task
	}
	var nilTrading *TradingDayAt
	var nilSkip *MisfireSkip
	cases := []struct {
		name string
		task Task
		want string // 错误信息应含的字段名
	}{
		{"空 ID", with(func(t *Task) { t.ID = "" }), "ID"},
		{"ID 含非法字符", with(func(t *Task) { t.ID = "a b" }), "ID"},
		{"ID 以点开头", with(func(t *Task) { t.ID = ".a" }), "ID"},
		{"ID 超过 128 字节", with(func(t *Task) { t.ID = strings.Repeat("a", 129) }), "ID"},
		{"空 Handler", with(func(t *Task) { t.Handler = "" }), "Handler"},
		{"Handler 含非法字符", with(func(t *Task) { t.Handler = "a/b" }), "Handler"},
		{"空 Exchange", with(func(t *Task) { t.Trigger = TradingDayAt{At: tod(9, 30, 0)} }), "Exchange"},
		{"仅空白的 Exchange", with(func(t *Task) { t.Trigger = TradingDayAt{Exchange: " ", At: tod(9, 30, 0)} }), "Exchange"},
		{"时刻 24:00:00", with(func(t *Task) { t.Trigger = TradingDayAt{Exchange: "XSHG", At: tod(24, 0, 0)} }), "At"},
		{"时刻 -1 秒", with(func(t *Task) { t.Trigger = TradingDayAt{Exchange: "XSHG", At: tod(9, 30, -1)} }), "At"},
		{"时刻分钟 60", with(func(t *Task) { t.Trigger = TradingDayAt{Exchange: "XSHG", At: tod(9, 60, 0)} }), "At"},
		{"nil Trigger", with(func(t *Task) { t.Trigger = nil }), "Trigger"},
		{"指针 Trigger", with(func(t *Task) { t.Trigger = &TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)} }), "Trigger"},
		{"typed nil Trigger", with(func(t *Task) { t.Trigger = nilTrading }), "Trigger"},
		{"零值 Once", with(func(t *Task) { t.Trigger = Once{} }), "Once.At"},
		{"nil Misfire", with(func(t *Task) { t.Misfire = nil }), "Misfire"},
		{"指针 Misfire", with(func(t *Task) { t.Misfire = &MisfireRunUntil{Deadline: tod(15, 0, 0)} }), "Misfire"},
		{"typed nil Misfire", with(func(t *Task) { t.Misfire = nilSkip }), "Misfire"},
		{"Deadline 等于触发时刻", with(func(t *Task) { t.Misfire = MisfireRunUntil{Deadline: tod(9, 30, 0)} }), "Deadline"},
		{"Deadline 早于触发时刻", with(func(t *Task) { t.Misfire = MisfireRunUntil{Deadline: tod(9, 29, 59)} }), "Deadline"},
		{"零值 Deadline（00:00:00）", with(func(t *Task) { t.Misfire = MisfireRunUntil{} }), "Deadline"},
		{"Deadline 24:00:00", with(func(t *Task) { t.Misfire = MisfireRunUntil{Deadline: tod(24, 0, 0)} }), "Deadline"},
		{"Deadline 秒 60", with(func(t *Task) { t.Misfire = MisfireRunUntil{Deadline: tod(23, 59, 60)} }), "Deadline"},
		{"Once：Deadline 等于上海触发时刻（UTC 输入）", with(func(t *Task) {
			t.Trigger, t.Misfire = Once{At: okAt}, MisfireRunUntil{Deadline: tod(9, 30, 0)}
		}), "Deadline"},
		{"Once：Deadline 09:00 早于上海 09:30（按 UTC 的 01:30 比较会误放行）", with(func(t *Task) {
			t.Trigger, t.Misfire = Once{At: okAt}, MisfireRunUntil{Deadline: tod(9, 0, 0)}
		}), "Deadline"},
		{"Once：小数秒触发，Deadline 取整后不晚于它", with(func(t *Task) {
			t.Trigger, t.Misfire = Once{At: okAt.Add(500 * time.Millisecond)}, MisfireRunUntil{Deadline: tod(9, 30, 0)}
		}), "Deadline"},
		{"Once：UTC 日界另一侧（上海 01:00），Deadline 00:30", with(func(t *Task) {
			t.Trigger, t.Misfire = Once{At: time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)}, MisfireRunUntil{Deadline: tod(0, 30, 0)}
		}), "Deadline"},
	}
	for _, c := range cases {
		err := c.task.Validate()
		if err == nil {
			t.Errorf("%s: 应被拒绝", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 错误信息 %q 应含 %q", c.name, err, c.want)
		}
	}
}

func TestTaskValidateReportsEveryProblem(t *testing.T) {
	testsandbox.New(t)
	err := Task{}.Validate()
	if err == nil {
		t.Fatal("零值 Task 应被拒绝")
	}
	for _, want := range []string{"ID", "Handler", "Trigger", "Misfire"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息 %q 应含 %q", err, want)
		}
	}
}
