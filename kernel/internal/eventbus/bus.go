// Package eventbus 是 DuoHelm 内核的进程内发布订阅事件总线：调度器、插件状态变化等内核模块
// 向它发布事件，其他模块按 Topic 前缀订阅。它不持久化、不跨进程、不回放，也不依赖任何
// kernel/internal 包（叶子包）。
//
// # 语义
//
//   - Topic 是点分小写标识，如 scheduler.run.finished：用 '.' 分隔的非空段，每段以小写 ASCII 字母
//     开头，其后只含小写字母、数字与下划线。
//   - 非法 Topic（发布时）、非法订阅前缀与小于 1 的缓冲区（订阅时）一律 panic，而不是返回错误：
//     Topic 与前缀是代码里的常量，写错是编程错误，应当在开发与测试中立刻暴露，且 [Bus.Publish] 没有
//     返回值，不应让调用方为一个“不可能发生”的错误写忽略代码。校验先于一切其他判断，所以总线关闭后
//     用非法 Topic 发布同样 panic。
//   - 订阅按 Topic 前缀匹配，且只在 '.' 边界上：前缀 scheduler 匹配 scheduler 与 scheduler.run.finished，
//     不匹配 schedulerx.a；空前缀订阅全部。前缀本身须是合法 Topic（不能以 '.' 结尾）。
//   - [Bus.Publish] 永不阻塞发布者：向某订阅者投递时若其缓冲区已满，丢弃发给它的这一条（丢新保旧）
//     并累加该订阅的 [Subscription.Dropped]，不影响其他订阅者。
//   - 所有 Publish 在总线内部被串行化，因此所有订阅者看到同一个全序，单个订阅者的事件保持发布顺序
//     （丢弃只会让序列出现缺口，不会重排）。
//   - [Event.TsNs] 总是由总线用 [Clock] 在 Publish 内填写（Unix 纳秒），调用方传入的值被覆盖；
//     又因为取时间发生在串行区内，投递顺序上的 TsNs 不会倒退（前提是时钟本身不倒退）。
//   - [Subscription.Close] 之后不再投递且通道被关闭；[Bus.Close] 关闭全部订阅，之后 Publish 是空操作
//     （Topic 仍会校验），Subscribe 返回一个已关闭的订阅。两个 Close 都可重复调用。关闭前已进入缓冲区的
//     事件仍可读完，之后读到通道关闭。
//   - 并发安全：Publish、Subscribe 与各种 Close 可由多个 goroutine 同时调用。
//
// # 约定与已知限制
//
//   - Payload 约定为发布后不再被任何一方修改的值；总线不做深拷贝，所有订阅者共享同一个引用。
//   - 缓冲区满时丢弃意味着“至多一次、不保证送达”：需要可靠送达的信息应走持久化路径（审计、存储），
//     事件只用于通知与推送。订阅者可用 Dropped 发现自己漏了事件。
//   - 总线内部是一把互斥锁加对订阅切片的线性扫描，投递代价与订阅数成正比；M2 的订阅者数量级很小，
//     不做索引优化。锁内只做非阻塞操作，所以持锁时间有界。
//   - 事件不持久化、不回放；晚到的订阅者看不到订阅之前发布的事件。
package eventbus

import (
	"slices"
	"sync"
	"sync/atomic"
)

// Event 是总线上流动的一条事件。
type Event struct {
	Topic   string // 点分小写标识，见包注释
	TsNs    int64  // 发布时刻（Unix 纳秒），由总线填写
	Payload any    // 发布后不得再修改，总线不拷贝
}

// Options 是 [New] 的参数，零值可用。
type Options struct {
	// Clock 为 TsNs 取时间；为空时使用 [SystemClock]。
	Clock Clock
}

// Bus 是进程内事件总线，用 [New] 创建，用完调用 [Bus.Close]。
type Bus struct {
	clock Clock

	mu     sync.Mutex
	closed bool
	subs   []*Subscription // 按订阅顺序；只在持有 mu 时读写
}

// New 创建事件总线。
func New(opts Options) *Bus {
	b := &Bus{clock: opts.Clock}
	if b.clock == nil {
		b.clock = SystemClock
	}
	return b
}

// Publish 把 ev 投递给所有前缀匹配的订阅，永不阻塞：缓冲区满的订阅丢弃这一条并累加其 Dropped。
// ev.TsNs 被覆盖为当前时间。Topic 非法时 panic；总线已关闭时（Topic 合法）什么也不做。
func (b *Bus) Publish(ev Event) {
	mustTopic(ev.Topic)

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	ev.TsNs = b.clock.Now().UnixNano()
	for _, s := range b.subs {
		if !matches(s.prefix, ev.Topic) {
			continue
		}
		select {
		case s.ch <- ev:
		default:
			s.dropped.Add(1)
		}
	}
}

// Subscribe 订阅 Topic 以 topicPrefix 为 '.' 边界前缀的事件（空串订阅全部），缓冲区容量为 buffer。
// 前缀非法或 buffer < 1 时 panic。总线已关闭时返回一个通道已关闭的订阅。
func (b *Bus) Subscribe(topicPrefix string, buffer int) *Subscription {
	mustPrefix(topicPrefix)
	if buffer < 1 {
		panic("eventbus: 订阅缓冲区必须 >= 1")
	}
	s := &Subscription{bus: b, prefix: topicPrefix, ch: make(chan Event, buffer)}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		close(s.ch)
		s.closed = true
		return s
	}
	b.subs = append(b.subs, s)
	return s
}

// Close 关闭全部订阅（关闭它们的通道）并使之后的 Publish 成为空操作。可重复调用。
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for _, s := range b.subs {
		s.closeLocked()
	}
	b.subs = nil
}

// Subscription 是一个订阅。用 [Subscription.C] 读事件，不再需要时调用 [Subscription.Close]。
type Subscription struct {
	bus    *Bus
	prefix string
	ch     chan Event

	dropped atomic.Uint64
	closed  bool // 受 bus.mu 保护
}

// C 返回事件通道。订阅或总线关闭后，通道在缓冲事件读完后关闭。
func (s *Subscription) C() <-chan Event { return s.ch }

// Dropped 返回因缓冲区已满而被丢弃的事件累计数。关闭之后仍可读取。
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

// Close 取消订阅并关闭通道，可重复调用。关闭之后发布的事件既不投递，也不计入 Dropped。
func (s *Subscription) Close() {
	b := s.bus
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.closed {
		return
	}
	s.closeLocked()
	b.subs = slices.DeleteFunc(b.subs, func(x *Subscription) bool { return x == s })
}

// closeLocked 关闭通道；调用方必须持有 bus.mu 且 s 尚未关闭。
// 发送与关闭都在 bus.mu 下，所以不会向已关闭的通道发送。
func (s *Subscription) closeLocked() {
	s.closed = true
	close(s.ch)
}
