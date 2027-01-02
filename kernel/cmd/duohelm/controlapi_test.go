package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/halt"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

func TestTriggerSummary(t *testing.T) {
	loc, err := scheduler.Location()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		task scheduler.Task
		want string
	}{
		{scheduler.Task{Trigger: scheduler.TradingDayAt{Exchange: "sse", At: civil.TimeOfDay{Hour: 14, Minute: 57}}}, "sse 交易日 14:57 (Asia/Shanghai)"},
		{scheduler.Task{Trigger: scheduler.TradingDayAt{Exchange: "sse", At: civil.TimeOfDay{Hour: 9, Minute: 30, Second: 5}}}, "sse 交易日 09:30:05 (Asia/Shanghai)"},
		{scheduler.Task{Trigger: scheduler.Once{At: time.Date(2026, 12, 31, 10, 0, 0, 0, loc)}}, "一次性 2026-12-31 10:00"},
		{scheduler.Task{Trigger: scheduler.Once{At: time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)}}, "一次性 2026-12-31 10:00"}, // 按交易所时区显示
		{scheduler.Task{}, "未知触发规则"},
	}
	for _, c := range cases {
		if got := triggerSummary(c.task); got != c.want {
			t.Errorf("triggerSummary(%+v) = %q，期望 %q", c.task.Trigger, got, c.want)
		}
	}
}

// next_run_ns：未启用、Next 失败与日历不可用一律留空，不让整个请求失败。
func TestTaskAdapterNextRunNs(t *testing.T) {
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) // 周一，北京时间 17:00
	// 周二是节假日，周三是下一个交易日。
	cal := scheduler.FixedCalendar{"sse": {{Year: 2026, Month: 12, Day: 14}: true, {Year: 2026, Month: 12, Day: 16}: true}}
	a := &taskAdapter{cal: cal, now: func() time.Time { return now }}
	tdAt := scheduler.TradingDayAt{Exchange: "sse", At: civil.TimeOfDay{Hour: 14, Minute: 57}}
	want := time.Date(2026, 12, 16, 6, 57, 0, 0, time.UTC).UnixNano()
	if got := a.nextRunNs(scheduler.Task{Enabled: true, Trigger: tdAt}); got == nil || *got != want {
		t.Errorf("下一次触发应跳过节假日: %v，期望 %d", got, want)
	}
	if got := a.nextRunNs(scheduler.Task{Enabled: false, Trigger: tdAt}); got != nil {
		t.Errorf("未启用的任务应留空: %v", *got)
	}
	past := scheduler.Once{At: now.Add(-time.Hour)}
	if got := a.nextRunNs(scheduler.Task{Enabled: true, Trigger: past}); got != nil {
		t.Errorf("Next 返回错误（一次性任务已过期）应留空: %v", *got)
	}
	// 日历未知：Next 返回带 CalendarErr 的触发，At 不可信，必须留空。
	unknown := &taskAdapter{cal: scheduler.FixedCalendar{}, now: a.now}
	if got := unknown.nextRunNs(scheduler.Task{Enabled: true, Trigger: tdAt}); got != nil {
		t.Errorf("日历不可用时应留空: %v", *got)
	}
}

func TestMapSchedulerErr(t *testing.T) {
	if err := mapSchedulerErr(scheduler.ErrNotFound); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("ErrNotFound 应映射为 api.ErrNotFound: %v", err)
	}
	if err := mapSchedulerErr(scheduler.ErrInvalid); !errors.Is(err, api.ErrInvalidArgument) {
		t.Errorf("ErrInvalid 应映射为 api.ErrInvalidArgument: %v", err)
	}
	other := errors.New("io")
	if err := mapSchedulerErr(other); !errors.Is(err, other) || errors.Is(err, api.ErrNotFound) || errors.Is(err, api.ErrInvalidArgument) {
		t.Errorf("其他错误应原样返回: %v", err)
	}
}

