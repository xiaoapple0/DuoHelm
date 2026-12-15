package gatewayclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
)

// run 是一个 Client 的常驻循环：反复执行 [Client.session]（建连 → 心跳 → 对账 → 上线 → 失联），会话失败后按指数退避等待再重连，
// 直到 ctx 被取消（[Client.Close] / [Manager.Close]）或网关被移除。locked 的网关根本不会启动本循环（见 [Client.startLoop]），
// 解锁后由 [Manager.Unlock] 启动。
//
// 退避：首次等待 [ManagerConfig.ReconnectInitial]，之后每次失败翻倍、不超过 [ManagerConfig.ReconnectMax]；
// 一次会话到达 online 之后重置为初值。等待用注入的 [Timers]，不靠 sleep。
func (c *Client) run(ctx context.Context) {
	m := c.m
	backoff := m.cfg.ReconnectInitial
	for {
		reached, err := c.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrManagerClosed) || errors.Is(err, ErrClientRemoved) {
			return
		}
		if reached {
			backoff = m.cfg.ReconnectInitial
		}
		m.log.Warn("网关会话结束，将退避重连", "gateway_id", c.GatewayID(), "backoff", backoff, "error", err)
		t := m.timers.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C():
		}
		backoff = nextBackoff(backoff, m.cfg.ReconnectMax)
	}
}

// nextBackoff 返回翻倍后的退避，封顶 limit。比较在翻倍之前做，所以极大的配置值也不会让 int64 溢出成负数（负的退避会让重连变成忙等）。
func nextBackoff(cur, limit time.Duration) time.Duration {
	if cur > limit/2 {
		return limit
	}
	return cur * 2
}

// goOffline 是 Fail-Closed 的唯一出口：conn 仍是当前连接时，先把状态置为 offline（此后 [Client.Conn] 立即拒绝）并发布事件，
// 再关闭连接（取消在途调用）。conn 已不是当前连接（被 Close 或并发操作替换）时只关闭它自己。
func (c *Client) goOffline(conn *grpc.ClientConn, reason string) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
		if c.state != StateLocked {
			c.setStateLocked(StateOffline, reason)
		}
	}
	c.mu.Unlock()
	_ = conn.Close()
}

// promoteOnline 在对账成功后把 reconciling 转为 online。只有连接仍是 conn、状态仍是 reconciling 时才成功：
// 对账期间被 Close、被并发重连或被判定失联的连接绝不能被复活为 online。
func (c *Client) promoteOnline(conn *grpc.ClientConn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn != conn || c.state != StateReconciling {
		return false
	}
	c.setStateLocked(StateOnline, "心跳已建立，状态核对与急停同步完成")
	return true
}

// currentConn 返回当前连接（可能为 nil）。
func (c *Client) currentConn() *grpc.ClientConn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn
}

// syncResult 是一次 SyncSafetyState 的结果。
type syncResult struct {
	resp *gatewayv1.SyncSafetyStateResponse
	err  error
}

