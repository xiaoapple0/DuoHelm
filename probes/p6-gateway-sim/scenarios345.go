package main

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
)

const (
	unaryRounds  = 8
	streamRounds = 5
	backlogCalls = 6
)

// notePID 记录 sim-echo 上报的 pid（场景 7 据此核对插件进程已退出）。
func (p *probe) notePID(pid int64) {
	if pid <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.simPIDs == nil {
		p.simPIDs = map[int64]bool{}
	}
	p.simPIDs[pid] = true
}

// echoRounds 连发 n 次一元 Echo，返回各次耗时；任何一次失败、回显不符或没有 pid 都返回错误。
func (p *probe) echoRounds(c echov1.EchoServiceClient, prefix string, n int) ([]time.Duration, error) {
	var rtts []time.Duration
	for i := range n {
		msg := fmt.Sprintf("%s-%d", prefix, i)
		resp, d, err := echoOnce(p.ctx(), c, msg)
		if err != nil {
			return rtts, fmt.Errorf("第 %d 次: %w", i, err)
		}
		if resp.GetMessage() != msg || resp.GetPid() <= 0 {
			return rtts, fmt.Errorf("第 %d 次回显异常: message=%q pid=%d", i, resp.GetMessage(), resp.GetPid())
		}
		p.notePID(resp.GetPid())
		rtts = append(rtts, d)
	}
	return rtts, nil
}

// ---- 场景 3：经网关调用 sim-echo ----

func (p *probe) scenario3() error {
	ctx := p.ctx()
	sess, err := p.kB.openSession(ctx, p.proxyB.Addr())
	if err != nil {
		return fmt.Errorf("经代理建立心跳: %w", err)
	}
	p.addSession(sess)
	p.sessB = sess
	resp, err := sess.sync(ctx, false)
	if err != nil {
		return fmt.Errorf("经代理同步安全状态: %w", err)
	}
	p.rep.check(3, "3.1", "经 50ms 代理建立心跳并同步安全状态后，网关解除失联保护",
		!resp.GetState().GetIsolated() && !resp.GetState().GetHalted() && !resp.GetState().GetExecutionDisabled(),
		fmt.Sprintf("isolated=%v halted=%v execution_disabled=%v 托管插件数=%d", resp.GetState().GetIsolated(), resp.GetState().GetHalted(), resp.GetState().GetExecutionDisabled(), len(resp.GetPlugins())))

	// 一元 Echo：先各预热一次（排除首次握手与 Python 冷路径），再各测 unaryRounds 次。
	if _, _, err := echoOnce(ctx, sess.echo, "warm-proxy"); err != nil {
		return fmt.Errorf("预热: %w", err)
	}
	proxied, perr := p.echoRounds(sess.echo, "p6-unary", unaryRounds)

	direct, err := p.kB.dial(p.gwB.status0.ListenAddr)
	if err != nil {
		return err
	}
	defer func() { _ = direct.Close() }()
	dc := echov1.NewEchoServiceClient(direct)
	if _, _, err := echoOnce(ctx, dc, "warm-direct"); err != nil {
		return fmt.Errorf("直连预热: %w", err)
	}
	base, derr := p.echoRounds(dc, "p6-direct", unaryRounds)

	p.rep.check(3, "3.2", fmt.Sprintf("一元 Echo 经网关到真实 sim-echo ×%d 全部成功（回显一致、pid 有效）", unaryRounds), perr == nil && derr == nil,
		fmt.Sprintf("经代理 err=%s 直连 err=%s", errText(perr), errText(derr)))
	mp, md := median(proxied), median(base)
	p.rep.info(3, "3.3", "一元 Echo 往返时延中位数", fmt.Sprintf("经 %s 代理 %s；直连基线 %s；差值 %s", p.cfg.latency, ms(mp), ms(md), ms(mp-md)))
	p.rep.check(3, "3.4", fmt.Sprintf("模拟延迟确实作用在路径上：代理中位数比直连至少多 %s 的 80%%", p.cfg.latency),
		perr == nil && derr == nil && mp-md >= p.cfg.latency*8/10 && mp < 5*time.Second,
		fmt.Sprintf("差值 %s（需 ≥ %s），代理中位数 %s（需 < 5s）", ms(mp-md), ms(p.cfg.latency*8/10), ms(mp)))

	// 双向流 Echo。
	msgs := make([]string, streamRounds)
	for i := range msgs {
		msgs[i] = fmt.Sprintf("p6-stream-%d", i)
	}
	rtts, pid, serr := echoStreamRounds(ctx, sess.echo, msgs)
	p.notePID(pid)
	ms2 := median(rtts)
	p.rep.check(3, "3.5", fmt.Sprintf("双向流 EchoStream ×%d 条经网关往返成功并正常关闭", streamRounds), serr == nil && len(rtts) == streamRounds && pid > 0,
		fmt.Sprintf("err=%s 条数=%d pid=%d", errText(serr), len(rtts), pid))
	p.rep.check(3, "3.6", "双向流每条消息的往返时延含模拟延迟", serr == nil && ms2 >= p.cfg.latency*8/10,
		fmt.Sprintf("中位数 %s（需 ≥ %s），最大 %s", ms(ms2), ms(p.cfg.latency*8/10), ms(maxDur(rtts))))
	return nil
}

