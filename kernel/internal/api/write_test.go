package api

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

type auditEntry struct {
	actor, action string
	payload       map[string]any
}

type haltCall struct {
	op, actor, client, reason string
}

// fakeWriter 同时实现 PluginController、DisabledStore、AuditWriter、HaltController。
// 它按真实插件托管的语义维护状态，并在 Load / 插件操作处主动让出调度，放大“读改写交错”的窗口。
type fakeWriter struct {
	mu      sync.Mutex
	plugins map[string]*PluginInfo

	disabled []string // 已持久化的停用列表
	saves    [][]string
	loads    int
	audits   []auditEntry
	halts    []haltCall

	// 注入的错误。
	startErr, stopErr, pauseErr map[string]error
	pluginErr                   error
	loadErr, saveErr, auditErr  error
	haltErr                     error

	// stopHook 非 nil 时在 Stop 里调用（不持有 mu），用来制造“操作进行中客户端取消”。
	stopHook func(ctx context.Context)
	// saveCtxErr 记录最近一次 Save 收到的 context 的错误。
	saveCtxErr error
	saved      chan struct{}

	haltState HaltState

	gw gatewayFake // 网关控制器的假实现，见 gateway_test.go
}

func newFakeWriter(names ...string) *fakeWriter {
	w := &fakeWriter{
		plugins:  map[string]*PluginInfo{},
		startErr: map[string]error{}, stopErr: map[string]error{}, pauseErr: map[string]error{},
		saved: make(chan struct{}, 64),
	}
	for _, n := range names {
		w.plugins[n] = &PluginInfo{Name: n, PluginID: "id-" + n, State: PluginOff}
	}
	return w
}

func (w *fakeWriter) set(name string, st PluginState, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.plugins[name].State, w.plugins[name].Reason = st, reason
}

func (w *fakeWriter) state(name string) PluginState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.plugins[name].State
}

func (w *fakeWriter) lookup(name string) (*PluginInfo, error) {
	p, ok := w.plugins[name]
	if !ok {
		return nil, fmt.Errorf("插件 %q: %w", name, ErrNotFound)
	}
	return p, nil
}

func (w *fakeWriter) Plugin(name string) (PluginInfo, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pluginErr != nil {
		return PluginInfo{}, w.pluginErr
	}
	p, err := w.lookup(name)
	if err != nil {
		return PluginInfo{}, err
	}
	return *p, nil // Disabled 恒为 false：服务端必须自己按停用列表覆盖
}

func (w *fakeWriter) Start(_ context.Context, name string) error {
	w.mu.Lock()
	p, err := w.lookup(name)
	if err == nil {
		switch {
		case w.startErr[name] != nil:
			err = w.startErr[name]
		case p.State == PluginStarting || p.State == PluginActive:
			err = fmt.Errorf("启动 %s: %w", name, ErrAlreadyRunning)
		default:
			p.State = PluginStarting
		}
	}
	w.mu.Unlock()
	runtime.Gosched()
	return err
}

// failStart 让下一次 Start 按真实托管的做法：先把状态改为 failed / incompatible，再返回 ErrNotStarted。
func (w *fakeWriter) failStart(name string, st PluginState, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.startErr[name] = fmt.Errorf("静态判定失败: %w", ErrNotStarted)
	w.plugins[name].State, w.plugins[name].Reason = st, reason
}

func (w *fakeWriter) Stop(ctx context.Context, name string) error {
	w.mu.Lock()
	hook := w.stopHook
	w.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	w.mu.Lock()
	p, err := w.lookup(name)
	if err == nil {
		if w.stopErr[name] != nil {
			err = w.stopErr[name]
		} else {
			p.State = PluginOff
		}
	}
	w.mu.Unlock()
	runtime.Gosched()
	return err
}

func (w *fakeWriter) Pause(_ context.Context, name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	p, err := w.lookup(name)
	if err != nil {
		return err
	}
	if w.pauseErr[name] != nil {
		return w.pauseErr[name]
	}
	if p.State != PluginStarting && p.State != PluginActive {
		return fmt.Errorf("暂停 %s: %w", name, ErrNotRunning)
	}
	p.State = PluginPaused
	return nil
}

func (w *fakeWriter) LoadDisabled(context.Context) ([]string, error) {
	w.mu.Lock()
	w.loads++
	err, out := w.loadErr, slices.Clone(w.disabled)
	w.mu.Unlock()
	// 让出调度：没有互斥锁串行化时，其他 goroutine 会在这里读到同一份旧列表。
	for range 3 {
		runtime.Gosched()
	}
	return out, err
}

