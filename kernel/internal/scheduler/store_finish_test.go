package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestFinishRunTransitions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	running := Run{RunID: "r1", TaskID: "t1", ScheduledForNs: 1, StartedAtNs: i64(10), Status: RunRunning}
	if err := e.s.InsertRun(ctx, running); err != nil {
		t.Fatal(err)
	}
	if err := e.s.FinishRun(ctx, "r1", RunFailed, "boom", 20); err != nil {
		t.Fatal(err)
	}
	got, err := e.s.GetRun(ctx, "r1")
	if err != nil || got.Status != RunFailed || got.Reason != "boom" || *got.StartedAtNs != 10 || *got.FinishedAtNs != 20 {
		t.Fatalf("记录 = %+v %v", got, err)
	}
	// 已结束的记录不会被覆盖。
	if err := e.s.FinishRun(ctx, "r1", RunSucceeded, "", 30); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复 FinishRun = %v，期望 ErrNotFound", err)
	}
	if got2, _ := e.s.GetRun(ctx, "r1"); got2.Status != RunFailed || *got2.FinishedAtNs != 20 || got2.Reason != "boom" {
		t.Fatalf("已结束的记录被改动：%+v", got2)
	}
	// 不存在、非法状态、非法 id、过长 reason。
	if err := e.s.FinishRun(ctx, "nope", RunSucceeded, "", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在 = %v", err)
	}
	if err := e.s.InsertRun(ctx, Run{RunID: "r2", TaskID: "t1", ScheduledForNs: 2, StartedAtNs: i64(1), Status: RunRunning}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		id     string
		status RunStatus
		reason string
	}{
		"skipped":  {"r2", RunSkipped, ""},
		"running":  {"r2", RunRunning, ""},
		"空状态":      {"r2", "", ""},
		"非法id":     {"bad id", RunSucceeded, ""},
		"reason过长": {"r2", RunFailed, strings.Repeat("a", MaxReasonBytes+1)},
	} {
		if err := e.s.FinishRun(ctx, c.id, c.status, c.reason, 5); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s：FinishRun = %v，期望 ErrInvalid", name, err)
		}
	}
	if r, _ := e.s.GetRun(ctx, "r2"); r.Status != RunRunning {
		t.Fatalf("非法调用改动了记录：%+v", r)
	}
}

func TestFailRunning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if rs, err := e.s.FailRunning(ctx, "kernel_restarted", 99); err != nil || len(rs) != 0 {
		t.Fatalf("没有遗留记录：%v %v", rs, err)
	}
	for _, r := range []Run{
		{RunID: "a", TaskID: "t1", ScheduledForNs: 2, StartedAtNs: i64(1), Status: RunRunning},
		{RunID: "b", TaskID: "t2", ScheduledForNs: 1, StartedAtNs: i64(2), Status: RunRunning},
		{RunID: "c", TaskID: "t1", ScheduledForNs: 3, StartedAtNs: i64(3), FinishedAtNs: i64(4), Status: RunSucceeded},
	} {
		if err := e.s.InsertRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := e.s.FailRunning(ctx, "kernel_restarted", 99)
	if err != nil || len(rs) != 2 || rs[0].RunID != "b" || rs[1].RunID != "a" {
		t.Fatalf("返回 = %+v %v（期望按 scheduled_for 升序的 b、a）", rs, err)
	}
	for _, r := range rs {
		if r.Status != RunFailed || r.Reason != "kernel_restarted" || r.FinishedAtNs == nil || *r.FinishedAtNs != 99 || r.StartedAtNs == nil {
			t.Errorf("返回的记录 = %+v", r)
		}
		if db, _ := e.s.GetRun(ctx, r.RunID); db.Status != RunFailed || *db.FinishedAtNs != 99 || db.Reason != "kernel_restarted" {
			t.Errorf("落盘的记录 = %+v", db)
		}
	}
	if c, _ := e.s.GetRun(ctx, "c"); c.Status != RunSucceeded || *c.FinishedAtNs != 4 {
		t.Fatalf("已结束的记录被改动：%+v", c)
	}
	if _, err := e.s.FailRunning(ctx, strings.Repeat("a", MaxReasonBytes+1), 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("过长 reason = %v", err)
	}
	if rs, err := e.s.FailRunning(ctx, "x", 100); err != nil || len(rs) != 0 {
		t.Fatalf("第二次不应再有记录：%v %v", rs, err)
	}
}
