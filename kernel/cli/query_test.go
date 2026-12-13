package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// ---- 假内核：只读 / 插件操作 RPC ----

func (f *fakeKernel) record(m proto.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, m)
	return f.rpcErr
}

func (f *fakeKernel) requests() []proto.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *fakeKernel) ListPlugins(_ context.Context, r *connect.Request[kernelv1.ListPluginsRequest]) (*connect.Response[kernelv1.ListPluginsResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.ListPluginsResponse{Plugins: f.plugins}), nil
}

func (f *fakeKernel) findPlugin(name string) (*kernelv1.PluginInfo, error) {
	for _, p := range f.plugins {
		if p.Name == name {
			return p, nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, errors.New("插件不存在"))
}

func (f *fakeKernel) StartPlugin(_ context.Context, r *connect.Request[kernelv1.StartPluginRequest]) (*connect.Response[kernelv1.StartPluginResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	p, err := f.findPlugin(r.Msg.Name)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.StartPluginResponse{Plugin: p}), nil
}

func (f *fakeKernel) StopPlugin(_ context.Context, r *connect.Request[kernelv1.StopPluginRequest]) (*connect.Response[kernelv1.StopPluginResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	p, err := f.findPlugin(r.Msg.Name)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.StopPluginResponse{Plugin: p}), nil
}

func (f *fakeKernel) PausePlugin(_ context.Context, r *connect.Request[kernelv1.PausePluginRequest]) (*connect.Response[kernelv1.PausePluginResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	p, err := f.findPlugin(r.Msg.Name)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.PausePluginResponse{Plugin: p}), nil
}

func (f *fakeKernel) ListTasks(_ context.Context, r *connect.Request[kernelv1.ListTasksRequest]) (*connect.Response[kernelv1.ListTasksResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.ListTasksResponse{Tasks: f.tasks}), nil
}

func (f *fakeKernel) ListTaskRuns(_ context.Context, r *connect.Request[kernelv1.ListTaskRunsRequest]) (*connect.Response[kernelv1.ListTaskRunsResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.ListTaskRunsResponse{Runs: f.runs}), nil
}

// ListAudit 按契约实现 descending：忽略 after_seq，返回链尾最新的 limit 条且最新在前；非 descending 返回错误（tail 不应走到那里）。
func (f *fakeKernel) ListAudit(_ context.Context, r *connect.Request[kernelv1.ListAuditRequest]) (*connect.Response[kernelv1.ListAuditResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	if !r.Msg.Descending {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tail 必须以 descending 读取"))
	}
	limit := int(r.Msg.Limit)
	if limit == 0 {
		limit = 100
	}
	recs := slices.Clone(f.audit)
	slices.Reverse(recs)
	if len(recs) > limit {
		recs = recs[:limit]
	}
	return connect.NewResponse(&kernelv1.ListAuditResponse{Records: recs}), nil
}

func (f *fakeKernel) VerifyAudit(_ context.Context, r *connect.Request[kernelv1.VerifyAuditRequest]) (*connect.Response[kernelv1.VerifyAuditResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(f.verify), nil
}

// ---- 测试数据 ----

var (
	t0 = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	// local 把固定时刻格式化成与命令一致的本机时区时间戳。
	local = func(t time.Time) string { return t.Local().Format(timeLayout) }
)

func samplePlugins() []*kernelv1.PluginInfo {
	return []*kernelv1.PluginInfo{
		{Name: "alpha", PluginId: "com.example.alpha", State: kernelv1.PluginState_PLUGIN_STATE_ACTIVE},
		{Name: "beta", PluginId: "com.example.beta", State: kernelv1.PluginState_PLUGIN_STATE_OFF, Disabled: true, Reason: "用户停用"},
		{Name: "broken", State: kernelv1.PluginState_PLUGIN_STATE_FAILED, Reason: "清单损坏"},
		{Name: "gamma", PluginId: "com.example.gamma", State: kernelv1.PluginState_PLUGIN_STATE_PAUSED, AutoPaused: true, Reason: "连续异常"},
	}
}

// 假内核加载好样例数据，并给出数据目录。
func queryDir(t *testing.T) (string, *fakeKernel) {
	t.Helper()
	dir, fk := stateDir(t)
	fk.plugins = samplePlugins()
	fk.tasks = []*kernelv1.TaskInfo{
		{Id: "daily-report", Handler: "report.run", Enabled: true, TriggerSummary: "cron 0 9 * * *", NextRunNs: proto.Int64(t0.UnixNano())},
		{Id: "paused-job", Handler: "job.run", Enabled: false, TriggerSummary: "every 5m"},
	}
	fk.runs = []*kernelv1.TaskRun{
		{RunId: "r2", ScheduledForNs: t0.UnixNano(), StartedAtNs: proto.Int64(t0.Add(time.Second).UnixNano()), Status: "running"},
		{RunId: "r1", ScheduledForNs: t0.Add(-time.Hour).UnixNano(), StartedAtNs: proto.Int64(t0.Add(-time.Hour).UnixNano()), FinishedAtNs: proto.Int64(t0.Add(-time.Hour + time.Second).UnixNano()), Status: "succeeded"},
		{RunId: "r0", ScheduledForNs: t0.Add(-2 * time.Hour).UnixNano(), Status: "skipped", Reason: "gate_denied: halted"},
	}
	for i := int64(1); i <= 5; i++ {
		fk.audit = append(fk.audit, &kernelv1.AuditRecord{
			Seq: i, TsNs: t0.Add(time.Duration(i) * time.Minute).UnixNano(), Actor: "kernel", Action: "kernel.start",
			PayloadJson: `{"n":` + string(rune('0'+i)) + `}`, HashHex: strings.Repeat("ab", 32),
		})
	}
	fk.verify = &kernelv1.VerifyAuditResponse{Valid: true, RecordCount: 5, TailSeq: 5, TailHashHex: strings.Repeat("ab", 32)}
	return dir, fk
}

// cols 按列宽 w 左对齐拼出一行表格（最后一列不补齐）；列宽 = 该列最长内容 + 2 个空格，由调用方给出。
func cols(w []int, cells ...string) string {
	var b strings.Builder
	for i, c := range cells {
		b.WriteString(c)
		if i < len(cells)-1 {
			b.WriteString(strings.Repeat(" ", w[i]-len([]rune(c))))
		}
	}
	return b.String() + "\n"
}

// jsonOf 把消息渲染成与命令输出等价的规整 JSON，供与 --json 输出逐字比较。
func jsonOf(t *testing.T, m proto.Message) string {
	t.Helper()
	var b strings.Builder
	if err := writeJSON(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// parseInto 断言 --json 输出是单个可还原的 protojson 文档。
func parseInto(t *testing.T, out string, m proto.Message) {
	t.Helper()
	if err := protojson.Unmarshal([]byte(out), m); err != nil {
		t.Fatalf("输出不是合法的 protojson 文档: %v\n%s", err, out)
	}
	if !strings.HasSuffix(out, "}\n") || strings.Count(out, "\n{") != 0 {
		t.Errorf("应恰有一个以换行结尾的 JSON 文档:\n%q", out)
	}
}

// ---- plugin ----

func TestPluginListHuman(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "plugin", "list")
	if r.err != nil || r.stderr != "" {
		t.Fatalf("plugin list = %+v", r)
	}
	want := "NAME    PLUGIN ID          STATE         DISABLED  REASON\n" +
		"alpha   com.example.alpha  active        no        -\n" +
		"beta    com.example.beta   off           yes       用户停用\n" +
		"broken  -                  failed        no        清单损坏\n" +
		"gamma   com.example.gamma  paused(auto)  no        连续异常\n"
	if r.stdout != want {
		t.Errorf("plugin list 输出:\n%s\n期望:\n%s", r.stdout, want)
	}
	if reqs := fk.requests(); len(reqs) != 1 {
		t.Errorf("请求 = %v，期望恰好一次 ListPlugins", reqs)
	}
}

func TestPluginListJSON(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "plugin", "list", "--json")
	if r.err != nil || r.stderr != "" {
		t.Fatalf("plugin list --json = %+v", r)
	}
	var got kernelv1.ListPluginsResponse
	parseInto(t, r.stdout, &got)
	if !proto.Equal(&got, &kernelv1.ListPluginsResponse{Plugins: fk.plugins}) {
		t.Errorf("还原的消息 = %v", &got)
	}
	if !strings.Contains(r.stdout, `"plugin_id"`) || !strings.Contains(r.stdout, `"consecutive_failures": 0`) {
		t.Errorf("JSON 应使用 proto 字段名并输出零值:\n%s", r.stdout)
	}
}

func TestPluginListEmpty(t *testing.T) {
	dir, fk := queryDir(t)
	fk.plugins = nil
	if r := exec(t, Env{}, "--data-dir", dir, "plugin", "list"); r.err != nil || r.stdout != "没有插件\n" {
		t.Errorf("plugin list（空）= %+v", r)
	}
}

// 服务端文本里的控制字符（换行、终端转义）不能打乱表格或控制终端。
func TestPluginListEscapesControlChars(t *testing.T) {
	dir, fk := queryDir(t)
	fk.plugins = []*kernelv1.PluginInfo{{Name: "evil", State: kernelv1.PluginState_PLUGIN_STATE_FAILED, Reason: "boom\n\x1b[2Jclear\ttab\u2028"}}
	r := exec(t, Env{}, "--data-dir", dir, "plugin", "list")
	if r.err != nil {
		t.Fatalf("%+v", r)
	}
	if strings.ContainsAny(r.stdout, "\x1b\t\u2028") || strings.Count(r.stdout, "\n") != 2 {
		t.Errorf("输出含未转义的控制字符或多余换行: %q", r.stdout)
	}
	if !strings.Contains(r.stdout, `boom\x0a\x1b[2Jclear\x09tab\u2028`) {
		t.Errorf("控制字符应转义为可见形式: %q", r.stdout)
	}
}

func TestPluginUnknownStateIsUnknown(t *testing.T) {
	dir, fk := queryDir(t)
	fk.plugins = []*kernelv1.PluginInfo{{Name: "x", State: kernelv1.PluginState(99)}}
	r := exec(t, Env{}, "--data-dir", dir, "plugin", "list")
	if !strings.Contains(r.stdout, "unknown") {
		t.Errorf("未知状态应展示为 unknown: %q", r.stdout)
	}
}

func TestPluginOps(t *testing.T) {
	type op struct {
		verb string
		req  func(name string) proto.Message
		resp func(p *kernelv1.PluginInfo) proto.Message
	}
	ops := []op{
		{"start", func(n string) proto.Message { return &kernelv1.StartPluginRequest{Name: n} },
			func(p *kernelv1.PluginInfo) proto.Message { return &kernelv1.StartPluginResponse{Plugin: p} }},
		{"stop", func(n string) proto.Message { return &kernelv1.StopPluginRequest{Name: n} },
			func(p *kernelv1.PluginInfo) proto.Message { return &kernelv1.StopPluginResponse{Plugin: p} }},
		{"pause", func(n string) proto.Message { return &kernelv1.PausePluginRequest{Name: n} },
			func(p *kernelv1.PluginInfo) proto.Message { return &kernelv1.PausePluginResponse{Plugin: p} }},
	}
	for _, o := range ops {
		t.Run(o.verb+"/人类输出", func(t *testing.T) {
			dir, fk := queryDir(t)
			r := exec(t, Env{}, "--data-dir", dir, "plugin", o.verb, "beta")
			want := "NAME  PLUGIN ID         STATE  DISABLED  REASON\nbeta  com.example.beta  off    yes       用户停用\n"
			if r.err != nil || r.stderr != "" || r.stdout != want {
				t.Errorf("plugin %s = %+v\n期望输出:\n%s", o.verb, r, want)
			}
			reqs := fk.requests()
			if len(reqs) != 1 || !proto.Equal(reqs[0], o.req("beta")) {
				t.Errorf("请求 = %v，期望 %v", reqs, o.req("beta"))
			}
			fk.mu.Lock()
			defer fk.mu.Unlock()
			if len(fk.clients) != 1 || fk.clients[0] != "cli" {
				t.Errorf("客户端类型 = %q，期望 cli", fk.clients)
			}
		})
		t.Run(o.verb+"/json", func(t *testing.T) {
			dir, fk := queryDir(t)
			r := exec(t, Env{}, "--json", "--data-dir", dir, "plugin", o.verb, "beta")
			if r.err != nil || r.stderr != "" {
				t.Fatalf("%+v", r)
			}
			if want := jsonOf(t, o.resp(fk.plugins[1])); r.stdout != want {
				t.Errorf("--json 输出:\n%s\n期望（对应响应消息）:\n%s", r.stdout, want)
			}
		})
		t.Run(o.verb+"/错误是运行期错误", func(t *testing.T) {
			for _, code := range []connect.Code{connect.CodeNotFound, connect.CodeFailedPrecondition, connect.CodeInternal} {
				dir, fk := queryDir(t)
				fk.rpcErr = connect.NewError(code, errors.New("内核说不行"))
				r := exec(t, Env{}, "--data-dir", dir, "plugin", o.verb, "beta")
				if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "内核说不行") || !strings.Contains(r.err.Error(), "beta") {
					t.Errorf("plugin %s（%v）= %+v", o.verb, code, r)
				}
			}
		})
		t.Run(o.verb+"/插件不存在", func(t *testing.T) {
			dir, _ := queryDir(t)
			r := exec(t, Env{}, "--data-dir", dir, "plugin", o.verb, "nope")
			if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "插件不存在") {
				t.Errorf("= %+v", r)
			}
		})
		t.Run(o.verb+"/用法错误不发请求", func(t *testing.T) {
			for _, args := range [][]string{{"plugin", o.verb}, {"plugin", o.verb, "a", "b"}, {"plugin", o.verb, ""}, {"plugin", o.verb, "  "}} {
				dir, fk := queryDir(t)
				r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...)
				if r.code != 2 || r.stdout != "" {
					t.Errorf("%q = %+v，期望退出码 2 且 stdout 为空", args, r)
				}
				if n := len(fk.requests()); n != 0 {
					t.Errorf("%q 不应向内核发请求，实际 %d 次", args, n)
				}
			}
		})
	}
}

