package tui

import (
	"context"
	"sync"

	tea "github.com/charmbracelet/bubbletea"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// watchMsg 是事件流收到的一条消息（含 Heartbeat）；link 是订阅时的连接代数，与当前不符说明它属于已作废的旧流。
type watchMsg struct {
	link int
	ev   *kernelv1.Event
}

// watchEndMsg 表示事件流结束：err 为 client.ErrStreamIdle（看门狗）、连接错误，或 nil（内核正常关闭了流）。
// 因本端取消（退出、主动重连）而结束的流不发这条消息。
type watchEndMsg struct {
	link int
	err  error
}

// pump 在自己的 goroutine 里订阅事件流并把每条消息经 send 交回程序：流的整个生命周期（订阅、接收、Close）都在这一个 goroutine 里，
// 不存在“Close 与 Receive 并发”。ctx 取消（退出或主动重连）时流结束，不再发结束消息；其余结束都发 [watchEndMsg]。
func pump(ctx context.Context, api API, link int, send func(tea.Msg)) {
	s := api.Watch(ctx)
	for s.Receive() {
		send(watchMsg{link: link, ev: s.Event()})
	}
	err := s.Err()
	_ = s.Close() // 关闭只是回收资源，结束原因已由 Err 给出
	if ctx.Err() == nil {
		send(watchEndMsg{link: link, err: err})
	}
}

// tracker 跟踪由程序派生的后台 goroutine，让 [Run] 返回前能确认它们全部退出。Shutdown 之后 Go 不再启动新的 goroutine。
type tracker struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// Go 启动 f；已 Shutdown 返回 false，f 不会运行。
func (t *tracker) Go(f func()) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		f()
	}()
	return true
}

// Shutdown 拒绝新的 goroutine 并等待已启动的全部退出（调用前必须先取消它们依赖的 ctx）。
func (t *tracker) Shutdown() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.wg.Wait()
}
