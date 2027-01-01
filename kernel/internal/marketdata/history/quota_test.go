package history

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

func TestUsageIsReservedBeforeSendAndSettled(t *testing.T) {
	e := newEnv(t)
	var atReceipt int64
	e.conn.respond(func(context.Context, string) (int32, error) {
		atReceipt = e.usage(t, day1)
		return 7, nil
	})
	resp, err := e.ListBars(context.Background(), &historyv1.ListBarsRequest{MaxUpstreamRequests: 30})
	if err != nil || resp.GetUpstreamRequests() != 7 {
		t.Fatalf("ListBars = %v, %v", resp, err)
	}
	if atReceipt != 30 {
		t.Errorf("插件收到请求时库里的计数 = %d，期望完整预留 30", atReceipt)
	}
	if got := e.usage(t, day1); got != 7 {
		t.Errorf("成功后计数 = %d，期望实际次数 7", got)
	}
	// 0 次与恰好用满都合法。
	for _, used := range []int32{0, 30} {
		e.conn.respond(func(context.Context, string) (int32, error) { return used, nil })
		if err := calendar(context.Background(), e.Client, 30); err != nil {
			t.Fatalf("实际 %d 次: %v", used, err)
		}
	}
	if got := e.usage(t, day1); got != 37 {
		t.Errorf("计数 = %d，期望 37", got)
	}
}

// 响应到达后调用方才取消：结算不受影响。
func TestSettlementIgnoresCallerCancel(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.conn.respond(func(context.Context, string) (int32, error) {
		cancel()
		return 3, nil
	})
	if err := calendar(ctx, e.Client, 10); err != nil {
		t.Fatalf("已到达的响应应照常返回: %v", err)
	}
	if got := e.usage(t, day1); got != 3 {
		t.Errorf("计数 = %d，期望结算为 3", got)
	}
}

func TestDailyLimitBoundary(t *testing.T) {
	e := newEnv(t)
	e.seed(t, day1, DailyLimit-10)
	e.conn.respond(func(context.Context, string) (int32, error) { return 10, nil })
	if err := calendar(context.Background(), e.Client, 10); err != nil {
		t.Fatalf("刚好够应当发送: %v", err)
	}
	if e.conn.sent() != 1 || e.usage(t, day1) != DailyLimit {
		t.Fatalf("sent=%d used=%d", e.conn.sent(), e.usage(t, day1))
	}

	e.seed(t, day1, DailyLimit-9)
	err := calendar(context.Background(), e.Client, 10)
	var limit *DailyLimitError
	if !errors.Is(err, ErrDailyLimit) || !errors.As(err, &limit) {
		t.Fatalf("少 1 次: err = %v，期望 *DailyLimitError", err)
	}
	wantReset := time.Date(2027, 3, 1, 16, 0, 0, 0, time.UTC) // 北京时间次日 0 点
	if limit.Day != day1 || limit.Used != DailyLimit-9 || limit.Limit != 45_000 || !limit.Reset.Equal(wantReset) {
		t.Errorf("DailyLimitError = %+v", limit)
	}
	if e.conn.sent() != 1 || e.usage(t, day1) != DailyLimit-9 {
		t.Errorf("拒绝时不应发送或改计数: sent=%d used=%d", e.conn.sent(), e.usage(t, day1))
	}
	// 更小的请求放得下仍可执行。
	e.conn.respond(nil)
	if err := calendar(context.Background(), e.Client, 9); err != nil {
		t.Errorf("更小的请求应可执行: %v", err)
	}
}

func TestUsageSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	e.seed(t, day1, DailyLimit-100)
	e.conn.respond(func(context.Context, string) (int32, error) { return 100, nil })
	if err := calendar(context.Background(), e.Client, 100); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	again := openEnv(t, e.dir, e.clock, &fakeConn{})
	if got := again.usage(t, day1); got != DailyLimit {
		t.Fatalf("重启后计数 = %d", got)
	}
	if err := calendar(context.Background(), again.Client, 1); !errors.Is(err, ErrDailyLimit) {
		t.Errorf("重启后应仍拒绝: %v", err)
	}
	if again.conn.sent() != 0 {
		t.Errorf("sent=%d", again.conn.sent())
	}
}

