// Package civil 提供调度器使用的“公历日期”与“一天内的时刻”值类型，不携带时区、不依赖外部库。
//
// 与 time.Time 的区别：Date 只表示年-月-日，TimeOfDay 只表示时:分:秒，二者都没有时区；
// 把它们落到具体时刻（例如 Asia/Shanghai 的某一天某时刻）是调用方（scheduler 包）的事。
// 两个类型都是可比较的值类型，Date 可以直接作为 map 的键。
//
// 非法值（如 2 月 30 日、25:00:00）可以被构造出来，但 IsValid 为 false；
// 需要信任输入的调用方必须先检查 IsValid（scheduler.Task.Validate 与日历实现都会检查）。
//
// 本包不读取系统时间：DateOf 只转换调用方给定的 time.Time。
package civil

import (
	"fmt"
	"time"
)

// Date 是公历年-月-日。可表示范围为 1 至 9999 年。
type Date struct {
	Year  int
	Month time.Month
	Day   int
}

// DateOf 返回 t 在其自身时区下的日期。要得到某个时区的日期，请先 t.In(loc)。
func DateOf(t time.Time) Date {
	y, m, d := t.Date()
	return Date{Year: y, Month: m, Day: d}
}

// IsValid 报告 d 是否是 1 至 9999 年间真实存在的日期（含闰年判断）。
func (d Date) IsValid() bool {
	if d.Year < 1 || d.Year > 9999 || d.Month < time.January || d.Month > time.December || d.Day < 1 {
		return false
	}
	return d.Day <= daysIn(d.Year, d.Month)
}

func daysIn(year int, m time.Month) int {
	// 下个月的第 0 天就是本月最后一天。
	return time.Date(year, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// Weekday 返回星期几。d 必须 IsValid，否则结果无意义。
func (d Date) Weekday() time.Weekday {
	return time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, time.UTC).Weekday()
}

// AddDays 返回 d 之后（n 为负则之前）n 个自然日的日期。d 必须 IsValid；结果可能越出 1 至 9999 年，由调用方用 IsValid 判断。
func (d Date) AddDays(n int) Date {
	return DateOf(time.Date(d.Year, d.Month, d.Day+n, 0, 0, 0, 0, time.UTC))
}

// Compare 按年、月、日比较：d 早于 o 返回 -1，相等返回 0，晚于返回 1。
func (d Date) Compare(o Date) int {
	switch {
	case d.Year != o.Year:
		return cmpInt(d.Year, o.Year)
	case d.Month != o.Month:
		return cmpInt(int(d.Month), int(o.Month))
	default:
		return cmpInt(d.Day, o.Day)
	}
}

// String 返回 YYYY-MM-DD（不合法的值也按字段原样输出，便于错误信息定位）。
func (d Date) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, int(d.Month), d.Day)
}

// TimeOfDay 是一天内的时刻（秒精度），范围 00:00:00 至 23:59:59。
type TimeOfDay struct {
	Hour   int
	Minute int
	Second int
}

// IsValid 报告 t 是否在 00:00:00 至 23:59:59 之内（24:00:00、负数与闰秒 60 都不合法）。
func (t TimeOfDay) IsValid() bool {
	return t.Hour >= 0 && t.Hour <= 23 && t.Minute >= 0 && t.Minute <= 59 && t.Second >= 0 && t.Second <= 59
}

// Compare 按时、分、秒比较：t 早于 o 返回 -1，相等返回 0，晚于返回 1。
func (t TimeOfDay) Compare(o TimeOfDay) int {
	switch {
	case t.Hour != o.Hour:
		return cmpInt(t.Hour, o.Hour)
	case t.Minute != o.Minute:
		return cmpInt(t.Minute, o.Minute)
	default:
		return cmpInt(t.Second, o.Second)
	}
}

// String 返回 HH:MM:SS（不合法的值也按字段原样输出）。
func (t TimeOfDay) String() string {
	return fmt.Sprintf("%02d:%02d:%02d", t.Hour, t.Minute, t.Second)
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
