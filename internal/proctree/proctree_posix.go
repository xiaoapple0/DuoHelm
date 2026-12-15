//go:build linux || darwin

package proctree

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// watchdogEnv 为 1 时，链接了本包的进程在 init 阶段变成 watchdog（见 watchdog_posix 的说明）。
	watchdogEnv = "DUOHELM_PROCTREE_WATCHDOG"

	// watchdogExitWait 是 disarm 后等待 watchdog 静默退出的上限，超时则强杀 watchdog 本身（绝不在它仍武装时关管道）。
	watchdogExitWait = 2 * time.Second

	// killWait 是 SIGKILL 之后等待进程组清空的上限。
	killWait = 2 * time.Second

	pollInterval = 10 * time.Millisecond
)

// sysKill 是本包唯一向进程组发信号的入口；测试替换它来断言“绝不向 pgid <= 1 发信号”。
// kill(0, sig) 会杀掉调用方自己的整个进程组，kill(-1, sig) 会杀掉当前用户能杀的所有进程。
var sysKill = syscall.Kill

// validPgid 报告 pgid 是否是一个可以安全地发信号的进程组：0 与 1 都不是。
func validPgid(pgid int) bool { return pgid > 1 }

// watchdog 的退出码，同时是 runWatchdog 的返回值。
const (
	wdExitDisarmed = 0 // 收到 disarm：静默退出，不向任何进程组发信号
	wdExitBadInit  = 2 // 初始化失败或收到非法 arm 消息
	wdExitFired    = 3 // 武装后管道 EOF：已向进程组发 SIGKILL
	wdExitUnarmed  = 4 // 未武装就遇到 EOF：不杀任何进程
)

// tree 是 POSIX 上的受管进程树：独立进程组加 watchdog。
type tree struct {
	lifecycle

	mu        sync.Mutex
	pgid      int
	groupGone bool // 已确认进程组为空：之后绝不再向 pgid 发信号（它可能被复用）
	released  bool // 已解除 watchdog 武装：同上

	wd *watchdog

	releaseOnce sync.Once
}

func newTree() (*tree, error) {
	wd, err := startWatchdog()
	if err != nil {
		return nil, err
	}
	return &tree{lifecycle: newLifecycle(), wd: wd}, nil
}

// checkCmd 在创建 watchdog 之前校验 cmd，非法入参不会白白拉起并回收一个 watchdog 进程。
func checkCmd(cmd *exec.Cmd) error {
	if attr := cmd.SysProcAttr; attr != nil && (attr.Setsid || attr.Setctty || attr.Foreground || attr.Pgid != 0) {
		return errors.New("proctree: cmd.SysProcAttr 的 Setsid / Setctty / Foreground / Pgid 与受管进程组冲突")
	}
	return nil
}

// prepare 让插件进入独立进程组（pgid 等于插件 pid）。SysProcAttr 先拷贝再修改，不改动调用方可能共享的结构体。
func (t *tree) prepare(cmd *exec.Cmd) error {
	if err := checkCmd(cmd); err != nil {
		return err
	}
	attr := &syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		*attr = *cmd.SysProcAttr
	}
	attr.Setpgid = true
	cmd.SysProcAttr = attr
	return nil
}

// attach 在插件启动后武装 watchdog。
func (t *tree) attach(pid int) error {
	if !validPgid(pid) {
		return fmt.Errorf("非法的进程组 %d", pid)
	}
	t.mu.Lock()
	t.pgid = pid
	t.mu.Unlock()
	if err := t.wd.arm(pid); err != nil {
		return fmt.Errorf("武装 watchdog 失败: %w", err)
	}
	return nil
}

// abort 释放 Start 失败时已经创建的 watchdog（此时没有进程组需要保护）。
func (t *tree) abort() {
	t.wd.stop()
	t.markReleased()
}

