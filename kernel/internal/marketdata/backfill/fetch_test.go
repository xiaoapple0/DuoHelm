package backfill

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
)

func newFetcher(t *testing.T, o FetcherOptions) *Fetcher {
	t.Helper()
	f, err := NewFetcher(o)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type fetched struct {
	bars []marketdata.Bar
	err  error
}

func fetchAsync(ctx context.Context, f *Fetcher, sym marketdata.Symbol) <-chan fetched {
	out := make(chan fetched, 1)
	go func() {
		bars, err := f.Fetch(ctx, sym, monday)
		out <- fetched{bars, err}
	}()
	return out
}

// 同一时刻只有一个请求，一次结束后至少隔 300 毫秒才发下一次（成功和失败一样）；排队、等间隔和请求中取消都能及时
// 返回，并且不影响下一个请求；系统时间倒退不延长间隔。
func TestFetcherSerialAndPaced(t *testing.T) {
	testsandbox.New(t)
	if _, err := NewFetcher(FetcherOptions{}); err == nil {
		t.Error("没有 Connect 应报错")
	}
	var running atomic.Int32
	started, reply := make(chan string), make(chan error)
	q := querier(func(ctx context.Context, r *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error) {
		if n := running.Add(1); n != 1 {
			t.Errorf("同时有 %d 个请求", n)
		}
		defer running.Add(-1)
		started <- r.GetSymbol()
		select {
		case err := <-reply:
			return &realtimev1.GetIntradayBarsResponse{AsOfNs: bj(15, 0, 0).UnixNano()}, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	clock := newClock(bj(10, 0, 0))
	f := newFetcher(t, FetcherOptions{Connect: connectTo(q), Clock: clock})
	quiet := func(what string) {
		t.Helper()
		select {
		case sym := <-started:
			t.Fatalf("%s: 不应发出请求 %s", what, sym)
		case <-time.After(50 * time.Millisecond):
		}
	}

	first := fetchAsync(ctx, f, symA)
	receive(t, started)
	second := fetchAsync(ctx, f, symB)
	quiet("上一个请求还在进行")
	queuedCtx, cancelQueued := context.WithCancel(ctx)
	queued := fetchAsync(queuedCtx, f, symB)
	cancelQueued()
	if got := receive(t, queued); !errors.Is(got.err, context.Canceled) {
		t.Errorf("排队中取消: %v", got.err)
	}
	reply <- nil
	if got := receive(t, first); got.err != nil {
		t.Fatal(got.err)
	}

	quiet("间隔还没到")
	clock.advance(299 * time.Millisecond)
	quiet("只过了 299 毫秒")
	clock.advance(time.Millisecond)
	receive(t, started)
	reply <- status.Error(codes.Unavailable, "测试：失败")
	if got := receive(t, second); got.err == nil {
		t.Fatal("应返回错误")
	}

	// 失败之后同样要等。等间隔时取消立即返回，定时器留给下一个请求。
	waitCtx, cancelWait := context.WithCancel(ctx)
	waiting := fetchAsync(waitCtx, f, symA)
	quiet("失败之后也要隔开")
	cancelWait()
	if got := receive(t, waiting); !errors.Is(got.err, context.Canceled) {
		t.Errorf("等间隔时取消: %v", got.err)
	}
	third := fetchAsync(ctx, f, symA)
	quiet("取消不能让下一个请求提前")

	// 系统时间倒退一小时：间隔仍按请求结束时建好的定时器走。
	clock.set(bj(9, 0, 0))
	clock.advance(300 * time.Millisecond)
	receive(t, started)
	reply <- nil
	if got := receive(t, third); got.err != nil {
		t.Fatal(got.err)
	}

	// 请求中取消：及时返回，下一个请求照常。
	clock.advance(300 * time.Millisecond)
	callCtx, cancelCall := context.WithCancel(ctx)
	inFlight := fetchAsync(callCtx, f, symA)
	receive(t, started)
	cancelCall()
	if got := receive(t, inFlight); got.err == nil {
		t.Error("请求中取消应返回错误")
	}
	next := fetchAsync(ctx, f, symB)
	quiet("取消的请求结束后也要隔开")
	clock.advance(300 * time.Millisecond)
	receive(t, started)
	reply <- nil
	if got := receive(t, next); got.err != nil {
		t.Fatal(got.err)
	}
}

// 默认的查询时限长于插件一次调用的最坏用时，让插件先超时并换服务器；查询时限从拿到连接后才开始算；等不到插件按
// 自己的时限返回，不发出查询。
func TestFetcherTimeouts(t *testing.T) {
	testsandbox.New(t)
	// 插件建连与单页查询各限 30 秒、关闭连接最多等 5 秒。沿用旧连接时：两页加关闭，失败后换服务器再建连、两页、关闭。
	const page, closing = 30 * time.Second, 5 * time.Second
	worst := (2*page + closing) + (page + 2*page + closing)
	if worst != 160*time.Second {
		t.Fatalf("最坏用时 = %v", worst)
	}
	empty := &realtimev1.GetIntradayBarsResponse{AsOfNs: bj(15, 0, 0).UnixNano()}

	var connectLeft, callLeft time.Duration
	left := func(ctx context.Context) time.Duration {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("没有时限")
		}
		return time.Until(deadline)
	}
	q := querier(func(ctx context.Context, _ *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error) {
		callLeft = left(ctx)
		return empty, nil
	})
	f := newFetcher(t, FetcherOptions{Connect: func(ctx context.Context) (Querier, error) {
		connectLeft = left(ctx)
		return q, nil
	}})
	if _, err := f.Fetch(ctx, symA, monday); err != nil {
		t.Fatal(err)
	}
	if connectLeft <= 20*time.Second || connectLeft > 30*time.Second {
		t.Errorf("等插件的时限 = %v，期望 30 秒", connectLeft)
	}
	if callLeft <= worst {
		t.Errorf("查询时限 = %v，必须长于 %v", callLeft, worst)
	}

	// 两个时限分开计时：连接用掉时间不占查询的时限。
	const spent, call = 300 * time.Millisecond, 10 * time.Second
	f = newFetcher(t, FetcherOptions{CallTimeout: call, ConnectTimeout: time.Minute, Connect: func(context.Context) (Querier, error) {
		time.Sleep(spent) // 连接耗时；断言只看查询 ctx 的剩余时间
		return q, nil
	}})
	if _, err := f.Fetch(ctx, symA, monday); err != nil {
		t.Fatal(err)
	}
	if callLeft <= call-spent/2 {
		t.Errorf("查询时限剩 %v，应从拿到连接后开始算（%v）", callLeft, call)
	}

	var queries int
	never := querier(func(ctx context.Context, _ *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error) {
		queries++
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	})
	f = newFetcher(t, FetcherOptions{ConnectTimeout: 20 * time.Millisecond, Connect: func(ctx context.Context) (Querier, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	if _, err := f.Fetch(ctx, symA, monday); !errors.Is(err, context.DeadlineExceeded) || queries != 0 {
		t.Errorf("一直等不到插件: err=%v queries=%d", err, queries)
	}
	f = newFetcher(t, FetcherOptions{CallTimeout: 20 * time.Millisecond, Connect: connectTo(never)})
	if _, err := f.Fetch(ctx, symA, monday); err == nil || queries != 1 {
		t.Errorf("查询超时: err=%v queries=%d", err, queries)
	}
}

// 成功且为空与 NOT_FOUND 都是“查询成功、没有数据”；其他状态码是失败；Connect 的错误一律是失败。
func TestFetcherStatusMapping(t *testing.T) {
	testsandbox.New(t)
	fetch := func(connect func(context.Context) (Querier, error)) ([]marketdata.Bar, error) {
		return newFetcher(t, FetcherOptions{Connect: connect}).Fetch(ctx, symA, monday)
	}
	answer := func(resp *realtimev1.GetIntradayBarsResponse, err error) func(context.Context) (Querier, error) {
		return connectTo(querier(func(_ context.Context, r *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error) {
			if r.GetSymbol() != "600000.SH" || r.GetTradeDate() != "2027-03-01" {
				t.Errorf("请求 = %s %s", r.GetSymbol(), r.GetTradeDate())
			}
			return resp, err
		}))
	}
	for name, connect := range map[string]func(context.Context) (Querier, error){
		"成功且为空":     answer(&realtimev1.GetIntradayBarsResponse{AsOfNs: bj(9, 0, 0).UnixNano()}, nil),
		"NOT_FOUND": answer(nil, status.Error(codes.NotFound, "没有")),
	} {
		if bars, err := fetch(connect); err != nil || len(bars) != 0 {
			t.Errorf("%s: %v %v，期望空列表且没有错误", name, bars, err)
		}
	}
	for _, code := range []codes.Code{codes.Unavailable, codes.Internal, codes.InvalidArgument, codes.ResourceExhausted,
		codes.DeadlineExceeded, codes.Canceled, codes.Unimplemented, codes.Unknown} {
		if _, err := fetch(answer(nil, status.Error(code, "测试"))); status.Code(err) != code {
			t.Errorf("%s: err=%v，期望保留状态码的错误", code, err)
		}
	}
	notFound := status.Error(codes.NotFound, "连接层的错误")
	if _, err := fetch(func(context.Context) (Querier, error) { return nil, notFound }); !errors.Is(err, notFound) {
		t.Errorf("Connect 出错: %v，即使带 NOT_FOUND 也是错误", err)
	}
}

// 有一条不合规就整份拒绝；结束时刻晚于 as_of_ns 的一根被去掉，其余按时间升序返回。
func TestFetcherRejectsBadData(t *testing.T) {
	testsandbox.New(t)
	fetch := func(asOf int64, bars ...*realtimev1.Bar) ([]marketdata.Bar, error) {
		q := querier(func(context.Context, *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error) {
			return &realtimev1.GetIntradayBarsResponse{AsOfNs: asOf, Bars: bars}, nil
		})
		return newFetcher(t, FetcherOptions{Connect: connectTo(q)}).Fetch(ctx, symA, monday)
	}
	late := bj(16, 0, 0).UnixNano()
	good := wireBar(bj(9, 30, 0), 100_000, 10)
	badPrice := wireBar(bj(9, 31, 0), 100_000, 10)
	badPrice.HighPriceE4 = badPrice.OpenPriceE4 - 1
	badVolume := wireBar(bj(9, 31, 0), 100_000, -1)
	zeroPrice := wireBar(bj(9, 31, 0), 100_000, 10)
	zeroPrice.LowPriceE4 = 0
	for name, bad := range map[string]*realtimev1.Bar{
		"前一天":     wireBar(bj(9, 31, 0).AddDate(0, 0, -3), 100_000, 10),
		"后一天":     wireBar(bj(9, 31, 0).AddDate(0, 0, 1), 100_000, 10),
		"开盘前":     wireBar(bj(9, 29, 0), 100_000, 10),
		"11:30":   wireBar(bj(11, 30, 0), 100_000, 10),
		"午休":      wireBar(bj(12, 59, 0), 100_000, 10),
		"15:00":   wireBar(bj(15, 0, 0), 100_000, 10),
		"非整分钟":    wireBar(bj(9, 31, 1), 100_000, 10),
		"差一纳秒":    wireBar(bj(9, 31, 0).Add(1), 100_000, 10),
		"重复":      wireBar(bj(9, 30, 0), 100_000, 10),
		"最高价低于开盘": badPrice,
		"最低价为 0":  zeroPrice,
		"成交量为负":   badVolume,
		"空条目":     nil,
	} {
		if bars, err := fetch(late, good, bad); err == nil || bars != nil {
			t.Errorf("%s: %v %v，应整份拒绝", name, bars, err)
		}
	}
	for _, asOf := range []int64{0, -1} {
		if _, err := fetch(asOf, good); err == nil {
			t.Errorf("as_of_ns=%d 应拒绝", asOf)
		}
		if _, err := fetch(asOf); err == nil {
			t.Errorf("空结果缺 as_of_ns=%d 应拒绝", asOf)
		}
	}

	// 边界上的位置都收；正在走的那一根（结束时刻晚于 as_of_ns）去掉，恰好走完的保留；乱序按时间排好。
	bars, err := fetch(bj(14, 59, 59).UnixNano(),
		wireBar(bj(14, 59, 0), 103_000, 40), wireBar(bj(13, 0, 0), 102_000, 30),
		wireBar(bj(11, 29, 0), 101_000, 20), good)
	if err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, b := range bars {
		starts = append(starts, b.Start.Format("15:04"))
	}
	if !slices.Equal(starts, []string{"09:30", "11:29", "13:00"}) {
		t.Errorf("返回 %v", starts)
	}
	want := marketdata.Bar{Symbol: symA, Interval: marketdata.Interval1Min, TradeDate: monday, Start: bj(9, 30, 0),
		Open: 100_000, High: 100_200, Low: 99_900, Close: 100_100, Volume: 10}
	if got := bars[0]; !got.Start.Equal(want.Start) || got.Symbol != want.Symbol || got.Interval != want.Interval ||
		got.TradeDate != want.TradeDate || got.Open != want.Open || got.High != want.High || got.Low != want.Low ||
		got.Close != want.Close || got.Volume != want.Volume {
		t.Errorf("第一根 = %+v，期望 %+v", got, want)
	}
	if bars, err := fetch(bj(15, 0, 0).UnixNano(), wireBar(bj(14, 59, 0), 103_000, 40)); err != nil || len(bars) != 1 {
		t.Errorf("结束时刻等于 as_of_ns 算走完: %v %v", bars, err)
	}
}
