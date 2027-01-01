package kline

import (
	"cmp"
	"slices"
	"time"
)

const (
	latencyMargin  = 3 * time.Second  // 缺口终点的延迟余量
	rejectLead     = 3 * time.Second  // 按收到时刻记拒收时，向前多记的一段
	noOffsetMargin = 60 * time.Second // 没有任何时差记录时缺口两端各扩的量
	offsetHorizon  = 48 * time.Hour   // 收到时刻超出当天零点这么久的快照不记时差，使记录占用有上限
)

// openEnd 是尚未恢复的缺口的终点。
var openEnd = time.Date(9999, time.December, 31, 0, 0, 0, 0, time.UTC)

// span 是来源时钟上的一段缺口；start 等于 end 表示瞬间缺口。
type span struct{ start, end time.Time }

// touches 报告缺口是否碰到 [from, to)。正好在 from 结束的缺口不算碰到。
func (s span) touches(from, to time.Time) bool {
	return s.start.Before(to) && (s.end.After(from) || !s.start.Before(from))
}

// separates 报告来源时刻 a、b（a 不晚于 b）的两份快照是否被缺口隔开：缺口在两者之间，或任一份落在缺口内部。
// 时刻等于缺口起点的快照算缺口之前，等于终点的算缺口之后。
func (s span) separates(a, b time.Time) bool {
	return s.start.Before(b) && s.end.After(a) || !s.start.Before(a) && !s.end.After(b)
}

// effective 报告缺口是否碰到任一分钟的接收窗口（各窗口首尾相接，合起来是上午、下午两段）。
func (s span) effective(day time.Time) bool {
	for _, half := range [2][2]int{{0, halfSlots - 1}, {halfSlots, slots - 1}} {
		from, _ := window(day, half[0])
		_, to := window(day, half[1])
		if s.touches(from, to) {
			return true
		}
	}
	return false
}

func anySeparates(gaps []span, a, b time.Time) bool {
	return slices.ContainsFunc(gaps, func(s span) bool { return s.separates(a, b) })
}

func anyTouches(gaps []span, from, to time.Time) bool {
	return slices.ContainsFunc(gaps, func(s span) bool { return s.touches(from, to) })
}

// outage 是一段收不到行情的本机时间；end 为零值表示尚未恢复。
type outage struct{ start, end time.Time }

// offset 是某个收到分钟里最小的时差（收到时刻减来源时刻）。
type offset struct {
	minute int64
	diff   time.Duration
}

// offsets 按 minute 升序。
type offsets []offset

func unixMinute(t time.Time) int64 { return t.Truncate(time.Minute).Unix() / 60 }

func (o offsets) search(minute int64) (int, bool) {
	return slices.BinarySearchFunc(o, minute, func(e offset, m int64) int { return cmp.Compare(e.minute, m) })
}

func (o *offsets) add(received time.Time, diff time.Duration) {
	minute := unixMinute(received)
	i, found := o.search(minute)
	if !found {
		*o = slices.Insert(*o, i, offset{minute, diff})
		return
	}
	(*o)[i].diff = min((*o)[i].diff, diff)
}

// near 返回 at 所在分钟的时差；没有时缺口起点（earlierFirst）先向前找、终点先向后找。o 不能为空。
func (o offsets) near(at time.Time, earlierFirst bool) time.Duration {
	i, found := o.search(unixMinute(at))
	// 没找到时 o[i-1] 是之前最近的，o[i] 是之后最近的。
	if !found && earlierFirst {
		i--
	}
	return o[min(max(i, 0), len(o)-1)].diff
}

// rejectKey 区分拒收记录：同一分钟的记录合并为一段，占用因此有上限。
type rejectKey struct {
	minute int64
	// local 表示按收到时刻记的本机时间，否则是按来源时刻记的瞬间缺口。
	local bool
	// conditional 表示只在当天已有成交之后才算。
	conditional bool
}

type timeRange struct{ first, last time.Time }

func (r timeRange) extend(at time.Time) timeRange {
	if r.first.IsZero() || at.Before(r.first) {
		r.first = at
	}
	if at.After(r.last) {
		r.last = at
	}
	return r
}