func TestPluginBareAndUnknownSubcommand(t *testing.T) {
	dir, fk := queryDir(t)
	for _, args := range [][]string{{"plugin"}, {"plugin", "bogus"}, {"plugin", "list", "extra"}, {"task"}, {"task", "bogus"}, {"audit"}, {"audit", "bogus"}} {
		r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...)
		if r.code != 2 || r.stdout != "" {
			t.Errorf("%q = %+v，期望退出码 2 且 stdout 为空", args, r)
		}
	}
	if n := len(fk.requests()); n != 0 {
		t.Errorf("用法错误不应发请求，实际 %d 次", n)
	}
}

// ---- task ----

func TestTaskListHuman(t *testing.T) {
	dir, _ := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "task", "list")
	if r.err != nil || r.stderr != "" {
		t.Fatalf("task list = %+v", r)
	}
	w := []int{14, 12, 9, 28}
	want := cols(w, "ID", "HANDLER", "ENABLED", "NEXT RUN", "TRIGGER") +
		cols(w, "daily-report", "report.run", "yes", local(t0), "cron 0 9 * * *") +
		cols(w, "paused-job", "job.run", "no", "-", "every 5m")
	if r.stdout != want {
		t.Errorf("task list 输出:\n%s\n期望:\n%s", r.stdout, want)
	}
}

