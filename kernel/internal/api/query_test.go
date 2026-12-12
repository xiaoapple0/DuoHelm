package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

func i64(v int64) *int64 { return &v }

func wantCode(t *testing.T, err error, want connect.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil，期望 %v", want)
	}
	if got := connect.CodeOf(err); got != want {
		t.Fatalf("code = %v（%v），期望 %v", got, err, want)
	}
}

func TestPluginStateToProto(t *testing.T) {
	cases := []struct {
		in    PluginState
		want  kernelv1.PluginState
		known bool
	}{
		{PluginOff, kernelv1.PluginState_PLUGIN_STATE_OFF, true},
		{PluginStarting, kernelv1.PluginState_PLUGIN_STATE_STARTING, true},
		{PluginActive, kernelv1.PluginState_PLUGIN_STATE_ACTIVE, true},
		{PluginPaused, kernelv1.PluginState_PLUGIN_STATE_PAUSED, true},
		{PluginFailed, kernelv1.PluginState_PLUGIN_STATE_FAILED, true},
		{PluginIncompatible, kernelv1.PluginState_PLUGIN_STATE_INCOMPATIBLE, true},
		{"", kernelv1.PluginState_PLUGIN_STATE_UNSPECIFIED, false},
		{"running", kernelv1.PluginState_PLUGIN_STATE_UNSPECIFIED, false},
		{"OFF", kernelv1.PluginState_PLUGIN_STATE_UNSPECIFIED, false}, // 区分大小写，不做宽松匹配
		{"off ", kernelv1.PluginState_PLUGIN_STATE_UNSPECIFIED, false},
	}
	seen := map[kernelv1.PluginState]bool{}
	for _, c := range cases {
		got, known := pluginStateToProto(c.in)
		if got != c.want || known != c.known {
			t.Errorf("pluginStateToProto(%q) = %v, %v，期望 %v, %v", c.in, got, known, c.want, c.known)
		}
		if c.known {
			seen[got] = true
		}
	}
	if len(seen) != 6 {
		t.Errorf("应覆盖契约里的六个已知状态，实际 %d 个", len(seen))
	}
}

func TestListPlugins(t *testing.T) {
	e := newEnv(t, nil)
	e.src.pluginList = []PluginInfo{
		{Name: "sim-echo", PluginID: "dev.duohelm.sim_echo", State: PluginActive, Reason: "ok", ConsecutiveFailures: 0, Launches: 3, Disabled: false},
		{Name: "Zeta", State: PluginFailed, Reason: "清单损坏"},
		{Name: "alpha", PluginID: "dev.duohelm.alpha", State: PluginPaused, AutoPaused: true, ConsecutiveFailures: 5, Launches: 6, Reason: "连续异常"},
		{Name: "beta", State: PluginStarting, InBackoff: true, ConsecutiveFailures: 2, Launches: 2},
		{Name: "gamma", State: PluginOff, Disabled: true},
		{Name: "delta", State: PluginIncompatible, Reason: "平台不受支持"},
		{Name: "weird", State: "mystery"},
	}
	resp, err := e.client().ListPlugins(context.Background(), connect.NewRequest(&kernelv1.ListPluginsRequest{}))
	if err != nil {
		t.Fatalf("ListPlugins: %v", err)
	}
	var names []string
	for _, p := range resp.Msg.GetPlugins() {
		names = append(names, p.GetName())
	}
	// 字节序：大写字母排在小写之前。
	if got, want := strings.Join(names, ","), "Zeta,alpha,beta,delta,gamma,sim-echo,weird"; got != want {
		t.Fatalf("顺序 = %s，期望 %s", got, want)
	}
	byName := map[string]*kernelv1.PluginInfo{}
	for _, p := range resp.Msg.GetPlugins() {
		byName[p.GetName()] = p
	}
	a := byName["alpha"]
	if a.GetPluginId() != "dev.duohelm.alpha" || a.GetState() != kernelv1.PluginState_PLUGIN_STATE_PAUSED || !a.GetAutoPaused() ||
		a.GetConsecutiveFailures() != 5 || a.GetLaunches() != 6 || a.GetReason() != "连续异常" || a.GetInBackoff() || a.GetDisabled() {
		t.Errorf("alpha 字段不符: %v", a)
	}
	if b := byName["beta"]; b.GetState() != kernelv1.PluginState_PLUGIN_STATE_STARTING || !b.GetInBackoff() {
		t.Errorf("beta 字段不符: %v", b)
	}
	if g := byName["gamma"]; g.GetState() != kernelv1.PluginState_PLUGIN_STATE_OFF || !g.GetDisabled() {
		t.Errorf("gamma 字段不符: %v", g)
	}
	if z := byName["Zeta"]; z.GetState() != kernelv1.PluginState_PLUGIN_STATE_FAILED || z.GetPluginId() != "" {
		t.Errorf("Zeta 字段不符: %v", z)
	}
	if d := byName["delta"]; d.GetState() != kernelv1.PluginState_PLUGIN_STATE_INCOMPATIBLE {
		t.Errorf("delta 字段不符: %v", d)
	}
	if s := byName["sim-echo"]; s.GetState() != kernelv1.PluginState_PLUGIN_STATE_ACTIVE || s.GetLaunches() != 3 {
		t.Errorf("sim-echo 字段不符: %v", s)
	}
	// 不认识的状态按“未知”返回（UNSPECIFIED），不当作任何已知状态，并写日志。
	if w := byName["weird"]; w.GetState() != kernelv1.PluginState_PLUGIN_STATE_UNSPECIFIED {
		t.Errorf("weird 应为 UNSPECIFIED: %v", w)
	}
	if !strings.Contains(e.logs.String(), "mystery") {
		t.Errorf("未知状态应写进日志: %s", e.logs.String())
	}
}

