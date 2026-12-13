package tui

import (
	"context"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

const (
	// refreshInterval 是快照定时刷新的间隔（M3.5a；M3.5b 起由事件流驱动）。
	refreshInterval = 5 * time.Second
	// snapshotTimeout 是一次快照（两个一元调用）的超时；pluginOpTimeout 与 CLI 同口径：停用要等插件有序退出，
	// 清单允许的最长 Shutdown 时限是 30 秒，再留出余量。
	snapshotTimeout = 10 * time.Second
	pluginOpTimeout = 60 * time.Second
)

// connState 是与内核的连接状态。M3.5a 没有自动重连：刷新失败即“已断开”，下一次定时刷新成功后恢复“已连接”。
type connState int

const (
	connConnecting connState = iota // 启动后尚未得到第一次刷新结果
	connConnected
	connDisconnected
)

// 消息（所有 I/O 结果都经消息回到 Update）。
type (
	tickMsg     struct{}
	snapshotMsg struct {
		gen  int // 发起刷新时的 Model.gen，与当前不符说明期间有操作完成，结果可能比操作旧
		snap Snapshot
		err  error
		at   time.Time
	}
	opMsg struct {
		op     PluginOp
		name   string
		plugin *kernelv1.PluginInfo
		err    error
	}
)

// Config 是 [New] 的参数。
type Config struct {
	API   API
	Clock client.Clock    // 取“最近刷新时间”；nil 为 client.SystemClock
	Ctx   context.Context // Model 的值接收者必须携带命令用的 ctx；Run 里取消它即让进行中的调用结束
	// Tick 返回“下一次定时刷新”的命令；nil 为 5 秒后投递 tickMsg 的 tea.Tick。
	Tick func() tea.Cmd
}

// Model 是 TUI 的全部状态。Update / View 是纯函数式的（值接收者，不修改传入的切片）。
type Model struct {
	api   API
	clock client.Clock
	ctx   context.Context
	tick  func() tea.Cmd

	width, height int

	conn        connState
	snap        *Snapshot
	refreshedAt time.Time
	refreshErr  string // 最近一次刷新失败的原因（已转义）；成功后清空
	refreshing  bool   // 已有一次快照在进行，定时刷新不重叠发起
	gen         int    // 每次操作完成加一

	selected int    // 选中的插件下标
	selName  string // 选中的插件名：刷新后按名称找回选择，不因列表变化跳到别的插件

	opBusy    bool
	notice    string
	noticeErr bool
}

// New 构造初始 Model。
func New(cfg Config) Model {
	m := Model{api: cfg.API, clock: cfg.Clock, ctx: cfg.Ctx, tick: cfg.Tick}
	if m.clock == nil {
		m.clock = client.SystemClock
	}
	if m.ctx == nil {
		m.ctx = context.Background()
	}
	if m.tick == nil {
		m.tick = func() tea.Cmd { return tea.Tick(refreshInterval, func(time.Time) tea.Msg { return tickMsg{} }) }
	}
	return m
}

// Init 立即取一次快照并开始定时刷新。
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.snapshotCmd(), m.tick())
}

// snapshotCmd 构造取快照的命令；调用者负责同时把 refreshing 置为 true。
func (m Model) snapshotCmd() tea.Cmd {
	api, clock, ctx, gen := m.api, m.clock, m.ctx, m.gen
	return func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
		defer cancel()
		snap, err := api.Snapshot(cctx)
		return snapshotMsg{gen: gen, snap: snap, err: err, at: clock.Now()}
	}
}

func (m Model) opCmd(op PluginOp, name string) tea.Cmd {
	api, ctx := m.api, m.ctx
	return func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, pluginOpTimeout)
		defer cancel()
		p, err := api.PluginOp(cctx, op, name)
		return opMsg{op: op, name: name, plugin: p, err: err}
	}
}

// Update 处理一条消息。
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case tea.KeyMsg:
		return m.onKey(msg)
	case tickMsg:
		if m.refreshing {
			return m, m.tick() // 上一次刷新还没回来：不重叠发起，只续订下一次定时
		}
		m.refreshing = true
		return m, tea.Batch(m.snapshotCmd(), m.tick())
	case snapshotMsg:
		return m.onSnapshot(msg)
	case opMsg:
		return m.onOp(msg)
	}
	return m, nil
}

