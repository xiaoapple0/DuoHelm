package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/universe"
)

// watchlistAdapter 把名单服务接成 [api.WatchlistController]。
type watchlistAdapter struct{ uni *universe.Service }

func symbolStrings(list []marketdata.Symbol) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.String())
	}
	return out
}

func toWatchlist(list []marketdata.Symbol) api.Watchlist {
	return api.Watchlist{Symbols: symbolStrings(list), Limit: universe.MaxWatchlist}
}

// Watchlist 实现 [api.WatchlistController]。
func (a *watchlistAdapter) Watchlist() api.Watchlist {
	snap, _ := a.uni.Current()
	return toWatchlist(snap.Watchlist)
}

// watchlistClientError 把名单服务的可预期错误换成 api 的哨兵 kind。原因文本会原样返回给客户端，所以去掉内部包的前缀。
func watchlistClientError(kind, sentinel, err error) error {
	reason := strings.TrimPrefix(err.Error(), sentinel.Error()+"：")
	return fmt.Errorf("%w: %s", kind, strings.TrimPrefix(reason, "marketdata: "))
}

// UpdateWatchlist 实现 [api.WatchlistController]：把名单服务的可预期错误映射为 api 的哨兵。
func (a *watchlistAdapter) UpdateWatchlist(ctx context.Context, actor string, add, remove []string) (api.WatchlistChange, error) {
	ch, err := a.uni.UpdateWatchlist(ctx, actor, add, remove)
	switch {
	case errors.Is(err, universe.ErrInvalid):
		return api.WatchlistChange{}, watchlistClientError(api.ErrInvalidArgument, universe.ErrInvalid, err)
	case errors.Is(err, universe.ErrLimit):
		return api.WatchlistChange{}, watchlistClientError(api.ErrWatchlistLimit, universe.ErrLimit, err)
	case err != nil:
		return api.WatchlistChange{}, err
	}
	return api.WatchlistChange{Watchlist: toWatchlist(ch.Watchlist), Added: symbolStrings(ch.Added), Removed: symbolStrings(ch.Removed)}, nil
}
