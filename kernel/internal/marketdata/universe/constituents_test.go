package universe

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// exec 绕过被测包直接改行情库。
func (r *rig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if err := r.market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("执行 %q: %v", query, err)
	}
}

func closeService(t *testing.T, s *Service) {
	t.Helper()
	cctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	if err := s.Close(cctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestConstituentsReplaceAndPersist(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())
	s.Start()
	s.Start() // 重复启动什么都不做
	call := r.source.next(t)
	if call.req.GetIndex() != historyv1.Index_INDEX_CSI300 || call.req.GetMaxUpstreamRequests() != 10 {
		t.Errorf("请求 = %v", call.req)
	}
	first := constituents(600, csi300Size)
	reversed := slices.Clone(first)
	slices.Reverse(reversed) // 来源不保证顺序
	_, changed := s.Current()
	call.ok(reversed, "2026-12-30")
	<-changed
	snap, _ := s.Current()
	if !snap.IndexReady || joined(snap.Index) != strings.Join(first, " ") || snap.IndexDate.String() != "2026-12-30" || !snap.IndexFetchedAt.Equal(testNow) {
		t.Fatalf("snapshot: ready=%v n=%d date=%s at=%s", snap.IndexReady, len(snap.Index), snap.IndexDate, snap.IndexFetchedAt)
	}
	r.quiet(t)

	r.advance(24 * time.Hour)
	second := constituents(601, csi300Size)
	r.fetch(t, s, second, "2027-01-05")
	closeService(t, s)
	var rows int
	if err := r.market.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM index_constituent`).Scan(&rows); err != nil || rows != csi300Size {
		t.Fatalf("应整体替换为 300 行: rows=%d err=%v", rows, err)
	}

	// 重新打开不联网即可读到；当天重启不再取数。
	reopened := r.open(t, r.options())
	snap, _ = reopened.Current()
	if !snap.IndexReady || joined(snap.Index) != strings.Join(second, " ") || joined(snap.All) != strings.Join(second, " ") ||
		snap.IndexDate.String() != "2027-01-05" || !snap.IndexFetchedAt.Equal(r.clock()) {
		t.Fatalf("重新打开: ready=%v n=%d date=%s at=%s", snap.IndexReady, len(snap.Index), snap.IndexDate, snap.IndexFetchedAt)
	}
	reopened.Start()
	r.quiet(t)
}

func TestInvalidConstituentsKeepPrevious(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())
	good := constituents(600, csi300Size)
	r.fetch(t, s, good, "2027-01-04")
	r.advance(24 * time.Hour) // 北京时间 2027-01-05 09:00，名单过期，之后每个节拍都取

	other := constituents(601, csi300Size)
	replaced := func(code string) []string {
		out := slices.Clone(other)
		out[7] = code
		return out
	}
	cases := []struct {
		name  string
		codes []string
		date  string
		want  string // 警告日志里的原因
	}{
		{"299 只", other[:299], "2027-01-05", "299 只"},
		{"301 只", constituents(601, csi300Size+1), "2027-01-05", "301 只"},
		{"空名单", nil, "2027-01-05", "0 只"},
		{"重复", replaced(other[8]), "2027-01-05", "重复"},
		{"含 ETF", replaced("510300.SH"), "2027-01-05", "非股票 510300.SH"},
		{"含北交所", replaced("830000.BJ"), "2027-01-05", "830000.BJ"},
		{"含指数", replaced("000300.SH"), "2027-01-05", "000300.SH"},
		{"日期在未来", other, "2027-01-06", "晚于今天"},
		{"日期比本地旧", other, "2027-01-03", "早于本地"},
		{"日期格式错误", other, "2027/01/05", "不合法"},
		{"没有日期", other, "", "不合法"},
	}
	unchanged := func(name string) {
		t.Helper()
		snap, _ := s.Current()
		if joined(snap.Index) != strings.Join(good, " ") || snap.IndexDate.String() != "2027-01-04" || !snap.IndexFetchedAt.Equal(testNow) {
			t.Fatalf("%s: 不合格的名单改了本地名单: n=%d date=%s", name, len(snap.Index), snap.IndexDate)
		}
		stored, err := loadIndex(ctx, r.market.DB(), beijingDate(r.clock()))
		if err != nil || stored == nil || joined(stored.symbols) != strings.Join(good, " ") || stored.date.String() != "2027-01-04" {
			t.Fatalf("%s: 不合格的名单写进了行情库: %v", name, err)
		}
	}
	var call sourceCall
	for i, tc := range cases {
		if i == 0 {
			call = r.due(t)
		} else {
			r.tick(t)
			call = r.source.next(t) // 取到下一次调用时，上一例已处理完
		}
		if i > 0 {
			unchanged(cases[i-1].name)
			if log := r.logs.String(); !strings.Contains(log, cases[i-1].want) {
				t.Errorf("%s: 日志里没有原因 %q", cases[i-1].name, cases[i-1].want)
			}
		}
		call.ok(tc.codes, tc.date)
	}
	// 日期与本地相同（不早于）可以接受。
	r.tick(t)
	call = r.source.next(t)
	unchanged(cases[len(cases)-1].name)
	_, changed := s.Current()
	call.ok(other, "2027-01-04")
	<-changed
	if log := r.logs.String(); !strings.Contains(log, "old_date=2027-01-04") || strings.Contains(log, other[100]) {
		t.Errorf("日志应带旧名单日期、不输出整份名单: %s", log)
	}
}

func TestRefreshRetriesOnNextTick(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())
	s.Start()
	r.source.next(t).fail(history.ErrUnavailable)
	r.tick(t)
	call := r.source.next(t)
	if snap, _ := s.Current(); snap.IndexReady || len(snap.All) != 0 {
		t.Fatalf("取数失败且没有旧名单时应为未知: %+v", snap)
	}
	if !strings.Contains(r.logs.String(), "没有可用的名单") {
		t.Errorf("日志: %s", r.logs.String())
	}
	good := constituents(600, csi300Size)
	call.ok(good, "2027-01-04")
	r.quiet(t) // 成功后当天不再取数
	r.advance(6 * time.Hour)
	r.quiet(t)

	r.advance(18 * time.Hour) // 次日 09:00
	r.due(t).fail(history.ErrDailyLimit)
	r.tick(t)
	r.source.next(t).fail(errors.New("插件报错"))
	r.tick(t)
	call = r.source.next(t)
	if snap, _ := s.Current(); !snap.IndexReady || joined(snap.Index) != strings.Join(good, " ") {
		t.Fatalf("取数失败时应继续用旧名单: ready=%v n=%d", snap.IndexReady, len(snap.Index))
	}
	if !strings.Contains(r.logs.String(), "继续使用旧名单") {
		t.Errorf("日志: %s", r.logs.String())
	}
	call.ok(good, "2027-01-05")
	r.quiet(t)

	// 历史行情入口已关闭：刷新协程退出。
	r.advance(24 * time.Hour)
	r.due(t).fail(history.ErrClosed)
	select {
	case <-s.done:
	case <-time.After(waitLimit):
		t.Fatal("ErrClosed 之后刷新协程应退出")
	}
}

func TestRefreshDue(t *testing.T) {
	at := func(day, hour, minute int) time.Time { return time.Date(2027, 1, day, hour, minute, 0, 0, beijing) }
	for name, tc := range map[string]struct {
		now, fetched time.Time
		ready, want  bool
	}{
		"没有可用名单":         {now: at(4, 9, 0), fetched: at(4, 9, 0), want: true},
		"当天 08:00 后取过":   {now: at(4, 23, 59), fetched: at(4, 8, 30), ready: true},
		"当天重启":           {now: at(4, 15, 0), fetched: at(4, 9, 0), ready: true},
		"正好 08:00 取得":    {now: at(4, 12, 0), fetched: at(4, 8, 0), ready: true},
		"08:00 之前不取":     {now: at(4, 7, 59), fetched: at(3, 8, 0), ready: true},
		"到 08:00":        {now: at(4, 8, 0), fetched: at(3, 9, 0), ready: true, want: true},
		"今天 08:00 前取的":   {now: at(4, 8, 30), fetched: at(4, 7, 59), ready: true, want: true},
		"错过时间后启动":        {now: at(7, 20, 0), fetched: at(4, 9, 0), ready: true, want: true},
		"凌晨启动而前天取的":      {now: at(4, 1, 0), fetched: at(2, 9, 0), ready: true, want: true},
		"系统时间倒退":         {now: at(4, 9, 0), fetched: at(4, 10, 0), ready: true, want: true},
		"按 UTC+8 而非时区参数": {now: at(4, 8, 0).UTC(), fetched: at(4, 7, 0).In(time.FixedZone("x", -5*60*60)), ready: true, want: true},
	} {
		if got := refreshDue(tc.now, tc.ready, tc.fetched); got != tc.want {
			t.Errorf("%s: refreshDue = %v，期望 %v", name, got, tc.want)
		}
	}

	// 经刷新协程：系统时间被调回到上次取得之前时立即重取。
	r := newRig(t)
	s := r.open(t, r.options())
	good := constituents(600, csi300Size)
	r.fetch(t, s, good, "2027-01-04")
	r.advance(-time.Hour)
	r.due(t).ok(good, "2027-01-04")
	r.quiet(t)
}

func TestOpenHandlesConstituentStorage(t *testing.T) {
	good := constituents(600, csi300Size)
	seed := func(t *testing.T) *rig {
		r := newRig(t)
		s := r.open(t, r.options())
		mustUpdate(t, s, []string{"000001.SZ"}, nil)
		r.fetch(t, s, good, "2027-01-04")
		closeService(t, s)
		return r
	}
	for name, corrupt := range map[string]string{
		"少一只":      `DELETE FROM index_constituent WHERE symbol = '600000.SH'`,
		"代码不合法":    `UPDATE index_constituent SET symbol = 'bad' WHERE symbol = '600000.SH'`,
		"非股票":      `UPDATE index_constituent SET symbol = '510300.SH' WHERE symbol = '600000.SH'`,
		"日期是非法字符串": `UPDATE index_snapshot SET source_date = 'garbage'`,
		"日期是远期":    `UPDATE index_snapshot SET source_date = '2099-01-01'`,
		"没有快照记录":   `DELETE FROM index_snapshot`,
		"没有成分股":    `DELETE FROM index_constituent`,
	} {
		t.Run(name, func(t *testing.T) {
			r := seed(t)
			r.exec(t, corrupt)
			s := r.open(t, r.options())
			snap, _ := s.Current()
			if snap.IndexReady || len(snap.Index) != 0 || joined(snap.All) != "000001.SZ" {
				t.Fatalf("损坏时应标为不可用: ready=%v index=%d all=%d", snap.IndexReady, len(snap.Index), len(snap.All))
			}
			if log := r.logs.String(); !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "本地成分股名单不合法") {
				t.Errorf("应记错误日志: %s", log)
			}
			// 当天刚取过也视为需要刷新；不与损坏的日期比较，所以能恢复。
			r.fetch(t, s, good, "2027-01-04")
			if snap, _ = s.Current(); !snap.IndexReady || len(snap.All) != csi300Size+1 {
				t.Errorf("下次取得后应恢复: ready=%v all=%d", snap.IndexReady, len(snap.All))
			}
		})
	}
	t.Run("没有数据不报错", func(t *testing.T) {
		r := newRig(t)
		snap, _ := r.open(t, r.options()).Current()
		if snap.IndexReady || r.logs.String() != "" {
			t.Errorf("ready=%v logs=%s", snap.IndexReady, r.logs.String())
		}
	})
	for _, table := range []string{"index_snapshot", "index_constituent"} {
		t.Run("读库失败 "+table, func(t *testing.T) {
			r := seed(t)
			r.exec(t, "DROP TABLE "+table)
			if s, err := Open(ctx, r.options()); s != nil || err == nil || errors.Is(err, errDamaged) {
				t.Errorf("Open = %v, %v，期望读取错误", s, err)
			}
		})
	}
}

func TestCloseStopsRefresh(t *testing.T) {
	t.Run("取数进行中", func(t *testing.T) {
		r := newRig(t)
		s := r.open(t, r.options())
		s.Start()
		call := r.source.next(t)
		closeService(t, s)
		if call.ctx.Err() == nil {
			t.Error("Close 应取消进行中的取数")
		}
		select {
		case <-s.done:
		default:
			t.Error("Close 返回时刷新协程应已退出")
		}
		closeService(t, s)
		if strings.Contains(r.logs.String(), "失败") {
			t.Errorf("正常关闭不应记失败: %s", r.logs.String())
		}
	})
	t.Run("没有 Start 就关闭", func(t *testing.T) {
		r := newRig(t)
		s := r.open(t, r.options())
		closeService(t, s)
		closeService(t, s)
		s.Start() // 关闭之后启动什么都不做
		select {
		case <-r.source.calls:
			t.Error("关闭之后不应取数")
		case <-time.After(100 * time.Millisecond):
		}
	})
	t.Run("来源不响应取消", func(t *testing.T) {
		r := newRig(t)
		r.source.ignoreCtx = true
		s := r.open(t, r.options())
		s.Start()
		call := r.source.next(t)
		expired, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Close(expired); !errors.Is(err, context.Canceled) {
			t.Fatalf("ctx 先结束时应返回错误: %v", err)
		}
		call.ok(constituents(600, csi300Size), "2027-01-04")
		closeService(t, s)
		if snap, _ := s.Current(); snap.IndexReady {
			t.Error("关闭之后取到的名单不应生效")
		}
	})
}