func (w *fakeWriter) SaveDisabled(ctx context.Context, names []string) error {
	runtime.Gosched()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.saveCtxErr = ctx.Err()
	w.saves = append(w.saves, slices.Clone(names))
	select {
	case w.saved <- struct{}{}:
	default:
	}
	if w.saveErr != nil {
		return w.saveErr
	}
	w.disabled = slices.Clone(names)
	return nil
}

func (w *fakeWriter) Record(_ context.Context, actor, action string, payload map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.auditErr != nil {
		return w.auditErr
	}
	cp := map[string]any{}
	for k, v := range payload {
		cp[k] = v
	}
	w.audits = append(w.audits, auditEntry{actor, action, cp})
	return nil
}

func (w *fakeWriter) Halt(_ context.Context, actor, client, reason string) (HaltState, error) {
	return w.haltOp("halt", actor, client, reason, true)
}

func (w *fakeWriter) Resume(_ context.Context, actor, client, reason string) (HaltState, error) {
	return w.haltOp("resume", actor, client, reason, false)
}

func (w *fakeWriter) haltOp(op, actor, client, reason string, halted bool) (HaltState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.halts = append(w.halts, haltCall{op, actor, client, reason})
	if w.haltErr != nil {
		return HaltState{}, w.haltErr
	}
	if w.haltState.Halted == halted { // 幂等：已处于目标状态时返回既有状态
		return w.haltState, nil
	}
	if halted {
		w.haltState = HaltState{Halted: true, SinceNs: 42, Reason: reason, ByClient: client}
	} else {
		w.haltState = HaltState{}
	}
	return w.haltState, nil
}

func (w *fakeWriter) snapshotState() (disabled []string, saves [][]string, audits []auditEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.disabled), slices.Clone(w.saves), slices.Clone(w.audits)
}

func codeOf(t *testing.T, err error) connect.Code {
	t.Helper()
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v，期望 *connect.Error", err)
	}
	return ce.Code()
}

func wantErr(t *testing.T, err error, code connect.Code, contains ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望 %v 错误，实际成功", code)
	}
	if got := codeOf(t, err); got != code {
		t.Fatalf("code = %v，期望 %v（err = %v）", got, code, err)
	}
	for _, c := range contains {
		if !strings.Contains(err.Error(), c) {
			t.Errorf("错误信息 %q 应包含 %q", err.Error(), c)
		}
	}
}

func start(e *env, name string) (*kernelv1.PluginInfo, error) {
	r, err := e.client().StartPlugin(context.Background(), connect.NewRequest(&kernelv1.StartPluginRequest{Name: name}))
	if err != nil {
		return nil, err
	}
	return r.Msg.GetPlugin(), nil
}

func stop(e *env, name string) (*kernelv1.PluginInfo, error) {
	r, err := e.client().StopPlugin(context.Background(), connect.NewRequest(&kernelv1.StopPluginRequest{Name: name}))
	if err != nil {
		return nil, err
	}
	return r.Msg.GetPlugin(), nil
}

func pause(e *env, name string) (*kernelv1.PluginInfo, error) {
	r, err := e.client().PausePlugin(context.Background(), connect.NewRequest(&kernelv1.PausePluginRequest{Name: name}))
	if err != nil {
		return nil, err
	}
	return r.Msg.GetPlugin(), nil
}

// newWriteEnv 返回已注册 names（初始 off）的测试服务。
func newWriteEnv(t *testing.T, names ...string) *env {
	t.Helper()
	e := newEnv(t, nil)
	for _, n := range names {
		e.w.plugins[n] = &PluginInfo{Name: n, PluginID: "id-" + n, State: PluginOff}
	}
	return e
}

func TestStartPluginRemovesFromDisabledAndAudits(t *testing.T) {
	e := newWriteEnv(t, "a", "b")
	e.w.disabled = []string{"a", "b"}
	info, err := start(e, "a")
	if err != nil {
		t.Fatal(err)
	}
	if info.GetName() != "a" || info.GetPluginId() != "id-a" || info.GetState() != kernelv1.PluginState_PLUGIN_STATE_STARTING || info.GetDisabled() {
		t.Errorf("响应快照不对: %v", info)
	}
	disabled, saves, audits := e.w.snapshotState()
	if !slices.Equal(disabled, []string{"b"}) || len(saves) != 1 {
		t.Errorf("停用列表 = %v（保存 %d 次），期望只移出 a", disabled, len(saves))
	}
	want := auditEntry{ActorUser, "plugin.start", map[string]any{"name": "a", "plugin_id": "id-a", "client": "cli"}}
	if len(audits) != 1 || audits[0].actor != want.actor || audits[0].action != want.action || fmt.Sprint(audits[0].payload) != fmt.Sprint(want.payload) {
		t.Errorf("审计 = %+v，期望 %+v", audits, want)
	}
}

