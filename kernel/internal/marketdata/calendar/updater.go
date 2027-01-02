package calendar

import (
	"context"
	"errors"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

const (
	// maxUpstreamRequests 是每次取数允许的来源请求次数；正常只要登录加一次查询。
	maxUpstreamRequests = 10
	// refreshInterval 是日历正常时两次成功取数的间隔。
	refreshInterval = 24 * time.Hour
	// uncoveredInterval 是取数成功但仍不包含明天时的间隔。
	uncoveredInterval = time.Hour
	// maxSleep 是更新协程两次醒来的最长间隔（告警要跨日重发）。
	maxSleep = time.Hour
	// retryMin 起每次加倍，最长 retryMax。
	retryMin = 10 * time.Second
	retryMax = 30 * time.Minute
	// usageRetry 是违反用法类错误的重试间隔：立即重试没有意义。
	usageRetry = 24 * time.Hour
	// expiringDays 是“即将到期”的天数：今天距最后一天不超过它就告警。
	expiringDays = 14
	// startGrace 是启动后对“来源还在启动”的宽限期：插件在后台拉起，第一次取数几乎总是早于它就绪。
	startGrace = 2 * time.Minute
)

// retry 是一项失败后的退避状态。零值表示没有待重试。
type retry struct {
	failedAt, at time.Time
	count        int // 连续按退避重试的次数
}

// backoff 记录一次失败，按 10 秒起加倍、最长 30 分钟安排下一次。
func (r *retry) backoff(now time.Time) {
	delay := retryMin
	for i := 0; i < r.count && delay < retryMax; i++ {
		delay *= 2
	}
	r.count++
	r.failedAt, r.at = now, now.Add(min(delay, retryMax))
}

// due 返回下一次尝试的时刻。系统时间被调回到上次失败之前时立即重试，否则可能要等很久。
func (r *retry) due(now time.Time) time.Time {
	if now.Before(r.failedAt) {
		return now
	}
	return r.at
}

// dedup 让同一条日志每个北京日期最多写一次，内容（key）变化时立即再写。
type dedup struct {
	key string
	on  civil.Date
}

func (d *dedup) should(key string, today civil.Date) bool {
	if d.key == key && d.on == today {
		return false
	}
	d.key, d.on = key, today
	return true
}

// updaterState 只由更新协程访问（onChange 在协程启动前写入）。
type updaterState struct {
	startedAt time.Time // 协程启动的时刻
	fetch     retry
	fetchedAt time.Time // 本进程最近一次成功取数的时刻

	onChange      func(context.Context) error
	changePending bool
	change        retry

	nextYearDropped string // 最近一次成功取数时明年被丢弃的原因

	failLog, dropLog, keptLog, changeLog, alertLog dedup
}

// run 是更新协程：到点取数、把变化通知出去、告警，然后睡到下一个时刻。
func (s *Service) run() {
	defer close(s.done)
	s.upd.startedAt = s.now()
	for s.closing.Err() == nil {
		if now := s.now(); !s.fetchDue(now).After(now) && !s.update() {
			return
		}
		s.notify()
		if s.closing.Err() != nil {
			return
		}
		s.alert()

		now := s.now()
		wake := now.Add(maxSleep)
		if due := s.fetchDue(now); due.Before(wake) {
			wake = due
		}
		if s.upd.changePending {
			if due := s.upd.change.due(now); due.Before(wake) {
				wake = due
			}
		}
		timer := s.clock.NewTimer(wake)
		select {
		case <-s.closing.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
	}
}

// fetchDue 返回下一次取数的时刻，不晚于 now 表示现在就取。
func (s *Service) fetchDue(now time.Time) time.Time {
	if !s.upd.fetch.at.IsZero() {
		return s.upd.fetch.due(now)
	}
	snap := s.snap.Load()
	switch {
	case snap != nil && snap.updatedAt.After(now): // 系统时间被改过
		return now
	case snap == nil || !snap.covers(s.today(now).AddDays(1)):
		if s.upd.fetchedAt.IsZero() || now.Before(s.upd.fetchedAt) {
			return now
		}
		return s.upd.fetchedAt.Add(uncoveredInterval)
	}
	return snap.updatedAt.Add(refreshInterval)
}

// update 取一次日历并保存。返回 false 表示更新协程应当结束。
func (s *Service) update() bool {
	ctx := s.closing
	today := s.today(s.now()) // 取数中途跨日不改变“今天”

	stored, err := load(ctx, s.market.DB())
	if err != nil && !errors.Is(err, errDamaged) {
		return s.fetchFailed("storage", err)
	}
	start := newYear(today.Year - 1)
	if stored != nil { // 本地日历结束得更早时从它的次日取起，避免断档
		if after := stored.last.AddDays(1); after.Compare(start) < 0 {
			start = after
		}
	}
	end := yearEnd(today.Year + 1)
	resp, err := s.source.ListCalendarDays(ctx, &historyv1.ListCalendarDaysRequest{
		StartDate: start.String(), EndDate: end.String(), MaxUpstreamRequests: maxUpstreamRequests,
	})
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		return s.fetchFailed("source", err)
	}
	fresh, dropped, err := validate(resp.GetDays(), start, end, today)
	if err != nil {
		return s.fetchFailed("rejected", err)
	}
	merged, damaged, err := save(ctx, s.market, fresh, s.now())
	if err != nil {
		return s.fetchFailed("storage", err)
	}

	// 与内存快照比较（而不是与库里原内容）：启动时读库失败后，取到与库里相同的内容也要生效。
	old := s.snap.Load()
	s.snap.Store(merged)
	s.setLastError(nil)
	s.upd.fetch, s.upd.failLog = retry{}, dedup{}
	s.upd.fetchedAt = s.now()
	if damaged != nil {
		s.logger.Warn("calendar: 本地交易日历损坏，已用新取到的数据整体替换", "error", damaged)
	}
	s.upd.nextYearDropped = dropped
	if dropped == "" {
		s.upd.dropLog = dedup{}
	} else if s.upd.dropLog.should(dropped, today) {
		s.logger.Warn("calendar: 丢弃明年的交易日历", "reason", dropped)
	}
	if fetched := fresh[len(fresh)-1].date; merged.last.Compare(fetched) > 0 && s.upd.keptLog.should(merged.last.String(), today) {
		s.logger.Info("calendar: 新数据的结束日期比本地早，保留本地多出的日期", "fetched_last", fetched.String(), "last", merged.last.String())
	}
	if old == nil || !old.sameContent(merged) {
		s.upd.changePending, s.upd.change = true, retry{}
		s.logger.Info("calendar: 交易日历已更新", "first", merged.first.String(), "last", merged.last.String())
	}
	return true
}

// sourceStarting 报告 err 是否只是启动阶段的正常现象：本进程还没成功取过数、仍在宽限期内，且来源说自己还在启动。
func (s *Service) sourceStarting(err error, now time.Time) bool {
	if err == nil || s.starting == nil || !s.upd.fetchedAt.IsZero() || !s.starting(err) {
		return false
	}
	elapsed := now.Sub(s.upd.startedAt) // 负数表示系统时间被调回，不再宽限
	return elapsed >= 0 && elapsed < startGrace
}

// failureKind 是失败日志的去重键：原因的类别变了要立即再写，同一类每天一次。stage 是出错的步骤。
func failureKind(stage string, err error) string {
	for _, sentinel := range []error{history.ErrUnavailable, history.ErrDailyLimit, history.ErrBadUsage, history.ErrInvalidRequest} {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	return stage
}

// fetchFailed 记录一次失败并安排重试。本地日历与内存快照不变。返回 false 表示更新协程应当结束。
func (s *Service) fetchFailed(stage string, err error) bool {
	if s.closing.Err() != nil || errors.Is(err, history.ErrClosed) {
		return false
	}
	now := s.now()
	s.setLastError(err)
	var limit *history.DailyLimitError
	switch {
	case errors.As(err, &limit) && limit.Reset.After(now):
		s.upd.fetch.failedAt, s.upd.fetch.at = now, limit.Reset
	case errors.Is(err, history.ErrBadUsage), errors.Is(err, history.ErrInvalidRequest):
		s.upd.fetch.failedAt, s.upd.fetch.at = now, now.Add(usageRetry)
	default:
		s.upd.fetch.backoff(now)
	}
	switch {
	case s.sourceStarting(err, now):
		s.logger.Info("calendar: 插件还在启动，稍后重试取交易日历", "error", err, "retry_at", s.upd.fetch.at)
	case s.upd.failLog.should(failureKind(stage, err), s.today(now)):
		s.logger.Warn("calendar: 取交易日历失败，继续使用本地已有的日历", "error", err, "retry_at", s.upd.fetch.at)
	}
	return true
}

// notify 在快照变化后调用 onChange，失败按退避单独重试。
func (s *Service) notify() {
	now := s.now()
	if !s.upd.changePending || s.upd.change.due(now).After(now) {
		return
	}
	err := s.upd.onChange(s.closing)
	switch {
	case err == nil:
		s.upd.changePending, s.upd.changeLog = false, dedup{}
	case errors.Is(err, scheduler.ErrNotRunning):
		s.upd.changePending = false
		s.logger.Info("calendar: 调度器未在运行，不再通知日历变化")
	case s.closing.Err() == nil:
		now = s.now()
		s.upd.change.backoff(now)
		if s.upd.changeLog.should("failed", s.today(now)) {
			s.logger.Warn("calendar: 新日历尚未生效，稍后重试", "error", err, "retry_at", s.upd.change.at)
		}
	}
}

// stateOf 返回 snap 相对 today 的状态。
func stateOf(snap *snapshot, today civil.Date) State {
	switch {
	case snap == nil || !snap.covers(today):
		return StateMissing
	case snap.last.Compare(today.AddDays(expiringDays)) <= 0:
		return StateExpiring
	}
	return StateOK
}

// alert 写缺失与即将到期的告警。它排在取数之后，所以首次启动的缺失告警反映第一次取数的结果；来源还在启动时
// 缺失告警先不发，宽限期过后仍取不到的那次失败再发。
func (s *Service) alert() {
	snap := s.snap.Load()
	now := s.now()
	today := s.today(now)
	state := stateOf(snap, today)
	if state == StateOK {
		if s.upd.alertLog.key != "" {
			s.logger.Info("calendar: 交易日历恢复正常", "last", snap.last.String())
			s.upd.alertLog = dedup{}
		}
		return
	}
	err := s.lastError()
	if state == StateMissing && s.sourceStarting(err, now) {
		return
	}
	if !s.upd.alertLog.should(string(state), today) {
		return
	}
	lastError := "无"
	if err != nil {
		lastError = err.Error()
	}
	if state == StateMissing {
		s.logger.Warn("calendar: 交易日历缺失，今天不在覆盖范围内，交易日任务不会触发；请检查 baostock 插件是否已启用",
			"today", today.String(), "last_error", lastError)
		return
	}
	s.logger.Warn("calendar: 交易日历即将到期", "last", snap.last.String(), "last_error", lastError, "next_year_dropped", s.upd.nextYearDropped)
}