func maxDur(ds []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range ds {
		m = max(m, d)
	}
	return m
}

// ---- 场景 4：模拟网络彻底断开 ----

// timed 是一次“限时内达成某个条件”的观察结果。
type timed struct {
	elapsed time.Duration
	ok      bool
	detail  string
}

func (p *probe) scenario4() error {
	ctx := p.ctx()
	// 断网前基线：两条链路都在线、转发正常。
	if _, err := p.echoRounds(p.sessB.echo, "p6-pre-cut", 1); err != nil {
		return fmt.Errorf("断网前经 gwB 转发不通: %w", err)
	}
	if g, err := p.kernel.onlyGateway(); err != nil || g.State != "GATEWAY_STATE_ONLINE" {
		return fmt.Errorf("断网前真实内核没有 online: %v %+v", err, g)
	}

	t0 := time.Now()
	p.proxyA.Cut()
	p.proxyB.Cut()

	var wg sync.WaitGroup
	var kernelOffline, gwAIsolated, kernelLost, gwBIsolated timed
	wg.Add(4)
	go func() {
		defer wg.Done()
		kernelOffline = p.until(t0, func() (bool, string, error) {
			g, err := p.kernel.onlyGateway()
			return err == nil && g.State == "GATEWAY_STATE_OFFLINE", fmt.Sprintf("内核报告 %s", g.State), err
		})
	}()
	go func() {
		defer wg.Done()
		gwAIsolated = p.until(t0, func() (bool, string, error) {
			s, err := p.gwA.status()
			return err == nil && s.State.Isolated, fmt.Sprintf("gwA isolated=%v", s.State.Isolated), err
		})
	}()
	go func() {
		defer wg.Done()
		select {
		case <-p.sessB.lost():
			kernelLost = timed{time.Since(t0), time.Since(t0) <= failClosedLimit, "心跳流断开: " + errText(p.sessB.lostReason())}
		case <-time.After(failClosedLimit):
			kernelLost = timed{failClosedLimit, false, "15s 内心跳流没有断开"}
		}
	}()
	go func() {
		defer wg.Done()
		gwBIsolated = p.until(t0, func() (bool, string, error) {
			s, err := p.gwB.status()
			return err == nil && s.State.Isolated, fmt.Sprintf("gwB isolated=%v", s.State.Isolated), err
		})
	}()
	wg.Wait()

	p.rep.check(4, "4.1", "真实 duohelm 在断网后 15s 内进入离线 Fail-Closed（gateway list = offline）", kernelOffline.ok,
		fmt.Sprintf("%s 后观察到：%s", ms(kernelOffline.elapsed), kernelOffline.detail))
	p.rep.check(4, "4.2", "真实 duohelm-gateway 在断网后 15s 内进入失联保护（isolated=true）", gwAIsolated.ok,
		fmt.Sprintf("%s 后观察到：%s", ms(gwAIsolated.elapsed), gwAIsolated.detail))
	p.rep.check(4, "4.3", "假内核在断网后 15s 内发现心跳流断开并停止派发", kernelLost.ok,
		fmt.Sprintf("%s 后：%s", ms(kernelLost.elapsed), kernelLost.detail))
	p.rep.check(4, "4.4", "gwB 在断网后 15s 内进入失联保护（isolated=true）", gwBIsolated.ok,
		fmt.Sprintf("%s 后观察到：%s", ms(gwBIsolated.elapsed), gwBIsolated.detail))

	// 4.5 / 4.6 失联保护生效后到达的新请求：假内核绕过代理直连 gwB（等价于“网络通了但对账未完成”），全部被拒。
	before, err := p.gwB.status()
	if err != nil {
		return err
	}
	direct, err := p.kB.dial(p.gwB.status0.ListenAddr)
	if err != nil {
		return err
	}
	defer func() { _ = direct.Close() }()
	dc := echov1.NewEchoServiceClient(direct)
	const fresh = 5
	var bad []string
	for i := range fresh {
		resp, _, err := echoOnce(ctx, dc, fmt.Sprintf("p6-isolated-%d", i))
		if codeOf(err) != codes.Unavailable {
			bad = append(bad, fmt.Sprintf("#%d code=%v resp=%v err=%s", i, codeOf(err), resp != nil, errText(err)))
		}
	}
	p.rep.check(4, "4.5", fmt.Sprintf("失联保护期间到达 gwB 的 %d 个新 Echo 请求全部被拒（Unavailable）", fresh), len(bad) == 0, fmt.Sprintf("异常: %v", bad))
	after, err := p.gwB.status()
	if err != nil {
		return err
	}
	p.rep.check(4, "4.6", "网关侧拒收计数 rejections.isolated 随之增加", uint64(after.Rejections.Isolated) >= uint64(before.Rejections.Isolated)+fresh,
		fmt.Sprintf("%d → %d（至少 +%d）", before.Rejections.Isolated, after.Rejections.Isolated, fresh))

	// 4.7 积压请求：断网期间在原（经代理的）连接上带 WaitForReady 排队发出，不会失败，也不可能送达；
	// 它们在网络恢复、连接重建的瞬间一起到达网关——此时假内核还没有重新建立心跳与对账。结果在场景 5 恢复网络后收集。
	p.outage = outageState{backlog: make(chan backlogResult, backlogCalls), nBacklog: backlogCalls, before: after}
	for i := range backlogCalls {
		go func() {
			cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			_, err := p.sessB.echo.Echo(cctx, &echov1.EchoRequest{Message: fmt.Sprintf("p6-backlog-%d", i)}, grpc.WaitForReady(true))
			p.outage.backlog <- backlogResult{err: err}
		}()
	}
	time.Sleep(1500 * time.Millisecond)
	queued := len(p.outage.backlog) == 0
	p.rep.check(4, "4.7", fmt.Sprintf("断网期间注入的 %d 个积压请求被排队，没有一个送达或返回", backlogCalls), queued,
		fmt.Sprintf("1.5s 后已返回的积压请求数 = %d", len(p.outage.backlog)))
	return nil
}

