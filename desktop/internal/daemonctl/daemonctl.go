// Package daemonctl 让桌面外壳复用或拉起脱离外壳生命周期的 duohelm daemon（Issue #84 的 D2a）。纯 Go，不依赖 Wails。
//
// # Ensure 的判定
//
// [Ensure] 先探测数据目录里的内核：读 <DataDir>/api.json（[apistate.Read]，Fail-Closed），有效就经 internal/netguard
// 调一次 GetStatus（带 Token 与 DuoHelm-Client: desktop，默认超时 5 秒；这两步由 kernel/client 完成，与 CLI / TUI 同一口径）。结果只有四类：
//   - 成功：复用已有内核，不拉起任何进程；
//   - 状态文件不存在，或连接被拒绝（POSIX ECONNREFUSED / Windows WSAECONNREFUSED，即状态文件残留自已退出的内核）：拉起新的 duohelm daemon；
//   - 状态文件无效（[apistate.ErrInvalid]）：先把它备份为 api.json.corrupt-<时间戳> 再拉起；
//   - 其他一切（超时、非 200、鉴权失败、其他读取错误）：状态未知，返回 [ErrStateUnknown]，绝不拉起第二个实例。
//
// “状态未知”不等于“没有内核”：一个只是响应慢、或鉴权暂时对不上的内核，旁边再起一个 daemon 只会白白争抢数据目录。
//
// # 拉起与等待
//
// 拉起的 daemon 与外壳脱离：POSIX 用 Setsid（新会话，外壳退出或崩溃不会带走它）；Windows 用
// DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB，若外壳所在的作业对象不允许脱离
// （CreateProcess 返回 ERROR_ACCESS_DENIED）则回退为不带 breakaway 的标志并记一条警告。标准输入输出指向空设备。
// 拉起后以固定间隔重新探测，直到 api.json 有效且 GetStatus 成功；期限内未就绪返回 [ErrNotReady]。
// 期限到了并不会杀掉子进程：它可能只是启动得慢，杀掉会让下一次 Ensure 白白重来；留下的进程仍受数据目录单实例锁约束。
//
// # 返回值
//
// [Result.Outcome] 区分 [Reused]（复用已有内核）与 [Started]（由本外壳拉起，供 D2b 判断崩溃后是否允许自动恢复）。
// 判定依据是状态文件里的内核 PID 是否等于本次拉起的子进程 PID：并发的两次 Ensure 都拉起了进程时，
// 只有抢到数据目录锁的那个内核存活，另一个子进程因锁而退出，它的 Ensure 最终复用存活者并报告 [Reused]。
// 要求 DaemonBin 直接就是 daemon 进程（不经过会改变 PID 的包装脚本）；经包装脚本时只会误报 [Reused]，保守但不会误拉起。
//
// # Token 保密
//
// 本包的错误信息与日志都不含 Token；Result.State 的格式化会屏蔽它。
package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

const (
	// DefaultProbeTimeout 是一次 GetStatus 探测的默认超时。
	DefaultProbeTimeout = 5 * time.Second
	// DefaultReadyTimeout 是拉起 daemon 后等待它就绪的默认总期限。
	DefaultReadyTimeout = 20 * time.Second
	// DefaultPollInterval 是等待就绪时两次探测之间的默认间隔。
	DefaultPollInterval = 100 * time.Millisecond
)

var (
	// ErrStateUnknown 表示无法确定数据目录里有没有在运行的内核（超时、非 200、鉴权失败、其他读取错误），为避免拉起第二个实例而拒绝继续。
	ErrStateUnknown = errors.New("daemonctl: 内核状态未知，拒绝拉起新实例")
	// ErrNotReady 表示已拉起 daemon，但期限内没有等到有效的状态文件与成功的 GetStatus。
	ErrNotReady = errors.New("daemonctl: 已拉起 daemon 但期限内未就绪")
)

// Outcome 说明一次 [Ensure] 的内核从哪里来。
type Outcome int

