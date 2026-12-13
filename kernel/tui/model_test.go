package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// fixedClock 是只回报固定时刻的假时钟（TUI 只用 Now）。
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }
func (fixedClock) NewTimer(time.Time) client.Timer {
	panic("tui 不应创建定时器")
}

var testNow = time.Date(2026, 12, 13, 10, 20, 30, 0, time.Local)

type opCall struct {
	op   PluginOp
	name string
}

// fakeAPI 是可编程的 API 替身：记录调用，按字段返回结果。
type fakeAPI struct {
	mu        sync.Mutex
	snap      Snapshot
	snapErr   error
	snapCalls int
	opResult  *kernelv1.PluginInfo
	opErr     error
	ops       []opCall

	haltState *kernelv1.HaltState // Halt / Resume 返回的状态；nil 时按请求构造一致的状态
	haltErr   error
	halts     []string // 按调用顺序记录 halt / resume

	tasks    []*kernelv1.TaskInfo
	tasksErr error
	runs     map[string][]*kernelv1.TaskRun
	runsErr  error
	runCalls []string // 每次 TaskRuns 的任务 ID

	redials   int
	redialErr error

	streams []*fakeStream    // 每次 Watch 一条
	watched chan *fakeStream // 非 nil 时 Watch 把新流送进来（容量须足够，不阻塞）
}

func (f *fakeAPI) Snapshot(context.Context) (Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapCalls++
	return f.snap, f.snapErr
}

func (f *fakeAPI) PluginOp(_ context.Context, op PluginOp, name string) (*kernelv1.PluginInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, opCall{op, name})
	return f.opResult, f.opErr
}

func (f *fakeAPI) Halt(context.Context, string) (*kernelv1.HaltState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halts = append(f.halts, "halt")
	if f.haltState != nil || f.haltErr != nil {
		return f.haltState, f.haltErr
	}
	return &kernelv1.HaltState{Halted: true, Reason: "", ByClient: "tui"}, nil
}

func (f *fakeAPI) Resume(context.Context, string) (*kernelv1.HaltState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halts = append(f.halts, "resume")
	if f.haltState != nil || f.haltErr != nil {
		return f.haltState, f.haltErr
	}
	return &kernelv1.HaltState{Halted: false}, nil
}

func (f *fakeAPI) Tasks(context.Context) ([]*kernelv1.TaskInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tasks, f.tasksErr
}

func (f *fakeAPI) TaskRuns(_ context.Context, id string, limit int32) ([]*kernelv1.TaskRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runCalls = append(f.runCalls, fmt.Sprintf("%s:%d", id, limit))
	return f.runs[id], f.runsErr
}

func (f *fakeAPI) Redial(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redials++
	return f.redialErr
}

func (f *fakeAPI) Watch(ctx context.Context) EventStream {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &fakeStream{ctx: ctx, ch: make(chan *kernelv1.Event, 16), closed: make(chan struct{}), failed: make(chan error, 1)}
	f.streams = append(f.streams, s)
	if f.watched != nil {
		f.watched <- s
	}
	return s
}

// fakeStream 是可编程的事件流：测试往 ch 里放事件，close(ch) 让流正常结束，fail 让它带错误结束；ctx 取消时结束。
type fakeStream struct {
	ctx    context.Context
	ch     chan *kernelv1.Event
	failed chan error
	ev     *kernelv1.Event
	err    error
	closed chan struct{}
	once   sync.Once
}

func (s *fakeStream) Receive() bool {
	select {
	case ev, ok := <-s.ch:
		if !ok {
			return false
		}
		s.ev = ev
		return true
	case err := <-s.failed:
		s.err = err
		return false
	case <-s.ctx.Done():
		s.err = s.ctx.Err()
		return false
	}
}
func (s *fakeStream) Event() *kernelv1.Event { return s.ev }
func (s *fakeStream) Err() error             { return s.err }
func (s *fakeStream) Close() error           { s.once.Do(func() { close(s.closed) }); return nil }

func plugin(name, id string, st kernelv1.PluginState, reason string) *kernelv1.PluginInfo {
	return &kernelv1.PluginInfo{Name: name, PluginId: id, State: st, Reason: reason}
}

