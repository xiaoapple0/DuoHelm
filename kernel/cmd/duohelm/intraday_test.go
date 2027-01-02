package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/internal/testproc"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/backfill"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// 本文件是盘中行情与当天 K 线补缺的 daemon 端到端测试：本测试二进制按环境变量重入、扮演实时与历史行情插件（经 TestMain），
// daemon 经真实的插件连接订阅与查询、写入真实的行情库。快照的时刻由测试给定，与注入盘中行情服务和补缺的假时钟一致。

const (
	fakePluginRole = "DAEMON_TEST_FAKE_PLUGIN" // realtime 或 history
	// 控制目录：script 是要推送的消息，stream-* 记录打开过的流；bars 是当天 K 线查询的答复（没有则 NOT_FOUND），
	// asked-* 记录查过的次数，block 存在时查询卡住，query-started / query-cancelled 标记卡住的查询开始与被取消。
	fakePluginDir = "DAEMON_TEST_FAKE_PLUGIN_DIR"

	realtimePlugin = "realtime"
	historyPlugin  = "history"
)

// ---- 假插件进程 ----

type fakeMarket struct {
	pluginv1.UnimplementedPluginLifecycleServer
	realtimev1.UnimplementedRealtimeServiceServer
	historyv1.UnimplementedHistoryServiceServer
	role, dir string
	stop      chan struct{}
	once      sync.Once
}

func fakeContract(role string) string {
	if role == realtimePlugin {
		return manifest.RealtimeMarketDataContract
	}
	return manifest.HistoryMarketDataContract
}

func (f *fakeMarket) Handshake(context.Context, *pluginv1.HandshakeRequest) (*pluginv1.HandshakeResponse, error) {
	return &pluginv1.HandshakeResponse{
		PluginId: "cn.test." + f.role, PluginVersion: "0.1.0", ContractVersion: "duohelm.plugin.v1",
		ContractVersions: map[string]string{"duohelm.plugin.v1": "1.0.0", fakeContract(f.role): "1.0.0"},
	}, nil
}

func (f *fakeMarket) Health(context.Context, *pluginv1.HealthRequest) (*pluginv1.HealthResponse, error) {
	return &pluginv1.HealthResponse{Ready: true}, nil
}

func (f *fakeMarket) Shutdown(context.Context, *pluginv1.ShutdownRequest) (*pluginv1.ShutdownResponse, error) {
	f.once.Do(func() { close(f.stop) })
	return &pluginv1.ShutdownResponse{}, nil
}

func (f *fakeMarket) ListCalendarDays(context.Context, *historyv1.ListCalendarDaysRequest) (*historyv1.ListCalendarDaysResponse, error) {
	return &historyv1.ListCalendarDaysResponse{}, nil
}

// Subscribe 对每份代码列表答复“全部生效”，之后把测试追加到 script 里的消息原样发出。
func (f *fakeMarket) Subscribe(stream realtimev1.RealtimeService_SubscribeServer) error {
	path := filepath.Join(f.dir, "script")
	var offset int64
	if info, err := os.Stat(path); err == nil {
		offset = info.Size() // 只发这条流打开之后写入的
	}
	lists := make(chan []string, 16)
	go func() {
		for {
			req, err := stream.Recv()
			if err != nil {
				return
			}
			lists <- req.GetSymbols()
		}
	}()
	marker, err := os.CreateTemp(f.dir, "stream-*")
	if err != nil {
		return err
	}
	_ = marker.Close()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case list := <-lists:
			if err := stream.Send(&realtimev1.SubscribeResponse{Payload: &realtimev1.SubscribeResponse_Status{
				Status: &realtimev1.SourceStatus{Connections: []*realtimev1.Connection{{
					Id: 1, State: realtimev1.ConnectionState_CONNECTION_STATE_CONNECTED, AssignedSymbols: list, LiveSymbols: list,
				}}},
			}}); err != nil {
				return err
			}
		case <-ticker.C:
			lines, next := readLines(path, offset)
			offset = next
			for _, line := range lines {
				msg := &realtimev1.SubscribeResponse{}
				if err := protojson.Unmarshal([]byte(line), msg); err != nil {
					return err
				}
				if err := stream.Send(msg); err != nil {
					return err
				}
			}
		}
	}
}