func TestListPluginsEmptyAndDoesNotMutateSource(t *testing.T) {
	e := newEnv(t, nil)
	resp, err := e.client().ListPlugins(context.Background(), connect.NewRequest(&kernelv1.ListPluginsRequest{}))
	if err != nil || len(resp.Msg.GetPlugins()) != 0 {
		t.Fatalf("没有插件: %v, %v", resp, err)
	}
	// 服务端排序不得改动数据来源持有的切片。
	e.src.pluginList = []PluginInfo{{Name: "b", State: PluginOff}, {Name: "a", State: PluginOff}}
	if _, err := e.client().ListPlugins(context.Background(), connect.NewRequest(&kernelv1.ListPluginsRequest{})); err != nil {
		t.Fatal(err)
	}
	if e.src.pluginList[0].Name != "b" {
		t.Errorf("数据来源的切片被排序改动: %v", e.src.pluginList)
	}
}

func TestListTasks(t *testing.T) {
	e := newEnv(t, nil)
	e.src.taskList = []TaskInfo{
		{ID: "b-task", Handler: "h2", Enabled: true, TriggerSummary: "一次性 2026-12-31 10:00", NextRunNs: i64(1_000)},
		{ID: "a-task", Handler: "h1", Enabled: true, TriggerSummary: "交易日 14:57 (Asia/Shanghai)", NextRunNs: i64(2_000)},
		{ID: "c-disabled", Handler: "h1", Enabled: false, TriggerSummary: "每 5 分钟", NextRunNs: i64(3_000)}, // 未启用：即使适配器给了值也留空
		{ID: "d-unavailable", Handler: "h1", Enabled: true, TriggerSummary: "交易日 09:30 (Asia/Shanghai)", NextRunNs: nil},
		{ID: "e-zero", Handler: "h1", Enabled: true, TriggerSummary: "x", NextRunNs: i64(0)},      // 0 不是时刻，不得原样返回
		{ID: "f-negative", Handler: "h1", Enabled: true, TriggerSummary: "x", NextRunNs: i64(-5)}, // 同上
	}
	resp, err := e.client().ListTasks(context.Background(), connect.NewRequest(&kernelv1.ListTasksRequest{}))
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	var ids []string
	for _, tk := range resp.Msg.GetTasks() {
		ids = append(ids, tk.GetId())
	}
	if got, want := strings.Join(ids, ","), "a-task,b-task,c-disabled,d-unavailable,e-zero,f-negative"; got != want {
		t.Fatalf("顺序 = %s，期望 %s", got, want)
	}
	tasks := resp.Msg.GetTasks()
	if tasks[0].GetHandler() != "h1" || !tasks[0].GetEnabled() || tasks[0].GetTriggerSummary() != "交易日 14:57 (Asia/Shanghai)" ||
		tasks[0].NextRunNs == nil || tasks[0].GetNextRunNs() != 2_000 {
		t.Errorf("a-task 字段不符: %v", tasks[0])
	}
	if tasks[1].NextRunNs == nil || tasks[1].GetNextRunNs() != 1_000 || tasks[1].GetTriggerSummary() != "一次性 2026-12-31 10:00" {
		t.Errorf("b-task 字段不符: %v", tasks[1])
	}
	for _, i := range []int{2, 3, 4, 5} {
		if tasks[i].NextRunNs != nil {
			t.Errorf("%s 的 next_run_ns 必须留空（不能是 0），实际 %d", tasks[i].GetId(), tasks[i].GetNextRunNs())
		}
	}
	if tasks[2].GetEnabled() {
		t.Errorf("c-disabled 应为未启用")
	}
}

