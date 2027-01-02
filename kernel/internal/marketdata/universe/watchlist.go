package universe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/xiaoapple0/duohelm/kernel/internal/config"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
)

const (
	// MaxWatchlist 是自选名单最多可以有多少只，也是一次请求里要添加、要删除的代码各自的项数上限。
	MaxWatchlist = 100
	// watchlistKey 是 config 的 kernel 命名空间里保存自选名单的键。
	watchlistKey = "marketdata.watchlist"
)

var (
	// ErrInvalid 表示修改自选名单的参数不合法；整个请求不生效。
	ErrInvalid = errors.New("universe: 自选名单请求不合法")
	// ErrLimit 表示操作后自选名单会超过 [MaxWatchlist] 只；整个请求不生效。
	ErrLimit = errors.New("universe: 自选名单超过上限")
)

// ConfigStore 是保存自选名单用到的配置读写，由 *config.Store 实现。
type ConfigStore interface {
	Get(ctx context.Context, namespace, key string) (json.RawMessage, error)
	Set(ctx context.Context, actor, namespace, key string, value json.RawMessage) error
}

// Change 是一次修改的结果，各名单按代码升序。
type Change struct {
	// Watchlist 是操作后的自选名单。
	Watchlist []marketdata.Symbol
	// Added、Removed 是实际新增与实际删除的代码。
	Added, Removed []marketdata.Symbol
}

// UpdateWatchlist 添加与删除自选证券，actor 是 config.change 审计的操作者。整个请求全部成功或全部不生效，请求里的
// 重复项只算一次；添加已有的、删除不在名单里的代码被忽略。没有带来变化时不写配置、不通知。
//
// 参数不合法返回 [ErrInvalid]，超过上限返回 [ErrLimit]。每次都以库里的值为准：库里的值损坏时返回错误且不覆盖它；
// 写配置失败时内存与通知都不变。
func (s *Service) UpdateWatchlist(ctx context.Context, actor string, add, remove []string) (Change, error) {
	adds, removes, err := parseRequest(add, remove)
	if err != nil {
		return Change{}, err
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	current, err := loadWatchlist(ctx, s.cfg)
	if err != nil {
		return Change{}, err
	}
	var ch Change
	next := slices.Clone(current)
	for _, sym := range adds {
		if !slices.Contains(current, sym) {
			next = append(next, sym)
			ch.Added = append(ch.Added, sym)
		}
	}
	for _, sym := range removes {
		if slices.Contains(current, sym) {
			next = slices.DeleteFunc(next, func(other marketdata.Symbol) bool { return other == sym })
			ch.Removed = append(ch.Removed, sym)
		}
	}
	next = normalize(next)
	if len(ch.Added) > 0 || len(ch.Removed) > 0 {
		if len(next) > MaxWatchlist {
			return Change{}, fmt.Errorf("%w：当前 %d 只，本次操作后是 %d 只，上限 %d 只", ErrLimit, len(current), len(next), MaxWatchlist)
		}
		if err := s.saveWatchlist(ctx, actor, next); err != nil {
			return Change{}, err
		}
	}
	// 没有变化时也用读到的值校正内存：以库里的值为准。
	s.publish(func(v *Snapshot) { v.Watchlist = next })
	ch.Watchlist = slices.Clone(next)
	return ch, nil
}

// parseRequest 校验请求并返回排序、去重后的两组代码。
func parseRequest(add, remove []string) (adds, removes []marketdata.Symbol, err error) {
	switch {
	case len(add) == 0 && len(remove) == 0:
		return nil, nil, fmt.Errorf("%w：要添加和要删除的代码都为空", ErrInvalid)
	case len(add) > MaxWatchlist || len(remove) > MaxWatchlist:
		return nil, nil, fmt.Errorf("%w：一次最多添加、删除各 %d 项", ErrInvalid, MaxWatchlist)
	}
	if adds, err = parseSymbols(add); err != nil {
		return nil, nil, fmt.Errorf("%w：%w", ErrInvalid, err)
	}
	if removes, err = parseSymbols(remove); err != nil {
		return nil, nil, fmt.Errorf("%w：%w", ErrInvalid, err)
	}
	adds, removes = normalize(adds), normalize(removes)
	for _, sym := range adds {
		if slices.Contains(removes, sym) {
			return nil, nil, fmt.Errorf("%w：%s 同时出现在要添加和要删除的代码里", ErrInvalid, sym)
		}
	}
	return adds, removes, nil
}

// parseSymbols 逐个解析代码；任何一个不合法整体失败，错误里带该代码。
func parseSymbols(names []string) ([]marketdata.Symbol, error) {
	out := make([]marketdata.Symbol, 0, len(names))
	for _, n := range names {
		sym, err := marketdata.ParseSymbol(n)
		if err != nil {
			return nil, err
		}
		out = append(out, sym)
	}
	return out, nil
}

// loadWatchlist 读出自选名单。键不存在是空名单；读取失败或值不合法返回错误（内容未知，不当作空名单）。
func loadWatchlist(ctx context.Context, cfg ConfigStore) ([]marketdata.Symbol, error) {
	raw, err := cfg.Get(ctx, config.KernelNamespace, watchlistKey)
	if errors.Is(err, config.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("universe: 读取配置 %s/%s: %w", config.KernelNamespace, watchlistKey, err)
	}
	list, err := parseWatchlist(raw)
	if err != nil {
		return nil, fmt.Errorf("universe: 配置 %s/%s 的值不合法（%w），请修正或删除该配置项", config.KernelNamespace, watchlistKey, err)
	}
	return list, nil
}

// parseWatchlist 只接受 JSON 字符串数组：代码全部合法、没有重复、不超过 [MaxWatchlist] 项。
func parseWatchlist(raw json.RawMessage) ([]marketdata.Symbol, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("不是 JSON 数组")
	}
	var names []string
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&names); err != nil {
		return nil, errors.New("不是 JSON 字符串数组")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("数组之后有多余内容")
	}
	if len(names) > MaxWatchlist {
		return nil, fmt.Errorf("有 %d 项，超过 %d", len(names), MaxWatchlist)
	}
	list, err := parseSymbols(names)
	if err != nil {
		return nil, err
	}
	if list = normalize(list); len(list) != len(names) {
		return nil, errors.New("有重复的代码")
	}
	return list, nil
}

func (s *Service) saveWatchlist(ctx context.Context, actor string, list []marketdata.Symbol) error {
	names := make([]string, 0, len(list)) // 空名单要编码成 []，不是 null
	for _, sym := range list {
		names = append(names, sym.String())
	}
	raw, err := json.Marshal(names)
	if err != nil {
		return fmt.Errorf("universe: 编码自选名单: %w", err)
	}
	if err := s.cfg.Set(ctx, actor, config.KernelNamespace, watchlistKey, raw); err != nil {
		return fmt.Errorf("universe: 保存自选名单: %w", err)
	}
	return nil
}