// GetIntradayBars 记下每次查询。block 存在时一直等到它被删掉或调用被取消，之后按 bars 答复；没有 bars 时返回
// NOT_FOUND（停牌时插件的答复）。
func (f *fakeMarket) GetIntradayBars(ctx context.Context, req *realtimev1.GetIntradayBarsRequest) (*realtimev1.GetIntradayBarsResponse, error) {
	if req.GetSymbol() != "600000.SH" || req.GetTradeDate() != "2027-03-01" {
		return nil, status.Errorf(codes.InvalidArgument, "测试插件不认识 %s %s", req.GetSymbol(), req.GetTradeDate())
	}
	asked, err := os.CreateTemp(f.dir, "asked-*")
	if err != nil {
		return nil, err
	}
	_ = asked.Close()
	block := filepath.Join(f.dir, "block")
	if exists(block) {
		if err := os.WriteFile(filepath.Join(f.dir, "query-started"), nil, 0o600); err != nil {
			return nil, err
		}
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for exists(block) {
			select {
			case <-ctx.Done():
				if err := os.WriteFile(filepath.Join(f.dir, "query-cancelled"), nil, 0o600); err != nil {
					return nil, err
				}
				return nil, status.FromContextError(ctx.Err()).Err()
			case <-ticker.C:
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(f.dir, "bars"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.NotFound, "测试：来源没有当天的 K 线")
	}
	if err != nil {
		return nil, err
	}
	resp := &realtimev1.GetIntradayBarsResponse{}
	return resp, protojson.Unmarshal(data, resp)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// readLines 返回 offset 之后的完整行与新的偏移。
func readLines(path string, offset int64) ([]string, int64) {
	file, err := os.Open(path)
	if err != nil {
		return nil, offset
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, offset
	}
	var lines []string
	reader := bufio.NewReader(file)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return lines, offset
		}
		offset += int64(len(line))
		lines = append(lines, strings.TrimSpace(line))
	}
}

func fakeMarketPlugin(role, dir string) int {
	token, err := pluginipc.ParseToken(os.Getenv(pluginipc.EnvSessionToken))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake plugin:", err)
		return 10
	}
	listener, err := pluginipc.Listen(pluginipc.Transport(os.Getenv(pluginipc.EnvTransport)), os.Getenv(pluginipc.EnvEndpoint))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake plugin:", err)
		return 12
	}
	server, err := pluginipc.NewServer(token)
	if err != nil {
		return 13
	}
	f := &fakeMarket{role: role, dir: dir, stop: make(chan struct{})}
	pluginv1.RegisterPluginLifecycleServer(server, f)
	if role == realtimePlugin {
		realtimev1.RegisterRealtimeServiceServer(server, f)
	} else {
		historyv1.RegisterHistoryServiceServer(server, f)
	}
	go func() { _ = server.Serve(listener) }()
	if err := pluginipc.WriteReadyFile(os.Getenv(pluginipc.EnvReadyFile), listener.Addr().String()); err != nil {
		fmt.Fprintln(os.Stderr, "fake plugin:", err)
		return 14
	}
	<-f.stop
	server.GracefulStop()
	return 0
}

// ---- 假时钟 ----

// daemonClock 的定时器按单调时间到点。盘中行情服务与补缺共用它，各经 [daemonClock.owned] 标明定时器属于谁。
// step 只在盘中行情服务重新设好定时器之后推进，并且只推进到全部定时器里最早的一个，所以它相邻两次检查的间隔
// 不超过一秒，慢机器上也不会被当成时间跳变。
type daemonClock struct {
	mu      sync.Mutex
	wall    time.Time
	mono    time.Duration
	timers  []*daemonTimer
	created map[string]int // 各使用方建过的定时器数
}

type daemonTimer struct {
	clock *daemonClock
	owner string
	due   time.Duration
	ch    chan time.Time
	done  bool
}

const (
	intradayTimers = "intraday"
	backfillTimers = "backfill"
)