func TestTaskListJSONAndEmpty(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "task", "list", "--json")
	var got kernelv1.ListTasksResponse
	parseInto(t, r.stdout, &got)
	if !proto.Equal(&got, &kernelv1.ListTasksResponse{Tasks: fk.tasks}) {
		t.Errorf("还原的消息 = %v", &got)
	}
	// 未设置的可选时刻在 JSON 里不能被编成 0。
	if got.Tasks[1].NextRunNs != nil {
		t.Errorf("未设置的 next_run_ns 被还原成 %v", *got.Tasks[1].NextRunNs)
	}
	fk.tasks = nil
	if r := exec(t, Env{}, "--data-dir", dir, "task", "list"); r.err != nil || r.stdout != "没有任务\n" {
		t.Errorf("task list（空）= %+v", r)
	}
}

func TestTaskRuns(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "task", "runs", "daily-report", "--limit", "3")
	if r.err != nil || r.stderr != "" {
		t.Fatalf("task runs = %+v", r)
	}
	w := []int{8, 11, 28, 28, 28}
	want := cols(w, "RUN ID", "STATUS", "SCHEDULED", "STARTED", "FINISHED", "REASON") +
		cols(w, "r2", "running", local(t0), local(t0.Add(time.Second)), "-", "-") +
		cols(w, "r1", "succeeded", local(t0.Add(-time.Hour)), local(t0.Add(-time.Hour)), local(t0.Add(-time.Hour+time.Second)), "-") +
		cols(w, "r0", "skipped", local(t0.Add(-2*time.Hour)), "-", "-", "gate_denied: halted")
	if r.stdout != want {
		t.Errorf("task runs 输出:\n%s\n期望:\n%s", r.stdout, want)
	}
	reqs := fk.requests()
	if len(reqs) != 1 || !proto.Equal(reqs[0], &kernelv1.ListTaskRunsRequest{TaskId: "daily-report", Limit: 3}) {
		t.Errorf("请求 = %v", reqs)
	}
	// 不给 --limit 时发 0（内核默认值）；--limit 放在任务 ID 之前也可以。
	exec(t, Env{}, "--data-dir", dir, "task", "runs", "daily-report")
	exec(t, Env{}, "--data-dir", dir, "task", "runs", "--limit", "7", "daily-report")
	reqs = fk.requests()
	if len(reqs) != 3 || reqs[1].(*kernelv1.ListTaskRunsRequest).Limit != 0 || reqs[2].(*kernelv1.ListTaskRunsRequest).Limit != 7 {
		t.Errorf("请求 = %v", reqs)
	}
}

