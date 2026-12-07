// Package supervisor 是插件进程托管引擎：把一个插件目录托管成“六状态机 + 受监督的进程”。
//
// 一个 [Supervisor] 对应一个插件，负责：
//   - 拉起前的静态判定（清单损坏 → failed；平台或契约不兼容 → incompatible）；
//   - 拉起 .venv 内的 python -m <entrypoint>（环境准备与拉起分离，依赖安装不计入握手时限），
//     并经 [pluginipc] 的一次性会话 Token 与就绪文件完成 Handshake，校验插件自报的身份与契约；
//   - active 期间周期性 Health 探活，连续失败即重启；
//   - 永久错误直接转 failed，瞬态启动失败与运行期崩溃按指数退避重启，连续失败达上限转 paused；
//   - 停用时先 Shutdown RPC，超时再经 [proctree] 强杀整棵进程树；
//   - 并发消费 stdout / stderr，逐行脱敏 Token 后转发到 log/slog。
//
// [Manager] 管理一组插件：每个插件有自己的 Supervisor、会话与协程，互不影响；批量停用并发进行。
//
// 并发约定：Start / Stop / Pause 由 ctl 互斥串行；状态与句柄由 mu 保护，持有 mu 时从不做阻塞 I/O；
// 每次拉起创建的全部协程（运行协程、日志读取协程）都在对应的清理步骤里被等待，Stop 返回时没有残留。
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// Supervisor 托管单个插件。零值不可用，用 [New] 创建；方法可被多个协程并发调用。
type Supervisor struct {
	cfg *config

	ctl sync.Mutex // 串行化 Start / Stop / Pause；可能在其内等待运行协程退出
	run *runHandle // 受 ctl 保护：当前（或最近一次）运行协程

	mu      sync.Mutex // 保护 st 与 changed；持有期间不做阻塞 I/O
	st      Status
	changed chan struct{} // 每次状态变化时关闭并替换，供 WaitFor 等待
}

// runHandle 是一次 Start 创建的运行协程的句柄。
type runHandle struct {
	cancel context.CancelFunc
	done   chan struct{} // 运行协程退出（且已释放全部资源）后关闭
	// cleanupErr 在 done 关闭前写入：非 nil 表示进程树清理失败，状态已被置为 failed。
	cleanupErr error
}

// New 校验 opts 并创建 Supervisor，初始状态为 off。它不读清单、不拉起进程。
func New(opts Options) (*Supervisor, error) {
	cfg, err := newConfig(opts)
	if err != nil {
		return nil, err
	}
	return &Supervisor{
		cfg:     cfg,
		st:      Status{State: StateOff},
		changed: make(chan struct{}),
	}, nil
}

// Status 返回当前状态的快照。
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

// update 在 mu 下修改状态并唤醒 WaitFor 的等待者；状态值（State）变化时写一条日志。
func (s *Supervisor) update(f func(*Status)) Status {
	s.mu.Lock()
	old := s.st
	f(&s.st)
	cur := s.st
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	if old.State != cur.State {
		s.logger().Info("插件状态变化", "from", string(old.State), "to", string(cur.State), "reason", cur.Reason,
			"incompatible", string(cur.Incompatible), "auto_paused", cur.AutoPaused, "failures", cur.ConsecutiveFailures)
	}
	return cur
}

func (s *Supervisor) logger() *slog.Logger {
	id := s.Status().PluginID
	if id == "" {
		return s.cfg.logger
	}
	return s.cfg.logger.With("plugin_id", id)
}

// WaitFor 阻塞直到 pred(Status) 为 true 并返回那一刻的快照；ctx 结束时返回 ctx.Err()。
func (s *Supervisor) WaitFor(ctx context.Context, pred func(Status) bool) (Status, error) {
	for {
		s.mu.Lock()
		cur, ch := s.st, s.changed
		s.mu.Unlock()
		if pred(cur) {
			return cur, nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return cur, ctx.Err()
		}
	}
}

// WaitState 是 WaitFor 的便捷形式：等待状态变为 want。
func (s *Supervisor) WaitState(ctx context.Context, want State) (Status, error) {
	return s.WaitFor(ctx, func(st Status) bool { return st.State == want })
}

