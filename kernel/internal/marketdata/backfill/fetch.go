// Package backfill 向实时行情插件查询当天的 1 分钟 K 线。非测试代码不导入 supervisor 与 api，插件连接由调用方
// 注入。契约见 docs/subsystems/marketdata.md 的“当天 K 线补缺”。
package backfill

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

const (
	// defaultInterval 是一次请求结束到下一次请求发出的最短间隔。行情服务器没有公开的频率限制，取保守值。
	defaultInterval = 300 * time.Millisecond
	// defaultConnectTimeout 是等插件可用的上限，与盘中订阅流的做法一致。
	defaultConnectTimeout = 30 * time.Second
	// defaultCallTimeout 是一次 GetIntradayBars 的时限，从拿到连接之后开始计时。
	//
	// 它必须长于插件一次调用的最坏用时，让插件先超时：插件只有自己超时或出错才换下一个服务器，调用被内核取消时
	// 服务器位置不变，服务器连得上但不答复时会一直回到同一台。plugins/eltdx 的时限是建连 30 秒、单页查询 30 秒、
	// 关闭连接最多等 5 秒：
	//   - 新建连接：30 + 30 + 5，约 65 秒；
	//   - 沿用旧连接、失败后换服务器再试一次：约 100 秒；
	//   - 上市不足几天的证券一页装不满，要多查一页空页：(30+30+5) + (30+30+30+5) = 160 秒。
	// 插件放宽时限或增加重试时这里要一起改。停机靠取消，不受它影响；插件崩溃时连接失效，调用立即结束。
	defaultCallTimeout = 180 * time.Second
)

// 连续竞价时段，距当天零点。K 线按开始时刻标记、左闭右开，所以 11:30 与 15:00 不在其中。不照搬 kline 的归属
// 规则：它把 11:30 和 15:00 归入前一分钟，这里遇到它们说明来源的时间标记不对，整份拒绝。
var tradingSessions = [...]struct{ from, to time.Duration }{
	{9*time.Hour + 30*time.Minute, 11*time.Hour + 30*time.Minute},
	{13 * time.Hour, 15 * time.Hour},
}

// beijing 是固定的 UTC+8，口径与 intraday、kline、barstore 一致。
var beijing = time.FixedZone("CST", 8*60*60)

// Querier 是实时契约里用到的那个方法，生成的 gRPC 客户端直接满足。
type Querier interface {
	GetIntradayBars(context.Context, *realtimev1.GetIntradayBarsRequest, ...grpc.CallOption) (*realtimev1.GetIntradayBarsResponse, error)
}

// FetcherOptions 是 [NewFetcher] 的参数。
type FetcherOptions struct {
	// Connect 等到插件可用并返回客户端；ctx 结束时返回错误。必填。
	Connect func(context.Context) (Querier, error)
	// Clock 只用来安排两次请求之间的间隔，为 nil 时用 [scheduler.SystemClock]。
	Clock scheduler.Clock
	// 以下三项为 0 时用默认常量。
	Interval, ConnectTimeout, CallTimeout time.Duration
}

// Fetcher 是内核查询当天 1 分钟 K 线的唯一入口：插件只有一条查询连接，请求在这里串行并限速。零值不可用，用
// [NewFetcher] 构造；方法可并发调用。
type Fetcher struct {
	connect                               func(context.Context) (Querier, error)
	clock                                 scheduler.Clock
	interval, connectTimeout, callTimeout time.Duration

	turn chan struct{} // 容量 1：持有它的一方可以发请求
	// gap 是上一次请求结束时按当时时间建好的间隔定时器，只由持有 turn 的一方读写。下一次请求只等它，不记时刻：
	// 记“上次结束时刻”再换算，系统时间倒退后会多等很久。
	gap scheduler.Timer
}

// NewFetcher 构造取数入口。
func NewFetcher(o FetcherOptions) (*Fetcher, error) {
	if o.Connect == nil {
		return nil, errors.New("backfill: Connect 不能为空")
	}
	if o.Interval < 0 || o.ConnectTimeout < 0 || o.CallTimeout < 0 {
		return nil, errors.New("backfill: 间隔与时限不能为负")
	}
	f := &Fetcher{
		connect: o.Connect, clock: o.Clock, turn: make(chan struct{}, 1),
		interval: o.Interval, connectTimeout: o.ConnectTimeout, callTimeout: o.CallTimeout,
	}
	if f.clock == nil {
		f.clock = scheduler.SystemClock
	}
	if f.interval == 0 {
		f.interval = defaultInterval
	}
	if f.connectTimeout == 0 {
		f.connectTimeout = defaultConnectTimeout
	}
	if f.callTimeout == 0 {
		f.callTimeout = defaultCallTimeout
	}
	return f, nil
}

