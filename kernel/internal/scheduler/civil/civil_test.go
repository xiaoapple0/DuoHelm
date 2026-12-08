package civil

import (
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestDateIsValid(t *testing.T) {
	testsandbox.New(t)
	cases := []struct {
		d    Date
		want bool
	}{
		{Date{2026, time.December, 8}, true},
		{Date{2024, time.February, 29}, true}, // 闰年
		{Date{2026, time.February, 29}, false},
		{Date{1900, time.February, 29}, false}, // 世纪年非闰年
		{Date{2000, time.February, 29}, true},
		{Date{2026, time.April, 31}, false},
		{Date{2026, time.January, 0}, false},
		{Date{2026, 0, 1}, false},
		{Date{2026, 13, 1}, false},
		{Date{0, time.January, 1}, false},
		{Date{1, time.January, 1}, true},
		{Date{9999, time.December, 31}, true},
		{Date{10000, time.January, 1}, false},
		{Date{}, false},
	}
	for _, c := range cases {
		if got := c.d.IsValid(); got != c.want {
			t.Errorf("%v.IsValid() = %v，期望 %v", c.d, got, c.want)
		}
	}
}

func TestDateWeekdayAddDaysCompare(t *testing.T) {
	testsandbox.New(t)
	fri := Date{2026, time.December, 4}
	if fri.Weekday() != time.Friday {
		t.Errorf("2026-12-04 应是周五，得到 %v", fri.Weekday())
	}
	for _, c := range []struct {
		n    int
		want Date
	}{
		{0, fri}, {1, Date{2026, time.December, 5}}, {28, Date{2027, time.January, 1}},
		{-4, Date{2026, time.November, 30}}, {-337, Date{2026, time.January, 1}},
	} {
		if got := fri.AddDays(c.n); got != c.want {
			t.Errorf("AddDays(%d) = %v，期望 %v", c.n, got, c.want)
		}
	}
	if got := (Date{2024, time.February, 28}).AddDays(1); got != (Date{2024, time.February, 29}) {
		t.Errorf("闰日: %v", got)
	}
	a, b := Date{2026, time.December, 4}, Date{2026, time.December, 5}
	if a.Compare(b) != -1 || b.Compare(a) != 1 || a.Compare(a) != 0 {
		t.Error("同月比较错误")
	}
	if (Date{2026, time.December, 31}).Compare(Date{2027, time.January, 1}) != -1 || (Date{2026, time.December, 1}).Compare(Date{2026, time.November, 30}) != 1 {
		t.Error("跨年 / 跨月比较错误")
	}
	if fri.String() != "2026-12-04" || (Date{5, time.March, 7}).String() != "0005-03-07" {
		t.Errorf("String: %q", fri.String())
	}
}

func TestDateOfUsesTheTimesOwnZone(t *testing.T) {
	testsandbox.New(t)
	utc := time.Date(2026, time.December, 4, 23, 0, 0, 0, time.UTC)
	if got := DateOf(utc); got != (Date{2026, time.December, 4}) {
		t.Errorf("UTC: %v", got)
	}
	plus8 := time.FixedZone("UTC+8", 8*3600)
	if got := DateOf(utc.In(plus8)); got != (Date{2026, time.December, 5}) {
		t.Errorf("UTC+8: %v", got)
	}
}

func TestTimeOfDay(t *testing.T) {
	testsandbox.New(t)
	for _, c := range []struct {
		v    TimeOfDay
		want bool
	}{
		{TimeOfDay{0, 0, 0}, true}, {TimeOfDay{9, 30, 0}, true}, {TimeOfDay{23, 59, 59}, true},
		{TimeOfDay{24, 0, 0}, false}, {TimeOfDay{-1, 0, 0}, false}, {TimeOfDay{0, 60, 0}, false},
		{TimeOfDay{0, -1, 0}, false}, {TimeOfDay{0, 0, 60}, false}, {TimeOfDay{0, 0, -1}, false},
	} {
		if got := c.v.IsValid(); got != c.want {
			t.Errorf("%v.IsValid() = %v，期望 %v", c.v, got, c.want)
		}
	}
	a, b := TimeOfDay{9, 30, 0}, TimeOfDay{9, 30, 1}
	if a.Compare(b) != -1 || b.Compare(a) != 1 || a.Compare(a) != 0 {
		t.Error("秒比较错误")
	}
	if (TimeOfDay{9, 59, 59}).Compare(TimeOfDay{10, 0, 0}) != -1 || (TimeOfDay{10, 0, 0}).Compare(TimeOfDay{9, 59, 59}) != 1 || (TimeOfDay{9, 29, 0}).Compare(TimeOfDay{9, 30, 0}) != -1 {
		t.Error("时 / 分比较错误")
	}
	if a.String() != "09:30:00" {
		t.Errorf("String: %q", a.String())
	}
}
