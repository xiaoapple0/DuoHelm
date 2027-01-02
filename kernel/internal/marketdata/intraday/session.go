package intraday

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/kline"
)

// 订阅流：打开、收发协程、连接状态与快照的处理、意外结束后的重连和整条连接的静默检查。除收发协程外，本文件的
// 方法都由主循环在持有 s.mu 时调用。

const (
	statusTimeout = 30 * time.Second // 流打开后等首条状态的时限；插件不等行情源连上就发首条状态
	stableAfter   = 60 * time.Second // 流持续这么久且有代码生效后，重连间隔重新从头算
	silenceAfter  = 60 * time.Second // 整条连接这么久没有任何快照就重建流
	silenceLive   = 50               // 生效代码不少于这个数的连接才检查静默；单只证券没有推送是正常的
	maxDrain      = 64               // 主动结束前最多处理的等待中消息数，也是流事件的缓冲
)

// 意外结束后依次等待这么久再重连，之后一直用最后一档。
var backoff = [...]time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}

// Stream 是一条订阅流，生成的双向流客户端实现它。
type Stream interface {
	Send(*realtimev1.SubscribeRequest) error
	Recv() (*realtimev1.SubscribeResponse, error)
}

// link 是一次连接：一个协程打开并接收，另一个发送。只有当前 link 的事件会被处理，旧连接迟到的事件随它的通道
// 一起丢弃。
type link struct {
	cancel context.CancelFunc
	events chan streamEvent
	send   chan []string // 容量 1，只保留最新的代码列表
	wg     sync.WaitGroup

	// 以下两个字段由主循环在持有 s.mu 时读写。
	opened    bool
	gotStatus bool
}

type streamEvent struct {
	from   *link
	opened bool
	msg    *realtimev1.SubscribeResponse
	err    error
}

// startLink 启动一次连接。它的 context 只由 [link.close] 取消，不从 Close 取消读写用的 context 派生：否则停机时
// 流会先于主动结束出错，被当成真实断线、撤销刚走完的那一分钟。
func startLink(open func(context.Context) (Stream, error)) *link {
	ctx, cancel := context.WithCancel(context.Background())
	l := &link{cancel: cancel, events: make(chan streamEvent, maxDrain), send: make(chan []string, 1)}
	emit := func(ev streamEvent) bool {
		ev.from = l
		select {
		case l.events <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	ready := make(chan Stream, 1)
	l.wg.Add(2)
	go func() { // 打开与接收：等插件可用的时间不占用主循环；主循环忙、缓冲满时停下不读，不丢弃
		defer l.wg.Done()
		stream, err := open(ctx)
		if err != nil {
			emit(streamEvent{err: err})
			return
		}
		ready <- stream
		if !emit(streamEvent{opened: true}) {
			return
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				emit(streamEvent{err: err})
				return
			}
			if !emit(streamEvent{msg: msg}) {
				return
			}
		}
	}()
	go func() {
		defer l.wg.Done()
		var stream Stream
		select {
		case stream = <-ready:
		case <-ctx.Done():
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case list := <-l.send:
				if err := stream.Send(&realtimev1.SubscribeRequest{Symbols: list}); err != nil {
					// io.EOF 表示流已经断了，真正的原因由 Recv 报告。
					if !errors.Is(err, io.EOF) {
						emit(streamEvent{err: err})
					}
					return
				}
			}
		}
	}()
	return l
}

// push 换上要发送的代码列表；只有主循环调用。
func (l *link) push(list []string) {
	select {
	case <-l.send:
	default:
	}
	l.send <- list
}

// close 取消流并等两个协程退出；不得在持有 s.mu 时调用。
func (l *link) close() {
	l.cancel()
	l.wg.Wait()
}

// session 是一份账本的订阅状态，账本被替换时整个换掉。
type session struct {
	level    int           // 下一次重连用第几档
	delay    time.Duration // 正在等的间隔
	nextDial time.Time     // 零值表示可以立即连接
	aborted  bool          // 流被新流取代：当天不再打开

	openedAt time.Time // 首条状态超时的起点
	stableAt time.Time // 稳定 60 秒的起点
	jumpedAt time.Time // 最近一次时间跳变处理完的时刻
	status   *sourceStatus
	reached  map[int32]time.Time // 连接本次生效数达到 50 只的时刻
	lastSnap map[int32]time.Time // 主循环最近一次处理该连接快照的时刻
	lastRecv time.Time           // 最近一份快照的收到时刻

	createdAt time.Time
	reported  bool // 09:25 的订阅结果记过了
}

