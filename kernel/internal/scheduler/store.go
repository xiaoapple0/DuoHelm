package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// AuditActor 是调度任务变更写入审计日志的 actor。Upsert / Ensure / Delete 没有 actor 参数：任务变更固定记为内核所为。
	AuditActor = "kernel"
	// ActionUpsert 与 ActionDelete 是任务变更写入审计日志的 action。
	ActionUpsert = "scheduler.task.upsert"
	ActionDelete = "scheduler.task.delete"
	// MaxReasonBytes 是运行记录 reason 的字节数上限（1 KiB）。
	MaxReasonBytes = 1 << 10
)

var (
	// ErrNotFound 表示 Get / Delete / GetRun / FindRun 的目标不存在。
	ErrNotFound = errors.New("scheduler: 目标不存在")
	// ErrInvalid 表示任务或运行记录不合规；没有发生任何写入。
	ErrInvalid = errors.New("scheduler: 非法参数")
	// ErrRunExists 表示同一任务同一触发时刻（task_id, scheduled_for_ns）已有运行记录；没有写入。
	ErrRunExists = errors.New("scheduler: 该触发时刻已有运行记录")
)

// Store 是调度任务与运行记录的持久化句柄。零值不可用，用 [NewStore] 构造；可被多个 goroutine 并发使用。
type Store struct {
	st    *store.Store
	log   *audit.Log
	clock audit.Clock
}

// NewStore 构造绑定到 st 与审计日志 log 的 Store。clock 为 nil 时使用 [audit.SystemClock]；
// st 或 log 为 nil 属编程错误，panic。表由 store 的迁移 0030_scheduler.sql 创建，
// log 必须绑定到同一个 st（审计与任务才在同一个事务里提交）。
func NewStore(st *store.Store, log *audit.Log, clock audit.Clock) *Store {
	if st == nil {
		panic("scheduler: NewStore 的 store 不能为空")
	}
	if log == nil {
		panic("scheduler: NewStore 的 audit.Log 不能为空")
	}
	if clock == nil {
		clock = audit.SystemClock
	}
	return &Store{st: st, log: log, clock: clock}
}

func validateID(id string) error {
	if err := manifest.ValidateIdentifier(id); err != nil {
		return fmt.Errorf("%w: 任务 ID: %v", ErrInvalid, err)
	}
	return nil
}

// Upsert 写入（新建或覆盖）一个任务。先调用 [Task.Validate]，不合法返回满足 errors.Is(err, [ErrInvalid]) 的错误，
// 不写库也不写审计。随后在同一个 store.WithWriteTx 里写 sched_task 并调用 audit.AppendTx 追加一条
// scheduler.task.upsert 审计，任一步失败整个事务回滚。不检查 Handler 是否已注册。
func (s *Store) Upsert(ctx context.Context, t Task) error {
	spec, err := validSpec(t)
	if err != nil {
		return err
	}
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		var one int
		created := false
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sched_task WHERE id = ?`, t.ID).Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			created = true
		case err != nil:
			return fmt.Errorf("scheduler: 读取旧任务: %w", err)
		}
		return s.writeTask(ctx, tx, t.ID, spec, t.Enabled, created)
	})
}

// Ensure 保证任务存在且规格与 t 一致：不存在就新建（启用状态用 t.Enabled），规格不同才更新，相同时不写任何内容
// （updated_at_ns 与审计都不变，所以重启时再次登记不影响错过补偿）。更新时保留库里的启用状态；只有 Enabled 不同
// 算规格相同，要改启用状态用 [Store.Upsert]。读取、比较与写入在同一个写事务里。
//
// 校验与 Upsert 相同（不合法返回 [ErrInvalid]）。已有的行读取失败、规格损坏或 enabled 非法时返回错误且不覆盖：
// 读不出来是“未知”，不是“没有这个任务”。
//
// 与 Upsert 一样不通知 [Engine]：应在 [Engine.Start] 之前调用，之后调用要再 [Engine.Reload]。
func (s *Store) Ensure(ctx context.Context, t Task) error {
	spec, err := validSpec(t)
	if err != nil {
		return err
	}
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		var old []byte
		var enabled int
		switch err := tx.QueryRowContext(ctx, `SELECT spec, enabled FROM sched_task WHERE id = ?`, t.ID).Scan(&old, &enabled); {
		case errors.Is(err, sql.ErrNoRows):
			return s.writeTask(ctx, tx, t.ID, spec, t.Enabled, true)
		case err != nil:
			return fmt.Errorf("scheduler: 读取旧任务 %q: %w", t.ID, err)
		}
		if _, err := rowToTask(t.ID, enabled, old); err != nil {
			return err
		}
		// 严格解码保证了库里是规范编码，字节相同即规格相同。
		if bytes.Equal(old, spec) {
			return nil
		}
		return s.writeTask(ctx, tx, t.ID, spec, enabled == 1, false)
	})
}

// validSpec 校验 t 并编码其规格；不合法返回包装了 [ErrInvalid] 的错误。
func validSpec(t Task) ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	spec, err := encodeSpec(t)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return spec, nil
}

// writeTask 在 tx 里写入任务行并追加 scheduler.task.upsert 审计。
func (s *Store) writeTask(ctx context.Context, tx *store.WriteTx, id string, spec []byte, enabled, created bool) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sched_task (id, spec, enabled, updated_at_ns) VALUES (?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET spec = excluded.spec, enabled = excluded.enabled, updated_at_ns = excluded.updated_at_ns`,
		id, spec, boolToInt(enabled), s.clock.Now().UnixNano()); err != nil {
		return fmt.Errorf("scheduler: 写入任务: %w", err)
	}
	return s.appendAudit(ctx, tx, ActionUpsert, map[string]any{
		"task_id": id, "enabled": enabled, "created": created, "spec": json.RawMessage(spec),
	})
}

