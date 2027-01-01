package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// attemptResult 是一次拉起尝试的结局。
type attemptResult struct {
	// err 是尝试失败的原因：errStopped 表示被 Stop / Pause 取消；permanent(...) 是永久错误（转 failed）；
	// 其余是瞬态错误（退避重试）。
	err error
	// cleanupErr 非 nil 表示进程树清理失败：无论 err 是什么，状态都转 failed。
	cleanupErr error
	// orphan 与 cleanupErr 同时出现：清理失败、尚未确认退出的进程树，交给 Supervisor 保留并在 Stop / Start 时重试。
	orphan *orphan
}

// procHandle 是 finish 与 orphan 需要的进程树操作，由 *proctree.Process 实现；
// 抽成接口是为了让测试能注入 Terminate 失败。
type procHandle interface {
	PID() int
	Wait() error
	Terminate(grace time.Duration) error
}

// orphan 是清理失败、尚未确认退出的进程树。丢弃它会泄漏进程树、Wait 协程与 watchdog / Job 句柄，
// 所以 Supervisor 一直保留到某次 Terminate 成功为止。
type orphan struct {
	proc   procHandle
	exited <-chan struct{} // 直接子进程退出（Wait 协程结束）后关闭
}

// reap 再次尝试终止整棵进程树；成功才等待 Wait 协程结束。失败时句柄仍有效，可再次调用。
func (o *orphan) reap() error {
	if err := o.proc.Terminate(0); err != nil {
		return err
	}
	<-o.exited
	return nil
}

// scrubbedError 是带 Token 脱敏与长度上限的错误：Error() 返回净化后的文本，Unwrap 保留原始错误链，
// 所以 errors.Is / errors.As（permanent、errStopped 等判定）不受影响。
type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

// loop 是运行协程：反复尝试拉起，直到停用、永久失败或连续失败达上限。它退出前已设好终态（Stop / Pause 的目标状态除外，
// 由调用方在 <-h.done 之后设置）并释放全部资源。
func (s *Supervisor) loop(ctx context.Context, h *runHandle, m *manifest.Manifest) {
	defer close(h.done)
	defer func() {
		// 单个插件的内部 panic 不能带倒整个内核：转 failed，其他插件不受影响。
		if r := recover(); r != nil {
			s.update(func(st *Status) {
				st.State, st.Reason, st.InBackoff, st.BackoffDelay, st.LauncherPID = StateFailed, fmt.Sprintf("supervisor 内部错误: %v", r), false, 0, 0
			})
		}
	}()

	for launch := s.Status().Launches + 1; ; launch++ {
		if ctx.Err() != nil {
			return // Start 之后、调度到这里之前就被停用：不要再拉起
		}
		s.update(func(st *Status) {
			st.State, st.Reason, st.InBackoff, st.BackoffDelay, st.Launches = StateStarting, "正在启动", false, 0, launch
		})
		res := s.attempt(ctx, m, launch)
		if res.cleanupErr != nil {
			h.orphan = res.orphan
			s.update(func(st *Status) {
				st.State, st.Reason, st.LauncherPID = StateFailed, "进程树清理失败: "+res.cleanupErr.Error(), 0
			})
			return
		}
		if errors.Is(res.err, errStopped) || ctx.Err() != nil {
			return // 终态由 Stop / Pause 设置
		}
		if isPermanent(res.err) {
			s.update(func(st *Status) { st.State, st.Reason, st.LauncherPID = StateFailed, res.err.Error(), 0 })
			return
		}

		// 失败计数、状态与原因在同一次更新里落定，WaitFor 不会观察到“active 但已计失败”的中间快照。
		var failures int
		var delay time.Duration
		var paused bool
		s.update(func(st *Status) {
			st.ConsecutiveFailures++
			failures = st.ConsecutiveFailures
			st.LauncherPID = 0
			if failures >= s.cfg.MaxConsecutiveFailures {
				paused = true
				st.State, st.AutoPaused = StatePaused, true
				st.Reason = fmt.Sprintf("连续失败 %d 次，已自动暂停（最后一次：%v）", failures, res.err)
				return
			}
			delay = s.cfg.backoffDelay(failures)
			st.State, st.InBackoff, st.BackoffDelay = StateStarting, true, delay
			st.Reason = fmt.Sprintf("第 %d 次失败，%v 后重试：%v", failures, delay, res.err)
		})
		if paused {
			return
		}
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop() // Stop 取消退避：立即返回，不等定时器
			return
		}
	}
}

