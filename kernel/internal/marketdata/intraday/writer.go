package intraday

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore"
)

// maxWriteBatch 是一次写入的条数上限，让一次事务不长时间占住写锁。
const maxWriteBatch = 5000

// Bars 是本包用到的 K 线存储，由 *barstore.Store 实现。
type Bars interface {
	PutMinuteBars(ctx context.Context, status barstore.Status, bars []marketdata.Bar) error
	MinuteBars(ctx context.Context, r barstore.Range) ([]barstore.MinuteBar, error)
}

// barKey 是一根 1 分钟 K 线：证券加开始时刻（Unix 秒）。
type barKey struct {
	sym   marketdata.Symbol
	start int64
}

// writer 是一份账本的待写列表。本身不做读写：调用方取一批 ([writer.batch])、在锁外写入，再把结果交给
// [writer.done]。只有主循环修改它。
type writer struct {
	pending map[barKey]marketdata.Bar
	// isolate 是某批被判不合规后要逐只重写的证券，空表示整批写。
	isolate []marketdata.Symbol
}

// put 加入一根完整的 K 线，同一分钟后来的覆盖先来的。
func (w *writer) put(b marketdata.Bar) {
	if w.pending == nil {
		w.pending = map[barKey]marketdata.Bar{}
	}
	w.pending[barKey{b.Symbol, b.Start.Unix()}] = b
}

// drop 从待写列表删掉一分钟。
func (w *writer) drop(k barKey) { delete(w.pending, k) }

// symbols 返回待写列表涉及的证券。
func (w *writer) symbols() map[marketdata.Symbol]bool {
	out := map[marketdata.Symbol]bool{}
	for k := range w.pending {
		out[k.sym] = true
	}
	return out
}

// all 返回待写列表里的全部 K 线，顺序不定。
func (w *writer) all() []marketdata.Bar { return slices.Collect(maps.Values(w.pending)) }

// batch 返回下一批要写的 K 线；没有时返回空。
func (w *writer) batch() []marketdata.Bar {
	var out []marketdata.Bar
	for len(w.isolate) > 0 && len(out) == 0 {
		for k, b := range w.pending {
			if k.sym == w.isolate[0] {
				out = append(out, b)
			}
		}
		if len(out) == 0 { // 这只证券的分钟已经全部撤销
			w.isolate = w.isolate[1:]
		}
	}
	if len(out) == 0 {
		for _, b := range w.pending {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b marketdata.Bar) int {
		return cmp.Or(strings.Compare(a.Symbol.String(), b.Symbol.String()), a.Start.Compare(b.Start))
	})
	return out[:min(len(out), maxWriteBatch)]
}

// done 记录一批的写入结果。dropped 非空表示这只证券的这批数据不合规、已丢弃；failed 表示写入失败、数据保留。
func (w *writer) done(batch []marketdata.Bar, err error) (dropped marketdata.Symbol, failed bool) {
	switch {
	case err == nil:
	case errors.Is(err, barstore.ErrInvalid) && len(w.isolate) == 0:
		// 整批一条都没写。按证券拆开重写，一只不合规不拖累其他。
		for _, b := range batch {
			if len(w.isolate) == 0 || w.isolate[len(w.isolate)-1] != b.Symbol {
				w.isolate = append(w.isolate, b.Symbol)
			}
		}
		return dropped, false
	case errors.Is(err, barstore.ErrInvalid):
		dropped = batch[0].Symbol
	default:
		return dropped, true
	}
	w.forget(batch)
	return dropped, false
}

// forget 从待写列表删掉一批（已写入或决定放弃）。
func (w *writer) forget(batch []marketdata.Bar) {
	for _, b := range batch {
		delete(w.pending, barKey{b.Symbol, b.Start.Unix()})
	}
}
