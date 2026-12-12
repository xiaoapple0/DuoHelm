// check72 是探针 P7 验证项 7.2（同源代理与服务端流）的自动化检查：用真实构建出的外壳与 mock-daemon，
// 让页面在真实 WebView 里订阅 WatchEvents，期间定时注入“同实例断流”与“实例崩溃”，
// 最后按 Issue 的量化门槛判定页面上报的结果。用法见 ../../README.md。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/memsample"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/mockdaemon"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/shellcore"
)

func main() {
	shellBin := flag.String("shell-bin", "", "外壳可执行文件（必填）")
	daemonBin := flag.String("daemon-bin", "", "mock-daemon 可执行文件（必填）")
	workDir := flag.String("work-dir", "", "工作目录（必填，须为临时目录）")
	summary := flag.String("summary", "", "把 Markdown 结果表追加写入该文件（如 $GITHUB_STEP_SUMMARY）")
	duration := flag.Duration("duration", 20*time.Minute, "长流持续时间（Issue 要求真机 ≥ 5.5 小时；工作流默认 20 分钟的缩短版）")
	interval := flag.Duration("interval", time.Second, "mock-daemon 的推送间隔")
	dropEvery := flag.Duration("drop-every", 2*time.Minute, "每隔多久经调试接口中断一次当前的流（同一实例内的中断）；0 表示不注入")
	crashAfter := flag.Duration("crash-after", 7*time.Minute, "mock-daemon 每个实例存活多久后自行崩溃（外壳每次拉起都带这个参数）；0 表示不崩溃")
	sampleEvery := flag.Duration("sample-every", time.Minute, "多久采样一次外壳总内存（Issue 长流为 5 分钟；缩短版用更短的间隔）")
	proxyMode := flag.String("proxy-mode", "auto", "传给外壳的 --proxy-mode")
	recordOnly := flag.Bool("record-only", false, "只记录不判定：FAIL 降级为 INFO（用于记录“Wails 自定义协议在 Windows 上缓冲流式响应”这类已知发现）")
	flag.Parse()
	if *shellBin == "" || *daemonBin == "" || *workDir == "" || *duration <= 0 || *interval < 10*time.Millisecond || *sampleEvery <= 0 {
		fmt.Fprintln(os.Stderr, "必须指定 --shell-bin、--daemon-bin、--work-dir，且 duration / interval / sample-every 必须为正")
		os.Exit(2)
	}
	abs := func(p string) string { a, _ := filepath.Abs(p); return a }
	r := &runner{shellBin: abs(*shellBin), daemonBin: abs(*daemonBin), dir: filepath.Join(abs(*workDir), "stream"),
		duration: *duration, interval: *interval, dropEvery: *dropEvery, crashAfter: *crashAfter, sampleEvery: *sampleEvery, proxyMode: *proxyMode, recordOnly: *recordOnly}
	rs := r.run()
	title := fmt.Sprintf("7.2 同源代理与服务端流（%s，proxy-mode=%s，%s）", runtime.GOOS, *proxyMode, *duration)
	out := table(title, rs)
	fmt.Print(out)
	if *summary != "" {
		if f, err := os.OpenFile(*summary, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(out + "\n")
			_ = f.Close()
		}
	}
	if n := failed(rs); n > 0 {
		fmt.Fprintf(os.Stderr, "%d 项 FAIL\n", n)
		os.Exit(1)
	}
}

type runner struct {
	shellBin, daemonBin, dir                  string
	duration, interval, dropEvery, crashAfter time.Duration
	sampleEvery                               time.Duration
	proxyMode                                 string
	recordOnly                                bool

	mu      sync.Mutex
	samples []memsample.Sample
	states  []apistate.State // 见过的全部内核，结束时统一回收
	kill    func(pid int)    // 测试注入；nil 表示真的结束进程
}

func (r *runner) noteState(st apistate.State) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.states {
		if s == st {
			return
		}
	}
	r.states = append(r.states, st)
}