func TestTaskRunsJSON(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--json", "--data-dir", dir, "task", "runs", "daily-report")
	var got kernelv1.ListTaskRunsResponse
	parseInto(t, r.stdout, &got)
	if !proto.Equal(&got, &kernelv1.ListTaskRunsResponse{Runs: fk.runs}) {
		t.Errorf("还原的消息 = %v", &got)
	}
	if got.Runs[0].FinishedAtNs != nil || got.Runs[2].StartedAtNs != nil {
		t.Errorf("未设置的可选时刻被还原成了值")
	}
	fk.runs = nil
	if r := exec(t, Env{}, "--data-dir", dir, "task", "runs", "daily-report"); r.err != nil || r.stdout != "没有运行记录\n" {
		t.Errorf("task runs（空）= %+v", r)
	}
}

func TestTaskRunsErrors(t *testing.T) {
	dir, fk := queryDir(t)
	for _, args := range [][]string{
		{"task", "runs"}, {"task", "runs", "a", "b"}, {"task", "runs", ""}, {"task", "runs", " \t"},
		{"task", "runs", "a", "--limit", "x"}, {"task", "runs", "a", "--limit", "99999999999"}, {"task", "runs", "a", "--limit"},
	} {
		r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...)
		if r.code != 2 || r.stdout != "" {
			t.Errorf("%q = %+v，期望退出码 2 且 stdout 为空", args, r)
		}
	}
	if n := len(fk.requests()); n != 0 {
		t.Errorf("用法错误不应发请求，实际 %d 次", n)
	}
	// 越界与不存在由内核裁决：运行期错误，错误信息带原因与任务 ID。
	for _, code := range []connect.Code{connect.CodeInvalidArgument, connect.CodeNotFound} {
		fk.rpcErr = connect.NewError(code, errors.New("内核说不行"))
		r := exec(t, Env{}, "--data-dir", dir, "task", "runs", "nope", "--limit", "-1")
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "内核说不行") || !strings.Contains(r.err.Error(), "nope") {
			t.Errorf("task runs（%v）= %+v", code, r)
		}
	}
	reqs := fk.requests()
	if last := reqs[len(reqs)-1].(*kernelv1.ListTaskRunsRequest); last.Limit != -1 {
		t.Errorf("负的 --limit 应原样交给内核裁决，实际发出 %d", last.Limit)
	}
}

