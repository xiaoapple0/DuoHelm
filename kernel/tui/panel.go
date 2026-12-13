package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

const (
	// queryTimeout 是任务面板查询（一元调用）的超时，同 CLI 的查询命令。
	queryTimeout = 10 * time.Second
	// taskRunsLimit 是选中任务取回的最近运行记录条数；界面按高度显示其中放得下的部分。
	taskRunsLimit = 10
)

// taskPanel 是任务面板（`t` 切换）的状态：任务列表与选中任务的最近运行记录。数据来自 ListTasks / ListTaskRuns，
// 与快照分开按需获取：面板打开时、连接恢复后、收到任务运行事件时重新取。
type taskPanel struct {
	open bool

	tasks    []*kernelv1.TaskInfo
	loaded   bool   // 任务列表至少成功取到过一次
	err      string // 最近一次取任务列表失败的原因（已转义），成功后清空
	selected int
	selID    string // 选中的任务 ID：刷新后按 ID 找回选择

	runs    []*kernelv1.TaskRun
	runsFor string // runs 属于哪个任务；与 selID 不同说明选中项刚变、记录还没回来
	runsErr string

	tasksSeq, runsSeq int // 每次发起查询加一，只接受最近一次的结果（先后两次查询的返回顺序不保证）
}

type (
	tasksMsg struct {
		seq   int
		tasks []*kernelv1.TaskInfo
		err   error
	}
	runsMsg struct {
		seq  int
		id   string
		runs []*kernelv1.TaskRun
		err  error
	}
)

// tasksCmd 发起一次任务列表查询（回来之后再按选中任务取运行记录）。
func (m *Model) tasksCmd() tea.Cmd {
	m.tasks.tasksSeq++
	seq, api, ctx := m.tasks.tasksSeq, m.api, m.ctx
	return func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, queryTimeout)
		defer cancel()
		ts, err := api.Tasks(cctx)
		return tasksMsg{seq: seq, tasks: ts, err: err}
	}
}

func (m *Model) runsCmd(id string) tea.Cmd {
	m.tasks.runsSeq++
	seq, api, ctx := m.tasks.runsSeq, m.api, m.ctx
	return func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, queryTimeout)
		defer cancel()
		rs, err := api.TaskRuns(cctx, id, taskRunsLimit)
		return runsMsg{seq: seq, id: id, runs: rs, err: err}
	}
}

// refreshTasks 在面板打开且已连接时重新取任务数据；否则返回 nil（关闭时不浪费请求，断线时恢复后会自动重取）。
func (m *Model) refreshTasks() tea.Cmd {
	if !m.tasks.open || m.conn != connConnected {
		return nil
	}
	return m.tasksCmd()
}

// toggleTasks 切换任务面板。打开时（已连接）立即取数据；未连接时显示已有的旧数据，连接恢复后自动重取。
func (m Model) toggleTasks() (tea.Model, tea.Cmd) {
	m.tasks.open = !m.tasks.open
	return m, m.refreshTasks()
}

func (m Model) onTasks(msg tasksMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.tasks.tasksSeq {
		return m, nil
	}
	if msg.err != nil {
		m.tasks.err = clean(msg.err.Error())
		return m, nil
	}
	m.tasks.err = ""
	m.tasks.loaded = true
	m.tasks.tasks = msg.tasks
	idx := -1
	for i, t := range msg.tasks {
		if t.GetId() == m.tasks.selID {
			idx = i
		}
	}
	if idx < 0 { // 选中的任务消失（或第一次）：夹回范围内
		idx = min(m.tasks.selected, len(msg.tasks)-1)
	}
	if idx < 0 {
		m.tasks.selected, m.tasks.selID = 0, ""
		m.tasks.runs, m.tasks.runsFor, m.tasks.runsErr = nil, "", ""
		return m, nil
	}
	m.tasks.selected, m.tasks.selID = idx, msg.tasks[idx].GetId()
	return m, m.runsCmd(m.tasks.selID)
}

func (m Model) onRuns(msg runsMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.tasks.runsSeq || msg.id != m.tasks.selID {
		return m, nil
	}
	if msg.err != nil {
		m.tasks.runsErr = clean(msg.err.Error())
		return m, nil
	}
	m.tasks.runs, m.tasks.runsFor, m.tasks.runsErr = msg.runs, msg.id, ""
	return m, nil
}

// onTaskKey 处理任务面板打开时的选择键：上下（k / j）移动选中的任务，并取该任务的运行记录。左右键无作用。
func (m Model) onTaskKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		return m.moveTask(-1)
	case "down", "j":
		return m.moveTask(1)
	}
	return m, nil
}

func (m Model) moveTask(delta int) (tea.Model, tea.Cmd) {
	n := len(m.tasks.tasks)
	i := min(max(m.tasks.selected+delta, 0), n-1)
	if n == 0 || i == m.tasks.selected {
		return m, nil
	}
	m.tasks.selected, m.tasks.selID = i, m.tasks.tasks[i].GetId()
	m.tasks.runs, m.tasks.runsFor, m.tasks.runsErr = nil, "", ""
	if m.conn != connConnected {
		m.tasks.runsErr = "未连接，无法读取运行记录"
		return m, nil
	}
	return m, m.runsCmd(m.tasks.selID)
}

