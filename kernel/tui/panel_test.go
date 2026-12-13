package tui

import (
	"errors"
	tea "github.com/charmbracelet/bubbletea"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func ptr(v int64) *int64 { return &v }

var taskBase = testNow.UnixNano()

func twoTasks() []*kernelv1.TaskInfo {
	next := taskBase + 3600e9
	return []*kernelv1.TaskInfo{
		{Id: "daily", Handler: "report.daily", Enabled: true, TriggerSummary: "每天 08:00", NextRunNs: &next},
		{Id: "once", Handler: "demo.once", Enabled: false, TriggerSummary: "一次性"},
	}
}

func runsFor() map[string][]*kernelv1.TaskRun {
	return map[string][]*kernelv1.TaskRun{
		"daily": {
			{RunId: "run-2", ScheduledForNs: taskBase, StartedAtNs: ptr(taskBase + 1e9), FinishedAtNs: ptr(taskBase + 2e9), Status: "succeeded"},
			{RunId: "run-1", ScheduledForNs: taskBase - 86400e9, Status: "skipped", Reason: "halted"},
		},
		"once": {{RunId: "once-1", ScheduledForNs: taskBase, Status: "failed", Reason: "handler 报错"}},
	}
}

func panelAPI() (*fakeAPI, Model) {
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}, tasks: twoTasks(), runs: runsFor()}
	return api, Model{}
}

// openPanel 按 t 并把任务列表与运行记录的查询结果全部投递回 Model。
func openPanel(t *testing.T, api *fakeAPI, m Model) Model {
	t.Helper()
	m, cmd := send(m, key("t"))
	return settle(t, m, cmd)
}

// settle 反复执行命令并投递结果，直到没有后续命令（任务列表 → 运行记录的链式查询）。
func settle(t *testing.T, m Model, cmd func() tea.Msg) Model {
	t.Helper()
	for i := 0; cmd != nil; i++ {
		if i > 10 {
			t.Fatal("命令链没有收敛")
		}
		var next tea.Cmd
		for _, msg := range runCmd(cmd) {
			var c tea.Cmd
			m, c = send(m, msg)
			if c != nil {
				next = c
			}
		}
		cmd = next
	}
	return m
}