// ---- audit ----

const auditHash = "abababababababababababababababababababababababababababababababab"

func TestAuditTailAscending(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "audit", "tail", "--limit", "3")
	if r.err != nil || r.stderr != "" {
		t.Fatalf("audit tail = %+v", r)
	}
	// 内核按最新在前返回 5、4、3；输出必须是 seq 升序 3、4、5。
	w := []int{5, 28, 8, 14}
	want := cols(w, "SEQ", "TIME", "ACTOR", "ACTION", "PAYLOAD") +
		cols(w, "3", local(t0.Add(3*time.Minute)), "kernel", "kernel.start", `{"n":3}`) +
		cols(w, "4", local(t0.Add(4*time.Minute)), "kernel", "kernel.start", `{"n":4}`) +
		cols(w, "5", local(t0.Add(5*time.Minute)), "kernel", "kernel.start", `{"n":5}`)
	if r.stdout != want {
		t.Errorf("audit tail 输出:\n%s\n期望:\n%s", r.stdout, want)
	}
	reqs := fk.requests()
	if len(reqs) != 1 || !proto.Equal(reqs[0], &kernelv1.ListAuditRequest{Limit: 3, Descending: true}) {
		t.Errorf("请求 = %v，期望 descending=true、limit=3、不带 after_seq", reqs)
	}
	// 不给 --limit 时发 20（Issue #63 规格：audit tail 默认最新 20 条，不是内核 ListAudit 的默认 100）。
	exec(t, Env{}, "--data-dir", dir, "audit", "tail")
	if reqs = fk.requests(); !proto.Equal(reqs[1], &kernelv1.ListAuditRequest{Limit: 20, Descending: true}) {
		t.Errorf("请求 = %v，期望省略 --limit 时 limit=20", reqs[1])
	}
	// 显式 --limit 0 仍原样交给内核裁决（不被 CLI 默认值吞掉）。
	exec(t, Env{}, "--data-dir", dir, "audit", "tail", "--limit", "0")
	if reqs = fk.requests(); !proto.Equal(reqs[2], &kernelv1.ListAuditRequest{Descending: true}) {
		t.Errorf("请求 = %v，期望显式 --limit 0 原样发出", reqs[2])
	}
}

