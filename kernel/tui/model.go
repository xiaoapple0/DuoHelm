package tui

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

const (
	// snapshotTimeout 是一次快照（两个一元调用，重连时另含重新拨号）的超时；pluginOpTimeout 与 CLI 同口径：停用要等插件有序退出，
	// 清单允许的最长 Shutdown 时限是 30 秒，再留出余量。haltTimeout 是急停 / 解除的超时（同 CLI 的一元调用；任务面板查询见 queryTimeout）。
	snapshotTimeout = 10 * time.Second
	pluginOpTimeout = 60 * time.Second
	haltTimeout     = 10 * time.Second

	// 断线重连的指数退避：第 n 次失败后等 1s、2s、4s … 上限 30s；事件流收到第一条消息（含心跳）才算连接稳定、退避归零。
	backoffMin = time.Second
	backoffMax = 30 * time.Second
)

// backoffFor 返回第 attempt 次（从 0 起）失败之后的等待时间。
func backoffFor(attempt int) time.Duration {
	d := backoffMin
	for i := 0; i < attempt && d < backoffMax; i++ {
		d *= 2
	}
	return min(d, backoffMax)
}

// connState 是与内核的连接状态。
type connState int

const (
	connConnecting   connState = iota // 启动后尚未得到第一份快照
	connConnected                     // 快照成功且事件流已订阅
	connReconnecting                  // 事件流中断或快照失败：等待退避 / 正在重新拨号取快照，界面继续显示旧数据
)

// 消息（所有 I/O 结果都经消息回到 Update）。link 是连接代数：每次进入重连加一，带着旧 link 的消息一律作废。
type (
	snapshotMsg struct {
		link int
		gen  int // 发起刷新时的 Model.gen，与当前不符说明期间有本地变更（操作完成、急停事件），结果可能比它旧
		snap Snapshot
		err  error
		at   time.Time
	}
	retryMsg struct{ link int } // 退避结束：重新拨号并取快照
	opMsg    struct {
		op     PluginOp
		name   string
		plugin *kernelv1.PluginInfo
		err    error
	}
	haltMsg struct {
		seq    int
		resume bool
		state  *kernelv1.HaltState
		err    error
	}
)

// Config 是 [New] 的参数。
type Config struct {
	API   API
	Clock client.Clock    // 取“最近刷新时间”；nil 为 client.SystemClock
	Ctx   context.Context // Model 的值接收者必须携带命令用的 ctx；Run 里取消它即让进行中的调用结束
	// After 返回“d 之后投递 msg”的命令（重连退避）；nil 为 tea.Tick。
	After func(d time.Duration, msg tea.Msg) tea.Cmd
	// Send 把事件流泵里的消息送回程序（Run 里是 Program.Send）；nil 表示不订阅事件流（只用于不关心事件的测试）。
	Send func(tea.Msg)
	// Go 启动事件流泵的 goroutine，返回 false 表示已在关闭、没有启动；nil 为直接 go。Run 用它在返回前等待泵退出。
	Go func(func()) bool
}

// Model 是 TUI 的全部状态。Update / View 是纯函数式的（值接收者，不修改传入的切片）。
type Model struct {
	api   API
	clock client.Clock
	ctx   context.Context
	after func(time.Duration, tea.Msg) tea.Cmd
	send  func(tea.Msg)
	spawn func(func()) bool

	width, height int

	conn        connState
	snap        *Snapshot
	halt        *kernelv1.HaltState // 最近一次已知的急停状态；nil 是“未知”（还没有任何来源）
	refreshedAt time.Time
	refreshErr  string // 最近一次快照 / 连接失败的原因（已转义）；恢复后清空
	refreshing  bool   // 已有一次快照在进行
	dirty       bool   // 快照进行期间又收到需要刷新的事件：回来之后再取一次
	gen         int    // 每次本地变更（操作完成、急停事件）加一

	link         int                // 连接代数
	live         bool               // 当前代的快照已成功且事件流已启动
	cancelStream context.CancelFunc // 结束当前代的事件流
	attempt      int                // 连续失败次数（决定退避）
	retryIn      time.Duration      // 正在等待的退避时间；0 表示没有在等待（正在尝试，或已连接）

	selected int    // 选中的插件下标
	selName  string // 选中的插件名：刷新后按名称找回选择，不因列表变化跳到别的插件

	opBusy    bool
	notice    string
	noticeErr bool

	haltSeq  int  // 最近一次发出的急停 / 解除请求的序号
	haltBusy bool // 最近一次请求还没有返回
	confirm  bool // 正在等待解除急停的二次确认（再按 y）

	tasks taskPanel
}

