package main

import (
	"context"
	"errors"
	"fmt"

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

// UpdateWatchlist 实现 [api.WatchlistController]：把名单服务的可预期错误映射为 api 的哨兵（原错误保留在链上）。
func (a *watchlistAdapter) UpdateWatchlist(ctx context.Context, actor string, add, remove []string) (api.WatchlistChange, error) {
	ch, err := a.uni.UpdateWatchlist(ctx, actor, add, remove)
	switch {
	case errors.Is(err, universe.ErrInvalid):
		return api.WatchlistChange{}, fmt.Errorf("%w: %w", api.ErrInvalidArgument, err)
	case errors.Is(err, universe.ErrLimit):
		return api.WatchlistChange{}, fmt.Errorf("%w: %w", api.ErrWatchlistLimit, err)
	case err != nil:
		return api.WatchlistChange{}, err
	}
	return api.WatchlistChange{Watchlist: toWatchlist(ch.Watchlist), Added: symbolStrings(ch.Added), Removed: symbolStrings(ch.Removed)}, nil
}
