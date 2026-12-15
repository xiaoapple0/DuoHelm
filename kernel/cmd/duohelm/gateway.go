package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/gatewayclient"
	"github.com/xiaoapple0/duohelm/kernel/internal/halt"
)

// 本文件是跨机网关装配（Issue #85 G3b-1）：把 gatewayclient.Manager 接成 api.GatewayController，
// 并把全局急停的状态变化转给 Manager（急停 / 解除时向网关下发 SyncSafetyState）。

// gatewayAdapter 把 gatewayclient.Manager 接成 [api.GatewayController]。
type gatewayAdapter struct {
	mgr *gatewayclient.Manager
	log *slog.Logger
}

func toGatewayInfo(p gatewayclient.Peer, st gatewayclient.State) api.GatewayInfo {
	return api.GatewayInfo{
		GatewayID: p.GatewayID, Name: p.Name, Addr: p.Addr, ServerFingerprint: p.ServerFingerprint,
		State: api.GatewayState(st), Enabled: p.Enabled, PairedAtNs: p.PairedAtNs,
	}
}

// stateOf 返回网关当前的连接状态：没有 Client（未启用的网关不连接）一律是 offline。
func (a *gatewayAdapter) stateOf(p gatewayclient.Peer) gatewayclient.State {
	if !p.Enabled {
		return gatewayclient.StateOffline
	}
	if c, ok := a.mgr.Client(p.GatewayID); ok {
		return c.State()
	}
	return gatewayclient.StateOffline
}

// ListGateways 实现 [api.GatewayController]。读不到网关列表（含行不合法）返回错误，不当作“没有网关”。
func (a *gatewayAdapter) ListGateways(ctx context.Context) ([]api.GatewayInfo, error) {
	peers, err := a.mgr.Peers().ListPeers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.GatewayInfo, 0, len(peers))
	for _, p := range peers {
		out = append(out, toGatewayInfo(p, a.stateOf(p)))
	}
	return out, nil
}

// PairGateway 实现 [api.GatewayController]：配对并持久化，成功后启动常驻连接。
// 配对的审计（gateway.pair）由 gatewayclient 在持久化的同一事务里写，actor 必须是它固定的 [gatewayclient.PairActor]。
func (a *gatewayAdapter) PairGateway(ctx context.Context, actor string, req api.GatewayPairRequest) (api.GatewayPairResult, error) {
	if actor != gatewayclient.PairActor {
		// 网关客户端把配对审计的 actor 固定为 user：调用方给出别的 actor 就无法如实记账，拒绝而不是悄悄改记。
		return api.GatewayPairResult{}, fmt.Errorf("网关配对只支持 actor %q", gatewayclient.PairActor)
	}
	res, err := a.mgr.Pair(ctx, req.Name, req.Addr, req.PairingCode.Reveal(), req.ServerFingerprint)
	if err != nil {
		return api.GatewayPairResult{}, mapPairErr(err)
	}
	// 配对已持久化：之后的连接启动不受客户端取消影响；启动失败不让配对结果丢失（下次 daemon 启动或下一次 Start 会补上）。
	if err := a.mgr.Start(context.WithoutCancel(ctx)); err != nil {
		a.log.Warn("网关已配对，但启动连接失败，下次启动 daemon 时会重试", "gateway_id", res.Peer.GatewayID, "error", err)
	}
	return api.GatewayPairResult{Gateway: toGatewayInfo(res.Peer, a.stateOf(res.Peer)), Warnings: res.Warnings}, nil
}

// mapPairErr 把 gatewayclient.Pair 的错误映射为 api 的哨兵（原错误保留在链上，文本会作为说明返回，配对码由 api 层再抹一遍）。
// Pair 只有 [gatewayclient.ErrPairingPersist] 是“网关已接受但内核没存下”；其余任何错误发生时都没有持久化。
func mapPairErr(err error) error {
	switch {
	case errors.Is(err, gatewayclient.ErrSecretsUnavailable):
		return fmt.Errorf("%w: %w", api.ErrGatewaySecretsUnavailable, err)
	case errors.Is(err, gatewayclient.ErrInvalid):
		return fmt.Errorf("%w: %w", api.ErrInvalidArgument, err)
	case errors.Is(err, gatewayclient.ErrPairingPersist):
		return fmt.Errorf("%w: %w", api.ErrGatewayPairPersist, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return fmt.Errorf("%w: %w", api.ErrGatewayPairFailed, err)
}

// UnpairGateway 实现 [api.GatewayController]：先删配对记录（同一事务写 gateway.unpair 审计，actor 取自 api），
// 再让 Manager 重新对账 Client 列表，被删除的网关连接随即关闭。
func (a *gatewayAdapter) UnpairGateway(ctx context.Context, actor, gatewayID string) error {
	delErr := a.mgr.Peers().DeletePeer(ctx, actor, gatewayID)
	if delErr != nil && !errors.Is(delErr, gatewayclient.ErrKeyCleanup) {
		return mapUnpairErr(delErr)
	}
	// 记录已删除（含“私钥条目清理失败”）：必须让连接随之关闭，不受客户端取消影响。
	if err := a.mgr.Start(context.WithoutCancel(ctx)); err != nil {
		a.log.Error("网关已解除配对，但同步连接状态失败，旧连接可能仍在", "gateway_id", gatewayID, "error", err)
		return fmt.Errorf("网关已解除配对，但断开连接失败: %w", err)
	}
	return mapUnpairErr(delErr)
}

func mapUnpairErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, gatewayclient.ErrPeerNotFound):
		return fmt.Errorf("%w: %w", api.ErrNotFound, err)
	case errors.Is(err, gatewayclient.ErrInvalid):
		return fmt.Errorf("%w: %w", api.ErrInvalidArgument, err)
	case errors.Is(err, gatewayclient.ErrSecretsUnavailable):
		return fmt.Errorf("%w: %w", api.ErrGatewaySecretsUnavailable, err)
	case errors.Is(err, gatewayclient.ErrKeyCleanup):
		return fmt.Errorf("%w: %w", api.ErrGatewayKeyCleanup, err)
	}
	return err
}

// haltForwarder 订阅全局急停事件，每收到一条就通知 Manager 重新读取急停状态并向在线网关推送 SyncSafetyState。
// 事件总线至多一次、缓冲区满会丢弃：Manager 每次推送都重读 HaltState（通知被合并也不会推旧值），
// 万一事件被丢，会话在下一次心跳的 Pong 里发现网关回报的 halted 与内核不一致时同样重新同步（见 gatewayclient 包注释），最长一个心跳间隔。
type haltForwarder struct {
	sub  *eventbus.Subscription
	done chan struct{}
	once sync.Once
}

// haltForwardBuffer 是急停事件订阅的缓冲区容量：急停与解除都很少发生，64 足够。
const haltForwardBuffer = 64

func startHaltForwarder(bus *eventbus.Bus, mgr *gatewayclient.Manager) *haltForwarder {
	f := &haltForwarder{sub: bus.Subscribe(halt.TopicHalt, haltForwardBuffer), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		for range f.sub.C() {
			mgr.HaltChanged()
		}
	}()
	return f
}

// close 取消订阅并等转发协程退出，可重复调用。
func (f *haltForwarder) close() {
	f.once.Do(f.sub.Close)
	<-f.done
}
