package main

import (
	"errors"
	"fmt"

	"google.golang.org/grpc"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// historyConnect 把 [supervisor.Manager.Conn] 适配成历史行情入口的取连接函数；用不会等待的 Conn，不用 WaitConn。
//
// 没有启用的提供者或插件暂时不可用归为 [history.ErrUnavailable]；其他错误（如多个插件提供同一契约，要由使用者停用
// 多余的插件）原样返回。出错时返回 nil 接口，而不是装着 nil *PluginConn 的接口。
func historyConnect(lookup func(contract string) (*supervisor.PluginConn, error)) func() (grpc.ClientConnInterface, error) {
	return func() (grpc.ClientConnInterface, error) {
		conn, err := lookup(manifest.HistoryMarketDataContract)
		switch {
		case errors.Is(err, supervisor.ErrNoProvider), errors.Is(err, supervisor.ErrPluginUnavailable):
			return nil, fmt.Errorf("%w: %w", history.ErrUnavailable, err)
		case err != nil:
			return nil, err
		}
		return conn, nil
	}
}