func (m Model) onSnapshot(msg snapshotMsg) (tea.Model, tea.Cmd) {
	m.refreshing = false
	if msg.gen != m.gen {
		// 发起这次刷新之后又有操作完成：这份快照可能比操作的结果旧，丢弃并立即重取。
		m.refreshing = true
		return m, m.snapshotCmd()
	}
	if msg.err != nil {
		m.conn = connDisconnected
		m.refreshErr = clean(msg.err.Error())
		if !m.opBusy {
			m.clearNotice() // 旧的操作反馈让位给刷新失败的原因，否则它会永久遮蔽 refreshErr
		}
		return m, nil
	}
	snap := msg.snap
	if m.conn != connConnected && m.noticeErr && !m.opBusy {
		m.clearNotice() // 断线 / 启动期间留下的错误提示（如“未连接，无法…”）在恢复连接后已过期
	}
	m.conn = connConnected
	m.snap = &snap
	m.refreshedAt = msg.at
	m.refreshErr = ""
	m.reselect()
	return m, nil
}

func (m *Model) clearNotice() { m.notice, m.noticeErr = "", false }

func (m Model) onOp(msg opMsg) (tea.Model, tea.Cmd) {
	m.opBusy = false
	m.gen++
	name := clean(msg.name)
	if msg.err != nil {
		m.notice, m.noticeErr = msg.op.verb()+" "+name+" 失败: "+clean(msg.err.Error()), true
		return m, nil
	}
	m.notice, m.noticeErr = "已"+msg.op.verb()+" "+name, false
	if m.snap != nil && msg.plugin != nil {
		plugins := append([]*kernelv1.PluginInfo(nil), m.snap.Plugins...)
		for i, p := range plugins {
			if p.GetName() == msg.plugin.GetName() {
				plugins[i] = msg.plugin
			}
		}
		m.snap = &Snapshot{Status: m.snap.Status, Plugins: plugins}
	}
	return m, nil
}

// reselect 在插件列表变化后按名称找回选择；原来选中的插件不见了就把下标夹回范围内。
func (m *Model) reselect() {
	plugins := m.plugins()
	for i, p := range plugins {
		if p.GetName() == m.selName {
			m.selected = i
			return
		}
	}
	m.moveTo(m.selected)
}

// moveTo 把选择移到 i（夹到 [0, n-1]），并记下选中的插件名。
func (m *Model) moveTo(i int) {
	plugins := m.plugins()
	if len(plugins) == 0 {
		m.selected, m.selName = 0, ""
		return
	}
	m.selected = min(max(i, 0), len(plugins)-1)
	m.selName = plugins[m.selected].GetName()
}

func (m Model) plugins() []*kernelv1.PluginInfo {
	if m.snap == nil {
		return nil
	}
	return m.snap.Plugins
}

func (m Model) onKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	cols := m.columns()
	n := len(m.plugins())
	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "left", "h":
		m.moveTo(m.selected - 1)
	case "right", "l":
		m.moveTo(m.selected + 1)
	case "up", "k":
		m.moveTo(m.selected - cols)
	case "down", "j":
		switch {
		case m.selected+cols < n:
			m.moveTo(m.selected + cols)
		case m.selected/cols < (n-1)/cols: // 下面还有一行（不满）：落到最后一张
			m.moveTo(n - 1)
		}
	case "s":
		return m.startOp(OpStart)
	case "x":
		return m.startOp(OpStop)
	case "p":
		return m.startOp(OpPause)
	}
	return m, nil
}

// startOp 对选中的插件发起操作。没有插件、已有操作进行中或当前未连接时只给出提示，不发请求。
func (m Model) startOp(op PluginOp) (tea.Model, tea.Cmd) {
	plugins := m.plugins()
	switch {
	case m.opBusy:
		m.notice, m.noticeErr = "上一个操作尚未完成", true
		return m, nil
	case m.conn != connConnected:
		m.notice, m.noticeErr = "未连接，无法"+op.verb()+"插件", true
		return m, nil
	case len(plugins) == 0:
		m.notice, m.noticeErr = "没有可操作的插件", true
		return m, nil
	}
	name := plugins[m.selected].GetName()
	m.opBusy = true
	m.notice, m.noticeErr = "正在"+op.verb()+" "+clean(name)+" …", false
	return m, m.opCmd(op, name)
}
