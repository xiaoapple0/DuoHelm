package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 角色与参数都经环境变量传递：同一个可执行文件（探针二进制或 `go test` 的测试二进制）按 P2_ROLE 重入。
// 这样既不需要额外编译产物，也不需要在测试里启动 `go` 子进程。
const (
	envRole      = "P2_ROLE" // kernel / plugin / sleeper / stubborn / escaper / watchdog
	envDir       = "P2_DIR"  // 本次用例的工作目录：pid 文件、事件日志都写在这里
	envName      = "P2_NAME" // sleeper 角色登记 pid 文件时使用的名字
	envMech      = "P2_MECH" // 清理机制，见 mechanisms
	envAct       = "P2_ACTION"
	envPlugin    = "P2_PLUGIN" // JSON 数组：用外部命令（如 python）代替内置 plugin 角色
	envPluginDir = "P2_PLUGIN_DIR"
	envExt       = "P2_EXTRA" // 逗号分隔的附加开关，见 hasExtra
)

// 清理机制（mech）。
const (
	mechNone       = "none"       // 对照组：只建独立进程组（POSIX）或什么都不做（Windows）
	mechWatchdog   = "watchdog"   // POSIX 方案 A：proctree 轻量 watchdog
	mechParentPipe = "parentpipe" // POSIX 方案 B：插件（SDK）侧监看父管道 EOF
	mechJob        = "job"        // Windows：CREATE_SUSPENDED → AssignProcessToJobObject → ResumeThread
	mechJobLate    = "job-late"   // Windows 对照组：先启动、延迟后才加入 Job（暴露逃逸窗口）
)

// 内核（被测父进程）在就绪后执行的动作。
const (
	actGraceful      = "graceful"       // 走一遍完整的停用序列后退出
	actPanic         = "panic"          // 未捕获 panic 崩溃
	actExit          = "exit"           // os.Exit(1)
	actWait          = "wait"           // 一直等待，由 harness 强杀
	actDirectTerm    = "direct-term"    // 只向插件直接子进程发“礼貌”终止信号（POSIX SIGTERM；Windows CTRL_BREAK），然后等待
	actDirectKill    = "direct-kill"    // 只强杀插件直接子进程（不动其后代），然后等待
	actDisarmObserve = "disarm-observe" // 方案 A：先 disarm 并关闭管道，观察进程组是否被误杀
)

// 附加开关（P2_EXTRA）。
const (
	extraEscapeSetsid  = "escape-setsid"    // POSIX：孙进程自行调用 setsid()
	extraEscapeSetpgid = "escape-setpgid"   // POSIX：孙进程自行调用 setpgid(0, 0)
	extraWinEscape     = "win-escape"       // Windows：孙进程尝试 CREATE_BREAKAWAY_FROM_JOB 与 DETACHED_PROCESS
	extraHangPlugin    = "hang-plugin"      // 插件忽略 Shutdown 消息（用于“超时强杀”）
	extraCtrlBreak     = "ctrl-break"       // Windows：用 CTRL_BREAK_EVENT 代替 Shutdown 消息
	extraJobBreakaway  = "job-breakaway"    // Windows 对照组：给 Job 设 BREAKAWAY_OK
	extraDaemonNormal  = "daemon-normal"    // 内核再拉起一个“应当常驻”的 daemon：普通方式
	extraDaemonBreak   = "daemon-breakaway" // 内核再拉起 daemon：带 CREATE_BREAKAWAY_FROM_JOB
	extraNoConsole     = "no-console"       // Windows：内核无控制台（DETACHED_PROCESS）
	extraLeakWriteEnd  = "leak-write-end"   // POSIX 对照组：把 watchdog 控制管道写端泄漏给插件
	extraSkipDisarm    = "skip-disarm"      // POSIX 对照组：停用时不 disarm 直接关管道
	extraDeafPlugin    = "deaf-plugin"      // 插件卡死：不再读 stdin（模拟 SDK 事件循环被阻塞，看不到父进程 EOF）
	extraLogHup        = "log-hup"          // stubborn 额外捕获并记录 SIGHUP（观察内核的孤儿进程组规则）
)

func hasExtra(list, want string) bool {
	for _, e := range strings.Split(list, ",") {
		if e == want {
			return true
		}
	}
	return false
}

// writeFileAtomic 先写临时文件再改名，读取方要么看不到文件，要么看到完整内容。
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writePID(dir, name string) error {
	return writeFileAtomic(filepath.Join(dir, name+".pid"), []byte(strconv.Itoa(os.Getpid())))
}

// readPID 读取 <dir>/<name>.pid；文件不存在或内容无法解析都返回 ok=false（未知不等于已退出）。
func readPID(dir, name string) (int, bool) {
	b, err := os.ReadFile(filepath.Join(dir, name+".pid"))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// validPID：pid ≤ 1 一律不可信。kill(0) 是调用者自己的进程组，kill(-1) 是“所有可杀进程”，1 是 init。
func validPID(pid int) bool { return pid > 1 }

// waitPIDs 等待所有 <name>.pid 出现；超时返回仍缺失的名字。
func waitPIDs(dir string, names []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		var missing []string
		for _, n := range names {
			if _, ok := readPID(dir, n); !ok {
				missing = append(missing, n)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待 pid 文件超时，缺失：%s", strings.Join(missing, ","))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// appendLine 往 <dir>/<file> 追加一行（事件日志）。
func appendLine(dir, file, line string) {
	f, err := os.OpenFile(filepath.Join(dir, file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Sync()
	_ = f.Close()
}

func readText(dir, file string) string {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return ""
	}
	return string(b)
}

// roleEnv 为子进程构造环境：保留宿主环境，覆盖 P2_* 变量。
func roleEnv(role, dir string, kv ...string) []string {
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(e), "P2_") { // Windows 的环境变量名大小写不敏感
			continue
		}
		env = append(env, e)
	}
	env = append(env, envRole+"="+role, envDir+"="+dir)
	return append(env, kv...)
}

// pluginCmd 构造插件进程。默认是内置 plugin 角色；设置 P2_PLUGIN（JSON 数组）则运行外部命令，
// 用于场景 5 的 python / uv run 链路。外部命令用 <dir>/*.pid 与 plugin.ready 自行登记，
// 内核代为登记它的直接子进程 pid 为 direct。
func pluginCmd(self, dir, mech, extra string) (*exec.Cmd, bool) {
	var argv []string
	if j := os.Getenv(envPlugin); j != "" {
		if err := json.Unmarshal([]byte(j), &argv); err != nil {
			argv = nil
		}
	}
	if len(argv) == 0 {
		c := exec.Command(self)
		c.Env = roleEnv("plugin", dir, envMech+"="+mech, envExt+"="+extra)
		return c, false
	}
	c := exec.Command(argv[0], argv[1:]...)
	c.Env = roleEnv("plugin-ext", dir, envMech+"="+mech, envExt+"="+extra)
	c.Dir = os.Getenv(envPluginDir)
	return c, true
}

func registerDirect(dir string, external bool, pid int) {
	if external {
		_ = writeFileAtomic(filepath.Join(dir, "direct.pid"), []byte(strconv.Itoa(pid)))
	}
}

// blockForever 永久阻塞。不能用 `select {}`：没有其他协程时 Go 运行时会报 “all goroutines are asleep - deadlock!” 并退出。
func blockForever() {
	for {
		time.Sleep(time.Hour)
	}
}
