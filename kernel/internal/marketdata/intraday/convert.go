package intraday

import (
	"errors"
	"fmt"
	"time"

	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata"
)

// toSnapshot 把契约快照转换为内核类型并校验。显式给出的价格与来源时刻必须大于 0：内核类型用 0 表示“没有”，
// 放过显式的 0 会把坏数据当成“当天还没有成交”。
func toSnapshot(sym marketdata.Symbol, m *realtimev1.Snapshot) (marketdata.Snapshot, error) {
	s := marketdata.Snapshot{Symbol: sym, Volume: m.GetVolume()}
	if m.GetReceivedAtNs() <= 0 {
		return s, errors.New("intraday: 快照缺收到时刻")
	}
	s.ReceivedAt = time.Unix(0, m.GetReceivedAtNs()).In(beijing)
	if m.SourceTimeNs != nil {
		if m.GetSourceTimeNs() <= 0 {
			return s, errors.New("intraday: 快照的来源时刻不合法")
		}
		s.SourceTime = time.Unix(0, m.GetSourceTimeNs()).In(beijing)
	}
	for _, p := range []struct {
		from *int64
		to   *marketdata.Price
	}{{m.LastPriceE4, &s.LastPrice}, {m.OpenPriceE4, &s.OpenPrice}, {m.PrevCloseE4, &s.PrevClose}} {
		if p.from == nil {
			continue
		}
		if *p.from <= 0 {
			return s, errors.New("intraday: 快照给出的价格必须大于 0")
		}
		*p.to = marketdata.Price(*p.from)
	}
	var err error
	if s.Bids, err = toLevels(m.GetBids()); err != nil {
		return s, err
	}
	if s.Asks, err = toLevels(m.GetAsks()); err != nil {
		return s, err
	}
	if err := s.Validate(); err != nil {
		return s, fmt.Errorf("intraday: %w", err)
	}
	return s, nil
}

func toLevels(in []*realtimev1.Level) ([]marketdata.Level, error) {
	var out []marketdata.Level
	for _, l := range in {
		if l == nil {
			return nil, errors.New("intraday: 快照含空档位")
		}
		out = append(out, marketdata.Level{Price: marketdata.Price(l.GetPriceE4()), Volume: l.GetVolume()})
	}
	return out, nil
}

// ConnectionStatus 是一个来源连接的状态摘要。
type ConnectionStatus struct {
	ID       int32
	State    realtimev1.ConnectionState
	Detail   string
	Assigned int // 分配给它的代码数
	Live     int // 已生效的代码数
}

// sourceStatus 是一份连接状态解读后的结果。live 与 assigned 把代码映射到连接编号。
type sourceStatus struct {
	connections []ConnectionStatus
	assigned    map[string]int32
	live        map[string]int32
}

// readStatus 解读一份状态。只有 CONNECTED 且 live_symbols 是 assigned_symbols 子集的连接，其代码才算生效；
// 状态未指定或名单不合约定时按未生效处理。
func readStatus(m *realtimev1.SourceStatus) sourceStatus {
	out := sourceStatus{assigned: map[string]int32{}, live: map[string]int32{}}
	for _, c := range m.GetConnections() {
		assigned := map[string]bool{}
		for _, s := range c.GetAssignedSymbols() {
			assigned[s] = true
			out.assigned[s] = c.GetId()
		}
		var live []string
		if c.GetState() == realtimev1.ConnectionState_CONNECTION_STATE_CONNECTED {
			live = c.GetLiveSymbols()
			for _, s := range live {
				if !assigned[s] {
					live = nil
					break
				}
			}
		}
		seen := map[string]bool{}
		for _, s := range live {
			seen[s] = true
			out.live[s] = c.GetId()
		}
		out.connections = append(out.connections, ConnectionStatus{
			ID: c.GetId(), State: c.GetState(), Detail: c.GetDetail(), Assigned: len(assigned), Live: len(seen),
		})
	}
	return out
}