func TestToSourceEvent(t *testing.T) {
	scheduled := time.Date(2026, 12, 14, 14, 57, 0, 0, time.UTC)
	cases := []struct {
		name string
		in   eventbus.Event
		want any
	}{
		{"plugin.state", eventbus.Event{Topic: "plugin.state", Payload: PluginStateEvent{PluginID: "id", PluginDir: "dir", From: supervisor.StateActive, To: supervisor.StateOff, Reason: "r"}},
			api.PluginStateEvent{Name: "dir", PluginID: "id", From: api.PluginActive, To: api.PluginOff, Reason: "r"}},
		{"scheduler.run", eventbus.Event{Topic: "scheduler.run.skipped", Payload: scheduler.RunEvent{TaskID: "t", RunID: "r", Status: scheduler.RunSkipped, Reason: "gate_denied: halted", ScheduledFor: scheduled}},
			api.TaskRunEvent{TaskID: "t", RunID: "r", Status: "skipped", Reason: "gate_denied: halted", ScheduledForNs: scheduled.UnixNano()}},
		{"kernel.halt", eventbus.Event{Topic: "kernel.halt", Payload: halt.State{Halted: true, SinceNs: 5, Reason: "x", ByClient: "cli"}},
			api.HaltState{Halted: true, SinceNs: 5, Reason: "x", ByClient: "cli"}},
		{"未知 Payload 原样透传", eventbus.Event{Topic: "kernel.halt", Payload: 42}, 42},
	}
	for _, c := range cases {
		c.in.TsNs = 9
		got := toSourceEvent(c.in)
		if got.Topic != c.in.Topic || got.TsNs != 9 || got.Payload != c.want {
			t.Errorf("%s: 得到 %+v，期望 Payload %+v", c.name, got, c.want)
		}
	}
}

