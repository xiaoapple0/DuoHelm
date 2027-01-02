package universe

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/config"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

var ctx = context.Background()

// rig 是一套沙箱里真实迁移过的主库与配置存储。
type rig struct {
	dir   string
	st    *store.Store
	cfg   *config.Store
	audit *audit.Log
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
	log := audit.New(st, nil)
	return &rig{dir: dir, st: st, cfg: config.New(st, log, nil), audit: log}
}

func (r *rig) options() Options { return Options{Config: r.cfg} }

func (r *rig) open(t *testing.T, opts Options) *Service {
	t.Helper()
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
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
	if _, err := Open(ctx, Options{}); err == nil {
		t.Error("缺少 Config 时 Open 应报错")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(cancelled, r.options()); err == nil {
		t.Error("读配置失败时 Open 应报错，不能当作空名单")
	}
}
