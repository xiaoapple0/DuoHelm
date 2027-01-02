package universe

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// hookStore 在真实配置存储外加钩子。
type hookStore struct {
	ConfigStore
	afterGet  func()
	beforeSet func()
	setErr    error
}

func (h *hookStore) Get(ctx context.Context, ns, key string) (json.RawMessage, error) {
	v, err := h.ConfigStore.Get(ctx, ns, key)
	if h.afterGet != nil {
		h.afterGet()
	}
	return v, err
}

func (h *hookStore) Set(ctx context.Context, actor, ns, key string, value json.RawMessage) error {
	if h.beforeSet != nil {
		h.beforeSet()
	}
	if h.setErr != nil {
		return h.setErr
	}
	return h.ConfigStore.Set(ctx, actor, ns, key, value)
}

func TestWatchlistPersists(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())
	ch := mustUpdate(t, s, []string{"600002.SH", "510300.SH", "600001.SH"}, nil)
	if joined(ch.Added) != "510300.SH 600001.SH 600002.SH" || joined(ch.Watchlist) != joined(ch.Added) || len(ch.Removed) != 0 {
		t.Fatalf("change = %+v", ch)
	}
	if got := r.stored(t); got != `["510300.SH","600001.SH","600002.SH"]` {
		t.Fatalf("配置值 = %s", got)
	}
	reopened := r.open(t, r.options())
	if snap, _ := reopened.Current(); joined(snap.Watchlist) != "510300.SH 600001.SH 600002.SH" {
		t.Fatalf("重新打开后 = %v", snap.Watchlist)
	}
	ch = mustUpdate(t, reopened, nil, []string{"600002.SH", "510300.SH", "600001.SH"})
	if len(ch.Watchlist) != 0 || len(ch.Removed) != 3 || r.stored(t) != `[]` {
		t.Fatalf("删空后 change = %+v，配置值 = %s", ch, r.stored(t))
	}
	if snap, _ := r.open(t, r.options()).Current(); len(snap.Watchlist) != 0 || len(snap.All) != 0 {
		t.Errorf("空名单重新打开后 = %+v", snap)
	}
}

func TestWatchlistLimit(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())
	all := codes(MaxWatchlist + 2)

	// 请求内的重复项只算一次。
	mustUpdate(t, s, append(slices.Clone(all[:MaxWatchlist-1]), all[0]), nil)
	before := r.stored(t)
	_, err := s.UpdateWatchlist(ctx, "user", all[MaxWatchlist-1:MaxWatchlist+1], nil)
	if !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "当前 99 只") || !strings.Contains(err.Error(), "上限 100 只") {
		t.Fatalf("超过上限: %v", err)
	}
	if snap, _ := s.Current(); len(snap.Watchlist) != MaxWatchlist-1 || r.stored(t) != before {
		t.Fatalf("超过上限时整批不应生效: %d 只", len(snap.Watchlist))
	}
	if ch := mustUpdate(t, s, all[MaxWatchlist-1:MaxWatchlist], nil); len(ch.Watchlist) != MaxWatchlist {
		t.Fatalf("刚好 100 只应可保存: %d", len(ch.Watchlist))
	}
	ch := mustUpdate(t, s, all[MaxWatchlist:MaxWatchlist+1], all[:1])
	if len(ch.Watchlist) != MaxWatchlist || joined(ch.Added) != all[MaxWatchlist] || joined(ch.Removed) != all[0] {
		t.Fatalf("名单已满时删一只加一只应成功: %+v", ch)
	}
}

func TestWatchlistRejectsInvalidBatch(t *testing.T) {
	r := newRig(t)
	s := r.open(t, r.options())
	mustUpdate(t, s, []string{"600001.SH"}, nil)
	before, audits := r.stored(t), r.auditCount(t)
	_, changed := s.Current()
	for name, tc := range map[string]struct {
		add, remove []string
		names       string // 错误里要指出的代码
	}{
		"空请求":        {},
		"小写":         {add: []string{"600002.SH", "600003.sh"}, names: "600003.sh"},
		"空串":         {add: []string{""}},
		"空白":         {remove: []string{" "}},
		"北交所":        {add: []string{"600002.SH", "830000.BJ"}, names: "830000.BJ"},
		"上证指数":       {add: []string{"000001.SH"}, names: "000001.SH"},
		"沪深 300 指数":  {add: []string{"000300.SH"}, names: "000300.SH"},
		"深证指数":       {add: []string{"399006.SZ"}, names: "399006.SZ"},
		"删除里不合法":     {add: []string{"600002.SH"}, remove: []string{"x"}, names: "x"},
		"又添加又删除":     {add: []string{"600002.SH", "600001.SH"}, remove: []string{"600001.SH"}, names: "600001.SH"},
		"添加超过 100 项": {add: codes(MaxWatchlist + 1)},
		"删除超过 100 项": {remove: slices.Repeat([]string{"600001.SH"}, MaxWatchlist+1)},
	} {
		_, err := s.UpdateWatchlist(ctx, "user", tc.add, tc.remove)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.names) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if snap, _ := s.Current(); joined(snap.Watchlist) != "600001.SH" || r.stored(t) != before || r.auditCount(t) != audits || closed(changed) {
		t.Errorf("被拒绝的请求不应生效: %v %s", snap.Watchlist, r.stored(t))
	}
}