func TestAuditTailJSONAscending(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "audit", "tail", "--limit", "2", "--json")
	if r.err != nil || r.stderr != "" {
		t.Fatalf("%+v", r)
	}
	var got kernelv1.ListAuditResponse
	parseInto(t, r.stdout, &got)
	if !proto.Equal(&got, &kernelv1.ListAuditResponse{Records: fk.audit[3:]}) {
		t.Errorf("--json 记录 = %v，期望 seq 4、5 升序", &got)
	}
	if !strings.Contains(r.stdout, `"hash_hex": "`+auditHash+`"`) {
		t.Errorf("--json 应包含完整记录（含 hash_hex）:\n%s", r.stdout)
	}
	fk.audit = nil
	if r := exec(t, Env{}, "--data-dir", dir, "audit", "tail"); r.err != nil || r.stdout != "审计链为空\n" {
		t.Errorf("audit tail（空）= %+v", r)
	}
}

func TestAuditTailErrors(t *testing.T) {
	dir, fk := queryDir(t)
	for _, args := range [][]string{{"audit", "tail", "x"}, {"audit", "tail", "--limit", "x"}, {"audit", "tail", "--limit", "99999999999"}} {
		if r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...); r.code != 2 || r.stdout != "" {
			t.Errorf("%q = %+v，期望退出码 2 且 stdout 为空", args, r)
		}
	}
	fk.rpcErr = connect.NewError(connect.CodeInvalidArgument, errors.New("limit 越界"))
	r := exec(t, Env{}, "--data-dir", dir, "audit", "tail", "--limit", "5000")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "limit 越界") {
		t.Errorf("越界 = %+v", r)
	}
}

func TestAuditVerifyValid(t *testing.T) {
	dir, fk := queryDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "audit", "verify")
	if r.err != nil || r.code != 0 || r.stderr != "" {
		t.Fatalf("audit verify = %+v", r)
	}
	want := "审计链校验：通过\n记录数：5\n链尾 seq：5\n链尾哈希：" + auditHash + "\n"
	if r.stdout != want {
		t.Errorf("audit verify 输出:\n%s\n期望:\n%s", r.stdout, want)
	}
	if reqs := fk.requests(); len(reqs) != 1 {
		t.Errorf("请求 = %v", reqs)
	}
	j := exec(t, Env{}, "--data-dir", dir, "audit", "verify", "--json")
	var got kernelv1.VerifyAuditResponse
	parseInto(t, j.stdout, &got)
	if j.code != 0 || !proto.Equal(&got, fk.verify) {
		t.Errorf("--json = %+v", j)
	}
	// 空链：valid、记录数 0、链尾哈希为空。
	fk.verify = &kernelv1.VerifyAuditResponse{Valid: true}
	if e := exec(t, Env{}, "--data-dir", dir, "audit", "verify"); e.code != 0 || !strings.Contains(e.stdout, "记录数：0") || !strings.Contains(e.stdout, "链尾哈希：-") {
		t.Errorf("空链 = %+v", e)
	}
}