func status(version string, halted bool) *kernelv1.GetStatusResponse {
	return &kernelv1.GetStatusResponse{KernelVersion: version, ApiVersion: 1, Halt: &kernelv1.HaltState{Halted: halted, Reason: "手动急停", ByClient: "cli"}}
}

func threePlugins() []*kernelv1.PluginInfo {
	return []*kernelv1.PluginInfo{
		plugin("alpha", "demo.alpha", kernelv1.PluginState_PLUGIN_STATE_ACTIVE, ""),
		plugin("beta", "demo.beta", kernelv1.PluginState_PLUGIN_STATE_FAILED, "启动超时"),
		plugin("gamma", "demo.gamma", kernelv1.PluginState_PLUGIN_STATE_PAUSED, "用户暂停"),
	}
}

func newModel(api API) Model {
	return New(Config{API: api, Clock: fixedClock{testNow}, After: func(_ time.Duration, msg tea.Msg) tea.Cmd { return func() tea.Msg { return msg } }})
}

// send 依次投递消息，返回最终 Model 与最后一次 Update 返回的命令。
func send(m Model, msgs ...tea.Msg) (Model, tea.Cmd) {
	var cmd tea.Cmd
	for _, msg := range msgs {
		var next tea.Model
		next, cmd = m.Update(msg)
		m = next.(Model)
	}
	return m, cmd
}

