package backfill

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
)

// 本文件用真实的盘中行情服务与真实行情库验证补缺依赖它的两项行为：15:05 之后启动也建一份已定稿的账本，从未生效的
// 证券定稿后也给出全天缺口。只有取数与订阅流是假的。

// ownedClock 记下一个服务最后建的定时器：两个服务共用一个假时钟时，要等各自的定时器都设好才能推进。
type ownedClock struct {
	*fakeClock
	mu   sync.Mutex
	last *fakeTimer
}

func (c *ownedClock) NewTimer(at time.Time) scheduler.Timer {
	t := c.fakeClock.NewTimer(at).(*fakeTimer)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = t
	return t
}

// resting 报告这个服务是否正等着一个还没到点的定时器。
func (c *ownedClock) resting() bool {
	c.mu.Lock()
	last := c.last
	c.mu.Unlock()
	if last == nil {
		return false
	}
	c.fakeClock.mu.Lock()
	defer c.fakeClock.mu.Unlock()
	return !last.done
}

// poll 等条件成立。
func poll(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(failsafe)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("等%s超时", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// quietStream 是假订阅流：收到代码列表后答复一次“live 生效”，之后没有任何推送。
type quietStream struct {
	ctx    context.Context
	live   []string
	listed chan []string
}

func (s *quietStream) Send(r *realtimev1.SubscribeRequest) error {
	s.listed <- r.GetSymbols()
	return nil
}

func (s *quietStream) Recv() (*realtimev1.SubscribeResponse, error) {
	select {
	case list := <-s.listed:
		return &realtimev1.SubscribeResponse{Payload: &realtimev1.SubscribeResponse_Status{Status: &realtimev1.SourceStatus{
			Connections: []*realtimev1.Connection{{
				Id: 1, State: realtimev1.ConnectionState_CONNECTION_STATE_CONNECTED, AssignedSymbols: list, LiveSymbols: s.live,
			}},
		}}}, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

type fixedUniverse universe.Snapshot

func (u fixedUniverse) Current() (universe.Snapshot, <-chan struct{}) {
	return universe.Snapshot(u), nil
}

// lateRig 是一对真实的盘中行情服务与补缺服务，共用假时钟与真实行情库。
type lateRig struct {
	t                  *testing.T
	clock              *fakeClock
	intraClock, bfTime *ownedClock
	db                 *barstore.Store
	intra              *intraday.Service
	bf                 *Service
	src                *fakeSource
}

// newLateRig 启动盘中行情服务（名单是 symA、symB，live 里的会生效），补缺服务只构造。
func newLateRig(t *testing.T, at time.Time, db *barstore.Store, live ...marketdata.Symbol) *lateRig {
	t.Helper()
	clock := newClock(at)
	r := &lateRig{t: t, clock: clock, intraClock: &ownedClock{fakeClock: clock}, bfTime: &ownedClock{fakeClock: clock}, db: db, src: &fakeSource{}}
	var names []string
	for _, s := range live {
		names = append(names, s.String())
	}
	quiet := slog.New(&logs{})
	var err error
	r.intra, err = intraday.New(intraday.Options{
		Open: func(ctx context.Context) (intraday.Stream, error) {
			return &quietStream{ctx: ctx, live: names, listed: make(chan []string, 16)}, nil
		},
		Universe: fixedUniverse{IndexReady: true, Watchlist: []marketdata.Symbol{symA, symB}},
		Calendar: scheduler.FixedCalendar{"sse": {monday: true}},
		Bars:     db, Clock: r.intraClock, Logger: quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.bf, err = New(Options{Book: r.intra, Fetcher: r.src, Bars: db, Clock: r.bfTime, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	if err := r.intra.Start(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *lateRig) close() {
	r.t.Helper()
	closeService(r.t, r.bf)
	cctx, cancel := context.WithTimeout(context.Background(), failsafe)
	defer cancel()
	if err := r.intra.Close(cctx); err != nil {
		r.t.Errorf("关闭盘中行情: %v", err)
	}
}

func (r *lateRig) startBackfill() {
	r.t.Helper()
	if err := r.bf.Start(); err != nil {
		r.t.Fatal(err)
	}
	poll(r.t, "补缺第一轮结束", r.bfTime.resting)
}

func (r *lateRig) view() intraday.BookView {
	v, err := r.intra.Book()
	if err != nil {
		return intraday.BookView{}
	}
	return v
}

// run 把时间推进到 until 成立。两个服务都设好定时器后才走下一步，每步 9 秒，不会被当成时间跳变。
func (r *lateRig) run(what string, until func() bool) {
	r.t.Helper()
	for range 2000 {
		poll(r.t, "两个服务空闲", func() bool { return r.intraClock.resting() && r.bfTime.resting() })
		if until() {
			return
		}
		r.clock.advance(9 * time.Second)
	}
	r.t.Fatalf("推进了很久仍没有%s，现在 %v", what, r.clock.Now())
}

func (r *lateRig) gaps(sym marketdata.Symbol) int {
	r.t.Helper()
	_, gaps, err := r.intra.Gaps(ctx, sym)
	if err != nil {
		r.t.Fatal(err)
	}
	return len(gaps)
}

func TestLateStartWithRealIntraday(t *testing.T) {
	// assertBook 断言账本是当天、已定稿、名单完整、全部未生效。
	assertBook := func(t *testing.T, r *lateRig) {
		t.Helper()
		poll(t, "账本定稿", func() bool { return r.view().Final })
		v := r.view()
		if v.Date != monday || !slices.Equal(v.Symbols, []intraday.SymbolState{inactive(symA), inactive(symB)}) {
			t.Fatalf("账本 = %+v", v)
		}
	}
	// assertFilled 断言每只的缺口都已写回并标为已校正。
	assertFilled := func(t *testing.T, r *lateRig, filledFrom time.Time) {
		t.Helper()
		for _, sym := range []marketdata.Symbol{symA, symB} {
			got := rows(t, r.db, sym)
			want(t, "库里的分钟", keys(got), minuteKeys(span(bj(9, 30, 0), bj(14, 59, 0))...))
			for _, at := range span(filledFrom, bj(14, 59, 0)) {
				if got[at.Format("15:04")].Status != barstore.StatusCorrected {
					t.Fatalf("%s %s 应标为已校正: %+v", sym, at.Format("15:04"), got[at.Format("15:04")])
				}
			}
			want(t, "补完后的缺口", r.gaps(sym), 0)
		}
	}

	t.Run("15:20 启动补全天", func(t *testing.T) {
		r := newLateRig(t, bj(15, 20, 0), newStore(t))
		assertBook(t, r)
		for _, sym := range []marketdata.Symbol{symA, symB} {
			want(t, "全天缺口", r.gaps(sym), 240)
		}
		r.startBackfill()
		want(t, "第一轮每只都查", r.src.in(0), []marketdata.Symbol{symA, symB})
		assertFilled(t, r, bj(9, 30, 0))
		r.clock.advance(20 * roundPeriod)
		poll(t, "下一轮结束", r.bfTime.resting)
		want(t, "没有缺口后不再查", r.src.total(), 2)
	})

	t.Run("库里已有上午的数据", func(t *testing.T) {
		db := newStore(t)
		morning := span(bj(9, 30, 0), bj(11, 29, 0))
		for _, sym := range []marketdata.Symbol{symA, symB} {
			if err := db.PutMinuteBars(ctx, barstore.StatusComputed, barsAt(sym, 100_000, morning...)); err != nil {
				t.Fatal(err)
			}
		}
		before := rows(t, db, symA)
		r := newLateRig(t, bj(15, 20, 0), db)
		assertBook(t, r)
		want(t, "只缺下午", r.gaps(symA), 120)
		r.startBackfill()
		assertFilled(t, r, bj(13, 0, 0))
		after := rows(t, db, symA)
		for minute, b := range before {
			want(t, "原有的 "+minute, after[minute], b)
		}
		r.close()

		// 用同一个库再启动一次：没有缺口，不再发出查询。
		again := newLateRig(t, bj(15, 25, 0), db)
		assertBook(t, again)
		again.startBackfill()
		again.clock.advance(20 * roundPeriod)
		poll(t, "下一轮结束", again.bfTime.resting)
		want(t, "再次启动后的查询", again.src.total(), 0)
	})

	t.Run("定稿后仍未生效的证券", func(t *testing.T) {
		r := newLateRig(t, bj(14, 50, 0), newStore(t), symA)
		poll(t, "symA 生效", func() bool {
			v := r.view()
			return len(v.Symbols) == 2 && v.Symbols[0].Active
		})
		var early []marketdata.Symbol // 账本定稿前查过的证券
		r.src.answer(func(_ context.Context, sym marketdata.Symbol) ([]marketdata.Bar, error) {
			if !r.view().Final {
				early = append(early, sym)
			}
			return allDay(sym), nil
		})
		r.startBackfill()
		r.run("查过生效的证券", func() bool { return r.src.total() > 0 })
		r.run("账本定稿", func() bool { return r.view().Final })
		// 定稿恰好在这一步发生时，补缺可能还没走到下一轮。
		r.run("定稿后的一轮", func() bool { return len(rows(t, r.db, symB)) == 240 })
		// symA 生效但没有推送，缺口继续增加，定稿前每隔 10 轮再查一次；symB 定稿前一次也不查。
		if len(early) == 0 || slices.ContainsFunc(early, func(s marketdata.Symbol) bool { return s != symA }) {
			t.Errorf("定稿前查过的证券 = %v", early)
		}
		want(t, "symB 的查询次数", len(r.src.roundsOf(symB)), 1)
		for minute, b := range rows(t, r.db, symB) {
			if b.Status != barstore.StatusCorrected {
				t.Fatalf("%s %s 应标为已校正", symB, minute)
			}
		}
		want(t, "symA 的缺口", r.gaps(symA), 0)
	})
}