// 校验不通过：退出码 1；stdout 与错误信息都给出首个出错 seq 与原因。
func TestAuditVerifyFailure(t *testing.T) {
	dir, fk := queryDir(t)
	fk.verify = &kernelv1.VerifyAuditResponse{Valid: false, RecordCount: 5, TailSeq: 5, TailHashHex: auditHash, FailedSeq: 3, Reason: "seq 3 的 prev_hash 与前一条不符"}
	r := exec(t, Env{}, "--data-dir", dir, "audit", "verify")
	if r.code != 1 || r.err == nil {
		t.Fatalf("退出码 = %d（%v），期望 1", r.code, r.err)
	}
	for _, want := range []string{"审计链校验：失败", "记录数：5", "首个出错 seq：3", "原因：seq 3 的 prev_hash 与前一条不符"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout 缺少 %q:\n%s", want, r.stdout)
		}
	}
	if !strings.Contains(r.err.Error(), "首个出错 seq 3") || !strings.Contains(r.err.Error(), "prev_hash") {
		t.Errorf("错误信息应带出错 seq 与原因: %v", r.err)
	}
	// --json：stdout 是完整的响应文档（valid=false、failed_seq、reason），退出码仍为 1。
	j := exec(t, Env{}, "--json", "--data-dir", dir, "audit", "verify")
	var got kernelv1.VerifyAuditResponse
	parseInto(t, j.stdout, &got)
	if j.code != 1 || !proto.Equal(&got, fk.verify) {
		t.Errorf("--json = %+v", j)
	}
	if !strings.Contains(j.stdout, `"valid": false`) {
		t.Errorf("valid=false 应显式输出:\n%s", j.stdout)
	}
}

func TestAuditVerifyRPCError(t *testing.T) {
	dir, fk := queryDir(t)
	fk.rpcErr = connect.NewError(connect.CodeInternal, errors.New("读库失败"))
	r := exec(t, Env{}, "--data-dir", dir, "audit", "verify")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "读库失败") {
		t.Errorf("= %+v", r)
	}
}

// ---- 全体：无法连接、鉴权失败、Token 不泄露 ----

func allQueryCommands() [][]string {
	return [][]string{
		{"plugin", "list"}, {"plugin", "start", "alpha"}, {"plugin", "stop", "alpha"}, {"plugin", "pause", "alpha"},
		{"task", "list"}, {"task", "runs", "daily-report", "--limit", "5"},
		{"audit", "tail", "--limit", "5"}, {"audit", "verify"},
	}
}

func TestQueryCommandsCannotConnect(t *testing.T) {
	for _, cmd := range allQueryCommands() {
		for _, extra := range [][]string{nil, {"--json"}} {
			args := append(slices.Clone(cmd), extra...)
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				// 内核未运行。
				if r := exec(t, Env{}, append([]string{"--data-dir", t.TempDir()}, args...)...); r.code != 3 || r.stdout != "" || !strings.Contains(r.err.Error(), "内核未运行") {
					t.Errorf("未运行 = %+v", r)
				}
				// 状态文件残留（连接被拒绝）。
				dir, fk := queryDir(t)
				fk.srv.Close()
				if r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...); r.code != 3 || r.stdout != "" || !strings.Contains(r.err.Error(), "残留") {
					t.Errorf("残留 = %+v", r)
				}
				// 鉴权失败：Token 与运行中的内核不一致。
				dir, fk = queryDir(t)
				fk.rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("nope"))
				if r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...); r.code != 3 || r.stdout != "" || !strings.Contains(r.err.Error(), "Token 与运行中的内核不一致") {
					t.Errorf("鉴权失败 = %+v", r)
				}
			})
		}
	}
}

// 每个命令的请求都带状态文件里的 Token 与固定的客户端类型；Token 不出现在任何输出里（exec 对每次调用断言）。
func TestQueryCommandsSendTokenButNeverPrintIt(t *testing.T) {
	for _, cmd := range allQueryCommands() {
		for _, extra := range [][]string{nil, {"--json"}} {
			dir, fk := queryDir(t)
			args := append(append([]string{"--data-dir", dir}, cmd...), extra...)
			if r := exec(t, Env{}, args...); r.err != nil {
				t.Fatalf("%q = %+v", args, r)
			}
			fk.mu.Lock()
			if len(fk.auths) != 1 || fk.auths[0] != "Bearer "+testToken || fk.clients[0] != "cli" {
				t.Errorf("%q 的请求头 = %q / %q", args, fk.auths, fk.clients)
			}
			fk.mu.Unlock()
		}
	}
}