// runCmd 同步执行命令并展开 tea.Batch，返回产生的全部消息。
func runCmd(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if b, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range b {
			out = append(out, runCmd(c)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

func key(s string) tea.KeyMsg {
	switch s {
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "ctrl+c":
		return tea.KeyMsg{Type: tea.KeyCtrlC}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

// loaded 返回已收到第一份快照、窗口宽度为 w 的 Model。
func loaded(t *testing.T, api *fakeAPI, w, h int) Model {
	t.Helper()
	m := newModel(api)
	m, cmd := send(m, tea.WindowSizeMsg{Width: w, Height: h})
	if cmd != nil {
		t.Fatal("WindowSizeMsg 不应产生命令")
	}
	for _, msg := range runCmd(m.Init()) {
		if _, ok := msg.(snapshotMsg); ok {
			m, _ = send(m, msg)
		}
	}
	return m
}

func lineWith(t *testing.T, view string, subs ...string) string {
	t.Helper()
	for _, l := range strings.Split(view, "\n") {
		ok := true
		for _, s := range subs {
			ok = ok && strings.Contains(l, s)
		}
		if ok {
			return l
		}
	}
	return ""
}

func TestMain(m *testing.M) {
	// 默认无色，让 View 的断言只看文本；个别用例显式开启颜色。
	lipgloss.SetColorProfile(termenv.Ascii)
	m.Run()
}

func TestInitStartsSnapshotOnly(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v9", false), Plugins: threePlugins()}}
	m := newModel(api)
	msgs := runCmd(m.Init())
	if len(msgs) != 1 || api.snapCalls != 1 {
		t.Fatalf("Init：消息 %v、快照调用 %d，期望只取一次快照（事件流在快照成功之后才订阅，也没有定时轮询）", msgs, api.snapCalls)
	}
	if _, ok := msgs[0].(snapshotMsg); !ok {
		t.Fatalf("Init 的消息 = %T，期望 snapshotMsg", msgs[0])
	}
	if len(api.streams) != 0 {
		t.Error("快照之前不应订阅事件流")
	}
	if v := m.View(); !strings.Contains(v, "正在连接内核") || !strings.Contains(v, "急停状态未知") {
		t.Errorf("首个快照之前的界面应显示连接中且急停状态未知:\n%s", v)
	}
}

func TestSnapshotRendering(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v1.2.3", false), Plugins: threePlugins()}}
	api.snap.Plugins[2].Disabled = true
	m := loaded(t, api, 100, 0)
	v := m.View()
	for _, want := range []string{
		"alpha", "demo.alpha", "active", "beta", "demo.beta", "failed", "启动超时", "gamma", "paused", "用户暂停", "已停用",
		"已连接", "内核 v1.2.3", "刷新 " + testNow.Format("15:04:05"), "未急停", "插件 3",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("界面缺少 %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, haltedText) {
		t.Errorf("未急停时不应出现 %q", haltedText)
	}
}

func TestStateNames(t *testing.T) {
	auto := &kernelv1.PluginInfo{State: kernelv1.PluginState_PLUGIN_STATE_PAUSED, AutoPaused: true}
	cases := map[string]*kernelv1.PluginInfo{
		"off":          {State: kernelv1.PluginState_PLUGIN_STATE_OFF},
		"starting":     {State: kernelv1.PluginState_PLUGIN_STATE_STARTING},
		"active":       {State: kernelv1.PluginState_PLUGIN_STATE_ACTIVE},
		"paused":       {State: kernelv1.PluginState_PLUGIN_STATE_PAUSED},
		"paused(auto)": auto,
		"failed":       {State: kernelv1.PluginState_PLUGIN_STATE_FAILED},
		"incompatible": {State: kernelv1.PluginState_PLUGIN_STATE_INCOMPATIBLE},
		"unknown":      {State: 99},
	}
	for want, p := range cases {
		if got := stateName(p); got != want {
			t.Errorf("stateName(%v) = %q，期望 %q", p.GetState(), got, want)
		}
	}
}

func TestEmptyPluginList(t *testing.T) {
	testsandbox.New(t)
	m := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false)}}, 100, 0)
	if v := m.View(); !strings.Contains(v, "没有插件") || !strings.Contains(v, "已连接") {
		t.Errorf("空插件列表:\n%s", v)
	}
}

func TestLayoutColumns(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
	t.Run("宽终端多列", func(t *testing.T) {
		m := loaded(t, api, 100, 0)
		if m.columns() != 2 {
			t.Fatalf("100 列的列数 = %d，期望 2", m.columns())
		}
		if lineWith(t, m.View(), "alpha", "beta") == "" {
			t.Errorf("100 列时 alpha 与 beta 应在同一行:\n%s", m.View())
		}
	})
	t.Run("恰好 80 列仍是多列", func(t *testing.T) {
		m := loaded(t, api, 80, 0)
		if m.columns() != 2 || lineWith(t, m.View(), "alpha", "beta") == "" {
			t.Errorf("80 列:\n%s", m.View())
		}
	})
	t.Run("窄终端单列", func(t *testing.T) {
		m := loaded(t, api, 79, 0)
		v := m.View()
		if m.columns() != 1 || lineWith(t, v, "alpha", "beta") != "" {
			t.Errorf("79 列应单列:\n%s", v)
		}
		for _, name := range []string{"alpha", "beta", "gamma"} {
			if !strings.Contains(v, name) {
				t.Errorf("单列布局缺少 %s", name)
			}
		}
	})
	t.Run("任何宽度下每行都不超宽", func(t *testing.T) {
		for _, w := range []int{20, 30, 60, 79, 80, 100, 160, 250} {
			m := loaded(t, api, w, 0)
			for _, l := range strings.Split(m.View(), "\n") {
				if got := lipgloss.Width(l); got > w {
					t.Errorf("宽度 %d：行宽 %d 超出: %q", w, got, l)
				}
			}
		}
	})
}

// TestNarrowCardsKeepFixedHeight 极窄终端里“paused(auto) · 已停用”与滚动提示行都会超出内宽，
// 必须截断而不是折行，否则卡片高度超过 cardHeight，按高度计算的滚动窗口就会算错。
func TestNarrowCardsKeepFixedHeight(t *testing.T) {
	testsandbox.New(t)
	long := plugin("alpha", "demo.alpha", kernelv1.PluginState_PLUGIN_STATE_PAUSED, "自动暂停")
	long.AutoPaused, long.Disabled = true, true
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: []*kernelv1.PluginInfo{long, threePlugins()[1], threePlugins()[2]}}}
	for _, w := range []int{20, 24, 26, 30} {
		m := loaded(t, api, w, 0)
		lines := strings.Split(m.View(), "\n")
		top := -1
		for i, l := range lines {
			if strings.HasPrefix(l, "╭") {
				top = i
				break
			}
		}
		if top < 0 || top+cardHeight > len(lines) || !strings.HasPrefix(lines[top+cardHeight-1], "╰") {
			t.Errorf("宽度 %d：第一张卡片高度不是 %d 行:\n%s", w, cardHeight, m.View())
		}
		// 高度放不下三张卡片时出现滚动提示，它同样不能超宽或折行。
		m = loaded(t, api, w, chromeLines+cardHeight)
		for _, l := range strings.Split(m.View(), "\n") {
			if got := lipgloss.Width(l); got > w {
				t.Errorf("宽度 %d：行宽 %d 超出: %q", w, got, l)
			}
		}
		if strings.Count(m.View(), "╭") != 1 {
			t.Errorf("宽度 %d：期望只显示一张卡片:\n%s", w, m.View())
		}
	}
}

