package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// fakeWatchlist 实现 WatchlistController。
type fakeWatchlist struct {
	mu     sync.Mutex
	list   Watchlist
	change WatchlistChange
	err    error
	// hook 非 nil 时在 UpdateWatchlist 里调用（不持有 mu）。
	hook  func(ctx context.Context)
	calls []string
}

func (f *fakeWatchlist) Watchlist() Watchlist {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.list
}

func (f *fakeWatchlist) UpdateWatchlist(ctx context.Context, actor string, add, remove []string) (WatchlistChange, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf("%s +%v -%v", actor, add, remove))
	change, err, hook := f.change, f.err, f.hook
	f.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return change, err
}

func (f *fakeWatchlist) set(change WatchlistChange, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change, f.err = change, err
}

func (f *fakeWatchlist) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func changed(added, removed []string, symbols ...string) WatchlistChange {
	return WatchlistChange{Watchlist: Watchlist{Symbols: symbols, Limit: 100}, Added: added, Removed: removed}
}

func update(c kernelv1connect.KernelServiceClient, add, remove []string) (*kernelv1.UpdateWatchlistResponse, error) {
	resp, err := c.UpdateWatchlist(context.Background(), connect.NewRequest(&kernelv1.UpdateWatchlistRequest{Add: add, Remove: remove}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func TestWatchlistRPCs(t *testing.T) {
	e := newEnv(t, nil)
	e.wl.list = Watchlist{Symbols: []string{"510300.SH", "600000.SH"}, Limit: 100}
	list, err := e.client().ListWatchlist(context.Background(), connect.NewRequest(&kernelv1.ListWatchlistRequest{}))
	if err != nil || !slices.Equal(list.Msg.GetSymbols(), e.wl.list.Symbols) || list.Msg.GetLimit() != 100 {
		t.Fatalf("ListWatchlist = %v, %v", list, err)
	}

	e.wl.set(changed([]string{"600000.SH"}, []string{"600001.SH"}, "510300.SH", "600000.SH"), nil)
	resp, err := update(e.client(), []string{"600000.SH"}, []string{"600001.SH"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.GetSymbols(), []string{"510300.SH", "600000.SH"}) || resp.GetLimit() != 100 ||
		!slices.Equal(resp.GetAdded(), []string{"600000.SH"}) || !slices.Equal(resp.GetRemoved(), []string{"600001.SH"}) {
		t.Errorf("UpdateWatchlist = %v", resp)
	}
	if want := []string{"user +[600000.SH] -[600001.SH]"}; !slices.Equal(e.wl.calls, want) {
		t.Errorf("控制器收到 %v", e.wl.calls)
	}

	for name, tc := range map[string]struct {
		err          error
		code         connect.Code
		want, absent string
	}{
		"参数不合法": {fmt.Errorf("%w: %w", ErrInvalidArgument, errors.New("830000.BJ 不支持\x1b[31m")), connect.CodeInvalidArgument, "830000.BJ", "\x1b"},
		"超过上限":  {fmt.Errorf("%w: %w", ErrWatchlistLimit, errors.New("当前 100 只，上限 100 只")), connect.CodeResourceExhausted, "上限 100 只", "api:"},
		"内部错误":  {errors.New("sqlite: /secret/path"), connect.CodeInternal, "修改自选名单失败", "secret"},
		"取消":    {context.Canceled, connect.CodeCanceled, "请求已取消", "context"},
	} {
		t.Run(name, func(t *testing.T) {
			e.wl.set(WatchlistChange{}, tc.err)
			_, err := update(e.client(), []string{"x"}, nil)
			wantErr(t, err, tc.code, tc.want)
			if err != nil && strings.Contains(err.Error(), tc.absent) {
				t.Errorf("错误信息不应含 %q: %q", tc.absent, err)
			}
		})
	}
}

func TestWatchlistAudit(t *testing.T) {
	t.Run("变化时写一条含远程设备信息", func(t *testing.T) {
		r := newSvcRig(t)
		url := r.serve(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				ctx := WithAuditMeta(WithClient(req.Context(), ClientWeb), map[string]any{"device_id": "dev-1", "count": 999})
				next.ServeHTTP(w, req.WithContext(ctx))
			})
		})
		c := kernelv1connect.NewKernelServiceClient(httpClient(false, nil), url)
		r.wl.set(changed([]string{"600000.SH"}, nil, "510300.SH", "600000.SH"), nil)
		if _, err := update(c, []string{"600000.SH"}, nil); err != nil {
			t.Fatal(err)
		}
		_, _, audits := r.w.snapshotState()
		want := []auditEntry{{ActorUser, "watchlist.update", map[string]any{
			"added": []string{"600000.SH"}, "removed": []string{}, "count": 2, "client": ClientWeb, "device_id": "dev-1",
		}}}
		if !reflect.DeepEqual(audits, want) {
			t.Errorf("审计 = %#v", audits)
		}
	})

	t.Run("没有变化或失败时不写", func(t *testing.T) {
		e := newEnv(t, nil)
		e.wl.set(changed(nil, nil, "600000.SH"), nil)
		if _, err := update(e.client(), []string{"600000.SH"}, nil); err != nil {
			t.Fatal(err)
		}
		e.wl.set(changed([]string{"600000.SH"}, nil), errors.New("写配置失败"))
		if _, err := update(e.client(), []string{"600000.SH"}, nil); err == nil {
			t.Fatal("应报错")
		}
		if _, _, audits := e.w.snapshotState(); len(audits) != 0 {
			t.Errorf("审计 = %v", audits)
		}
	})

	t.Run("审计失败说明已生效", func(t *testing.T) {
		e := newEnv(t, nil)
		e.w.auditErr = errors.New("sqlite: /secret/path")
		e.wl.set(changed([]string{"600000.SH"}, nil, "600000.SH"), nil)
		_, err := update(e.client(), []string{"600000.SH"}, nil)
		wantErr(t, err, connect.CodeInternal, "已生效，但审计记录写入失败")
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("错误信息泄露原因: %v", err)
		}
	})

	t.Run("客户端中途断开后审计仍写入", func(t *testing.T) {
		rec := &ctxRecorder{got: make(chan error, 1)}
		e := newEnvOpts(t, nil, func(o *Options) { o.Recorder = rec })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		e.wl.change = changed([]string{"600000.SH"}, nil, "600000.SH")
		e.wl.hook = func(serverCtx context.Context) {
			cancel()
			select {
			case <-serverCtx.Done(): // 服务端察觉到断开之后才返回成功
			case <-time.After(10 * time.Second):
				t.Error("服务端没有察觉客户端断开")
			}
		}
		_, err := e.client().UpdateWatchlist(ctx, connect.NewRequest(&kernelv1.UpdateWatchlistRequest{Add: []string{"600000.SH"}}))
		wantErr(t, err, connect.CodeCanceled)
		select {
		case ctxErr := <-rec.got:
			if ctxErr != nil {
				t.Errorf("写审计的 ctx 已取消: %v", ctxErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("没有写审计")
		}
	})

	t.Run("与另一个 handler 共用锁时串行", func(t *testing.T) {
		// 本机与远程两个 handler 传同一把 WatchlistLock：一个请求还没写完审计时，另一个进不了控制器。
		lock := &sync.Mutex{}
		r := newSvcRig(t)
		r.opts.WatchlistLock = lock
		c := kernelv1connect.NewKernelServiceClient(httpClient(false, nil), r.serve(t, nil))
		e := newEnvOpts(t, nil, func(o *Options) { o.WatchlistLock = lock })
		inside, release := make(chan struct{}), make(chan struct{})
		e.wl.hook = func(context.Context) { close(inside); <-release }
		entered := make(chan struct{}, 1)
		r.wl.hook = func(context.Context) { entered <- struct{}{} }
		done := make(chan error, 2)
		go func() { _, err := update(e.client(), []string{"600000.SH"}, nil); done <- err }()
		<-inside
		go func() { _, err := update(c, []string{"600000.SH"}, nil); done <- err }()
		select {
		case <-entered:
			t.Error("另一个 handler 在锁被持有时进入了控制器")
		case <-time.After(500 * time.Millisecond):
		}
		close(release)
		for range 2 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})
}

// ctxRecorder 记录写审计时 context 的状态。
type ctxRecorder struct{ got chan error }

func (c *ctxRecorder) Record(ctx context.Context, _, _ string, _ map[string]any) error {
	c.got <- ctx.Err()
	return nil
}
