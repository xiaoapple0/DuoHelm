package main

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
)

// ---- 场景 6：本地禁止执行 / 频次限额 / 内核 halt ----

func (p *probe) scenario6() error {
	ctx := p.ctx()
	// gwC 上的假内核：直连、同步到“未急停”后转发正常。限额按“滑动 60 秒窗口内放行的调用数”计，所以数着放行次数。
	sess, err := p.kC.openSession(ctx, p.gwC.status0.ListenAddr)
	if err != nil {
		return fmt.Errorf("gwC 建立心跳: %w", err)
	}
	p.addSession(sess)
	if _, err := sess.sync(ctx, false); err != nil {
		return fmt.Errorf("gwC 同步安全状态: %w", err)
	}
	used := 0
	okEcho := func(tag string) error {
		resp, _, err := echoOnce(ctx, sess.echo, tag)
		if err == nil {
			used++
			p.notePID(resp.GetPid())
		}
		return err
	}
	if err := okEcho("p6-gwc-baseline"); err != nil {
		return fmt.Errorf("gwC 基线转发不通: %w", err)
	}
	rejected := func(tag string, want codes.Code) (error, bool) {
		_, _, err := echoOnce(ctx, sess.echo, tag)
		return err, codeOf(err) == want
	}

	// 6.1 本地 disable-execution：拒绝一切调用（FailedPrecondition）；enable-execution 后恢复。
	_, _, c, err := p.gwC.cli("disable-execution")
	if err != nil {
		return err
	}
	rerr, rok := rejected("p6-disabled", codes.FailedPrecondition)
	st, _ := p.gwC.status()
	p.rep.check(6, "6.1", "网关本地 disable-execution 后转发被拒（FailedPrecondition），status 显示已开启并计数", c == 0 && rok && st.State.ExecutionDisabled && st.Rejections.ExecutionDisabled >= 1,
		fmt.Sprintf("cli exit=%d echo err=%s execution_disabled=%v 拒绝计数=%d", c, errText(rerr), st.State.ExecutionDisabled, st.Rejections.ExecutionDisabled))
	_, _, c, err = p.gwC.cli("enable-execution")
	if err != nil {
		return err
	}
	eerr := okEcho("p6-enabled")
	p.rep.check(6, "6.2", "enable-execution 后转发恢复", c == 0 && eerr == nil, fmt.Sprintf("cli exit=%d echo err=%s", c, errText(eerr)))

	// 6.3 内核 halt（经 SyncSafetyState 下发）：网关拒绝转发（FailedPrecondition）；解除后恢复。
	r, serr := sess.sync(ctx, true)
	herr, hok := rejected("p6-halted", codes.FailedPrecondition)
	st, _ = p.gwC.status()
	p.rep.check(6, "6.3", "内核急停同步到网关后转发被拒（FailedPrecondition）", serr == nil && r.GetState().GetHalted() && hok && st.State.Halted,
		fmt.Sprintf("sync err=%s echo err=%s gateway halted=%v", errText(serr), errText(herr), st.State.Halted))
	_, serr = sess.sync(ctx, false)
	eerr = okEcho("p6-resumed")
	p.rep.check(6, "6.4", "内核解除急停同步后转发恢复", serr == nil && eerr == nil, fmt.Sprintf("sync err=%s echo err=%s", errText(serr), errText(eerr)))

	// 6.5 真实 duohelm halt / resume 阻断与恢复 gwA（真实链路上的急停同步；网关保持在线）。
	_, stderr, c, err := p.kernel.cli("halt", "--reason", "p6 场景6 急停")
	if err != nil {
		return err
	}
	_, ok, last := waitFor(failClosedLimit, func() (bool, string, error) {
		s, err := p.gwA.status()
		g, gerr := p.kernel.onlyGateway()
		if err != nil || gerr != nil {
			return false, "", fmt.Errorf("%v %v", err, gerr)
		}
		return s.State.Halted && !s.State.Isolated && g.State == "GATEWAY_STATE_ONLINE", fmt.Sprintf("halted=%v isolated=%v kernel=%s", s.State.Halted, s.State.Isolated, g.State), nil
	})
	p.rep.check(6, "6.5", "真实 duohelm halt 同步到 gwA：网关进入急停态（拒绝转发）且连接保持在线", c == 0 && ok, fmt.Sprintf("halt exit=%d %s %s", c, errText(fmt.Errorf("%s", stderr)), last))
	_, _, c, err = p.kernel.cli("resume", "--yes")
	if err != nil {
		return err
	}
	_, ok, last = waitFor(failClosedLimit, func() (bool, string, error) {
		s, err := p.gwA.status()
		return err == nil && !s.State.Halted && !s.State.Isolated, fmt.Sprintf("halted=%v isolated=%v", s.State.Halted, s.State.Isolated), err
	})
	p.rep.check(6, "6.6", "真实 duohelm resume 后 gwA 解除急停", c == 0 && ok, fmt.Sprintf("resume exit=%d %s", c, last))

	// 6.7 兜底频次限额：把每分钟上限调到“已放行次数 + 3”，随后第 4 次起被拒（PermissionDenied）。
	limit := used + 3
	_, _, c, err = p.gwC.cli("guard", "--max-per-minute", fmt.Sprint(limit))
	if err != nil {
		return err
	}
	var passed int
	for i := range 3 {
		if okEcho(fmt.Sprintf("p6-limit-ok-%d", i)) == nil {
			passed++
		}
	}
	e4, ok4 := rejected("p6-limit-4", codes.PermissionDenied)
	e5, ok5 := rejected("p6-limit-5", codes.PermissionDenied)
	st, _ = p.gwC.status()
	p.rep.check(6, "6.7", fmt.Sprintf("guard --max-per-minute %d 后额度内 3 次放行，超出的调用被拒（PermissionDenied）并计数", limit),
		c == 0 && passed == 3 && ok4 && ok5 && st.Rejections.RateLimited >= 2,
		fmt.Sprintf("cli exit=%d 放行=%d 第4次=%s 第5次=%s rate_limited=%d", c, passed, errText(e4), errText(e5), st.Rejections.RateLimited))
	return nil
}