func TestStartPluginNotListedDoesNotWriteConfig(t *testing.T) {
	e := newWriteEnv(t, "a")
	if _, err := start(e, "a"); err != nil {
		t.Fatal(err)
	}
	_, saves, audits := e.w.snapshotState()
	if len(saves) != 0 {
		t.Errorf("不在停用列表时不应写配置: %v", saves)
	}
	if len(audits) != 1 || audits[0].action != "plugin.start" {
		t.Errorf("审计 = %+v", audits)
	}
}

func TestStartPluginErrorMapping(t *testing.T) {
	t.Run("名字为空", func(t *testing.T) {
		e := newWriteEnv(t)
		_, err := start(e, "")
		wantErr(t, err, connect.CodeInvalidArgument)
	})
	t.Run("插件不存在", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.disabled = []string{"a"}
		_, err := start(e, "nope")
		wantErr(t, err, connect.CodeNotFound)
		if _, saves, audits := e.w.snapshotState(); len(saves) != 0 || len(audits) != 0 {
			t.Errorf("失败不应写配置或审计: %v %v", saves, audits)
		}
	})
	t.Run("已在运行", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.disabled = []string{"a"}
		_, err := start(e, "a")
		wantErr(t, err, connect.CodeFailedPrecondition, "已在运行")
		disabled, saves, audits := e.w.snapshotState()
		if len(saves) != 0 || len(audits) != 0 || !slices.Equal(disabled, []string{"a"}) {
			t.Errorf("失败不应改列表或写审计: %v %v %v", disabled, saves, audits)
		}
	})
	for _, st := range []PluginState{PluginFailed, PluginIncompatible} {
		t.Run("静态判定失败_"+string(st), func(t *testing.T) {
			e := newWriteEnv(t, "a")
			e.w.disabled = []string{"a"}
			e.w.failStart("a", st, "manifest 与内核不兼容")
			_, err := start(e, "a")
			wantErr(t, err, connect.CodeFailedPrecondition, "manifest 与内核不兼容")
			// 状态已更新、列表保留（不移出）、不写审计。
			if e.w.state("a") != st {
				t.Errorf("状态 = %s，期望 %s", e.w.state("a"), st)
			}
			disabled, saves, audits := e.w.snapshotState()
			if len(saves) != 0 || len(audits) != 0 || !slices.Equal(disabled, []string{"a"}) {
				t.Errorf("ErrNotStarted 不得移出停用列表或写审计: %v %v %v", disabled, saves, audits)
			}
		})
	}
	t.Run("其他错误不回显细节", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.startErr["a"] = errors.New("secret/path 拉起失败")
		_, err := start(e, "a")
		wantErr(t, err, connect.CodeInternal)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("响应不应回显底层错误: %v", err)
		}
		if !strings.Contains(e.logs.String(), "secret/path") {
			t.Errorf("底层错误应写日志: %s", e.logs.String())
		}
		if _, saves, audits := e.w.snapshotState(); len(saves) != 0 || len(audits) != 0 {
			t.Error("失败不应写配置或审计")
		}
	})
	t.Run("读取停用列表失败时不启动插件", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.loadErr = errors.New("config 里是脏数据")
		_, err := start(e, "a")
		wantErr(t, err, connect.CodeInternal)
		if e.w.state("a") != PluginOff {
			t.Errorf("读不到停用列表时不应启动插件，状态 = %s", e.w.state("a"))
		}
	})
}