// leaderExited 在直接子进程被回收后调用：进程组已空就立刻解除武装，缩短 pgid 被复用后误杀的暴露时间。
func (t *tree) leaderExited() {
	t.mu.Lock()
	if t.groupGone || t.released || !validPgid(t.pgid) {
		t.mu.Unlock()
		return
	}
	gone := errors.Is(sysKill(-t.pgid, 0), syscall.ESRCH)
	if gone {
		t.groupGone = true
	}
	t.mu.Unlock()
	if gone {
		t.release()
	}
}

// signalGroup 向进程组发信号，返回进程组此刻是否存在。已确认进程组为空或已释放时绝不发送。
func (t *tree) signalGroup(sig syscall.Signal) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.groupGone || t.released || !validPgid(t.pgid) {
		return false
	}
	err := sysKill(-t.pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		t.groupGone = true
		return false
	}
	return true
}

// kill 立即向整个进程组发 SIGKILL（不释放资源）。
func (t *tree) kill() { t.signalGroup(syscall.SIGKILL) }

// groupAlive：进程组里是否还有“活着”的成员。全部成员都是僵尸（已退出、等待被回收）视为已空；
// 无法判定的情况一律按“仍有成员”处理。
func (t *tree) groupAlive() bool {
	t.mu.Lock()
	pgid, gone := t.pgid, t.groupGone || t.released
	t.mu.Unlock()
	if gone || !validPgid(pgid) { // 没有合法进程组就没有需要等待的成员
		return false
	}
	if errors.Is(sysKill(-pgid, 0), syscall.ESRCH) {
		t.mu.Lock()
		t.groupGone = true
		t.mu.Unlock()
		return false
	}
	return !groupOnlyZombies(pgid)
}

func (t *tree) waitGone(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !t.groupAlive() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(pollInterval)
	}
}

func (t *tree) terminate(grace time.Duration, _ <-chan struct{}) error {
	if t.isReleased() {
		// 另一条路径（直接子进程退出且进程组已空时的 leaderExited）可能正处在 release 中途：released 已置位，
		// 但 watchdog 还没确认退出。必须等它做完，才能兑现“返回 nil 即整棵树（含 watchdog）已确认退出”。
		<-t.releasedCh()
		return nil
	}
	if grace > 0 && t.signalGroup(syscall.SIGTERM) && t.waitGone(grace) {
		t.release()
		return nil
	}
	t.signalGroup(syscall.SIGKILL)
	if !t.waitGone(killWait) {
		// 保持 watchdog 武装：内核退出时它仍会再清理一次。
		return fmt.Errorf("proctree: SIGKILL 后 %v 内进程组 %d 仍有成员", killWait, t.pgid)
	}
	t.release()
	return nil
}

func (t *tree) isReleased() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.released
}

// release 解除 watchdog 武装并标记资源已释放：先 disarm、等 watchdog 静默退出、再关管道。
// 只在进程组已确认为空（或 Start 失败）之后调用。
func (t *tree) release() {
	t.releaseOnce.Do(func() {
		t.mu.Lock()
		t.released = true
		t.mu.Unlock()
		t.wd.disarm()
		t.markReleased()
	})
}

// ---- watchdog 进程（内核侧的句柄） ---------------------------------------------------

type watchdog struct {
	cmd    *exec.Cmd
	w      *os.File // 控制管道写端：O_CLOEXEC（os.Pipe 默认），只在内核手里，绝不传给 watchdog 之外的进程
	exited chan struct{}
	code   int // exited 关闭后有效
}

// startWatchdog 启动 watchdog：内核自身可执行文件的重入实例，独立会话，只拿到管道读端（fd 3），环境变量最小化。
func startWatchdog() (*watchdog, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("定位自身可执行文件失败: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self)
	cmd.Env = []string{watchdogEnv + "=1"}
	cmd.ExtraFiles = []*os.File{r}                       // 子进程里是 fd 3，且只有读端
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // 独立会话与进程组：不会被发给插件组或终端的信号误伤
	if err := cmd.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, fmt.Errorf("启动 watchdog 失败: %w", err)
	}
	_ = r.Close() // 内核自己不需要读端
	wd := &watchdog{cmd: cmd, w: w, exited: make(chan struct{}), code: -1}
	go func() {
		_ = cmd.Wait()
		wd.code = cmd.ProcessState.ExitCode()
		close(wd.exited)
	}()
	return wd, nil
}