func newSession(now time.Time) session {
	return session{reached: map[int32]time.Time{}, lastSnap: map[int32]time.Time{}, createdAt: now}
}

// dropLink 丢掉当前流并清掉与它绑定的状态；协程由主循环在锁外取消与等待。
func (s *Service) dropLink() {
	if s.link == nil {
		return
	}
	s.retired = append(s.retired, s.link)
	s.link = nil
	s.sess.status = nil
	clear(s.sess.reached)
	clear(s.sess.lastSnap)
}

// maybeDial 在条件满足时打开新流。调用前旧流已经取消并等到协程退出。
func (s *Service) maybeDial() {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.book
	if b == nil || s.stage != stageRun || s.link != nil || s.sess.aborted || len(b.want) == 0 || s.last.Before(s.sess.nextDial) {
		return
	}
	s.link = startLink(s.open)
}

func (s *Service) pushList() {
	list := make([]string, len(s.book.want))
	for i, sym := range s.book.want {
		list[i] = sym.String()
	}
	s.link.push(list)
}

// handle 处理一个流事件；不是当前流的事件丢弃。
func (s *Service) handle(ev streamEvent, now time.Time) {
	if s.link == nil || ev.from != s.link {
		return
	}
	switch {
	case ev.opened:
		s.link.opened = true
		s.sess.openedAt, s.sess.stableAt = now, now
		s.pushList()
	case ev.err != nil:
		if status.Code(ev.err) == codes.Aborted {
			// 另一条新流取代了它：按契约不自动重新订阅，避免互相取代。
			s.book.interruptAll(now)
			s.dropLink()
			s.sess.aborted = true
			s.lastErr = fmt.Errorf("intraday: 订阅流被另一条新流取代，今天不再订阅: %w", ev.err)
			s.logger.Error("intraday: 订阅流被另一条新流取代，今天不再订阅；下一个交易日或重启内核后恢复", "error", ev.err)
			return
		}
		s.fail(ev.err, now)
	case ev.msg.GetStatus() != nil:
		s.link.gotStatus = true
		s.applyStatus(readStatus(ev.msg.GetStatus()), now)
	case ev.msg.GetSnapshots() != nil:
		for _, m := range ev.msg.GetSnapshots().GetSnapshots() {
			if err := s.applySnapshot(m, now); err != nil {
				s.fail(err, now)
				return
			}
		}
	}
}

// fail 处理流的意外结束：先标记中断，再按间隔重连。
func (s *Service) fail(cause error, now time.Time) {
	s.book.interruptAll(now)
	s.dropLink()
	s.sess.delay = backoff[min(s.sess.level, len(backoff)-1)]
	s.sess.level++
	s.sess.nextDial = now.Add(s.sess.delay)
	s.lastErr = cause
	// 每天只写一次，原因变化时立即写。
	s.warnOnce("stream", cause.Error(), "intraday: 订阅流结束，将重新订阅", "error", cause)
}

// applyStatus 按一份状态更新生效名单。
func (s *Service) applyStatus(st sourceStatus, now time.Time) {
	b := s.book
	s.sess.status = &st
	var since time.Time
	recovered := 0
	for _, sym := range b.want {
		sec := b.securities[sym]
		conn, live := st.live[sym.String()]
		switch {
		case !live:
			if sec.active {
				b.deactivate(sec, b.interruptAt(sec, now))
			}
		case !sec.active:
			if !sec.downSince.IsZero() {
				recovered++
				if since.IsZero() || sec.downSince.Before(since) {
					since = sec.downSince
				}
			}
			b.activate(sec, conn, now)
		default:
			sec.conn = conn
		}
	}
	if recovered > 0 {
		s.logger.Info("intraday: 行情恢复", "interrupted_at", since, "resumed_at", now, "symbols", recovered)
	}
	counts := map[int32]int{}
	for _, c := range st.connections {
		counts[c.ID] = c.Live
		if _, ok := s.sess.reached[c.ID]; !ok && c.Live >= silenceLive {
			s.sess.reached[c.ID] = now
		}
	}
	for id := range s.sess.reached {
		if counts[id] < silenceLive {
			delete(s.sess.reached, id)
		}
	}
	if b.activeCount() > 0 {
		delete(s.warned, "stream") // 恢复过之后，下一次失败立即写
	}
}