func TestTaskPanelShowsTasksAndRuns(t *testing.T) {
	testsandbox.New(t)
	api, _ := panelAPI()
	m := loaded(t, api, 120, 0)
	m, cmd := send(m, key("t"))
	if !m.tasks.open || cmd == nil {
		t.Fatal("t 应打开任务面板并发起查询")
	}
	if len(api.runCalls) != 0 {
		t.Fatal("命令执行前不应调用 API")
	}
	m = settle(t, m, cmd)
	if len(api.runCalls) != 1 || api.runCalls[0] != "daily:10" {
		t.Errorf("应取第一个任务最近 10 条运行记录: %v", api.runCalls)
	}
	v := m.View()
	for _, want := range []string{
		"任务面板", "任务 2", "ID", "HANDLER", "下次运行", "触发",
		"> daily", "report.daily", "是", "每天 08:00", "  once", "demo.once", "否", "一次性",
		"最近运行记录: daily", "RUN ID", "STATUS", "run-2", "succeeded", "run-1", "skipped", "halted",
		"↑↓/jk 选择任务",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("任务面板缺少 %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "demo.alpha") {
		t.Errorf("任务面板打开时不应显示插件卡片:\n%s", v)
	}
	// 选中标记只出现在被选中的那一行：表头（含没有选中项的运行记录表）与未选中的行不带 `> `。
	if n := strings.Count(v, "> "); n != 1 {
		t.Errorf("选中标记 `> ` 应只出现 1 次，实际 %d 次:\n%s", n, v)
	}
	// 没有下一次触发的任务显示 -，未设置的开始 / 结束时刻显示 -。
	if l := lineWith(t, v, "once", "demo.once"); !strings.Contains(l, "-") {
		t.Errorf("没有下一次触发应显示 -: %q", l)
	}
	if l := lineWith(t, v, "run-1"); !strings.Contains(l, " - ") {
		t.Errorf("未开始 / 未结束应显示 -: %q", l)
	}
}

func TestTaskPanelSelectionLoadsRuns(t *testing.T) {
	testsandbox.New(t)
	api, _ := panelAPI()
	m := openPanel(t, api, loaded(t, api, 120, 0))
	m, cmd := send(m, key("j"))
	if m.tasks.selID != "once" || m.tasks.runsFor != "" {
		t.Fatalf("选择应移到 once 并清掉旧记录：%q %q", m.tasks.selID, m.tasks.runsFor)
	}
	if !strings.Contains(m.View(), "正在加载") {
		t.Errorf("新选中任务的记录回来之前应显示加载中:\n%s", m.View())
	}
	m = settle(t, m, cmd)
	v := m.View()
	if !strings.Contains(v, "最近运行记录: once") || !strings.Contains(v, "once-1") || !strings.Contains(v, "handler 报错") || strings.Contains(v, "run-2") {
		t.Errorf("应显示 once 的运行记录:\n%s", v)
	}
	if got := api.runCalls[len(api.runCalls)-1]; got != "once:10" {
		t.Errorf("最后一次查询 = %q", got)
	}
	// 边界夹住：已在最后一个，再按 j 不发请求；k 回到第一个。
	if _, c := send(m, key("down")); c != nil {
		t.Error("到底后不应再查询")
	}
	m, cmd = send(m, key("k"))
	m = settle(t, m, cmd)
	if m.tasks.selID != "daily" || !strings.Contains(m.View(), "run-2") {
		t.Errorf("k 应回到 daily:\n%s", m.View())
	}
}

// TestTaskPanelIgnoresStaleRuns 快速切换选择时，先发出的查询晚回来不能覆盖当前选中任务的记录。
func TestTaskPanelIgnoresStaleRuns(t *testing.T) {
	testsandbox.New(t)
	api, _ := panelAPI()
	m := openPanel(t, api, loaded(t, api, 120, 0))
	m, toOnce := send(m, key("j"))
	staleOnce := runCmd(toOnce)
	m, toDaily := send(m, key("k"))
	freshDaily := runCmd(toDaily)
	m, _ = send(m, freshDaily...)
	m, _ = send(m, staleOnce...) // 晚到的 once 记录
	v := m.View()
	if !strings.Contains(v, "最近运行记录: daily") || !strings.Contains(v, "run-2") || strings.Contains(v, "once-1") {
		t.Errorf("旧查询不应覆盖当前任务的记录:\n%s", v)
	}
}

func TestTaskPanelToggleAndKeysDoNotLeakToPlugins(t *testing.T) {
	testsandbox.New(t)
	api, _ := panelAPI()
	m := openPanel(t, api, loaded(t, api, 120, 0))
	// 面板里 s / x / p 不操作插件，h / l 不移动卡片选择。
	sel := m.selName
	m, cmd := send(m, key("x"), key("s"), key("p"), key("l"), key("h"))
	if cmd != nil || len(api.ops) != 0 || m.selName != sel {
		t.Fatalf("任务面板里插件键应无效：ops=%v sel=%q", api.ops, m.selName)
	}
	m, _ = send(m, key("t"))
	v := m.View()
	if m.tasks.open || !strings.Contains(v, "demo.alpha") || strings.Contains(v, "任务面板") || !strings.Contains(v, "hjkl 选择") {
		t.Errorf("再按 t 应回到卡片墙:\n%s", v)
	}
	// 回到卡片墙后插件键恢复。
	if _, cmd := send(m, key("x")); cmd == nil {
		t.Error("回到卡片墙后插件操作应可用")
	}
	// 面板中的选择不影响插件卡片的选择。
	if m.selName != sel {
		t.Errorf("卡片选择被改动: %q → %q", sel, m.selName)
	}
}

func TestTaskPanelRefreshTriggers(t *testing.T) {
	testsandbox.New(t)
	t.Run("任务运行事件刷新面板", func(t *testing.T) {
		api, _ := panelAPI()
		m := openPanel(t, api, loaded(t, api, 120, 0))
		api.runs["daily"] = append([]*kernelv1.TaskRun{{RunId: "run-3", ScheduledForNs: taskBase, Status: "running"}}, api.runs["daily"]...)
		ev := taskRunEvent()
		ev.link = m.link
		m, cmd := send(m, ev)
		if cmd == nil {
			t.Fatal("面板打开时任务运行事件应触发重新查询")
		}
		m = settle(t, m, cmd)
		if !strings.Contains(m.View(), "run-3") {
			t.Errorf("新的运行记录应出现:\n%s", m.View())
		}
	})
	t.Run("面板关闭时不查询", func(t *testing.T) {
		api, m := newLoaded(t)
		api.tasks = twoTasks()
		ev := taskRunEvent()
		_, cmd := send(m, ev)
		if cmd != nil {
			t.Error("面板关闭时任务运行事件不应发请求")
		}
	})
	t.Run("EventsDropped 同时刷新面板", func(t *testing.T) {
		api, _ := panelAPI()
		m := openPanel(t, api, loaded(t, api, 120, 0))
		before := len(api.runCalls)
		_, cmd := send(m, droppedEvent(3))
		settleNoSnap := runCmd(cmd)
		var sawTasks bool
		for _, msg := range settleNoSnap {
			if _, ok := msg.(tasksMsg); ok {
				sawTasks = true
			}
		}
		if !sawTasks || before != len(api.runCalls) {
			t.Errorf("丢弃事件后应重新查询任务：sawTasks=%v", sawTasks)
		}
	})
	t.Run("重连成功后自动重取", func(t *testing.T) {
		api, _ := panelAPI()
		m := openPanel(t, api, loaded(t, api, 120, 0))
		m, _ = send(m, watchEndMsg{link: m.link})
		var s snapshotMsg
		m, s = retry(t, m)
		before := len(api.runCalls)
		m, cmd := send(m, s)
		m = settle(t, m, cmd)
		if len(api.runCalls) != before+1 {
			t.Errorf("重连后面板应重新取运行记录：%v", api.runCalls)
		}
	})
}

func TestTaskPanelWhileDisconnected(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	api.tasks, api.runs = twoTasks(), runsFor()
	m, _ = send(m, watchEndMsg{link: m.link})
	m, cmd := send(m, key("t"))
	if cmd != nil {
		t.Fatal("未连接时打开面板不应发请求")
	}
	if v := m.View(); !strings.Contains(v, "未连接，暂无任务数据") {
		t.Errorf("未连接且没有旧数据:\n%s", v)
	}
	var s snapshotMsg
	m, s = retry(t, m)
	m, cmd = send(m, s)
	m = settle(t, m, cmd)
	if v := m.View(); !strings.Contains(v, "> daily") || !strings.Contains(v, "run-2") {
		t.Errorf("连接恢复后应自动加载:\n%s", v)
	}
	// 断线后换选择：不发请求，提示未连接。
	m, _ = send(m, watchEndMsg{link: m.link})
	m, cmd = send(m, key("j"))
	if cmd != nil || !strings.Contains(m.View(), "未连接，无法读取运行记录") {
		t.Errorf("断线后换选择:\n%s", m.View())
	}
}

func TestTaskPanelEmptyAndErrors(t *testing.T) {
	testsandbox.New(t)
	t.Run("没有任务", func(t *testing.T) {
		api, m := newLoaded(t)
		m = openPanel(t, api, m)
		if !strings.Contains(m.View(), "没有任务") {
			t.Errorf("\n%s", m.View())
		}
	})
	t.Run("任务没有运行记录", func(t *testing.T) {
		api, m := newLoaded(t)
		api.tasks = twoTasks()
		m = openPanel(t, api, m)
		if !strings.Contains(m.View(), "没有运行记录") {
			t.Errorf("\n%s", m.View())
		}
	})
	t.Run("读取任务失败", func(t *testing.T) {
		api, m := newLoaded(t)
		api.tasksErr = errors.New("internal: 调度器不可用")
		m = openPanel(t, api, m)
		if !strings.Contains(m.View(), "读取任务失败: internal: 调度器不可用") {
			t.Errorf("\n%s", m.View())
		}
	})
	t.Run("刷新失败保留旧数据", func(t *testing.T) {
		api, m := newLoaded(t)
		api.tasks, api.runs = twoTasks(), runsFor()
		m = openPanel(t, api, m)
		api.tasksErr = errors.New("超时")
		ev := taskRunEvent()
		ev.link = m.link
		m, cmd := send(m, ev)
		m = settle(t, m, cmd)
		v := m.View()
		if !strings.Contains(v, "读取任务失败，显示的是旧数据: 超时") || !strings.Contains(v, "> daily") {
			t.Errorf("\n%s", v)
		}
	})
	t.Run("读取运行记录失败", func(t *testing.T) {
		api, m := newLoaded(t)
		api.tasks = twoTasks()
		api.runsErr = errors.New("not_found: 无此任务")
		m = openPanel(t, api, m)
		if !strings.Contains(m.View(), "读取运行记录失败: not_found: 无此任务") {
			t.Errorf("\n%s", m.View())
		}
	})
}

func TestTaskPanelKeepsSelectionByID(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	api.tasks, api.runs = twoTasks(), runsFor()
	m = openPanel(t, api, m)
	m, cmd := send(m, key("j"))
	m = settle(t, m, cmd)
	// 列表重排：选中的 once 移到第一位，选择按 ID 跟随。
	api.tasks = []*kernelv1.TaskInfo{twoTasks()[1], twoTasks()[0]}
	ev := taskRunEvent()
	ev.link = m.link
	m, cmd = send(m, ev)
	m = settle(t, m, cmd)
	if m.tasks.selID != "once" || m.tasks.selected != 0 {
		t.Errorf("选择应按 ID 跟随：%q 下标 %d", m.tasks.selID, m.tasks.selected)
	}
	// 选中的任务消失：夹回范围内并换成存在的任务。
	api.tasks = twoTasks()[:1]
	m, cmd = send(m, ev)
	m = settle(t, m, cmd)
	if m.tasks.selID != "daily" || m.tasks.selected != 0 || !strings.Contains(m.View(), "run-2") {
		t.Errorf("任务消失后：%q 下标 %d\n%s", m.tasks.selID, m.tasks.selected, m.View())
	}
	// 全部消失。
	api.tasks = nil
	m, cmd = send(m, ev)
	m = settle(t, m, cmd)
	if !strings.Contains(m.View(), "没有任务") || m.tasks.selID != "" {
		t.Errorf("任务清空后:\n%s", m.View())
	}
}

func TestTaskPanelLayoutBounds(t *testing.T) {
	testsandbox.New(t)
	var many []*kernelv1.TaskInfo
	for i := 0; i < 12; i++ {
		many = append(many, &kernelv1.TaskInfo{Id: "task-" + string(rune('a'+i)), Handler: "h", Enabled: true, TriggerSummary: "每 5 分钟，很长很长很长很长很长的触发说明"})
	}
	var runs []*kernelv1.TaskRun
	for i := 0; i < 10; i++ {
		runs = append(runs, &kernelv1.TaskRun{RunId: "run-" + string(rune('a'+i)), ScheduledForNs: taskBase, Status: "succeeded"})
	}
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}, tasks: many, runs: map[string][]*kernelv1.TaskRun{}}
	for _, task := range many {
		api.runs[task.Id] = runs
	}
	for _, size := range [][2]int{{80, 24}, {40, 16}, {120, 40}, {20, 12}} {
		w, h := size[0], size[1]
		m := openPanel(t, api, loaded(t, api, w, h))
		for i := 0; i < 9; i++ { // 选到第 10 个任务：滚动窗口必须包含它
			var cmd func() tea.Msg
			m, cmd = send(m, key("j"))
			m = settle(t, m, cmd)
		}
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) > h {
			t.Errorf("%dx%d：行数 %d 超出窗口高度\n%s", w, h, len(lines), v)
		}
		for _, l := range lines {
			if got := lipgloss.Width(l); got > w {
				t.Errorf("%dx%d：行宽 %d 超出: %q", w, h, got, l)
			}
		}
		if !strings.Contains(v, "> task-j") {
			t.Errorf("%dx%d：选中的任务必须可见:\n%s", w, h, v)
		}
		if !strings.Contains(lines[len(lines)-2], "未急停") {
			t.Errorf("%dx%d：状态栏应贴底:\n%s", w, h, v)
		}
	}
}