// New 构造初始 Model。
func New(cfg Config) Model {
	m := Model{api: cfg.API, clock: cfg.Clock, ctx: cfg.Ctx, after: cfg.After, send: cfg.Send}
	if m.clock == nil {
		m.clock = client.SystemClock
	}
	if m.ctx == nil {
		m.ctx = context.Background()
	}
	if m.after == nil {
		m.after = func(d time.Duration, msg tea.Msg) tea.Cmd {
			return tea.Tick(d, func(time.Time) tea.Msg { return msg })
		}
	}
	m.spawn = cfg.Go
	if m.spawn == nil {
		m.spawn = func(f func()) bool { go f(); return true }
	}
	m.refreshing = true // Init 会立即取第一份快照
	return m
}

// Init 立即取第一份快照；成功后才订阅事件流（先快照再订阅）。
func (m Model) Init() tea.Cmd { return m.snapshotCmd(false) }

// snapshotCmd 构造取快照的命令；调用者负责同时把 refreshing 置为 true。redial 为 true 时先重新读取状态文件拨号（重连用）。
func (m Model) snapshotCmd(redial bool) tea.Cmd {
	api, clock, ctx, gen, link := m.api, m.clock, m.ctx, m.gen, m.link
	return func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
		defer cancel()
		if redial {
			if err := api.Redial(cctx); err != nil {
				return snapshotMsg{link: link, gen: gen, err: err, at: clock.Now()}
			}
		}
		snap, err := api.Snapshot(cctx)
		return snapshotMsg{link: link, gen: gen, snap: snap, err: err, at: clock.Now()}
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

// haltCmd 发出急停（resume 为 false）或解除。redial 为 true（当前并非已连接，客户端持有的地址 / Token 可能已随内核重启失效）时先重新拨号。
func (m Model) haltCmd(seq int, resume, redial bool) tea.Cmd {
	api, ctx := m.api, m.ctx
	return func() tea.Msg {
		cctx, cancel := context.WithTimeout(ctx, haltTimeout)
		defer cancel()
		if redial {
			if err := api.Redial(cctx); err != nil {
				return haltMsg{seq: seq, resume: resume, err: err}
			}
		}
		var st *kernelv1.HaltState
		var err error
		if resume {
			st, err = api.Resume(cctx, "")
		} else {
			st, err = api.Halt(cctx, "")
		}
		return haltMsg{seq: seq, resume: resume, state: st, err: err}
	}
}

// watchCmd 启动当前代的事件流泵；没有 Send（测试）或已在关闭时什么也不做。
func (m Model) watchCmd(ctx context.Context, link int) tea.Cmd {
	api, send, spawn := m.api, m.send, m.spawn
	return func() tea.Msg {
		if send != nil {
			spawn(func() { pump(ctx, api, link, send) })
		}
		return nil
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
	case snapshotMsg:
		return m.onSnapshot(msg)
	case retryMsg:
		if msg.link != m.link || m.conn != connReconnecting || m.refreshing {
			return m, nil
		}
		m.retryIn = 0
		m.refreshing = true
		return m, m.snapshotCmd(true)
	case watchMsg:
		return m.onWatch(msg)
	case watchEndMsg:
		if msg.link != m.link || !m.live {
			return m, nil
		}
		return m.beginReconnect(endReason(msg.err))
	case opMsg:
		return m.onOp(msg)
	case haltMsg:
		return m.onHalt(msg)
	case tasksMsg:
		return m.onTasks(msg)
	case runsMsg:
		return m.onRuns(msg)
	}
	return m, nil
}

// endReason 把事件流的结束原因写成给人看的一句话。
func endReason(err error) string {
	switch {
	case errors.Is(err, client.ErrStreamIdle):
		return "事件流 90 秒没有收到任何消息（看门狗超时）"
	case err == nil:
		return "内核关闭了事件流（可能已停机）"
	}
	return "事件流中断: " + err.Error()
}

// beginReconnect 作废当前代的一切（事件流、在途快照与定时），进入“正在重连”并安排退避之后的重试。
func (m Model) beginReconnect(reason string) (tea.Model, tea.Cmd) {
	if m.cancelStream != nil {
		m.cancelStream()
		m.cancelStream = nil
	}
	m.link++
	m.live, m.refreshing, m.dirty = false, false, false
	m.conn = connReconnecting
	m.refreshErr = clean(reason)
	if !m.opBusy && !m.haltBusy {
		m.clearNotice() // 旧的操作反馈让位给连接状态，否则它会遮蔽 refreshErr
	}
	m.confirm = false // 连接状态变了，解除急停的确认作废（再次确认时重新核对）
	m.retryIn = backoffFor(m.attempt)
	m.attempt++
	return m, m.after(m.retryIn, retryMsg{link: m.link})
}

func (m Model) onSnapshot(msg snapshotMsg) (tea.Model, tea.Cmd) {
	if msg.link != m.link {
		return m, nil // 属于已作废的旧连接代，不动 refreshing（那是新一代的状态）
	}
	m.refreshing = false
	if msg.gen != m.gen && msg.err == nil {
		// 发起这次刷新之后又有本地变更：这份快照可能比它旧，丢弃并立即重取。
		m.refreshing = true
		return m, m.snapshotCmd(false)
	}
	if msg.err != nil {
		return m.beginReconnect(msg.err.Error())
	}
	snap := msg.snap
	if m.conn != connConnected && m.noticeErr && !m.opBusy && !m.haltBusy {
		m.clearNotice() // 断线 / 启动期间留下的错误提示（如“未连接，无法…”）在恢复连接后已过期
	}
	m.conn = connConnected
	m.retryIn = 0
	m.snap = &snap
	m.setHalt(snap.Status.GetHalt())
	m.refreshedAt = msg.at
	m.refreshErr = ""
	m.reselect()

	var cmds []tea.Cmd
	if !m.live {
		// 先取到快照再订阅：重连成功的标志。
		m.live = true
		sctx, cancel := context.WithCancel(m.ctx)
		m.cancelStream = cancel
		cmds = append(cmds, m.watchCmd(sctx, m.link))
		if m.tasks.open {
			cmds = append(cmds, m.tasksCmd())
		}
	}
	if m.dirty {
		m.dirty = false
		m.refreshing = true
		cmds = append(cmds, m.snapshotCmd(false))
	}
	return m, tea.Batch(cmds...)
}

// requestRefresh 请求重新取快照；已有一次在进行时只记下“回来后再取一次”，事件风暴不会并发出一堆请求。
func (m *Model) requestRefresh() tea.Cmd {
	if m.refreshing {
		m.dirty = true
		return nil
	}
	m.refreshing = true
	return m.snapshotCmd(false)
}

// setHalt 记下最新的急停状态；解除后正在等待的确认作废。
func (m *Model) setHalt(h *kernelv1.HaltState) {
	m.halt = h
	if !h.GetHalted() {
		m.confirm = false
	}
}

func (m Model) onWatch(msg watchMsg) (tea.Model, tea.Cmd) {
	if msg.link != m.link || !m.live {
		return m, nil
	}
	m.attempt = 0 // 事件流真的送来了消息：连接稳定，退避归零
	switch p := msg.ev.GetPayload().(type) {
	case *kernelv1.Event_HaltChanged:
		// 事件带着完整的急停状态，直接局部更新；同时让此前在途的快照作废，并重取一次以核对。
		m.setHalt(p.HaltChanged.GetHalt())
		m.gen++
		return m, m.requestRefresh()
	case *kernelv1.Event_PluginStateChanged:
		return m, m.requestRefresh()
	case *kernelv1.Event_TaskRun:
		return m, m.refreshTasks()
	case *kernelv1.Event_EventsDropped:
		m.notice, m.noticeErr = fmt.Sprintf("事件流丢弃了 %d 条事件，已重新取快照", p.EventsDropped.GetDropped()), false
		return m, tea.Batch(m.requestRefresh(), m.refreshTasks())
	}
	return m, nil // Heartbeat 与未知类型（新服务端的新事件）：只用于喂看门狗，按契约忽略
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

// onHalt 处理急停 / 解除的结果。只有最近一次请求的结果才更新急停状态与提示（先后两次请求的返回顺序不保证），
// 任何一次返回都让在途快照作废并重取一次，最终以快照为准。
func (m Model) onHalt(msg haltMsg) (tea.Model, tea.Cmd) {
	m.gen++
	if msg.seq == m.haltSeq {
		m.haltBusy = false
		verb := "急停"
		if msg.resume {
			verb = "解除急停"
		}
		switch {
		case msg.err != nil:
			m.notice, m.noticeErr = verb+"失败: "+clean(msg.err.Error()), true
		case msg.state == nil || msg.state.GetHalted() == msg.resume:
			// 契约核对：Halt 成功后必须是已急停、Resume 成功后必须是未急停，否则不向用户报一个与内核实际状态矛盾的“成功”。
			m.notice, m.noticeErr = verb+"请求已返回，但内核报告的急停状态与操作不符，请以状态栏为准并核对 duohelm status", true
		default:
			m.setHalt(msg.state)
			m.notice, m.noticeErr = "已"+verb, false
		}
	}
	if m.conn != connConnected && msg.err != nil {
		// 未连接时急停失败（如重新拨号失败）：再对旧连接取快照必然失败，只会冲掉刚写入的失败提示并额外推高退避，
		// 重连由已有的退避计划负责。
		return m, nil
	}
	return m, m.requestRefresh()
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
	if m.confirm {
		return m.onConfirmKey(msg)
	}
	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "H":
		return m.startHalt()
	case "R":
		return m.askResume()
	case "t":
		return m.toggleTasks()
	}
	if m.tasks.open {
		return m.onTaskKey(msg)
	}
	cols := m.columns()
	n := len(m.plugins())
	switch msg.String() {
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

// startHalt 立即急停，不需要确认（急停只会让系统更安全，门槛应最低）。它也不受“未连接”与“有操作进行中”限制：
// 断线重连期间照样尝试（先重新拨号，因为内核重启后原来的 Token 已失效），失败会在提示行写明原因。
func (m Model) startHalt() (tea.Model, tea.Cmd) {
	m.haltSeq++
	m.haltBusy = true
	m.notice, m.noticeErr = "正在急停 …", false
	return m, m.haltCmd(m.haltSeq, false, m.conn != connConnected)
}

// askResume 解除急停需要二次确认：这里只在确认条件满足时进入确认态，真正发出请求在 [Model.onConfirmKey] 收到 y 之后。
func (m Model) askResume() (tea.Model, tea.Cmd) {
	switch {
	case m.haltBusy:
		m.notice, m.noticeErr = "急停请求尚未完成，请稍后再解除", true
	case m.conn != connConnected:
		m.notice, m.noticeErr = "未连接，无法解除急停", true
	case m.halt == nil:
		m.notice, m.noticeErr = "急停状态未知，无法解除急停", true
	case !m.halt.GetHalted():
		m.notice, m.noticeErr = "当前未急停，无需解除", false
	default:
		m.confirm = true
	}
	return m, nil
}

// onConfirmKey 处理确认态下的按键：只有小写 y 确认（与 CLI 的 resume 一样区分大小写）；Ctrl+C 仍然退出；其余任何键（含 q）取消。
func (m Model) onConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.confirm = false
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "y":
		if m.conn != connConnected || !m.halt.GetHalted() { // 等待确认期间状态变了：重新核对，不盲发
			m.notice, m.noticeErr = "状态已变化，未解除急停，请重新按 R", true
			return m, nil
		}
		m.haltSeq++
		m.haltBusy = true
		m.notice, m.noticeErr = "正在解除急停 …", false
		return m, m.haltCmd(m.haltSeq, true, false)
	}
	m.notice, m.noticeErr = "已取消，未解除急停", false
	return m, nil
}
