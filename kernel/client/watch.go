package client

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// StreamIdleTimeout 是事件流空闲看门狗的时限：内核每 30 秒发一条 Heartbeat，90 秒没有收到任何消息就视为连接已死。
const StreamIdleTimeout = 90 * time.Second

// EventStream 是带空闲看门狗的 WatchEvents 流，用法同 connect.ServerStreamForClient：
//
//	for s.Receive() { ev := s.Event() ... }
//	err := s.Err()
//
// 不是并发安全的：Receive / Event / Err / Close 都遵循 connect.ServerStreamForClient 的契约，不得与 Receive 并发调用。
// 要中断阻塞中的 Receive，请取消传给 Watch 的 ctx（或等看门狗超时），待 Receive 返回 false 之后再调用 Close。
type EventStream struct {
	stream  *connect.ServerStreamForClient[kernelv1.WatchEventsResponse] // 在 opened 关闭之前写入，之后只读
	openErr error                                                        // 同上
	opened  chan struct{}                                                // 打开流的调用结束（成功或失败）后关闭
	cancel  context.CancelFunc
	clock   Clock

	mu   sync.Mutex
	last time.Time // 最近一次收到消息（或流建立）的时刻，看门狗据此计算到期时刻

	idle      atomic.Bool
	done      chan struct{} // Close 时关闭，让看门狗退出
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// Watch 订阅内核事件：topicPrefixes 为空表示全部，前缀须符合事件总线的 Topic 命名（否则内核返回 InvalidArgument，
// 经 Receive 返回 false 之后的 Err 报告）。ctx 取消会结束该流。调用方必须调用 [EventStream.Close]。
//
// Watch 立即返回，不等订阅建立：内核到第一条消息（事件或首个心跳，最迟约 30 秒）才写出响应头，
// 而 WatchEvents 的调用要等到响应头才返回（见控制 API 文档“响应头何时发出”），所以打开流在后台进行，
// 并且同样受看门狗约束；连接失败、鉴权失败等经 Receive 返回 false 之后的 Err 报告。
//
// 看门狗从 Watch 被调用时开始计时，每收到任意消息（含 Heartbeat）就重新计时；超时取消该流，Err 返回 [ErrStreamIdle]。
func (c *Client) Watch(ctx context.Context, topicPrefixes []string) *EventStream {
	sctx, cancel := context.WithCancel(ctx)
	s := &EventStream{cancel: cancel, clock: c.clock, last: c.clock.Now(), opened: make(chan struct{}), done: make(chan struct{})}
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		defer close(s.opened)
		s.stream, s.openErr = c.WatchEvents(sctx, connect.NewRequest(&kernelv1.WatchEventsRequest{TopicPrefixes: topicPrefixes}))
	}()
	go s.watchdog()
	return s
}

// watchdog 等到“最近一次消息 + 时限”。Receive 只更新 last（同步，不经 goroutine），定时器到点时才复核：
// 期间有新消息就按新的到期时刻重新计时，否则判定空闲并取消流。这样“收到消息”与“推进时钟”的先后在假时钟下是确定的。
func (s *EventStream) watchdog() {
	defer s.wg.Done()
	deadline := s.deadline()
	timer := s.clock.NewTimer(deadline)
	defer func() { timer.Stop() }()
	for {
		select {
		case <-s.done:
			return
		case <-timer.C():
			next := s.deadline()
			if now := s.clock.Now(); now.Before(next) {
				timer = s.clock.NewTimer(next)
				continue
			}
			s.idle.Store(true) // 先置标志再取消：Err 看到取消时一定能看到标志
			s.cancel()
			return
		}
	}
}

func (s *EventStream) deadline() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last.Add(StreamIdleTimeout)
}

// Receive 阻塞等待下一条消息；返回 false 表示流已结束（原因见 [EventStream.Err]）。
func (s *EventStream) Receive() bool {
	<-s.opened
	if s.openErr != nil || !s.stream.Receive() {
		return false
	}
	s.mu.Lock()
	s.last = s.clock.Now()
	s.mu.Unlock()
	return true
}

// Event 返回最近一次 Receive 收到的事件；服务端永远设置它，万一缺失返回 nil。
func (s *EventStream) Event() *kernelv1.Event { return s.stream.Msg().GetEvent() }

// Err 返回流结束的原因：正常结束（内核停机、流被服务端关闭）为 nil；看门狗超时为 [ErrStreamIdle]；
// 内核不可达与鉴权失败按 [ErrNotRunning] / [ErrUnauthenticated] 分类；调用方取消 ctx 或调用 Close 为取消错误。
func (s *EventStream) Err() error {
	var err error
	select {
	case <-s.opened:
		if err = s.openErr; err == nil {
			err = s.stream.Err()
		}
	default: // 还在打开：只可能因看门狗或取消而提前结束，没有别的原因
	}
	if s.idle.Load() {
		return ErrStreamIdle
	}
	return err
}

// Close 结束流并停止看门狗，可重复调用。
func (s *EventStream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		s.cancel()
		s.wg.Wait() // 打开流的调用被 cancel 打断后才会返回
		if s.stream != nil {
			err = s.stream.Close()
		}
	})
	return err
}
