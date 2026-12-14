package guard

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/xiaoapple0/duohelm/gateway/internal/state"
)

func TestNewRejectsNilStore(t *testing.T) {
	if _, err := New(nil, nil); err == nil {
		t.Fatal("nil store 应被拒绝")
	}
}

func TestCheckAllowlistAndDisabled(t *testing.T) {
	const disabledMsg = "gateway: 本地已禁止执行"
	tests := []struct {
		name     string
		mutate   func(*state.Config)
		method   string
		wantCode codes.Code
		wantMsg  string
	}{
		{"默认允许 Echo", nil, mEcho, codes.OK, ""},
		{"默认允许 EchoStream", nil, mEchoStream, codes.OK, ""},
		{"默认允许生命周期探活 Health", nil, mHealth, codes.OK, ""},
		{"其他生命周期方法不在默认白名单", nil, "/duohelm.plugin.v1.PluginLifecycle/Handshake", codes.PermissionDenied, "gateway: 方法不在允许清单"},
		{"完全未知的方法", nil, "/duohelm.other.v1.Svc/Do", codes.PermissionDenied, ""},
		{"没有前导斜杠", nil, "duohelm.echo.v1.EchoService/Echo", codes.PermissionDenied, ""},
		{"两个前导斜杠", nil, "//duohelm.echo.v1.EchoService/Echo", codes.PermissionDenied, ""},
		{"大小写不同", nil, "/duohelm.echo.v1.echoservice/Echo", codes.PermissionDenied, ""},
		{"方法名前缀", nil, "/duohelm.echo.v1.EchoService/EchoStreamX", codes.PermissionDenied, ""},
		{"尾随空白", nil, mEcho + " ", codes.PermissionDenied, ""},
		{"空串", nil, "", codes.PermissionDenied, ""},
		{"只有斜杠", nil, "/", codes.PermissionDenied, ""},
		{"空白名单拒绝一切", func(c *state.Config) { c.AllowedMethods = []string{} }, mEcho, codes.PermissionDenied, ""},
		{"自定义白名单放行条目", func(c *state.Config) { c.AllowedMethods = []string{"duohelm.other.v1.Svc/Do"} }, "/duohelm.other.v1.Svc/Do", codes.OK, ""},
		{"自定义白名单拒绝默认条目", func(c *state.Config) { c.AllowedMethods = []string{"duohelm.other.v1.Svc/Do"} }, mEcho, codes.PermissionDenied, ""},
		{"禁止执行拒绝白名单内方法", func(c *state.Config) { c.ExecutionDisabled = true }, mEcho, codes.FailedPrecondition, disabledMsg},
		{"禁止执行优先于白名单判定", func(c *state.Config) { c.ExecutionDisabled = true }, "/duohelm.other.v1.Svc/Do", codes.FailedPrecondition, disabledMsg},
		{"禁止执行优先于空白名单", func(c *state.Config) { c.ExecutionDisabled = true; c.AllowedMethods = []string{} }, mEcho, codes.FailedPrecondition, disabledMsg},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := openStore(t)
			if tc.mutate != nil {
				cfg := st.Config()
				tc.mutate(&cfg)
				if err := st.SaveConfig(cfg); err != nil {
					t.Fatal(err)
				}
			}
			g := newGuard(t, st, newClock())
			wantCode(t, g.Check(tc.method), tc.wantCode, tc.wantMsg)
		})
	}
}