// instance 是一次拉起的全部资源：会话目录、进程树、日志管道、连接。由 attempt 创建，finish 释放。
type instance struct {
	s    *Supervisor
	tm   timeouts
	sess *pluginipc.Session
	proc procHandle

	secret string // 本次会话的 Token：插件可控的文本在进入日志与 Status 前都要脱敏

	rOut, rErr *os.File
	pumps      sync.WaitGroup

	exited  chan struct{} // 直接子进程退出后关闭
	waitErr error         // 在 exited 关闭前写入

	conn   *grpc.ClientConn
	client pluginv1.PluginLifecycleClient // 握手校验通过后才设置

	once       sync.Once
	cleanupErr error
}

// attempt 做一次完整的拉起：构造命令 → 新会话（Token 轮换）→ 拉起进程树 → 握手 → 服务期（Health）→ 清理。
// 返回时本次拉起的全部资源（进程树、会话目录、连接、读取协程）都已释放。
func (s *Supervisor) attempt(ctx context.Context, m *manifest.Manifest, launch int) (res attemptResult) {
	cfg := s.cfg
	cmd, err := cfg.builder(LaunchSpec{Ctx: ctx, PluginDir: cfg.PluginDir, VenvDir: cfg.VenvDir, Manifest: m, Launch: launch})
	if ctx.Err() != nil {
		// 构造期间（可能耗时的环境准备）被停用：不创建会话、不拉起进程，无论构造器返回了什么。
		return attemptResult{err: errStopped}
	}
	switch {
	case err != nil:
		return attemptResult{err: permanent(fmt.Errorf("构造启动命令: %w", err))}
	case cmd == nil:
		return attemptResult{err: permanent(errors.New("CommandBuilder 返回了空命令"))}
	case cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil || cmd.SysProcAttr != nil:
		return attemptResult{err: permanent(errors.New("CommandBuilder 不得设置 Stdin / Stdout / Stderr / SysProcAttr"))}
	}

	in := &instance{s: s, tm: cfg.timeouts(m), exited: make(chan struct{})}
	in.sess, err = pluginipc.NewSession(cfg.Transport, cfg.RuntimeDir)
	if err != nil {
		return attemptResult{err: fmt.Errorf("创建通信会话: %w", err)}
	}
	in.secret = in.sess.Token().Reveal()
	secret := in.secret
	base := cmd.Env
	if base == nil {
		base = os.Environ()
	}
	cmd.Env = in.sess.Env(base) // 含本次会话的 Token；只交给子进程，不写日志

	// 日志管道：用 os.Pipe 而不是 cmd.StdoutPipe，避免 cmd.Wait 在读取方没读完时关闭管道而丢尾部输出，
	// 同时让 stdout 与 stderr 各有独立的读取协程，任何一个管道写满都不会拖住另一个。
	wOut, wErr, err := in.openPipes()
	if err != nil {
		in.release()
		return attemptResult{err: fmt.Errorf("创建日志管道: %w", err)}
	}
	cmd.Stdout, cmd.Stderr = wOut, wErr

	// 进程树的生命周期不绑定 ctx：Stop 要先走优雅的 Shutdown，不能在 ctx 取消时被 proctree 立即强杀。
	// 清理由 finish 负责，它总是会调用 Terminate。
	start := time.Now()
	in.proc, err = cfg.start(context.Background(), cmd)
	_ = wOut.Close() // 子进程已持有自己的副本；父进程不关闭写端就读不到 EOF
	_ = wErr.Close()
	if err != nil {
		in.release()
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrPermission) {
			return attemptResult{err: permanent(fmt.Errorf("拉起插件进程: %w", err))}
		}
		return attemptResult{err: fmt.Errorf("拉起插件进程: %w", err)}
	}
	// Wait 协程先于 defer 启动：finish 里的 <-in.exited 因此总有人会关闭它，即使后面的代码 panic。
	go func() {
		in.waitErr = in.proc.Wait()
		close(in.exited)
	}()
	defer func() {
		// 无论从哪条路径返回（含 panic），都保证进程树被收尾。
		in.finish(false)
		if in.cleanupErr != nil {
			res.cleanupErr = in.cleanupErr
			res.orphan = &orphan{proc: in.proc, exited: in.exited}
		}
		// 插件可控的文本（RPC 错误、状态消息、握手字段、就绪文件内容）可能回显 Token：错误离开这里前统一净化。
		if res.err != nil {
			res.err = &scrubbedError{msg: in.clean(res.err.Error()), err: res.err}
		}
	}()

	log := s.logger()
	in.pumps.Go(func() { pump(in.rOut, cfg.LogLineMax, secret, logEmitter(log, "stdout")) })
	in.pumps.Go(func() { pump(in.rErr, cfg.LogLineMax, secret, logEmitter(log, "stderr")) })
	s.update(func(st *Status) { st.LauncherPID = in.proc.PID() })

	if err := in.handshake(ctx, m, start); err != nil {
		return attemptResult{err: err}
	}
	if cb := cfg.onActive; cb != nil {
		cb(in.sess, in.conn)
	}
	live := newLiveConn(in.conn, in.sess.Token())
	defer s.revokeConn(live) // panic 路径：后注册的 defer 先执行，仍是先失效再清理
	// 连接与 active 在同一次 update 里写入：看到 active 的人一定能取到连接。
	s.update(func(st *Status) { st.State, st.Reason, s.conn = StateActive, "握手成功", live })
	err = in.serve(ctx)
	// 必须在任何清理（含 Shutdown RPC）之前失效：挂着的业务流会让插件的优雅停止等满宽限期。
	s.revokeConn(live)
	if errors.Is(err, errStopped) {
		in.finish(true) // 停用：先 Shutdown RPC，再强杀兜底；清理失败由上面的 defer 填入 res
		return attemptResult{err: errStopped}
	}
	return attemptResult{err: err}
}