const (
	// Reused 表示复用了已经在运行的内核（不是本次 Ensure 拉起的）。
	Reused Outcome = iota + 1
	// Started 表示内核由本次 Ensure 拉起。
	Started
)

func (o Outcome) String() string {
	switch o {
	case Reused:
		return "复用已有内核"
	case Started:
		return "由本外壳拉起"
	}
	return fmt.Sprintf("Outcome(%d)", int(o))
}

// Result 是 [Ensure] 成功的结果。
type Result struct {
	Outcome Outcome
	// State 是内核的状态文件内容（地址与 Token）；它屏蔽 Token 的格式化，使用时才取字段。
	State apistate.State
	// DataDir 是实际使用的数据目录（Options.DataDir 为空时是默认数据目录）。
	DataDir string
}

// Options 是 [Ensure] 的参数。
type Options struct {
	// DataDir 是数据目录，空表示 [apistate.DefaultDataDir]；纯空白是错误。拉起 daemon 时以 --data-dir 显式传给它。
	DataDir string
	// DaemonBin 是 duohelm 可执行文件路径；只有需要拉起时才用到，复用已有内核时可以为空。
	DaemonBin string
	// DaemonArgs 是 daemon 子命令之后的参数（例如 --plugins-dir <目录>）；不得含 --data-dir，数据目录只由 DataDir 决定。
	DaemonArgs []string
	// ProbeTimeout 是单次 GetStatus 探测的超时，0 表示 [DefaultProbeTimeout]。
	ProbeTimeout time.Duration
	// ReadyTimeout 是拉起后等待就绪的总期限，0 表示 [DefaultReadyTimeout]。
	ReadyTimeout time.Duration
	// PollInterval 是等待就绪时两次探测的间隔，0 表示 [DefaultPollInterval]。
	PollInterval time.Duration
	// Logger 记录警告（例如 Windows 回退为不带 breakaway 的拉起）；nil 表示 slog.Default()。
	Logger *slog.Logger

	// 以下字段只供测试注入。
	//
	// beforeLaunch 在决定拉起之后、真正拉起之前调用，测试用它让两个并发的 Ensure 都先看到“没有内核”。
	beforeLaunch func()
	// attempts 替换平台的脱离方案；nil 表示 [detachAttempts]。
	attempts []detachAttempt
	// start 替换 cmd.Start；nil 表示直接启动。
	start func(*exec.Cmd) error
}

// detachAttempt 是一种脱离外壳的拉起方案。fallback 判断“这次启动失败是否值得改用下一种方案”；nil 表示不回退。
type detachAttempt struct {
	name     string
	attr     *syscall.SysProcAttr
	fallback func(error) bool
}

// Ensure 确保数据目录里有一个可用的内核：能复用就复用，确认没有才拉起。判定规则与失败行为见包注释。
func Ensure(ctx context.Context, opts Options) (Result, error) {
	o, err := opts.normalize()
	if err != nil {
		return Result{}, err
	}
	switch p := probe(ctx, o.DataDir, o.ProbeTimeout); p.kind {
	case probeReady:
		return Result{Outcome: Reused, State: p.state, DataDir: o.DataDir}, nil
	case probeUnknown:
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, fmt.Errorf("%w: %w", ErrStateUnknown, p.err)
	case probeInvalid:
		moved, err := backupInvalid(o.DataDir, time.Now())
		if err != nil {
			return Result{}, fmt.Errorf("daemonctl: 状态文件无效（%w），且备份失败，不覆盖它: %w", p.err, err)
		}
		if moved != "" {
			o.Logger.Warn("状态文件无效，已备份后重新拉起 daemon", "backup", moved, "reason", p.err.Error())
		}
	case probeAbsent:
	}

	if o.beforeLaunch != nil {
		o.beforeLaunch()
	}
	ch, err := o.launch()
	if err != nil {
		return Result{}, err
	}
	return o.waitReady(ctx, ch)
}