// Delete 删除一个任务并在同一个写事务里追加 scheduler.task.delete 审计（payload 含被删任务的规格）；
// 目标不存在返回 [ErrNotFound]（没有变更，不写审计）。任务的历史运行记录保留。
// 被删行的规格已损坏时仍可删除：审计里记 spec_corrupt 而不是原始字节，避免坏数据让任务永远删不掉。
func (s *Store) Delete(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		var spec []byte
		var enabled int
		err := tx.QueryRowContext(ctx, `SELECT spec, enabled FROM sched_task WHERE id = ?`, id).Scan(&spec, &enabled)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("scheduler: 读取旧任务: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sched_task WHERE id = ?`, id); err != nil {
			return fmt.Errorf("scheduler: 删除任务: %w", err)
		}
		payload := map[string]any{"task_id": id, "enabled": enabled == 1}
		if json.Valid(spec) {
			payload["spec"] = json.RawMessage(spec)
		} else {
			payload["spec_corrupt"] = true
		}
		return s.appendAudit(ctx, tx, ActionDelete, payload)
	})
}

func (s *Store) appendAudit(ctx context.Context, tx *store.WriteTx, action string, payload map[string]any) error {
	if _, err := s.log.AppendTx(ctx, tx, audit.Entry{Actor: AuditActor, Action: action, Payload: payload}); err != nil {
		return fmt.Errorf("scheduler: 写审计: %w", err)
	}
	return nil
}

// Get 返回任务；不存在返回 [ErrNotFound]。库里的规格损坏或不合法返回错误（不当作“不存在”）。
func (s *Store) Get(ctx context.Context, id string) (Task, error) {
	if err := validateID(id); err != nil {
		return Task{}, err
	}
	var spec []byte
	var enabled int
	err := s.st.DB().QueryRowContext(ctx, `SELECT spec, enabled FROM sched_task WHERE id = ?`, id).Scan(&spec, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNotFound
	}
	if err != nil {
		return Task{}, fmt.Errorf("scheduler: 读取任务: %w", err)
	}
	return rowToTask(id, enabled, spec)
}

// List 返回全部任务，按 ID 的字节序排序；没有任务时返回空切片。只要有一行损坏就整体返回错误，
// 不跳过该行：读取失败是“未知”，不是“没有这个任务”。
func (s *Store) List(ctx context.Context) ([]Task, error) {
	rows, err := s.listRows(ctx)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, len(rows))
	for i, r := range rows {
		tasks[i] = r.task
	}
	return tasks, nil
}

