package intraday

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/kline"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// 当日账本：某一个交易日的全部内存数据。本文件只改内存、不做读写也不启动协程，由调用方持锁串行调用。

// 查询接口的错误，用 errors.Is 区分。
var (
	// ErrNoSession 表示没有当日账本：还没到 09:00，或当天不是交易日。
	ErrNoSession = errors.New("intraday: 现在没有盘中数据")
	// ErrUnknown 表示无法判断：日历未知、服务没有启动，或成分股未知而证券不在名单里。
	ErrUnknown = errors.New("intraday: 盘中数据未知")
	// ErrNotSubscribed 表示证券不在账本名单里。
	ErrNotSubscribed = errors.New("intraday: 没有订阅这只证券")
)

// QuoteState 是最新行情的状态。零值无效。
type QuoteState int

// 只有 [QuoteLive] 的价格可以当作最新价。其他状态仍给出最后一份快照和它的时刻，使用方必须显示为旧数据。
const (
	QuoteWaiting     QuoteState = iota + 1 // 账本日期内还没有收到可用的快照
	QuoteLive                              // 已生效，并且本次生效之后收到过可用的快照
	QuoteInterrupted                       // 收到过快照，但现在未生效、恢复后还没有新快照，或最近一份被拒收
	QuoteClosed                            // 15:05 收尾时处于实时
)

// String 返回状态的中文名。
func (s QuoteState) String() string {
	switch s {
	case QuoteWaiting:
		return "等待首份"
	case QuoteLive:
		return "实时"
	case QuoteInterrupted:
		return "中断"
	case QuoteClosed:
		return "已收盘"
	}
	return "无效状态"
}

// Quote 是一只证券的最新快照和它的状态。状态为 [QuoteWaiting] 时 Snapshot 是零值。
type Quote struct {
	Snapshot marketdata.Snapshot
	State    QuoteState
}

// confirmMargin 是推算“最后确知正常的时刻”时从最近一份快照的收到时刻向前退的量。
const confirmMargin = 3 * time.Second

// BookView 是当日账本里名单与生效状态的副本，见 [Service.Book]。
type BookView struct {
	Date    civil.Date    // 账本日期
	Final   bool          // 是否已定稿
	Symbols []SymbolState // 当前名单，顺序与订阅顺序相同
}

// SymbolState 是名单里一只证券的生效状态。
type SymbolState struct {
	Symbol      marketdata.Symbol
	Active      bool      // 当前是否已生效
	ActiveSince time.Time // 本次生效的时刻，未生效时为零值
}

type security struct {
	builder *kline.Builder
	// active 表示已生效，与 builder 处于“能收到行情”一致（收尾之后除外，收尾不调用 Interrupt）。
	active bool
	conn   int32     // 生效时所在的连接
	since  time.Time // 本次生效时刻
	// freshAfter 之前收到的快照不能让行情恢复实时：时间跳变之后，缓冲里跳变前的快照不是最新价。
	freshAfter time.Time
	downSince  time.Time // 最近一次中断时刻，零值表示本账本里没有中断过

	state QuoteState
	quote marketdata.Snapshot // ReceivedAt 为零值表示还没有快照
	// unordered 表示下一份快照不与已有的比先后：本机时钟倒退后，没有来源时刻的旧快照会一直挡住新的。
	unordered bool

	written map[int64]bool // 本次运行写过的分钟（开始时刻的 Unix 秒）
	// lost 是放弃或丢弃、没有写进库的分钟。它们在 builder 看来是完整的，不单独记下就不会列为缺口。
	lost map[int64]bool
}

type book struct {
	date       civil.Date
	securities map[marketdata.Symbol]*security // 移出名单的也保留，直到账本被替换
	want       []marketdata.Symbol             // 当前名单：先成分股，后只在自选里的
	listed     map[marketdata.Symbol]bool
	index      []marketdata.Symbol // 最近一次已知的成分股
	indexKnown bool
	connSeen   map[int32]time.Time // 各连接最近一份快照的收到时刻
	seen       time.Time           // 主循环最后一次在账本日期内处理的时刻
	final      bool                // 定稿后本服务不再写这个交易日的数据
	w          writer
}

func newBook(date civil.Date, now time.Time) *book {
	return &book{
		date: date, seen: now,
		securities: map[marketdata.Symbol]*security{}, listed: map[marketdata.Symbol]bool{}, connSeen: map[int32]time.Time{},
	}
}

// setList 换上新名单。名单里的证券立即建 Builder，不等它生效：从未生效的证券也要能列出全部缺口。成分股变为
// 未知时保留原来的成分股；移出名单的证券按中断处理。
func (b *book) setList(u universe.Snapshot, now time.Time) {
	if u.IndexReady {
		b.index, b.indexKnown = slices.Clone(u.Index), true
	}
	listed := map[marketdata.Symbol]bool{}
	var want []marketdata.Symbol
	for _, sym := range slices.Concat(b.index, u.Watchlist) {
		if listed[sym] {
			continue
		}
		if b.securities[sym] == nil {
			builder, err := kline.NewBuilder(sym, b.date)
			if err != nil { // 名单服务只给出有效代码，账本日期也来自时钟
				continue
			}
			b.securities[sym] = &security{builder: builder, state: QuoteWaiting, written: map[int64]bool{}, lost: map[int64]bool{}}
		}
		listed[sym] = true
		want = append(want, sym)
	}
	for sym := range b.listed {
		if sec := b.securities[sym]; !listed[sym] && sec.active {
			b.deactivate(sec, b.interruptAt(sec, now))
		}
	}
	b.want, b.listed = want, listed
}

