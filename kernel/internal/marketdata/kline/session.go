package kline

import "time"

// zone 是 Asia/Shanghai 的固定偏移。不引用调度器的 Location，以免带入它的存储与审计依赖。
var zone = time.FixedZone("CST", 8*60*60)

// 一天内的时间界限（距当天零点）。
const (
	auctionStart   = 9*time.Hour + 25*time.Minute // 早于它的快照忽略，避免算进前一天的残留报价
	morningOpen    = 9*time.Hour + 30*time.Minute
	morningClose   = 11*time.Hour + 30*time.Minute
	afternoonOpen  = 13 * time.Hour
	afternoonClose = 15 * time.Hour
	ignoreFrom     = 15*time.Hour + 5*time.Minute // 之后的盘后固定价格成交不计入分钟线
)

const (
	halfSlots = 120 // 半天的分钟数
	slots     = 2 * halfSlots

	settle     = 3 * time.Second  // 分钟结束后多久算走完
	lateSettle = 60 * time.Second // 11:29 与 14:59 的最后成交结果晚到，走完时刻与接收窗口都延后这么久
)

// slotStart 返回第 i 个分钟位置的开始时刻；day 是当天零点。
func slotStart(day time.Time, i int) time.Time {
	if i < halfSlots {
		return day.Add(morningOpen + time.Duration(i)*time.Minute)
	}
	return day.Add(afternoonOpen + time.Duration(i-halfSlots)*time.Minute)
}

// lastOfHalf 报告 i 是否是上午或下午的最后一分钟。
func lastOfHalf(i int) bool { return i%halfSlots == halfSlots-1 }

// window 返回第 i 个分钟的接收窗口 [from, to)。09:30 的窗口含开盘集合竞价。
func window(day time.Time, i int) (from, to time.Time) {
	from = slotStart(day, i)
	to = from.Add(time.Minute)
	if i == 0 {
		from = day.Add(auctionStart)
	}
	if lastOfHalf(i) {
		to = to.Add(lateSettle)
	}
	return from, to
}

// closeAt 返回只凭时间判定第 i 个分钟走完的时刻。
func closeAt(day time.Time, i int) time.Time {
	end := slotStart(day, i).Add(time.Minute)
	if lastOfHalf(i) {
		return end.Add(lateSettle)
	}
	return end.Add(settle)
}

// slotOf 返回来源时刻（距当天零点）归入的分钟位置；false 表示不参与 K 线计算。
func slotOf(t time.Duration) (int, bool) {
	switch {
	case t < auctionStart || t >= ignoreFrom:
		return 0, false
	case t < morningOpen:
		return 0, true
	case t < morningClose:
		return int((t - morningOpen) / time.Minute), true
	case t < afternoonOpen:
		return halfSlots - 1, true
	case t < afternoonClose:
		return halfSlots + int((t-afternoonOpen)/time.Minute), true
	default:
		return slots - 1, true
	}
}
