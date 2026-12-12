package halt

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// fakeClock 是可手动推进的假时钟（并发安全）。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(ns int64) *fakeClock { return &fakeClock{t: time.Unix(0, ns).UTC()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

const startNs = 1_700_000_000_000_000_000

type env struct {
	dir string
	st  *store.Store
	log *audit.Log
	bus *eventbus.Bus
	clk *fakeClock
	c   *Controller
}

// newEnv 在零污染沙箱里用真实迁移集（含 0010_audit.sql 与 0040_halt.sql）打开 Store 与 Controller。
func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	e := &env{dir: filepath.Join(sb.DataHome, "duohelm"), clk: newFakeClock(startNs)}
	e.open(t)
	return e
}

// open 打开（或在 closeStore 之后重新打开）同一个数据目录。
func (e *env) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(context.Background(), e.dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() }) // 重复 Close 的错误无关紧要：测试中途可能已显式关闭
	e.st = st
	e.log = audit.New(st, e.clk)
	e.bus = eventbus.New(eventbus.Options{})
	t.Cleanup(e.bus.Close)
	c, err := Open(context.Background(), st, e.log, e.bus, e.clk)
	if err != nil {
		t.Fatalf("halt.Open: %v", err)
	}
	e.c = c
}

func (e *env) closeStore(t *testing.T) {
	t.Helper()
	if err := e.st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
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

type auditRow struct {
	Actor, Action, Payload string
}

func (e *env) auditRows(t *testing.T) []auditRow {
	t.Helper()
	rows, err := e.st.DB().Query(`SELECT actor, action, payload FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var p []byte
		if err := rows.Scan(&r.Actor, &r.Action, &p); err != nil {
			t.Fatal(err)
		}
		r.Payload = string(p)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *env) mustVerify(t *testing.T, wantRecords int64) {
	t.Helper()
	res, err := e.log.Verify(context.Background())
	if err != nil {
		t.Fatalf("audit.Verify: %v", err)
	}
	if res.Records != wantRecords {
		t.Errorf("Verify 记录数 = %d，want %d", res.Records, wantRecords)
	}
}

// drain 取出订阅里已有的全部事件（Publish 同步写入缓冲区，所以 Halt / Resume 返回后事件已在其中）。
func drain(sub *eventbus.Subscription) []eventbus.Event {
	var out []eventbus.Event
	for {
		select {
		case ev := <-sub.C():
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestAllowWhenNotHalted(t *testing.T) {
	e := newEnv(t)
	if got := e.c.State(); got != (State{}) {
		t.Fatalf("初始状态 = %+v，want 零值", got)
	}
	if ok, reason := e.c.Allow(context.Background(), scheduler.Task{}); !ok || reason != "" {
		t.Fatalf("未急停 Allow = (%v, %q)，want (true, \"\")", ok, reason)
	}
}

func TestHaltDeniesAndResumeAllows(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	st, err := e.c.Halt(ctx, "user", "cli", "测试急停")
	if err != nil {
		t.Fatal(err)
	}
	want := State{Halted: true, SinceNs: startNs, Reason: "测试急停", ByClient: "cli"}
	if st != want || e.c.State() != want {
		t.Fatalf("Halt 返回 %+v / State %+v，want %+v", st, e.c.State(), want)
	}
	if ok, reason := e.c.Allow(ctx, scheduler.Task{}); ok || reason != "halted" {
		t.Fatalf("急停后 Allow = (%v, %q)，want (false, \"halted\")", ok, reason)
	}

	e.clk.Advance(time.Minute)
	st, err = e.c.Resume(ctx, "user", "tui", "")
	if err != nil {
		t.Fatal(err)
	}
	want = State{Halted: false, SinceNs: startNs + int64(time.Minute), Reason: "", ByClient: "tui"}
	if st != want || e.c.State() != want {
		t.Fatalf("Resume 返回 %+v / State %+v，want %+v", st, e.c.State(), want)
	}
	if ok, reason := e.c.Allow(ctx, scheduler.Task{}); !ok || reason != "" {
		t.Fatalf("解除后 Allow = (%v, %q)，want (true, \"\")", ok, reason)
	}
}

func TestStatePersistsAcrossReopen(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.c.Halt(ctx, "user", "cli", "重启前"); err != nil {
		t.Fatal(err)
	}
	e.closeStore(t)
	e.open(t)
	want := State{Halted: true, SinceNs: startNs, Reason: "重启前", ByClient: "cli"}
	if got := e.c.State(); got != want {
		t.Fatalf("重启后 State = %+v，want %+v", got, want)
	}
	if ok, reason := e.c.Allow(ctx, scheduler.Task{}); ok || reason != "halted" {
		t.Fatalf("重启后 Allow = (%v, %q)，want (false, halted)", ok, reason)
	}

	e.clk.Advance(time.Second)
	if _, err := e.c.Resume(ctx, "user", "tui", "重启后"); err != nil {
		t.Fatal(err)
	}
	e.closeStore(t)
	e.open(t)
	want = State{Halted: false, SinceNs: startNs + int64(time.Second), Reason: "重启后", ByClient: "tui"}
	if got := e.c.State(); got != want {
		t.Fatalf("解除并重启后 State = %+v，want %+v", got, want)
	}
	e.mustVerify(t, 2)
}

func TestAuditEntries(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.c.Halt(ctx, "user", "cli", "行情异常"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Second)
	if _, err := e.c.Resume(ctx, "user", "tui", ""); err != nil {
		t.Fatal(err)
	}
	got := e.auditRows(t)
	want := []auditRow{
		{"user", "kernel.halt", `{"client":"cli","reason":"行情异常"}`},
		{"user", "kernel.resume", `{"client":"tui","reason":""}`},
	}
	if len(got) != len(want) {
		t.Fatalf("审计 %d 条 %+v，want %d 条", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("审计[%d] = %+v，want %+v", i, got[i], want[i])
		}
	}
	e.mustVerify(t, 2)
}

// 在 audit_log 上注入真实的写入失败：急停 / 解除与审计同事务，所以状态、库与事件都不能留下痕迹。
func TestAuditFailureRollsBack(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sub := e.bus.Subscribe(TopicHalt, 8)
	e.exec(t, `CREATE TRIGGER fail_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`)

	// 未急停 → Halt 失败：状态仍为未急停，表里没有行。
	_, err := e.c.Halt(ctx, "user", "cli", "x")
	if err == nil || !strings.Contains(err.Error(), "injected audit failure") {
		t.Fatalf("Halt 应因审计失败返回错误: %v", err)
	}
	if got := e.c.State(); got != (State{}) {
		t.Errorf("Halt 失败后 State = %+v，want 零值", got)
	}
	if n := e.count(t, "halt_state"); n != 0 {
		t.Errorf("Halt 失败后 halt_state 有 %d 行", n)
	}
	if ok, _ := e.c.Allow(ctx, scheduler.Task{}); !ok {
		t.Error("Halt 失败后 Allow 不应拦截")
	}

	// 恢复后成功；再注入失败，Resume 失败时仍为急停且行未变。
	e.exec(t, `DROP TRIGGER fail_audit`)
	halted, err := e.c.Halt(ctx, "user", "cli", "真正的急停")
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Hour)
	e.exec(t, `CREATE TRIGGER fail_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`)
	if _, err := e.c.Resume(ctx, "user", "tui", "y"); err == nil || !strings.Contains(err.Error(), "injected audit failure") {
		t.Fatalf("Resume 应因审计失败返回错误: %v", err)
	}
	if got := e.c.State(); got != halted {
		t.Errorf("Resume 失败后 State = %+v，want %+v", got, halted)
	}
	var h, since int64
	var reason, client string
	if err := e.st.DB().QueryRow(`SELECT halted, since_ns, reason, by_client FROM halt_state`).Scan(&h, &since, &reason, &client); err != nil {
		t.Fatal(err)
	}
	if h != 1 || since != halted.SinceNs || reason != "真正的急停" || client != "cli" {
		t.Errorf("Resume 失败后库里的行被改动: %d %d %q %q", h, since, reason, client)
	}
	if n := e.count(t, "audit_log"); n != 1 {
		t.Errorf("audit_log 行数 = %d，want 1", n)
	}
	if evs := drain(sub); len(evs) != 1 {
		t.Errorf("失败的操作不得发布事件：共收到 %d 个事件，want 1（仅成功的 Halt）", len(evs))
	}

	// 恢复后同样的操作成功，链不留空洞。
	e.exec(t, `DROP TRIGGER fail_audit`)
	if _, err := e.c.Resume(ctx, "user", "tui", "y"); err != nil {
		t.Fatal(err)
	}
	e.mustVerify(t, 2)
}

// 非法 actor 由 audit 拒绝：同样整个事务回滚。
func TestInvalidActorRollsBack(t *testing.T) {
	e := newEnv(t)
	_, err := e.c.Halt(context.Background(), "", "cli", "")
	if !errors.Is(err, audit.ErrInvalidEntry) {
		t.Fatalf("Halt 空 actor 应返回 ErrInvalidEntry: %v", err)
	}
	if e.c.State().Halted || e.count(t, "halt_state") != 0 || e.count(t, "audit_log") != 0 {
		t.Error("非法 actor 后不得留下状态或审计")
	}
}

func TestIdempotent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sub := e.bus.Subscribe("", 8)

	// 未急停时 Resume：不写库、不写审计、不发事件。
	st, err := e.c.Resume(ctx, "user", "cli", "无事发生")
	if err != nil || st != (State{}) {
		t.Fatalf("未急停 Resume = %+v, %v，want 零值", st, err)
	}
	if e.count(t, "halt_state") != 0 || e.count(t, "audit_log") != 0 || len(drain(sub)) != 0 {
		t.Fatal("未急停时 Resume 不得写库、写审计或发事件")
	}

	first, err := e.c.Halt(ctx, "user", "cli", "第一次")
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Hour)
	again, err := e.c.Halt(ctx, "user", "tui", "第二次")
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Errorf("重复 Halt 应原样返回当前状态：%+v，want %+v", again, first)
	}
	if e.count(t, "audit_log") != 1 {
		t.Errorf("重复 Halt 写了审计：%d 条", e.count(t, "audit_log"))
	}
	if evs := drain(sub); len(evs) != 1 {
		t.Errorf("重复 Halt 的事件数 = %d，want 1", len(evs))
	}

	if _, err := e.c.Resume(ctx, "user", "cli", ""); err != nil {
		t.Fatal(err)
	}
	drain(sub)
	before := e.c.State()
	if got, err := e.c.Resume(ctx, "user", "tui", "再来"); err != nil || got != before {
		t.Fatalf("重复 Resume = %+v, %v，want %+v", got, err, before)
	}
	if e.count(t, "audit_log") != 2 || len(drain(sub)) != 0 {
		t.Error("重复 Resume 不得写审计或发事件")
	}
	e.mustVerify(t, 2)
}

func TestEventPublished(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sub := e.bus.Subscribe("kernel", 8)
	halted, err := e.c.Halt(ctx, "user", "cli", "急")
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Second)
	resumed, err := e.c.Resume(ctx, "user", "cli", "稳")
	if err != nil {
		t.Fatal(err)
	}
	evs := drain(sub)
	if len(evs) != 2 {
		t.Fatalf("事件数 = %d，want 2", len(evs))
	}
	for i, want := range []State{halted, resumed} {
		if evs[i].Topic != "kernel.halt" {
			t.Errorf("事件[%d] Topic = %q", i, evs[i].Topic)
		}
		if got, ok := evs[i].Payload.(State); !ok || got != want {
			t.Errorf("事件[%d] Payload = %#v，want State %+v（按值）", i, evs[i].Payload, want)
		}
	}
}

func TestNilBus(t *testing.T) {
	e := newEnv(t)
	c, err := Open(context.Background(), e.st, e.log, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Halt(context.Background(), "user", "cli", ""); err != nil {
		t.Fatalf("bus 为 nil 时 Halt 应成功: %v", err)
	}
	if st := c.State(); !st.Halted || st.SinceNs <= startNs {
		t.Errorf("nil 时钟应回退到 SystemClock：%+v", st)
	}
}

func TestOpenRejectsNil(t *testing.T) {
	e := newEnv(t)
	if _, err := Open(context.Background(), nil, e.log, nil, nil); err == nil {
		t.Error("st 为 nil 应报错")
	}
	if _, err := Open(context.Background(), e.st, nil, nil, nil); err == nil {
		t.Error("log 为 nil 应报错")
	}
}

func TestInvalidArgs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cases := []struct{ name, client, reason string }{
		{"空 client", "", ""},
		{"client 超长", strings.Repeat("a", MaxClientBytes+1), ""},
		{"client 非法 UTF-8", "cli\xff", ""},
		{"client 含控制字符", "cli\n", ""},
		{"reason 超长", "cli", strings.Repeat("a", MaxReasonBytes+1)},
		{"reason 非法 UTF-8", "cli", "bad\xff"},
		{"reason 含 NUL", "cli", "a\x00b"},
		{"reason 含换行", "cli", "a\nb"},
	}
	for _, c := range cases {
		for _, op := range []string{"Halt", "Resume"} {
			var err error
			if op == "Halt" {
				_, err = e.c.Halt(ctx, "user", c.client, c.reason)
			} else {
				_, err = e.c.Resume(ctx, "user", c.client, c.reason)
			}
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("%s %s: err = %v，want ErrInvalid", op, c.name, err)
			}
		}
	}
	if e.c.State() != (State{}) || e.count(t, "halt_state") != 0 || e.count(t, "audit_log") != 0 {
		t.Error("参数不合规不得有任何写入")
	}
	// 边界：恰好上限合法（按字节计，多字节字符不被拆开）。
	okReason := strings.Repeat("a", MaxReasonBytes)
	if _, err := e.c.Halt(ctx, "user", strings.Repeat("c", MaxClientBytes), okReason); err != nil {
		t.Fatalf("恰好上限应合法: %v", err)
	}
	e.closeStore(t)
	e.open(t) // 写进去的状态下次一定能 Open
	if e.c.State().Reason != okReason {
		t.Error("上限长度的 reason 重启后丢失")
	}
}

// 写入前的校验与 Open 的校验同口径：时钟给出不可保存的时间时拒绝写入，而不是写出下次无法 Open 的行。
func TestInvalidClockRefusesWrite(t *testing.T) {
	e := newEnv(t)
	e.clk.mu.Lock()
	e.clk.t = time.Unix(0, 0)
	e.clk.mu.Unlock()
	if _, err := e.c.Halt(context.Background(), "user", "cli", ""); err == nil {
		t.Fatal("since_ns <= 0 时 Halt 应失败")
	}
	if e.c.State().Halted || e.count(t, "halt_state") != 0 || e.count(t, "audit_log") != 0 {
		t.Error("时钟非法后不得留下状态或审计")
	}
	e.clk.mu.Lock()
	e.clk.t = time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC) // 超出 int64 纳秒范围
	e.clk.mu.Unlock()
	if _, err := e.c.Halt(context.Background(), "user", "cli", ""); err == nil {
		t.Fatal("时间超出纳秒范围时 Halt 应失败")
	}
}

// Open 对非法行 Fail-Closed：返回 ErrCorruptState，而不是当作“未急停”。
func TestOpenFailClosed(t *testing.T) {
	bad := []struct {
		name string
		sql  string
	}{
		{"halted=2", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 2, 5, '', 'cli')`},
		{"halted=-1", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, -1, 5, '', 'cli')`},
		{"halted 为文本", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 'yes', 5, '', 'cli')`},
		{"急停但 since_ns=0", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 0, '', 'cli')`},
		{"急停但 since_ns<0", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, -3, '', 'cli')`},
		{"解除但 since_ns=0", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 0, 0, '', 'cli')`},
		{"since_ns 为文本", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 'soon', '', 'cli')`},
		{"by_client 为空", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 5, '', '')`},
		{"by_client 含控制字符", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 5, '', 'a' || char(10))`},
		{"by_client 超长", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 5, '', replace(hex(zeroblob(40)), '0', 'a'))`},
		{"reason 超长", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 5, replace(hex(zeroblob(200)), '0', 'a'), 'cli')`},
		{"reason 为 blob", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 1, 5, x'ff', 'cli')`},
		{"id=2", `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (2, 1, 5, '', 'cli')`},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			// 绕过表上的 CHECK 约束，模拟被外部改坏或被异常版本写入的行。
			if err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
				if _, err := tx.ExecContext(ctx, `PRAGMA ignore_check_constraints = ON`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, c.sql)
				return err
			}); err != nil {
				t.Fatalf("写入坏行: %v", err)
			}
			_, err := Open(ctx, e.st, e.log, nil, e.clk)
			if !errors.Is(err, ErrCorruptState) {
				t.Fatalf("Open err = %v，want ErrCorruptState", err)
			}
		})
	}
}

func TestOpenAcceptsValidRows(t *testing.T) {
	for _, h := range []int{0, 1} {
		e := newEnv(t)
		e.exec(t, `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, ?, 42, '手工', 'kernel')`, h)
		c, err := Open(context.Background(), e.st, e.log, nil, e.clk)
		if err != nil {
			t.Fatalf("halted=%d: %v", h, err)
		}
		if want := (State{Halted: h == 1, SinceNs: 42, Reason: "手工", ByClient: "kernel"}); c.State() != want {
			t.Errorf("halted=%d: State = %+v，want %+v", h, c.State(), want)
		}
	}
}

// 读取失败是错误，不是“未急停”。
func TestOpenReadFailureIsError(t *testing.T) {
	e := newEnv(t)
	e.exec(t, `DROP TABLE halt_state`)
	if _, err := Open(context.Background(), e.st, e.log, nil, e.clk); err == nil {
		t.Fatal("halt_state 不可读时 Open 应失败")
	}
}

func TestMigrationShape(t *testing.T) {
	e := newEnv(t)
	var v int
	if err := e.st.DB().QueryRow(`SELECT version FROM schema_migrations WHERE name = 'halt'`).Scan(&v); err != nil || v != 40 {
		t.Fatalf("迁移 halt 未登记为版本 40: %d, %v", v, err)
	}
	// 表里至多一行：id 只能是 1。
	e.exec(t, `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (1, 0, 1, '', 'cli')`)
	err := e.st.WithWriteTx(context.Background(), func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO halt_state (id, halted, since_ns, reason, by_client) VALUES (2, 0, 1, '', 'cli')`)
		return err
	})
	if err == nil {
		t.Error("id=2 应被 CHECK 拒绝")
	}
	err = e.st.WithWriteTx(context.Background(), func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(context.Background(), `UPDATE halt_state SET halted = 2`)
		return err
	})
	if err == nil {
		t.Error("halted=2 应被 CHECK 拒绝")
	}
}