// interruptAt 返回一只证券最后确知正常的时刻：所在连接最近一份快照的收到时刻减 3 秒，早于本次生效时刻的用
// 生效时刻，不晚于当前时刻。用收到时刻而不是处理时刻，积压时才不会偏晚；按整个连接判断，成交清淡的证券不会
// 被退回到很久以前。
func (b *book) interruptAt(sec *security, now time.Time) time.Time {
	at := sec.since
	if last := b.connSeen[sec.conn]; !last.IsZero() && last.Add(-confirmMargin).After(at) {
		at = last.Add(-confirmMargin)
	}
	if at.After(now) {
		at = now
	}
	return at
}

func (b *book) activate(sec *security, conn int32, now time.Time) {
	sec.conn = conn
	if sec.active {
		return
	}
	sec.active, sec.since = true, now
	_ = sec.builder.Resume(now) // 只在 now 为零值时出错
}

func (b *book) deactivate(sec *security, at time.Time) {
	if !sec.active {
		return
	}
	sec.active, sec.downSince = false, at
	_ = sec.builder.Interrupt(at)
	if sec.state == QuoteLive {
		sec.state = QuoteInterrupted
	}
}

// interruptAll 对全部已生效证券报告中断（流意外结束）。
func (b *book) interruptAll(now time.Time) {
	for _, sec := range b.securities {
		if sec.active {
			b.deactivate(sec, b.interruptAt(sec, now))
		}
	}
}

// release 在主动结束时收尾生效状态：不调用 Interrupt，已经走完的 K 线不受影响。
func (b *book) release() {
	for _, sec := range b.securities {
		sec.active = false
	}
}

// closeQuotes 把实时行情定为已收盘，只在 15:05 收尾时调用。
func (b *book) closeQuotes() {
	for _, sec := range b.securities {
		if sec.state == QuoteLive {
			sec.state = QuoteClosed
		}
	}
}

// jump 处理同一天内的墙上时间跳变：两个时刻中较早的作为中断、较晚的作为恢复。跳变后行情先变为中断。
func (b *book) jump(prev, now time.Time) (affected int) {
	early, late := prev, now
	if now.Before(prev) {
		early, late = now, prev
	}
	for _, sec := range b.securities {
		sec.freshAfter = now
		if now.Before(prev) && sec.quote.SourceTime.IsZero() {
			sec.unordered = true
		}
		if !sec.active {
			continue
		}
		affected++
		_ = sec.builder.Interrupt(early)
		_ = sec.builder.Resume(late)
		sec.since, sec.downSince = now, early
		if sec.state == QuoteLive {
			sec.state = QuoteInterrupted
		}
	}
	clear(b.connSeen)
	return affected
}

// distrust 表示最近一份快照不可用。
func (sec *security) distrust() {
	if !sec.quote.ReceivedAt.IsZero() {
		sec.state = QuoteInterrupted
	}
}

// accept 把一份快照交给 Builder 并更新最新行情。被拒收的快照不更新最新行情。
func (b *book) accept(sec *security, snap marketdata.Snapshot) error {
	if err := sec.builder.Add(snap); err != nil {
		sec.distrust()
		return err
	}
	if !sec.unordered && !sec.quote.ReceivedAt.IsZero() && snap.Time().Before(sec.quote.Time()) {
		return nil
	}
	sec.quote, sec.unordered = snap, false
	switch {
	case sec.active && !snap.ReceivedAt.Before(sec.freshAfter):
		sec.state = QuoteLive
	case sec.state != QuoteClosed:
		sec.state = QuoteInterrupted
	}
	return nil
}

// corrupt 处理认得出证券、但内容不可用的快照：它所在的分钟标为不完整。
func (b *book) corrupt(sec *security, received, now time.Time) {
	if sec.active {
		if received.IsZero() || received.After(now) {
			received = now
		}
		_ = sec.builder.Interrupt(received.Add(-confirmMargin))
		_ = sec.builder.Resume(now)
	}
	sec.distrust()
}

func (b *book) activeCount() (n int) {
	for _, sec := range b.securities {
		if sec.active {
			n++
		}
	}
	return n
}

// collect 取出到 now 为止新走完或有改动的 K 线放进待写列表。不完整的不写，并删掉同一分钟；后来被撤销的
// 平线也从待写列表删掉。
func (b *book) collect(now time.Time) {
	for sym, sec := range b.securities {
		for _, bar := range sec.builder.TakeClosed(now) {
			if bar.Incomplete {
				b.w.drop(barKey{sym, bar.Start.Unix()})
				continue
			}
			b.w.put(bar.Bar)
		}
	}
	b.dropRevoked(now)
}

