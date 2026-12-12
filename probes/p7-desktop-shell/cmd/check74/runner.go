package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/memsample"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/shellcore"
)

const (
	readyTimeout = 90 * time.Second // 等 first-screen 事件（含需要拉起内核的情况）
	memSamples   = 5                // 每种场景采样几次，取合计的中位数
)

type runner struct {
	shellBin, daemonBin, dir, instance string
	runs                               int
	settle                             time.Duration
}

// proc 是被测量程序拉起的外壳进程。
type proc struct {
	cmd    *exec.Cmd
	exited chan struct{}
}

func (r *runner) scenarioDir(name string) (string, error) {
	d := filepath.Join(r.dir, name)
	_ = os.RemoveAll(d)
	return d, os.MkdirAll(d, 0o700)
}

// startShell 拉起外壳并返回启动前的时刻（冷启动的起点：进程启动之前，含进程创建本身的开销）。
func (r *runner) startShell(dir string, extra ...string) (*proc, time.Time, error) {
	args := append([]string{"--state-dir", dir, "--daemon-bin", r.daemonBin, "--instance-id", r.instance,
		"--daemon-arg=--interval=1s", "--daemon-arg=--max-lifetime=30m"}, extra...)
	out, err := os.OpenFile(filepath.Join(dir, "shell.out"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, time.Time{}, err
	}
	cmd := exec.Command(r.shellBin, args...)
	cmd.Env = childEnv(dir)
	cmd.Stdout, cmd.Stderr = out, out
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		_ = out.Close()
		return nil, t0, err
	}
	p := &proc{cmd: cmd, exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); _ = out.Close(); close(p.exited) }()
	return p, t0, nil
}

func (p *proc) stop() {
	select {
	case <-p.exited:
	default:
		_ = p.cmd.Process.Kill()
		select {
		case <-p.exited:
		case <-time.After(15 * time.Second):
		}
	}
}

// waitEvent 等外壳（按 pid 区分）写出指定事件，返回事件自己的时间戳（外壳写的，不是轮询到的时刻）。
func waitEvent(dir string, p *proc, name string, timeout time.Duration) (time.Time, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-p.exited:
			return time.Time{}, fmt.Errorf("外壳在 %s 事件之前退出：%s", name, tail(dir))
		default:
		}
		if evs, err := shellcore.ReadEvents(dir); err == nil { // 读到写了一半的行时重试
			for _, e := range evs {
				if e["event"] == name && e["pid"] == float64(p.cmd.Process.Pid) {
					ts, _ := e["ts"].(string)
					return time.Parse(time.RFC3339Nano, ts)
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Time{}, fmt.Errorf("%s 内没有等到 %s 事件：%s", timeout, name, tail(dir))
}

// killDaemon 结束 dir 下 api.json 指向的内核并删掉状态文件（模拟“内核未运行”的干净状态）。
func killDaemon(dir string) {
	if st, err := apistate.Read(dir); err == nil {
		if p, err := os.FindProcess(st.PID); err == nil {
			_ = p.Kill()
			_ = p.Release()
		}
		time.Sleep(500 * time.Millisecond)
	}
	_ = os.Remove(filepath.Join(dir, apistate.FileName))
}

// startDaemon 直接拉起 mock-daemon（“内核已运行”场景的前置条件），等到 api.json 出现。
func (r *runner) startDaemon(dir string) error {
	cmd := exec.Command(r.daemonBin, "--state-dir", dir, "--max-lifetime", "30m", "--interval", "1s")
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if _, err := apistate.Read(dir); err == nil {
			return nil
		}
	}
	_ = cmd.Process.Kill()
	return fmt.Errorf("mock-daemon 30 秒内没有写出 %s", apistate.FileName)
}

// coldStarts 测 runs+1 次外壳启动到首屏：第 1 次（含 WebView 用户数据初始化）单独返回；spawn 为 true 时每次先让内核处于未运行状态。
func (r *runner) coldStarts(name string, spawn bool) (first time.Duration, ds []time.Duration, err error) {
	dir, err := r.scenarioDir(name)
	if err != nil {
		return 0, nil, err
	}
	if !spawn {
		if err = r.startDaemon(dir); err != nil {
			return 0, nil, err
		}
	}
	defer killDaemon(dir)
	for i := 0; i <= r.runs; i++ {
		if spawn {
			killDaemon(dir)
		}
		p, t0, err := r.startShell(dir)
		if err != nil {
			return first, ds, err
		}
		ts, err := waitEvent(dir, p, "first-screen", readyTimeout)
		p.stop()
		if err != nil {
			return first, ds, err
		}
		d := ts.Sub(t0)
		if i == 0 {
			first = d
		} else {
			ds = append(ds, d)
		}
		time.Sleep(time.Second) // 让 WebView 辅助进程随外壳退出，下一次不受上一次残留影响
	}
	return first, ds, nil
}

// memory 测一种场景的内存：启动外壳、等首屏；after 非空时等该事件（关窗）；再稳定 settle 后采样 memSamples 次取合计的中位数。
func (r *runner) memory(name string, after string, extra ...string) (*memResult, *memResult, error) {
	dir, err := r.scenarioDir(name)
	if err != nil {
		return nil, nil, err
	}
	p, _, err := r.startShell(dir, extra...)
	if err != nil {
		return nil, nil, err
	}
	defer killDaemon(dir)
	defer p.stop()
	if _, err = waitEvent(dir, p, "first-screen", readyTimeout); err != nil {
		return nil, nil, err
	}
	if after != "" {
		if _, err = waitEvent(dir, p, after, 60*time.Second); err != nil {
			return nil, nil, err
		}
	}
	time.Sleep(r.settle)
	var ss []memsample.Sample
	for i := 0; i < memSamples; i++ {
		s, err := memsample.Tree(p.cmd.Process.Pid)
		s = withoutDaemon(s)
		if err != nil {
			return nil, nil, err
		}
		ss = append(ss, s)
		time.Sleep(2 * time.Second)
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].Bytes < ss[j].Bytes })
	res := &memResult{sample: ss[len(ss)/2], samples: len(ss)}
	var daemon *memResult
	if st, err := apistate.Read(dir); err == nil {
		if ds, err := memsample.TreeOnly(st.PID); err == nil { // 不并入外壳的 WebKit XPC 进程（macOS）
			daemon = &memResult{sample: ds, samples: 1}
		}
	}
	return res, daemon, nil
}

