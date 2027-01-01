package history

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// callTimeout 是单次执行的时限，从发送时算起、不含排队：插件卡住不能让后面的调用一直等待。
	callTimeout = 3 * time.Minute
	// settleTimeout 是结算写库的时限。
	settleTimeout = 5 * time.Second
)

var (
	// ErrUnavailable 表示插件未启用、启动中、正在重启，或来源连不上、本次执行超时。调用方退避后重试。
	ErrUnavailable = errors.New("history: 历史行情暂时不可用")
	// ErrDailyLimit 表示当天剩余次数不够，次日再试；细节见 [DailyLimitError]。
	ErrDailyLimit = errors.New("history: 当天历史行情请求次数不够")
	// ErrInvalidRequest 表示请求为空或次数上限不在 1 到 [MaxRequestsPerCall] 之间。
	ErrInvalidRequest = errors.New("history: 请求不合法")
	// ErrBadUsage 表示插件报告的请求次数违反契约。不要重试，检查插件。
	ErrBadUsage = errors.New("history: 插件报告的请求次数违反契约")
	// ErrClosed 表示入口已关闭。
	ErrClosed = errors.New("history: 入口已关闭")

	errCallTimeout   = errors.New("history: 执行超时")
	errSettleTimeout = errors.New("history: 结算超时")
)

// Options 是 [New] 的参数。
type Options struct {
	// Market 是保存请求计数的行情库，必填。
	Market *store.Market
	// Connect 返回提供历史契约的插件连接，必填。它必须立即返回、不等待插件；插件暂时不可用时返回包装了 [ErrUnavailable] 的错误。
	Connect func() (grpc.ClientConnInterface, error)
	// Clock 为 nil 时用系统时钟。
	Clock Clock
	// Logger 为 nil 时用 slog.Default()。
	Logger *slog.Logger
}

// Client 是历史行情的唯一入口，零值不可用，用 [New] 构造；可被多个 goroutine 并发调用。一个进程只应有一个。
//
// 四个查询方法的错误用 errors.Is 区分：[ErrInvalidRequest]、[ErrUnavailable]、[ErrDailyLimit]、[ErrBadUsage]、[ErrClosed]，
// 调用方自己取消或超时则是 ctx 的错误。插件返回的其他错误码仍可用 status.Code 识别。任何错误都不交出响应。
type Client struct {
	market  *store.Market
	connect func() (grpc.ClientConnInterface, error)
	clock   Clock
	logger  *slog.Logger

	slot         chan struct{}   // 容量 1：同一时刻只有一个调用在执行
	closing      context.Context // Close 时以 ErrClosed 取消
	startClosing context.CancelCauseFunc
	idle         chan struct{} // Close 之后全部调用返回时关闭

	mu     sync.Mutex
	closed bool
	active sync.WaitGroup
}

// New 构造入口。
func New(opts Options) (*Client, error) {
	if opts.Market == nil || opts.Connect == nil {
		return nil, errors.New("history: Market 与 Connect 不能为空")
	}
	c := &Client{
		market: opts.Market, connect: opts.Connect, clock: opts.Clock, logger: opts.Logger,
		slot: make(chan struct{}, 1), idle: make(chan struct{}),
	}
	if c.clock == nil {
		c.clock = systemClock{}
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	c.closing, c.startClosing = context.WithCancelCause(context.Background())
	return c, nil
}

// ListBars 查询日线或 5 分钟线。
func (c *Client) ListBars(ctx context.Context, req *historyv1.ListBarsRequest) (*historyv1.ListBarsResponse, error) {
	return execute(ctx, c, req.GetMaxUpstreamRequests(), func(ctx context.Context, api historyv1.HistoryServiceClient) (*historyv1.ListBarsResponse, error) {
		return api.ListBars(ctx, req)
	})
}

// ListAdjustFactors 查询后复权因子。
func (c *Client) ListAdjustFactors(ctx context.Context, req *historyv1.ListAdjustFactorsRequest) (*historyv1.ListAdjustFactorsResponse, error) {
	return execute(ctx, c, req.GetMaxUpstreamRequests(), func(ctx context.Context, api historyv1.HistoryServiceClient) (*historyv1.ListAdjustFactorsResponse, error) {
		return api.ListAdjustFactors(ctx, req)
	})
}

// ListCalendarDays 查询交易日历。
func (c *Client) ListCalendarDays(ctx context.Context, req *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error) {
	return execute(ctx, c, req.GetMaxUpstreamRequests(), func(ctx context.Context, api historyv1.HistoryServiceClient) (*historyv1.ListCalendarDaysResponse, error) {
		return api.ListCalendarDays(ctx, req)
	})
}

// ListIndexConstituents 查询指数成分股。
func (c *Client) ListIndexConstituents(ctx context.Context, req *historyv1.ListIndexConstituentsRequest) (*historyv1.ListIndexConstituentsResponse, error) {
	return execute(ctx, c, req.GetMaxUpstreamRequests(), func(ctx context.Context, api historyv1.HistoryServiceClient) (*historyv1.ListIndexConstituentsResponse, error) {
		return api.ListIndexConstituents(ctx, req)
	})
}

// Close 拒绝新调用、唤醒排队者、取消正在执行的调用，并等它们结算完返回。ctx 先结束时返回错误，之后可以再次调用。
// 可重复、并发调用。
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true // 之后不再有 active.Add
		c.startClosing(ErrClosed)
		go func() {
			c.active.Wait()
			close(c.idle)
		}()
	}
	c.mu.Unlock()
	select {
	case <-c.idle:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("history: 等待进行中的调用结束: %w", ctx.Err())
	}
}