func TestRateLimitWindow(t *testing.T) {
	const limitMsg = "gateway: 超过每分钟调用上限"
	st, _ := openStore(t)
	cfg := st.Config()
	cfg.MaxCallsPerMinute = 3
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	g := newGuard(t, st, clk)

	steps := []struct {
		name    string
		advance time.Duration
		method  string
		want    codes.Code
	}{
		{"第 1 次放行 t=0", 0, mEcho, codes.OK},
		{"第 2 次放行 t=10s", 10 * time.Second, mEchoStream, codes.OK},
		{"第 3 次放行 t=20s", 10 * time.Second, mHealth, codes.OK},
		{"第 4 次超频 t=20s", 0, mEcho, codes.PermissionDenied},
		{"不在白名单的调用不占额度，仍是白名单错误 t=30s", 10 * time.Second, "/x.y.Z/Do", codes.PermissionDenied},
		{"最老记录差 1ns 滑出窗口仍超频 t=59.999999999s", 29*time.Second + 999999999*time.Nanosecond, mEcho, codes.PermissionDenied},
		{"最老记录恰好滑出窗口放行 t=60s", time.Nanosecond, mEcho, codes.OK},
		{"被拒绝的调用不占额度：t=60s 仍满额", 0, mEcho, codes.PermissionDenied},
		{"第二条记录 t=10s 滑出 t=70s 放行", 10 * time.Second, mEcho, codes.OK},
		{"第三条记录 t=20s 滑出 t=80s 放行", 10 * time.Second, mEcho, codes.OK},
		{"t=80s 满额 (60s/70s/80s)", 0, mEcho, codes.PermissionDenied},
		{"整个窗口过去后额度完全恢复", 2 * time.Minute, mEcho, codes.OK},
	}
	for _, s := range steps {
		clk.Advance(s.advance)
		err := g.Check(s.method)
		msg := ""
		if s.want == codes.PermissionDenied && s.method == mEcho {
			msg = limitMsg
		}
		wantCode(t, err, s.want, msg)
		if t.Failed() {
			t.Fatalf("步骤失败：%s", s.name)
		}
	}
}

func TestDisabledCallsDoNotConsumeQuota(t *testing.T) {
	st, _ := openStore(t)
	cfg := st.Config()
	cfg.MaxCallsPerMinute = 1
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	g := newGuard(t, st, newClock())
	if err := g.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		wantCode(t, g.Check(mEcho), codes.FailedPrecondition, "")
	}
	if err := g.SetExecutionDisabled(false); err != nil {
		t.Fatal(err)
	}
	wantCode(t, g.Check(mEcho), codes.OK, "") // 额度没有被被拒绝的调用占用
	wantCode(t, g.Check(mEcho), codes.PermissionDenied, "")
}

func TestRateLimitClockMovesBackwardsFavoursRejection(t *testing.T) {
	st, _ := openStore(t)
	cfg := st.Config()
	cfg.MaxCallsPerMinute = 1
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	g := newGuard(t, st, clk)
	wantCode(t, g.Check(mEcho), codes.OK, "")
	clk.Advance(-30 * time.Second) // 墙钟回拨：较新的记录继续占用额度
	wantCode(t, g.Check(mEcho), codes.PermissionDenied, "")
	clk.Advance(30*time.Second + Window) // 追上之后恢复
	wantCode(t, g.Check(mEcho), codes.OK, "")
}

func TestRateLimitZeroLimitFailsClosed(t *testing.T) {
	// state.Config 恒校验 > 0；这里用替身模拟读到了损坏的 0，必须拒绝而不是放行。
	g := newGuard(t, stubStore{state.Config{AllowedMethods: []string{"duohelm.echo.v1.EchoService/Echo"}}}, newClock())
	wantCode(t, g.Check(mEcho), codes.PermissionDenied, "")
}

type stubStore struct{ cfg state.Config }

func (s stubStore) Config() state.Config        { return s.cfg }
func (stubStore) SaveConfig(state.Config) error { return errors.New("stub") }

func TestRejectionCounters(t *testing.T) {
	st, _ := openStore(t)
	cfg := st.Config()
	cfg.MaxCallsPerMinute = 1
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	g := newGuard(t, st, newClock())
	_ = g.Check(mEcho)      // 放行
	_ = g.Check(mEcho)      // 超频
	_ = g.Check(mEcho)      // 超频
	_ = g.Check("/a.b.C/D") // 不在白名单
	if err := g.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	_ = g.Check(mEcho) // 禁止执行
	got := g.Rejections()
	want := Counters{ExecutionDisabled: 1, NotAllowed: 1, RateLimited: 2}
	if got != want {
		t.Fatalf("Rejections = %+v，期望 %+v", got, want)
	}
}

func TestExecutionDisabledPersistsAcrossRestart(t *testing.T) {
	st, dir := openStore(t)
	g := newGuard(t, st, newClock())
	if g.ExecutionDisabled() {
		t.Fatal("默认应允许执行")
	}
	if err := g.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	wantCode(t, g.Check(mEcho), codes.FailedPrecondition, "")

	// “重启”：重新打开同一数据目录。
	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	g2 := newGuard(t, st2, newClock())
	if !g2.ExecutionDisabled() {
		t.Fatal("重启后开关应保持打开")
	}
	wantCode(t, g2.Check(mEcho), codes.FailedPrecondition, "")

	// 关闭同样持久化往返。
	if err := g2.SetExecutionDisabled(false); err != nil {
		t.Fatal(err)
	}
	st3, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	g3 := newGuard(t, st3, newClock())
	if g3.ExecutionDisabled() {
		t.Fatal("关闭后重启应保持关闭")
	}
	wantCode(t, g3.Check(mEcho), codes.OK, "")
}

