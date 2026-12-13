package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

const (
	// 未收到窗口大小时按 defaultWidth 处理；卡片最窄 minCardWidth 列，所以 ≥ 80 列才会多列，更窄的终端单列。
	defaultWidth = 80
	minCardWidth = 40
	maxColumns   = 4
	cardHeight   = 6 // 上下边框各 1 行 + 4 行内容
	// 卡片墙之外占用的行：标题、滚动提示、提示行、状态栏、快捷键栏。
	chromeLines = 5
)

// 固定文字：无色终端与自动化断言（探针 P9）依赖它们，不能只靠颜色表达。
const haltedText = "HALTED 已急停"

var (
	barStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("238"))
	haltedBarStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("231")).Background(lipgloss.Color("196"))
	titleStyle     = lipgloss.NewStyle().Bold(true)
	dimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	errStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	okStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("114"))
	cardStyle      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	selCardStyle   = cardStyle.BorderForeground(lipgloss.Color("39"))
)

// trunc 把 s 截到 w 个显示列以内（按显示宽度而不是字符数，CJK 占两列）。
func trunc(s string, w int) string {
	if w <= 0 {
		return ""
	}
	return lipgloss.NewStyle().MaxWidth(w).Render(s)
}

func (m Model) viewWidth() int {
	if m.width <= 0 {
		return defaultWidth
	}
	return m.width
}

// columns 返回卡片墙的列数：每 minCardWidth（40）列一列，最多 maxColumns 列，所以不足 80 列一定是单列。
func (m Model) columns() int {
	return min(max(m.viewWidth()/minCardWidth, 1), maxColumns)
}

// View 渲染整个界面：标题、卡片墙、提示行、底部状态栏与快捷键栏。已知窗口高度时状态栏贴底。
func (m Model) View() string {
	w := m.viewWidth()
	body := m.bodyLines(w)
	if m.height > 0 {
		for len(body) < m.height-2 {
			body = append(body, "")
		}
	}
	body = append(body, m.statusBar(w), trunc(dimStyle.Render(m.keyHelp()), w))
	return strings.Join(body, "\n")
}

// bodyLines 是状态栏之上的全部行：标题、卡片墙、提示行。
func (m Model) bodyLines(w int) []string {
	plugins := m.plugins()
	lines := []string{m.title(w)}
	switch {
	case m.tasks.open:
		lines = append(lines, m.taskLines(w)...)
	case m.snap == nil && m.refreshErr != "":
		lines = append(lines, errStyle.Render(trunc("无法获取内核状态: "+m.refreshErr, w)))
	case m.snap == nil:
		lines = append(lines, dimStyle.Render("正在连接内核 …"))
	case len(plugins) == 0:
		lines = append(lines, dimStyle.Render("没有插件"))
	default:
		lines = append(lines, m.wall(w, plugins)...)
	}
	lines = append(lines, m.messageLine(w))
	return strings.Split(strings.Join(lines, "\n"), "\n") // 卡片行本身是多行文本，展平后才能按行数补齐高度
}

// messageLine 是常驻的提示行，优先级：解除急停的确认提示 > 操作反馈 > 连接中断的说明（此时界面仍显示上一次的快照）> 空行。
func (m Model) messageLine(w int) string {
	switch {
	case m.confirm:
		return errStyle.Bold(true).Render(trunc("确认解除急停？按 y 确认，按其他键取消", w))
	case m.notice != "" && m.noticeErr:
		return errStyle.Render(trunc(m.notice, w))
	case m.notice != "":
		return okStyle.Render(trunc(m.notice, w))
	case m.conn == connReconnecting && m.snap != nil:
		return errStyle.Render(trunc("与内核的连接已断开，显示的是旧数据: "+m.refreshErr+m.retryHint(), w))
	case m.conn == connReconnecting:
		return errStyle.Render(trunc("正在重连"+m.retryHint(), w))
	}
	return ""
}

// retryHint 是重连提示的后缀：正在等待退避时写明还要多久重试，否则说明正在尝试。
func (m Model) retryHint() string {
	if m.retryIn > 0 {
		return fmt.Sprintf("（%d 秒后重试）", int(m.retryIn/time.Second))
	}
	return "（正在重试 …）"
}

// keyHelp 是常驻底部的快捷键栏：随当前模式（确认解除、任务面板、卡片墙）变化。
func (m Model) keyHelp() string {
	switch {
	case m.confirm:
		return "y 确认解除急停   其他键取消"
	case m.tasks.open:
		return "↑↓/jk 选择任务   t 返回   H 急停   R 解除急停   q 退出"
	}
	return "←↓↑→/hjkl 选择  s 启动  x 停用  p 暂停  H 急停  R 解除  t 任务  q 退出"
}

// title 是标题行：插件总数（任务面板里是面板名与任务数）；急停时追加原因与发起方。
func (m Model) title(w int) string {
	s := "DuoHelm"
	switch {
	case m.tasks.open:
		s += "  任务面板"
		if m.tasks.loaded {
			s += fmt.Sprintf("  任务 %d", len(m.tasks.tasks))
		}
	case m.snap != nil:
		s += fmt.Sprintf("  插件 %d", len(m.snap.Plugins))
	}
	if m.halt.GetHalted() {
		s += "  急停原因: " + orDash(clean(m.halt.GetReason())) + "（发起方 " + orDash(clean(m.halt.GetByClient())) + "）"
	}
	return titleStyle.Render(trunc(s, w))
}