// ---- 场景 7：结束时无残留进程 ----

func (p *probe) scenario7() error {
	p.teardownSessions()

	// 停机前再记一次进程树（网关拉起的插件进程可能在运行中重启过），并把 sim-echo 上报的 pid 也记下来。
	for _, g := range []*gateway{p.gwA, p.gwB, p.gwC} {
		if !g.proc.exited() {
			if _, err := p.trackTree(g.name, g.proc.pid()); err != nil {
				return err
			}
		}
	}
	if all, err := takeSnapshot(); err == nil {
		for _, pid := range sortedKeys(p.simPIDs) {
			for _, pi := range all {
				if int64(pi.PID) == pid {
					p.track(pi)
				}
			}
		}
	} else {
		return err
	}
	p.mu.Lock()
	tracked := append([]procInfo(nil), p.tracked...)
	p.mu.Unlock()
	sim := 0
	for _, t := range tracked {
		if strings.Contains(t.Cmd, "duohelm_sim_echo") {
			sim++
		}
	}
	p.rep.check(7, "7.1", "停机前确实观察到了 duohelm、三个 duohelm-gateway 与它们托管的 sim-echo 进程（防止“什么都没测到”）",
		sim >= 3 && len(tracked) >= 7 && len(p.simPIDs) > 0,
		fmt.Sprintf("记录进程 %d 个（其中 sim-echo 命令行 %d 个）；sim-echo 上报 pid %v", len(tracked), sim, sortedKeys(p.simPIDs)))

	// 有序停机：POSIX 用 SIGTERM；Windows 只能强杀，插件进程树靠网关的 Job 对象回收。
	graceful := map[string]bool{}
	var stopErrs []string
	for _, pr := range []*proc{p.kernel.proc, p.gwA.proc, p.gwB.proc, p.gwC.proc} {
		g, err := pr.stop(gracefulStopLimit)
		graceful[pr.name] = g
		if err != nil {
			stopErrs = append(stopErrs, err.Error())
		}
	}
	if runtime.GOOS == "windows" {
		p.rep.info(7, "7.2", "Windows 没有可发给控制台进程的优雅信号，探针直接强杀 duohelm / duohelm-gateway", fmt.Sprintf("stop 错误=%v", stopErrs))
	} else {
		all := len(stopErrs) == 0
		for _, g := range graceful {
			all = all && g
		}
		p.rep.check(7, "7.2", "收到 SIGTERM 后 duohelm 与三个 duohelm-gateway 都在 15s 内有序退出（不需要强杀）", all, fmt.Sprintf("有序退出=%v stop 错误=%v", graceful, stopErrs))
	}

	// 7.3 全部记录过的进程都消失（pid 与命令行都相同才算同一个进程）。
	var left []procInfo
	el, ok, last := waitFor(30*time.Second, func() (bool, string, error) {
		now, err := takeSnapshot()
		if err != nil {
			return false, "", err
		}
		left = survivors(tracked, now)
		return len(left) == 0, "残留: " + describe(left), nil
	})
	p.rep.check(7, "7.3", "停机后 duohelm、duohelm-gateway 与全部 sim-echo 进程都已退出", ok, fmt.Sprintf("%s 内：%s", ms(el), last))
	return nil
}
