package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// recoverAndPlan 是 Start 的主体：重启恢复，然后为启用的任务建立初始计划。
func (e *Engine) recoverAndPlan(ctx context.Context) error {
	failed, err := e.store.FailRunning(ctx, ReasonKernelRestarted, e.clock.Now().UnixNano())
	if err != nil {
		return fmt.Errorf("scheduler: 处理遗留的 running 记录: %w", err)
	}
	l, err := Location()
	if err != nil {
		return err
	}
	for _, r := range failed {
		e.publish(TopicRunFinished, r.TaskID, r.RunID, RunFailed, r.Reason, time.Unix(0, r.ScheduledForNs).In(l))
	}
	rows, err := e.store.listRows(ctx)
	if err != nil {
		return err
	}
	now := e.clock.Now()
	for _, r := range rows {
		if !r.task.Enabled {
			continue
		}
		e.recoverTask(ctx, r, now, l)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range rows {
		if !r.task.Enabled {
			continue
		}
		if p, ok := e.planFrom(r.task, now); ok {
			e.plans[r.task.ID] = p
		}
	}
	return nil
}

// recoverTask 处理一个启用任务在内核停机期间错过的触发：只考虑不晚于 now 的最近一次（更早的不补），
// 并且仅当它在任务最后一次写入（updated_at_ns）之后、且 sched_run 里没有记录时才算“错过”：
//   - 任务创建或修改之前的触发时刻，当时这个任务（或这份规格）并不存在，不是错过；
//     触发时刻恰好等于 updated_at 时算错过（边界归“任务已存在”一侧）；
//   - 读取运行记录失败是“未知”，只报告，不补跑也不记 missed。
//
// 该时刻日历不可用记 skipped / calendar_unavailable，不补跑；MisfireSkip 记 missed；MisfireRunUntil 在截止时刻
// 之前（严格早于）走与正常触发完全相同的检查链补跑一次（因此 Gate 仍然生效），否则记 missed。
func (e *Engine) recoverTask(ctx context.Context, r taskRow, now time.Time, l *time.Location) {
	task := r.task
	occ, err := Prev(e.cal, task, now)
	if err != nil {
		if !errors.Is(err, ErrNoOccurrence) {
			e.log.Error("scheduler: 重启恢复无法计算任务的最近一次触发", "task_id", task.ID, "error", err)
		}
		return
	}
	if occ.At.UnixNano() < r.updatedAtNs {
		return
	}
	switch _, err := e.store.FindRun(ctx, task.ID, occ.At.UnixNano()); {
	case err == nil:
		return
	case !errors.Is(err, ErrNotFound):
		e.log.Error("scheduler: 重启恢复无法读取运行记录，不判定为错过", "task_id", task.ID, "scheduled_for", occ.At, "error", err)
		return
	}
	if occ.CalendarErr != nil {
		e.log.Warn("scheduler: 日历不可用，错过的触发记为 skipped（fail-closed）", "task_id", task.ID, "scheduled_for", occ.At, "error", occ.CalendarErr)
		e.recordTerminal(ctx, task, occ, RunSkipped, ReasonCalendarUnavailable)
		return
	}
	switch m := task.Misfire.(type) {
	case MisfireRunUntil:
		if now.Before(misfireDeadline(occ.At, m.Deadline, l)) {
			e.dispatch(ctx, task, occ)
			return
		}
		e.recordTerminal(ctx, task, occ, RunMissed, ReasonMisfireDeadlinePassed)
	default: // MisfireSkip（Validate 已保证只有两种）
		e.recordTerminal(ctx, task, occ, RunMissed, ReasonMisfireSkip)
	}
}

// misfireDeadline 返回 at 在 l（Asia/Shanghai）所在自然日的 deadline 时刻。
func misfireDeadline(at time.Time, deadline civil.TimeOfDay, l *time.Location) time.Time {
	d := at.In(l)
	return time.Date(d.Year(), d.Month(), d.Day(), deadline.Hour, deadline.Minute, deadline.Second, 0, l)
}