// normalize 填默认值并校验参数，返回副本。
func (opts Options) normalize() (Options, error) {
	o := opts
	switch {
	case o.DataDir == "":
		dir, err := apistate.DefaultDataDir()
		if err != nil {
			return Options{}, err
		}
		o.DataDir = dir
	case strings.TrimSpace(o.DataDir) == "":
		return Options{}, errors.New("daemonctl: 数据目录不能为空白")
	}
	for _, a := range o.DaemonArgs {
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if strings.HasPrefix(a, "-") && name == "data-dir" {
			return Options{}, errors.New("daemonctl: DaemonArgs 不得包含 --data-dir，数据目录只由 Options.DataDir 决定")
		}
	}
	if o.ProbeTimeout <= 0 {
		o.ProbeTimeout = DefaultProbeTimeout
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = DefaultReadyTimeout
	}
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultPollInterval
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.attempts == nil {
		o.attempts = detachAttempts()
	}
	if o.start == nil {
		o.start = func(c *exec.Cmd) error { return c.Start() }
	}
	return o, nil
}

type probeKind int

const (
	probeReady   probeKind = iota // 内核在运行且 GetStatus 成功
	probeAbsent                   // 状态文件不存在，或连接被拒绝
	probeInvalid                  // 状态文件存在但不可信
	probeUnknown                  // 其余一切
)

type probeResult struct {
	kind  probeKind
	state apistate.State // 仅 probeReady
	err   error          // 非 probeReady 时的原因，不含 Token
}