func (wd *watchdog) arm(pgid int) error {
	_, err := fmt.Fprintf(wd.w, "A%d\n", pgid)
	return err
}

// disarm 通知 watchdog 解除武装、等它静默退出，然后才关闭管道。watchdog 迟迟不退出时强杀它本身：
// 绝不能在它仍然武装时关管道，否则它会对一个可能已被复用的 pgid 发 SIGKILL。
func (wd *watchdog) disarm() {
	_, _ = io.WriteString(wd.w, "D\n") // 写失败多半是 watchdog 已经退出（读端关闭），下面的等待会立即返回
	wd.waitOrKill()
	_ = wd.w.Close()
}

// stop 用于 Start 失败：watchdog 尚未武装，关管道它就静默退出（码 4）。
func (wd *watchdog) stop() {
	_ = wd.w.Close()
	wd.waitOrKill()
}

// waitOrKill 等待 watchdog 退出；超时则强杀它并等待回收，保证不留 watchdog 进程。
func (wd *watchdog) waitOrKill() {
	select {
	case <-wd.exited:
	case <-time.After(watchdogExitWait):
		_ = wd.cmd.Process.Kill()
		<-wd.exited
	}
}

// ---- watchdog 进程（自身逻辑） --------------------------------------------------------

// init 拦截 watchdog 重入：任何链接了本包的二进制（内核、测试二进制）在环境变量 DUOHELM_PROCTREE_WATCHDOG=1 时
// 都不会继续执行自己的 main 或测试，而是直接成为 watchdog 并退出。
// 内核自己永远不会设置这个变量；watchdog 启动时的环境是最小化的，不继承调用方的环境。
func init() {
	if os.Getenv(watchdogEnv) != "1" {
		return
	}
	f := os.NewFile(3, "proctree-watchdog-ctl")
	if f == nil {
		os.Exit(wdExitBadInit)
	}
	// watchdog 必须比内核活得更久：忽略终端与 pkill 之类发给整个可执行文件名的礼貌信号，只能被 SIGKILL 结束。
	signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	os.Exit(runWatchdog(f, func(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }))
}

// runWatchdog 读取控制管道。协议（按行）：`A<pgid>` 武装；`D` 解除武装。
//   - 武装后遇到 EOF 或读错误（内核崩溃或被强杀，OS 关闭了写端）→ 调用 killGroup(pgid)，返回 wdExitFired；
//   - 收到 `D` → 不发任何信号，返回 wdExitDisarmed；
//   - 未武装就遇到 EOF → 返回 wdExitUnarmed，不杀任何进程；
//   - 非法 arm（含 pgid <= 1：kill(-1, SIGKILL) 会杀死当前用户的所有进程）→ 返回 wdExitBadInit。
func runWatchdog(ctl io.Reader, killGroup func(pgid int) error) int {
	rd := bufio.NewReader(ctl)
	pgid := 0
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			if pgid <= 1 {
				return wdExitUnarmed
			}
			_ = killGroup(pgid)
			return wdExitFired
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "D":
			return wdExitDisarmed
		case strings.HasPrefix(line, "A"):
			v, perr := parseArm(line)
			if perr != nil {
				return wdExitBadInit
			}
			pgid = v
		}
	}
}

// parseArm 解析 `A<pgid>`；pgid <= 1 一律拒绝。
func parseArm(line string) (int, error) {
	v, err := strconv.Atoi(strings.TrimPrefix(line, "A"))
	if err != nil {
		return 0, err
	}
	if v <= 1 {
		return 0, fmt.Errorf("拒绝武装 pgid=%d", v)
	}
	return v, nil
}