func TestListTasksEmptyAndErrors(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	ctx := context.Background()
	resp, err := c.ListTasks(ctx, connect.NewRequest(&kernelv1.ListTasksRequest{}))
	if err != nil || len(resp.Msg.GetTasks()) != 0 {
		t.Fatalf("没有任务: %v, %v", resp, err)
	}
	for name, tc := range map[string]struct {
		err  error
		want connect.Code
	}{
		"I/O 错误":     {errors.New("sqlite: 内部细节 /secret/path"), connect.CodeInternal},
		"错误包装了未找到":   {fmt.Errorf("读任务: %w", ErrNotFound), connect.CodeInternal}, // 列表本身没有“目标”，未找到不能冒充 NotFound
		"错误包装了参数不合法": {fmt.Errorf("读任务: %w", ErrInvalidArgument), connect.CodeInternal},
		"取消":         {context.Canceled, connect.CodeCanceled},
		"超时":         {fmt.Errorf("x: %w", context.DeadlineExceeded), connect.CodeCanceled},
	} {
		e.src.mu.Lock()
		e.src.err = tc.err
		e.src.mu.Unlock()
		_, err := c.ListTasks(ctx, connect.NewRequest(&kernelv1.ListTasksRequest{}))
		wantCode(t, err, tc.want)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("%s：错误信息泄露内部细节: %v", name, err)
		}
	}
}

func TestListTaskRunsLimitAndArguments(t *testing.T) {
	cases := []struct {
		name      string
		taskID    string
		limit     int32
		wantCode  connect.Code // 0 表示成功
		wantLimit int          // 成功时数据来源收到的 limit
	}{
		{"默认", "t1", 0, 0, 50},
		{"最小", "t1", 1, 0, 1},
		{"中间", "t1", 123, 0, 123},
		{"上限", "t1", 500, 0, 500},
		{"越界 501", "t1", 501, connect.CodeInvalidArgument, 0},
		{"越界 -1", "t1", -1, connect.CodeInvalidArgument, 0},
		{"越界 极大", "t1", 1 << 30, connect.CodeInvalidArgument, 0},
		{"越界 极小", "t1", -1 << 31, connect.CodeInvalidArgument, 0},
		{"task_id 为空", "", 10, connect.CodeInvalidArgument, 0},
		{"task_id 为空且 limit 越界", "", -1, connect.CodeInvalidArgument, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, nil)
			_, err := e.client().ListTaskRuns(context.Background(), connect.NewRequest(&kernelv1.ListTaskRunsRequest{TaskId: c.taskID, Limit: c.limit}))
			if c.wantCode != 0 {
				wantCode(t, err, c.wantCode)
				if e.src.calls != 0 {
					t.Errorf("参数不合法时不应触达数据来源，调用了 %d 次", e.src.calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("ListTaskRuns: %v", err)
			}
			if e.src.gotRunsTaskID != c.taskID || e.src.gotRunsLimit != c.wantLimit {
				t.Errorf("数据来源收到 (%q, %d)，期望 (%q, %d)", e.src.gotRunsTaskID, e.src.gotRunsLimit, c.taskID, c.wantLimit)
			}
		})
	}
}