func (r *runner) run() measurement {
	m := measurement{runs: r.runs, errs: map[string]string{}}
	note := func(k string, err error) {
		if err != nil {
			m.errs[k] = err.Error()
		}
	}
	var err error
	m.coldWarmFirst, m.coldWarm, err = r.coldStarts("cold-warm", false)
	note("cold-warm", err)
	_, m.coldSpawn, err = r.coldStarts("cold-spawn", true)
	note("cold-spawn", err)
	m.idle, m.daemon, err = r.memory("idle", "", "--close-mode", "destroy")
	note("idle", err)
	m.trayDestroy, _, err = r.memory("tray-destroy", "window-destroyed", "--close-mode", "destroy", "--close-window-after", "3s")
	note("tray-destroy", err)
	m.trayHide, _, err = r.memory("tray-hide", "window-hidden", "--close-mode", "hide", "--close-window-after", "3s")
	note("tray-hide", err)
	return m
}

// childEnv 把 GTK / WebKit 的数据目录重定向到工作目录里，不写真实用户目录（WebView2 的数据目录由外壳按 state-dir 设置）。
func childEnv(dir string) []string {
	if runtime.GOOS == "windows" {
		return os.Environ()
	}
	x := filepath.Join(dir, "xdg")
	return append(os.Environ(), "XDG_DATA_HOME="+x+"/data", "XDG_CACHE_HOME="+x+"/cache", "XDG_CONFIG_HOME="+x+"/config")
}

// tail 取外壳输出的末尾，失败时用于定位问题。
func tail(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "shell.out"))
	if err != nil || len(raw) == 0 {
		return "shell.out 为空"
	}
	s := string(raw)
	if len(s) > 400 {
		s = s[len(s)-400:]
	}
	return "shell.out: " + s
}

// withoutDaemon 把 mock-daemon 从进程树合计里去掉：外壳拉起的内核在进程表里是外壳的子进程，但内核不属于外壳的资源占用
// （正式内核是独立的常驻进程，Issue 要求外壳内存只算“外壳进程及其全部 WebView 子进程”；内核另记一行）。
func withoutDaemon(s memsample.Sample) memsample.Sample {
	out := s
	out.Bytes, out.Procs, out.Detail = 0, 0, nil
	for _, p := range s.Detail {
		if strings.Contains(p.Name, "mock-daemon") {
			continue
		}
		out.Bytes += p.Bytes
		out.Procs++
		out.Detail = append(out.Detail, p)
	}
	return out
}
