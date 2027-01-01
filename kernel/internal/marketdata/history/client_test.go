package history

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// waitLimit 只用来避免实现出错时测试永远挂住。
const waitLimit = 30 * time.Second

// fakeClock 只在测试推进时前进；推进到定时器的时刻时送出一个值。
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	// created 非 nil 时，每建一个定时器送出它的到点时刻。
	created chan time.Time
}

type fakeTimer struct {
	clock *fakeClock
	at    time.Time
	c     chan time.Time
	done  bool
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) NewTimer(at time.Time) Timer {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := &fakeTimer{clock: f, at: at, c: make(chan time.Time, 1)}
	f.timers = append(f.timers, t)
	if f.created != nil {
		f.created <- at
	}
	f.fireLocked()
	return t
}

func (f *fakeClock) set(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
	f.fireLocked()
}

func (f *fakeClock) advance(d time.Duration) { f.set(f.Now().Add(d)) }

func (f *fakeClock) fireLocked() {
	for _, t := range f.timers {
		if !t.done && !t.at.After(f.now) {
			t.done = true
			t.c <- f.now
		}
	}
}

func (t *fakeTimer) C() <-chan time.Time { return t.c }

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	active := !t.done
	t.done = true
	return active
}

// fakeConn 是假的插件连接。handle 返回响应里报告的实际次数，或错误；为 nil 时报告 1 次。
type fakeConn struct {
	mu      sync.Mutex
	methods []string
	handle  func(ctx context.Context, method string) (int32, error)
}

func (f *fakeConn) Invoke(ctx context.Context, method string, _, reply any, _ ...grpc.CallOption) error {
	f.mu.Lock()
	f.methods = append(f.methods, method)
	handle := f.handle
	f.mu.Unlock()
	used := int32(1)
	if handle != nil {
		var err error
		if used, err = handle(ctx, method); err != nil {
			return err
		}
	}
	switch r := reply.(type) {
	case *historyv1.ListBarsResponse:
		r.UpstreamRequests = used
	case *historyv1.ListAdjustFactorsResponse:
		r.UpstreamRequests = used
	case *historyv1.ListCalendarDaysResponse:
		r.UpstreamRequests = used
	case *historyv1.ListIndexConstituentsResponse:
		r.UpstreamRequests = used
	default:
		return errors.New("未知的响应类型")
	}
	return nil
}

func (f *fakeConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("历史契约没有流式方法")
}

func (f *fakeConn) sent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.methods)
}