// taskRow 是 sched_task 的一行解码结果：任务本身与最后一次写入的时刻（updated_at_ns）。
type taskRow struct {
	task        Task
	updatedAtNs int64
}

// listRows 是 List 与运行引擎共用的读取路径（同一口径：一行损坏即整体失败）。
func (s *Store) listRows(ctx context.Context) ([]taskRow, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT id, spec, enabled, updated_at_ns FROM sched_task ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("scheduler: 列出任务: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []taskRow{}
	for rows.Next() {
		var id string
		var spec []byte
		var enabled int
		var updated int64
		if err := rows.Scan(&id, &spec, &enabled, &updated); err != nil {
			return nil, fmt.Errorf("scheduler: 读取行: %w", err)
		}
		t, err := rowToTask(id, enabled, spec)
		if err != nil {
			return nil, err
		}
		out = append(out, taskRow{task: t, updatedAtNs: updated})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scheduler: 列出任务: %w", err)
	}
	return out, nil
}

func rowToTask(id string, enabled int, spec []byte) (Task, error) {
	if enabled != 0 && enabled != 1 {
		return Task{}, fmt.Errorf("scheduler: 任务 %q 的 enabled 列值 %d 非法", id, enabled)
	}
	t, err := decodeSpec(id, enabled == 1, spec)
	if err != nil {
		return Task{}, fmt.Errorf("scheduler: 任务 %q 的规格已损坏: %w", id, err)
	}
	return t, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// RunStatus 是运行记录的状态。
type RunStatus string

const (
	RunRunning   RunStatus = "running"
	RunSucceeded RunStatus = "succeeded"
	RunFailed    RunStatus = "failed"
	RunSkipped   RunStatus = "skipped"
	RunMissed    RunStatus = "missed"
)

func (s RunStatus) valid() bool {
	switch s {
	case RunRunning, RunSucceeded, RunFailed, RunSkipped, RunMissed:
		return true
	}
	return false
}

// Run 是 sched_run 的一行。时间均为 UTC 纳秒时间戳；StartedAtNs / FinishedAtNs 为 nil 表示尚未发生。
// RunID 由调用方（运行引擎）生成：128 位随机数的十六进制。
type Run struct {
	RunID          string
	TaskID         string
	ScheduledForNs int64
	StartedAtNs    *int64
	FinishedAtNs   *int64
	Status         RunStatus
	Reason         string
}

// validate 检查状态与时间戳互相一致：running 已开始、未结束；succeeded / failed 已开始且已结束；
// skipped / missed 从未开始，已结束。reason 不超过 [MaxReasonBytes]。
func (r Run) validate() error {
	var errs []error
	if err := manifest.ValidateIdentifier(r.RunID); err != nil {
		errs = append(errs, fmt.Errorf("字段 RunID: %w", err))
	}
	if err := manifest.ValidateIdentifier(r.TaskID); err != nil {
		errs = append(errs, fmt.Errorf("字段 TaskID: %w", err))
	}
	if len(r.Reason) > MaxReasonBytes {
		errs = append(errs, fmt.Errorf("字段 Reason %d 字节，超过上限 %d", len(r.Reason), MaxReasonBytes))
	}
	started, finished := r.StartedAtNs != nil, r.FinishedAtNs != nil
	switch r.Status {
	case RunRunning:
		if !started || finished {
			errs = append(errs, errors.New("running 必须有 StartedAtNs 且没有 FinishedAtNs"))
		}
	case RunSucceeded, RunFailed:
		if !started || !finished {
			errs = append(errs, fmt.Errorf("%s 必须同时有 StartedAtNs 与 FinishedAtNs", r.Status))
		}
	case RunSkipped, RunMissed:
		if started || !finished {
			errs = append(errs, fmt.Errorf("%s 不得有 StartedAtNs，必须有 FinishedAtNs", r.Status))
		}
	default:
		errs = append(errs, fmt.Errorf("未知的 Status %q", r.Status))
	}
	return errors.Join(errs...)
}

// InsertRun 写入一条运行记录。(TaskID, ScheduledForNs) 已有记录时返回 [ErrRunExists]（不写入、不覆盖）：
// 这是“同一次触发只记一条、不重复执行”的保证；RunID 重复则是不同的错误，不会被当成 ErrRunExists。
// 状态流转（running → succeeded / failed）见 [Store.FinishRun]，启动时遗留 running 的处理见 [Store.FailRunning]。运行记录不写审计。
func (s *Store) InsertRun(ctx context.Context, r Run) error {
	if err := r.validate(); err != nil {
		return fmt.Errorf("%w: 运行记录: %w", ErrInvalid, err)
	}
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO sched_run (run_id, task_id, scheduled_for_ns, started_at_ns, finished_at_ns, status, reason)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (task_id, scheduled_for_ns) DO NOTHING`,
			r.RunID, r.TaskID, r.ScheduledForNs, r.StartedAtNs, r.FinishedAtNs, string(r.Status), r.Reason)
		if err != nil {
			return fmt.Errorf("scheduler: 写入运行记录: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("scheduler: 写入运行记录: %w", err)
		}
		if n == 0 {
			return ErrRunExists
		}
		return nil
	})
}

const runColumns = `run_id, task_id, scheduled_for_ns, started_at_ns, finished_at_ns, status, reason`

type rowScanner interface{ Scan(dest ...any) error }

func scanRun(sc rowScanner) (Run, error) {
	var r Run
	var started, finished sql.NullInt64
	var status string
	if err := sc.Scan(&r.RunID, &r.TaskID, &r.ScheduledForNs, &started, &finished, &status, &r.Reason); err != nil {
		return Run{}, err
	}
	if started.Valid {
		r.StartedAtNs = &started.Int64
	}
	if finished.Valid {
		r.FinishedAtNs = &finished.Int64
	}
	r.Status = RunStatus(status)
	if !r.Status.valid() {
		return Run{}, fmt.Errorf("运行记录 %q 的状态 %q 未知", r.RunID, status)
	}
	return r, nil
}

// GetRun 按 run_id 读取运行记录；不存在返回 [ErrNotFound]，runID 格式不合规返回 [ErrInvalid]。
func (s *Store) GetRun(ctx context.Context, runID string) (Run, error) {
	if err := manifest.ValidateIdentifier(runID); err != nil {
		return Run{}, fmt.Errorf("%w: RunID: %v", ErrInvalid, err)
	}
	r, err := scanRun(s.st.DB().QueryRowContext(ctx, `SELECT `+runColumns+` FROM sched_run WHERE run_id = ?`, runID))
	return finishRunRead(r, err)
}

// FindRun 按触发时刻 (taskID, scheduledForNs) 读取运行记录；不存在返回 [ErrNotFound]，taskID 格式不合规返回 [ErrInvalid]。
func (s *Store) FindRun(ctx context.Context, taskID string, scheduledForNs int64) (Run, error) {
	if err := validateID(taskID); err != nil {
		return Run{}, err
	}
	r, err := scanRun(s.st.DB().QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM sched_run WHERE task_id = ? AND scheduled_for_ns = ?`, taskID, scheduledForNs))
	return finishRunRead(r, err)
}

