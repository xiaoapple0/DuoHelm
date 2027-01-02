package main

import (
	"context"
	"time"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/backfill"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/intraday"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// intradayPluginWait 是打开订阅流前等实时行情插件可用的上限；超时后由盘中行情服务按退避重试。
const intradayPluginWait = 30 * time.Second

// backfillConnect 把 [supervisor.Manager] 适配成当天 K 线补缺的取数连接：等到有可用的实时行情插件，返回生成的
// 客户端。等待与查询的时限、状态码的含义都在 [backfill.Fetcher] 里，这里不重复处理。
func backfillConnect(mgr *supervisor.Manager) func(context.Context) (backfill.Querier, error) {
	return func(ctx context.Context) (backfill.Querier, error) {
		conn, err := mgr.WaitConn(ctx, manifest.RealtimeMarketDataContract)
		if err != nil {
			return nil, err
		}
		return realtimev1.NewRealtimeServiceClient(conn), nil
	}
}

// intradayOpen 把 [supervisor.Manager] 适配成盘中行情服务的开流函数：等到有可用的实时行情插件，再用调用方的 ctx
// 打开 Subscribe（流随 ctx、也随插件连接失效而结束）。出错时返回 nil 接口。
func intradayOpen(mgr *supervisor.Manager) func(context.Context) (intraday.Stream, error) {
	return func(ctx context.Context) (intraday.Stream, error) {
		wctx, cancel := context.WithTimeout(ctx, intradayPluginWait)
		defer cancel()
		conn, err := mgr.WaitConn(wctx, manifest.RealtimeMarketDataContract)
		if err != nil {
			return nil, err
		}
		stream, err := realtimev1.NewRealtimeServiceClient(conn).Subscribe(ctx)
		if err != nil {
			return nil, err
		}
		return stream, nil
	}
}