// formatNs 把 Unix 纳秒时间戳显示为本机时区的“月-日 时:分:秒”；0（未设置）显示 -。
func formatNs(ns int64) string {
	if ns == 0 {
		return "-"
	}
	return time.Unix(0, ns).Local().Format("01-02 15:04:05")
}

// maxCell 是表格非末列的最大显示宽度，超出的截断（末列吃掉剩余宽度，再由整行截断）。
const maxCell = 24

// table 把 rows（第一行是表头，单元格已转义）排成对齐的行：列间两个空格，非末列最宽 maxCell，行首留两列给选中标记。
// sel 是要标记的数据行下标（相对 rows[1:]），-1 表示没有。
func table(rows [][]string, sel int, w int) []string {
	cols := len(rows[0])
	width := make([]int, cols)
	for _, r := range rows {
		for c := 0; c < cols-1; c++ {
			width[c] = max(width[c], min(lipgloss.Width(r[c]), maxCell))
		}
	}
	out := make([]string, 0, len(rows))
	for ri, r := range rows {
		var b strings.Builder
		b.WriteString("  ")
		if sel >= 0 && ri-1 == sel {
			b.Reset()
			b.WriteString("> ")
		}
		for c, cell := range r {
			if c < cols-1 {
				cell = trunc(cell, width[c])
				b.WriteString(cell + strings.Repeat(" ", width[c]-lipgloss.Width(cell)) + "  ")
			} else {
				b.WriteString(cell)
			}
		}
		out = append(out, trunc(b.String(), w))
	}
	return out
}

// taskLines 是任务面板的主体：任务表（选中行标 `> `）、选中任务的最近运行记录。已知窗口高度时，任务表与运行记录平分剩余的行，
// 任务放不下时只显示包含选中任务的那几行。
func (m Model) taskLines(w int) []string {
	t := m.tasks
	if len(t.tasks) == 0 {
		return []string{m.taskPlaceholder(w)}
	}
	taskRows, runRows := len(t.tasks), len(t.runs)
	if m.height > 0 {
		rows := max(m.height-4-3, 2) // 标题、提示行、状态栏、快捷键栏之外，再扣任务表头、运行记录标题与表头
		taskRows = min(taskRows, max(rows/2, 1))
		hint := 0
		if len(t.tasks) > taskRows {
			hint = 1 // 任务放不下时多一行“显示第 a-b 个”
		}
		if t.err != "" {
			hint++ // 任务读取失败时多一行“读取任务失败，显示的是旧数据”
		}
		runRows = min(runRows, max(rows-taskRows-hint, 0))
	}
	first := max(t.selected-taskRows+1, 0)
	if first+taskRows > len(t.tasks) {
		first = len(t.tasks) - taskRows
	}
	data := [][]string{{"ID", "HANDLER", "启用", "下次运行", "触发"}}
	for _, task := range t.tasks[first : first+taskRows] {
		next := "-"
		if task.NextRunNs != nil {
			next = formatNs(task.GetNextRunNs())
		}
		data = append(data, []string{clean(task.GetId()), clean(task.GetHandler()), yesNo(task.GetEnabled()), next, orDash(clean(task.GetTriggerSummary()))})
	}
	lines := table(data, t.selected-first, w)
	if t.err != "" {
		lines = append(lines, errStyle.Render(trunc("  读取任务失败，显示的是旧数据: "+t.err, w)))
	}
	if len(t.tasks) > taskRows {
		lines = append(lines, dimStyle.Render(trunc(fmt.Sprintf("  （显示第 %d-%d 个任务，共 %d 个）", first+1, first+taskRows, len(t.tasks)), w)))
	}
	lines = append(lines, titleStyle.Render(trunc("最近运行记录: "+clean(t.selID), w)))
	switch {
	case t.runsFor != t.selID && t.runsErr != "":
		lines = append(lines, errStyle.Render(trunc("  读取运行记录失败: "+t.runsErr, w)))
	case t.runsFor != t.selID:
		lines = append(lines, dimStyle.Render("  正在加载 …"))
	case len(t.runs) == 0:
		lines = append(lines, dimStyle.Render("  没有运行记录"))
	default:
		runs := [][]string{{"RUN ID", "STATUS", "计划", "开始", "结束", "原因"}}
		for _, r := range t.runs[:runRows] {
			runs = append(runs, []string{clean(r.GetRunId()), clean(r.GetStatus()), formatNs(r.GetScheduledForNs()),
				optNs(r.StartedAtNs), optNs(r.FinishedAtNs), orDash(clean(r.GetReason()))})
		}
		lines = append(lines, table(runs, -1, w)...)
	}
	return lines
}

// taskPlaceholder 是没有任务可显示时的单行说明：区分“正在加载”“加载失败”“未连接”“确实没有任务”。
func (m Model) taskPlaceholder(w int) string {
	t := m.tasks
	switch {
	case t.err != "":
		return errStyle.Render(trunc("读取任务失败: "+t.err, w))
	case t.loaded:
		return dimStyle.Render("没有任务")
	case m.conn != connConnected:
		return dimStyle.Render(trunc("未连接，暂无任务数据（连接恢复后自动加载）", w))
	}
	return dimStyle.Render("正在加载任务 …")
}

func yesNo(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

func optNs(p *int64) string {
	if p == nil {
		return "-"
	}
	return formatNs(*p)
}