// applySnapshot 处理一份快照；返回错误表示认不出证券，按流意外结束处理。
func (s *Service) applySnapshot(m *realtimev1.Snapshot, now time.Time) error {
	sym, err := marketdata.ParseSymbol(m.GetSymbol())
	if err != nil {
		return fmt.Errorf("intraday: 收到认不出证券的快照: %w", err)
	}
	b := s.book
	var received time.Time
	if ns := m.GetReceivedAtNs(); ns > 0 {
		received = time.Unix(0, ns).In(beijing)
		s.sess.lastRecv = received
	}
	// 被拒收的快照同样证明连接有推送。
	if s.sess.status != nil {
		if conn, ok := s.sess.status.assigned[m.GetSymbol()]; ok {
			s.sess.lastSnap[conn] = now
			if !received.IsZero() {
				b.connSeen[conn] = received
			}
		}
	}
	if !b.listed[sym] {
		return nil // 已移出名单，移出时已经按中断处理
	}
	sec := b.securities[sym]
	snap, err := toSnapshot(sym, m)
	if err != nil {
		b.corrupt(sec, received, now)
		s.rate("convert", "intraday: 丢弃不合规的快照", "symbol", sym, "error", err)
		return nil
	}
	if err := b.accept(sec, snap); err != nil {
		if errors.Is(err, kline.ErrUnlocated) {
			b.corrupt(sec, received, now)
		}
		s.rate("add", "intraday: 快照被拒收", "symbol", sym, "error", err)
	}
	return nil
}

// checkStream 是每秒一次的首条状态超时、稳定与静默检查。
func (s *Service) checkStream(now time.Time) {
	l := s.link
	if l == nil || !l.opened {
		return
	}
	if !l.gotStatus && now.Sub(s.sess.openedAt) >= statusTimeout {
		s.fail(fmt.Errorf("intraday: 打开订阅流后 %v 没有收到连接状态", statusTimeout), now)
		return
	}
	if now.Sub(s.sess.stableAt) >= stableAfter && s.book.activeCount() > 0 {
		s.sess.level = 0
	}
	start, ok := sessionStart(now)
	if !ok {
		return
	}
	for id, reached := range s.sess.reached {
		// 静默从几个时刻中最晚的一个算起。插件先发状态、再发快照，所以不能只看时段开始和最后一份快照。
		from := start
		for _, at := range []time.Time{reached, s.sess.lastSnap[id], s.sess.jumpedAt} {
			if at.After(from) {
				from = at
			}
		}
		if now.Sub(from) >= silenceAfter {
			s.fail(fmt.Errorf("intraday: 连接 %d 连续 %v 没有任何快照", id, silenceAfter), now)
			return
		}
	}
}

// jumpSession 让与时刻比较有关的计时都从跳变处理完的时刻重新算起，重连档位不变。
func (s *Service) jumpSession(now time.Time) {
	se := &s.sess
	if !se.nextDial.IsZero() {
		se.nextDial = now.Add(se.delay)
	}
	se.openedAt, se.stableAt, se.jumpedAt = now, now, now
	for id := range se.reached {
		se.reached[id] = now
	}
	clear(se.lastSnap)
}

// drain 在主动结束前处理已经在等待的消息，不等新消息：其中的流结束与代码失效是真实断线，照常标中断。
func (s *Service) drain(now time.Time) {
	l := s.link
	if l == nil {
		return
	}
	if ev := s.inHand; ev != nil {
		s.inHand = nil
		s.handle(*ev, now)
	}
	for range maxDrain {
		if s.link != l {
			return
		}
		select {
		case ev := <-l.events:
			s.handle(ev, now)
		default:
			return
		}
	}
}
