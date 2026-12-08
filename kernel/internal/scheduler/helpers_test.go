package scheduler

import (
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// shanghai 返回 Asia/Shanghai；加载失败即测试失败。
func shanghai(t *testing.T) *time.Location {
	t.Helper()
	l, err := Location()
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func tod(h, m, s int) civil.TimeOfDay { return civil.TimeOfDay{Hour: h, Minute: m, Second: s} }

// tradingTask 返回每个交易日 at 触发、错过即跳过的有效任务。
func tradingTask(exchange string, at civil.TimeOfDay) Task {
	return Task{ID: "t1", Handler: "h1", Enabled: true, Trigger: TradingDayAt{Exchange: exchange, At: at}, Misfire: MisfireSkip{}}
}

func onceTask(at time.Time) Task {
	return Task{ID: "t1", Handler: "h1", Enabled: true, Trigger: Once{At: at}, Misfire: MisfireSkip{}}
}