func TestSelectionMovement(t *testing.T) {
	testsandbox.New(t)
	plugins := append(threePlugins(), plugin("delta", "demo.delta", kernelv1.PluginState_PLUGIN_STATE_OFF, ""))
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: plugins}}
	sel := func(m Model) string { return m.selName }

	t.Run("多列", func(t *testing.T) { // 2 列：alpha beta / gamma delta
		m := loaded(t, api, 100, 0)
		steps := []struct {
			k    string
			want string
		}{
			{"right", "beta"}, {"l", "gamma"}, {"left", "beta"}, {"h", "alpha"}, {"h", "alpha"}, // 左边界夹住
			{"down", "gamma"}, {"j", "gamma"}, // 已在最后一行
			{"up", "alpha"}, {"k", "alpha"}, // 上边界夹住
			{"l", "beta"}, {"j", "delta"}, {"k", "beta"},
		}
		for i, s := range steps {
			m, _ = send(m, key(s.k))
			if sel(m) != s.want {
				t.Fatalf("第 %d 步按 %s：选中 %q，期望 %q", i, s.k, sel(m), s.want)
			}
		}
	})
	t.Run("单列", func(t *testing.T) {
		m := loaded(t, api, 60, 0)
		m, _ = send(m, key("down"), key("j"))
		if sel(m) != "gamma" {
			t.Errorf("选中 %q，期望 gamma", sel(m))
		}
		m, _ = send(m, key("l"), key("l"), key("l"))
		if sel(m) != "delta" {
			t.Errorf("末尾夹住，选中 %q，期望 delta", sel(m))
		}
	})
	t.Run("不满的最后一行向下落到最后一张", func(t *testing.T) { // 3 个插件、2 列：alpha beta / gamma
		a3 := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
		m := loaded(t, a3, 100, 0)
		m, _ = send(m, key("l"), key("j"))
		if sel(m) != "gamma" {
			t.Errorf("选中 %q，期望 gamma", sel(m))
		}
	})
	t.Run("选中的卡片有标记", func(t *testing.T) {
		m := loaded(t, api, 60, 0)
		if lineWith(t, m.View(), "> alpha") == "" {
			t.Errorf("缺少选中标记:\n%s", m.View())
		}
		m, _ = send(m, key("j"))
		if lineWith(t, m.View(), "> beta") == "" || lineWith(t, m.View(), "> alpha") != "" {
			t.Errorf("标记应随选择移动:\n%s", m.View())
		}
	})
	t.Run("刷新后按名称保持选择", func(t *testing.T) {
		m := loaded(t, api, 100, 0)
		m, _ = send(m, key("l"), key("l")) // gamma
		reordered := []*kernelv1.PluginInfo{plugins[2], plugins[0], plugins[1]}
		m, _ = send(m, snapshotMsg{snap: Snapshot{Status: status("v1", false), Plugins: reordered}, at: testNow})
		if sel(m) != "gamma" || m.selected != 0 {
			t.Errorf("选中 %q 下标 %d，期望 gamma 下标 0", sel(m), m.selected)
		}
	})
	t.Run("选中的插件消失后夹回范围内", func(t *testing.T) {
		m := loaded(t, api, 100, 0)
		m, _ = send(m, key("l"), key("l"), key("l")) // delta，下标 3
		m, _ = send(m, snapshotMsg{snap: Snapshot{Status: status("v1", false), Plugins: plugins[:2]}, at: testNow})
		if m.selected != 1 || sel(m) != "beta" {
			t.Errorf("选中 %q 下标 %d，期望 beta 下标 1", sel(m), m.selected)
		}
	})
	t.Run("没有插件时按键不崩溃", func(t *testing.T) {
		m := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false)}}, 100, 0)
		m, _ = send(m, key("l"), key("j"), key("down"), key("k"))
		if m.selected != 0 || m.selName != "" {
			t.Errorf("选中 %q 下标 %d", m.selName, m.selected)
		}
	})
}