// 事件订阅适配：只订阅空前缀、转换事件、Close 取消总线订阅并让转换协程退出（没有协程泄漏）。
func TestEventAdapterSubscription(t *testing.T) {
	bus := eventbus.New(eventbus.Options{})
	defer bus.Close()
	a := &eventAdapter{bus: bus}
	sub := a.SubscribeEvents()
	bus.Publish(eventbus.Event{Topic: "kernel.halt", Payload: halt.State{Halted: true, SinceNs: 1, ByClient: "cli"}})
	bus.Publish(eventbus.Event{Topic: "something.else", Payload: "x"}) // 空前缀：不认识的 Topic 也会到达适配器，由 api 忽略
	for _, want := range []string{"kernel.halt", "something.else"} {
		select {
		case ev := <-sub.C():
			if ev.Topic != want {
				t.Fatalf("事件顺序不符: %q，期望 %q", ev.Topic, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("没有收到 %s", want)
		}
	}
	sub.Close()
	sub.Close() // 可重复调用
	if _, ok := <-sub.C(); ok {
		t.Error("Close 之后通道应已关闭")
	}
	bus.Publish(eventbus.Event{Topic: "kernel.halt", Payload: halt.State{}})
}

// 订阅者不读事件时 Close 也不会卡住：转换协程阻塞在向下游发送上，stop 信号让它退出。
func TestEventAdapterCloseUnblocksStalledPump(t *testing.T) {
	bus := eventbus.New(eventbus.Options{})
	defer bus.Close()
	sub := (&eventAdapter{bus: bus}).SubscribeEvents()
	publish := func(n int) {
		for range n {
			bus.Publish(eventbus.Event{Topic: "kernel.halt", Payload: halt.State{}})
		}
	}
	publish(api.EventBufferSize) // 先让下游缓冲被转换协程填满，
	deadline := time.Now().Add(10 * time.Second)
	for len(sub.C()) < api.EventBufferSize {
		if time.Now().After(deadline) {
			t.Fatal("转换协程没有把事件转发到下游缓冲")
		}
		time.Sleep(time.Millisecond)
	}
	publish(api.EventBufferSize + 2) // 再填满总线缓冲：转换协程手里还握着一条而阻塞在下游发送上，多出的被总线丢弃
	done := make(chan struct{})
	go func() { sub.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close 在订阅者不读事件时卡住")
	}
	if sub.Dropped() == 0 {
		t.Error("缓冲区满之后总线应累计丢弃数，并经 Dropped 暴露")
	}
}

func TestAuditAdapterVerifyReportsInvalidChain(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/data")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	log := audit.New(st, nil)
	for range 3 {
		if _, err := log.Append(ctx, audit.Entry{Actor: "kernel", Action: "kernel.start", Payload: map[string]any{"n": 1}}); err != nil {
			t.Fatal(err)
		}
	}
	a := &auditAdapter{log: log}
	v, err := a.VerifyAudit(ctx)
	if err != nil || !v.Valid || v.RecordCount != 3 || v.TailSeq != 3 || len(v.TailHash) != 32 {
		t.Fatalf("完好的链应校验通过: %+v, %v", v, err)
	}
	if err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		// 审计表有防篡改触发器：测试里先拆掉它们，才能构造被篡改的链。
		for _, name := range []string{"audit_log_no_update", "audit_log_no_delete", "audit_log_no_overwrite"} {
			if _, e := tx.ExecContext(ctx, `DROP TRIGGER `+name); e != nil {
				return e
			}
		}
		_, e := tx.ExecContext(ctx, `UPDATE audit_log SET actor = 'tampered' WHERE seq = 2`)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	v, err = a.VerifyAudit(ctx)
	if err != nil {
		t.Fatalf("链校验不通过是正常结果，不应返回错误: %v", err)
	}
	if v.Valid || v.FailedSeq != 2 || v.Reason == "" {
		t.Fatalf("被篡改的链应报告 seq 2 出错: %+v", v)
	}
	recs, err := a.ListAudit(ctx, 0, 10, false)
	if err != nil || len(recs) != 3 || recs[0].Seq != 1 {
		t.Fatalf("ListAudit = %v, %v", recs, err)
	}
	if err := a.Record(ctx, "user", "plugin.stop", map[string]any{"name": "x"}); err != nil {
		t.Fatalf("Record: %v", err)
	}
}

func TestHaltAdapterMapsInvalidArgument(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/data")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctl, err := halt.Open(ctx, st, audit.New(st, nil), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := &haltAdapter{ctl: ctl}
	if _, err := a.Halt(ctx, "user", "cli", "含控制字符\n"); !errors.Is(err, api.ErrInvalidArgument) {
		t.Errorf("reason 含控制字符应映射为 api.ErrInvalidArgument: %v", err)
	}
	s, err := a.Halt(ctx, "user", "cli", "ok")
	if err != nil || !s.Halted || s.ByClient != "cli" || a.HaltState() != s {
		t.Errorf("Halt = %+v, %v", s, err)
	}
	if s, err = a.Resume(ctx, "user", "cli", ""); err != nil || s.Halted {
		t.Errorf("Resume = %+v, %v", s, err)
	}
}

// api.WithAuditMeta 注入的元数据经 haltAdapter 进入 kernel.halt / kernel.resume 审计（halt 不能导入 api，由适配器转换）；
// 与控制器自己给出的 client、reason 同名的键被丢弃；没有元数据时 payload 仍只有 client 与 reason。
func TestHaltAdapterForwardsAuditMeta(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/data")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	log := audit.New(st, nil)
	ctl, err := halt.Open(ctx, st, log, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := &haltAdapter{ctl: ctl}
	mctx := api.WithAuditMeta(ctx, map[string]any{"device_id": "dev-1", "role": "readonly", "client": "伪造", "reason": "伪造"})
	if _, err := a.Halt(mctx, "user", "web", "手机急停"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Resume(ctx, "user", "cli", ""); err != nil { // 没有元数据
		t.Fatal(err)
	}
	recs, err := log.List(ctx, 0, 10, false)
	if err != nil || len(recs) != 2 {
		t.Fatalf("List = %v, %v", recs, err)
	}
	if got, want := string(recs[0].Payload), `{"client":"web","device_id":"dev-1","reason":"手机急停","role":"readonly"}`; got != want {
		t.Errorf("kernel.halt payload = %s，期望 %s", got, want)
	}
	if got, want := string(recs[1].Payload), `{"client":"cli","reason":""}`; got != want {
		t.Errorf("kernel.resume payload = %s，期望 %s", got, want)
	}
}

func TestPluginAdapterNotFoundAndMapping(t *testing.T) {
	a := &pluginAdapter{mgr: supervisor.NewManager(), disabled: newDisabledList(nil, []string{"x"})}
	ctx := context.Background()
	if _, err := a.Plugin("nope"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("Plugin: %v", err)
	}
	for name, f := range map[string]func(context.Context, string) error{"Start": a.Start, "Stop": a.Stop, "Pause": a.Pause} {
		if err := f(ctx, "nope"); !errors.Is(err, api.ErrNotFound) {
			t.Errorf("%s 对不存在的插件应返回 api.ErrNotFound: %v", name, err)
		}
	}
	if c := a.PluginCounts(); c != (api.PluginCounts{}) {
		t.Errorf("空 Manager 的计数应全为 0: %+v", c)
	}
	info := toPluginInfo("p", supervisor.Status{State: supervisor.StatePaused, AutoPaused: true, ConsecutiveFailures: 3, Launches: 4, InBackoff: true, PluginID: "id", Reason: "r"}, true)
	if info.Name != "p" || info.State != api.PluginPaused || !info.AutoPaused || info.ConsecutiveFailures != 3 || info.Launches != 4 || !info.InBackoff || !info.Disabled || info.PluginID != "id" || info.Reason != "r" {
		t.Errorf("toPluginInfo = %+v", info)
	}
}