// until 在 failClosedLimit 内轮询 cond，返回从 t0 起算的耗时。
func (p *probe) until(t0 time.Time, cond func() (bool, string, error)) timed {
	_, ok, last := waitFor(failClosedLimit, cond)
	el := time.Since(t0)
	return timed{elapsed: el, ok: ok && el <= failClosedLimit+time.Second, detail: last}
}

// ---- 场景 5：恢复网络 ----

func (p *probe) scenario5() error {
	ctx := p.ctx()
	// 断网期间在内核上下发急停：恢复后必须随对账同步到网关。
	_, stderr, c, err := p.kernel.cli("halt", "--reason", "p6 断网期间急停")
	if err != nil {
		return err
	}
	p.rep.check(5, "5.1", "断网期间在真实内核上急停（duohelm halt）成功", c == 0, fmt.Sprintf("exit=%d %s", c, errText(fmt.Errorf("%s", stderr))))

	tRestore := time.Now()
	p.proxyA.Restore()
	p.proxyB.Restore()

	// 4.8 积压请求到达时 gwB 仍在失联保护：全部被网关拒收。
	var results []backlogResult
	deadline := time.After(70 * time.Second)
collect:
	for len(results) < p.outage.nBacklog {
		select {
		case r := <-p.outage.backlog:
			results = append(results, r)
		case <-deadline:
			break collect
		}
	}
	var bad []string
	for i, r := range results {
		if codeOf(r.err) != codes.Unavailable {
			bad = append(bad, fmt.Sprintf("#%d code=%v err=%s", i, codeOf(r.err), errText(r.err)))
		}
	}
	after, serr := p.gwB.status()
	p.rep.check(4, "4.8", fmt.Sprintf("恢复网络后 %d 个积压请求到达 gwB 时被失联保护拒收（Unavailable，rejections.isolated 增加）", backlogCalls),
		len(results) == p.outage.nBacklog && len(bad) == 0 && serr == nil &&
			uint64(after.Rejections.Isolated) >= uint64(p.outage.before.Rejections.Isolated)+uint64(p.outage.nBacklog),
		fmt.Sprintf("收到 %d/%d 个结果，异常 %v，rejections.isolated %d → %d", len(results), p.outage.nBacklog, bad,
			p.outage.before.Rejections.Isolated, after.Rejections.Isolated))

	// 5.2 真实链路：内核自动 mTLS 重连、对账；断网期间的急停随之下发，失联保护解除。
	el, ok, last := waitFor(reconnectLimit, func() (bool, string, error) {
		g, err := p.kernel.onlyGateway()
		if err != nil {
			return false, "", err
		}
		s, err := p.gwA.status()
		if err != nil {
			return false, "", err
		}
		return g.State == "GATEWAY_STATE_ONLINE" && !s.State.Isolated && s.State.Halted,
			fmt.Sprintf("kernel=%s gateway isolated=%v halted=%v", g.State, s.State.Isolated, s.State.Halted), nil
	})
	p.rep.check(5, "5.2", "真实 duohelm 自动重连并对账：内核 online、gwA 失联保护已解除且收到断网期间的急停（halted=true）", ok,
		fmt.Sprintf("恢复网络后 %s：%s", ms(time.Since(tRestore)), last))
	_ = el

	// 5.3 解除急停同步到网关。
	_, stderr, c, err = p.kernel.cli("resume", "--yes")
	if err != nil {
		return err
	}
	_, ok, last = waitFor(failClosedLimit, func() (bool, string, error) {
		s, err := p.gwA.status()
		return err == nil && !s.State.Halted && !s.State.Isolated, fmt.Sprintf("halted=%v isolated=%v", s.State.Halted, s.State.Isolated), err
	})
	p.rep.check(5, "5.3", "duohelm resume 后急停解除同步到 gwA（halted=false）", c == 0 && ok, fmt.Sprintf("resume exit=%d %s %s", c, errText(fmt.Errorf("%s", stderr)), last))

	// 5.4 / 5.5 假内核：重建心跳后、对账前网关仍拒绝转发；对账后恢复。
	p.sessB.close()
	sess, err := p.kB.openSession(ctx, p.proxyB.Addr())
	if err != nil {
		return fmt.Errorf("恢复后重建心跳: %w", err)
	}
	p.addSession(sess)
	p.sessB = sess
	_, _, eerr := echoOnce(ctx, sess.echo, "p6-before-sync")
	p.rep.check(5, "5.4", "恢复后仅重建心跳、尚未对账时，网关仍拒绝转发（Unavailable）", codeOf(eerr) == codes.Unavailable, "err="+errText(eerr))
	resp, err := sess.sync(ctx, false)
	if err != nil {
		return fmt.Errorf("恢复后同步安全状态: %w", err)
	}
	rtts, rerr := p.echoRounds(sess.echo, "p6-recovered", 3)
	p.rep.check(5, "5.5", "对账完成后失联保护解除，经网关的转发恢复", !resp.GetState().GetIsolated() && rerr == nil && len(rtts) == 3,
		fmt.Sprintf("isolated=%v echo err=%s", resp.GetState().GetIsolated(), errText(rerr)))
	return nil
}

// sortedKeys 返回 map 的键（升序），用于稳定输出。
func sortedKeys(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
