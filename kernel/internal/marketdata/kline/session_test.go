package kline

import (
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestSessionPositions(t *testing.T) {
	testsandbox.New(t)
	day := at("00:00:00")
	var got []string
	for i := range slots {
		start := slotStart(day, i)
		got = append(got, start.Format("15:04"))
		if n, ok := slotOf(start.Sub(day)); !ok || n != i {
			t.Fatalf("slotOf(%s) = %d,%v，期望 %d", start.Format("15:04"), n, ok, i)
		}
	}
	if len(got) != 240 || got[0] != "09:30" || got[119] != "11:29" || got[120] != "13:00" || got[239] != "14:59" {
		t.Fatalf("分钟位置不对：%d 个，%s %s %s %s", len(got), got[0], got[119], got[120], got[239])
	}
}

func TestSnapshotMinuteBoundaries(t *testing.T) {
	testsandbox.New(t)
	cases := []struct{ source, minute string }{
		{"09:24:59.999999999", ""}, {"09:25:00", "09:30"},
		{"09:29:59.999999999", "09:30"}, {"09:30:00", "09:30"},
		{"09:30:59.999999999", "09:30"}, {"09:31:00", "09:31"},
		{"10:30:59.999999999", "10:30"}, {"10:31:00", "10:31"},
		{"11:29:59.999999999", "11:29"}, {"11:30:00", "11:29"},
		{"12:59:59.999999999", "11:29"}, {"13:00:00", "13:00"},
		{"14:59:59.999999999", "14:59"}, {"15:00:00", "14:59"},
		{"15:04:59.999999999", "14:59"}, {"15:05:00", ""},
	}
	for _, tc := range cases {
		for _, loc := range []*time.Location{zone, time.UTC} {
			h := newHarness(t)
			h.resume("09:00:00")
			s := h.snapshot(tc.source, 100, 10)
			s.SourceTime, s.ReceivedAt = s.SourceTime.In(loc), s.ReceivedAt.In(loc)
			h.addSnapshot(s)
			var got string
			// 只看有成交量的那根，其余是平线。
			for _, b := range h.bars("16:00:00") {
				if b.Volume > 0 {
					got += b.Start.Format("15:04")
				}
			}
			if got != tc.minute {
				t.Errorf("%s（%s）归入 %q，期望 %q", tc.source, loc, got, tc.minute)
			}
		}
	}
}