// 任务列表刷新失败会多出一行“显示的是旧数据”，运行记录填满剩余高度时总行数仍不得超出窗口；窄终端里“未连接”占位也不得超宽。
func TestTaskPanelLayoutWithRefreshErrorAndNarrowPlaceholder(t *testing.T) {
	testsandbox.New(t)
	var runs []*kernelv1.TaskRun
	for i := 0; i < 10; i++ {
		runs = append(runs, &kernelv1.TaskRun{RunId: "run-" + string(rune('a'+i)), ScheduledForNs: taskBase, Status: "succeeded"})
	}
	api := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}, tasks: twoTasks(),
		runs: map[string][]*kernelv1.TaskRun{"daily": runs, "once": runs}}
	for _, h := range []int{12, 14, 16, 20} {
		m := openPanel(t, api, loaded(t, api, 80, h))
		api.tasksErr = errors.New("超时")
		ev := taskRunEvent()
		ev.link = m.link
		m, cmd := send(m, ev)
		m = settle(t, m, cmd)
		api.tasksErr = nil
		v := m.View()
		if !strings.Contains(v, "读取任务失败，显示的是旧数据") {
			t.Fatalf("h=%d 前提不成立:\n%s", h, v)
		}
		if n := len(strings.Split(v, "\n")); n > h {
			t.Errorf("h=%d：任务刷新失败时行数 %d 超出窗口高度\n%s", h, n, v)
		}
	}
	// 窄终端、未连接且没有任务数据。
	api2 := &fakeAPI{snap: Snapshot{Status: status("v1", false), Plugins: threePlugins()}, tasks: twoTasks(), runs: runsFor()}
	m := loaded(t, api2, 20, 12)
	m, _ = send(m, watchEndMsg{link: m.link})
	m, _ = send(m, key("t"))
	for _, l := range strings.Split(m.View(), "\n") {
		if got := lipgloss.Width(l); got > 20 {
			t.Errorf("未连接占位行宽 %d 超出 20: %q", got, l)
		}
	}
}

func TestTaskPanelEscapesServerText(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	api.tasks = []*kernelv1.TaskInfo{{Id: "ev\x1b[2Jil", Handler: "h\nx", Enabled: true, TriggerSummary: "t\u202ex"}}
	api.runs = map[string][]*kernelv1.TaskRun{"ev\x1b[2Jil": {{RunId: "r\x07", Status: "s\r", Reason: "原因\x1b]0;pwn\x07"}}}
	m = openPanel(t, api, m)
	v := m.View()
	for _, bad := range []string{"\x1b", "\x07", "\r", "\u202e"} {
		if strings.Contains(v, bad) {
			t.Errorf("面板含未转义的 %q:\n%q", bad, v)
		}
	}
	for _, want := range []string{`ev\x1b[2Jil`, `h\x0ax`, `\u202e`, `\x07`} {
		if !strings.Contains(v, want) {
			t.Errorf("缺少转义后的 %q:\n%s", want, v)
		}
	}
}