func TestSetExecutionDisabledPersistFailureKeepsValue(t *testing.T) {
	st, dir := openStore(t)
	fs := &failingStore{ConfigStore: st}
	g := newGuard(t, fs, newClock())
	fs.setFail(true)
	if err := g.SetExecutionDisabled(true); err == nil {
		t.Fatal("落盘失败必须返回错误，不能假装已禁止执行")
	}
	if g.ExecutionDisabled() {
		t.Fatal("落盘失败后开关不应改变")
	}
	wantCode(t, g.Check(mEcho), codes.OK, "")
	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Config().ExecutionDisabled {
		t.Fatal("磁盘上不应有开启的开关")
	}
}

func TestSetExecutionDisabledIdempotentSkipsWrite(t *testing.T) {
	st, _ := openStore(t)
	fs := &failingStore{ConfigStore: st}
	g := newGuard(t, fs, newClock())
	for range 3 {
		if err := g.SetExecutionDisabled(false); err != nil {
			t.Fatal(err)
		}
	}
	if fs.saveCount() != 0 {
		t.Fatalf("值未变不应写盘，写盘 %d 次", fs.saveCount())
	}
	for range 3 {
		if err := g.SetExecutionDisabled(true); err != nil {
			t.Fatal(err)
		}
	}
	if fs.saveCount() != 1 {
		t.Fatalf("重复打开只应写盘 1 次，实际 %d", fs.saveCount())
	}
}

func u32(v uint32) *uint32     { return &v }
func ms(v ...string) *[]string { return &v }
func emptyMethods() *[]string  { v := []string{}; return &v }

func TestLower(t *testing.T) {
	def := state.DefaultConfig()
	tests := []struct {
		name      string
		in        Lowering
		wantErr   error // nil 表示成功
		wantMax   uint32
		wantAllow []string
		wantSaves int
	}{
		{"空请求不变且不写盘", Lowering{}, nil, 60, def.AllowedMethods, 0},
		{"调低上限", Lowering{MaxCallsPerMinute: u32(10)}, nil, 10, def.AllowedMethods, 1},
		{"上限不变不写盘", Lowering{MaxCallsPerMinute: u32(60)}, nil, 60, def.AllowedMethods, 0},
		{"上限调到 1", Lowering{MaxCallsPerMinute: u32(1)}, nil, 1, def.AllowedMethods, 1},
		{"放宽上限", Lowering{MaxCallsPerMinute: u32(61)}, ErrWiden, 60, def.AllowedMethods, 0},
		{"上限为 0 非法", Lowering{MaxCallsPerMinute: u32(0)}, ErrInvalid, 60, def.AllowedMethods, 0},
		{"收窄白名单", Lowering{AllowedMethods: ms("duohelm.echo.v1.EchoService/Echo")}, nil, 60, []string{"duohelm.echo.v1.EchoService/Echo"}, 1},
		{"白名单相同不写盘", Lowering{AllowedMethods: ms(def.AllowedMethods...)}, nil, 60, def.AllowedMethods, 0},
		{"清空白名单", Lowering{AllowedMethods: emptyMethods()}, nil, 60, []string{}, 1},
		{"白名单加入新方法", Lowering{AllowedMethods: ms("duohelm.echo.v1.EchoService/Echo", "a.b.C/D")}, ErrWiden, 60, def.AllowedMethods, 0},
		{"白名单条目重复", Lowering{AllowedMethods: ms("duohelm.echo.v1.EchoService/Echo", "duohelm.echo.v1.EchoService/Echo")}, ErrInvalid, 60, def.AllowedMethods, 0},
		{"同时调低上限与白名单", Lowering{MaxCallsPerMinute: u32(5), AllowedMethods: ms("duohelm.echo.v1.EchoService/EchoStream")}, nil, 5, []string{"duohelm.echo.v1.EchoService/EchoStream"}, 1},
		{"上限合法但白名单放宽：整体不生效", Lowering{MaxCallsPerMinute: u32(5), AllowedMethods: ms("a.b.C/D")}, ErrWiden, 60, def.AllowedMethods, 0},
		{"白名单合法但上限放宽：整体不生效", Lowering{MaxCallsPerMinute: u32(99), AllowedMethods: emptyMethods()}, ErrWiden, 60, def.AllowedMethods, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, dir := openStore(t)
			fs := &failingStore{ConfigStore: st}
			g := newGuard(t, fs, newClock())
			got, err := g.Lower(tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v，期望 %v", err, tc.wantErr)
				}
				if errors.Is(err, ErrInvalid) == errors.Is(err, ErrWiden) {
					t.Fatalf("ErrInvalid 与 ErrWiden 必须可判别: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr == nil && (got.MaxCallsPerMinute != tc.wantMax || !slices.Equal(got.AllowedMethods, tc.wantAllow)) {
				t.Fatalf("返回配置 = %+v", got)
			}
			// 生效与持久化的配置与预期一致（失败时保持原值）。
			st2, err := state.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			disk := st2.Config()
			if disk.MaxCallsPerMinute != tc.wantMax || !slices.Equal(disk.AllowedMethods, tc.wantAllow) {
				t.Fatalf("磁盘配置 = %+v", disk)
			}
			if g.Config().MaxCallsPerMinute != tc.wantMax || !slices.Equal(g.Config().AllowedMethods, tc.wantAllow) {
				t.Fatalf("生效配置 = %+v", g.Config())
			}
			if fs.saveCount() != tc.wantSaves {
				t.Fatalf("写盘 %d 次，期望 %d", fs.saveCount(), tc.wantSaves)
			}
		})
	}
}