func TestPluginOps(t *testing.T) {
	testsandbox.New(t)
	cases := []struct {
		k    string
		op   PluginOp
		verb string
	}{{"s", OpStart, "启动"}, {"x", OpStop, "停用"}, {"p", OpPause, "暂停"}}
	for _, c := range cases {
		t.Run(c.k, func(t *testing.T) {
			api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
			api.opResult = plugin("beta", "demo.beta", kernelv1.PluginState_PLUGIN_STATE_OFF, "")
			api.opResult.Disabled = true
			m := loaded(t, api, 100, 0)
			m, _ = send(m, key("l")) // beta
			m, cmd := send(m, key(c.k))
			if v := m.View(); !strings.Contains(v, "正在"+c.verb+" beta") {
				t.Errorf("进行中的提示缺失:\n%s", v)
			}
			if len(api.ops) != 0 {
				t.Fatal("命令执行前不应调用 API")
			}
			msgs := runCmd(cmd)
			if len(api.ops) != 1 || api.ops[0] != (opCall{c.op, "beta"}) {
				t.Fatalf("API 调用 = %+v，期望 %v beta", api.ops, c.op)
			}
			m, _ = send(m, msgs...)
			v := m.View()
			if !strings.Contains(v, "已"+c.verb+" beta") {
				t.Errorf("成功提示缺失:\n%s", v)
			}
			if l := lineWith(t, v, "状态", "off"); l == "" || !strings.Contains(v, "已停用") {
				t.Errorf("卡片应更新为操作返回的快照:\n%s", v)
			}
			if m.opBusy {
				t.Error("操作结束后应清除进行中标记")
			}
		})
	}

	t.Run("失败只提示不改数据", func(t *testing.T) {
		api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}, opErr: errors.New("not_found: 无此插件")}
		m := loaded(t, api, 100, 0)
		m, cmd := send(m, key("x"))
		m, _ = send(m, runCmd(cmd)...)
		v := m.View()
		if !strings.Contains(v, "停用 alpha 失败: not_found: 无此插件") || !m.noticeErr {
			t.Errorf("失败提示:\n%s", v)
		}
		if l := lineWith(t, v, "alpha", "demo.alpha"); l == "" {
			t.Error("插件数据不应改变")
		}
	})
	t.Run("操作进行中拒绝再次操作", func(t *testing.T) {
		api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
		m := loaded(t, api, 100, 0)
		m, first := send(m, key("s"))
		m, second := send(m, key("p"))
		if second != nil || !strings.Contains(m.View(), "上一个操作尚未完成") {
			t.Errorf("second=%v\n%s", second, m.View())
		}
		runCmd(first)
		if len(api.ops) != 1 {
			t.Errorf("API 调用 %d 次，期望 1", len(api.ops))
		}
	})
	t.Run("未连接时不发请求", func(t *testing.T) {
		api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
		m := loaded(t, api, 100, 0)
		m, _ = send(m, snapshotMsg{err: errors.New("连接被拒绝")})
		m, cmd := send(m, key("s"))
		if cmd != nil || len(api.ops) != 0 || !strings.Contains(m.View(), "未连接，无法启动插件") {
			t.Errorf("cmd=%v ops=%v\n%s", cmd, api.ops, m.View())
		}
	})
	t.Run("尚无快照时不发请求", func(t *testing.T) {
		m := newModel(&fakeAPI{})
		m, cmd := send(m, key("s"))
		if cmd != nil || !strings.Contains(m.View(), "未连接") {
			t.Errorf("cmd=%v\n%s", cmd, m.View())
		}
	})
	t.Run("没有插件时不发请求", func(t *testing.T) {
		m := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false)}}, 100, 0)
		m, cmd := send(m, key("x"))
		if cmd != nil || !strings.Contains(m.View(), "没有可操作的插件") {
			t.Errorf("cmd=%v\n%s", cmd, m.View())
		}
	})
}