// session 执行一次完整的连接会话，返回是否到达过 online 以及结束原因。会话以任何原因结束之前，状态已被置为 offline
// （[Client.goOffline]），其后才等待内部 goroutine 退出，所以失联到拒绝转发之间没有等待。
//
// 流程（心跳与对账共用一个事件循环，使心跳超时在对账期间同样生效）：
//  1. [Client.connect] 建连并确认网关身份，状态为 reconciling（拒绝转发）；
//  2. 建立 Heartbeat 流并立即发出 seq=1 的 Ping；协议要求 SyncSafetyState 必须在心跳流建立之后，所以等到第一条 Pong
//     （证明网关已登记这条流）才发起同步；
//  3. 同步成功（nonce 回显一致、网关确认的 halted 与所发送的一致、isolated 为 false）后才切换到 online；
//  4. online 期间每个心跳间隔发一条 Ping；超过心跳超时没有收到 Pong、流断开、Pong 不合法、Pong 报告网关进入失联保护、
//     任何一次同步失败或未被确认，一律 Fail-Closed。
//  5. 急停状态变化（[Manager.HaltChanged]）或 Pong 回报的 halted 与内核当前不一致时，重新同步。
func (c *Client) session(ctx context.Context) (reachedOnline bool, err error) {
	m := c.m
	select { // 丢弃上一轮遗留的急停通知：本轮对账本来就会读取最新状态
	case <-c.haltCh:
	default:
	}
	if err := c.connect(ctx); err != nil {
		return false, err
	}
	conn := c.currentConn()
	if conn == nil {
		return false, ErrConnectSuperseded
	}
	fail := func(reason string, err error) (bool, error) {
		c.goOffline(conn, reason)
		return reachedOnline, fmt.Errorf("gatewayclient: 网关 %s %s: %w", c.GatewayID(), reason, err)
	}

	sctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait() // 后声明先执行：先 cancel 再等待
	defer cancel()

	cli := gatewayv1.NewGatewayControlServiceClient(conn)
	stream, err := cli.Heartbeat(sctx)
	if err != nil {
		return fail("建立心跳流失败", err)
	}

	pongs := make(chan *gatewayv1.HeartbeatPong)
	pings := make(chan *gatewayv1.HeartbeatPing, 1)
	streamErr := make(chan error, 2) // 收发 goroutine 各至多写一次，容量 2 保证不阻塞
	syncReq := make(chan struct{}, 1)
	syncRes := make(chan syncResult)

	wg.Go(func() { // 接收
		for {
			p, err := stream.Recv()
			if err != nil {
				streamErr <- err
				return
			}
			select {
			case pongs <- p:
			case <-sctx.Done():
				return
			}
		}
	})
	wg.Go(func() { // 发送：与主循环分离，Send 阻塞时心跳超时仍能触发
		for {
			select {
			case p := <-pings:
				if err := stream.Send(p); err != nil {
					streamErr <- err
					return
				}
			case <-sctx.Done():
				return
			}
		}
	})
	wg.Go(func() { // 同步：每次发送瞬间读取最新的急停状态
		for {
			select {
			case <-syncReq:
				resp, err := c.syncOnce(sctx, cli)
				select {
				case syncRes <- syncResult{resp, err}:
				case <-sctx.Done():
					return
				}
			case <-sctx.Done():
				return
			}
		}
	})

	var seq, lastPong uint64
	sendPing := func() {
		seq++
		select {
		case pings <- &gatewayv1.HeartbeatPing{Seq: seq, SentAtNs: m.clock.Now().UnixNano()}:
		default: // 发送 goroutine 还卡在上一条：不排队，心跳超时会兜底
		}
	}
	sendPing()
	tick := m.timers.NewTimer(m.cfg.HeartbeatInterval)
	timeout := m.timers.NewTimer(m.cfg.HeartbeatTimeout)
	defer func() { tick.Stop(); timeout.Stop() }()

	var (
		firstPong, online bool
		syncing, dirty    bool
	)
	requestSync := func() {
		if syncing {
			dirty = true
			return
		}
		syncing = true
		syncReq <- struct{}{} // syncing 为 false 时通道必为空（worker 已取走上一个请求）
	}

	for {
		select {
		case <-ctx.Done():
			c.goOffline(conn, "已关闭")
			return reachedOnline, ctx.Err()

		case <-tick.C():
			sendPing()
			tick = m.timers.NewTimer(m.cfg.HeartbeatInterval)

		case <-timeout.C():
			return fail("心跳超时", fmt.Errorf("%s 内没有收到网关的心跳应答", m.cfg.HeartbeatTimeout))

		case err := <-streamErr:
			return fail("心跳流断开", err)

		case p := <-pongs:
			// 只有应答了已发出的 Ping 且 seq 严格递增的 Pong 才算存活证明：其余是协议违规，状态未知按失联处理。
			if p.GetSeq() == 0 || p.GetSeq() <= lastPong || p.GetSeq() > seq {
				return fail("收到不合法的心跳应答", fmt.Errorf("seq=%d（已应答到 %d，已发出 %d）", p.GetSeq(), lastPong, seq))
			}
			lastPong = p.GetSeq()
			timeout.Stop()
			timeout = m.timers.NewTimer(m.cfg.HeartbeatTimeout)
			if !firstPong {
				firstPong = true
				requestSync()
				continue
			}
			if online {
				st := p.GetState()
				switch {
				case st == nil:
					return fail("心跳应答缺少安全状态", errors.New("state 未设置"))
				case st.GetIsolated():
					return fail("网关进入失联保护", errors.New("心跳应答 isolated=true"))
				case st.GetHalted() != m.halted():
					requestSync()
				}
			}

		case <-c.haltCh:
			if firstPong { // 尚无第一条 Pong 时，随后的初次同步本来就会读取最新状态
				requestSync()
			}

		case r := <-syncRes:
			syncing = false
			if r.err != nil {
				return fail("状态同步失败", r.err)
			}
			// 这次同步确认的 halted 已不是内核当前的急停状态（或同步期间收到过急停通知）：它是过期的确认，
			// 不能据此上线。先补推最新状态，等最新状态被网关确认后才允许 reconciling → online；已 online 时同样补推。
			// syncOnce 已核对网关确认的 halted 与所发送的一致，所以它就是本次发送的值。
			if dirty || r.resp.GetState().GetHalted() != m.halted() {
				dirty = false
				requestSync()
				continue
			}
			if !online {
				if !c.promoteOnline(conn) {
					c.goOffline(conn, "对账期间连接被替换")
					return reachedOnline, ErrConnectSuperseded
				}
				online, reachedOnline = true, true
			}
		}
	}
}

// syncOnce 读取当前急停状态并调用一次 SyncSafetyState，核对响应：reconcile_nonce 原样回显、安全快照存在、
// 网关确认的 halted 与所发送的一致、网关已解除失联保护。任何一项不满足都返回错误（状态未知不等于已对账）。
func (c *Client) syncOnce(ctx context.Context, cli gatewayv1.GatewayControlServiceClient) (*gatewayv1.SyncSafetyStateResponse, error) {
	nonce, err := newNonce()
	if err != nil {
		return nil, err
	}
	halted := c.m.halted()
	cctx, cancel := context.WithTimeout(ctx, c.m.cfg.SyncTimeout)
	defer cancel()
	resp, err := cli.SyncSafetyState(cctx, &gatewayv1.SyncSafetyStateRequest{Halted: halted, ReconcileNonce: nonce})
	if err != nil {
		return nil, err
	}
	st := resp.GetState()
	switch {
	case resp.GetReconcileNonce() != nonce:
		return nil, errors.New("响应的 reconcile_nonce 与请求不一致")
	case st == nil:
		return nil, errors.New("响应缺少安全快照")
	case st.GetHalted() != halted:
		return nil, fmt.Errorf("网关确认的 halted=%t 与发送的 %t 不一致", st.GetHalted(), halted)
	case st.GetIsolated():
		return nil, errors.New("同步后网关仍处于失联保护")
	}
	return resp, nil
}

// newNonce 生成对账随机串（16 字节随机数的 32 位十六进制，不超过协议上限 64 字节）。
func newNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成 reconcile_nonce: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