func TestWatchlistUpdateIsIdempotent(t *testing.T) {
	r := newRig(t)
	sets := 0
	s := r.open(t, Options{Config: &hookStore{ConfigStore: r.cfg, beforeSet: func() { sets++ }}})
	mustUpdate(t, s, []string{"600001.SH"}, nil)
	audits := r.auditCount(t)
	_, changed := s.Current()

	ch := mustUpdate(t, s, []string{"600001.SH"}, []string{"600002.SH"})
	if len(ch.Added) != 0 || len(ch.Removed) != 0 || joined(ch.Watchlist) != "600001.SH" {
		t.Errorf("change = %+v", ch)
	}
	if sets != 1 || r.auditCount(t) != audits || closed(changed) {
		t.Errorf("没有变化时不应写配置、审计或通知: sets=%d audits=%d", sets, r.auditCount(t)-audits)
	}

	// 以库里的值为准：内存落后时，即使本次没有变化也校正。
	r.setConfig(t, `["600001.SH","600003.SH"]`)
	mustUpdate(t, s, []string{"600003.SH"}, nil)
	if snap, _ := s.Current(); joined(snap.Watchlist) != "600001.SH 600003.SH" || !closed(changed) || sets != 1 {
		t.Errorf("内存应按库里的值校正: %v sets=%d", snap.Watchlist, sets)
	}

	// 运行中库里的值损坏：返回错误（不是参数错误），不覆盖它。
	r.setConfig(t, `["bad"]`)
	_, err := s.UpdateWatchlist(ctx, "user", []string{"600004.SH"}, nil)
	if err == nil || errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), watchlistKey) {
		t.Errorf("损坏时 err = %v", err)
	}
	if r.stored(t) != `["bad"]` || sets != 1 {
		t.Errorf("损坏的值不应被覆盖: %s", r.stored(t))
	}
}

func TestConcurrentWatchlistUpdates(t *testing.T) {
	t.Run("交错的读改写", func(t *testing.T) {
		r := newRig(t)
		var gets, sets atomic.Int32
		inSet, release, secondGot := make(chan struct{}), make(chan struct{}), make(chan struct{})
		hook := &hookStore{ConfigStore: r.cfg}
		s := r.open(t, Options{Config: hook})
		hook.afterGet = func() {
			if gets.Add(1) == 2 {
				close(secondGot)
			}
		}
		hook.beforeSet = func() {
			if sets.Add(1) == 1 {
				close(inSet)
				<-release
			}
		}
		var wg sync.WaitGroup
		update := func(code string) {
			defer wg.Done()
			if _, err := s.UpdateWatchlist(ctx, "user", []string{code}, nil); err != nil {
				t.Error(err)
			}
		}
		wg.Add(1)
		go update("600001.SH")
		<-inSet
		wg.Add(1)
		go update("600002.SH")
		// 有操作锁时第二个请求读不到配置，只能等超时；没有锁时它立即读到旧值。
		select {
		case <-secondGot:
		case <-time.After(time.Second):
		}
		close(release)
		wg.Wait()
		if got := r.stored(t); got != `["600001.SH","600002.SH"]` {
			t.Errorf("丢了更新: %s", got)
		}
	})
	t.Run("多个协程", func(t *testing.T) {
		r := newRig(t)
		s := r.open(t, r.options())
		all := codes(40)
		var wg sync.WaitGroup
		for _, code := range all {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := s.UpdateWatchlist(ctx, "user", []string{code}, nil); err != nil {
					t.Error(err)
				}
				s.Current()
			}()
		}
		wg.Wait()
		if snap, _ := s.Current(); joined(snap.Watchlist) != strings.Join(all, " ") {
			t.Errorf("丢了更新: %d 只", len(snap.Watchlist))
		}
	})
}

func TestWatchlistWriteFailureKeepsState(t *testing.T) {
	r := newRig(t)
	hook := &hookStore{ConfigStore: r.cfg}
	s := r.open(t, Options{Config: hook})
	mustUpdate(t, s, []string{"600001.SH"}, nil)
	_, changed := s.Current()
	boom := errors.New("磁盘写满")
	hook.setErr = boom
	if _, err := s.UpdateWatchlist(ctx, "user", []string{"600002.SH"}, []string{"600001.SH"}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if snap, _ := s.Current(); joined(snap.Watchlist) != "600001.SH" || joined(snap.All) != "600001.SH" || closed(changed) {
		t.Errorf("写失败时内存与通知都不应变: %+v closed=%v", snap, closed(changed))
	}
}