// wall 渲染卡片墙：按列数分行，高度已知而放不下时只显示包含选中卡片的那几行。
func (m Model) wall(w int, plugins []*kernelv1.PluginInfo) []string {
	cols := m.columns()
	cardW := (w - (cols - 1)) / cols
	rows := (len(plugins) + cols - 1) / cols
	first, last := 0, rows-1
	if m.height > 0 {
		fit := max((m.height-chromeLines)/cardHeight, 1)
		if rows > fit {
			selRow := m.selected / cols
			first = max(selRow-fit+1, 0)
			last = first + fit - 1
		}
	}
	var out []string
	for r := first; r <= last; r++ {
		var cards []string
		for c := 0; c < cols && r*cols+c < len(plugins); c++ {
			i := r*cols + c
			if c > 0 {
				cards = append(cards, " ")
			}
			cards = append(cards, m.card(plugins[i], i == m.selected, cardW))
		}
		out = append(out, lipgloss.JoinHorizontal(lipgloss.Top, cards...))
	}
	if first > 0 || last < rows-1 {
		out = append(out, dimStyle.Render(trunc(fmt.Sprintf("（显示第 %d-%d 行，共 %d 行）", first+1, last+1, rows), w)))
	}
	return out
}

// card 渲染一张插件卡片：名称、插件 ID、状态（颜色加文字）、是否停用、原因摘要。
func (m Model) card(p *kernelv1.PluginInfo, selected bool, w int) string {
	inner := max(w-4, 1) // 边框 2 + 左右内边距 2
	name := clean(p.GetName())
	if selected {
		name = "> " + name
	}
	state := stateName(p)
	stateLine := stateStyle(p.GetState()).Render(state)
	if p.GetDisabled() {
		stateLine += dimStyle.Render(" · 已停用")
	}
	lines := []string{
		titleStyle.Render(trunc(name, inner)),
		trunc("ID  "+orDash(clean(p.GetPluginId())), inner),
		trunc("状态 "+stateLine, inner), // paused(auto) 加“已停用”在极窄终端里也会超宽，截断以免卡片折行
		trunc("原因 "+orDash(clean(p.GetReason())), inner),
	}
	st := cardStyle
	if selected {
		st = selCardStyle
	}
	return st.Width(w - 2).Render(strings.Join(lines, "\n"))
}

// stateName 与 CLI 的 STATE 列同一口径：小写短名，自动暂停标出 paused(auto)，未知取值显示 unknown。
func stateName(p *kernelv1.PluginInfo) string {
	switch p.GetState() {
	case kernelv1.PluginState_PLUGIN_STATE_OFF:
		return "off"
	case kernelv1.PluginState_PLUGIN_STATE_STARTING:
		return "starting"
	case kernelv1.PluginState_PLUGIN_STATE_ACTIVE:
		return "active"
	case kernelv1.PluginState_PLUGIN_STATE_PAUSED:
		if p.GetAutoPaused() {
			return "paused(auto)"
		}
		return "paused"
	case kernelv1.PluginState_PLUGIN_STATE_FAILED:
		return "failed"
	case kernelv1.PluginState_PLUGIN_STATE_INCOMPATIBLE:
		return "incompatible"
	}
	return "unknown"
}

func stateStyle(s kernelv1.PluginState) lipgloss.Style {
	c := "244" // off / 未知：灰
	switch s {
	case kernelv1.PluginState_PLUGIN_STATE_ACTIVE:
		c = "114"
	case kernelv1.PluginState_PLUGIN_STATE_STARTING, kernelv1.PluginState_PLUGIN_STATE_PAUSED:
		c = "221"
	case kernelv1.PluginState_PLUGIN_STATE_FAILED, kernelv1.PluginState_PLUGIN_STATE_INCOMPATIBLE:
		c = "203"
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(c))
}

// statusBar 是常驻底部的状态栏：急停（固定文字，急停时排在最前并整条高亮，窄终端截断时也最后才丢）、连接状态、内核版本、最近刷新时间。
// 还没有快照时急停状态是“未知”而不是“未急停”。
func (m Model) statusBar(w int) string {
	var segs []string
	halted := false
	switch {
	case m.halt == nil:
		segs = append(segs, "急停状态未知")
	case m.halt.GetHalted():
		halted = true
		segs = append(segs, haltedText)
	default:
		segs = append(segs, "未急停")
	}
	segs = append(segs, connText(m.conn))
	version := "-"
	if m.snap != nil {
		version = orDash(clean(m.snap.Status.GetKernelVersion()))
	}
	segs = append(segs, "内核 "+version)
	refreshed := "-"
	if !m.refreshedAt.IsZero() {
		refreshed = m.refreshedAt.Local().Format("15:04:05")
	}
	segs = append(segs, "刷新 "+refreshed)
	st := barStyle
	if halted {
		st = haltedBarStyle
	}
	return st.Width(w).Render(trunc(" "+strings.Join(segs, " │ "), w))
}

func connText(c connState) string {
	switch c {
	case connConnected:
		return "已连接"
	case connReconnecting:
		return "正在重连"
	}
	return "正在连接"
}
