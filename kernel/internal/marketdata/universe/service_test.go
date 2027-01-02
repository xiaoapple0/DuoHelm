package universe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/config"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

var (
	ctx = context.Background()
	// testNow 是北京时间 2027-01-04 09:00。
	testNow = time.Date(2027, 1, 4, 1, 0, 0, 0, time.UTC)
)

// waitLimit 只防止测试永远挂住，正常路径不会等到它。
const waitLimit = 10 * time.Second

func (r *rig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func (r *rig) setNow(t time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = t
}

func (r *rig) advance(d time.Duration) { r.setNow(r.clock().Add(d)) }

// tick 发一个节拍。节拍通道无缓冲，被接收说明刷新协程已空闲；此时出现取数说明上一次刷新本不该取。
func (r *rig) tick(t *testing.T) {
	t.Helper()
	select {
	case r.tickC <- time.Time{}:
	case c := <-r.source.calls:
		t.Fatalf("不应取数: %v", c.req)
	case <-time.After(waitLimit):
		t.Fatal("刷新协程不接收节拍")
	}
}

// due 在拨动时间使名单过期之后取下一次调用。之前最后一个节拍的检查可能还没结束、已经看到新时间而直接取数，
// 所以节拍与取数哪个先到都接受。
func (r *rig) due(t *testing.T) sourceCall {
	t.Helper()
	select {
	case c := <-r.source.calls:
		return c
	case r.tickC <- time.Time{}:
		return r.source.next(t)
	case <-time.After(waitLimit):
		t.Fatal("等不到取数")
		return sourceCall{}
	}
}

// quiet 断言下一个节拍不引起取数：第二个节拍被接收时，第一个节拍的检查已经结束。
func (r *rig) quiet(t *testing.T) {
	t.Helper()
	r.tick(t)
	r.tick(t)
}

// fetch 启动刷新（或用节拍触发），应答一份名单并等它生效。名单须与现有的不同。
func (r *rig) fetch(t *testing.T, s *Service, codes []string, date string) {
	t.Helper()
	_, changed := s.Current()
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	var call sourceCall
	if started {
		call = r.due(t)
	} else {
		s.Start()
		call = r.source.next(t)
	}
	call.ok(codes, date)
	select {
	case <-changed:
	case <-time.After(waitLimit):
		t.Fatal("成分股没有生效")
	}
}

// fakeSource 把每次取数交给测试应答。
type fakeSource struct {
	calls chan sourceCall
	// ignoreCtx 为 true 时取数进行中不响应取消。
	ignoreCtx bool
}

type sourceResult struct {
	resp *historyv1.ListIndexConstituentsResponse
	err  error
}

type sourceCall struct {
	ctx   context.Context
	req   *historyv1.ListIndexConstituentsRequest
	reply chan sourceResult
}

func (c sourceCall) ok(codes []string, date string) {
	c.reply <- sourceResult{resp: &historyv1.ListIndexConstituentsResponse{Symbols: codes, UpdateDate: date, UpstreamRequests: 2}}
}

func (c sourceCall) fail(err error) { c.reply <- sourceResult{err: err} }

func (f *fakeSource) ListIndexConstituents(ctx context.Context, req *historyv1.ListIndexConstituentsRequest) (*historyv1.ListIndexConstituentsResponse, error) {
	c := sourceCall{ctx: ctx, req: req, reply: make(chan sourceResult, 1)}
	select {
	case f.calls <- c:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	done := ctx.Done()
	if f.ignoreCtx {
		done = nil
	}
	select {
	case r := <-c.reply:
		return r.resp, r.err
	case <-done:
		return nil, ctx.Err()
	}
}

// next 等到下一次取数。
func (f *fakeSource) next(t *testing.T) sourceCall {
	t.Helper()
	select {
	case c := <-f.calls:
		return c
	case <-time.After(waitLimit):
		t.Fatal("等不到取数")
		return sourceCall{}
	}
}

// logBuffer 是线程安全的日志缓冲区。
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

// constituents 返回以 prefix 开头的 n 个股票代码，按代码升序。
func constituents(prefix, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%d%03d.SH", prefix, i)
	}
	return out
}

// rig 是一套沙箱里真实迁移过的主库、行情库与配置存储，外加假的成分股来源、可拨动的时间和手动节拍。
type rig struct {
	dir    string
	st     *store.Store
	market *store.Market
	cfg    *config.Store
	audit  *audit.Log

	source *fakeSource
	tickC  chan time.Time
	logs   *logBuffer

	mu  sync.Mutex
	now time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.DataHome, "duohelm")
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	market, err := st.OpenMarket(ctx)
	if err != nil {
		t.Fatalf("OpenMarket: %v", err)
	}
	log := audit.New(st, nil)
	return &rig{
		dir: dir, st: st, market: market, cfg: config.New(st, log, nil), audit: log,
		source: &fakeSource{calls: make(chan sourceCall)}, tickC: make(chan time.Time), logs: &logBuffer{},
		now: testNow,
	}
}

