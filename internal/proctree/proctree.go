// Package proctree 是跨平台的进程树管理原语：把插件进程及其全部子孙作为一棵“受管进程树”启动，
// 并保证在正常停用、超时强杀、内核崩溃与内核被强杀之后，树里的进程都不会残留。
// 本包是纯 Go（无 CGO），只依赖标准库与 golang.org/x/sys，选型依据是探针 P2（probes/p2-process-tree/README.md）的三平台实测结论。
//
// 用法：
//
//	p, err := proctree.Start(ctx, cmd) // cmd 是尚未启动的 *exec.Cmd
//	...                                // 先经应用层（Shutdown RPC 等）请求插件退出
//	err = p.Wait()                     // 只等待直接子进程退出
//	err = p.Terminate(grace)           // 整树收尾：优雅等待 → 强杀 → 释放资源；任何情况下都必须调用
//
// # 各平台机制
//
//   - Windows：Job Object。以 CREATE_SUSPENDED 创建进程，先 AssignProcessToJobObject（JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE，
//     不设 BREAKAWAY_OK，句柄不可继承）再 ResumeThread，所以进程在加入 Job 前没有执行过任何指令，不存在孙进程逃逸窗口。
//     内核崩溃或被 TerminateProcess 时 OS 关闭 Job 句柄，整个 Job 随之被杀，不需要任何额外进程。
//   - Linux / macOS：独立进程组（pgid 等于插件 pid）加轻量 watchdog（方案 A）。watchdog 是内核自身可执行文件的
//     一个独立会话里的重入实例，持有只读管道，内核手里的写端是 O_CLOEXEC 且不传给插件；内核崩溃或被 SIGKILL 后管道 EOF，
//     watchdog 向整个进程组发 SIGKILL。正常收尾时内核先发 disarm 消息、等 watchdog 静默退出、再关管道，避免 pgid 被复用后误杀。
//     watchdog 重入由本包的 init 拦截：只要二进制链接了本包，环境变量 DUOHELM_PROCTREE_WATCHDOG=1 就会让进程变成 watchdog，
//     无需调用方在 main 里配合（测试二进制同理）。
//
// # Terminate 的语义
//
//   - POSIX：向整个进程组发 SIGTERM，在 grace 内等待进程组里的全部成员退出，超时向整组发 SIGKILL。
//   - Windows：没有可靠的“只通知整树”的信号（CTRL_BREAK_EVENT 需要共享控制台与新进程组，且会连孙进程一起通知，P2 场景 1 实测），
//     所以 Terminate 不发送任何通知：优雅请求由调用方先经应用层 Shutdown RPC 完成，Terminate 在 grace 内等待直接子进程退出，
//     之后（或超时）立即 TerminateJobObject 清理仍在 Job 里的子孙。因此 Windows 上孙进程得不到优雅退出的机会。
//   - grace <= 0 表示不优雅等待，立即强杀。
//   - Terminate 幂等：整树已清理（或 ctx 已取消）后再调用直接返回 nil。
//
// # 已知边界（不夸大保证范围）
//
//   - POSIX 的进程组是协作式边界：孙进程主动调用 setsid() 或 setpgid(0, 0) 脱离原进程组后，本包既不会在 Terminate 时，
//     也不会在内核被强杀后（watchdog 只向原进程组发信号）清理它（P2 场景 4 实测，Linux 与 macOS 一致）。保护依赖
//     “插件及其子孙不得主动脱离进程组”的 SDK 约定；cgroup、subreaper 等加强手段未采用。Windows 的 Job 不受此限：
//     未设 BREAKAWAY_OK 时 CREATE_BREAKAWAY_FROM_JOB 会被拒绝，DETACHED_PROCESS 也不会脱离 Job。
//   - POSIX 的 arm 窗口：内核恰好在“插件已 fork、arm 消息写入管道之前”崩溃时 watchdog 尚未武装，管道 EOF 被视为“未武装”，
//     它不杀任何进程，此时插件树会残留。这个窗口只有一次 fork 返回到一次管道写入之间，未做并发注入实测。
//   - POSIX 的 pgid 复用：进程组整体消失后 pgid 理论上可能被无关进程组复用。本包只在进程组仍有成员时才向它发信号，
//     直接子进程退出时若发现进程组已空就立即解除 watchdog 武装；其余情况由调用方在 Wait 返回后立刻调用 Terminate 收尾。
//   - Windows 的主线程恢复经线程快照（CreateToolhelp32Snapshot）枚举得到，因为 os/exec 不暴露主线程句柄；
//     挂起的新进程只有主线程；若快照里该 pid 不是恰好一个线程（例如安全软件向挂起进程注入了线程），恢复按失败处理，
//     Start 返回错误并清理整个 Job，而不是带病运行。只会恢复属于该 pid 的线程，不会触碰其他进程。
//   - 本包不限制进程组之外的任何东西（网络、文件、资源），也不是沙箱。
//   - 调用方不得再自行调用 cmd.Wait；cmd 的 Stdout / Stderr 若不是 *os.File 而是 io.Writer，Go 会等待孙进程关闭管道后
//     cmd.Wait 才返回，请使用 *os.File 或设置 cmd.WaitDelay。
package proctree

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