func TestOpDuringRefreshDiscardsStaleSnapshot(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
	api.opResult = plugin("alpha", "demo.alpha", kernelv1.PluginState_PLUGIN_STATE_PAUSED, "用户暂停")
	m := loaded(t, api, 100, 0)
	// 刷新已发出（gen 0），随后操作完成（gen 1），旧刷新带着“操作之前”的数据回来。
	m, refresh := send(m, pluginEvent())
	staleMsgs := runCmd(refresh)
	m, op := send(m, key("p"))
	m, _ = send(m, runCmd(op)...)
	var cmd tea.Cmd
	for _, msg := range staleMsgs {
		if _, ok := msg.(snapshotMsg); ok {
			m, cmd = send(m, msg)
		}
	}
	if l := lineWith(t, m.View(), "状态", "paused"); l == "" {
		t.Errorf("过期快照不应覆盖操作结果:\n%s", m.View())
	}
	if cmd == nil || !m.refreshing {
		t.Error("丢弃过期快照后应立即重新取快照")
	}
}

// TestStaleNoticeDoesNotMaskConnectionLoss 锁定提示行的优先级：操作反馈只是一次性提示，
// 之后的连接中断必须让位给“与内核的连接已断开”，而不是被旧提示永久遮蔽；恢复连接后旧的错误提示也要清掉。
func TestStaleNoticeDoesNotMaskConnectionLoss(t *testing.T) {
	testsandbox.New(t)
	newAPI := func() *fakeAPI {
		api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}
		api.opResult = plugin("alpha", "demo.alpha", kernelv1.PluginState_PLUGIN_STATE_OFF, "")
		return api
	}
	const lost = "与内核的连接已断开，显示的是旧数据: 连接被拒绝（1 秒后重试）"
	t.Run("成功提示之后连接中断", func(t *testing.T) {
		api := newAPI()
		m := loaded(t, api, 100, 0)
		m, cmd := send(m, key("x"))
		m, _ = send(m, runCmd(cmd)...)
		if !strings.Contains(m.View(), "已停用 alpha") {
			t.Fatalf("操作成功提示缺失:\n%s", m.View())
		}
		m, _ = send(m, snapshotMsg{gen: m.gen, err: errors.New("连接被拒绝")})
		v := m.View()
		if !strings.Contains(v, lost) || strings.Contains(v, "已停用 alpha") {
			t.Errorf("连接中断应取代旧的成功提示:\n%s", v)
		}
	})
	t.Run("失败提示之后连接中断", func(t *testing.T) {
		api := newAPI()
		api.opErr = errors.New("not_found: 无此插件")
		m := loaded(t, api, 100, 0)
		m, cmd := send(m, key("x"))
		m, _ = send(m, runCmd(cmd)...)
		m, _ = send(m, snapshotMsg{gen: m.gen, err: errors.New("连接被拒绝")})
		v := m.View()
		if !strings.Contains(v, lost) || strings.Contains(v, "停用 alpha 失败") {
			t.Errorf("连接中断应取代旧的失败提示:\n%s", v)
		}
	})
	t.Run("断线时的未连接提示在恢复后清除", func(t *testing.T) {
		api := newAPI()
		m := loaded(t, api, 100, 0)
		m, _ = send(m, snapshotMsg{err: errors.New("连接被拒绝")})
		m, _ = send(m, key("s"))
		if !strings.Contains(m.View(), "未连接，无法启动插件") {
			t.Fatalf("未连接提示缺失:\n%s", m.View())
		}
		m, _ = send(m, snapshotMsg{link: m.link, gen: m.gen, snap: api.snap, at: testNow})
		if v := m.View(); strings.Contains(v, "未连接，无法") || !strings.Contains(v, "已连接") {
			t.Errorf("恢复连接后旧的未连接提示应清除:\n%s", v)
		}
	})
	t.Run("操作进行中的连接中断不抹掉进行中提示", func(t *testing.T) {
		api := newAPI()
		m := loaded(t, api, 100, 0)
		m, _ = send(m, key("x"))
		m, _ = send(m, snapshotMsg{gen: m.gen, err: errors.New("连接被拒绝")})
		if v := m.View(); !strings.Contains(v, "正在停用 alpha") {
			t.Errorf("操作未完成时应保留进行中提示:\n%s", v)
		}
	})
	t.Run("正常刷新保留成功提示", func(t *testing.T) {
		api := newAPI()
		m := loaded(t, api, 100, 0)
		m, cmd := send(m, key("x"))
		m, _ = send(m, runCmd(cmd)...)
		m, _ = send(m, snapshotMsg{gen: m.gen, snap: api.snap, at: testNow})
		if !strings.Contains(m.View(), "已停用 alpha") {
			t.Errorf("连接一直正常时成功提示不应被刷新抹掉:\n%s", m.View())
		}
	})
}

