package proxy

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

var (
	errClosed       = errors.New("proxy: 代理已关闭")
	errNoEnsure     = errors.New("proxy: 没有配置恢复内核的方法")
	errNotEligible  = errors.New("proxy: 当前不允许自动恢复")
	errRecoverThrot = errors.New("proxy: 距上一次恢复尝试不足最小间隔")
)

// flight 是一次进行中的恢复。err 在 done 关闭之前写入，之后只读。
type flight struct {
	done chan struct{}
	err  error
}

func (f *flight) wait(ctx context.Context) error {
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// snapshot 返回当前目标与代际。
func (p *Proxy) snapshot() (apistate.State, uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur.state, p.gen, p.cur.ok
}

// scrub 把日志文本里出现的当前 Token 替换成占位符：底层错误文本理论上不含 Token（daemonctl 的契约），这里是纵深防御。
func (p *Proxy) scrub(s string) string {
	p.mu.Lock()
	tok := p.cur.state.Token
	p.mu.Unlock()
	if tok == "" {
		return s
	}
	return strings.ReplaceAll(s, tok, apistate.RedactedToken)
}

// autoRecover 判断当前是否允许自动恢复：有恢复方法、当前内核由本外壳拉起、且没有收到用户停机意图。
func (p *Proxy) autoRecover() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.eligibleLocked()
}

func (p *Proxy) eligibleLocked() bool {
	return p.ensure != nil && !p.closed && p.cur.ok && p.cur.owned && !p.userStopped
}

// sameKernel 判断两份状态是否描述同一个内核进程（PID 与启动时刻都相同）。
func sameKernel(a, b apistate.State) bool {
	return a.PID == b.PID && a.StartedAtNs == b.StartedAtNs
}

// setTargetLocked 更换目标并让代际加一。
func (p *Proxy) setTargetLocked(st apistate.State, owned bool) {
	p.cur = target{ok: true, state: st, owned: owned}
	p.gen++
}

