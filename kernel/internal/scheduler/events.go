package scheduler

import (
	"strings"
	"time"
	"unicode/utf8"
)

// 运行记录每次状态变化经事件总线发布的 Topic。事件在对应的 sched_run 写入提交之后发布，且不保证送达
// （总线缓冲区满时丢弃，见 eventbus 包注释）：需要可靠的结果请读 sched_run。
const (
	// TopicRunStarted 在 running 记录写入后发布。
	TopicRunStarted = "scheduler.run.started"
	// TopicRunFinished 在 succeeded / failed 写入后发布（含启动时把遗留 running 改为 failed / kernel_restarted）。
	TopicRunFinished = "scheduler.run.finished"
	// TopicRunSkipped 在 skipped 记录写入后发布。
	TopicRunSkipped = "scheduler.run.skipped"
	// TopicRunMissed 在 missed 记录写入后发布。
	TopicRunMissed = "scheduler.run.missed"
)

// 运行记录 reason 的取值（skipped / missed / failed 的原因）。handler 返回的错误文本会原样（截断后）成为 failed 的 reason，
// 不在此列。
const (
	ReasonCalendarUnavailable  = "calendar_unavailable"
	ReasonPreviousStillRunning = "previous_still_running"
	ReasonTaskDisabled         = "task_disabled"
	ReasonHandlerNotRegistered = "handler_not_registered"
	// ReasonGateDenied 是放行检查拒绝的 reason 前缀；Gate 给出了原因时形如 "gate_denied: <原因>"。
	ReasonGateDenied = "gate_denied"
	// ReasonKernelRestarted 是启动时被改为 failed 的遗留 running 记录的 reason。
	ReasonKernelRestarted = "kernel_restarted"
	// ReasonMisfireSkip 是 MisfireSkip 策略下错过触发的 missed reason。
	ReasonMisfireSkip = "misfire_skip"
	// ReasonMisfireDeadlinePassed 是 MisfireRunUntil 策略下恢复时已过截止时刻的 missed reason。
	ReasonMisfireDeadlinePassed = "misfire_deadline_passed"
	// ReasonHandlerTimeout 是 handler 超时的 failed reason 前缀。
	ReasonHandlerTimeout = "handler_timeout"
	// ReasonHandlerPanic 是 handler panic 的 failed reason 前缀。
	ReasonHandlerPanic = "handler_panic"
)

// RunEvent 是上述 Topic 的 Payload（按值发布，发布后不再修改）。
type RunEvent struct {
	TaskID string
	// RunID 在 skipped / missed 事件里也有值：每条运行记录都有 run_id。
	RunID  string
	Status RunStatus
	Reason string
	// ScheduledFor 是本次触发本应发生的时刻（Asia/Shanghai）。
	ScheduledFor time.Time
}

// truncateReason 把 s 规整为合法 UTF-8 并按 rune 边界截断到不超过 [MaxReasonBytes] 字节
// （按字节硬截断会把多字节字符切成非法 UTF-8）。
func truncateReason(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= MaxReasonBytes {
		return s
	}
	cut := MaxReasonBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
