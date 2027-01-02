package api

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// 自选名单的两个 RPC：ListWatchlist、UpdateWatchlist。本包不导入行情包（R16）：它需要的能力由 [WatchlistController]
// 描述，daemon 写适配器接线。名单真的变化时本包写一条 watchlist.update 审计；配置存储另写 config.change，两条不在同一事务。

// auditWatchlistUpdate 是自选名单变化写入审计的 action。
const auditWatchlistUpdate = "watchlist.update"

// ErrWatchlistLimit：操作后自选名单会超过上限。由适配器返回（可用 %w 包装），服务端映射为 CodeResourceExhausted。
var ErrWatchlistLimit = errors.New("api: 自选名单超过上限")

// Watchlist 是自选名单的快照。
type Watchlist struct {
	// Symbols 按代码升序。
	Symbols []string
	// Limit 是名单最多可以有多少只。
	Limit int32
}

// WatchlistChange 是一次修改的结果：操作后的名单，以及实际新增与实际删除的代码。
type WatchlistChange struct {
	Watchlist
	Added, Removed []string
}

// WatchlistController 提供自选名单的读写。适配器背后是内核的名单服务。
type WatchlistController interface {
	// Watchlist 返回当前名单，必须是内存读取、不做 I/O。
	Watchlist() Watchlist
	// UpdateWatchlist 添加与删除代码，整个请求全部成功或全部不生效；actor 是审计的操作者（服务端传 [ActorUser]）。
	// 参数不合法返回 [ErrInvalidArgument]，超过上限返回 [ErrWatchlistLimit]（都可用 %w 包装，原因文本会作为说明返回给客户端）。
	UpdateWatchlist(ctx context.Context, actor string, add, remove []string) (WatchlistChange, error)
}

// ListWatchlist 返回当前自选名单与上限。
func (h *kernelHandler) ListWatchlist(context.Context, *connect.Request[kernelv1.ListWatchlistRequest]) (*connect.Response[kernelv1.ListWatchlistResponse], error) {
	list := h.s.opts.Watchlist.Watchlist()
	return connect.NewResponse(&kernelv1.ListWatchlistResponse{Symbols: list.Symbols, Limit: list.Limit}), nil
}

// UpdateWatchlist 修改自选名单，名单真的变化时写审计。修改与写审计整体在 watchlistMu 内，让 watchlist.update
// 的顺序与生效顺序一致。审计失败不撤销名单，返回写明“已生效”的 CodeInternal。
func (h *kernelHandler) UpdateWatchlist(ctx context.Context, req *connect.Request[kernelv1.UpdateWatchlistRequest]) (*connect.Response[kernelv1.UpdateWatchlistResponse], error) {
	h.s.watchlistMu.Lock()
	defer h.s.watchlistMu.Unlock()
	change, err := h.s.opts.Watchlist.UpdateWatchlist(ctx, ActorUser, req.Msg.GetAdd(), req.Msg.GetRemove())
	if err != nil {
		return nil, h.watchlistError(err)
	}
	if len(change.Added) > 0 || len(change.Removed) > 0 {
		// 名单已经变化：写审计不再受客户端断开影响。
		ctx = context.WithoutCancel(ctx)
		if err := h.s.opts.Recorder.Record(ctx, ActorUser, auditWatchlistUpdate, mergeAuditMeta(ctx, map[string]any{
			"added": append([]string{}, change.Added...), "removed": append([]string{}, change.Removed...),
			"count": len(change.Symbols), "client": ClientFrom(ctx),
		})); err != nil {
			h.s.log.Error("写自选名单审计失败", "err", err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("自选名单已生效，但审计记录写入失败"))
		}
	}
	return connect.NewResponse(&kernelv1.UpdateWatchlistResponse{
		Symbols: change.Symbols, Limit: change.Limit, Added: change.Added, Removed: change.Removed,
	}), nil
}

// watchlistError 映射适配器返回的错误。返回给客户端的说明先经 [scrub]；其他错误不回显底层原因。
func (h *kernelHandler) watchlistError(err error) error {
	detail := func(kind error) string { return scrub(strings.TrimPrefix(err.Error(), kind.Error()+": ")) }
	switch {
	case errors.Is(err, ErrInvalidArgument):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("参数不合法："+detail(ErrInvalidArgument)))
	case errors.Is(err, ErrWatchlistLimit):
		return connect.NewError(connect.CodeResourceExhausted, errors.New("超过自选名单上限："+detail(ErrWatchlistLimit)))
	}
	return h.internalError("修改自选名单", err)
}