// Fetch 返回 sym 在 day 已经走完的 1 分钟 K 线，按时间升序。空结果与 nil 错误表示查询成功但来源没有数据（插件
// 返回成功的空结果，或按契约返回 NOT_FOUND，停牌时通常是后者）；其他任何情况返回错误。响应里有一条不合规就整份
// 拒绝，不挑着用。
func (f *Fetcher) Fetch(ctx context.Context, sym marketdata.Symbol, day civil.Date) ([]marketdata.Bar, error) {
	if !sym.IsValid() || !day.IsValid() {
		return nil, fmt.Errorf("backfill: 证券代码或日期不合法: %s %s", sym, day)
	}
	select {
	case f.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("backfill: 排队查询 %s: %w", sym, ctx.Err())
	}
	defer func() { <-f.turn }()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("backfill: 排队查询 %s: %w", sym, err)
	}
	if f.gap != nil {
		select {
		case <-f.gap.C():
			f.gap = nil
		case <-ctx.Done():
			return nil, fmt.Errorf("backfill: 等待查询间隔 %s: %w", sym, ctx.Err())
		}
	}

	wctx, cancelWait := context.WithTimeout(ctx, f.connectTimeout)
	client, err := f.connect(wctx)
	cancelWait()
	if err != nil {
		// Connect 的错误一律是失败，即使它带着 NOT_FOUND：那不是插件对这次查询的答复。
		return nil, fmt.Errorf("backfill: 等待实时行情插件: %w", err)
	}

	cctx, cancelCall := context.WithTimeout(ctx, f.callTimeout)
	resp, err := client.GetIntradayBars(cctx, &realtimev1.GetIntradayBarsRequest{Symbol: sym.String(), TradeDate: day.String()})
	cancelCall()
	f.gap = f.clock.NewTimer(f.clock.Now().Add(f.interval))
	switch {
	case status.Code(err) == codes.NotFound:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("backfill: 查询 %s %s 的 1 分钟线: %w", sym, day, err)
	}
	bars, err := convertBars(sym, day, resp)
	if err != nil {
		return nil, fmt.Errorf("backfill: %s %s 的响应不合格: %w", sym, day, err)
	}
	return bars, nil
}

// convertBars 校验整份响应并转换，去掉还没走完的一根。
func convertBars(sym marketdata.Symbol, day civil.Date, resp *realtimev1.GetIntradayBarsResponse) ([]marketdata.Bar, error) {
	if resp.GetAsOfNs() <= 0 {
		return nil, errors.New("缺 as_of_ns")
	}
	asOf := time.Unix(0, resp.GetAsOfNs())
	seen := map[int64]bool{}
	var out []marketdata.Bar
	for i, b := range resp.GetBars() {
		start := time.Unix(0, b.GetStartTimeNs()).In(beijing)
		if civil.DateOf(start) != day {
			return nil, fmt.Errorf("第 %d 根的日期是 %s", i+1, civil.DateOf(start))
		}
		if !inSession(start) {
			return nil, fmt.Errorf("第 %d 根的开始时刻 %s 不是交易时段内的整分钟", i+1, start.Format("15:04:05.999999999"))
		}
		if seen[start.Unix()] {
			return nil, fmt.Errorf("第 %d 根与前面重复: %s", i+1, start.Format("15:04"))
		}
		seen[start.Unix()] = true
		bar := marketdata.Bar{
			Symbol: sym, Interval: marketdata.Interval1Min, TradeDate: day, Start: start,
			Open: marketdata.Price(b.GetOpenPriceE4()), High: marketdata.Price(b.GetHighPriceE4()),
			Low: marketdata.Price(b.GetLowPriceE4()), Close: marketdata.Price(b.GetClosePriceE4()), Volume: b.GetVolume(),
		}
		if err := bar.Validate(); err != nil {
			return nil, fmt.Errorf("第 %d 根: %w", i+1, err)
		}
		// 结束时刻不晚于 as_of_ns 才算走完。
		if !start.Add(time.Minute).After(asOf) {
			out = append(out, bar)
		}
	}
	slices.SortFunc(out, func(a, b marketdata.Bar) int { return a.Start.Compare(b.Start) })
	return out, nil
}

// inSession 报告 start 是否是交易时段内某一分钟的开始时刻。start 必须是北京时间。
func inSession(start time.Time) bool {
	if start.Second() != 0 || start.Nanosecond() != 0 {
		return false
	}
	offset := time.Duration(start.Hour())*time.Hour + time.Duration(start.Minute())*time.Minute
	for _, s := range tradingSessions {
		if offset >= s.from && offset < s.to {
			return true
		}
	}
	return false
}