// dropRevoked 从待写列表删掉后来被 Builder 列为缺口的分钟。
func (b *book) dropRevoked(now time.Time) {
	for sym := range b.w.symbols() {
		for _, start := range b.securities[sym].builder.Gaps(now) {
			b.w.drop(barKey{sym, start.Unix()})
		}
	}
}

// nextBatch 取下一批要写的 K 线。取之前再删一次撤销的分钟：collect 之后、写入之前可能又处理过代码失效事件。
func (b *book) nextBatch() []marketdata.Bar {
	b.dropRevoked(b.asOf())
	return b.w.batch()
}

// done 记录一批的写入结果，含义同 [writer.done]。不合规被丢弃的分钟记为缺口，写成功的从缺口记录里去掉。
func (b *book) done(batch []marketdata.Bar, err error) (dropped marketdata.Symbol, failed bool) {
	dropped, failed = b.w.done(batch, err)
	switch {
	case dropped.IsValid():
		b.markLost(batch) // 逐只重写时整批只有这一只
	case err == nil:
		for _, bar := range batch {
			delete(b.securities[bar.Symbol].lost, bar.Start.Unix())
		}
	}
	return dropped, failed
}

// abandon 放弃写入一批，它们记为缺口。
func (b *book) abandon(batch []marketdata.Bar) {
	b.markLost(batch)
	b.w.forget(batch)
}

func (b *book) markLost(batch []marketdata.Bar) {
	for _, bar := range batch {
		b.securities[bar.Symbol].lost[bar.Start.Unix()] = true
	}
}

// markWritten 在写入前记下本次运行写过哪些分钟。写入结果不确定时按写过算，缺口宁可多标。
func (b *book) markWritten(batch []marketdata.Bar) {
	for _, bar := range batch {
		b.securities[bar.Symbol].written[bar.Start.Unix()] = true
	}
}

// asOf 是缺口与 K 线查询的计算时刻：主循环最近一次处理的时刻，最晚到账本日期的 15:05；定稿后固定为 15:05。
func (b *book) asOf() time.Time {
	end := timeOn(b.date, closeAt)
	if b.final || b.seen.After(end) {
		return end
	}
	return b.seen
}

// view 按名单顺序给出每只证券的生效状态，包括从未生效的。
func (b *book) view() BookView {
	v := BookView{Date: b.date, Final: b.final, Symbols: make([]SymbolState, 0, len(b.want))}
	for _, sym := range b.want {
		st := SymbolState{Symbol: sym}
		// since 在失效后不清零，未生效时不能把它交出去。
		if sec := b.securities[sym]; sec.active {
			st.Active, st.ActiveSince = true, sec.since
		}
		v.Symbols = append(v.Symbols, st)
	}
	return v
}

// lookup 返回名单里的证券。
func (b *book) lookup(sym marketdata.Symbol) (*security, error) {
	switch {
	case b.listed[sym]:
		return b.securities[sym], nil
	case b.indexKnown:
		return nil, ErrNotSubscribed
	}
	return nil, ErrUnknown // 它可能是成分股
}

func (sec *security) latest() Quote {
	q := Quote{Snapshot: sec.quote, State: sec.state}
	q.Snapshot.Bids, q.Snapshot.Asks = slices.Clone(q.Snapshot.Bids), slices.Clone(q.Snapshot.Asks)
	return q
}

// gapQuery 是算一只证券缺口所需的内存部分；读库在锁外做，结果交给 [gapQuery.missing]。
type gapQuery struct {
	sym     marketdata.Symbol
	date    civil.Date
	gaps    []time.Time
	written map[int64]bool
}

func (b *book) gapQuery(sym marketdata.Symbol, sec *security, until time.Time) gapQuery {
	gaps := sec.builder.Gaps(until)
	if len(sec.lost) > 0 {
		for start := range sec.lost {
			gaps = append(gaps, time.Unix(start, 0).In(beijing))
		}
		slices.SortFunc(gaps, time.Time.Compare)
		gaps = slices.CompactFunc(gaps, time.Time.Equal)
	}
	return gapQuery{sym: sym, date: b.date, gaps: gaps, written: maps.Clone(sec.written)}
}

func (q gapQuery) stored() barstore.Range {
	return barstore.Range{Symbol: q.sym, From: q.date, To: q.date}
}

// missing 去掉库里已有的分钟。已校正的一律不算缺口；自算的如果是本次运行写入、后来又被列为缺口，说明写入的
// 值不可信，仍算缺口。
func (q gapQuery) missing(stored []barstore.MinuteBar) []time.Time {
	have := map[int64]barstore.Status{}
	for _, bar := range stored {
		have[bar.Start.Unix()] = bar.Status
	}
	var out []time.Time
	for _, start := range q.gaps {
		status, ok := have[start.Unix()]
		if ok && (status == barstore.StatusCorrected || !q.written[start.Unix()]) {
			continue
		}
		out = append(out, start)
	}
	return out
}