func TestLowerKeepsExecutionDisabledAndAppliesToChecks(t *testing.T) {
	st, _ := openStore(t)
	g := newGuard(t, st, newClock())
	if err := g.SetExecutionDisabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Lower(Lowering{MaxCallsPerMinute: u32(1), AllowedMethods: ms("duohelm.echo.v1.EchoService/Echo")}); err != nil {
		t.Fatal(err)
	}
	if !g.ExecutionDisabled() {
		t.Fatal("调低限额不应清除禁止执行开关")
	}
	if err := g.SetExecutionDisabled(false); err != nil {
		t.Fatal(err)
	}
	wantCode(t, g.Check(mEchoStream), codes.PermissionDenied, "") // 新白名单已生效
	wantCode(t, g.Check(mEcho), codes.OK, "")
	wantCode(t, g.Check(mEcho), codes.PermissionDenied, "") // 新上限已生效
}

func TestLowerPersistFailureKeepsConfig(t *testing.T) {
	st, _ := openStore(t)
	fs := &failingStore{ConfigStore: st}
	g := newGuard(t, fs, newClock())
	fs.setFail(true)
	_, err := g.Lower(Lowering{MaxCallsPerMinute: u32(5)})
	if err == nil || errors.Is(err, ErrWiden) || errors.Is(err, ErrInvalid) {
		t.Fatalf("落盘失败应返回非 ErrWiden / ErrInvalid 的错误，得到 %v", err)
	}
	if g.Config().MaxCallsPerMinute != state.DefaultMaxCallsPerMinute {
		t.Fatal("落盘失败后配置不应改变")
	}
}

func TestConcurrentChecksNeverExceedLimit(t *testing.T) {
	const limit, workers, perWorker = 25, 8, 20
	st, _ := openStore(t)
	cfg := st.Config()
	cfg.MaxCallsPerMinute = limit
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	g := newGuard(t, st, newClock()) // 时钟不动：全部落在同一窗口
	var ok atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				if g.Check(mEcho) == nil {
					ok.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if ok.Load() != limit {
		t.Fatalf("放行 %d 次，期望恰好 %d", ok.Load(), limit)
	}
	if got := g.Rejections().RateLimited; got != workers*perWorker-limit {
		t.Fatalf("超频计数 = %d", got)
	}
}

func TestConcurrentMutationsDoNotLoseUpdates(t *testing.T) {
	st, dir := openStore(t)
	g := newGuard(t, st, newClock())
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		if err := g.SetExecutionDisabled(true); err != nil {
			t.Error(err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := g.Lower(Lowering{MaxCallsPerMinute: u32(7)}); err != nil {
			t.Error(err)
		}
	}()
	go func() { // 与修改并发的裁决
		defer wg.Done()
		for range 50 {
			_ = g.Check(mEcho)
		}
	}()
	wg.Wait()
	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c := st2.Config(); !c.ExecutionDisabled || c.MaxCallsPerMinute != 7 {
		t.Fatalf("并发修改互相覆盖: %+v", c)
	}
}