func TestFirstSnapshotFailure(t *testing.T) {
	testsandbox.New(t)
	m := newModel(&fakeAPI{})
	m, _ = send(m, tea.WindowSizeMsg{Width: 100}, snapshotMsg{err: errors.New("连接被拒绝")})
	v := m.View()
	if !strings.Contains(v, "无法获取内核状态: 连接被拒绝") || !strings.Contains(v, "正在重连（1 秒后重试）") || !strings.Contains(v, "急停状态未知") {
		t.Errorf("首次刷新失败:\n%s", v)
	}
}

func TestHaltedStatusBar(t *testing.T) {
	testsandbox.New(t)
	api := &fakeAPI{snap: Snapshot{Status: status("v1", true), Plugins: threePlugins()}}
	m := loaded(t, api, 100, 0)
	v := m.View()
	bar := lineWith(t, v, "内核 v1", "刷新")
	if !strings.Contains(bar, "HALTED 已急停") {
		t.Fatalf("状态栏缺少固定文字:\n%s", v)
	}
	if strings.Contains(bar, "未急停") {
		t.Errorf("急停时不应出现“未急停”: %s", bar)
	}
	if !strings.Contains(v, "急停原因: 手动急停（发起方 cli）") {
		t.Errorf("标题缺少急停原因:\n%s", v)
	}
	// 窄终端：整条状态栏截断时，急停文字仍然在最前面。
	narrow := loaded(t, api, 30, 0)
	if !strings.Contains(narrow.statusBar(30), haltedText) {
		t.Errorf("30 列状态栏:\n%s", narrow.statusBar(30))
	}
}

func TestHaltedHighlight(t *testing.T) {
	testsandbox.New(t)
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })
	halted := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", true), Plugins: threePlugins()}}, 100, 0)
	normal := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}, 100, 0)
	hb := halted.statusBar(100)
	nb := normal.statusBar(100)
	if !strings.Contains(hb, "\x1b[") || !strings.Contains(hb, "48;2;255;0;0") && !strings.Contains(hb, "48;5;196") {
		t.Errorf("急停状态栏应有红色背景高亮: %q", hb)
	}
	if strings.Contains(nb, "48;2;255;0;0") || strings.Contains(nb, "48;5;196") {
		t.Errorf("未急停的状态栏不应有急停高亮: %q", nb)
	}
}

func TestStatusBarStaysAtBottom(t *testing.T) {
	testsandbox.New(t)
	m := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}, 100, 30)
	lines := strings.Split(m.View(), "\n")
	if len(lines) != 30 {
		t.Fatalf("行数 = %d，期望等于窗口高度 30", len(lines))
	}
	if !strings.Contains(lines[28], "内核 v1") || !strings.Contains(lines[29], "q 退出") {
		t.Errorf("倒数两行应是状态栏与快捷键栏:\n%s", strings.Join(lines[26:], "\n"))
	}
}

