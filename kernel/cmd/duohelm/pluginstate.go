package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

const (
	// kernelActor 是内核自身写审计时的 actor（与 scheduler.AuditActor 同值）。
	kernelActor = "kernel"
	// topicPluginState 是插件状态变化在事件总线上的 Topic。
	topicPluginState = "plugin.state"
	// actionPluginState 是插件状态变化的审计 action。
	actionPluginState = "plugin.state"
	// pluginStateWriteTimeout 是写一条 plugin.state 审计的上限：超时只记日志，不阻塞后面的事件。
	pluginStateWriteTimeout = 10 * time.Second
)

// PluginStateEvent 是 topicPluginState 事件的 Payload：一个插件目录下的 supervisor 发生了一次状态变化。
type PluginStateEvent struct {
	// PluginID 是变化后 Status.PluginID；清单读不出或解析失败时为空串。
	PluginID string
	// PluginDir 是插件目录名（filepath.Base），清单损坏的插件也有它。
	PluginDir string
	From, To  supervisor.State
	Reason    string
}

// statePump 把 supervisor 的状态变化落成审计与总线事件。
//
// supervisor 的 OnStateChange 回调是在它的 ctl 之下同步调用的，约定回调必须快速返回、不得做阻塞 I/O
// （见 docs/subsystems/plugin-supervisor.md）。写审计是带 fsync 的 SQLite 写事务，所以回调只把事件放进
// 一个无界的先进先出队列（push 不阻塞、不丢弃），由唯一的后台协程依次“先写审计、再发布事件”：
// 审计是已提交的事实，事件在它之后发布（与 scheduler 的 sched_run 同口径）。单个队列保证全局先进先出，
// 所以同一个插件的事件顺序与回调顺序一致。
//
// close 在停用全部插件之后调用：它让后台协程排空队列后退出，保证每条 plugin.state 审计都先于 kernel.stop。
type statePump struct {
	log    *audit.Log
	bus    *eventbus.Bus
	logger *slog.Logger
	// base 是写审计用的上下文：脱离 daemon 的取消（停机时 ctx 已取消，而停用过程中的状态变化仍要落审计）。
	base context.Context

	mu     sync.Mutex
	cond   *sync.Cond
	queue  []PluginStateEvent
	closed bool
	done   chan struct{}
}

func newStatePump(base context.Context, log *audit.Log, bus *eventbus.Bus, logger *slog.Logger) *statePump {
	p := &statePump{log: log, bus: bus, logger: logger, base: base, done: make(chan struct{})}
	p.cond = sync.NewCond(&p.mu)
	go p.run()
	return p
}

// callback 返回插件目录 pluginDir 对应的 Supervisor 的 OnStateChange 回调。目录名在构造时由闭包捕获：
// 回调本身不传目录，而清单损坏的插件（pluginID 为空串）只能靠它区分。
func (p *statePump) callback(pluginDir string) func(string, supervisor.State, supervisor.State, string) {
	return func(pluginID string, from, to supervisor.State, reason string) {
		p.push(PluginStateEvent{PluginID: pluginID, PluginDir: pluginDir, From: from, To: to, Reason: reason})
	}
}

func (p *statePump) push(ev PluginStateEvent) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.logger.Warn("事件泵已关闭，丢弃一条插件状态变化", "plugin_dir", ev.PluginDir, "from", ev.From, "to", ev.To)
		return
	}
	p.queue = append(p.queue, ev)
	p.mu.Unlock()
	p.cond.Signal()
}

// close 停止接收新事件，等待队列排空（全部写完审计并发布）后返回。可重复调用。
func (p *statePump) close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cond.Broadcast()
	<-p.done
}

func (p *statePump) run() {
	defer close(p.done)
	for {
		p.mu.Lock()
		for len(p.queue) == 0 && !p.closed {
			p.cond.Wait()
		}
		if len(p.queue) == 0 { // closed 且已排空
			p.mu.Unlock()
			return
		}
		batch := p.queue
		p.queue = nil
		p.mu.Unlock()
		for _, ev := range batch {
			p.handle(ev)
		}
	}
}

func (p *statePump) handle(ev PluginStateEvent) {
	// pluginID 非空时事件属于该插件；为空（清单读不出）时没有插件身份可言，归内核。
	actor := kernelActor
	if ev.PluginID != "" {
		actor = "plugin:" + ev.PluginID
	}
	ctx, cancel := context.WithTimeout(p.base, pluginStateWriteTimeout)
	defer cancel()
	_, err := p.log.Append(ctx, audit.Entry{Actor: actor, Action: actionPluginState, Payload: map[string]any{
		"plugin_id":  ev.PluginID,
		"plugin_dir": ev.PluginDir,
		"from":       string(ev.From),
		"to":         string(ev.To),
		"reason":     ev.Reason,
	}})
	if err != nil {
		// 无法落审计也不能反过来影响插件托管：只记错误日志，事件照常发布。
		p.logger.Error("写入 plugin.state 审计失败", "plugin_dir", ev.PluginDir, "from", ev.From, "to", ev.To, "error", err)
	}
	p.bus.Publish(eventbus.Event{Topic: topicPluginState, Payload: ev})
}
