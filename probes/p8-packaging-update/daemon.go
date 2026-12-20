package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// install 是被测的一份“已安装”产物：解压后的目录与其中的关键路径。
type install struct {
	Dir     string // 产物顶层目录（含 duohelm、uv、plugins、wheels、python）
	Duohelm string
	UV      string
}

func exeName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func newInstall(dir string) install {
	return install{Dir: dir, Duohelm: filepath.Join(dir, exeName("duohelm")), UV: filepath.Join(dir, exeName("uv"))}
}

func (i install) plugins() string { return filepath.Join(i.Dir, "plugins") }
func (i install) wheels() string  { return filepath.Join(i.Dir, "wheels") }
func (i install) python() string  { return filepath.Join(i.Dir, "python") }

// daemonSpec 描述一次 duohelm daemon 启动。
type daemonSpec struct {
	Inst     install
	DataDir  string
	Run      string // --runtime-dir
	LogPath  string
	Env      []string
	Offline  bool // 追加 --offline-venv
	WheelDir bool // 追加 --wheel-dir（离线与常规模式都用本地 wheel 目录）
}

func (s daemonSpec) args() []string {
	a := []string{"daemon", "--plugins-dir", s.Inst.plugins(), "--runtime-dir", s.Run, "--data-dir", s.DataDir,
		"--auto-setup-venv", "--python-dir", s.Inst.python()}
	if s.WheelDir {
		a = append(a, "--wheel-dir", s.Inst.wheels())
	}
	if s.Offline {
		a = append(a, "--offline-venv")
	}
	return a
}

// daemon 是被探针拉起的 duohelm daemon 进程。
type daemon struct {
	cmd     *exec.Cmd
	log     *os.File
	logPath string
	done    chan struct{} // 进程退出后关闭
	waitErr error         // done 关闭后有效
}

// startDaemon 以当前用户启动 daemon，输出写 LogPath。uv 不经 --uv-bin 指定：必须由 daemon 自己在可执行文件同目录找到随附的 uv。
func startDaemon(s daemonSpec) (*daemon, error) {
	lf, err := os.OpenFile(s.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(s.Inst.Duohelm, s.args()...)
	cmd.Env = s.Env
	cmd.Dir = s.Inst.Dir
	cmd.Stdout, cmd.Stderr = lf, lf
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("启动 daemon: %w", err)
	}
	d := &daemon{cmd: cmd, log: lf, logPath: s.LogPath, done: make(chan struct{})}
	go func() {
		d.waitErr = cmd.Wait()
		close(d.done)
	}()
	return d, nil
}

func (d *daemon) pid() int { return d.cmd.Process.Pid }

func (d *daemon) exited() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// wait 等待进程退出，超时返回 false。
func (d *daemon) wait(timeout time.Duration) bool {
	select {
	case <-d.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (d *daemon) exitCode() int {
	if d.cmd.ProcessState == nil {
		return -1
	}
	return d.cmd.ProcessState.ExitCode()
}

// logTail 返回 daemon 日志的末尾，诊断用。
func (d *daemon) logTail(n int) string {
	b, err := os.ReadFile(d.logPath)
	if err != nil {
		return "（读取日志失败: " + err.Error() + "）"
	}
	return tail(string(b), n)
}

// kill 无条件强杀（清理用，幂等）。
func (d *daemon) kill() {
	if !d.exited() {
		_ = d.cmd.Process.Kill()
		<-d.done
	}
	_ = d.log.Close()
}

// pluginRow 是 `duohelm plugin list` 表里的一行。
type pluginRow struct{ Name, ID, State string }

// parsePluginList 解析人类可读的 plugin list 表（NAME / PLUGIN ID / STATE / DISABLED / REASON）。
// 只取前三列；表头与“没有插件”行被忽略。
func parsePluginList(out string) []pluginRow {
	var rows []pluginRow
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Fields(ln)
		if len(f) < 3 || f[0] == "NAME" {
			continue
		}
		rows = append(rows, pluginRow{f[0], f[1], f[2]})
	}
	return rows
}

// cliRunner 返回调用 bin 的函数：参数原样传入，在末尾追加 --data-dir dataDir。子命令参数里不得出现 "--"。
func cliRunner(ctx context.Context, bin, dataDir string, env []string, timeout time.Duration) func(args ...string) cmdResult {
	return func(args ...string) cmdResult {
		full := append(append([]string{}, args...), "--data-dir", dataDir)
		return runCmd(ctx, timeout, env, "", nil, bin, full...)
	}
}

// waitPluginActive 轮询 plugin list，直到名为 plugin 的行状态为 active。daemon 提前退出、插件进入 failed 或超时返回错误。
func waitPluginActive(ctx context.Context, d *daemon, cli func(args ...string) cmdResult, plugin string, timeout time.Duration) (time.Duration, error) {
	start := time.Now()
	last := ""
	for {
		if d.exited() {
			return 0, fmt.Errorf("daemon 提前退出（%v）；日志：%s", d.waitErr, d.logTail(800))
		}
		r := cli("plugin", "list")
		if r.ok() {
			last = strings.TrimSpace(r.Stdout)
			for _, row := range parsePluginList(r.Stdout) {
				if row.Name != plugin {
					continue
				}
				switch row.State {
				case "active":
					return time.Since(start), nil
				case "failed":
					return 0, fmt.Errorf("插件 %s 进入 failed：%s；日志：%s", plugin, last, d.logTail(800))
				}
			}
		}
		if time.Since(start) > timeout {
			return 0, fmt.Errorf("%s 内插件 %s 没有变成 active；最后一次 plugin list：%s；日志：%s", timeout, plugin, last, d.logTail(800))
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// findProcs 返回命令行里含 needle 的进程（"pid 命令行"），用于核对插件进程是否残留。取不到进程表时返回错误
// （“没能测量”不能当作“没有残留”）。Linux 读 /proc，macOS 用 ps，Windows 用 PowerShell 读 Win32_Process。
func findProcs(ctx context.Context, needle string) ([]string, error) {
	self := strconv.Itoa(os.Getpid())
	var lines []string
	switch runtime.GOOS {
	case "linux":
		ents, err := os.ReadDir("/proc")
		if err != nil {
			return nil, err
		}
		seen := 0
		for _, e := range ents {
			if _, err := strconv.Atoi(e.Name()); err != nil {
				continue
			}
			b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
			if err != nil {
				continue
			}
			seen++
			lines = append(lines, e.Name()+" "+strings.ReplaceAll(string(b), "\x00", " "))
		}
		if seen == 0 {
			return nil, fmt.Errorf("/proc 里一个进程的 cmdline 也读不到")
		}
	case "windows":
		r := runCmd(ctx, 60*time.Second, nil, "", nil, "powershell", "-NoProfile", "-NonInteractive", "-Command",
			`Get-CimInstance Win32_Process | ForEach-Object { "$($_.ProcessId) $($_.CommandLine)" }`)
		if !r.ok() {
			return nil, fmt.Errorf("读取进程表失败：%s", r.text())
		}
		lines = strings.Split(r.Stdout, "\n")
	default:
		r := runCmd(ctx, 30*time.Second, nil, "", nil, "ps", "-axo", "pid=,command=")
		if !r.ok() {
			return nil, fmt.Errorf("读取进程表失败：%s", r.text())
		}
		lines = strings.Split(r.Stdout, "\n")
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("进程表为空")
	}
	var out []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, self+" ") {
			continue
		}
		if strings.Contains(strings.ToLower(ln), strings.ToLower(needle)) && !strings.Contains(ln, "Get-CimInstance") {
			out = append(out, ln)
		}
	}
	return out, nil
}