func finishRunRead(r Run, err error) (Run, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	if err != nil {
		return Run{}, fmt.Errorf("scheduler: 读取运行记录: %w", err)
	}
	return r, nil
}

// ListRuns 返回任务的全部运行记录，按 scheduled_for_ns 升序；没有记录时返回空切片；taskID 格式不合规返回 [ErrInvalid]。
func (s *Store) ListRuns(ctx context.Context, taskID string) ([]Run, error) {
	if err := validateID(taskID); err != nil {
		return nil, err
	}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT `+runColumns+` FROM sched_run WHERE task_id = ? ORDER BY scheduled_for_ns`, taskID)
	if err != nil {
		return nil, fmt.Errorf("scheduler: 列出运行记录: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := []Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scheduler: 读取运行记录: %w", err)
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scheduler: 列出运行记录: %w", err)
	}
	return runs, nil
}

// ListRunsDesc 返回任务最近的运行记录：按 scheduled_for_ns 倒序（最新在前），在 SQL 里 LIMIT limit 条；
// 没有记录时返回空切片。只读不写，不检查任务是否存在（没有运行记录的任务与不存在的任务都返回空切片，调用方要区分时先 [Store.Get]）。
// taskID 格式不合规或 limit 小于 1 返回 [ErrInvalid]。
func (s *Store) ListRunsDesc(ctx context.Context, taskID string, limit int) ([]Run, error) {
	if err := validateID(taskID); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit %d 必须至少为 1", ErrInvalid, limit)
	}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT `+runColumns+` FROM sched_run WHERE task_id = ? ORDER BY scheduled_for_ns DESC LIMIT ?`, taskID, limit)
	if err != nil {
		return nil, fmt.Errorf("scheduler: 列出运行记录: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := []Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scheduler: 读取运行记录: %w", err)
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scheduler: 列出运行记录: %w", err)
	}
	return runs, nil
}

