package testproc

import (
	"errors"
	"os"
	"testing"
	"time"
)

// 快照里的启动时间与 PID 上现在的进程对不上（PID 已换了进程），登记必须被拒绝。
func TestOpenInfoRejectsStartTimeMismatch(t *testing.T) {
	self, err := Open(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer self.Close()
	info := self.Info()

	for _, d := range []time.Duration{-time.Second, -startTolerance, startTolerance, time.Second} {
		stale := info
		stale.Start = info.Start.Add(d)
		ref, err := openInfo(stale)
		if !errors.Is(err, errStale) || ref != nil {
			t.Errorf("启动时间偏差 %v：ref=%v err=%v，期望拒绝", d, ref, err)
		}
	}
	// CIM 只到微秒，1 毫秒以内视为同一进程
	near := info
	near.Start = info.Start.Truncate(time.Microsecond)
	ref, err := openInfo(near)
	if err != nil {
		t.Fatalf("同一进程应登记成功: %v", err)
	}
	ref.Close()
}
