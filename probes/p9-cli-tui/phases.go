package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// config 是一次运行的配置（已校验）。
type config struct {
	Bin          string // duohelm 二进制的绝对路径
	WorkDir      string // 工作目录（数据目录、日志、tmux 工作目录都在其下）
	Strict       bool   // 要求的外部工具（dpkg-query、jq、tmux、ssh）缺失记为 FAIL 而不是 SKIP
	Terms        []string
	RequireTerms map[string]bool // 失败会让探针失败的 TERM；其余 TERM 的失败只记 WARN
	SSHHost      string
	Out          *os.File // 失败转储的去向
}

const (
	cmdTimeout      = 20 * time.Second
	daemonReadyWait = 30 * time.Second
	daemonStopWait  = 30 * time.Second
	idleSettle      = 2 * time.Second // daemon 就绪后等多久再取“空闲”内存
)

// bringUp 启动 daemon 并等到控制 API 可用（status 退出码 0）。dir 是该次启动专用的目录。
func bringUp(ctx context.Context, bin, dir string) (*daemon, string, time.Duration, error) {
	d, dataDir, err := startDaemon(bin, dir)
	if err != nil {
		return nil, "", 0, err
	}
	probe := cliRunner(ctx, bin, dataDir, cmdTimeout)
	took, err := d.waitReady(ctx, daemonReadyWait, func() bool {
		r := probe("status")
		return r.Err == nil && r.Code == 0
	})
	if err != nil {
		d.kill()
		return nil, "", 0, err
	}
	return d, dataDir, took, nil
}

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func osRelease() string {
	for _, ln := range strings.Split(readFile("/etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(ln, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return "未知"
}

// envChecks 是两个阶段共用的环境检查：普通用户、无图形会话变量、无图形库包。
func envChecks(ctx context.Context, cfg config, rep *report, phase string) {
	if os.Geteuid() == 0 {
		rep.add(phase+".user", "以普通用户运行（非 root）", fail, "euid=0")
	} else {
		rep.add(phase+".user", "以普通用户运行（非 root）", pass, fmt.Sprintf("uid=%d", os.Geteuid()))
	}
	if g := graphicsEnv(os.Environ()); len(g) > 0 {
		rep.add(phase+".no-display", "没有图形会话环境变量", fail, "已设置 "+strings.Join(g, ", "))
	} else {
		rep.add(phase+".no-display", "没有图形会话环境变量", pass, "DISPLAY / WAYLAND_DISPLAY 均未设置")
	}
	dq, err := exec.LookPath("dpkg-query")
	if !rep.need(phase+".no-graphics-pkgs", "没有安装任何 X11 / Wayland / GTK / Qt / WebKit 等图形库包", err == nil, "没有 dpkg-query，无法列出已安装的包（非 Debian 系）", cfg.Strict) {
		return
	}
	r := runCmd(ctx, cmdTimeout, nil, nil, dq, "-W", "-f", "${Package}\n")
	if r.Err != nil || r.Code != 0 {
		rep.add(phase+".no-graphics-pkgs", "没有安装任何 X11 / Wayland / GTK / Qt / WebKit 等图形库包", fail, "dpkg-query 失败："+describe(r))
		return
	}
	pkgs := graphicsPackages(r.Stdout)
	total := len(strings.Fields(r.Stdout))
	if len(pkgs) > 0 {
		rep.add(phase+".no-graphics-pkgs", "没有安装任何 X11 / Wayland / GTK / Qt / WebKit 等图形库包", fail, "发现："+strings.Join(pkgs, ", "))
		return
	}
	rep.add(phase+".no-graphics-pkgs", "没有安装任何 X11 / Wayland / GTK / Qt / WebKit 等图形库包", pass, fmt.Sprintf("共 %d 个已安装的包，无命中", total))
}

// runCLIPhase 是阶段一：静态链接核对 + 普通用户运行 daemon 与 CLI 全流程 + 实测数值。
func runCLIPhase(ctx context.Context, cfg config, rep *report) {
	const p = "cli"
	rep.addEnv("系统", osRelease())
	rep.addEnv("内核", strings.TrimSpace(readFile("/proc/sys/kernel/osrelease")))
	rep.addEnv("架构", runtime.GOARCH)
	envChecks(ctx, cfg, rep, "env")

	// 二进制：静态链接、CGO 关闭、大小。
	if detail, err := checkStaticELF(cfg.Bin); err != nil {
		rep.add("bin.static", "二进制是静态链接（无 PT_INTERP、无 DT_NEEDED）", fail, err.Error())
	} else {
		rep.add("bin.static", "二进制是静态链接（无 PT_INTERP、无 DT_NEEDED）", pass, detail)
	}
	if gv, cgo, err := goBuildInfo(cfg.Bin); err != nil {
		rep.add("bin.cgo", "构建信息：CGO_ENABLED=0", fail, "读取构建信息失败: "+err.Error())
	} else {
		rep.addEnv("Go（构建 duohelm 的版本）", gv)
		if cgo != "0" {
			rep.add("bin.cgo", "构建信息：CGO_ENABLED=0", fail, fmt.Sprintf("CGO_ENABLED=%q", cgo))
		} else {
			rep.add("bin.cgo", "构建信息：CGO_ENABLED=0", pass, gv)
		}
	}
	if st, err := os.Stat(cfg.Bin); err == nil {
		rep.addMetric("duohelm 二进制大小", fmt.Sprintf("%d 字节（%.1f MiB）", st.Size(), float64(st.Size())/(1<<20)), "")
	}

	dir := filepath.Join(cfg.WorkDir, "cli")
	d, dataDir, took, err := bringUp(ctx, cfg.Bin, dir)
	if err != nil {
		rep.add(p+".daemon-up", "普通用户启动 daemon（空插件目录）并就绪", fail, err.Error())
		return
	}
	defer d.kill()
	rep.add(p+".daemon-up", "普通用户启动 daemon（空插件目录）并就绪", pass, fmt.Sprintf("pid %d", d.pid()))
	rep.addMetric("daemon 启动到 status 可用", took.Round(time.Millisecond).String(), "含轮询间隔 50 ms")

	// 空闲内存与共享库映射：就绪后稍等，让启动期分配稳定。
	select {
	case <-ctx.Done():
	case <-time.After(idleSettle):
	}
	procDir := fmt.Sprintf("/proc/%d", d.pid())
	if kb, err := procStatusKB(readFile(procDir+"/status"), "VmRSS"); err != nil {
		rep.add("daemon.rss", "读取 daemon 空闲 RSS", fail, err.Error())
	} else {
		rep.addMetric("daemon 空闲 RSS", fmt.Sprintf("%.1f MiB（%d kB）", float64(kb)/1024, kb), fmt.Sprintf("就绪后 %s，空插件目录", idleSettle))
	}
	if maps := readFile(procDir + "/maps"); maps == "" {
		rep.add("daemon.no-so", "daemon 进程没有映射任何共享库（/proc/PID/maps 无 .so）", fail, "读取 maps 失败或为空")
	} else if so := sharedObjects(maps); len(so) > 0 {
		rep.add("daemon.no-so", "daemon 进程没有映射任何共享库（/proc/PID/maps 无 .so）", fail, strings.Join(so, ", "))
	} else {
		rep.add("daemon.no-so", "daemon 进程没有映射任何共享库（/proc/PID/maps 无 .so）", pass, "")
	}

	raw := func(args ...string) cmdResult { return runCmd(ctx, cmdTimeout, nil, nil, cfg.Bin, args...) }
	emptyDir := filepath.Join(dir, "empty-data")
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		rep.add(p+".setup", "准备空数据目录", fail, err.Error())
		return
	}
	out := runCLIFlow(raw, cliRunner(ctx, cfg.Bin, dataDir, cmdTimeout), cliRunner(ctx, cfg.Bin, emptyDir, cmdTimeout), rep)
	if len(out.statusMs) > 0 {
		rep.addMetric("CLI 单次命令耗时（status，含拨号与一次 RPC）", fmt.Sprintf("中位 %s，最小 %s，最大 %s", median(out.statusMs).Round(time.Millisecond), slices.Min(out.statusMs).Round(time.Millisecond), slices.Max(out.statusMs).Round(time.Millisecond)), fmt.Sprintf("%d 次", len(out.statusMs)))
	}
	jqChecks(ctx, cfg, rep, out)
	if kb, err := procStatusKB(readFile(procDir+"/status"), "VmHWM"); err == nil {
		rep.addMetric("daemon RSS 峰值（跑完 CLI 全流程后）", fmt.Sprintf("%.1f MiB（%d kB）", float64(kb)/1024, kb), "VmHWM")
	}

	code, err := d.stop(daemonStopWait)
	switch {
	case err != nil:
		rep.add(p+".daemon-stop", "SIGTERM 后 daemon 有序停机（退出码 0）", fail, err.Error())
	case code != 0:
		rep.add(p+".daemon-stop", "SIGTERM 后 daemon 有序停机（退出码 0）", fail, fmt.Sprintf("退出码 %d；日志：%s", code, d.logTail(400)))
	default:
		rep.add(p+".daemon-stop", "SIGTERM 后 daemon 有序停机（退出码 0）", pass, "")
	}
	// 停机后 CLI 必须报“无法连接内核”（退出码 3）：状态文件已被删除或 Token 已失效。
	r := cliRunner(ctx, cfg.Bin, dataDir, cmdTimeout)("status")
	rep.verdict(p+".after-stop", "daemon 停机后 status 退出码 3", judge(r, 3, nil))
}

// jqChecks 把各份 --json 输出交给 jq：`jq -e <过滤式>`。jq 不存在时 SKIP（-strict 下 FAIL）。
func jqChecks(ctx context.Context, cfg config, rep *report, out *cliOutcome) {
	jq, err := exec.LookPath("jq")
	if !rep.need("cli.jq", "--json 输出经 jq 校验", err == nil, "没有 jq", cfg.Strict) {
		return
	}
	var bad []string
	for name, filter := range jqFilters {
		in := out.jsonOut[name]
		r := runCmd(ctx, cmdTimeout, nil, strings.NewReader(in), jq, "-e", filter)
		if r.Err != nil || r.Code != 0 {
			bad = append(bad, fmt.Sprintf("%s: jq 退出码 %d %s", name, r.Code, tail(r.Stderr, 120)))
		}
	}
	if len(bad) > 0 {
		slices.Sort(bad)
		rep.add("cli.jq", "--json 输出经 jq 校验", fail, strings.Join(bad, "；"))
		return
	}
	v := runCmd(ctx, cmdTimeout, nil, nil, jq, "--version")
	rep.add("cli.jq", "--json 输出经 jq 校验", pass, fmt.Sprintf("%d 份输出，%s", len(jqFilters), strings.TrimSpace(v.Stdout)))
}

// runTUIPhase 是阶段二：ssh -tt localhost + tmux 下的 duohelm tui。
func runTUIPhase(ctx context.Context, cfg config, rep *report) {
	const p = "tui"
	envChecks(ctx, cfg, rep, "env2")
	tmux, terr := exec.LookPath("tmux")
	ssh, serr := exec.LookPath("ssh")
	okTmux := rep.need(p+".tmux", "tmux 可用", terr == nil, "没有 tmux", cfg.Strict)
	okSSH := rep.need(p+".ssh", "ssh 客户端可用", serr == nil, "没有 ssh", cfg.Strict)
	if !okTmux || !okSSH {
		return
	}
	tv := runCmd(ctx, cmdTimeout, nil, nil, tmux, "-V")
	sv := runCmd(ctx, cmdTimeout, nil, nil, ssh, "-V")
	rep.addEnv("tmux", strings.TrimSpace(tv.Stdout))
	rep.addEnv("ssh", strings.TrimSpace(sv.Stderr+sv.Stdout))
	rep.add(p+".tmux", "tmux 可用", pass, strings.TrimSpace(tv.Stdout))
	rep.add(p+".ssh", "ssh 客户端可用", pass, strings.TrimSpace(sv.Stderr+sv.Stdout))

	// 免密登录与伪终端：BatchMode 下登录 localhost，-tt 在没有本地终端时也强制分配远端伪终端。
	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
	r := runCmd(ctx, cmdTimeout, nil, nil, ssh, append(append([]string{}, sshArgs...), cfg.SSHHost, "echo P9OK")...)
	rep.verdict(p+".ssh-login", "ssh 免密登录 "+cfg.SSHHost, judge(r, 0, func(r cmdResult) error { return mustContain(r.Stdout, "P9OK") }))
	if r.Code != 0 || r.Err != nil {
		return
	}
	r = runCmd(ctx, cmdTimeout, nil, nil, ssh, append(append([]string{"-tt"}, sshArgs...), cfg.SSHHost, "tty")...)
	rep.verdict(p+".ssh-pty", "ssh -tt 分配远端伪终端（tty 输出 /dev/pts/N）", judge(r, 0, func(r cmdResult) error { return mustContain(r.Stdout, "/dev/pts/") }))

	dir := filepath.Join(cfg.WorkDir, "tui")
	d, dataDir, _, err := bringUp(ctx, cfg.Bin, dir)
	if err != nil {
		rep.add(p+".daemon-up", "启动 daemon", fail, err.Error())
		return
	}
	defer d.kill()
	cli := cliRunner(ctx, cfg.Bin, dataDir, cmdTimeout)
	cliHalted := func() (bool, error) {
		r := cli("status", "--json")
		if r.Err != nil || r.Code != 0 {
			return false, fmt.Errorf("%s", describe(r))
		}
		doc, err := parseJSONDoc(r.Stdout)
		if err != nil {
			return false, err
		}
		return doc.boolAt("halt", "halted")
	}

	for i, term := range cfg.Terms {
		runTerm(ctx, cfg, rep, tmux, term, i, dataDir, cli, cliHalted)
	}

	if code, err := d.stop(daemonStopWait); err != nil || code != 0 {
		rep.add(p+".daemon-stop", "SIGTERM 后 daemon 有序停机（退出码 0）", fail, fmt.Sprintf("退出码 %d，错误 %v", code, err))
	} else {
		rep.add(p+".daemon-stop", "SIGTERM 后 daemon 有序停机（退出码 0）", pass, "")
	}
}

// runTerm 在一个全新的 tmux 服务器与一次全新的 ssh 登录里，用指定 TERM 运行 TUI 场景，并把步骤结果并入报告。
func runTerm(ctx context.Context, cfg config, rep *report, tmux, term string, idx int, dataDir string, cli cliFn, cliHalted func() (bool, error)) {
	label := fmt.Sprintf("tui[%s]", term)
	required := cfg.RequireTerms[term]
	pn, err := newTmuxPane(ctx, tmux, fmt.Sprintf("p9-%d-%d", os.Getpid(), idx), cfg.WorkDir)
	if err != nil {
		rep.add(label+".tmux-session", "新建 tmux 会话", gate(fail, required), err.Error())
		return
	}
	defer pn.Close()
	sc := &scenario{
		Pane: pn, Term: term, Bin: cfg.Bin, DataDir: dataDir, CLIHalted: cliHalted, Timings: defaultTimings, Log: cfg.Out,
		SSHCmd: fmt.Sprintf("ssh -tt -o BatchMode=yes %s", cfg.SSHHost),
	}
	res := sc.run()
	for _, s := range res.Steps {
		rep.add(label+"."+s.ID, s.Title, gate(s.Status, required), s.Detail)
	}
	if res.ColdStart > 0 {
		rep.addMetric(fmt.Sprintf("TUI 冷启动（TERM=%s）", term), res.ColdStart.Round(time.Millisecond).String(), "键入 tui 命令 → 首屏出现已连接与未急停；含 50 ms 轮询间隔与 tmux 调用开销")
	}
	rep.addMetric(fmt.Sprintf("急停状态栏红底转义（TERM=%s）", term), res.Highlight, "capture-pane -p -e")
	// 场景失败时可能把内核留在急停状态：恢复，避免影响下一个 TERM。
	if h, err := cliHalted(); err == nil && h {
		cli("resume", "--yes", "--reason", "p9 场景清理")
	}
}

// gate 把非必需 TERM 的 FAIL 降为 WARN：现象照常记录，但不让探针整体失败。
func gate(st status, required bool) status {
	if st == fail && !required {
		return warn
	}
	return st
}