// Process 是一棵受管进程树，由 Start 创建。Wait、PID、Terminate 可被多个协程同时调用。
type Process struct {
	cmd  *exec.Cmd
	tree *tree
	done chan struct{} // cmd.Wait 返回后关闭
	werr error         // 在 done 关闭前写入

	termMu sync.Mutex // 串行化 Terminate（含 ctx 取消触发的那次）
}

// Start 启动 cmd 并把它放进受管进程树。cmd 必须是尚未启动的 *exec.Cmd；Start 会占用它的 SysProcAttr
// 中与进程树相关的字段（POSIX 的进程组、Windows 的 CREATE_SUSPENDED），调用方设置了与之冲突的字段
// （POSIX 的 Setsid / Setctty / Foreground / 非零 Pgid）时返回错误而不是静默覆盖。
//
// ctx 取消时整棵树被立即强杀并释放（等价于 Terminate(0)）；ctx 在 Start 前已经取消则不启动并返回 ctx.Err()。
// Start 返回错误时没有任何进程（含 watchdog）残留。
func Start(ctx context.Context, cmd *exec.Cmd) (*Process, error) {
	if ctx == nil {
		return nil, errors.New("proctree: ctx 不能为 nil")
	}
	if cmd == nil {
		return nil, errors.New("proctree: cmd 不能为 nil")
	}
	if cmd.Process != nil {
		return nil, errors.New("proctree: cmd 已经启动")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := checkCmd(cmd); err != nil { // 先于 newTree：非法入参不应白白创建 watchdog 或 Job
		return nil, err
	}
	tr, err := newTree()
	if err != nil {
		return nil, fmt.Errorf("proctree: 准备进程树失败: %w", err)
	}
	if err := tr.prepare(cmd); err != nil {
		tr.abort()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		tr.abort()
		return nil, err
	}
	if err := tr.attach(cmd.Process.Pid); err != nil {
		// 进程已经起来却没能纳入管理：宁可失败，也不让一棵不受管的树跑起来。
		tr.kill()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		tr.abort()
		return nil, fmt.Errorf("proctree: 把进程纳入进程树失败: %w", err)
	}

	p := &Process{cmd: cmd, tree: tr, done: make(chan struct{})}
	go func() {
		p.werr = cmd.Wait()
		tr.leaderExited()
		close(p.done)
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = p.Terminate(0)
		case <-tr.releasedCh():
		}
	}()
	return p, nil
}

// PID 返回直接子进程（插件进程）的 pid。
func (p *Process) PID() int { return p.cmd.Process.Pid }

// Wait 等待直接子进程退出并返回 cmd.Wait 的结果（非零退出是 *exec.ExitError）。
// 它不回收仍在运行的子孙进程：Wait 返回后调用方必须调用 Terminate 清理残余并释放资源
// （POSIX 的 watchdog 与 Windows 的 Job 句柄）。
func (p *Process) Wait() error {
	<-p.done
	return p.werr
}

// Terminate 对整棵进程树收尾：先给 grace 的优雅退出时间，仍未退出则强杀整棵树，最后释放 watchdog 或 Job 句柄。
// 具体的信号与等待对象见包注释“Terminate 的语义”。返回 nil 表示整棵树（含 watchdog）已经确认退出；
// 返回错误表示强杀后仍观察到残留，此时资源保持武装，可以再次调用 Terminate。
func (p *Process) Terminate(grace time.Duration) error {
	p.termMu.Lock()
	defer p.termMu.Unlock()
	return p.tree.terminate(grace, p.done)
}

// lifecycle 是各平台 tree 共用的“资源已释放”通知：release 成功后 releasedCh 关闭，用来结束 ctx 监听协程。
type lifecycle struct {
	once sync.Once
	ch   chan struct{}
}

func newLifecycle() lifecycle { return lifecycle{ch: make(chan struct{})} }

func (l *lifecycle) markReleased()               { l.once.Do(func() { close(l.ch) }) }
func (l *lifecycle) releasedCh() <-chan struct{} { return l.ch }