func (in *instance) openPipes() (wOut, wErr *os.File, err error) {
	var rOut, rErr *os.File
	closeAll := func() {
		for _, f := range []*os.File{rOut, wOut, rErr, wErr} {
			if f != nil {
				_ = f.Close()
			}
		}
	}
	if rOut, wOut, err = os.Pipe(); err != nil {
		return nil, nil, err
	}
	if rErr, wErr, err = os.Pipe(); err != nil {
		closeAll()
		return nil, nil, err
	}
	in.rOut, in.rErr = rOut, rErr
	return wOut, wErr, nil
}

// release 释放进程尚未被拉起时的资源（拉起失败路径）。
func (in *instance) release() {
	for _, f := range []*os.File{in.rOut, in.rErr} {
		if f != nil {
			_ = f.Close()
		}
	}
	if err := in.sess.Close(); err != nil {
		in.s.logger().Warn("清理会话目录失败", "error", err)
	}
}

// handshake 等待就绪文件、建连并完成 Handshake 校验。时限从进程拉起（start）开始计，
// 覆盖“等就绪文件 + 建连 + Handshake RPC”，不含 .venv 依赖安装。
func (in *instance) handshake(ctx context.Context, m *manifest.Manifest, start time.Time) error {
	hctx, cancel := context.WithDeadline(ctx, start.Add(in.tm.handshake))
	defer cancel()

	conn, err := in.sess.Dial(hctx, pluginipc.ReadyWait{Exited: in.exited})
	if err != nil {
		return in.classify(ctx, hctx, "等待插件就绪", err)
	}
	in.conn = conn
	client := pluginv1.NewPluginLifecycleClient(conn)
	resp, err := client.Handshake(hctx, handshakeRequest(in.s.cfg.KernelVersion, in.s.cfg.KernelContracts))
	if err != nil {
		return in.classify(ctx, hctx, "Handshake", err)
	}
	// 握手内容与清单不符是确定性的：重试得到同样的结果，直接 failed。
	if err := validateHandshake(m, in.s.cfg.KernelContracts, resp); err != nil {
		return permanent(err)
	}
	in.client = client
	return nil
}

// classify 把握手阶段的错误归类为：被停用、永久错误或瞬态错误。
func (in *instance) classify(ctx, hctx context.Context, what string, err error) error {
	switch {
	case ctx.Err() != nil:
		return errStopped
	case errors.Is(err, pluginipc.ErrPluginExited):
		return fmt.Errorf("%s时插件进程已退出（%s）", what, in.exitInfo())
	case errors.Is(err, pluginipc.ErrInvalidEndpoint), errors.Is(err, pluginipc.ErrInvalidReadyFile):
		return permanent(fmt.Errorf("%s: 插件的就绪声明不合法: %w", what, err)) // 协议违规，重试不会好
	case status.Code(err) == codes.Unauthenticated:
		return permanent(fmt.Errorf("%s被拒绝（Token 鉴权失败）: %w", what, err))
	case hctx.Err() != nil || status.Code(err) == codes.DeadlineExceeded:
		return fmt.Errorf("握手超时（%v）：%s: %w", in.tm.handshake, what, err)
	}
	select {
	case <-in.exited:
		return fmt.Errorf("%s时插件进程已退出（%s）: %w", what, in.exitInfo(), err)
	default:
	}
	return fmt.Errorf("%s: %w", what, err)
}

func (in *instance) exitInfo() string {
	<-in.exited
	if in.waitErr == nil {
		return "退出码 0"
	}
	return in.waitErr.Error()
}