func TestStartPluginPersistAndAuditFailures(t *testing.T) {
	t.Run("停用状态未能清除", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.disabled = []string{"a"}
		e.w.saveErr = errors.New("disk full")
		_, err := start(e, "a")
		wantErr(t, err, connect.CodeInternal, "插件已启动，但停用状态未能清除，重启后仍会保持停用")
		if e.w.state("a") != PluginStarting {
			t.Errorf("插件状态不应回滚，状态 = %s", e.w.state("a"))
		}
		if _, _, audits := e.w.snapshotState(); len(audits) != 1 {
			t.Errorf("操作已生效，仍应写审计: %v", audits)
		}
		// 补救：Stop 之后再 Start 能恢复一致。
		e.w.saveErr = nil
		if _, err := stop(e, "a"); err != nil {
			t.Fatal(err)
		}
		if _, err := start(e, "a"); err != nil {
			t.Fatal(err)
		}
		if disabled, _, _ := e.w.snapshotState(); len(disabled) != 0 {
			t.Errorf("恢复后停用列表应为空: %v", disabled)
		}
	})
	t.Run("审计写入失败", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.auditErr = errors.New("audit down")
		_, err := start(e, "a")
		wantErr(t, err, connect.CodeInternal, "插件已启动", "审计")
		if e.w.state("a") != PluginStarting {
			t.Error("审计失败不应回滚插件状态")
		}
	})
}

func TestStopPluginPersistsSortedDedupedAndAudits(t *testing.T) {
	e := newWriteEnv(t, "a", "m", "z")
	e.w.set("m", PluginActive, "")
	e.w.disabled = []string{"z", "z", "b"} // 未排序、有重复：保存时必须规整
	info, err := stop(e, "m")
	if err != nil {
		t.Fatal(err)
	}
	if info.GetState() != kernelv1.PluginState_PLUGIN_STATE_OFF || !info.GetDisabled() {
		t.Errorf("响应快照不对: %v", info)
	}
	disabled, saves, audits := e.w.snapshotState()
	if !slices.Equal(disabled, []string{"b", "m", "z"}) || len(saves) != 1 {
		t.Errorf("停用列表 = %v（保存 %d 次），期望排序去重的 [b m z]", disabled, len(saves))
	}
	if len(audits) != 1 || audits[0].actor != "user" || audits[0].action != "plugin.stop" ||
		audits[0].payload["name"] != "m" || audits[0].payload["plugin_id"] != "id-m" || audits[0].payload["client"] != "cli" {
		t.Errorf("审计 = %+v", audits)
	}
}

func TestStopPluginIdempotent(t *testing.T) {
	e := newWriteEnv(t, "a")
	e.w.set("a", PluginActive, "")
	if _, err := stop(e, "a"); err != nil {
		t.Fatal(err)
	}
	_, saves1, audits1 := e.w.snapshotState()
	info, err := stop(e, "a")
	if err != nil {
		t.Fatal(err)
	}
	if info.GetState() != kernelv1.PluginState_PLUGIN_STATE_OFF || !info.GetDisabled() {
		t.Errorf("幂等应返回当前快照: %v", info)
	}
	_, saves2, audits2 := e.w.snapshotState()
	if len(saves2) != len(saves1) || len(audits2) != len(audits1) {
		t.Errorf("已 off 且已在列表中的 Stop 不得写配置或审计: saves %d→%d audits %d→%d", len(saves1), len(saves2), len(audits1), len(audits2))
	}
}

func TestStopPluginOffButNotListedAddsAndAudits(t *testing.T) {
	e := newWriteEnv(t, "a")
	e.w.set("a", PluginFailed, "启动失败")
	e.w.set("a", PluginOff, "") // 启动失败后被托管收回到 off
	info, err := stop(e, "a")
	if err != nil {
		t.Fatal(err)
	}
	if !info.GetDisabled() {
		t.Error("应已标记为停用")
	}
	disabled, saves, audits := e.w.snapshotState()
	if !slices.Equal(disabled, []string{"a"}) || len(saves) != 1 || len(audits) != 1 || audits[0].action != "plugin.stop" {
		t.Errorf("off 但不在列表：应加入列表并写审计: %v %v %v", disabled, saves, audits)
	}
}

func TestStopPluginListedButRunningStopsWithoutRewritingList(t *testing.T) {
	e := newWriteEnv(t, "a")
	e.w.set("a", PluginActive, "")
	e.w.disabled = []string{"a"} // 例如上一次 Start 没能清除停用状态
	if _, err := stop(e, "a"); err != nil {
		t.Fatal(err)
	}
	_, saves, audits := e.w.snapshotState()
	if e.w.state("a") != PluginOff || len(saves) != 0 || len(audits) != 1 {
		t.Errorf("应停止插件、不重写列表、写审计: state=%s saves=%v audits=%v", e.w.state("a"), saves, audits)
	}
}