// probe 探测数据目录里的内核。状态文件在探测期间被换掉（成功之后复读到的地址或启动时刻与探测时不同）时重试几次，
// 避免把旧实例的成功探测与新实例的 Token 配在一起。
func probe(ctx context.Context, dir string, timeout time.Duration) probeResult {
	const attempts = 3
	for range attempts {
		c, err := client.Dial(ctx, client.Options{DataDir: dir, ClientType: client.TypeDesktop})
		switch {
		case errors.Is(err, client.ErrNotRunning):
			return probeResult{kind: probeAbsent, err: err}
		case errors.Is(err, client.ErrStateInvalid):
			return probeResult{kind: probeInvalid, err: err}
		case err != nil:
			return probeResult{kind: probeUnknown, err: err}
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		_, err = c.GetStatus(callCtx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
		cancel()
		addr, startedAt := c.Addr(), c.StartedAtNs()
		c.Close()
		switch {
		case errors.Is(err, client.ErrNotRunning):
			return probeResult{kind: probeAbsent, err: err}
		case err != nil:
			return probeResult{kind: probeUnknown, err: err}
		}
		st, err := apistate.Read(dir)
		if err == nil && st.Addr == addr && st.StartedAtNs == startedAt {
			return probeResult{kind: probeReady, state: st}
		}
	}
	return probeResult{kind: probeUnknown, err: errors.New("状态文件在探测期间持续变化")}
}

// backupInvalid 把无效的 api.json 改名为 api.json.corrupt-<时间戳>，返回备份路径。
// 改名前再确认一次它仍然无效：并发的另一个 Ensure 可能已经备份并拉起了新内核，那时 api.json 是有效的新文件，不能再把它移走
// （移走会让存活的内核没有状态文件、再也找不到）。文件已不存在或已变为有效返回 ("", nil)。
// “再确认”与改名之间仍有极小的间隙，由数据目录单实例锁保证至多一个内核存活；这里不引入额外的锁文件。
func backupInvalid(dir string, now time.Time) (string, error) {
	if _, err := apistate.Read(dir); !errors.Is(err, apistate.ErrInvalid) {
		return "", nil
	}
	src := apistate.Path(dir)
	base := src + ".corrupt-" + now.UTC().Format("20060102-150405.000")
	for i := 0; i < 100; i++ {
		dst := base
		if i > 0 {
			dst = fmt.Sprintf("%s-%d", base, i)
		}
		// 先查再改名：Windows 上 os.Rename 会覆盖已存在的目标，不能靠它报告冲突。
		if _, err := os.Lstat(dst); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		err := os.Rename(src, dst)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		return dst, nil
	}
	return "", fmt.Errorf("找不到可用的备份文件名（%s-*）", base)
}

// child 是本次拉起的子进程。
type child struct {
	pid  int
	done chan struct{} // 子进程退出（且已被回收）后关闭

	mu  sync.Mutex
	err error // done 关闭之后才有意义
}

// exitInfo 返回子进程已退出的说明；还在运行返回空串。
func (c *child) exitInfo() string {
	select {
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.err != nil {
			return fmt.Sprintf("拉起的子进程 %d 已退出: %v", c.pid, c.err)
		}
		return fmt.Sprintf("拉起的子进程 %d 已退出", c.pid)
	default:
		return ""
	}
}

// launch 按脱离方案依次尝试拉起 daemon。只有方案声明可回退的错误才换下一种，其他错误直接返回。
func (o Options) launch() (*child, error) {
	if strings.TrimSpace(o.DaemonBin) == "" {
		return nil, errors.New("daemonctl: 需要拉起 daemon，但没有配置 DaemonBin")
	}
	args := append([]string{"daemon", "--data-dir", o.DataDir}, o.DaemonArgs...)
	var lastErr error
	for i, a := range o.attempts {
		cmd := exec.Command(o.DaemonBin, args...)
		cmd.SysProcAttr = a.attr
		// 标准输入输出保持 nil：os/exec 会指向空设备，脱离后的 daemon 不依赖外壳的任何句柄。
		err := o.start(cmd)
		if err == nil {
			ch := &child{pid: cmd.Process.Pid, done: make(chan struct{})}
			go func() {
				werr := cmd.Wait() // 回收子进程；等待在后台进行，不阻塞 Ensure
				ch.mu.Lock()
				ch.err = werr
				ch.mu.Unlock()
				close(ch.done)
			}()
			return ch, nil
		}
		lastErr = fmt.Errorf("daemonctl: 以“%s”方式拉起 %s 失败: %w", a.name, o.DaemonBin, err)
		if a.fallback == nil || !a.fallback(err) || i == len(o.attempts)-1 {
			return nil, lastErr
		}
		o.Logger.Warn("脱离外壳的拉起方式被拒绝，回退为下一种方式", "attempt", a.name, "error", err.Error())
	}
	if lastErr == nil {
		lastErr = errors.New("daemonctl: 没有可用的拉起方式")
	}
	return nil, lastErr
}

// waitReady 轮询到内核就绪。就绪时按状态文件里的 PID 是否等于本次拉起的子进程区分 Started 与 Reused。
// 轮询期间的“未就绪”“状态未知”“状态文件无效”都继续等待（新内核可能正在写状态文件、残留的旧文件仍会被探测到）；期限到了才报错。
func (o Options) waitReady(ctx context.Context, ch *child) (Result, error) {
	waitCtx, cancel := context.WithTimeout(ctx, o.ReadyTimeout)
	defer cancel()
	var last probeResult
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			detail := fmt.Sprintf("等待 %s", o.ReadyTimeout)
			if last.err != nil {
				detail += "；最后一次探测: " + last.err.Error()
			}
			if info := ch.exitInfo(); info != "" {
				detail += "；" + info
			}
			return Result{}, fmt.Errorf("%w（%s）", ErrNotReady, detail)
		case <-timer.C:
		}
		p := probe(waitCtx, o.DataDir, o.ProbeTimeout)
		if p.kind == probeReady {
			out := Reused
			if p.state.PID == ch.pid {
				out = Started
			}
			return Result{Outcome: out, State: p.state, DataDir: o.DataDir}, nil
		}
		if waitCtx.Err() == nil { // 被期限截断的那次探测只会报 context 错误，不覆盖真正有用的上一次原因
			last = p
		}
		timer.Reset(o.PollInterval)
	}
}