func (r *runner) run() []result {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return []result{{"7.2-run", "准备工作目录", fail, err.Error()}}
	}
	out, err := os.OpenFile(filepath.Join(r.dir, "shell.out"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return []result{{"7.2-run", "准备工作目录", fail, err.Error()}}
	}
	defer func() { _ = out.Close() }()
	args := []string{"--state-dir", r.dir, "--daemon-bin", r.daemonBin, "--instance-id", fmt.Sprintf("com.duohelm.probe.p7check72.p%d", os.Getpid()),
		"--proxy-mode", r.proxyMode, "--page-report", "5s",
		"--daemon-arg=--interval=" + r.interval.String(), "--daemon-arg=--max-lifetime=" + (r.duration + 15*time.Minute).String()}
	if r.crashAfter > 0 {
		args = append(args, "--daemon-arg=--crash-after="+r.crashAfter.String())
	}
	cmd := exec.Command(r.shellBin, args...)
	cmd.Env = childEnv(r.dir)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return []result{{"7.2-run", "启动外壳", fail, err.Error()}}
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	defer r.cleanup(cmd, exited)

	start := time.Now()
	var o observed
	o.mode, o.duration, o.interval, o.crashAfter, o.recordOnly = r.proxyMode, r.duration, r.interval, r.crashAfter, r.recordOnly
	nextDrop, nextSample := start.Add(r.dropEvery), start
	end := start.Add(r.duration)
	for time.Now().Before(end) {
		select {
		case <-exited:
			o.shellExitedEarly = fmt.Sprintf("外壳在运行 %s 后意外退出：%s", time.Since(start).Round(time.Second), tail(r.dir))
		case <-time.After(time.Second):
		}
		if o.shellExitedEarly != "" {
			break
		}
		if st, err := apistate.Read(r.dir); err == nil {
			r.noteState(st)
		}
		if now := time.Now(); !now.Before(nextSample) {
			nextSample = now.Add(r.sampleEvery)
			if s, err := memsample.Tree(cmd.Process.Pid); err == nil {
				r.mu.Lock()
				r.samples = append(r.samples, s)
				r.mu.Unlock()
			}
		}
		if r.dropEvery > 0 && !time.Now().Before(nextDrop) {
			nextDrop = time.Now().Add(r.dropEvery)
			o.drops++
			if n := r.dropStreams(); n > 0 {
				o.effective++
			}
		}
	}
	time.Sleep(6 * time.Second) // 等页面最后一次上报（间隔 5 秒）
	r.collect(&o)
	return append(verdict(o), r.cleanupResult(cmd, exited)...)
}

// collect 从事件日志读出页面上报与外壳的行为，并计算内存判定。
func (r *runner) collect(o *observed) {
	evs, err := shellcore.ReadEvents(r.dir)
	if err != nil {
		o.shellExitedEarly = "读事件日志失败: " + err.Error()
		return
	}
	for _, e := range evs {
		switch e["event"] {
		case "daemon-spawn":
			o.spawns++
		case "loopback-entry":
			o.loopbackSecFetch = fmt.Sprintf("WebView 首次导航实测 Sec-Fetch-Site=%v、Sec-Fetch-Mode=%v、Sec-Fetch-Dest=%v", e["sec_fetch_site"], e["sec_fetch_mode"], e["sec_fetch_dest"])
		case "page-report":
			o.reports++
			if e["token_visible"] == true {
				o.tokenVisible = true
			}
			stats, _ := e["stats"].(map[string]any)
			switch e["kind"] {
			case "stats":
				o.stats = stats
				o.pageOrigin, _ = stats["origin"].(string)
				o.userAgent, _ = stats["userAgent"].(string)
			case "crossorigin":
				o.crossorigin = stats
			}
		}
	}
	r.mu.Lock()
	samples := append([]memsample.Sample(nil), r.samples...)
	r.mu.Unlock()
	o.mem = memsample.Evaluate(samples, time.Now().Add(-r.duration-6*time.Second), r.duration)
	o.memMedianMB = float64(memsample.Median(samples)) / (1 << 20)
	o.memMetric = "未知"
	if len(samples) > 0 {
		o.memMetric = samples[len(samples)-1].Metric
		if p := samples[len(samples)-1].Procs; p > 0 {
			o.memMetric += fmt.Sprintf("（%d 个进程）", p)
		}
	}
}