func TestStopPluginFailures(t *testing.T) {
	t.Run("名字为空", func(t *testing.T) {
		_, err := stop(newWriteEnv(t), "")
		wantErr(t, err, connect.CodeInvalidArgument)
	})
	t.Run("插件不存在不会进入停用列表", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		_, err := stop(e, "nope")
		wantErr(t, err, connect.CodeNotFound)
		if _, saves, audits := e.w.snapshotState(); len(saves) != 0 || len(audits) != 0 {
			t.Errorf("不存在的插件不得写配置或审计: %v %v", saves, audits)
		}
	})
	t.Run("停止失败", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.stopErr["a"] = errors.New("secret/path 停不下来")
		_, err := stop(e, "a")
		wantErr(t, err, connect.CodeInternal)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("响应不应回显底层错误: %v", err)
		}
		if _, saves, audits := e.w.snapshotState(); len(saves) != 0 || len(audits) != 0 {
			t.Errorf("失败不得写配置或审计: %v %v", saves, audits)
		}
	})
	t.Run("读取停用列表失败时不停止插件", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.loadErr = errors.New("dirty")
		_, err := stop(e, "a")
		wantErr(t, err, connect.CodeInternal)
		if e.w.state("a") != PluginActive {
			t.Errorf("读不到列表时不应停止插件，状态 = %s", e.w.state("a"))
		}
	})
	t.Run("持久化失败后重试能补上", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.saveErr = errors.New("disk full")
		_, err := stop(e, "a")
		wantErr(t, err, connect.CodeInternal, "插件已停用，但停用状态未能保存，重启后会重新启用")
		if strings.Contains(err.Error(), "disk full") {
			t.Errorf("响应不应回显底层错误: %v", err)
		}
		if e.w.state("a") != PluginOff {
			t.Errorf("插件已完成的状态变化不回滚，状态 = %s", e.w.state("a"))
		}
		if _, _, audits := e.w.snapshotState(); len(audits) != 1 || audits[0].action != "plugin.stop" {
			t.Errorf("操作已生效，仍应写审计: %v", audits)
		}
		e.w.saveErr = nil
		info, err := stop(e, "a") // 已 off 但不在列表：只补加入列表
		if err != nil || !info.GetDisabled() {
			t.Fatalf("重试应成功并标记停用: %v %v", info, err)
		}
		if disabled, _, _ := e.w.snapshotState(); !slices.Equal(disabled, []string{"a"}) {
			t.Errorf("重试后列表 = %v", disabled)
		}
	})
	t.Run("审计写入失败", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.auditErr = errors.New("audit down")
		_, err := stop(e, "a")
		wantErr(t, err, connect.CodeInternal, "插件已停用", "审计")
		if disabled, _, _ := e.w.snapshotState(); !slices.Equal(disabled, []string{"a"}) {
			t.Errorf("审计失败不应影响停用持久化: %v", disabled)
		}
	})
	t.Run("持久化与审计都失败", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.saveErr, e.w.auditErr = errors.New("x"), errors.New("y")
		_, err := stop(e, "a")
		wantErr(t, err, connect.CodeInternal, "停用状态未能保存", "审计记录也写入失败")
	})
}

// 客户端在操作进行中取消后，操作已经生效，停用列表仍必须完成持久化（不能因为客户端走了而丢状态）。
func TestStopPluginPersistsAfterClientCancel(t *testing.T) {
	e := newWriteEnv(t, "a")
	e.w.set("a", PluginActive, "")
	inStop := make(chan struct{})
	e.w.stopHook = func(ctx context.Context) {
		close(inStop)
		<-ctx.Done() // 等客户端取消传到服务端；之后 Stop 仍然完成
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := e.client().StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "a"}))
		errc <- err
	}()
	<-inStop
	cancel()
	if err := <-errc; err == nil {
		t.Fatal("客户端取消后应返回错误")
	}
	select {
	case <-e.w.saved:
	case <-time.After(20 * time.Second):
		t.Fatal("取消后停用列表没有被保存")
	}
	e.w.mu.Lock()
	defer e.w.mu.Unlock()
	if e.w.saveCtxErr != nil {
		t.Errorf("保存停用列表用的 context 已被取消: %v", e.w.saveCtxErr)
	}
	if !slices.Equal(e.w.disabled, []string{"a"}) {
		t.Errorf("停用列表 = %v", e.w.disabled)
	}
}