func (r *rig) options() Options { return r.optionsWith(r.cfg) }

func (r *rig) optionsWith(cfg ConfigStore) Options {
	return Options{
		Config: cfg, Market: r.market, Source: r.source, Now: r.clock, Tick: r.tickC,
		Logger: slog.New(slog.NewTextHandler(r.logs, nil)),
	}
}

func (r *rig) open(t *testing.T, opts Options) *Service {
	t.Helper()
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// 登记在 store 的清理之后，所以先于它执行：刷新协程在库关闭之前退出。
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(ctx, waitLimit)
		defer cancel()
		if err := s.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

// setConfig 绕过被测包直接写配置值。
func (r *rig) setConfig(t *testing.T, value string) {
	t.Helper()
	if err := r.cfg.Set(ctx, "user", config.KernelNamespace, watchlistKey, json.RawMessage(value)); err != nil {
		t.Fatalf("写配置 %s: %v", value, err)
	}
}

// stored 返回配置里保存的原始值；键不存在返回空串。
func (r *rig) stored(t *testing.T) string {
	t.Helper()
	items, err := r.cfg.List(ctx, config.KernelNamespace)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Key == watchlistKey {
			return string(it.Value)
		}
	}
	return ""
}

func (r *rig) auditCount(t *testing.T) int {
	t.Helper()
	recs, err := r.audit.List(ctx, 0, 1000, false)
	if err != nil {
		t.Fatal(err)
	}
	return len(recs)
}

// codes 返回 n 个互不相同的沪市股票代码，按代码升序。
func codes(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("600%03d.SH", i)
	}
	return out
}

// joined 把代码列表拼成便于比较的一行。
func joined[T any](list []T) string {
	parts := make([]string, len(list))
	for i, v := range list {
		parts[i] = fmt.Sprint(v)
	}
	return strings.Join(parts, " ")
}

func mustUpdate(t *testing.T, s *Service, add, remove []string) Change {
	t.Helper()
	ch, err := s.UpdateWatchlist(ctx, "user", add, remove)
	if err != nil {
		t.Fatalf("UpdateWatchlist(+%v -%v): %v", add, remove, err)
	}
	return ch
}

// closed 报告通道是否已经关闭。
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestSnapshotMergesAndIsolates(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())
	mustUpdate(t, s, []string{"600001.SH", "000001.SZ", "600001.SH", "510300.SH"}, nil)

	snap, _ := s.Current()
	const want = "000001.SZ 510300.SH 600001.SH"
	if snap.IndexReady || len(snap.Index) != 0 {
		t.Fatalf("没有取到成分股时 IndexReady 应为假: %+v", snap)
	}
	if joined(snap.Watchlist) != want || joined(snap.All) != want {
		t.Fatalf("Watchlist=%v All=%v，期望 %s", snap.Watchlist, snap.All, want)
	}
	slices.Reverse(snap.Watchlist)
	slices.Reverse(snap.All)
	again, _ := s.Current()
	if joined(again.Watchlist) != want || joined(again.All) != want {
		t.Errorf("修改返回值影响了内部状态: Watchlist=%v All=%v", again.Watchlist, again.All)
	}

	// 成分股到手后合并去重、升序；600001.SH 两边都有。
	index := constituents(600, csi300Size)
	r.fetch(t, s, index, "2027-01-04")
	snap, _ = s.Current()
	if !snap.IndexReady || joined(snap.Index) != strings.Join(index, " ") || joined(snap.Watchlist) != want {
		t.Fatalf("IndexReady=%v Index=%d Watchlist=%v", snap.IndexReady, len(snap.Index), snap.Watchlist)
	}
	wantAll := append([]string{"000001.SZ", "510300.SH"}, index...)
	if joined(snap.All) != strings.Join(wantAll, " ") {
		t.Fatalf("All 应是 %d 只的合并结果，实际 %d 只", len(wantAll), len(snap.All))
	}
	slices.Reverse(snap.Index)
	if again, _ := s.Current(); joined(again.Index) != strings.Join(index, " ") {
		t.Error("修改返回的成分股影响了内部状态")
	}
}

