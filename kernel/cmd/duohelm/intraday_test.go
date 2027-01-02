package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/internal/testproc"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler"
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// 本文件是盘中行情的 daemon 端到端测试：本测试二进制按环境变量重入、扮演实时与历史行情插件（经 TestMain），
// daemon 经真实的插件连接订阅、写入真实的行情库。快照的时刻由测试给定，与注入盘中行情服务的假时钟一致。

const (
	fakePluginRole = "DAEMON_TEST_FAKE_PLUGIN"     // realtime 或 history
	fakePluginDir  = "DAEMON_TEST_FAKE_PLUGIN_DIR" // 控制目录：script 是要推送的消息，stream-* 记录打开过的流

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

// daemonClock 的定时器按单调时间到点。advanceTo 一次只推进到下一个定时器，主循环重新设好定时器之后才继续，
// 所以相邻两次检查的间隔不超过一秒，慢机器上也不会被当成时间跳变。
type daemonClock struct {
	mu     sync.Mutex
	wall   time.Time
	mono   time.Duration
	timers []*daemonTimer
}

type daemonTimer struct {
	clock *daemonClock
	due   time.Duration
	ch    chan time.Time
	done  bool
}

func (c *daemonClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *daemonClock) NewTimer(at time.Time) scheduler.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &daemonTimer{clock: c, due: c.mono + at.Sub(c.wall), ch: make(chan time.Time, 1)}
	if t.due <= c.mono {
		t.done = true
		t.ch <- c.wall
	}
	c.timers = append(c.timers, t)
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

// step 把时间推进到下一个定时器（最多到 limit）；没有等待中的定时器时什么都不做。
func (c *daemonClock) step(limit time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.timers {
		if t.done {
			continue
		}
		d := min(t.due-c.mono, limit.Sub(c.wall))
		c.mono, c.wall = c.mono+d, c.wall.Add(d)
		if t.due <= c.mono {
			t.done = true
			t.ch <- c.wall
		}
		return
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
		o.Clock = clock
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