func TestPausePlugin(t *testing.T) {
	t.Run("成功", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		info, err := pause(e, "a")
		if err != nil {
			t.Fatal(err)
		}
		if info.GetState() != kernelv1.PluginState_PLUGIN_STATE_PAUSED {
			t.Errorf("状态 = %v", info.GetState())
		}
		disabled, saves, audits := e.w.snapshotState()
		if len(saves) != 0 || len(disabled) != 0 || e.w.loads != 0 {
			t.Errorf("Pause 不持久化、不读停用列表: saves=%v loads=%d", saves, e.w.loads)
		}
		if len(audits) != 1 || audits[0].actor != "user" || audits[0].action != "plugin.pause" || audits[0].payload["name"] != "a" ||
			audits[0].payload["plugin_id"] != "id-a" || audits[0].payload["client"] != "cli" {
			t.Errorf("审计 = %+v", audits)
		}
	})
	t.Run("名字为空", func(t *testing.T) {
		_, err := pause(newWriteEnv(t), "")
		wantErr(t, err, connect.CodeInvalidArgument)
	})
	t.Run("插件不存在", func(t *testing.T) {
		e := newWriteEnv(t)
		_, err := pause(e, "nope")
		wantErr(t, err, connect.CodeNotFound)
	})
	t.Run("未在运行", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		_, err := pause(e, "a")
		wantErr(t, err, connect.CodeFailedPrecondition)
		if _, _, audits := e.w.snapshotState(); len(audits) != 0 {
			t.Errorf("失败不写审计: %v", audits)
		}
	})
	t.Run("其他错误", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.pauseErr["a"] = errors.New("secret/path")
		_, err := pause(e, "a")
		wantErr(t, err, connect.CodeInternal)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("响应不应回显底层错误: %v", err)
		}
		if _, _, audits := e.w.snapshotState(); len(audits) != 0 {
			t.Errorf("失败不写审计: %v", audits)
		}
	})
	t.Run("审计写入失败", func(t *testing.T) {
		e := newWriteEnv(t, "a")
		e.w.set("a", PluginActive, "")
		e.w.auditErr = errors.New("audit down")
		_, err := pause(e, "a")
		wantErr(t, err, connect.CodeInternal, "插件已暂停", "审计")
		if e.w.state("a") != PluginPaused {
			t.Error("审计失败不应回滚插件状态")
		}
	})
}

func TestPluginReadFailureMapping(t *testing.T) {
	for name, call := range map[string]func(*env) error{
		"start": func(e *env) error { _, err := start(e, "a"); return err },
		"stop":  func(e *env) error { _, err := stop(e, "a"); return err },
		"pause": func(e *env) error { _, err := pause(e, "a"); return err },
	} {
		e := newWriteEnv(t, "a")
		e.w.pluginErr = errors.New("secret/path 读不到")
		err := call(e)
		wantErr(t, err, connect.CodeInternal)
		if strings.Contains(err.Error(), "secret/path") {
			t.Errorf("%s: 响应不应回显底层错误: %v", name, err)
		}
	}
}

// 审计里的 client 取自请求头 DuoHelm-Client：认识的值原样记录，缺失记为 unknown。
func TestPluginAuditRecordsClient(t *testing.T) {
	for _, tc := range []struct{ header, want string }{{"tui", "tui"}, {"desktop", "desktop"}, {"", "unknown"}, {"evil", "unknown"}} {
		e := newWriteEnv(t, "a")
		c := e.clientWith(httpClient(false, e.authHeader(tc.header)))
		if _, err := c.StartPlugin(context.Background(), connect.NewRequest(&kernelv1.StartPluginRequest{Name: "a"})); err != nil {
			t.Fatal(err)
		}
		if _, _, audits := e.w.snapshotState(); len(audits) != 1 || audits[0].payload["client"] != tc.want {
			t.Errorf("头 %q：审计 = %+v，期望 client=%s", tc.header, audits, tc.want)
		}
	}
}