func TestUnsettledReservationStaysUsed(t *testing.T) {
	e := newEnv(t)
	// 在结算之前关掉行情库，相当于进程在调用途中退出。
	e.conn.respond(func(context.Context, string) (int32, error) {
		if err := e.st.Close(); err != nil {
			t.Error(err)
		}
		return 1, nil
	})
	if err := calendar(context.Background(), e.Client, 40); err != nil {
		t.Fatalf("结算失败不应丢掉已取得的数据: %v", err)
	}
	again := openEnv(t, e.dir, e.clock, &fakeConn{})
	if got := again.usage(t, day1); got != 40 {
		t.Errorf("重启后计数 = %d，期望完整预留 40", got)
	}
}

func TestLimitResetsOnNextBeijingDay(t *testing.T) {
	e := newEnv(t)
	// 用 UTC 时刻给出北京时间 3 月 1 日 23:59:59。
	e.clock.set(time.Date(2027, 3, 1, 15, 59, 59, 0, time.UTC))
	e.seed(t, day1, DailyLimit-20)
	e.conn.respond(func(context.Context, string) (int32, error) {
		e.clock.advance(time.Second) // 返回前跨过北京时间 0 点
		e.seed(t, day2, 50)          // 新一天已有的用量
		return 5, nil
	})
	if err := calendar(context.Background(), e.Client, 20); err != nil {
		t.Fatal(err)
	}
	if d1, d2 := e.usage(t, day1), e.usage(t, day2); d1 != DailyLimit-15 || d2 != 50 {
		t.Errorf("跨午夜只应结算前一天: %s=%d %s=%d", day1, d1, day2, d2)
	}
	e.seed(t, day1, DailyLimit)
	e.conn.respond(nil)
	if err := calendar(context.Background(), e.Client, 20); err != nil {
		t.Fatalf("次日应可再次发送: %v", err)
	}
	if d1, d2 := e.usage(t, day1), e.usage(t, day2); d1 != DailyLimit || d2 != 51 {
		t.Errorf("%s=%d %s=%d", day1, d1, day2, d2)
	}
}

func TestFailedCallsCountAsUsed(t *testing.T) {
	e := newEnv(t)
	want := int64(0)
	failed := func(name string, err, target error) {
		t.Helper()
		want += 100
		if !errors.Is(err, target) {
			t.Errorf("%s: err = %v，期望 %v", name, err, target)
		}
		if got := e.usage(t, day1); got != want {
			t.Errorf("%s: 计数 = %d，期望按上限计 %d", name, got, want)
		}
	}

	e.conn.respond(func(context.Context, string) (int32, error) {
		return 0, status.Error(codes.Unavailable, "来源连不上")
	})
	failed("来源错误", calendar(context.Background(), e.Client, 100), ErrUnavailable)

	// 执行超时从发送时算起：取连接期间走过的时间不算。
	var early error
	e.conn.respond(func(ctx context.Context, _ string) (int32, error) {
		e.clock.advance(callTimeout - time.Nanosecond)
		early = ctx.Err() // 定时器未到点，不会有人取消它
		e.clock.advance(time.Nanosecond)
		<-ctx.Done()
		return 0, status.FromContextError(ctx.Err()).Err()
	})
	slow := e.newClient(t, func() (grpc.ClientConnInterface, error) {
		e.clock.advance(10 * time.Minute)
		return e.conn, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()
	failed("执行超时", calendar(ctx, slow, 100), ErrUnavailable)
	if early != nil {
		t.Errorf("未满 %v 就超时了: %v", callTimeout, early)
	}

	ctx, cancelCall := context.WithCancel(context.Background())
	e.conn.respond(func(c context.Context, _ string) (int32, error) {
		cancelCall()
		<-c.Done()
		return 0, status.FromContextError(c.Err()).Err()
	})
	failed("调用方取消", calendar(ctx, e.Client, 100), context.Canceled)

	// 反复重试到上限后不再发送。
	e.seed(t, day1, DailyLimit-250)
	e.conn.respond(func(context.Context, string) (int32, error) { return 0, status.Error(codes.Internal, "解析失败") })
	sent := e.conn.sent()
	var limited int
	for range 5 {
		if err := calendar(context.Background(), e.Client, 100); errors.Is(err, ErrDailyLimit) {
			limited++
		}
	}
	if got := e.conn.sent() - sent; got != 2 || limited != 3 {
		t.Errorf("发送 %d 次、拒绝 %d 次，期望 2 与 3", got, limited)
	}
	if got := e.usage(t, day1); got != DailyLimit-50 {
		t.Errorf("计数 = %d", got)
	}
}

func TestInvalidReportedUsage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported int32
		want     int64
	}{
		{"负数不退回", -1, 10},
		{"超出上限补记", 15, 15},
		{"补记最多为每日上限", math.MaxInt32, 10 + DailyLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.conn.respond(func(context.Context, string) (int32, error) { return tc.reported, nil })
			resp, err := e.ListBars(context.Background(), &historyv1.ListBarsRequest{MaxUpstreamRequests: 10})
			if !errors.Is(err, ErrBadUsage) || resp != nil {
				t.Errorf("resp=%v err=%v，期望 ErrBadUsage 且不交出数据", resp, err)
			}
			if got := e.usage(t, day1); got != tc.want {
				t.Errorf("计数 = %d，期望 %d", got, tc.want)
			}
		})
	}
}