// dropStreams 经调试接口中断当前所有流，返回被中断的条数（用当前 api.json 里的地址与 Token）。
func (r *runner) dropStreams() int {
	st, err := apistate.Read(r.dir)
	if err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+st.Addr+mockdaemon.DropStreamsPath, bytes.NewReader([]byte("{}")))
	if err != nil {
		return 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+st.Token)
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct{ Dropped int }
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &out) != nil {
		return 0
	}
	return out.Dropped
}

func (r *runner) cleanup(cmd *exec.Cmd, exited <-chan struct{}) {
	select {
	case <-exited:
	default:
		_ = cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
		}
	}
	// 外壳已退出，不会再拉起新内核；此时再读一次 api.json：最后一个内核可能恰好在最后一次轮询之后才启动
	// （CI 上 --crash-after 与运行结束同刻时真实发生过：该实例没被记录，清理漏掉它，成了残留进程）。
	if st, err := apistate.Read(r.dir); err == nil {
		r.noteState(st)
	}
	r.mu.Lock()
	states := append([]apistate.State(nil), r.states...)
	r.mu.Unlock()
	for _, st := range states {
		if daemonAlive(st) {
			r.killPID(st.PID)
		}
	}
}

// killPID 结束一个内核进程；kill 字段让测试可以替换成记录调用。
func (r *runner) killPID(pid int) {
	if r.kill != nil {
		r.kill(pid)
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
		_ = p.Release()
	}
}

// cleanupResult 核对外壳与全部内核都已退出（WebView 辅助进程不在判定范围，口径同 check71）。
func (r *runner) cleanupResult(cmd *exec.Cmd, exited <-chan struct{}) []result {
	r.cleanup(cmd, exited)
	var left []string
	select {
	case <-exited:
	default:
		left = append(left, "外壳")
	}
	r.mu.Lock()
	states := append([]apistate.State(nil), r.states...)
	r.mu.Unlock()
	deadline := time.Now().Add(15 * time.Second)
	for _, st := range states {
		for daemonAlive(st) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if daemonAlive(st) {
			left = append(left, fmt.Sprintf("内核 pid %d", st.PID))
		}
	}
	if len(left) > 0 {
		return []result{{"7.2-cleanup", "结束时无残留外壳与内核进程", fail, "仍存活: " + strings.Join(left, ", ")}}
	}
	return []result{{"7.2-cleanup", "结束时无残留外壳与内核进程", pass, fmt.Sprintf("回收 1 个外壳、%d 个内核实例，全部已退出", len(states))}}
}

func daemonAlive(st apistate.State) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, err := shellcore.Probe(ctx, st)
	return err == nil
}

// childEnv 把 GTK / WebKit 的数据目录重定向到工作目录里，不写真实用户目录（WebView2 的数据目录由外壳按 state-dir 设置）。
func childEnv(dir string) []string {
	if runtime.GOOS == "windows" {
		return os.Environ()
	}
	x := filepath.Join(dir, "xdg")
	return append(os.Environ(), "XDG_DATA_HOME="+x+"/data", "XDG_CACHE_HOME="+x+"/cache", "XDG_CONFIG_HOME="+x+"/config")
}

// tail 取事件名序列与外壳输出的末尾，失败时用于定位问题。
func tail(dir string) string {
	var parts []string
	if evs, err := shellcore.ReadEvents(dir); err == nil {
		start := 0
		if len(evs) > 12 {
			start = len(evs) - 12
		}
		var names []string
		for _, e := range evs[start:] {
			names = append(names, fmt.Sprint(e["event"]))
		}
		parts = append(parts, "最近事件="+strings.Join(names, ","))
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "shell.out")); err == nil && len(raw) > 0 {
		s := strings.TrimSpace(string(raw))
		if len(s) > 400 {
			s = s[len(s)-400:]
		}
		parts = append(parts, "shell.out: "+s)
	}
	return strings.Join(parts, "; ")
}
