package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
)

// 经控制 API 添加的自选名单重启后仍在；没有历史插件时 daemon 正常运行；审计链校验通过；错误映射到对应的状态码。
func TestDaemonWatchlistPersists(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	c := cliClient(t, h)
	resp, err := c.UpdateWatchlist(ctx, connect.NewRequest(&kernelv1.UpdateWatchlistRequest{Add: []string{"600000.SH", "510300.SH"}}))
	if err != nil {
		t.Fatalf("UpdateWatchlist: %v", err)
	}
	want := []string{"510300.SH", "600000.SH"}
	if !slices.Equal(resp.Msg.GetSymbols(), want) || !slices.Equal(resp.Msg.GetAdded(), want) || resp.Msg.GetLimit() != 100 {
		t.Errorf("响应 = %v", resp.Msg)
	}

	// 适配器的错误转换：参数不合法与超过上限。说明会原样显示给用户，不带内部包名。
	noPackageName := func(err error) {
		t.Helper()
		for _, prefix := range []string{"api:", "universe:", "marketdata:"} {
			if strings.Contains(fmt.Sprint(err), prefix) {
				t.Errorf("错误说明带内部包名 %q: %v", prefix, err)
			}
		}
	}
	_, err = c.UpdateWatchlist(ctx, connect.NewRequest(&kernelv1.UpdateWatchlistRequest{Add: []string{"830000.BJ"}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "830000.BJ") {
		t.Errorf("北交所: %v", err)
	}
	noPackageName(err)
	over := make([]string, 0, 99)
	for i := range 99 {
		over = append(over, fmt.Sprintf("601%03d.SH", i))
	}
	_, err = c.UpdateWatchlist(ctx, connect.NewRequest(&kernelv1.UpdateWatchlistRequest{Add: over}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "上限 100 只") {
		t.Errorf("超过上限: %v", err)
	}
	noPackageName(err)

	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	rows := readAudit(t, dataDir)
	if n := countAction(rows, "watchlist.update"); n != 1 {
		t.Errorf("watchlist.update 审计 %d 条: %v", n, actions(rows))
	}
	for _, r := range rows {
		if r.Action == "watchlist.update" && (r.Actor != "user" || r.Payload["client"] != "cli" || r.Payload["count"] != float64(2)) {
			t.Errorf("审计 = %+v", r)
		}
	}

	h = startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	list, err := cliClient(t, h).ListWatchlist(ctx, connect.NewRequest(&kernelv1.ListWatchlistRequest{}))
	if err != nil || !slices.Equal(list.Msg.GetSymbols(), want) {
		t.Errorf("重启后 ListWatchlist = %v, %v", list, err)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
}

// 自选名单的配置值不合法时拒绝启动，错误指明配置键。
func TestDaemonRefusesInvalidWatchlist(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	seedConfig(t, dataDir, "marketdata.watchlist", `["600000.SH","bad"]`)
	err := runRefused(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	if !strings.Contains(err.Error(), "kernel/marketdata.watchlist") {
		t.Errorf("错误应指明配置键: %v", err)
	}
	if _, e := os.Stat(apistate.Path(dataDir)); !errors.Is(e, os.ErrNotExist) {
		t.Errorf("拒绝启动不应写状态文件: %v", e)
	}
	if rows := readAudit(t, dataDir); countAction(rows, "kernel.start") != 1 || countAction(rows, "kernel.stop") != 1 {
		t.Errorf("拒绝启动也必须写 kernel.stop: %v", actions(rows))
	}
}

// constituentSourceFunc 把函数当作成分股来源。
type constituentSourceFunc func(context.Context, *historyv1.ListIndexConstituentsRequest) (*historyv1.ListIndexConstituentsResponse, error)

func (f constituentSourceFunc) ListIndexConstituents(ctx context.Context, req *historyv1.ListIndexConstituentsRequest) (*historyv1.ListIndexConstituentsResponse, error) {
	return f(ctx, req)
}

// 停机时先停名单刷新，再关历史行情入口：取数替身被取消之后再调一次真实的历史入口，得到的不是 ErrClosed。
func TestDaemonStopsUniverseBeforeHistory(t *testing.T) {
	testsandbox.New(t)
	entered, after := make(chan struct{}, 1), make(chan error, 1)
	h := startDaemon(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: filepath.Join(t.TempDir(), "data"),
		universeTune: func(o *universe.Options) {
			entry := o.Source
			o.Source = constituentSourceFunc(func(ctx context.Context, req *historyv1.ListIndexConstituentsRequest) (*historyv1.ListIndexConstituentsResponse, error) {
				entered <- struct{}{}
				<-ctx.Done()
				_, err := entry.ListIndexConstituents(context.Background(), req)
				after <- err
				return nil, ctx.Err()
			})
		},
	})
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("daemon 没有启动名单刷新")
	}
	if snap, _ := h.ready.Universe.Current(); snap.IndexReady {
		t.Error("还没取到成分股")
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机: %v", err)
	}
	select {
	case err := <-after:
		if !errors.Is(err, history.ErrUnavailable) || errors.Is(err, history.ErrClosed) {
			t.Errorf("名单刷新被取消时历史行情入口应还开着: %v", err)
		}
	default:
		t.Error("停机返回时名单刷新应已结束")
	}
}