// Start 启用插件：先做静态判定，通过后在后台拉起并进入 starting，立即返回（用 [Supervisor.WaitFor] 等待 active）。
//
// 静态判定在拉起进程之前完成：清单读取或校验失败 → failed；当前平台不在 platform.native 中 → incompatible（平台，M1 临时语义）；
// 清单声明的契约内核不满足 → incompatible（契约）。这三种情况 Start 返回包装了 [ErrNotStarted] 的错误，状态已更新。
// 插件已在 starting / active 时返回 [ErrAlreadyRunning]。off / paused / failed / incompatible 状态下都可以重新 Start
// （人工恢复，连续失败计数清零）。
func (s *Supervisor) Start() error {
	s.ctl.Lock()
	defer s.ctl.Unlock()

	if st := s.Status().State; st == StateStarting || st == StateActive {
		return ErrAlreadyRunning
	}
	// 上一个运行协程可能刚设完终态、还没完全退出；等它退出，保证同一时刻最多一个运行协程。
	if h := s.run; h != nil {
		<-h.done
		s.run = nil
	}

	m, err := manifest.Load(s.cfg.PluginDir)
	if err != nil {
		return s.reject(StateFailed, IncompatibleNone, "", fmt.Errorf("读取清单: %w", err))
	}
	id := m.Plugin.ID
	if !manifest.SupportsPlatform(m, s.cfg.GOOS) {
		return s.reject(StateIncompatible, IncompatiblePlatform, id,
			fmt.Errorf("当前平台 %s 不在清单 platform.native %v 中", s.cfg.GOOS, m.Platform.Native))
	}
	if err := manifest.CheckCompatibility(m, s.cfg.KernelContracts); err != nil {
		return s.reject(StateIncompatible, IncompatibleContract, id, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	h := &runHandle{cancel: cancel, done: make(chan struct{})}
	s.run = h
	s.update(func(st *Status) {
		*st = Status{State: StateStarting, Reason: "正在启动", PluginID: id, Launches: st.Launches}
	})
	go s.loop(ctx, h, m)
	return nil
}

// reject 记录静态判定失败的终态并返回 Start 的错误。
func (s *Supervisor) reject(state State, kind IncompatibleKind, pluginID string, err error) error {
	s.update(func(st *Status) {
		*st = Status{State: state, Reason: err.Error(), Incompatible: kind, PluginID: pluginID, Launches: st.Launches}
	})
	return fmt.Errorf("%w: %w", ErrNotStarted, err)
}

// Stop 停用插件：取消退避或进行中的拉起，向 active 的插件发 Shutdown RPC，超时后强杀整棵进程树，清理会话目录，
// 最终状态为 off。返回时运行协程与日志读取协程都已退出。任何状态下都可调用（已是 off 时什么都不做）。
// 进程树清理失败时状态为 failed 并返回错误（可再次 Stop 重试）。
func (s *Supervisor) Stop() error {
	s.ctl.Lock()
	defer s.ctl.Unlock()
	if err := s.halt(); err != nil {
		return err
	}
	s.update(func(st *Status) {
		*st = Status{State: StateOff, Reason: "已停用", PluginID: st.PluginID, Launches: st.Launches}
	})
	return nil
}

// Pause 是用户暂停：与 Stop 同样的清理，但状态为 paused（AutoPaused 为 false），之后不会自动重启，等待 [Supervisor.Start]。
// 只对 starting / active 的插件有效，否则返回 [ErrNotRunning]。
func (s *Supervisor) Pause() error {
	s.ctl.Lock()
	defer s.ctl.Unlock()
	if st := s.Status().State; st != StateStarting && st != StateActive {
		return ErrNotRunning
	}
	if err := s.halt(); err != nil {
		return err
	}
	s.update(func(st *Status) {
		*st = Status{State: StatePaused, Reason: "用户暂停", PluginID: st.PluginID, Launches: st.Launches}
	})
	return nil
}

// halt 取消运行协程并等待它退出；调用方持有 ctl。进程树清理失败时返回错误（状态已是 failed）。
func (s *Supervisor) halt() error {
	h := s.run
	if h == nil {
		return nil
	}
	h.cancel()
	<-h.done
	s.run = nil
	if h.cleanupErr != nil {
		// 状态保持 failed；清理失败只报告一次，之后再 Stop 就是普通的停用。
		return fmt.Errorf("supervisor: 清理进程树失败: %w", h.cleanupErr)
	}
	return nil
}

var errStopped = errors.New("supervisor: 已被停用")
