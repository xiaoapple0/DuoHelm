package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

func TestHistoryConnectMapsErrors(t *testing.T) {
	testsandbox.New(t)
	for _, tc := range []struct {
		name        string
		source      error
		unavailable bool
	}{
		{"没有提供者", supervisor.ErrNoProvider, true},
		{"插件暂时不可用", supervisor.ErrPluginUnavailable, true},
		{"多个提供者", supervisor.ErrAmbiguousProvider, false},
		{"契约不可调用", supervisor.ErrContractNotCallable, false},
	} {
		source := fmt.Errorf("%w: 细节", tc.source)
		var asked string
		connect := historyConnect(func(contract string) (*supervisor.PluginConn, error) {
			asked = contract
			return nil, source // 带类型的 nil
		})
		conn, err := connect()
		if conn != nil {
			t.Errorf("%s: 出错时应返回 nil 接口，实际 %#v", tc.name, conn)
		}
		if !errors.Is(err, source) || errors.Is(err, history.ErrUnavailable) != tc.unavailable {
			t.Errorf("%s: err = %v", tc.name, err)
		}
		if asked != manifest.HistoryMarketDataContract {
			t.Errorf("%s: 按契约 %q 查找", tc.name, asked)
		}
	}
	want := &supervisor.PluginConn{}
	conn, err := historyConnect(func(string) (*supervisor.PluginConn, error) { return want, nil })()
	if err != nil || conn != want {
		t.Errorf("成功时应原样返回连接: %v, %v", conn, err)
	}
}

func listCalendar(h *history.Client) error {
	_, err := h.ListCalendarDays(context.Background(), &historyv1.ListCalendarDaysRequest{MaxUpstreamRequests: 5})
	return err
}

// 没有历史插件时 daemon 正常启动；调用返回 ErrUnavailable 且不计次数；停机后返回 ErrClosed。
func TestDaemonHistoryClientLifecycle(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	client := h.ready.History
	if client == nil {
		t.Fatal("daemonReady.History 应非 nil")
	}
	err := listCalendar(client)
	if !errors.Is(err, history.ErrUnavailable) || !errors.Is(err, supervisor.ErrNoProvider) {
		t.Errorf("err = %v，期望 ErrUnavailable（原因 ErrNoProvider）", err)
	}
	var rows int
	if err := h.ready.Market.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM history_request_usage`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("取不到连接不应计数: rows=%d err=%v", rows, err)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if err := listCalendar(client); !errors.Is(err, history.ErrClosed) {
		t.Errorf("停机后: err = %v，期望 ErrClosed", err)
	}
}

// 停用插件之前历史行情入口已经关闭。
func TestDaemonClosesHistoryBeforePlugins(t *testing.T) {
	testsandbox.New(t)
	var client atomic.Pointer[history.Client]
	atHook := make(chan error, 1)
	h := startDaemon(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: filepath.Join(t.TempDir(), "data"),
		beforeStopPlugins: func() { atHook <- listCalendar(client.Load()) },
	})
	client.Store(h.ready.History)
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if err := <-atHook; !errors.Is(err, history.ErrClosed) {
		t.Errorf("停用插件之前: err = %v，期望 ErrClosed", err)
	}
}