func TestKeyBarAlwaysVisible(t *testing.T) {
	testsandbox.New(t)
	m := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}, 100, 0)
	for _, want := range []string{"hjkl 选择", "s 启动", "x 停用", "p 暂停", "H 急停", "R 解除", "t 任务", "q 退出"} {
		if !strings.Contains(m.View(), want) {
			t.Errorf("快捷键栏缺少 %q", want)
		}
	}
	if !strings.Contains(newModel(&fakeAPI{}).View(), "q 退出") {
		t.Error("快照之前快捷键栏也应常驻")
	}
}

func TestScrollWindowKeepsSelectionVisible(t *testing.T) {
	testsandbox.New(t)
	var plugins []*kernelv1.PluginInfo
	for i := 0; i < 10; i++ {
		plugins = append(plugins, plugin(fmt.Sprintf("p%02d", i), "demo", kernelv1.PluginState_PLUGIN_STATE_ACTIVE, ""))
	}
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: plugins}}
	m := loaded(t, api, 60, 16) // 单列：(16-5)/6 = 1 行
	if v := m.View(); !strings.Contains(v, "p00") || strings.Contains(v, "p05") || !strings.Contains(v, "共 10 行") {
		t.Errorf("初始窗口:\n%s", v)
	}
	for i := 0; i < 7; i++ {
		m, _ = send(m, key("j"))
	}
	v := m.View()
	if !strings.Contains(v, "> p07") || strings.Contains(v, "p00") {
		t.Errorf("选择移出窗口后应滚动:\n%s", v)
	}
	if n := len(strings.Split(v, "\n")); n > 16 {
		t.Errorf("总行数 %d 超出窗口高度 16", n)
	}
}

func TestServerTextIsEscaped(t *testing.T) {
	testsandbox.New(t)
	evil := plugin("ev\x1b[2Jil", "id\nx", kernelv1.PluginState_PLUGIN_STATE_FAILED, "崩溃\x1b]0;pwn\x07\r\n第二行")
	st := status("v\x1b[31m1", true)
	st.Halt.Reason = "原因\x1b[2J"
	st.Halt.ByClient = "x\u202ey"
	api := &fakeAPI{snap: Snapshot{Status: st, Plugins: []*kernelv1.PluginInfo{evil}}, opErr: errors.New("坏\x1b[2J")}
	m := loaded(t, api, 100, 0)
	m, cmd := send(m, key("x"))
	m, _ = send(m, runCmd(cmd)...)
	v := m.View()
	for _, bad := range []string{"\x1b", "\x07", "\r", "\u202e"} {
		if strings.Contains(v, bad) {
			t.Errorf("界面含未转义的 %q:\n%q", bad, v)
		}
	}
	for _, want := range []string{`ev\x1b[2Jil`, `\x0a`, `崩溃\x1b]0;pwn`, `\u202e`} {
		if !strings.Contains(v, want) {
			t.Errorf("界面缺少转义后的 %q:\n%s", want, v)
		}
	}
	if n := len(strings.Split(v, "\n")); n != 1+cardHeight+1+2 {
		t.Errorf("文本里的换行不应增加界面行数: %d 行\n%s", n, v)
	}
}

func TestQuit(t *testing.T) {
	testsandbox.New(t)
	for _, k := range []tea.KeyMsg{key("q"), key("ctrl+c")} {
		m := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}, 100, 0)
		_, cmd := send(m, k)
		if cmd == nil {
			t.Fatalf("%v：应返回退出命令", k)
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Errorf("%v：命令不是 tea.Quit", k)
		}
	}
}

func TestUnknownInputIsIgnored(t *testing.T) {
	testsandbox.New(t)
	m := loaded(t, &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}}, 100, 0)
	before := m.View()
	// 未知按键与消息不改变界面。
	m, cmd := send(m, key("z"), key("Z"), key("?"), struct{}{})
	if cmd != nil || m.View() != before {
		t.Errorf("cmd=%v，界面应不变:\n%s", cmd, m.View())
	}
}