func TestListTaskRunsResultAndErrors(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	ctx := context.Background()
	req := func() *connect.Request[kernelv1.ListTaskRunsRequest] {
		return connect.NewRequest(&kernelv1.ListTaskRunsRequest{TaskId: "t1", Limit: 10})
	}
	e.src.taskRuns = []TaskRun{
		{RunID: "r3", ScheduledForNs: 300, FinishedAtNs: i64(300), Status: "skipped", Reason: "gate_denied: halted"}, // 没有开始时刻
		{RunID: "r2", ScheduledForNs: 200, StartedAtNs: i64(201), Status: "running"},                                 // 没有结束时刻
		{RunID: "r1", ScheduledForNs: 100, StartedAtNs: i64(0), FinishedAtNs: i64(0), Status: "future_status"},       // 显式的 0 是值，不能被当成“没有”
	}
	resp, err := c.ListTaskRuns(ctx, req())
	if err != nil {
		t.Fatalf("ListTaskRuns: %v", err)
	}
	runs := resp.Msg.GetRuns()
	if len(runs) != 3 || runs[0].GetRunId() != "r3" || runs[1].GetRunId() != "r2" || runs[2].GetRunId() != "r1" {
		t.Fatalf("应保持数据来源给出的倒序: %v", runs)
	}
	if runs[0].StartedAtNs != nil || runs[0].FinishedAtNs == nil || runs[0].GetFinishedAtNs() != 300 ||
		runs[0].GetStatus() != "skipped" || runs[0].GetReason() != "gate_denied: halted" || runs[0].GetScheduledForNs() != 300 {
		t.Errorf("r3 字段不符: %v", runs[0])
	}
	if runs[1].StartedAtNs == nil || runs[1].GetStartedAtNs() != 201 || runs[1].FinishedAtNs != nil || runs[1].GetStatus() != "running" {
		t.Errorf("r2 字段不符: %v", runs[1])
	}
	if runs[2].StartedAtNs == nil || runs[2].FinishedAtNs == nil || runs[2].GetStatus() != "future_status" {
		t.Errorf("r1 的 0 值时刻应保留、状态应原样透传: %v", runs[2])
	}

	// 没有运行记录：成功返回空列表。
	e.src.taskRuns = nil
	if resp, err := c.ListTaskRuns(ctx, req()); err != nil || len(resp.Msg.GetRuns()) != 0 {
		t.Fatalf("没有记录: %v, %v", resp, err)
	}

	for name, tc := range map[string]struct {
		err  error
		want connect.Code
	}{
		"不存在":        {ErrNotFound, connect.CodeNotFound},
		"包装的不存在":     {fmt.Errorf("scheduler: 目标不存在 /secret/path: %w", ErrNotFound), connect.CodeNotFound},
		"task_id 非法": {fmt.Errorf("x: %w", ErrInvalidArgument), connect.CodeInvalidArgument},
		"I/O 错误":     {errors.New("sqlite: 内部细节 /secret/path"), connect.CodeInternal},
		"取消":         {context.Canceled, connect.CodeCanceled},
	} {
		e.src.mu.Lock()
		e.src.err = tc.err
		e.src.mu.Unlock()
		_, err := c.ListTaskRuns(ctx, req())
		wantCode(t, err, tc.want)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("%s：错误信息不应回显数据来源的原文: %v", name, err)
		}
	}

	// 数据来源违约返回了超过 limit 条：按内部错误处理，不静默放大响应。
	e.src.mu.Lock()
	e.src.err = nil
	e.src.taskRuns = []TaskRun{{RunID: "a", Status: "missed"}, {RunID: "b", Status: "missed"}}
	e.src.mu.Unlock()
	_, err = c.ListTaskRuns(ctx, connect.NewRequest(&kernelv1.ListTaskRunsRequest{TaskId: "t1", Limit: 1}))
	wantCode(t, err, connect.CodeInternal)
}

func TestListAuditArgumentsTable(t *testing.T) {
	cases := []struct {
		name      string
		req       *kernelv1.ListAuditRequest
		wantCode  connect.Code // 0 表示成功
		wantAfter int64
		wantLimit int
		wantDesc  bool
	}{
		{name: "默认", req: &kernelv1.ListAuditRequest{}, wantLimit: 100},
		{name: "升序带游标", req: &kernelv1.ListAuditRequest{AfterSeq: 42, Limit: 7}, wantAfter: 42, wantLimit: 7},
		{name: "上限", req: &kernelv1.ListAuditRequest{Limit: 1000}, wantLimit: 1000},
		{name: "最小", req: &kernelv1.ListAuditRequest{Limit: 1}, wantLimit: 1},
		{name: "降序忽略 after_seq", req: &kernelv1.ListAuditRequest{AfterSeq: 42, Limit: 5, Descending: true}, wantAfter: 0, wantLimit: 5, wantDesc: true},
		{name: "降序默认 limit", req: &kernelv1.ListAuditRequest{Descending: true}, wantLimit: 100, wantDesc: true},
		{name: "越界 1001", req: &kernelv1.ListAuditRequest{Limit: 1001}, wantCode: connect.CodeInvalidArgument},
		{name: "越界 -1", req: &kernelv1.ListAuditRequest{Limit: -1}, wantCode: connect.CodeInvalidArgument},
		{name: "降序越界", req: &kernelv1.ListAuditRequest{Limit: 1001, Descending: true}, wantCode: connect.CodeInvalidArgument},
		{name: "after_seq 为负", req: &kernelv1.ListAuditRequest{AfterSeq: -1}, wantCode: connect.CodeInvalidArgument},
		{name: "降序时 after_seq 为负也拒绝", req: &kernelv1.ListAuditRequest{AfterSeq: -1, Descending: true}, wantCode: connect.CodeInvalidArgument},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, nil)
			_, err := e.client().ListAudit(context.Background(), connect.NewRequest(c.req))
			if c.wantCode != 0 {
				wantCode(t, err, c.wantCode)
				if e.src.calls != 0 {
					t.Errorf("参数不合法时不应触达数据来源，调用了 %d 次", e.src.calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("ListAudit: %v", err)
			}
			if e.src.gotAuditAfter != c.wantAfter || e.src.gotAuditLimit != c.wantLimit || e.src.gotAuditDesc != c.wantDesc {
				t.Errorf("数据来源收到 (%d, %d, %v)，期望 (%d, %d, %v)", e.src.gotAuditAfter, e.src.gotAuditLimit, e.src.gotAuditDesc, c.wantAfter, c.wantLimit, c.wantDesc)
			}
		})
	}
}

