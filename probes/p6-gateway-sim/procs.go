package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// proc 是探针拉起的一个长期运行的子进程；标准输出与标准错误都写进日志文件。
type proc struct {
	name    string
	cmd     *exec.Cmd
	logPath string
	done    chan struct{}
	waitErr error
}

// startProc 启动 bin；env 为子进程的完整环境。
func startProc(name, logPath string, env []string, bin string, args ...string) (*proc, error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // 子进程已继承句柄，父进程这份可以关
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s: %w", name, err)
	}
	p := &proc{name: name, cmd: cmd, logPath: logPath, done: make(chan struct{})}
	go func() { p.waitErr = cmd.Wait(); close(p.done) }()
	return p, nil
}

func (p *proc) pid() int { return p.cmd.Process.Pid }

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop 请求进程停止：POSIX 先发 SIGTERM 等待 grace（有序停机），超时再强杀；Windows 没有可发给控制台程序的优雅信号，
// 直接 Kill（插件进程树由网关的 Job 对象回收，这正是场景 7 要核对的）。返回是否是有序退出。
func (p *proc) stop(grace time.Duration) (graceful bool, err error) {
	if p.exited() {
		return true, nil
	}
	if terminate(p.cmd.Process) == nil {
		select {
		case <-p.done:
			return true, nil
		case <-time.After(grace):
		}
	}
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return false, fmt.Errorf("强杀 %s: %w", p.name, err)
	}
	select {
	case <-p.done:
		return false, nil
	case <-time.After(10 * time.Second):
		return false, fmt.Errorf("%s 在强杀后 10 秒仍未退出", p.name)
	}
}

// logTail 返回日志文件末尾约 n 字节（失败时附在判定里便于定位）。
func (p *proc) logTail(n int) string {
	data, err := os.ReadFile(p.logPath)
	if err != nil {
		return "（读日志失败: " + err.Error() + "）"
	}
	if len(data) > n {
		data = data[len(data)-n:]
	}
	return strings.TrimSpace(string(data))
}

// ---- 隔离环境 ----

// isolatedEnv 返回子进程环境：继承宿主环境，但用户目录与临时目录都重定向到 root 之下，清除代理与 DuoHelm / Git 变量。
// 探针不读写宿主的真实配置与密钥库。
func isolatedEnv(root string) []string {
	drop := func(k string) bool {
		u := strings.ToUpper(k)
		switch u {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY", "SSH_AUTH_SOCK", "SSH_AGENT_PID":
			return true
		}
		return strings.HasPrefix(u, "DUOHELM_") || strings.HasPrefix(u, "GIT_")
	}
	over := map[string]string{
		"HOME": filepath.Join(root, "home"), "USERPROFILE": filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "xdg", "config"), "XDG_DATA_HOME": filepath.Join(root, "xdg", "data"),
		"XDG_CACHE_HOME": filepath.Join(root, "xdg", "cache"), "XDG_STATE_HOME": filepath.Join(root, "xdg", "state"),
		"APPDATA": filepath.Join(root, "appdata", "roaming"), "LOCALAPPDATA": filepath.Join(root, "appdata", "local"),
		"TMPDIR": filepath.Join(root, "t"), "TMP": filepath.Join(root, "t"), "TEMP": filepath.Join(root, "t"),
	}
	// 只有上面这些取值是目录；标量变量必须在建目录之后再加入，否则 "1" 会被当目录建在当前工作目录。
	for _, d := range over {
		_ = os.MkdirAll(d, 0o755)
	}
	over["PYTHONDONTWRITEBYTECODE"] = "1" // editable 安装让插件包目录就在仓库里：不往工作区写 __pycache__
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, replaced := lookupFold(over, k); replaced || drop(k) {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range over {
		out = append(out, k+"="+v)
	}
	return out
}

func lookupFold(m map[string]string, k string) (string, bool) {
	for mk, v := range m {
		if strings.EqualFold(mk, k) {
			return v, true
		}
	}
	return "", false
}

// defaultWorkBase 是默认的工作目录父目录：POSIX 用 /tmp（macOS 的 $TMPDIR 太长，会让 UDS 路径超限），Windows 用系统临时目录。
func defaultWorkBase() string {
	if runtime.GOOS != "windows" {
		if st, err := os.Stat("/tmp"); err == nil && st.IsDir() {
			return "/tmp"
		}
	}
	return os.TempDir()
}

// ---- 命令行调用 ----

// runCLI 运行一次命令并返回 stdout、stderr 与退出码；启动失败或超时返回 error。
func runCLI(env []string, timeout time.Duration, bin string, args ...string) (stdout, stderr string, code int, err error) {
	return runCLIDir(env, "", timeout, bin, args...)
}

// ---- 进程快照与残留判定 ----

// procInfo 是进程快照里的一行。
type procInfo struct {
	PID, PPID int
	Cmd       string
}

// parseSnapshot 解析每行 "<pid> <ppid> <命令行>" 的文本。不合法的行被忽略；全部不合法时返回错误（快照不可信）。
func parseSnapshot(text string) ([]procInfo, error) {
	var out []procInfo
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil || pid <= 0 {
			continue
		}
		cmd := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), f[0]))
		cmd = strings.TrimSpace(strings.TrimPrefix(cmd, f[1]))
		out = append(out, procInfo{PID: pid, PPID: ppid, Cmd: cmd})
	}
	if len(out) == 0 {
		return nil, errors.New("进程快照为空或无法解析")
	}
	return out, nil
}

// descendants 返回 root 的全部后代（不含 root 自己）。
func descendants(all []procInfo, root int) []procInfo {
	kids := map[int][]procInfo{}
	for _, p := range all {
		kids[p.PPID] = append(kids[p.PPID], p)
	}
	var out []procInfo
	seen := map[int]bool{root: true}
	queue := []int{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, k := range kids[cur] {
			if seen[k.PID] {
				continue
			}
			seen[k.PID] = true
			out = append(out, k)
			queue = append(queue, k.PID)
		}
	}
	return out
}

// survivors 返回 tracked 里在 now 快照中仍然存在的进程。pid 相同还要命令行相同才算同一个进程（pid 可能被复用）。
func survivors(tracked, now []procInfo) []procInfo {
	cur := map[int]string{}
	for _, p := range now {
		cur[p.PID] = p.Cmd
	}
	var out []procInfo
	for _, t := range tracked {
		if cmd, ok := cur[t.PID]; ok && cmd == t.Cmd {
			out = append(out, t)
		}
	}
	return out
}

func describe(ps []procInfo) string {
	parts := make([]string, 0, len(ps))
	for _, p := range ps {
		c := p.Cmd
		if len(c) > 80 {
			c = c[:80] + "…"
		}
		parts = append(parts, fmt.Sprintf("%d(%s)", p.PID, c))
	}
	return strings.Join(parts, ", ")
}

// runCLIDir 与 runCLI 相同，但指定工作目录（构建用）。
func runCLIDir(env []string, dir string, timeout time.Duration, bin string, args ...string) (stdout, stderr string, code int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.Dir = env, dir
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	runErr := cmd.Run()
	if runErr == nil {
		return so.String(), se.String(), 0, nil
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		return so.String(), se.String(), ee.ExitCode(), nil
	}
	return so.String(), se.String(), -1, fmt.Errorf("运行 %s %v: %w", filepath.Base(bin), args, runErr)
}