func TestHaltAndResumeForward(t *testing.T) {
	e := newWriteEnv(t)
	c := e.client()
	ctx := context.Background()
	h, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "市场异常"}))
	if err != nil {
		t.Fatal(err)
	}
	if g := h.Msg.GetHalt(); !g.GetHalted() || g.GetReason() != "市场异常" || g.GetByClient() != "cli" || g.GetSinceNs() != 42 {
		t.Errorf("Halt 响应 = %v", g)
	}
	// 幂等由急停控制器负责：再次 Halt 返回既有状态（by_client / reason 保持首次的值）。
	h2, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "另一个原因"}))
	if err != nil {
		t.Fatal(err)
	}
	if g := h2.Msg.GetHalt(); g.GetReason() != "市场异常" || g.GetSinceNs() != 42 {
		t.Errorf("重复 Halt 应返回既有状态: %v", g)
	}
	r, err := c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "已确认"}))
	if err != nil {
		t.Fatal(err)
	}
	if r.Msg.GetHalt().GetHalted() {
		t.Errorf("Resume 后应解除: %v", r.Msg.GetHalt())
	}
	e.w.mu.Lock()
	defer e.w.mu.Unlock()
	want := []haltCall{{"halt", "user", "cli", "市场异常"}, {"halt", "user", "cli", "另一个原因"}, {"resume", "user", "cli", "已确认"}}
	if !slices.Equal(e.w.halts, want) {
		t.Errorf("转发给急停控制器的调用 = %+v，期望 %+v", e.w.halts, want)
	}
}

func TestHaltClientFromHeader(t *testing.T) {
	e := newWriteEnv(t)
	c := e.clientWith(httpClient(false, e.authHeader("")))
	if _, err := c.Halt(context.Background(), connect.NewRequest(&kernelv1.HaltRequest{})); err != nil {
		t.Fatal(err)
	}
	e.w.mu.Lock()
	defer e.w.mu.Unlock()
	if len(e.w.halts) != 1 || e.w.halts[0].client != "unknown" || e.w.halts[0].actor != "user" {
		t.Errorf("没有客户端头时 client 应为 unknown: %+v", e.w.halts)
	}
}

func TestHaltReasonValidation(t *testing.T) {
	e := newWriteEnv(t)
	c := e.client()
	ctx := context.Background()
	bad := map[string]string{
		"257 字节":      strings.Repeat("a", MaxHaltReasonBytes+1),
		"多字节字符超过 256": strings.Repeat("急", MaxHaltReasonBytes/3+1), // 86 × 3 = 258 字节
		// 与 halt.validateText 同一口径：unicode.IsControl 的字符一律拒绝，不触达急停控制器。
		"换行":      "a\nb",
		"回车":      "a\rb",
		"制表符":     "a\tb",
		"NUL":     "a\x00b",
		"ESC":     "\x1b[31mred",
		"DEL":     "a\x7fb",
		"C1 控制字符": "a\u0085b",
		"仅一个控制字符": "\n",
	}
	for _, reason := range bad {
		_, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: reason}))
		wantErr(t, err, connect.CodeInvalidArgument)
		_, err = c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: reason}))
		wantErr(t, err, connect.CodeInvalidArgument)
	}
	e.w.mu.Lock()
	n := len(e.w.halts)
	e.w.mu.Unlock()
	if n != 0 {
		t.Errorf("参数不合法时不应转发给急停控制器，实际 %d 次", n)
	}
	// 恰好 256 字节有效。
	if _, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: strings.Repeat("a", MaxHaltReasonBytes)})); err != nil {
		t.Errorf("256 字节应有效: %v", err)
	}
}

func TestHaltErrorMapping(t *testing.T) {
	e := newWriteEnv(t)
	c := e.client()
	ctx := context.Background()
	e.w.haltErr = errors.New("secret/path 事务失败")
	_, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{}))
	wantErr(t, err, connect.CodeInternal)
	if strings.Contains(err.Error(), "secret/path") {
		t.Errorf("响应不应回显底层错误: %v", err)
	}
	_, err = c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{}))
	wantErr(t, err, connect.CodeInternal)
	e.w.haltErr = context.Canceled
	_, err = c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{}))
	wantErr(t, err, connect.CodeCanceled)
}

// 急停控制器（适配器）返回 ErrInvalidArgument（含 %w 包装）时映射为 InvalidArgument，而不是 Internal；不回显底层文本。
func TestHaltInvalidArgumentMapping(t *testing.T) {
	e := newWriteEnv(t)
	c := e.client()
	ctx := context.Background()
	e.w.haltErr = fmt.Errorf("secret/path reason 非法: %w", ErrInvalidArgument)
	_, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: "ok"}))
	wantErr(t, err, connect.CodeInvalidArgument)
	if strings.Contains(err.Error(), "secret/path") {
		t.Errorf("响应不应回显底层错误: %v", err)
	}
	_, err = c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: "ok"}))
	wantErr(t, err, connect.CodeInvalidArgument)
	if strings.Contains(err.Error(), "secret/path") {
		t.Errorf("响应不应回显底层错误: %v", err)
	}
}