func TestCurrentSignalsChanges(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())

	// 没人等待时连续写入不受影响。
	_, first := s.Current()
	mustUpdate(t, s, []string{"600001.SH"}, nil)
	mustUpdate(t, s, []string{"600002.SH"}, nil)
	if !closed(first) {
		t.Fatal("名单变化后旧通道应关闭")
	}
	snap, next := s.Current()
	if joined(snap.All) != "600001.SH 600002.SH" {
		t.Errorf("多次变化后应读到最新名单: %v", snap.All)
	}
	if closed(next) {
		t.Fatal("新通道不应已经关闭")
	}
	mustUpdate(t, s, []string{"600001.SH"}, []string{"600009.SH"})
	if closed(next) {
		t.Error("内容不变时通道不应关闭")
	}
	mustUpdate(t, s, nil, []string{"600001.SH"})
	if !closed(next) {
		t.Error("删除后通道应关闭")
	}

	// 成分股到手时通知；重新取得但内容相同只更新日期和时间，不通知。
	_, beforeIndex := s.Current()
	index := constituents(601, csi300Size)
	r.fetch(t, s, index, "2027-01-04")
	if !closed(beforeIndex) {
		t.Error("取得成分股后通道应关闭")
	}
	_, same := s.Current()
	r.advance(24 * time.Hour)
	r.due(t).ok(index, "2027-01-05")
	r.tick(t) // 被接收说明上一次刷新已经结束
	snap, _ = s.Current()
	if snap.IndexDate.String() != "2027-01-05" || !snap.IndexFetchedAt.Equal(r.clock()) {
		t.Errorf("日期与取得时间应更新: %s %s", snap.IndexDate, snap.IndexFetchedAt)
	}
	if closed(same) {
		t.Error("内容不变时通道不应关闭")
	}
	ctxClose, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	if err := s.Close(ctxClose); err != nil || closed(same) {
		t.Errorf("Close 不应关闭通知通道: err=%v", err)
	}
}

func TestOpenRejectsBadInput(t *testing.T) {
	r := newRig(t)
	over, err := json.Marshal(codes(MaxWatchlist + 1))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"null": `null`, "字符串": `"600000.SH"`, "对象": `{"a":1}`, "数字数组": `[1]`, "含 null": `["600000.SH",null]`,
		"空字符串": `[""]`, "小写后缀": `["600000.sh"]`, "北交所": `["830000.BJ"]`, "指数": `["000300.SH"]`,
		"重复": `["600000.SH","600000.SH"]`, "超过上限": string(over),
	} {
		r.setConfig(t, value)
		s, err := Open(ctx, r.options())
		if s != nil || err == nil || !strings.Contains(err.Error(), "kernel/marketdata.watchlist") {
			t.Errorf("%s: Open = %v, %v，期望指明配置键的错误", name, s, err)
		}
	}
	// 顺序不同的合法值可以读入并排序。
	r.setConfig(t, ` ["600002.SH","600001.SH"] `)
	if snap, _ := r.open(t, r.options()).Current(); joined(snap.Watchlist) != "600001.SH 600002.SH" {
		t.Errorf("Watchlist = %v", snap.Watchlist)
	}
	for name, mut := range map[string]func(*Options){
		"Config": func(o *Options) { o.Config = nil }, "Market": func(o *Options) { o.Market = nil },
		"Source": func(o *Options) { o.Source = nil }, "Now": func(o *Options) { o.Now = nil },
		"Tick": func(o *Options) { o.Tick = nil },
	} {
		opts := r.options()
		mut(&opts)
		if _, err := Open(ctx, opts); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("缺少 %s 时 Open = %v", name, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(cancelled, r.options()); err == nil {
		t.Error("读配置失败时 Open 应报错，不能当作空名单")
	}
}
