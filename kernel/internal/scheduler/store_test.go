package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// fakeClock 是可手动推进的假时钟（并发安全）。它同时实现 audit.Clock 与 scheduler.Clock：
// 定时器见 engine_helpers_test.go，Advance 会让到点的定时器触发。
type fakeClock struct {
	mu      sync.Mutex
	t       time.Time
	timers  []*fakeTimer
	changed chan struct{} // 定时器集合变化时关闭并重建；WaitTimerAt 等据此阻塞而不是轮询
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	c.fireDueLocked()
}

const baseNs = 1_700_000_000_000_000_000

type env struct {
	st  *store.Store
	log *audit.Log
	s   *Store
	clk *fakeClock
}

// newEnv 在零污染沙箱里用真实迁移集（含 0010_audit.sql 与 0030_scheduler.sql）打开 Store。
func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	st, err := store.Open(context.Background(), filepath.Join(sb.DataHome, "duohelm"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	clk := &fakeClock{t: time.Unix(0, baseNs).UTC()}
	log := audit.New(st, clk)
	return &env{st: st, log: log, s: NewStore(st, log, clk), clk: clk}
}

func (e *env) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("写入 %q: %v", query, err)
	}
}

func (e *env) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("COUNT %s: %v", table, err)
	}
	return n
}

func (e *env) mustVerify(t *testing.T, wantRecords int64) {
	t.Helper()
	res, err := e.log.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Records != wantRecords {
		t.Fatalf("审计记录数 = %d，want %d", res.Records, wantRecords)
	}
}

