package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/shellcore"
)

const (
	readyTimeout = 90 * time.Second // 冷启动 WebView 的 runner 可能很慢
	exitTimeout  = 30 * time.Second
)

type proc struct {
	cmd    *exec.Cmd
	exited chan struct{}
	code   int // 退出码；只在 exited 关闭之后才能读（Wait 协程在关闭前写入）
}

func (p *proc) alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// exitCode 返回退出码；进程尚未退出时返回 -1。不直接读 cmd.ProcessState：Wait 协程可能正在写它。
func (p *proc) exitCode() int {
	if p.alive() {
		return -1
	}
	return p.code
}

type checker struct {
	shellBin, daemonBin, root string
	results                   []result
	procs                     []*proc          // 所有拉起过的外壳，结束时统一回收
	daemons                   []apistate.State // 所有见过的内核，结束时统一回收并核对无残留
	n                         int
}

func (c *checker) add(id, name string, st status, format string, a ...any) {
	c.results = append(c.results, result{id, name, st, fmt.Sprintf(format, a...)})
}

// scenarioDir 返回一个全新的 state-dir 与单实例标识（各场景互不干扰，也不与真实运行的外壳冲突）。
func (c *checker) scenarioDir(name string) (dir, id string) {
	c.n++
	dir = filepath.Join(c.root, fmt.Sprintf("%02d-%s", c.n, name))
	return dir, instanceID(os.Getpid(), c.n)
}

// childEnv 把 GTK / WebKit 的数据目录重定向到工作目录里，不写真实用户目录（Windows 的 WebView2 数据目录由外壳按 state-dir 设置）。
func (c *checker) childEnv(dir string) []string {
	if runtime.GOOS == "windows" {
		return os.Environ()
	}
	x := filepath.Join(dir, "xdg")
	return append(os.Environ(), "XDG_DATA_HOME="+x+"/data", "XDG_CACHE_HOME="+x+"/cache", "XDG_CONFIG_HOME="+x+"/config")
}

func (c *checker) shellArgs(dir, id string, extra ...string) []string {
	return append([]string{"--state-dir", dir, "--daemon-bin", c.daemonBin, "--instance-id", id}, extra...)
}

// startShell 启动外壳进程（POSIX 上自成进程组，见 plat_unix.go），标准输出与错误写到 state-dir 下的文件。
func (c *checker) startShell(dir, id string, extra ...string) (*proc, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	out, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("shell-%d.out", len(c.procs))), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Close() }()
	cmd := exec.Command(c.shellBin, c.shellArgs(dir, id, extra...)...)
	cmd.Env = c.childEnv(dir)
	cmd.Stdout, cmd.Stderr = out, out
	prepShell(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		p.code = cmd.ProcessState.ExitCode() // Wait 返回后 ProcessState 才有效；close 之前写入，读方等 exited 关闭后再读
		close(p.exited)
	}()
	c.procs = append(c.procs, p)
	return p, nil
}

func (p *proc) waitExit(d time.Duration) bool {
	select {
	case <-p.exited:
		return true
	case <-time.After(d):
		return false
	}
}

// waitDaemon 等外壳把内核拉起（或复用）并可连接；外壳提前退出则立即失败，并附上它的输出尾部。
func (c *checker) waitDaemon(dir string, sh *proc) (apistate.State, error) {
	deadline := time.Now().Add(readyTimeout)
	for time.Now().Before(deadline) {
		if st, err := apistate.Read(dir); err == nil {
			if _, err := shellcore.Probe(context.Background(), st); err == nil {
				c.noteDaemon(st)
				return st, nil
			}
		}
		if sh != nil && !sh.alive() {
			return apistate.State{}, fmt.Errorf("外壳在内核就绪前退出（exit=%d）：%s", sh.exitCode(), tail(dir))
		}
		time.Sleep(100 * time.Millisecond)
	}
	return apistate.State{}, fmt.Errorf("%s 内未见可连接的内核：%s", readyTimeout, tail(dir))
}

func (c *checker) noteDaemon(st apistate.State) {
	for _, d := range c.daemons {
		if d == st {
			return
		}
	}
	c.daemons = append(c.daemons, st)
}

// tail 取 state-dir 下事件日志与外壳输出的末尾，失败时用于定位是 GUI 起不来还是脱离失败。
func tail(dir string) string {
	var parts []string
	if evs, err := shellcore.ReadEvents(dir); err == nil {
		var names []string
		for _, e := range evs {
			names = append(names, fmt.Sprint(e["event"]))
		}
		parts = append(parts, "events="+strings.Join(names, ","))
	}
	outs, _ := filepath.Glob(filepath.Join(dir, "shell-*.out"))
	for _, o := range outs {
		if raw, err := os.ReadFile(o); err == nil && len(raw) > 0 {
			s := strings.TrimSpace(string(raw))
			if len(s) > 400 {
				s = s[len(s)-400:]
			}
			parts = append(parts, filepath.Base(o)+": "+s)
		}
	}
	return strings.Join(parts, "; ")
}

func daemonAlive(st apistate.State) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, err := shellcore.Probe(ctx, st)
	return err == nil
}

// eventCount 统计事件日志里某类事件的条数。
func eventCount(dir, event string) int {
	evs, _ := shellcore.ReadEvents(dir)
	n := 0
	for _, e := range evs {
		if e["event"] == event {
			n++
		}
	}
	return n
}

func eventField(dir, event, field string) string {
	evs, _ := shellcore.ReadEvents(dir)
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i]["event"] == event {
			return fmt.Sprint(evs[i][field])
		}
	}
	return ""
}

// waitEvent 等到某类事件至少出现 n 次。
func waitEvent(dir, event string, n int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if eventCount(dir, event) >= n {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// cleanup 回收全部外壳与内核并核对无残留（验收：测试结束无残留子进程）。
func (c *checker) cleanup() {
	for _, p := range c.procs {
		if p.alive() {
			_ = p.cmd.Process.Kill()
			p.waitExit(10 * time.Second)
		}
	}
	var left []string
	for i, p := range c.procs {
		if p.alive() {
			left = append(left, fmt.Sprintf("外壳#%d", i))
		}
	}
	for _, st := range c.daemons {
		if daemonAlive(st) {
			killPID(st.PID)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for _, st := range c.daemons {
		for daemonAlive(st) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if daemonAlive(st) {
			left = append(left, fmt.Sprint(st.PID))
		}
	}
	if len(left) > 0 {
		c.add("7.1-cleanup", "结束时无残留外壳与内核进程", fail, "仍存活的进程: %s", strings.Join(left, ","))
		return
	}
	c.add("7.1-cleanup", "结束时无残留外壳与内核进程", pass, "回收 %d 个外壳、%d 个内核，全部已退出", len(c.procs), len(c.daemons))
}

// instanceID 生成单实例标识。Wails 在 Linux 上把它用作 D-Bus 名字的一部分：每个以 "." 分隔的元素
// 必须以字母或下划线开头、只含字母数字与下划线（CI 实测：元素以数字开头——如纯 pid——会让外壳启动即报错退出）。
func instanceID(pid, n int) string {
	return fmt.Sprintf("com.duohelm.probe.p7check.p%d.n%d", pid, n)
}
