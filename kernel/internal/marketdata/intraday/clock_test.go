package intraday

import (
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
)

func TestNowStripsMonotonic(t *testing.T) {
	testsandbox.New(t)
	if s := scheduler.SystemClock.Now().String(); !strings.Contains(s, "m=") {
		t.Fatalf("前提不成立：SystemClock 返回的时刻应带单调读数，实际 %q", s)
	}
	if s := (wallClock{scheduler.SystemClock}).now().String(); strings.Contains(s, "m=") {
		t.Errorf("取时间的入口必须去掉单调读数，实际 %q", s)
	}
}

func TestJumped(t *testing.T) {
	testsandbox.New(t)
	prev := bj(10, 0, 0)
	for d, want := range map[time.Duration]bool{
		0: false, time.Second: false, 10 * time.Second: false, 10*time.Second + 1: true, time.Hour: true,
		-time.Second: false, -time.Second - 1: true, -time.Hour: true,
	} {
		if got := jumped(prev, prev.Add(d)); got != want {
			t.Errorf("间隔 %v: jumped = %v，期望 %v", d, got, want)
		}
	}
}