// closeIdle 关闭到旧目标的空闲连接，避免之后复用到已死内核的连接。
func (p *Proxy) closeIdle() {
	if c, ok := p.rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// recoverFrom 是请求失败后的自动恢复入口。observed 是失败的请求发出时看到的目标代际。
// 返回 nil 表示目标已经（被本次或别的请求的恢复）更换，请求可以重试；否则请求应当失败。
func (p *Proxy) recoverFrom(ctx context.Context, observed uint64) error {
	p.mu.Lock()
	switch {
	case p.gen != observed:
		// 目标已被更换（别的请求完成了恢复，或 401 / 403 刷新了目标）：不再拉起，直接重试。
		p.mu.Unlock()
		return nil
	case p.flight != nil:
		f := p.flight
		p.mu.Unlock()
		return p.waitFlight(ctx, f)
	case !p.eligibleLocked():
		p.mu.Unlock()
		return errNotEligible
	case p.attempted && p.clock.Now().Sub(p.lastEnd) < p.minInterval:
		err := p.lastErr
		p.mu.Unlock()
		if err == nil {
			err = errRecoverThrot
		}
		return err
	}
	f, err := p.startFlightLocked()
	p.mu.Unlock()
	if err != nil {
		return err
	}
	return p.waitFlight(ctx, f)
}

func (p *Proxy) waitFlight(ctx context.Context, f *flight) error {
	if p.onWait != nil {
		p.onWait()
	}
	return f.wait(ctx)
}

// Ensure 是用户显式要求“启动内核”（状态栏的“启动”按钮）：不受“是否本外壳拉起”“用户停机意图”与最小间隔限制，
// 调用 [EnsureFunc]（复用已有内核或拉起新的）并把结果设为目标，成功后清除用户停机意图。与自动恢复共用单飞：已有恢复在进行就加入它。
func (p *Proxy) Ensure(ctx context.Context) error {
	if p.ensure == nil {
		return errNoEnsure
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errClosed
	}
	p.userStopped = false // 用户要求启动：之前的停机意图作废（即使这次启动失败，意图也已改变）
	f := p.flight
	var err error
	if f == nil {
		f, err = p.startFlightLocked()
	}
	p.mu.Unlock()
	if err != nil {
		return err
	}
	return f.wait(ctx)
}

// startFlightLocked 启动一次后台恢复。调用方持有 p.mu 且 p.flight 为 nil。
// 恢复在后台协程里运行并与发起它的请求解耦：请求被取消不会中断别的请求正在等待的恢复；Close 会取消它并等待退出。
func (p *Proxy) startFlightLocked() (*flight, error) {
	if p.closed {
		return nil, errClosed
	}
	f := &flight{done: make(chan struct{})}
	p.flight = f
	p.wg.Add(1)
	go p.runFlight(f)
	return f, nil
}

func (p *Proxy) runFlight(f *flight) {
	defer p.wg.Done()
	ctx, cancel := context.WithTimeout(p.baseCtx, p.recoverTimeout)
	defer cancel()
	res, err := p.ensure(ctx)
	if err == nil {
		err = res.State.Validate() // 不信任恢复回调：不合规的状态不会成为目标，Token 不会发往那里
	}

	p.mu.Lock()
	if err == nil {
		// 由本外壳拉起的内核才允许之后自动恢复；复用的内核（含别人重启的）不是。
		// 同一个内核（只是连接中断了一下）保持原来的归属：Ensure 探测到它活着只会报告 Reused。
		owned := res.Outcome == daemonctl.Started || (p.cur.ok && p.cur.owned && sameKernel(p.cur.state, res.State))
		p.setTargetLocked(res.State, owned)
	}
	p.attempted, p.lastEnd, p.lastErr = true, p.clock.Now(), err
	p.flight = nil
	f.err = err
	gen := p.gen
	p.mu.Unlock()

	if err != nil {
		p.log.Warn("内核恢复失败", "error", p.scrub(err.Error()))
	} else {
		p.closeIdle()
		p.log.Info("内核已恢复并热切换目标", "outcome", res.Outcome.String(), "pid", res.State.PID, "generation", gen)
	}
	close(f.done)
}

// checkAuthRejected 在内核返回 401 / 403 时重读 api.json 更新目标（内核可能被别人重启过，Token 或端口换了）。
// 不拉起内核、不重试当次请求：原响应原样返回，由下一次请求使用新目标。observed 是该请求发出时看到的代际。
func (p *Proxy) checkAuthRejected(resp *http.Response, observed uint64) {
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return
	}
	st, err := p.readState(p.dataDir)
	if err != nil {
		// 状态文件不存在、无效或读不了：保留现有目标（读取失败是“未知”，不是“没有内核”）。错误文本含路径，只记分类。
		kind := "读取失败"
		switch {
		case errors.Is(err, apistate.ErrNotRunning):
			kind = "状态文件不存在"
		case errors.Is(err, apistate.ErrInvalid):
			kind = "状态文件无效"
		}
		p.log.Warn("内核拒绝了请求，重读状态文件失败，保持当前目标", "status", resp.StatusCode, "reason", kind)
		return
	}
	if err := st.Validate(); err != nil {
		p.log.Warn("内核拒绝了请求，状态文件内容不合规，保持当前目标", "status", resp.StatusCode)
		return
	}

	p.mu.Lock()
	if p.gen != observed || (p.cur.ok && p.cur.state == st) {
		// 目标已被别的请求更换，或状态文件与当前目标完全一致（内核确实拒绝了合法凭证）：没有东西可更新。
		p.mu.Unlock()
		return
	}
	owned := p.cur.ok && p.cur.owned && sameKernel(p.cur.state, st)
	p.setTargetLocked(st, owned)
	gen := p.gen
	p.mu.Unlock()

	p.closeIdle()
	p.log.Info("内核拒绝了请求，已按状态文件热切换目标", "status", resp.StatusCode, "pid", st.PID, "generation", gen)
}