// 并发 Halt / Resume / State / Allow：-race 下无数据竞争，且审计与最终状态一致。
func TestConcurrent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const workers, iters = 8, 25
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				var err error
				switch (w + i) % 4 {
				case 0:
					_, err = e.c.Halt(ctx, "user", "cli", "并发")
				case 1:
					_, err = e.c.Resume(ctx, "user", "tui", "并发")
				case 2:
					_ = e.c.State()
				default:
					_, _ = e.c.Allow(ctx, scheduler.Task{})
				}
				if err != nil {
					t.Errorf("worker %d: %v", w, err)
					return
				}
				e.clk.Advance(time.Millisecond)
			}
		}(w)
	}
	wg.Wait()

	// 审计里的 halt / resume 必须严格交替（幂等空操作不写审计），且最后一条与内存状态一致。
	rows := e.auditRows(t)
	if len(rows) == 0 {
		t.Fatal("没有任何审计")
	}
	for i, r := range rows {
		wantAction := "kernel.halt"
		if i%2 == 1 {
			wantAction = "kernel.resume"
		}
		if r.Action != wantAction {
			t.Fatalf("审计[%d] = %s，want %s（应严格交替）", i, r.Action, wantAction)
		}
	}
	if got, want := e.c.State().Halted, rows[len(rows)-1].Action == "kernel.halt"; got != want {
		t.Errorf("内存 Halted = %v，与最后一条审计不符", got)
	}
	e.mustVerify(t, int64(len(rows)))

	// 内存状态与持久化状态一致。
	mem := e.c.State()
	e.closeStore(t)
	e.open(t)
	if got := e.c.State(); got != mem {
		t.Errorf("重启后 State = %+v，与重启前内存 %+v 不一致", got, mem)
	}
}