func TestListAuditResultAndErrors(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	ctx := context.Background()
	e.src.records = []AuditRecord{
		{Seq: 7, TsNs: 700, Actor: "user", Action: "kernel.halt", Payload: []byte(`{"client":"cli","reason":"手动"}`), Hash: []byte{0x00, 0xab, 0xff}},
		{Seq: 6, TsNs: 600, Actor: "kernel", Action: "kernel.start", Payload: []byte(`{}`), Hash: []byte{0x01}},
	}
	resp, err := c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{Descending: true}))
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	recs := resp.Msg.GetRecords()
	if len(recs) != 2 || recs[0].GetSeq() != 7 || recs[1].GetSeq() != 6 {
		t.Fatalf("应保持数据来源给出的顺序: %v", recs)
	}
	r := recs[0]
	if r.GetTsNs() != 700 || r.GetActor() != "user" || r.GetAction() != "kernel.halt" || r.GetPayloadJson() != `{"client":"cli","reason":"手动"}` || r.GetHashHex() != "00abff" {
		t.Errorf("记录字段不符: %v", r)
	}

	e.src.records = nil
	if resp, err := c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{})); err != nil || len(resp.Msg.GetRecords()) != 0 {
		t.Fatalf("空链: %v, %v", resp, err)
	}

	for name, tc := range map[string]struct {
		err  error
		want connect.Code
	}{
		"I/O 错误":    {errors.New("sqlite: 内部细节 /secret/path"), connect.CodeInternal},
		"来源声称参数不合法": {fmt.Errorf("x: %w", ErrInvalidArgument), connect.CodeInternal}, // 参数已由服务端校验，来源再报不合法属于内部错误
		"来源声称不存在":   {fmt.Errorf("x: %w", ErrNotFound), connect.CodeInternal},
		"取消":        {context.Canceled, connect.CodeCanceled},
		"超时":        {context.DeadlineExceeded, connect.CodeCanceled},
	} {
		e.src.mu.Lock()
		e.src.err = tc.err
		e.src.mu.Unlock()
		_, err := c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{}))
		wantCode(t, err, tc.want)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("%s：错误信息泄露内部细节: %v", name, err)
		}
	}

	e.src.mu.Lock()
	e.src.err = nil
	e.src.records = []AuditRecord{{Seq: 1, Hash: []byte{1}}, {Seq: 2, Hash: []byte{2}}}
	e.src.mu.Unlock()
	_, err = c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{Limit: 1}))
	wantCode(t, err, connect.CodeInternal)
}

