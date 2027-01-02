package intraday

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
)

// failsafe 只防测试永远挂住，正常路径从不等它。
const failsafe = 20 * time.Second

const connected = realtimev1.ConnectionState_CONNECTION_STATE_CONNECTED

// fakeStream 是假的订阅流：测试经 in 喂消息，Send 的代码列表记在 sent。
type fakeStream struct {
	ctx     context.Context
	in      chan recvItem
	waiting chan struct{} // 每次进入 Recv 送一个信号
	sent    chan []string
	sendErr error
}

type recvItem struct {
	msg *realtimev1.SubscribeResponse
	err error
}

func (f *fakeStream) Send(r *realtimev1.SubscribeRequest) error {
	// 先读再交出列表：测试收到列表后才改 sendErr，这样读写之间有先后关系。
	err := f.sendErr
	f.sent <- r.GetSymbols()
	return err
}

func (f *fakeStream) Recv() (*realtimev1.SubscribeResponse, error) {
	f.waiting <- struct{}{}
	select {
	case it := <-f.in:
		return it.msg, it.err
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

// receive 带兜底时限地收一个值。
func receive[T any](t *testing.T, ch <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-ch:
	case <-time.After(failsafe):
		t.Fatal("等信号超时")
	}
	return v
}

// testBars 在真实行情库外面加失败注入与记录。
type testBars struct {
	Bars
	mu     sync.Mutex
	putErr func(batch []marketdata.Bar) error // 非 nil 返回值代替真实写入
	getErr error
	puts   int
	gate   chan struct{} // 非 nil 时写入等它关闭或 ctx 结束
	onPut  chan struct{}
}

func (b *testBars) PutMinuteBars(ctx context.Context, status barstore.Status, bars []marketdata.Bar) error {
	b.mu.Lock()
	b.puts++
	putErr, gate, onPut := b.putErr, b.gate, b.onPut
	b.mu.Unlock()
	if onPut != nil {
		onPut <- struct{}{}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if putErr != nil {
		if err := putErr(bars); err != nil {
			return err
		}
	}
	return b.Bars.PutMinuteBars(ctx, status, bars)
}

func (b *testBars) MinuteBars(ctx context.Context, r barstore.Range) ([]barstore.MinuteBar, error) {
	b.mu.Lock()
	err := b.getErr
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return b.Bars.MinuteBars(ctx, r)
}

func (b *testBars) set(mutate func(*testBars)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	mutate(b)
}

func (b *testBars) putCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.puts
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// count 返回含 sub 的日志行数。
func (l *logBuffer) count(sub string) int { return strings.Count(l.String(), sub) }

// harness 用假时钟、假流和真实行情库运行一个 Service，经 trace 钩子与主循环同步，不靠固定等待。
type harness struct {
	t     *testing.T
	clock *fakeClock
	cal   *fakeCalendar
	uni   *fakeUniverse
	bars  *testBars
	logs  *logBuffer
	svc   *Service
	opens chan *fakeStream

	openMu  sync.Mutex
	openErr error

	traceMu sync.Mutex
	counts  map[string]int
	last    string
	moved   chan struct{}
	events  int // 预期已经处理的流事件数
	held    string
	reached chan struct{}
	resume  chan struct{}
}

// newHarness 建一个还没启动的服务；bars 为 nil 时打开一个新的沙箱行情库。
func newHarness(t *testing.T, at time.Time, bars Bars, syms ...marketdata.Symbol) *harness {
	t.Helper()
	if bars == nil {
		bars = newBars(t)
	}
	h := &harness{
		t: t, clock: newClock(at), cal: &fakeCalendar{}, uni: newUniverse(syms...), bars: &testBars{Bars: bars},
		logs: &logBuffer{}, opens: make(chan *fakeStream, 4096), counts: map[string]int{}, moved: make(chan struct{}),
	}
	svc, err := New(Options{
		Open: h.open, Universe: h.uni, Calendar: h.cal, Bars: h.bars, Clock: h.clock,
		Logger: slog.New(slog.NewTextHandler(io.Writer(h.logs), nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.trace = h.traced
	h.svc = svc
	// 清理时先关服务，再由更早登记的清理关行情库。
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), failsafe)
		defer cancel()
		_ = svc.Close(cctx)
		select {
		case <-svc.done:
		default:
			if svc.started {
				t.Error("Close 之后主循环仍未退出")
			}
		}
	})
	return h
}

// started 建好服务、启动并等它空闲下来。
func started(t *testing.T, at time.Time, syms ...marketdata.Symbol) *harness {
	t.Helper()
	h := newHarness(t, at, nil, syms...)
	h.start()
	return h
}

func (h *harness) start() {
	h.t.Helper()
	if err := h.svc.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.await("rest", 0)
}

func (h *harness) open(ctx context.Context) (Stream, error) {
	h.openMu.Lock()
	err := h.openErr
	h.openMu.Unlock()
	if err != nil {
		return nil, err
	}
	s := &fakeStream{ctx: ctx, in: make(chan recvItem), waiting: make(chan struct{}, 4096), sent: make(chan []string, 4096)}
	h.opens <- s
	return s, nil
}

func (h *harness) setOpenErr(err error) {
	h.openMu.Lock()
	defer h.openMu.Unlock()
	h.openErr = err
}

// hold 让主循环在下一次处理完 kind 之后停住（此时不持有锁），直到调用 release。
func (h *harness) hold(kind string) (reached <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	h.traceMu.Lock()
	defer h.traceMu.Unlock()
	h.held, h.reached, h.resume = kind, in, out
	release = sync.OnceFunc(func() { close(out) })
	h.t.Cleanup(release)
	return in, release
}

func (h *harness) traced(kind string) {
	h.traceMu.Lock()
	var wait chan struct{}
	if kind == h.held {
		h.held, wait = "", h.resume
		close(h.reached)
	}
	defer func() {
		h.traceMu.Unlock()
		if wait != nil {
			<-wait
		}
	}()
	h.counts[kind]++
	h.last = kind
	close(h.moved)
	h.moved = make(chan struct{})
}

func (h *harness) count(kind string) int {
	h.traceMu.Lock()
	defer h.traceMu.Unlock()
	return h.counts[kind]
}

// await 等 kind 的次数至少为 n 并且主循环空闲下来。
func (h *harness) await(kind string, n int) {
	h.t.Helper()
	deadline := time.After(failsafe)
	for {
		h.traceMu.Lock()
		done, moved := h.counts[kind] >= n && h.last == "rest", h.moved
		h.traceMu.Unlock()
		if done {
			return
		}
		select {
		case <-moved:
		case <-deadline:
			h.t.Fatalf("等 %s 达到 %d 次超时（当前 %d）\n%s", kind, n, h.count(kind), h.logs.String())
		}
	}
}

// until 等 ok 成立并且主循环空闲下来。
func (h *harness) until(what string, ok func() bool) {
	h.t.Helper()
	deadline := time.After(failsafe)
	for {
		h.traceMu.Lock()
		idle, moved := h.last == "rest", h.moved
		h.traceMu.Unlock()
		if idle && ok() {
			return
		}
		select {
		case <-moved:
		case <-deadline:
			h.t.Fatalf("等%s超时\n%s", what, h.logs.String())
		}
	}
}

// stream 等下一条新流打开并发出第一份代码列表。
func (h *harness) stream() (*fakeStream, []string) {
	h.t.Helper()
	select {
	case s := <-h.opens:
		list := h.sent(s)
		h.events++
		h.await("event", h.events)
		return s, list
	case <-time.After(failsafe):
		h.t.Fatalf("没有打开新流\n%s", h.logs.String())
		return nil, nil
	}
}

func (h *harness) sent(s *fakeStream) []string {
	h.t.Helper()
	select {
	case list := <-s.sent:
		return list
	case <-time.After(failsafe):
		h.t.Fatal("没有发出代码列表")
		return nil
	}
}

func (h *harness) noStream() {
	h.t.Helper()
	if len(h.opens) != 0 {
		h.t.Fatalf("不应打开新流\n%s", h.logs.String())
	}
}

// offer 把一项交给流的接收协程，不等主循环处理。
func (h *harness) offer(s *fakeStream, it recvItem) {
	h.t.Helper()
	select {
	case s.in <- it:
	case <-time.After(failsafe):
		h.t.Fatal("流没有在接收")
	}
}

// push 喂一条消息并等主循环处理完。
func (h *harness) push(s *fakeStream, it recvItem) {
	h.t.Helper()
	h.offer(s, it)
	h.events++
	h.await("event", h.events)
}

func (h *harness) breaks(s *fakeStream, err error) {
	h.t.Helper()
	h.push(s, recvItem{err: err})
}

func statusMsg(conns ...*realtimev1.Connection) recvItem {
	return recvItem{msg: &realtimev1.SubscribeResponse{Payload: &realtimev1.SubscribeResponse_Status{
		Status: &realtimev1.SourceStatus{Connections: conns},
	}}}
}

// conn 是一个已连接的连接：assigned 全部分配给它，live 中的生效。
func conn(id int32, assigned []marketdata.Symbol, live ...marketdata.Symbol) *realtimev1.Connection {
	c := &realtimev1.Connection{Id: id, State: connected}
	for _, s := range assigned {
		c.AssignedSymbols = append(c.AssignedSymbols, s.String())
	}
	for _, s := range live {
		c.LiveSymbols = append(c.LiveSymbols, s.String())
	}
	return c
}

// live 让 syms 全部在连接 1 上生效。
func (h *harness) live(s *fakeStream, syms ...marketdata.Symbol) {
	h.t.Helper()
	h.push(s, statusMsg(conn(1, syms, syms...)))
}

func snapMsg(snaps ...*realtimev1.Snapshot) recvItem {
	return recvItem{msg: &realtimev1.SubscribeResponse{Payload: &realtimev1.SubscribeResponse_Snapshots{
		Snapshots: &realtimev1.SnapshotBatch{Snapshots: snaps},
	}}}
}

// quoteNow 以当前时刻推一份快照。
func (h *harness) quoteNow(s *fakeStream, sym marketdata.Symbol, price, volume int64) {
	h.t.Helper()
	h.push(s, snapMsg(snapshot(sym, h.clock.Now(), price, volume)))
}

// advance 让时间过去 d；有定时器到点时等主循环处理完。
func (h *harness) advance(d time.Duration) {
	h.t.Helper()
	n := h.count("tick")
	if h.clock.advance(d) > 0 {
		h.await("tick", n+1)
	}
}

// run 分步把时间推进到 at，相邻两步不超过 9 秒，不会被当成时间跳变。
func (h *harness) run(at time.Time) {
	h.t.Helper()
	for h.clock.Now().Before(at) {
		h.advance(min(9*time.Second, at.Sub(h.clock.Now())))
	}
}

// wake 把墙上时间改成 at（机器休眠后醒来、系统时间被改），再过 d 让定时器到点。
func (h *harness) wake(at time.Time, d time.Duration) {
	h.t.Helper()
	h.clock.set(at)
	h.advance(d)
}

func (h *harness) universe(mutate func(u *fakeUniverse)) {
	h.t.Helper()
	n := h.count("universe")
	mutate(h.uni)
	h.await("universe", n+1)
}

func (h *harness) close() error {
	cctx, cancel := context.WithTimeout(context.Background(), failsafe)
	defer cancel()
	return h.svc.Close(cctx)
}

func (h *harness) gaps(sym marketdata.Symbol) []string {
	h.t.Helper()
	_, gaps, err := h.svc.Gaps(ctx, sym)
	if err != nil {
		h.t.Fatalf("Gaps(%s): %v", sym, err)
	}
	return minutes(gaps)
}

func (h *harness) gap(sym marketdata.Symbol, minute string) bool {
	h.t.Helper()
	return slices.Contains(h.gaps(sym), minute)
}

func (h *harness) state(sym marketdata.Symbol) QuoteState {
	h.t.Helper()
	q, err := h.svc.Quote(sym)
	if err != nil {
		h.t.Fatalf("Quote(%s): %v", sym, err)
	}
	return q.State
}

func (h *harness) stored(sym marketdata.Symbol) map[string]barstore.MinuteBar {
	h.t.Helper()
	return stored(h.t, h.bars.Bars, sym, monday)
}

// cancelled 等一条流被取消。
func (h *harness) cancelled(s *fakeStream) {
	h.t.Helper()
	select {
	case <-s.ctx.Done():
	case <-time.After(failsafe):
		h.t.Fatal("旧流没有被取消")
	}
}

// errInvalidBatch 模拟存储层的整批拒绝。
var errInvalidBatch = fmt.Errorf("%w: 测试注入", barstore.ErrInvalid)