// ownedDaemonClock 是某一个使用方看到的 [daemonClock]。
type ownedDaemonClock struct {
	*daemonClock
	owner string
}

func (c ownedDaemonClock) NewTimer(at time.Time) scheduler.Timer { return c.newTimer(at, c.owner) }

func (c *daemonClock) owned(owner string) ownedDaemonClock { return ownedDaemonClock{c, owner} }

func (c *daemonClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *daemonClock) NewTimer(at time.Time) scheduler.Timer { return c.newTimer(at, "") }

func (c *daemonClock) newTimer(at time.Time, owner string) *daemonTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &daemonTimer{clock: c, owner: owner, due: c.mono + at.Sub(c.wall), ch: make(chan time.Time, 1)}
	if t.due <= c.mono {
		t.done = true
		t.ch <- c.wall
	}
	c.timers = append(c.timers, t)
	if c.created == nil {
		c.created = map[string]int{}
	}
	c.created[owner]++
	return t
}

func (t *daemonTimer) C() <-chan time.Time { return t.ch }

func (t *daemonTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

// set 只改墙上时间，不触发定时器。
func (c *daemonClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = at
}

// timersOf 返回 owner 建过的定时器数，以及现在是否有一个还没到点。
func (c *daemonClock) timersOf(owner string) (created int, pending bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.timers {
		pending = pending || (t.owner == owner && !t.done)
	}
	return c.created[owner], pending
}

// step 把时间推进到最早的一个定时器（最多到 limit）；盘中行情服务还没设好定时器时什么都不做。
func (c *daemonClock) step(limit time.Time) {
	if _, ready := c.timersOf(intradayTimers); !ready {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var next *daemonTimer
	for _, t := range c.timers {
		if !t.done && (next == nil || t.due < next.due) {
			next = t
		}
	}
	if next == nil {
		return
	}
	d := min(next.due-c.mono, limit.Sub(c.wall))
	c.mono, c.wall = c.mono+d, c.wall.Add(d)
	for _, t := range c.timers {
		if !t.done && t.due <= c.mono {
			t.done = true
			t.ch <- c.wall
		}
	}
}

// ---- 夹具 ----

var (
	intradayDay = civil.Date{Year: 2027, Month: time.March, Day: 1} // 周一
	intradaySym = func() marketdata.Symbol {
		s, err := marketdata.ParseSymbol("600000.SH")
		if err != nil {
			panic(err)
		}
		return s
	}()
)

func intradayAt(h, m, s int) time.Time {
	loc, err := scheduler.Location()
	if err != nil {
		panic(err)
	}
	return time.Date(2027, time.March, 1, h, m, s, 0, loc)
}

// tuneIntraday 注入假时钟、只有周一是交易日的日历和只有一只自选的名单。
func tuneIntraday(clock *daemonClock) func(*intraday.Options) {
	return func(o *intraday.Options) {
		o.Clock = clock.owned(intradayTimers)
		o.Calendar = scheduler.FixedCalendar{"sse": {intradayDay: true}}
		o.Universe = fixedUniverse{IndexReady: true, Watchlist: []marketdata.Symbol{intradaySym}}
	}
}

type marketRig struct {
	t     *testing.T
	clock *daemonClock
	dirs  map[string]string // 插件 → 控制目录
	h     *daemonHarness
}

// startMarketRig 启动带 plugins 里各假插件的 daemon，并等到订阅生效。
func startMarketRig(t *testing.T, at time.Time, configure func(*daemonConfig), plugins ...string) *marketRig {
	t.Helper()
	sb := testsandbox.New(t)
	root := t.TempDir()
	r := &marketRig{t: t, clock: &daemonClock{wall: at}, dirs: map[string]string{}}
	for _, role := range plugins {
		text := strings.Replace(manifestFor("cn.test."+role), `["duohelm.plugin.v1 ^1.0"]`,
			`["duohelm.plugin.v1 ^1.0", "`+fakeContract(role)+` ^1.0"]`, 1)
		writePlugin(t, root, role, text)
		r.dirs[role] = t.TempDir()
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := daemonConfig{
		PluginsDir: root, RuntimeDir: sb.Tmp, intradayTune: tuneIntraday(r.clock),
		backfillTune: func(o *backfill.Options) { o.Clock = r.clock.owned(backfillTimers) },
		tune: func(o *supervisor.Options) {
			role := filepath.Base(o.PluginDir)
			o.HandshakeTimeout = 30 * time.Second
			o.CommandBuilder = func(supervisor.LaunchSpec) (*exec.Cmd, error) {
				cmd := exec.Command(exe)
				cmd.Env = append(os.Environ(), fakePluginRole+"="+role, fakePluginDir+"="+r.dirs[role])
				return cmd, nil
			}
		},
	}
	if configure != nil {
		configure(&cfg)
	}
	r.h = startDaemon(t, cfg)
	r.wait("订阅生效", func() bool { return r.status().Active == 1 })
	return r
}

func (r *marketRig) status() intraday.Status { return r.h.ready.Intraday.Status() }

// wait 轮询 cond；超时让测试失败。
func (r *marketRig) wait(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(e2eWait)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("%v 内没有等到%s；状态 %+v，插件 %+v", e2eWait, what, r.status(), r.h.mgr.Statuses())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// advanceTo 让假时间走到 at，主循环在途中照常每秒检查一次。
func (r *marketRig) advanceTo(at time.Time) {
	r.t.Helper()
	r.wait("时间走到 "+at.Format("15:04:05"), func() bool {
		for range 20 {
			if !r.clock.Now().Before(at) {
				return true
			}
			r.clock.step(at)
		}
		return false
	})
}

// quote 在 at 让实时插件推一份快照，并等内核收到。
func (r *marketRig) quote(at time.Time, price, volume int64) {
	r.t.Helper()
	r.advanceTo(at)
	ns, open := at.UnixNano(), int64(100_000)
	line, err := protojson.Marshal(&realtimev1.SubscribeResponse{Payload: &realtimev1.SubscribeResponse_Snapshots{
		Snapshots: &realtimev1.SnapshotBatch{Snapshots: []*realtimev1.Snapshot{{
			Symbol: intradaySym.String(), ReceivedAtNs: ns, SourceTimeNs: &ns,
			LastPriceE4: &price, OpenPriceE4: &open, Volume: volume,
		}}},
	}})
	if err != nil {
		r.t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(r.dirs[realtimePlugin], "script"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	// protojson 的输出不含换行，一行一条。
	_, werr := file.Write(append(line, '\n'))
	if err := errors.Join(werr, file.Close()); err != nil {
		r.t.Fatal(err)
	}
	r.wait("收到快照", func() bool {
		q, err := r.h.ready.Intraday.Quote(intradaySym)
		return err == nil && q.State == intraday.QuoteLive && q.Snapshot.ReceivedAt.Equal(at)
	})
}

func (r *marketRig) streams() int {
	r.t.Helper()
	found, err := filepath.Glob(filepath.Join(r.dirs[realtimePlugin], "stream-*"))
	if err != nil {
		r.t.Fatal(err)
	}
	return len(found)
}

// stored 返回库里当天的 1 分钟线，键是 "15:04"。
func (r *marketRig) stored() map[string]barstore.MinuteBar {
	r.t.Helper()
	rows, err := barstore.New(r.h.ready.Market).MinuteBars(context.Background(),
		barstore.Range{Symbol: intradaySym, From: intradayDay, To: intradayDay})
	if err != nil {
		r.t.Error(err)
		return nil
	}
	out := map[string]barstore.MinuteBar{}
	for _, row := range rows {
		out[row.Start.In(intradayAt(0, 0, 0).Location()).Format("15:04")] = row
	}
	return out
}

func (r *marketRig) has(minute string) bool {
	_, ok := r.stored()[minute]
	return ok
}

// ---- 用例 ----

func TestDaemonSavesIntradayBars(t *testing.T) {
	r := startMarketRig(t, intradayAt(10, 28, 50), nil, realtimePlugin)
	r.quote(intradayAt(10, 28, 56), 100_000, 100)
	r.quote(intradayAt(10, 29, 30), 100_500, 200)
	r.quote(intradayAt(10, 30, 10), 101_000, 300)
	r.quote(intradayAt(10, 30, 40), 100_800, 450)
	r.advanceTo(intradayAt(10, 31, 4))
	r.wait("10:30 写入", func() bool { return r.has("10:30") })
	bar := r.stored()["10:30"]
	if bar.Status != barstore.StatusComputed || bar.Open != 101_000 || bar.High != 101_000 || bar.Low != 100_800 ||
		bar.Close != 100_800 || bar.Volume != 250 {
		t.Errorf("10:30 = %+v", bar)
	}
	if !r.has("10:29") || r.has("10:28") {
		t.Errorf("应写入完整的 10:29、不写不完整的 10:28: %v", r.stored())
	}
	if err := r.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

func TestDaemonStopsIntradayFirst(t *testing.T) {
	var rig *marketRig
	atHook := make(chan bool, 1)
	rig = startMarketRig(t, intradayAt(10, 28, 50), func(c *daemonConfig) {
		c.beforeStopPlugins = func() { atHook <- rig.has("10:30") }
	}, realtimePlugin)
	rig.quote(intradayAt(10, 28, 56), 100_000, 100)
	rig.quote(intradayAt(10, 29, 30), 100_500, 200)
	rig.quote(intradayAt(10, 30, 30), 101_000, 300)
	rig.quote(intradayAt(10, 30, 58), 101_200, 400)
	rig.clock.set(intradayAt(10, 31, 4)) // 10:30 已经走完，但还没有任何一次每秒检查
	if rig.has("10:30") {
		t.Fatal("前提不成立：停机之前 10:30 不应已在库里")
	}
	if err := rig.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	if !<-atHook {
		t.Error("停用插件之前 10:30 应已写入")
	}
}

func TestDaemonWithoutRealtimePlugin(t *testing.T) {
	testsandbox.New(t)
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), intradayTune: func(o *intraday.Options) {
		tuneIntraday(&daemonClock{wall: intradayAt(10, 0, 0)})(o)
		open := o.Open
		o.Open = func(ctx context.Context) (intraday.Stream, error) { // 不等满 30 秒
			wctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			return open(wctx)
		}
	}})
	deadline := time.Now().Add(e2eWait)
	for h.ready.Intraday.Status().LastError == nil {
		if time.Now().After(deadline) {
			t.Fatalf("状态里应写明原因: %+v", h.ready.Intraday.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := h.ready.Intraday.Status()
	if !errors.Is(st.LastError, supervisor.ErrNoProvider) || st.StreamOpen || st.Phase != intraday.PhaseRunning {
		t.Errorf("状态 = %+v", st)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

func TestDaemonMarketPluginCrashIsolation(t *testing.T) {
	r := startMarketRig(t, intradayAt(10, 28, 50), nil, realtimePlugin, historyPlugin)
	kill := func(name string) int {
		t.Helper()
		pid := r.h.mgr.Statuses()[name].LauncherPID
		ref, err := testproc.Open(pid)
		if err != nil {
			t.Fatalf("登记插件进程 %d: %v", pid, err)
		}
		defer ref.Close()
		ref.Kill()
		return pid
	}
	waitState(t, r.h.mgr, historyPlugin, supervisor.StateActive, e2eWait)
	historyPID := r.h.mgr.Statuses()[historyPlugin].LauncherPID
	r.quote(intradayAt(10, 28, 56), 100_000, 100)

	// 实时插件崩溃：历史插件不受影响，实时行情标为中断，插件重启后自动重新订阅并继续落库。
	kill(realtimePlugin)
	r.wait("行情中断", func() bool {
		q, err := r.h.ready.Intraday.Quote(intradaySym)
		return err == nil && q.State == intraday.QuoteInterrupted
	})
	if err := listCalendar(r.h.ready.History); err != nil {
		t.Errorf("历史插件应照常可用: %v", err)
	}
	if pid := r.h.mgr.Statuses()[historyPlugin].LauncherPID; pid != historyPID {
		t.Errorf("历史插件进程不应变化: %d → %d", historyPID, pid)
	}
	r.wait("重新订阅", func() bool {
		// 让重连的退避到点；放慢节奏，插件重启期间假时间只走几分钟。
		r.clock.step(r.clock.Now().Add(time.Second))
		time.Sleep(50 * time.Millisecond)
		return r.status().Active == 1 && r.streams() == 2
	})
	minute := r.clock.Now().Truncate(time.Minute).Add(time.Minute)
	r.quote(minute.Add(10*time.Second), 100_000, 1000)
	r.quote(minute.Add(70*time.Second), 101_000, 1100)
	r.advanceTo(minute.Add(2*time.Minute + 4*time.Second))
	next := minute.Add(time.Minute).In(intradayAt(0, 0, 0).Location()).Format("15:04")
	r.wait(next+" 写入", func() bool { return r.has(next) })

	// 历史插件崩溃：推送不中断，也不重新订阅。
	oldHistory := kill(historyPlugin)
	r.wait("历史插件重启", func() bool {
		st := r.h.mgr.Statuses()[historyPlugin]
		return st.State == supervisor.StateActive && st.LauncherPID != oldHistory
	})
	r.quote(r.clock.Now().Add(time.Second), 101_500, 1200)
	if st := r.status(); r.streams() != 2 || st.Active != 1 || !st.StreamOpen {
		t.Errorf("历史插件崩溃不应影响订阅: streams=%d %+v", r.streams(), st)
	}
	if err := r.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

// ---- 当天 K 线补缺 ----

// dayBars 让实时插件的查询答复当天 from 到 to（含）交易时段内的 1 分钟 K 线，价格与推送的快照明显不同。
func (r *marketRig) dayBars(from, to time.Time) {
	r.t.Helper()
	resp := &realtimev1.GetIntradayBarsResponse{AsOfNs: intradayAt(15, 30, 0).UnixNano()}
	for at := from; !at.After(to); at = at.Add(time.Minute) {
		if !at.Before(intradayAt(11, 30, 0)) && at.Before(intradayAt(13, 0, 0)) {
			continue // 午休：带上它整份响应会被拒绝
		}
		resp.Bars = append(resp.Bars, &realtimev1.Bar{
			StartTimeNs: at.UnixNano(), OpenPriceE4: 200_000, HighPriceE4: 200_200, LowPriceE4: 199_900, ClosePriceE4: 200_100,
			Volume: 7,
		})
	}
	data, err := protojson.Marshal(resp)
	if err != nil {
		r.t.Fatal(err)
	}
	tmp := filepath.Join(r.dirs[realtimePlugin], "bars.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(r.dirs[realtimePlugin], "bars")); err != nil {
		r.t.Fatal(err)
	}
}

// control 返回实时插件控制目录里的文件路径。
func (r *marketRig) control(name string) string { return filepath.Join(r.dirs[realtimePlugin], name) }

func (r *marketRig) touch(name string) {
	r.t.Helper()
	if err := os.WriteFile(r.control(name), nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// asked 返回实时插件收到的当天 K 线查询次数。
func (r *marketRig) asked() int {
	r.t.Helper()
	found, err := filepath.Glob(r.control("asked-*"))
	if err != nil {
		r.t.Fatal(err)
	}
	return len(found)
}

// creep 每次让时间走一秒以内，直到 cond 成立。
func (r *marketRig) creep(what string, cond func() bool) {
	r.t.Helper()
	r.wait(what, func() bool {
		if cond() {
			return true
		}
		r.clock.step(r.clock.Now().Add(time.Second))
		return false
	})
}

// backfillRound 让补缺再走一轮。按它新建的定时器数轮数，不按经过的假时间：这一轮里做真实 gRPC 调用时时间停住。
func (r *marketRig) backfillRound() {
	r.t.Helper()
	var before int
	r.wait("补缺空闲", func() bool {
		n, pending := r.clock.timersOf(backfillTimers)
		before = n
		return pending
	})
	r.wait("补缺走完一轮", func() bool {
		for range 20 {
			n, pending := r.clock.timersOf(backfillTimers)
			if n > before {
				return true
			}
			if !pending {
				return false
			}
			r.clock.step(r.clock.Now().Add(time.Second))
		}
		return false
	})
}

// minutesBetween 返回 from 到 to（含）的各分钟，格式 "15:04"。
func minutesBetween(from, to time.Time) []string {
	var out []string
	for at := from; !at.After(to); at = at.Add(time.Minute) {
		out = append(out, at.Format("15:04"))
	}
	return out
}

// 盘中停机后用同一数据目录重启：缺的分钟补上，原有数据不变，没有重复。
func TestDaemonBackfillsAfterRestart(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	sameData := func(c *daemonConfig) { c.DataDir = dataDir }
	first := startMarketRig(t, intradayAt(10, 28, 50), sameData, realtimePlugin)
	first.quote(intradayAt(10, 28, 56), 100_000, 100)
	first.quote(intradayAt(10, 29, 30), 100_500, 200)
	first.quote(intradayAt(10, 30, 10), 101_000, 300)
	first.advanceTo(intradayAt(10, 31, 4))
	first.wait("10:30 写入", func() bool { return first.has("10:30") })
	before := first.stored()
	if err := first.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("前提：停机前应只有 10:29 与 10:30: %v", before)
	}

	second := startMarketRig(t, intradayAt(10, 35, 20), sameData, realtimePlugin)
	second.dayBars(intradayAt(9, 30, 0), intradayAt(10, 36, 0))
	second.advanceTo(intradayAt(10, 36, 51))
	second.wait("补上 10:35", func() bool { return second.has("10:35") })
	got := second.stored()
	want := minutesBetween(intradayAt(9, 30, 0), intradayAt(10, 35, 0))
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, want) {
		t.Errorf("库里的分钟 = %v", keys)
	}
	rows, err := barstore.New(second.h.ready.Market).MinuteBars(context.Background(),
		barstore.Range{Symbol: intradaySym, From: intradayDay, To: intradayDay})
	if err != nil || len(rows) != len(want) {
		t.Errorf("行数 = %d（%v），期望 %d", len(rows), err, len(want))
	}
	for minute, bar := range got {
		if old, had := before[minute]; had {
			if !reflect.DeepEqual(bar, old) {
				t.Errorf("原有的 %s 变了: %+v → %+v", minute, old, bar)
			}
		} else if bar.Status != barstore.StatusCorrected || bar.Open != 200_000 {
			t.Errorf("补上的 %s = %+v", minute, bar)
		}
	}
	if err := second.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

// 实时插件崩溃后恢复，缺口补上；查询被卡住时推送的 K 线照常落库。中断时刻取最后一份快照（10:30:10）减 3 秒：
// 之前走完的 10:29 不动，已经落库的 10:30 不再可信、由接口数据替换。
func TestDaemonBackfillsAfterReconnect(t *testing.T) {
	r := startMarketRig(t, intradayAt(10, 28, 50), nil, realtimePlugin)
	r.quote(intradayAt(10, 28, 56), 100_000, 100)
	r.quote(intradayAt(10, 29, 30), 100_500, 200)
	r.quote(intradayAt(10, 30, 10), 101_000, 300)
	r.advanceTo(intradayAt(10, 31, 4))
	r.wait("10:30 写入", func() bool { return r.has("10:30") })
	live := r.stored()["10:29"]
	if live.Status != barstore.StatusComputed || r.stored()["10:30"].Status != barstore.StatusComputed {
		t.Fatalf("前提：10:29 与 10:30 应是盘中自算: %v", r.stored())
	}

	ref, err := testproc.Open(r.h.mgr.Statuses()[realtimePlugin].LauncherPID)
	if err != nil {
		t.Fatalf("登记插件进程: %v", err)
	}
	defer ref.Close()
	ref.Kill()
	r.wait("行情中断", func() bool {
		q, err := r.h.ready.Intraday.Quote(intradaySym)
		return err == nil && q.State == intraday.QuoteInterrupted
	})
	r.wait("重新订阅", func() bool {
		r.clock.step(r.clock.Now().Add(time.Second))
		time.Sleep(50 * time.Millisecond)
		return r.status().Active == 1 && r.streams() == 2
	})
	recovered := r.clock.Now().Truncate(time.Minute).In(intradayAt(0, 0, 0).Location())
	r.touch("block")
	r.dayBars(intradayAt(9, 30, 0), intradayAt(14, 59, 0))
	r.creep("恢复后的查询开始", func() bool { return exists(r.control("query-started")) })

	// 查询卡着，推送的 K 线照常落库。
	minute := r.clock.Now().Truncate(time.Minute).Add(time.Minute)
	r.quote(minute.Add(10*time.Second), 101_000, 1000)
	r.quote(minute.Add(70*time.Second), 101_500, 1100)
	r.advanceTo(minute.Add(2*time.Minute + 4*time.Second))
	next := minute.Add(time.Minute).In(intradayAt(0, 0, 0).Location()).Format("15:04")
	r.wait(next+" 写入", func() bool { return r.has(next) })
	if bar := r.stored()[next]; bar.Status != barstore.StatusComputed || bar.Close != 101_500 {
		t.Errorf("查询卡住期间推送的 %s = %+v", next, bar)
	}
	gap := recovered.Format("15:04")
	if gap == "10:30" || r.has(gap) || exists(r.control("query-cancelled")) {
		t.Fatalf("前提：查询应仍卡着，%s 还没补上", gap)
	}

	if err := os.Remove(r.control("block")); err != nil {
		t.Fatal(err)
	}
	r.wait("补上恢复所在的分钟 "+gap, func() bool { return r.has(gap) })
	got := r.stored()
	for _, at := range minutesBetween(intradayAt(9, 30, 0), recovered) {
		if _, ok := got[at]; !ok {
			t.Errorf("缺口 %s 没有补上", at)
		}
	}
	if got[gap].Status != barstore.StatusCorrected || got["10:30"].Status != barstore.StatusCorrected {
		t.Errorf("%s = %+v；不可信的 10:30 = %+v", gap, got[gap], got["10:30"])
	}
	if !reflect.DeepEqual(got["10:29"], live) {
		t.Errorf("原有的 10:29 变了: %+v → %+v", live, got["10:29"])
	}
	if err := r.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

// 插件经 gRPC 返回 NOT_FOUND 不算失败：之后 9 轮内不再查询，第 10 轮才查第二次。当成失败的话下一轮就会重试。
func TestDaemonNotFoundIsNotFailure(t *testing.T) {
	r := startMarketRig(t, intradayAt(10, 28, 50), nil, realtimePlugin)
	for range 5 {
		if r.asked() > 0 {
			break
		}
		r.backfillRound()
	}
	if n := r.asked(); n != 1 {
		t.Fatalf("首次查询次数 = %d", n)
	}
	for round := 1; round <= 9; round++ {
		r.backfillRound()
		if n := r.asked(); n != 1 {
			t.Fatalf("首次查询后第 %d 轮查询次数 = %d", round, n)
		}
	}
	r.backfillRound()
	if n := r.asked(); n != 2 {
		t.Errorf("第 10 轮查询次数 = %d", n)
	}
	if err := r.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

// 查询进行中停机：补缺在停用插件之前关闭。钩子执行时插件连接还没有撤销，这时插件看到的取消只能来自补缺自己。
// 不能改成在插件的 Shutdown 里看查询的 ctx：supervisor 发 Shutdown 之前已经撤销连接，顺序错了也看得到取消。
func TestDaemonStopsBackfillBeforePlugins(t *testing.T) {
	var rig *marketRig
	atHook := make(chan bool, 1)
	rig = startMarketRig(t, intradayAt(10, 28, 50), func(c *daemonConfig) {
		c.beforeStopPlugins = func() {
			deadline := time.Now().Add(10 * time.Second)
			for !exists(rig.control("query-cancelled")) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			atHook <- exists(rig.control("query-cancelled"))
		}
	}, realtimePlugin)
	rig.touch("block")
	rig.creep("查询开始", func() bool { return exists(rig.control("query-started")) })
	if exists(rig.control("query-cancelled")) {
		t.Fatal("前提不成立：停机之前查询不应已被取消")
	}
	if err := rig.h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	if !<-atHook {
		t.Error("停用插件之前，进行中的查询应已被补缺取消")
	}
}