func TestVerifyAudit(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	ctx := context.Background()
	verify := func() (*kernelv1.VerifyAuditResponse, error) {
		resp, err := c.VerifyAudit(ctx, connect.NewRequest(&kernelv1.VerifyAuditRequest{}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}

	// 空链通过：链尾哈希为空串。
	e.src.verify = AuditVerification{Valid: true}
	m, err := verify()
	if err != nil || !m.GetValid() || m.GetRecordCount() != 0 || m.GetTailSeq() != 0 || m.GetTailHashHex() != "" || m.GetFailedSeq() != 0 || m.GetReason() != "" {
		t.Fatalf("空链: %v, %v", m, err)
	}

	// 校验通过。
	e.src.verify = AuditVerification{Valid: true, RecordCount: 9, TailSeq: 9, TailHash: []byte{0xde, 0xad}}
	m, err = verify()
	if err != nil || !m.GetValid() || m.GetRecordCount() != 9 || m.GetTailSeq() != 9 || m.GetTailHashHex() != "dead" || m.GetFailedSeq() != 0 || m.GetReason() != "" {
		t.Fatalf("通过: %v, %v", m, err)
	}

	// 链校验失败是正常响应（valid=false），不是 RPC 错误。
	e.src.verify = AuditVerification{Valid: false, RecordCount: 9, TailSeq: 9, TailHash: []byte{0xbe, 0xef}, FailedSeq: 4, Reason: "hash_mismatch"}
	m, err = verify()
	if err != nil {
		t.Fatalf("链校验失败不应是 RPC 错误: %v", err)
	}
	if m.GetValid() || m.GetFailedSeq() != 4 || m.GetReason() != "hash_mismatch" || m.GetRecordCount() != 9 || m.GetTailSeq() != 9 || m.GetTailHashHex() != "beef" {
		t.Fatalf("失败响应字段不符: %v", m)
	}

	// 只有 I/O 错误才是 CodeInternal，且不回显细节；取消映射为 Canceled。
	for _, tc := range []struct {
		err  error
		want connect.Code
	}{
		{errors.New("sqlite: 内部细节 /secret/path"), connect.CodeInternal},
		{context.Canceled, connect.CodeCanceled},
	} {
		e.src.mu.Lock()
		e.src.err = tc.err
		e.src.mu.Unlock()
		_, err = verify()
		wantCode(t, err, tc.want)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("错误信息泄露内部细节: %v", err)
		}
	}
}

func TestGetHalt(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	ctx := context.Background()
	resp, err := c.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{}))
	if err != nil {
		t.Fatalf("GetHalt: %v", err)
	}
	h := resp.Msg.GetHalt()
	if h == nil || h.GetHalted() || h.GetSinceNs() != 0 || h.GetReason() != "" || h.GetByClient() != "" {
		t.Fatalf("未急停: %v", resp.Msg)
	}

	e.src.mu.Lock()
	e.src.halt = HaltState{Halted: true, SinceNs: 123, Reason: "手动急停", ByClient: "tui"}
	e.src.mu.Unlock()
	resp, err = c.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{}))
	if err != nil {
		t.Fatalf("GetHalt: %v", err)
	}
	if h := resp.Msg.GetHalt(); !h.GetHalted() || h.GetSinceNs() != 123 || h.GetReason() != "手动急停" || h.GetByClient() != "tui" {
		t.Fatalf("已急停: %v", resp.Msg)
	}

	// 与 GetStatus 里的急停状态同源。
	st, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil || st.Msg.GetHalt().GetSinceNs() != 123 {
		t.Fatalf("GetStatus 的急停状态应一致: %v, %v", st, err)
	}
}

// 只读 RPC 与其余方法同样先鉴权：没有 Token 时都是 Unauthenticated，不会触达数据来源。
func TestReadRPCsRequireToken(t *testing.T) {
	e := newEnv(t, nil)
	c := e.clientWith(httpClient(false, nil))
	ctx := context.Background()
	calls := map[string]func() error{
		"ListPlugins": func() error {
			_, err := c.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{}))
			return err
		},
		"ListTasks": func() error { _, err := c.ListTasks(ctx, connect.NewRequest(&kernelv1.ListTasksRequest{})); return err },
		"ListTaskRuns": func() error {
			_, err := c.ListTaskRuns(ctx, connect.NewRequest(&kernelv1.ListTaskRunsRequest{TaskId: "t"}))
			return err
		},
		"ListAudit": func() error { _, err := c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{})); return err },
		"VerifyAudit": func() error {
			_, err := c.VerifyAudit(ctx, connect.NewRequest(&kernelv1.VerifyAuditRequest{}))
			return err
		},
		"GetHalt": func() error { _, err := c.GetHalt(ctx, connect.NewRequest(&kernelv1.GetHaltRequest{})); return err },
	}
	for name, call := range calls {
		if err := call(); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s: err = %v，期望 CodeUnauthenticated", name, err)
		}
	}
	if e.src.calls != 0 {
		t.Errorf("未鉴权的请求不应触达数据来源，调用了 %d 次", e.src.calls)
	}
}