// auditRows 返回全部审计的 (action, actor, payload 原始字节)，按 seq。
func (e *env) auditRows(t *testing.T) []auditRow {
	t.Helper()
	rows, err := e.st.DB().Query(`SELECT action, actor, payload FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.action, &r.actor, &r.payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

type auditRow struct {
	action, actor string
	payload       []byte
}

// 在 audit_log 上建一个会让任何 INSERT 失败的触发器，用来注入“审计写入失败”。
const failAuditTrigger = `CREATE TRIGGER fail_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`

func i64(v int64) *int64 { return &v }

func mustUpsert(t *testing.T, e *env, task Task) {
	t.Helper()
	if err := e.s.Upsert(context.Background(), task); err != nil {
		t.Fatalf("Upsert(%+v): %v", task, err)
	}
}

func sampleTasks() []Task {
	return []Task{
		{ID: "a-open", Handler: "h.open", Enabled: true, Trigger: TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)}, Misfire: MisfireSkip{}},
		{ID: "b-close", Handler: "h.close", Enabled: false, Trigger: TradingDayAt{Exchange: "XSHE", At: tod(15, 0, 0)}, Misfire: MisfireRunUntil{Deadline: tod(15, 30, 0)}},
		{ID: "c-once", Handler: "h.once", Enabled: true, Trigger: Once{At: time.Date(2026, 12, 7, 1, 30, 0, 123_456_789, time.UTC)}, Misfire: MisfireRunUntil{Deadline: tod(12, 0, 0)}},
	}
}

func TestTaskCRUDRoundTrip(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if got, err := e.s.List(ctx); err != nil || len(got) != 0 || got == nil {
		t.Fatalf("空库 List = %v, %v，期望非 nil 的空切片", got, err)
	}
	if _, err := e.s.Get(ctx, "a-open"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get 不存在: %v，期望 ErrNotFound", err)
	}
	// 乱序写入，List 按 ID 排序。
	tasks := sampleTasks()
	for _, i := range []int{2, 0, 1} {
		mustUpsert(t, e, tasks[i])
	}
	for _, want := range tasks {
		got, err := e.s.Get(ctx, want.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", want.ID, err)
		}
		assertTaskEqual(t, got, want)
	}
	list, err := e.s.List(ctx)
	if err != nil || len(list) != len(tasks) {
		t.Fatalf("List = %v, %v", list, err)
	}
	for i := range tasks {
		assertTaskEqual(t, list[i], tasks[i])
	}

	// 覆盖：换触发器与补偿策略、禁用。
	changed := tasks[0]
	changed.Enabled = false
	changed.Handler = "h.other"
	changed.Trigger = Once{At: time.Date(2026, 12, 8, 6, 0, 0, 0, time.FixedZone("x", 3600))}
	changed.Misfire = MisfireRunUntil{Deadline: tod(23, 59, 59)}
	mustUpsert(t, e, changed)
	got, err := e.s.Get(ctx, changed.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertTaskEqual(t, got, changed)
	if n := e.count(t, "sched_task"); n != 3 {
		t.Fatalf("覆盖不应新增行：sched_task 有 %d 行", n)
	}

	// 删除：Get 回到 ErrNotFound，其余任务不受影响。
	if err := e.s.Delete(ctx, "a-open"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Get(ctx, "a-open"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后 Get: %v", err)
	}
	if n := e.count(t, "sched_task"); n != 2 {
		t.Fatalf("sched_task 有 %d 行，期望 2", n)
	}
	e.mustVerify(t, 5) // 3 次新建 + 1 次覆盖 + 1 次删除
}

// assertTaskEqual 比较任务；Once.At 按时刻（Equal）比较，因为持久化统一换算为 UTC。
func assertTaskEqual(t *testing.T, got, want Task) {
	t.Helper()
	gOnce, gIsOnce := got.Trigger.(Once)
	wOnce, wIsOnce := want.Trigger.(Once)
	if gIsOnce != wIsOnce {
		t.Fatalf("触发器类型不同: got %T want %T", got.Trigger, want.Trigger)
	}
	if wIsOnce {
		if !gOnce.At.Equal(wOnce.At) {
			t.Fatalf("Once.At = %v，want %v", gOnce.At, wOnce.At)
		}
		got.Trigger, want.Trigger = nil, nil
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("任务不一致:\n got %+v\nwant %+v", got, want)
	}
}

func TestUpsertUpdatedAtFromClock(t *testing.T) {
	e := newEnv(t)
	task := sampleTasks()[0]
	mustUpsert(t, e, task)
	e.clk.Advance(5 * time.Second)
	mustUpsert(t, e, task)
	var ns int64
	if err := e.st.DB().QueryRow(`SELECT updated_at_ns FROM sched_task WHERE id = ?`, task.ID).Scan(&ns); err != nil {
		t.Fatal(err)
	}
	if ns != baseNs+int64(5*time.Second) {
		t.Fatalf("updated_at_ns = %d，期望 %d", ns, baseNs+int64(5*time.Second))
	}
}

// 非法规格被拒绝：既不写 sched_task 也不写审计。这些用例都能被正常编码，所以只有 Task.Validate 能拦住它们
// （不会因为编码失败而“碰巧”通过）。
func TestUpsertRejectsInvalidTask(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	good := sampleTasks()[0]
	mustUpsert(t, e, good) // 库里已有一行，验证拒绝时它不被改动
	baseTasks, baseAudit := e.count(t, "sched_task"), e.count(t, "audit_log")

	with := func(f func(*Task)) Task {
		task := good
		f(&task)
		return task
	}
	cases := map[string]Task{
		"ID 含空格":         with(func(t *Task) { t.ID = "a b" }),
		"空 Handler":      with(func(t *Task) { t.Handler = "" }),
		"时刻 24:00:00":    with(func(t *Task) { t.Trigger = TradingDayAt{Exchange: "XSHG", At: tod(24, 0, 0)} }),
		"空 Exchange":     with(func(t *Task) { t.Trigger = TradingDayAt{At: tod(9, 30, 0)} }),
		"Deadline 等于 At": with(func(t *Task) { t.Misfire = MisfireRunUntil{Deadline: tod(9, 30, 0)} }),
		"Deadline 早于 At": with(func(t *Task) { t.Misfire = MisfireRunUntil{Deadline: tod(9, 0, 0)} }),
		"Once 零值":        with(func(t *Task) { t.Trigger = Once{} }),
		"Once 同日 Deadline 不晚于": with(func(t *Task) {
			t.Trigger = Once{At: time.Date(2026, 12, 7, 1, 30, 0, 0, time.UTC)}
			t.Misfire = MisfireRunUntil{Deadline: tod(9, 30, 0)}
		}),
	}
	for name, task := range cases {
		if err := task.Validate(); err == nil {
			t.Fatalf("%s: 测试前提不成立：Task.Validate 应拒绝", name)
		}
		if _, err := encodeSpec(task); err != nil && (task.Trigger != nil && task.Misfire != nil) {
			// 这些用例的编码本身应当成功，保证拒绝来自 Validate。
			t.Fatalf("%s: 测试前提不成立：编码不应失败: %v", name, err)
		}
		err := e.s.Upsert(ctx, task)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Upsert 错误 = %v，期望 ErrInvalid", name, err)
		}
	}
	// 指针触发器、nil 触发器等也被拒绝。
	for name, task := range map[string]Task{
		"nil Trigger": with(func(t *Task) { t.Trigger = nil }),
		"nil Misfire": with(func(t *Task) { t.Misfire = nil }),
		"指针 Trigger":  with(func(t *Task) { t.Trigger = &TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)} }),
		"指针 Misfire":  with(func(t *Task) { t.Misfire = &MisfireSkip{} }),
		"Once 年份超出 RFC": with(func(t *Task) {
			t.Trigger = Once{At: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
			t.Misfire = MisfireSkip{}
		}),
	} {
		if err := e.s.Upsert(ctx, task); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Upsert = %v，期望 ErrInvalid", name, err)
		}
	}
	if n := e.count(t, "sched_task"); n != baseTasks {
		t.Errorf("sched_task 行数 %d → %d，拒绝时不得写库", baseTasks, n)
	}
	if n := e.count(t, "audit_log"); n != baseAudit {
		t.Errorf("audit_log 行数 %d → %d，拒绝时不得写审计", baseAudit, n)
	}
	got, err := e.s.Get(ctx, good.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertTaskEqual(t, got, good)
	e.mustVerify(t, int64(baseAudit))
}

func TestIDValidationOnGetAndDelete(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, id := range []string{"", "a b", ".a", strings.Repeat("a", 129)} {
		if _, err := e.s.Get(ctx, id); !errors.Is(err, ErrInvalid) {
			t.Errorf("Get(%q) = %v，期望 ErrInvalid", id, err)
		}
		if err := e.s.Delete(ctx, id); !errors.Is(err, ErrInvalid) {
			t.Errorf("Delete(%q) = %v，期望 ErrInvalid", id, err)
		}
	}
	if n := e.count(t, "audit_log"); n != 0 {
		t.Fatalf("非法 ID 不得写审计，audit_log 有 %d 行", n)
	}
}

func TestDeleteMissingWritesNoAudit(t *testing.T) {
	e := newEnv(t)
	if err := e.s.Delete(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete 不存在 = %v，期望 ErrNotFound", err)
	}
	if n := e.count(t, "audit_log"); n != 0 {
		t.Fatalf("删除不存在的任务不得写审计，audit_log 有 %d 行", n)
	}
}

func TestAuditRecords(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := sampleTasks()[2] // 带纳秒小数的 Once
	mustUpsert(t, e, task)
	e.clk.Advance(time.Second)
	disabled := task
	disabled.Enabled = false
	mustUpsert(t, e, disabled)
	if err := e.s.Delete(ctx, task.ID); err != nil {
		t.Fatal(err)
	}

	rows := e.auditRows(t)
	if len(rows) != 3 {
		t.Fatalf("审计 %d 条，期望 3", len(rows))
	}
	// 审计会规范化 payload（键按字典序排列），所以与存储的规格字节顺序不同。
	wantSpec := `{"handler":"h.once","misfire":{"deadline":{"hour":12,"minute":0,"second":0},"type":"run_until"},"trigger":{"once_at":"2026-12-07T01:30:00.123456789Z","type":"once"},"v":1}`
	want := []struct {
		action  string
		payload string
	}{
		{ActionUpsert, `{"created":true,"enabled":true,"spec":` + wantSpec + `,"task_id":"c-once"}`},
		{ActionUpsert, `{"created":false,"enabled":false,"spec":` + wantSpec + `,"task_id":"c-once"}`},
		{ActionDelete, `{"enabled":false,"spec":` + wantSpec + `,"task_id":"c-once"}`},
	}
	for i, w := range want {
		if rows[i].action != w.action || rows[i].actor != "kernel" {
			t.Errorf("审计 #%d = (%s, %s)，期望 (%s, kernel)", i, rows[i].action, rows[i].actor, w.action)
		}
		if !bytes.Equal(rows[i].payload, []byte(w.payload)) {
			t.Errorf("审计 #%d payload:\n got %s\nwant %s", i, rows[i].payload, w.payload)
		}
	}
	// 启停必须体现在审计里（enabled 不能只存在于列中）。
	e.mustVerify(t, 3)
}

// 审计写入失败 → 任务变更整体回滚（新建、覆盖、删除三条路径）。
func TestAuditFailureRollsBackTaskWrites(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	existing := sampleTasks()[0]
	mustUpsert(t, e, existing)
	e.exec(t, failAuditTrigger)

	fresh := sampleTasks()[1]
	if err := e.s.Upsert(ctx, fresh); err == nil || !strings.Contains(err.Error(), "injected audit failure") {
		t.Fatalf("新建: 期望审计失败的错误，得到 %v", err)
	}
	if _, err := e.s.Get(ctx, fresh.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("审计失败后新建的任务不应落库: %v", err)
	}

	changed := existing
	changed.Enabled = false
	changed.Handler = "h.changed"
	if err := e.s.Upsert(ctx, changed); err == nil {
		t.Fatal("覆盖: 期望审计失败")
	}
	got, err := e.s.Get(ctx, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertTaskEqual(t, got, existing)

	if err := e.s.Delete(ctx, existing.ID); err == nil {
		t.Fatal("删除: 期望审计失败")
	}
	got, err = e.s.Get(ctx, existing.ID)
	if err != nil {
		t.Fatalf("审计失败后被删任务应仍在库里: %v", err)
	}
	assertTaskEqual(t, got, existing)

	e.exec(t, `DROP TRIGGER fail_audit`)
	e.mustVerify(t, 1) // 只有最初那一条
}

// 任务写入失败 → 不留下审计记录（也不破坏链）。
func TestTaskWriteFailureLeavesNoAudit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.exec(t, `CREATE TRIGGER fail_task BEFORE INSERT ON sched_task BEGIN SELECT RAISE(ABORT, 'injected task failure'); END`)
	if err := e.s.Upsert(ctx, sampleTasks()[0]); err == nil || !strings.Contains(err.Error(), "injected task failure") {
		t.Fatalf("期望任务写入失败的错误，得到 %v", err)
	}
	if n := e.count(t, "audit_log"); n != 0 {
		t.Fatalf("任务写入失败后 audit_log 有 %d 行", n)
	}
	e.exec(t, `DROP TRIGGER fail_task`)
	mustUpsert(t, e, sampleTasks()[0])
	e.exec(t, `CREATE TRIGGER fail_task_del BEFORE DELETE ON sched_task BEGIN SELECT RAISE(ABORT, 'injected delete failure'); END`)
	if err := e.s.Delete(ctx, "a-open"); err == nil {
		t.Fatal("期望删除失败")
	}
	if n := e.count(t, "audit_log"); n != 1 {
		t.Fatalf("删除失败后 audit_log 有 %d 行，期望只有新建的 1 行", n)
	}
	e.mustVerify(t, 1)
}

// 库里的规格损坏 / 不合法：Get 与 List 报错而不是当作“不存在”或跳过。
func TestCorruptRowsFailClosed(t *testing.T) {
	good := `{"v":1,"handler":"h","trigger":{"type":"trading_day_at","exchange":"XSHG","at":{"hour":9,"minute":30,"second":0}},"misfire":{"type":"skip"}}`
	cases := map[string]string{
		"不是 JSON":              `nope`,
		"空":                    ``,
		"未知字段":                 strings.Replace(good, `"v":1`, `"v":1,"extra":1`, 1),
		"版本不符":                 strings.Replace(good, `"v":1`, `"v":2`, 1),
		"缺版本":                  strings.Replace(good, `"v":1,`, ``, 1),
		"尾部多余内容":               good + ` {}`,
		"未知触发器":                strings.Replace(good, `trading_day_at`, `weekly`, 1),
		"未知补偿":                 strings.Replace(good, `"skip"`, `"retry"`, 1),
		"触发器字段混用":              strings.Replace(good, `"exchange":"XSHG",`, `"exchange":"XSHG","once_at":"2026-12-07T01:30:00Z",`, 1),
		"skip 带 deadline":      strings.Replace(good, `{"type":"skip"}`, `{"type":"skip","deadline":{"hour":10,"minute":0,"second":0}}`, 1),
		"时刻越界":                 strings.Replace(good, `"hour":9`, `"hour":25`, 1),
		"Handler 非法":           strings.Replace(good, `"handler":"h"`, `"handler":"a b"`, 1),
		"once_at 非法":           `{"v":1,"handler":"h","trigger":{"type":"once","once_at":"yesterday"},"misfire":{"type":"skip"}}`,
		"类型错误":                 strings.Replace(good, `"hour":9`, `"hour":"9"`, 1),
		"at 缺 second":          strings.Replace(good, `,"second":0`, ``, 1),
		"at 缺 hour":            strings.Replace(good, `"hour":9,`, ``, 1),
		"at 为空对象":              strings.Replace(good, `{"hour":9,"minute":30,"second":0}`, `{}`, 1),
		"at 字段为 null":          strings.Replace(good, `"minute":30`, `"minute":null`, 1),
		"deadline 缺 minute":    strings.Replace(good, `{"type":"skip"}`, `{"type":"run_until","deadline":{"hour":10,"second":0}}`, 1),
		"run_until 缺 deadline": strings.Replace(good, `{"type":"skip"}`, `{"type":"run_until"}`, 1),
		"键名大小写变体":              strings.Replace(good, `"hour":9`, `"HOUR":9`, 1),
		"重复键（取最后一个）":           strings.Replace(good, `"hour":9`, `"hour":10,"hour":9`, 1),
		"多余空白":                 strings.Replace(good, `"v":1,`, `"v": 1,`, 1),
		"键序不同":                 strings.Replace(good, `"hour":9,"minute":30`, `"minute":30,"hour":9`, 1),
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			mustUpsert(t, e, sampleTasks()[0])
			e.exec(t, `INSERT INTO sched_task (id, spec, enabled, updated_at_ns) VALUES ('bad', ?, 1, 1)`, []byte(spec))
			if _, err := e.s.Get(ctx, "bad"); err == nil || errors.Is(err, ErrNotFound) {
				t.Errorf("Get 损坏行 = %v，期望非 ErrNotFound 的错误", err)
			}
			if got, err := e.s.List(ctx); err == nil || !strings.Contains(err.Error(), `"bad"`) {
				t.Errorf("List 应整体失败并指出损坏的任务，得到 %v, %v", got, err)
			}
			// 好行仍可单独读取。
			if _, err := e.s.Get(ctx, "a-open"); err != nil {
				t.Errorf("好行读取失败: %v", err)
			}
			// Ensure 读不出旧行时报错，不覆盖、不写审计。
			fixed := sampleTasks()[0]
			fixed.ID = "bad"
			audits := e.count(t, "audit_log")
			if err := e.s.Ensure(ctx, fixed); err == nil || !strings.Contains(err.Error(), `"bad"`) {
				t.Errorf("Ensure 损坏行 = %v，期望指出损坏任务的错误", err)
			}
			if got, _, _ := e.taskRow(t, "bad"); !bytes.Equal(got, []byte(spec)) {
				t.Errorf("Ensure 改动了损坏行: %s", got)
			}
			if n := e.count(t, "audit_log"); n != audits {
				t.Errorf("Ensure 损坏行写了审计: %d → %d", audits, n)
			}
			// 损坏的任务仍可删除：不是 JSON 的规格在审计里记 spec_corrupt，是 JSON 但不合法的规格原样记录。
			if err := e.s.Delete(ctx, "bad"); err != nil {
				t.Fatalf("Delete 损坏行: %v", err)
			}
			rows := e.auditRows(t)
			last := rows[len(rows)-1]
			if last.action != ActionDelete {
				t.Fatalf("最后一条审计 = %s", last.action)
			}
			hasCorrupt := strings.Contains(string(last.payload), `"spec_corrupt":true`)
			hasSpec := strings.Contains(string(last.payload), `"spec":`)
			if json.Valid([]byte(spec)) != hasSpec || hasCorrupt == hasSpec {
				t.Errorf("删除损坏行的审计 payload = %s", last.payload)
			}
			e.mustVerify(t, 2)
		})
	}
}

// good 规格本身必须能被读取，否则上面的损坏用例没有意义。
func TestGoodSpecFixtureDecodes(t *testing.T) {
	testsandbox.New(t)
	good := `{"v":1,"handler":"h","trigger":{"type":"trading_day_at","exchange":"XSHG","at":{"hour":9,"minute":30,"second":0}},"misfire":{"type":"skip"}}`
	got, err := decodeSpec("x", true, []byte(good))
	if err != nil {
		t.Fatal(err)
	}
	assertTaskEqual(t, got, Task{ID: "x", Handler: "h", Enabled: true, Trigger: TradingDayAt{Exchange: "XSHG", At: tod(9, 30, 0)}, Misfire: MisfireSkip{}})
}

func TestSchemaConstraints(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// enabled 只能是 0 / 1。
	if err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sched_task (id, spec, enabled, updated_at_ns) VALUES ('x', '{}', 2, 1)`)
		return err
	}); err == nil {
		t.Error("enabled = 2 应被 CHECK 拒绝")
	}
	// status 只能是五个已知值。
	if err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sched_run (run_id, task_id, scheduled_for_ns, status) VALUES ('r', 't', 1, 'bogus')`)
		return err
	}); err == nil {
		t.Error("未知 status 应被 CHECK 拒绝")
	}
	// reason 默认空串。
	e.exec(t, `INSERT INTO sched_run (run_id, task_id, scheduled_for_ns, status) VALUES ('r', 't', 1, 'missed')`)
	var reason string
	if err := e.st.DB().QueryRow(`SELECT reason FROM sched_run WHERE run_id = 'r'`).Scan(&reason); err != nil || reason != "" {
		t.Errorf("reason 默认值 = %q, %v", reason, err)
	}
}

const (
	run1 = "0123456789abcdef0123456789abcdef"
	run2 = "fedcba9876543210fedcba9876543210"
	run3 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func TestRunInsertAndRead(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if got, err := e.s.ListRuns(ctx, "t1"); err != nil || len(got) != 0 || got == nil {
		t.Fatalf("空库 ListRuns = %v, %v", got, err)
	}
	if _, err := e.s.GetRun(ctx, run1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRun 不存在: %v", err)
	}
	// 与 Get / Delete 同一口径：非法标识符是 ErrInvalid，不是“不存在”或空列表。
	if _, err := e.s.GetRun(ctx, "a b"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("GetRun 非法 run_id: %v", err)
	}
	if _, err := e.s.FindRun(ctx, "a b", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("FindRun 非法 task_id: %v", err)
	}
	if got, err := e.s.ListRuns(ctx, "a b"); !errors.Is(err, ErrInvalid) || got != nil {
		t.Fatalf("ListRuns 非法 task_id: %v, %v", got, err)
	}
	if _, err := e.s.FindRun(ctx, "t1", 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindRun 不存在: %v", err)
	}
	runs := []Run{
		{RunID: run2, TaskID: "t1", ScheduledForNs: 200, StartedAtNs: i64(201), Status: RunRunning},
		{RunID: run1, TaskID: "t1", ScheduledForNs: 100, StartedAtNs: i64(101), FinishedAtNs: i64(150), Status: RunSucceeded},
		{RunID: run3, TaskID: "t1", ScheduledForNs: 300, FinishedAtNs: i64(300), Status: RunSkipped, Reason: "calendar_unavailable"},
		{RunID: "r4", TaskID: "t2", ScheduledForNs: 100, StartedAtNs: i64(100), FinishedAtNs: i64(110), Status: RunFailed, Reason: "boom"},
		{RunID: "r5", TaskID: "t2", ScheduledForNs: 200, FinishedAtNs: i64(250), Status: RunMissed},
	}
	for _, r := range runs {
		if err := e.s.InsertRun(ctx, r); err != nil {
			t.Fatalf("InsertRun(%+v): %v", r, err)
		}
	}
	for _, want := range runs {
		got, err := e.s.GetRun(ctx, want.RunID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("GetRun(%s) = %+v, %v，want %+v", want.RunID, got, err, want)
		}
		got, err = e.s.FindRun(ctx, want.TaskID, want.ScheduledForNs)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("FindRun(%s, %d) = %+v, %v，want %+v", want.TaskID, want.ScheduledForNs, got, err, want)
		}
	}
	// 同一 scheduled_for_ns 对不同任务互不影响（r4 与 run1 都是 100）；ListRuns 按触发时刻升序且只含该任务。
	got, err := e.s.ListRuns(ctx, "t1")
	if err != nil || len(got) != 3 || got[0].RunID != run1 || got[1].RunID != run2 || got[2].RunID != run3 {
		t.Fatalf("ListRuns(t1) = %+v, %v", got, err)
	}
	// 运行记录写入不产生审计，也不依赖任务存在。
	if n := e.count(t, "audit_log"); n != 0 {
		t.Fatalf("运行记录不应写审计，audit_log 有 %d 行", n)
	}
}

func TestRunUniqueTriggerAndErrors(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := Run{RunID: run1, TaskID: "t1", ScheduledForNs: 100, StartedAtNs: i64(101), Status: RunRunning}
	if err := e.s.InsertRun(ctx, first); err != nil {
		t.Fatal(err)
	}
	// 同一 (task_id, scheduled_for_ns)，不同 run_id：ErrRunExists，原记录不变。
	dup := Run{RunID: run2, TaskID: "t1", ScheduledForNs: 100, FinishedAtNs: i64(100), Status: RunSkipped, Reason: "previous_still_running"}
	if err := e.s.InsertRun(ctx, dup); !errors.Is(err, ErrRunExists) {
		t.Fatalf("重复触发 = %v，期望 ErrRunExists", err)
	}
	got, err := e.s.FindRun(ctx, "t1", 100)
	if err != nil || !reflect.DeepEqual(got, first) {
		t.Fatalf("原记录被改动: %+v, %v", got, err)
	}
	if _, err := e.s.GetRun(ctx, run2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("被拒绝的记录不应落库: %v", err)
	}
	// 同一 run_id，不同触发时刻：不是 ErrRunExists，而是真实的写入错误（不能被当成“已记录”而吞掉）。
	pk := Run{RunID: run1, TaskID: "t1", ScheduledForNs: 999, FinishedAtNs: i64(999), Status: RunMissed}
	if err := e.s.InsertRun(ctx, pk); err == nil || errors.Is(err, ErrRunExists) || errors.Is(err, ErrInvalid) {
		t.Fatalf("run_id 主键冲突 = %v，期望底层写入错误", err)
	}
	if n := e.count(t, "sched_run"); n != 1 {
		t.Fatalf("sched_run 有 %d 行，期望 1", n)
	}
}

// 并发抢同一次触发：恰好一个成功，其余得到 ErrRunExists。
func TestRunUniqueUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := strings.Repeat(string(rune('a'+i)), 32)
			errs[i] = e.s.InsertRun(ctx, Run{RunID: id, TaskID: "t1", ScheduledForNs: 7, StartedAtNs: i64(8), Status: RunRunning})
		}()
	}
	wg.Wait()
	ok, exists := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrRunExists):
			exists++
		default:
			t.Errorf("意外错误: %v", err)
		}
	}
	if ok != 1 || exists != n-1 {
		t.Fatalf("成功 %d、ErrRunExists %d，期望 1 与 %d", ok, exists, n-1)
	}
	if c := e.count(t, "sched_run"); c != 1 {
		t.Fatalf("sched_run 有 %d 行", c)
	}
}

func TestInsertRunRejectsInvalid(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ok := Run{RunID: run1, TaskID: "t1", ScheduledForNs: 1, StartedAtNs: i64(2), Status: RunRunning}
	if err := ok.validate(); err != nil {
		t.Fatalf("基准运行记录应合法: %v", err)
	}
	with := func(f func(*Run)) Run {
		r := ok
		f(&r)
		return r
	}
	cases := map[string]Run{
		"空 RunID":               with(func(r *Run) { r.RunID = "" }),
		"RunID 含空格":             with(func(r *Run) { r.RunID = "a b" }),
		"空 TaskID":              with(func(r *Run) { r.TaskID = "" }),
		"未知状态":                  with(func(r *Run) { r.Status = "bogus" }),
		"空状态":                   with(func(r *Run) { r.Status = "" }),
		"running 没有 started":    with(func(r *Run) { r.StartedAtNs = nil }),
		"running 已有 finished":   with(func(r *Run) { r.FinishedAtNs = i64(3) }),
		"succeeded 没有 finished": with(func(r *Run) { r.Status = RunSucceeded }),
		"failed 没有 started":     with(func(r *Run) { r.Status = RunFailed; r.StartedAtNs = nil; r.FinishedAtNs = i64(3) }),
		"skipped 有 started":     with(func(r *Run) { r.Status = RunSkipped; r.FinishedAtNs = i64(3) }),
		"missed 没有 finished":    with(func(r *Run) { r.Status = RunMissed; r.StartedAtNs = nil }),
		"reason 超过 1 KiB":       with(func(r *Run) { r.Reason = strings.Repeat("x", MaxReasonBytes+1) }),
	}
	for name, r := range cases {
		if err := e.s.InsertRun(ctx, r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: InsertRun = %v，期望 ErrInvalid", name, err)
		}
	}
	if n := e.count(t, "sched_run"); n != 0 {
		t.Errorf("非法记录不得落库，sched_run 有 %d 行", n)
	}
	// 恰好 1 KiB 的 reason 合法。
	r := Run{RunID: run1, TaskID: "t1", ScheduledForNs: 1, StartedAtNs: i64(2), FinishedAtNs: i64(3), Status: RunFailed, Reason: strings.Repeat("x", MaxReasonBytes)}
	if err := e.s.InsertRun(ctx, r); err != nil {
		t.Errorf("1 KiB reason: %v", err)
	}
}

// 删除任务保留历史运行记录；再次创建同 ID 的任务不会清掉它们。
func TestDeleteKeepsRunHistory(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := sampleTasks()[0]
	mustUpsert(t, e, task)
	r := Run{RunID: run1, TaskID: task.ID, ScheduledForNs: 100, FinishedAtNs: i64(100), Status: RunMissed}
	if err := e.s.InsertRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Delete(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := e.s.GetRun(ctx, run1); err != nil || !reflect.DeepEqual(got, r) {
		t.Fatalf("删除任务后运行记录应保留: %+v, %v", got, err)
	}
	mustUpsert(t, e, task)
	// 同 ID 任务重建后，同一触发时刻仍被唯一约束挡住。
	dup := Run{RunID: run2, TaskID: task.ID, ScheduledForNs: 100, FinishedAtNs: i64(100), Status: RunSkipped}
	if err := e.s.InsertRun(ctx, dup); !errors.Is(err, ErrRunExists) {
		t.Fatalf("重建任务后同一触发时刻应仍是 ErrRunExists: %v", err)
	}
}

func TestNewStorePanicsOnNil(t *testing.T) {
	e := newEnv(t)
	for name, f := range map[string]func(){
		"nil store": func() { NewStore(nil, e.log, nil) },
		"nil log":   func() { NewStore(e.st, nil, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: 期望 panic", name)
				}
			}()
			f()
		}()
	}
	if NewStore(e.st, e.log, nil).clock == nil {
		t.Error("nil clock 应回退到 audit.SystemClock")
	}
}

// 编码是确定的：同一时刻不同时区的 Once 得到相同字节；审计 payload 里的整数不丢精度。
func TestEncodeSpecDeterministic(t *testing.T) {
	testsandbox.New(t)
	a := Task{ID: "x", Handler: "h", Trigger: Once{At: time.Date(2026, 12, 7, 1, 30, 0, 5, time.UTC)}, Misfire: MisfireSkip{}}
	b := a
	b.Trigger = Once{At: time.Date(2026, 12, 7, 9, 30, 0, 5, time.FixedZone("CST", 8*3600))}
	ea, err1 := encodeSpec(a)
	eb, err2 := encodeSpec(b)
	if err1 != nil || err2 != nil || !bytes.Equal(ea, eb) {
		t.Fatalf("同一时刻应得到相同编码: %s / %s (%v, %v)", ea, eb, err1, err2)
	}
	var m map[string]any
	if err := json.Unmarshal(ea, &m); err != nil {
		t.Fatal(err)
	}
}

func TestListRunsDesc(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if got, err := e.s.ListRunsDesc(ctx, "t1", 10); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("空库 ListRunsDesc = %v, %v，期望非 nil 的空切片", got, err)
	}
	// 非法 task_id 与 ListRuns 同一口径：ErrInvalid，不是空列表。
	if got, err := e.s.ListRunsDesc(ctx, "a b", 10); !errors.Is(err, ErrInvalid) || got != nil {
		t.Fatalf("非法 task_id: %v, %v", got, err)
	}
	for _, limit := range []int{0, -1} {
		if got, err := e.s.ListRunsDesc(ctx, "t1", limit); !errors.Is(err, ErrInvalid) || got != nil {
			t.Fatalf("limit=%d: %v, %v，期望 ErrInvalid", limit, got, err)
		}
	}
	// 插入顺序故意与时间顺序不一致，另有一个别的任务的记录，ListRunsDesc 只能含 t1 且按 scheduled_for_ns 倒序。
	runs := []Run{
		{RunID: run2, TaskID: "t1", ScheduledForNs: 200, StartedAtNs: i64(201), Status: RunRunning},
		{RunID: run1, TaskID: "t1", ScheduledForNs: 100, StartedAtNs: i64(101), FinishedAtNs: i64(150), Status: RunSucceeded},
		{RunID: run3, TaskID: "t1", ScheduledForNs: 300, FinishedAtNs: i64(300), Status: RunSkipped, Reason: "gate_denied: halted"},
		{RunID: "r4", TaskID: "t2", ScheduledForNs: 400, StartedAtNs: i64(400), FinishedAtNs: i64(410), Status: RunFailed, Reason: "boom"},
	}
	for _, r := range runs {
		if err := e.s.InsertRun(ctx, r); err != nil {
			t.Fatalf("InsertRun(%+v): %v", r, err)
		}
	}
	all, err := e.s.ListRunsDesc(ctx, "t1", 10)
	if err != nil || len(all) != 3 || all[0].RunID != run3 || all[1].RunID != run2 || all[2].RunID != run1 {
		t.Fatalf("ListRunsDesc(t1, 10) = %+v, %v", all, err)
	}
	// 字段（含可空时刻）与 GetRun 逐一一致。
	for _, got := range all {
		want, err := e.s.GetRun(ctx, got.RunID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("ListRunsDesc 的 %s = %+v，GetRun = %+v, %v", got.RunID, got, want, err)
		}
	}
	// LIMIT 取的是最新的几条，不是最早的几条。
	top, err := e.s.ListRunsDesc(ctx, "t1", 2)
	if err != nil || len(top) != 2 || top[0].RunID != run3 || top[1].RunID != run2 {
		t.Fatalf("ListRunsDesc(t1, 2) = %+v, %v", top, err)
	}
	one, err := e.s.ListRunsDesc(ctx, "t1", 1)
	if err != nil || len(one) != 1 || one[0].RunID != run3 {
		t.Fatalf("ListRunsDesc(t1, 1) = %+v, %v", one, err)
	}
	// 不存在的任务没有记录：空切片（任务是否存在由调用方先 Get 判断）。
	if got, err := e.s.ListRunsDesc(ctx, "nope", 5); err != nil || len(got) != 0 {
		t.Fatalf("没有记录的任务: %v, %v", got, err)
	}
	// 只读：不写审计，现有 ListRuns 的升序行为不变。
	if n := e.count(t, "audit_log"); n != 0 {
		t.Fatalf("ListRunsDesc 不应写审计，audit_log 有 %d 行", n)
	}
	asc, err := e.s.ListRuns(ctx, "t1")
	if err != nil || len(asc) != 3 || asc[0].RunID != run1 || asc[2].RunID != run3 {
		t.Fatalf("ListRuns 升序应保持不变: %+v, %v", asc, err)
	}
}

// taskRow 读出任务行的原始内容。enabled 用 any：有的用例故意写入非整数。
func (e *env) taskRow(t *testing.T, id string) (spec []byte, enabled any, updatedAtNs int64) {
	t.Helper()
	if err := e.st.DB().QueryRow(`SELECT spec, enabled, updated_at_ns FROM sched_task WHERE id = ?`, id).Scan(&spec, &enabled, &updatedAtNs); err != nil {
		t.Fatalf("读取任务行 %s: %v", id, err)
	}
	return spec, enabled, updatedAtNs
}

func mustEnsure(t *testing.T, e *env, task Task) {
	t.Helper()
	if err := e.s.Ensure(context.Background(), task); err != nil {
		t.Fatalf("Ensure(%+v): %v", task, err)
	}
}

// upsertAudit 是 scheduler.task.upsert 审计 payload 里本组测试关心的字段。
type upsertAudit struct {
	TaskID  string `json:"task_id"`
	Created bool   `json:"created"`
	Enabled bool   `json:"enabled"`
}

func (e *env) upsertAudits(t *testing.T) []upsertAudit {
	t.Helper()
	var out []upsertAudit
	for _, r := range e.auditRows(t) {
		var p upsertAudit
		if r.action != ActionUpsert {
			t.Fatalf("意外的审计 action %s", r.action)
		}
		if err := json.Unmarshal(r.payload, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestEnsureCreatesUpdatesOrSkips(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tasks := sampleTasks() // [0] 启用、[1] 停用、[2] Once
	for _, task := range tasks {
		mustEnsure(t, e, task)
		got, err := e.s.Get(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		assertTaskEqual(t, got, task)
	}
	want := []upsertAudit{{"a-open", true, true}, {"b-close", true, false}, {"c-once", true, true}}
	if got := e.upsertAudits(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("新建的审计 = %+v，期望 %+v", got, want)
	}

	// 规格相同时不执行写语句：任何写入都会被触发器拒绝。
	e.clk.Advance(time.Hour)
	for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
		e.exec(t, fmt.Sprintf(`CREATE TRIGGER no_task_%s BEFORE %s ON sched_task BEGIN SELECT RAISE(ABORT, 'unexpected write'); END`, op, op))
	}
	flipped := tasks[0]
	flipped.Enabled = false
	enabledAgain := tasks[1]
	enabledAgain.Enabled = true
	zoned := tasks[2]
	zoned.Trigger = Once{At: tasks[2].Trigger.(Once).At.In(time.FixedZone("CST", 8*3600))}
	for name, task := range map[string]Task{
		"完全相同":            tasks[0],
		"只有 Enabled 改为停用": flipped,
		"只有 Enabled 改为启用": enabledAgain,
		"Once 只是时区写法不同":   zoned,
	} {
		spec, enabled, updated := e.taskRow(t, task.ID)
		if err := e.s.Ensure(ctx, task); err != nil {
			t.Errorf("%s: Ensure = %v", name, err)
		}
		gotSpec, gotEnabled, gotUpdated := e.taskRow(t, task.ID)
		if !bytes.Equal(gotSpec, spec) || gotEnabled != enabled || gotUpdated != updated || updated != baseNs {
			t.Errorf("%s: 任务行被改动: %s %v %d", name, gotSpec, gotEnabled, gotUpdated)
		}
	}
	e.mustVerify(t, 3)
	for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
		e.exec(t, "DROP TRIGGER no_task_"+op)
	}

	// 规格不同：更新规格与写入时间，保留库里的启用状态（两个方向）。
	for _, c := range []struct {
		task    Task
		enabled bool
	}{{tasks[0], false}, {tasks[1], true}} {
		stored := c.task
		stored.Enabled = c.enabled
		mustUpsert(t, e, stored)
		e.clk.Advance(time.Minute)
		changed := c.task
		changed.Handler = "h.changed"
		changed.Enabled = !c.enabled
		mustEnsure(t, e, changed)

		got, err := e.s.Get(ctx, changed.ID)
		if err != nil {
			t.Fatal(err)
		}
		changed.Enabled = c.enabled
		assertTaskEqual(t, got, changed)
		if _, _, updated := e.taskRow(t, changed.ID); updated != e.clk.Now().UnixNano() {
			t.Errorf("%s: updated_at_ns = %d，期望刷新为 %d", changed.ID, updated, e.clk.Now().UnixNano())
		}
		audits := e.upsertAudits(t)
		if last, want := audits[len(audits)-1], (upsertAudit{changed.ID, false, c.enabled}); last != want {
			t.Errorf("更新的审计 = %+v，期望 %+v", last, want)
		}
	}
	e.mustVerify(t, 7) // 3 次新建 + 2 次 Upsert + 2 次 Ensure 更新
}

// Ensure 的失败路径：非法任务、读不出旧行、审计写不进去，都不改动任何内容。
func TestEnsureFailsClosed(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	invalid := sampleTasks()[0]
	invalid.Handler = ""
	if err := e.s.Ensure(ctx, invalid); !errors.Is(err, ErrInvalid) {
		t.Errorf("非法任务: %v，期望 ErrInvalid", err)
	}
	if e.count(t, "sched_task") != 0 || e.count(t, "audit_log") != 0 {
		t.Fatal("非法任务不得写入")
	}

	existing := sampleTasks()[0]
	mustEnsure(t, e, existing)
	spec, _, _ := e.taskRow(t, existing.ID)
	changed := existing
	changed.Handler = "h.changed"
	// 绕过 CHECK 写入非法的 enabled。'abc' 让读取那一步就失败而写入仍能成功：读取失败若被当作“不存在”，
	// Ensure 会覆盖掉这一行并返回 nil。
	for _, c := range []struct {
		value   any
		wantErr string
	}{{"abc", "读取旧任务"}, {2, "enabled"}} {
		if err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			for _, q := range []string{"PRAGMA ignore_check_constraints = ON", "", "PRAGMA ignore_check_constraints = OFF"} {
				var err error
				if q == "" {
					_, err = tx.ExecContext(ctx, `UPDATE sched_task SET enabled = ? WHERE id = ?`, c.value, existing.ID)
				} else {
					_, err = tx.ExecContext(ctx, q)
				}
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, before, _ := e.taskRow(t, existing.ID)
		if err := e.s.Ensure(ctx, changed); err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("enabled = %v: Ensure = %v，期望含 %q 的错误", c.value, err, c.wantErr)
		}
		if got, after, _ := e.taskRow(t, existing.ID); !bytes.Equal(got, spec) || after != before {
			t.Errorf("enabled = %v: 任务行被改动: %s %v", c.value, got, after)
		}
	}
	e.mustVerify(t, 1)

	// 审计写入失败：新建与更新都回滚。
	e.exec(t, `UPDATE sched_task SET enabled = 1`)
	e.exec(t, failAuditTrigger)
	fresh := sampleTasks()[1]
	for _, task := range []Task{fresh, changed} {
		if err := e.s.Ensure(ctx, task); err == nil || !strings.Contains(err.Error(), "injected audit failure") {
			t.Errorf("%s: Ensure = %v，期望审计失败", task.ID, err)
		}
	}
	if _, err := e.s.Get(ctx, fresh.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("审计失败后新建的任务不应落库: %v", err)
	}
	got, err := e.s.Get(ctx, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertTaskEqual(t, got, existing)
	e.mustVerify(t, 1)
}

// 多个协程同时登记同一个新任务：读取与写入在同一个写事务里，只新建一次。
func TestEnsureConcurrent(t *testing.T) {
	e := newEnv(t)
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = e.s.Ensure(context.Background(), sampleTasks()[0])
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if c := e.count(t, "sched_task"); c != 1 {
		t.Fatalf("sched_task 有 %d 行", c)
	}
	e.mustVerify(t, 1)
}