func TestWriteRPCsRequireAuth(t *testing.T) {
	e := newWriteEnv(t, "a")
	c := e.clientWith(httpClient(false, nil))
	ctx := context.Background()
	calls := map[string]func() error{
		"StartPlugin": func() error {
			_, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: "a"}))
			return err
		},
		"StopPlugin": func() error {
			_, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: "a"}))
			return err
		},
		"PausePlugin": func() error {
			_, err := c.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{Name: "a"}))
			return err
		},
		"ListGateways": func() error {
			_, err := c.ListGateways(ctx, connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
			return err
		},
		"PairGateway": func() error {
			_, err := c.PairGateway(ctx, connect.NewRequest(&kernelv1.PairGatewayRequest{Name: "g", Addr: "127.0.0.1:1", PairingCode: "x"}))
			return err
		},
		"UnpairGateway": func() error {
			_, err := c.UnpairGateway(ctx, connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: "x"}))
			return err
		},
		"ListWatchlist": func() error {
			_, err := c.ListWatchlist(ctx, connect.NewRequest(&kernelv1.ListWatchlistRequest{}))
			return err
		},
		"UpdateWatchlist": func() error {
			_, err := c.UpdateWatchlist(ctx, connect.NewRequest(&kernelv1.UpdateWatchlistRequest{Add: []string{"600000.SH"}}))
			return err
		},
		"Halt":   func() error { _, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{})); return err },
		"Resume": func() error { _, err := c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{})); return err },
	}
	for _, call := range calls {
		wantErr(t, call(), connect.CodeUnauthenticated)
	}
	disabled, saves, audits := e.w.snapshotState()
	e.w.mu.Lock()
	halts := len(e.w.halts)
	e.w.mu.Unlock()
	if e.w.state("a") != PluginOff || len(disabled) != 0 || len(saves) != 0 || len(audits) != 0 || halts != 0 || e.w.gw.callCount() != 0 || e.wl.callCount() != 0 {
		t.Error("未鉴权的写操作不得产生任何副作用")
	}
}

// 多个 goroutine 同时停用不同插件：停用列表“读 → 改 → 写”必须串行化，最终列表包含全部插件，没有丢更新。
func TestConcurrentStopDifferentPlugins(t *testing.T) {
	const n = 48
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("p%02d", i)
	}
	e := newWriteEnv(t, names...)
	for _, nm := range names {
		e.w.set(nm, PluginActive, "")
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for _, nm := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := stop(e, nm)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	disabled, _, audits := e.w.snapshotState()
	if !slices.Equal(disabled, names) {
		t.Errorf("丢更新：停用列表 %d 项，期望 %d 项: %v", len(disabled), n, disabled)
	}
	if len(audits) != n {
		t.Errorf("审计 %d 条，期望 %d", len(audits), n)
	}
}

// 多个 goroutine 同时启停同一个插件：每次“操作 + 持久化”整体串行，结束时“在停用列表里”必须等价于“插件是 off”。
// 竞态窗口很短，所以重复多轮（每轮从“off 且在列表中”的一致状态出发）。
func TestConcurrentStartStopSamePlugin(t *testing.T) {
	e := newWriteEnv(t, "a", "b")
	e.w.set("b", PluginActive, "")
	for round := range 200 {
		e.w.set("a", PluginOff, "")
		e.w.mu.Lock()
		e.w.disabled = []string{"a"}
		e.w.mu.Unlock()
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var err error
				if i%2 == 0 {
					_, err = start(e, "a")
				} else {
					_, err = stop(e, "a")
				}
				// 并发下 Start 可能遇到“已在运行”，这是预期的业务错误；其余错误不允许。
				if err != nil && codeOf(t, err) != connect.CodeFailedPrecondition {
					t.Errorf("意外错误: %v", err)
				}
			}()
		}
		wg.Wait()
		disabled, _, _ := e.w.snapshotState()
		listed := slices.Contains(disabled, "a")
		if off := e.w.state("a") == PluginOff; listed != off {
			t.Fatalf("第 %d 轮状态与停用列表不一致：state=%s 在列表=%v 列表=%v", round, e.w.state("a"), listed, disabled)
		}
		if slices.Contains(disabled, "b") {
			t.Fatalf("不相关的插件被写进了停用列表: %v", disabled)
		}
	}
}