func (f *fakeConn) respond(h func(context.Context, string) (int32, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handle = h
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// 测试起点：北京时间 2027-03-01 10:00。
var start = time.Date(2027, 3, 1, 10, 0, 0, 0, time.FixedZone("+08:00", 8*60*60))

const day1, day2 = "2027-03-01", "2027-03-02"

// env 是沙箱里的真实行情库、假时钟、假连接与绑定它们的入口。
type env struct {
	*Client
	dir    string
	st     *store.Store
	market *store.Market
	clock  *fakeClock
	conn   *fakeConn
	logs   *logBuffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	return openEnv(t, filepath.Join(sb.DataHome, "duohelm"), &fakeClock{now: start}, &fakeConn{})
}

func openEnv(t *testing.T, dir string, clock *fakeClock, conn *fakeConn) *env {
	t.Helper()
	st, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	market, err := st.OpenMarket(context.Background())
	if err != nil {
		t.Fatalf("OpenMarket: %v", err)
	}
	e := &env{dir: dir, st: st, market: market, clock: clock, conn: conn, logs: &logBuffer{}}
	e.Client = e.newClient(t, func() (grpc.ClientConnInterface, error) { return conn, nil })
	return e
}

func (e *env) newClient(t *testing.T, connect func() (grpc.ClientConnInterface, error)) *Client {
	t.Helper()
	c, err := New(Options{Market: e.market, Connect: connect, Clock: e.clock, Logger: slog.New(slog.NewTextHandler(e.logs, nil))})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
		defer cancel()
		if err := c.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return c
}

// usage 返回库里某天的已用次数，没有记录返回 0。
func (e *env) usage(t *testing.T, day string) int64 {
	t.Helper()
	var used int64
	err := e.market.DB().QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(used), 0) FROM history_request_usage WHERE day = ?`, day).Scan(&used)
	if err != nil {
		t.Errorf("读取计数: %v", err)
	}
	return used
}

func (e *env) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	err := e.market.WithWriteTx(context.Background(), func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(context.Background(), query, args...)
		return err
	})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (e *env) seed(t *testing.T, day string, used int64) {
	t.Helper()
	e.exec(t, `INSERT OR REPLACE INTO history_request_usage (day, used) VALUES (?, ?)`, day, used)
}

func calendar(ctx context.Context, c *Client, budget int32) error {
	resp, err := c.ListCalendarDays(ctx, &historyv1.ListCalendarDaysRequest{MaxUpstreamRequests: budget})
	if (resp == nil) == (err == nil) {
		return errors.New("响应与错误必须恰好有一个")
	}
	return err
}

// allMethods 按同一次数上限发起四种调用。
func allMethods(c *Client, budget int32) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"ListBars": func(ctx context.Context) error {
			_, err := c.ListBars(ctx, &historyv1.ListBarsRequest{MaxUpstreamRequests: budget})
			return err
		},
		"ListAdjustFactors": func(ctx context.Context) error {
			_, err := c.ListAdjustFactors(ctx, &historyv1.ListAdjustFactorsRequest{MaxUpstreamRequests: budget})
			return err
		},
		"ListCalendarDays": func(ctx context.Context) error { return calendar(ctx, c, budget) },
		"ListIndexConstituents": func(ctx context.Context) error {
			_, err := c.ListIndexConstituents(ctx, &historyv1.ListIndexConstituentsRequest{MaxUpstreamRequests: budget})
			return err
		},
	}
}

// gate 让假连接停在 Invoke 里：每个到达的调用向 entered 发一次，收到 release 后报告 used 次。
type gate struct {
	entered chan struct{}
	release chan struct{}
}

func holdCalls(conn *fakeConn, used int32) gate {
	g := gate{entered: make(chan struct{}, 100), release: make(chan struct{})}
	conn.respond(func(ctx context.Context, _ string) (int32, error) {
		g.entered <- struct{}{}
		select {
		case <-g.release:
			return used, nil
		case <-ctx.Done():
			return 0, status.FromContextError(ctx.Err()).Err()
		}
	})
	return g
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitLimit):
		t.Fatalf("等待超时: %s", what)
		var zero T
		return zero
	}
}

// quiet 断言 ch 在一小段时间内没有值。它只可能漏报，不会因机器慢而误报。
func quiet[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("不应发生: %s", what)
	case <-time.After(100 * time.Millisecond):
	}
}

func goErr(f func() error) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- f() }()
	return ch
}

func TestCallsNeverOverlap(t *testing.T) {
	e := newEnv(t)
	g := holdCalls(e.conn, 1)
	var results []<-chan error
	for range 2 {
		for _, call := range allMethods(e.Client, 5) {
			results = append(results, goErr(func() error { return call(context.Background()) }))
		}
	}
	for i := range results {
		receive(t, g.entered, "下一个调用发出")
		quiet(t, g.entered, "上一个调用还没返回就发出了第二个")
		if got, want := e.usage(t, day1), int64(i)+5; got != want {
			t.Fatalf("第 %d 个调用执行中，计数 = %d，期望 %d（排队者不应先记账）", i+1, got, want)
		}
		g.release <- struct{}{}
	}
	for _, r := range results {
		if err := receive(t, r, "调用返回"); err != nil {
			t.Errorf("调用失败: %v", err)
		}
	}
	seen := map[string]int{}
	for _, m := range e.conn.methods {
		seen[m]++
	}
	for name := range allMethods(e.Client, 1) {
		if got := seen["/duohelm.marketdata.history.v1.HistoryService/"+name]; got != 2 {
			t.Errorf("%s 发出 %d 次，期望 2", name, got)
		}
	}
}

func TestErrorClassification(t *testing.T) {
	e := newEnv(t)
	all := []error{ErrUnavailable, ErrDailyLimit, ErrInvalidRequest, ErrBadUsage, ErrClosed, context.Canceled, context.DeadlineExceeded}
	check := func(name string, err, want error, code codes.Code) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: 没有返回错误", name)
			return
		}
		for _, sentinel := range all {
			if got := errors.Is(err, sentinel); got != (sentinel == want) {
				t.Errorf("%s: errors.Is(%v, %v) = %v", name, err, sentinel, got)
			}
		}
		if got := status.Code(err); code != codes.OK && got != code {
			t.Errorf("%s: status.Code = %v，期望 %v（%v）", name, got, code, err)
		}
	}
	for _, tc := range []struct {
		code codes.Code
		want error
	}{
		{codes.Unavailable, ErrUnavailable},
		{codes.DeadlineExceeded, ErrUnavailable},
		{codes.Canceled, ErrUnavailable},
		{codes.ResourceExhausted, nil},
		{codes.InvalidArgument, nil},
		{codes.Internal, nil},
		{codes.Unimplemented, nil},
	} {
		source := status.Error(tc.code, "来源原因")
		e.conn.respond(func(context.Context, string) (int32, error) { return 0, source })
		err := calendar(context.Background(), e.Client, 2)
		check(tc.code.String(), err, tc.want, tc.code)
		if !errors.Is(err, source) {
			t.Errorf("%v: 没有包装原始原因: %v", tc.code, err)
		}
	}

	// 调用方取消与超时：发送中中断。
	blocked := func(ctx context.Context, _ string) (int32, error) {
		<-ctx.Done()
		return 0, status.FromContextError(ctx.Err()).Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.conn.respond(func(c context.Context, m string) (int32, error) {
		cancel()
		return blocked(c, m)
	})
	check("调用方取消", calendar(ctx, e.Client, 2), context.Canceled, codes.Canceled)

	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	e.conn.respond(blocked)
	check("调用方超时", calendar(ctx, e.Client, 2), context.DeadlineExceeded, codes.DeadlineExceeded)

	// 取连接的错误原样包装。
	ambiguous := errors.New("多个插件提供同一契约")
	c := e.newClient(t, func() (grpc.ClientConnInterface, error) { return nil, ambiguous })
	err := calendar(context.Background(), c, 2)
	check("取连接失败", err, nil, codes.OK)
	if !errors.Is(err, ambiguous) {
		t.Errorf("没有包装取连接的原因: %v", err)
	}
}

func TestUnavailablePluginDoesNotUseQuota(t *testing.T) {
	e := newEnv(t)
	c := e.newClient(t, func() (grpc.ClientConnInterface, error) {
		return nil, errors.Join(ErrUnavailable, errors.New("插件启动中"))
	})
	for range 3 {
		if err := calendar(context.Background(), c, 100); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v，期望 ErrUnavailable", err)
		}
	}
	if got := e.usage(t, day1); got != 0 || e.conn.sent() != 0 {
		t.Errorf("取不到连接不应计数或发送: used=%d sent=%d", got, e.conn.sent())
	}
}

func TestRejectsInvalidRequestBudget(t *testing.T) {
	e := newEnv(t)
	connects := 0
	c := e.newClient(t, func() (grpc.ClientConnInterface, error) {
		connects++
		return e.conn, nil
	})
	for _, budget := range []int32{0, -1, 101} {
		for name, call := range allMethods(c, budget) {
			if err := call(context.Background()); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("%s(%d): err = %v，期望 ErrInvalidRequest", name, budget, err)
			}
		}
	}
	if _, err := c.ListBars(context.Background(), nil); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("空请求: err = %v", err)
	}
	if connects != 0 || e.conn.sent() != 0 || e.usage(t, day1) != 0 {
		t.Errorf("不合法的请求不应取连接、发送或计数: connects=%d sent=%d", connects, e.conn.sent())
	}
	for _, budget := range []int32{1, 100} {
		if err := calendar(context.Background(), c, budget); err != nil {
			t.Errorf("上限 %d 应当合法: %v", budget, err)
		}
	}
}

func TestCancelWhileQueued(t *testing.T) {
	e := newEnv(t)
	g := holdCalls(e.conn, 1)
	first := goErr(func() error { return calendar(context.Background(), e.Client, 10) })
	receive(t, g.entered, "第一个调用发出")

	ctx, cancel := context.WithCancel(context.Background())
	queued := goErr(func() error { return calendar(ctx, e.Client, 10) })
	quiet(t, queued, "排队中的调用提前返回")
	cancel()
	if err := receive(t, queued, "排队中取消后返回"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v，期望 context.Canceled", err)
	}

	third := goErr(func() error { return calendar(context.Background(), e.Client, 10) })
	g.release <- struct{}{}
	if err := receive(t, first, "第一个返回"); err != nil {
		t.Fatal(err)
	}
	receive(t, g.entered, "后面的调用发出")
	g.release <- struct{}{}
	if err := receive(t, third, "第三个返回"); err != nil {
		t.Fatal(err)
	}
	if e.conn.sent() != 2 || e.usage(t, day1) != 2 {
		t.Errorf("取消的调用不应发送或计数: sent=%d used=%d", e.conn.sent(), e.usage(t, day1))
	}

	// 名额空闲时带着已取消的 ctx 进来同样不发送。
	for range 20 {
		if err := calendar(ctx, e.Client, 10); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v，期望 context.Canceled", err)
		}
	}
	if e.conn.sent() != 2 || e.usage(t, day1) != 2 {
		t.Errorf("已取消的调用不应发送或计数: sent=%d used=%d", e.conn.sent(), e.usage(t, day1))
	}
}

func TestCloseStopsCallsAndWaitsForSettlement(t *testing.T) {
	t.Run("执行中与排队的调用返回 ErrClosed", func(t *testing.T) {
		e := newEnv(t)
		g := holdCalls(e.conn, 1)
		first := goErr(func() error { return calendar(context.Background(), e.Client, 10) })
		receive(t, g.entered, "第一个调用发出")
		queued := goErr(func() error { return calendar(context.Background(), e.Client, 10) })
		quiet(t, queued, "排队中的调用提前返回")

		ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		for name, ch := range map[string]<-chan error{"执行中": first, "排队": queued} {
			if err := receive(t, ch, name); !errors.Is(err, ErrClosed) || errors.Is(err, ErrUnavailable) {
				t.Errorf("%s: err = %v，期望 ErrClosed", name, err)
			}
		}
		if err := calendar(context.Background(), e.Client, 10); !errors.Is(err, ErrClosed) {
			t.Errorf("关闭后调用: err = %v", err)
		}
		if err := e.Close(ctx); err != nil {
			t.Errorf("重复 Close: %v", err)
		}
		if e.conn.sent() != 1 || e.usage(t, day1) != 10 {
			t.Errorf("只有执行中的那次应发送并按上限计: sent=%d used=%d", e.conn.sent(), e.usage(t, day1))
		}
	})

	t.Run("结算完成后 Close 才返回", func(t *testing.T) {
		e := newEnv(t)
		entered := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		// 取消之后响应仍然到达：此时的结算要写库。
		e.conn.respond(func(ctx context.Context, _ string) (int32, error) {
			close(entered)
			<-ctx.Done()
			close(canceled)
			<-release
			return 3, nil
		})
		call := goErr(func() error { return calendar(context.Background(), e.Client, 10) })
		receive(t, entered, "调用发出")

		expired, cancel := context.WithCancel(context.Background())
		cancel()
		if err := e.Close(expired); !errors.Is(err, context.Canceled) {
			t.Fatalf("超时的 Close: err = %v", err)
		}
		receive(t, canceled, "进行中的调用被取消")

		// 占住写锁，让结算停在写库上。
		locked, unlock := make(chan struct{}), make(chan struct{})
		unlockWrite := sync.OnceFunc(func() { close(unlock) })
		t.Cleanup(unlockWrite) // 断言失败时也要放开写锁，否则关库会一直等
		holder := goErr(func() error {
			return e.market.WithWriteTx(context.Background(), func(*store.WriteTx) error {
				close(locked)
				<-unlock
				return nil
			})
		})
		receive(t, locked, "取得写锁")
		closed := goErr(func() error { return e.Close(context.Background()) })
		close(release)
		quiet(t, closed, "结算还没写完 Close 就返回了")
		unlockWrite()
		if err := receive(t, closed, "Close 返回"); err != nil {
			t.Fatal(err)
		}
		if got := e.usage(t, day1); got != 3 {
			t.Errorf("Close 返回时应已结算: used=%d", got)
		}
		if err := receive(t, call, "调用返回"); err != nil {
			t.Errorf("已到达的响应应照常返回: %v", err)
		}
		if err := receive(t, holder, "写锁释放"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNewRequiresDependencies(t *testing.T) {
	e := newEnv(t)
	for name, opts := range map[string]Options{
		"缺 Market":  {Connect: func() (grpc.ClientConnInterface, error) { return e.conn, nil }},
		"缺 Connect": {Market: e.market},
	} {
		if _, err := New(opts); err == nil || !strings.Contains(err.Error(), "history") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