// serve 是 active 期间的循环：周期 Health 探活、监视进程退出、稳定窗口到期后清零连续失败计数。
// 返回 errStopped 表示被停用；其他错误是需要重启的原因。
func (in *instance) serve(ctx context.Context) error {
	cfg := in.s.cfg
	tick := time.NewTicker(cfg.HealthInterval)
	defer tick.Stop()
	stable := time.NewTimer(cfg.StableWindow)
	defer stable.Stop()

	fails := 0
	for {
		select {
		case <-ctx.Done():
			return errStopped
		case <-in.exited:
			return fmt.Errorf("运行期间插件进程退出（%s）", in.exitInfo())
		case <-stable.C:
			in.s.update(func(st *Status) { st.ConsecutiveFailures = 0 })
		case <-tick.C:
			hctx, cancel := context.WithTimeout(ctx, in.tm.health)
			resp, err := in.client.Health(hctx, &pluginv1.HealthRequest{})
			cancel()
			if ctx.Err() != nil {
				return errStopped
			}
			if err == nil && resp.GetReady() {
				fails = 0
				continue
			}
			fails++
			reason := "未就绪: " + in.clean(resp.GetStatusMessage())
			if err != nil {
				reason = in.clean(err.Error())
			}
			in.s.logger().Warn("Health 探活失败", "consecutive", fails, "threshold", cfg.HealthFailureThreshold, "reason", reason)
			if fails >= cfg.HealthFailureThreshold {
				return fmt.Errorf("Health 连续 %d 次失败，重启插件（最后一次：%s）", fails, reason)
			}
		}
	}
}

// clean 净化插件可控的文本：整串 Token 替换为 [REDACTED]，再限制长度（防止故障插件放大日志与内存）。
func (in *instance) clean(s string) string { return sanitizeText(s, in.secret) }

// finish 释放本次拉起的全部资源，只执行一次：
//  1. graceful 且已握手：发 Shutdown RPC，并在 Shutdown 时限内等进程退出；
//  2. proctree.Terminate(0) 无条件收尾：回收残余子孙进程、释放 watchdog / Job（失败重试一次）；
//     仍失败则记 cleanupErr，由 attempt 把进程树句柄作为 orphan 交给 Supervisor 保留，之后 Stop / Start 继续重试；
//  3. 关闭连接，等日志读取协程读完管道尾部（有上限），删除会话目录。
func (in *instance) finish(graceful bool) {
	in.once.Do(func() {
		if graceful && in.client != nil {
			in.shutdown()
		}
		var err error
		for range 2 {
			if err = in.proc.Terminate(0); err == nil {
				break
			}
		}
		if err != nil {
			in.cleanupErr = err
		} else {
			<-in.exited // 树已确认退出，Wait 协程随之结束；等它，保证本次拉起没有协程残留
		}
		if in.conn != nil {
			_ = in.conn.Close()
		}
		in.drain()
		if err := in.sess.Close(); err != nil {
			in.s.logger().Warn("清理会话目录失败", "error", err)
		}
	})
}

// shutdown 发 Shutdown RPC，并在 Shutdown 时限内等进程自行退出；超时由调用方的 Terminate 兜底强杀。
func (in *instance) shutdown() {
	sctx, cancel := context.WithTimeout(context.Background(), in.tm.shutdown)
	defer cancel()
	if _, err := in.client.Shutdown(sctx, &pluginv1.ShutdownRequest{GracePeriodMs: graceMillis(in.tm.shutdown)}); err != nil {
		in.s.logger().Warn("Shutdown RPC 失败，将强制终止进程树", "error", in.clean(err.Error()))
		return
	}
	select {
	case <-in.exited:
	case <-sctx.Done():
		in.s.logger().Warn("插件未在 Shutdown 时限内退出，将强制终止进程树", "timeout", in.tm.shutdown)
	}
}

// graceMillis 把 Shutdown 时限换算成 ShutdownRequest.grace_period_ms：向上取整到毫秒、至少 1。
// lifecycle.proto 里 0 表示“由插件自行决定”，不能让亚毫秒的正时限被截成 0。
func graceMillis(d time.Duration) int64 {
	return max(int64(1), int64((d+time.Millisecond-1)/time.Millisecond))
}

// drain 等日志读取协程读到管道 EOF（进程树已回收，写端都已关闭，通常立刻返回）。
// 超过 DrainTimeout 说明有逃出进程树的孙进程仍持有管道：关闭读端放弃，不让清理无限等待。
func (in *instance) drain() {
	done := make(chan struct{})
	go func() { in.pumps.Wait(); close(done) }()
	t := time.NewTimer(in.s.cfg.DrainTimeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		in.s.logger().Warn("等待插件输出读取协程超时，已放弃剩余输出", "timeout", in.s.cfg.DrainTimeout)
	}
	_ = in.rOut.Close()
	_ = in.rErr.Close()
}