// FinishRun 把一条 running 的运行记录流转为 succeeded 或 failed（其他状态返回 [ErrInvalid]），写入结束时刻与原因。
// 记录不存在或已不在 running 状态返回包装了 [ErrNotFound] 的错误（没有变更，不会覆盖已结束的记录）。
func (s *Store) FinishRun(ctx context.Context, runID string, status RunStatus, reason string, finishedAtNs int64) error {
	if err := manifest.ValidateIdentifier(runID); err != nil {
		return fmt.Errorf("%w: RunID: %v", ErrInvalid, err)
	}
	if status != RunSucceeded && status != RunFailed {
		return fmt.Errorf("%w: FinishRun 只接受 succeeded / failed，收到 %q", ErrInvalid, status)
	}
	if len(reason) > MaxReasonBytes {
		return fmt.Errorf("%w: Reason %d 字节，超过上限 %d", ErrInvalid, len(reason), MaxReasonBytes)
	}
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE sched_run SET status = ?, reason = ?, finished_at_ns = ? WHERE run_id = ? AND status = 'running'`,
			string(status), reason, finishedAtNs, runID)
		if err != nil {
			return fmt.Errorf("scheduler: 更新运行记录: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("scheduler: 更新运行记录: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("%w: 运行记录 %q 不存在或不在 running 状态", ErrNotFound, runID)
		}
		return nil
	})
}

// FailRunning 把全部仍处于 running 的运行记录改为 failed（原因 reason，结束时刻 finishedAtNs），返回被改动的记录（已是新状态）。
// 内核启动时调用：上一个进程停机（或崩溃）前没有写下结果的运行，其结果是未知的，按失败记录而不是继续当作运行中。
// 整个读改写在一个写事务里；reason 超过 [MaxReasonBytes] 返回 [ErrInvalid]。
func (s *Store) FailRunning(ctx context.Context, reason string, finishedAtNs int64) ([]Run, error) {
	if len(reason) > MaxReasonBytes {
		return nil, fmt.Errorf("%w: Reason %d 字节，超过上限 %d", ErrInvalid, len(reason), MaxReasonBytes)
	}
	var out []Run
	err := s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		out = nil
		rows, err := tx.QueryContext(ctx, `SELECT `+runColumns+` FROM sched_run WHERE status = 'running' ORDER BY scheduled_for_ns, run_id`)
		if err != nil {
			return fmt.Errorf("scheduler: 读取遗留的 running 记录: %w", err)
		}
		for rows.Next() {
			r, err := scanRun(rows)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("scheduler: 读取遗留的 running 记录: %w", err)
			}
			out = append(out, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scheduler: 读取遗留的 running 记录: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("scheduler: 读取遗留的 running 记录: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE sched_run SET status = 'failed', reason = ?, finished_at_ns = ? WHERE status = 'running'`,
			reason, finishedAtNs); err != nil {
			return fmt.Errorf("scheduler: 更新遗留的 running 记录: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		fin := finishedAtNs
		out[i].Status, out[i].Reason, out[i].FinishedAtNs = RunFailed, reason, &fin
	}
	return out, nil
}