func TestQuotaStorageFailure(t *testing.T) {
	notSent := func(t *testing.T, e *env) {
		t.Helper()
		err := calendar(context.Background(), e.Client, 10)
		if err == nil || errors.Is(err, ErrDailyLimit) {
			t.Errorf("err = %v，期望存储错误", err)
		}
		if e.conn.sent() != 0 {
			t.Errorf("存储失败时不应发送: sent=%d", e.conn.sent())
		}
	}
	t.Run("读不到计数", func(t *testing.T) {
		e := newEnv(t)
		e.exec(t, `DROP TABLE history_request_usage`)
		notSent(t, e)
	})
	t.Run("读到的计数不合法", func(t *testing.T) {
		e := newEnv(t)
		e.exec(t, `PRAGMA ignore_check_constraints = 1`)
		e.seed(t, day1, -5)
		notSent(t, e)
		if got := e.usage(t, day1); got != -5 {
			t.Errorf("不应改写: %d", got)
		}
	})
	t.Run("计数大到相加会溢出", func(t *testing.T) {
		e := newEnv(t)
		e.seed(t, day1, math.MaxInt64)
		if err := calendar(context.Background(), e.Client, 10); !errors.Is(err, ErrDailyLimit) || e.conn.sent() != 0 {
			t.Errorf("err = %v sent=%d", err, e.conn.sent())
		}
	})
	t.Run("预留写入失败", func(t *testing.T) {
		e := newEnv(t)
		e.exec(t, `CREATE TRIGGER block BEFORE INSERT ON history_request_usage BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
		notSent(t, e)
	})
	t.Run("结算超过时限放弃并返回数据", func(t *testing.T) {
		e := newEnv(t)
		e.clock.created = make(chan time.Time, 10)
		locked, unlock := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(unlock) })
		t.Cleanup(release) // 断言失败时也要放开写锁，否则关库会一直等
		var holder <-chan error
		// 响应到达时写锁被别人占着，结算只能等。
		e.conn.respond(func(context.Context, string) (int32, error) {
			holder = goErr(func() error {
				return e.market.WithWriteTx(context.Background(), func(*store.WriteTx) error {
					close(locked)
					<-unlock
					return nil
				})
			})
			<-locked
			return 1, nil
		})
		call := goErr(func() error { return calendar(context.Background(), e.Client, 10) })
		receive(t, e.clock.created, "执行时限的定时器")
		if at := receive(t, e.clock.created, "结算时限的定时器"); !at.Equal(start.Add(5 * time.Second)) {
			t.Errorf("结算时限到点时刻 = %v", at)
		}
		quiet(t, call, "结算还在等写锁")
		e.clock.advance(5 * time.Second)
		err := receive(t, call, "结算超时后返回")
		release()
		if err != nil {
			t.Fatalf("结算超时不应返回错误: %v", err)
		}
		if err := receive(t, holder, "写锁释放"); err != nil {
			t.Fatal(err)
		}
		if got := e.usage(t, day1); got != 10 || !strings.Contains(e.logs.String(), "结算失败") {
			t.Errorf("预留不应退回并应记警告: used=%d logs=%s", got, e.logs.String())
		}
	})
	t.Run("结算失败仍返回数据", func(t *testing.T) {
		e := newEnv(t)
		e.exec(t, `CREATE TRIGGER block BEFORE UPDATE ON history_request_usage WHEN NEW.used < OLD.used
BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
		if err := calendar(context.Background(), e.Client, 10); err != nil {
			t.Fatalf("结算失败不应返回错误: %v", err)
		}
		if got := e.usage(t, day1); got != 10 {
			t.Errorf("预留不应退回: %d", got)
		}
		if logs := e.logs.String(); !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "结算失败") {
			t.Errorf("应记警告日志: %s", logs)
		}
	})
}