// metered 是带实际请求次数的响应。
type metered interface{ GetUpstreamRequests() int32 }

// execute 是四个查询方法共用的执行过程：校验、排队、取连接、预留、发送、结算。
// 空请求的 GetMaxUpstreamRequests 返回 0，与次数上限不合法一起在这里拒绝。
func execute[Resp metered](ctx context.Context, c *Client, maxRequests int32,
	send func(context.Context, historyv1.HistoryServiceClient) (Resp, error),
) (Resp, error) {
	var none Resp
	if maxRequests < 1 || maxRequests > MaxRequestsPerCall {
		return none, fmt.Errorf("%w: 请求不能为空，max_upstream_requests 须在 1 到 %d 之间（实际 %d）", ErrInvalidRequest, MaxRequestsPerCall, maxRequests)
	}
	budget := int64(maxRequests)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return none, ErrClosed
	}
	c.active.Add(1)
	c.mu.Unlock()
	defer c.active.Done()

	select {
	case c.slot <- struct{}{}:
		defer func() { <-c.slot }()
	case <-ctx.Done():
	case <-c.closing.Done():
	}
	// select 在多个分支同时就绪时随机选择：拿到名额后也要再查一次。
	if err := c.interrupted(ctx); err != nil {
		return none, err
	}

	conn, err := c.connect()
	if err != nil {
		return none, fmt.Errorf("history: 取得插件连接: %w", err)
	}

	callCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopWatch := context.AfterFunc(c.closing, func() { cancel(ErrClosed) })
	defer stopWatch()

	day, err := c.reserve(callCtx, budget)
	if err != nil {
		if stop := c.interrupted(ctx); stop != nil {
			return none, fmt.Errorf("%w: %w", stop, err)
		}
		return none, fmt.Errorf("history: 预留请求次数: %w", err)
	}
	// 预留提交之后才取消的调用不发送，预留不退回。
	if err := c.interrupted(ctx); err != nil {
		return none, err
	}

	sendCtx, stop := c.withLimit(callCtx, callTimeout, errCallTimeout)
	resp, err := send(sendCtx, historyv1.NewHistoryServiceClient(conn))
	cause := context.Cause(sendCtx) // 必须在 stop 之前读：stop 自己会取消 sendCtx
	stop()
	if err != nil {
		return none, classify(ctx, cause, err)
	}

	used := int64(resp.GetUpstreamRequests())
	c.settle(ctx, day, budget, used)
	if used < 0 || used > budget {
		return none, fmt.Errorf("%w: 实际 %d 次，上限 %d 次", ErrBadUsage, used, budget)
	}
	return resp, nil
}

// interrupted 返回入口关闭或调用方取消造成的错误，都没有时返回 nil。
func (c *Client) interrupted(ctx context.Context) error {
	if c.closing.Err() != nil {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("history: 调用方取消或超时: %w", err)
	}
	return nil
}

// classify 归类发送之后的错误。cause 是发送用 ctx 被取消的原因（未取消为 nil），ctx 是调用方自己的 ctx。
func classify(ctx context.Context, cause, err error) error {
	switch {
	case errors.Is(cause, ErrClosed):
		return fmt.Errorf("%w: %w", ErrClosed, err)
	case errors.Is(cause, errCallTimeout):
		return fmt.Errorf("%w: %w: %w", ErrUnavailable, errCallTimeout, err)
	case ctx.Err() != nil:
		return fmt.Errorf("history: 调用方取消或超时: %w: %w", ctx.Err(), err)
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	default:
		return fmt.Errorf("history: 调用插件: %w", err)
	}
}

// withLimit 返回在 Clock 走过 d 之后以 cause 取消的 ctx。stop 取消它并等计时协程退出，必须调用。
func (c *Client) withLimit(parent context.Context, d time.Duration, cause error) (ctx context.Context, stop func()) {
	ctx, cancel := context.WithCancelCause(parent)
	timer := c.clock.NewTimer(c.clock.Now().Add(d))
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-timer.C():
			cancel(cause)
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-done
		timer.Stop()
	}
}
