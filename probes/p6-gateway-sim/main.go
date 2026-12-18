// 命令 p6-gateway-sim 是探针 P6（模拟版）：跨机网关协议层在三平台上的端到端实测。
// 用法与判定标准见 README.md。
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

func main() { os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr)) }

// 退出码：0 全部通过；1 有 FAIL（或某个场景没有任何 PASS 判定）；2 参数或环境前置条件不满足。
const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

func realMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("p6-gateway-sim", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		cfg     config
		summary string
	)
	fs.StringVar(&cfg.repo, "repo", "", "DuoHelm 仓库根目录（默认从当前目录向上查找根模块）")
	fs.StringVar(&cfg.duohelm, "duohelm", "", "已编译的 duohelm 二进制（省略则在工作目录里按 -repo 构建）")
	fs.StringVar(&cfg.gateway, "gateway", "", "已编译的 duohelm-gateway 二进制（省略则按 -repo 构建）")
	fs.StringVar(&cfg.pluginDir, "plugin-dir", "", "被网关托管的 sim-echo 目录（默认 <repo>/plugins/sim-echo；须已 uv sync --frozen）")
	fs.StringVar(&cfg.workDir, "work-dir", "", "工作目录（须不存在或为空；默认在系统临时目录里新建）")
	fs.BoolVar(&cfg.keep, "keep", false, "结束时保留工作目录（日志、数据目录）")
	fs.DurationVar(&cfg.latency, "latency", 50*time.Millisecond, "代理模拟的额外往返时延")
	fs.StringVar(&summary, "summary", "", "把 Markdown 结果表写到这个文件（工作流写进 Job Summary）")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "多余的参数: %v\n", fs.Args())
		return exitUsage
	}
	if err := resolveConfig(&cfg); err != nil {
		_, _ = fmt.Fprintln(stderr, "错误:", err)
		return exitUsage
	}
	rep, logs := execute(&cfg, stdout)
	required := []int{1, 2, 3, 4, 5, 6, 7}
	table := rep.markdown(required)
	header := fmt.Sprintf("### 探针 P6（模拟版）\n\n- 平台：%s/%s，%s\n- 模拟延迟（额外往返）：%s\n- 网关托管：真实 sim-echo（`--plugin-dir`，方案 a）\n\n", runtime.GOOS, runtime.GOARCH, runtime.Version(), cfg.latency)
	_, _ = fmt.Fprint(stdout, "\n"+header+table)
	if summary != "" {
		if err := os.WriteFile(summary, []byte(header+table), 0o644); err != nil {
			_, _ = fmt.Fprintln(stderr, "写 -summary 文件失败:", err)
			return exitFail
		}
	}
	if ok, _ := rep.verdict(required); !ok {
		if logs != "" {
			_, _ = fmt.Fprintln(stderr, "\n---- 进程日志（末尾）----\n"+logs)
		}
		return exitFail
	}
	return exitOK
}

// resolveConfig 校验参数并补全默认值。
func resolveConfig(cfg *config) error {
	if cfg.latency < 0 || cfg.latency > 2*time.Second {
		return fmt.Errorf("-latency 必须在 0 到 2s 之间")
	}
	if cfg.repo == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		root, err := moduleRoot(wd)
		if err != nil {
			return err
		}
		cfg.repo = root
	}
	abs, err := filepath.Abs(cfg.repo)
	if err != nil {
		return err
	}
	cfg.repo = abs
	for _, f := range []*string{&cfg.duohelm, &cfg.gateway} {
		if *f == "" {
			continue
		}
		a, err := filepath.Abs(*f)
		if err != nil {
			return err
		}
		if st, err := os.Stat(a); err != nil || st.IsDir() {
			return fmt.Errorf("二进制 %q 不存在或不是文件", *f)
		}
		*f = a
	}
	if cfg.pluginDir == "" {
		cfg.pluginDir = filepath.Join(cfg.repo, "plugins", "sim-echo")
	}
	if cfg.pluginDir, err = filepath.Abs(cfg.pluginDir); err != nil {
		return err
	}
	py := filepath.Join(cfg.pluginDir, ".venv", "bin", "python")
	if runtime.GOOS == "windows" {
		py = filepath.Join(cfg.pluginDir, ".venv", "Scripts", "python.exe")
	}
	if _, err := os.Stat(py); err != nil {
		return fmt.Errorf("sim-echo 的 .venv 解释器不可用（%v）：请先在仓库根目录执行 uv sync --frozen --directory plugins/sim-echo", err)
	}
	return nil
}

// execute 在工作目录里拉起全部进程并依次运行七个场景，返回判定与（出错时有用的）进程日志。
func execute(cfg *config, stdout io.Writer) (*report, string) {
	rep := &report{}
	work := cfg.workDir
	if work == "" {
		w, err := os.MkdirTemp(defaultWorkBase(), "p6-")
		if err != nil {
			rep.fail(0, "0.1", "创建工作目录", err.Error())
			return rep, ""
		}
		work = w
	} else if err := prepareWorkDir(work); err != nil {
		rep.fail(0, "0.1", "准备工作目录", err.Error())
		return rep, ""
	}
	_, _ = fmt.Fprintf(stdout, "工作目录：%s\n", work)
	p := &probe{cfg: *cfg, rep: rep, work: work}
	defer func() {
		p.killAll()
		if !cfg.keep {
			_ = os.RemoveAll(work)
		}
	}()

	if err := p.setup(); err != nil {
		rep.fail(0, "0.2", "环境准备（构建二进制、拉起 daemon 与三个网关）", err.Error())
		return rep, p.failureLogs()
	}
	steps := []struct {
		sc  int
		run func() error
	}{{1, p.scenario1}, {2, p.scenario2}, {3, p.scenario3}, {4, p.scenario4}, {5, p.scenario5}, {6, p.scenario6}}
	aborted := false
	for _, s := range steps {
		if aborted {
			_, _ = fmt.Fprintf(stdout, "场景 %d 跳过（前面的场景已中断）\n", s.sc)
			continue
		}
		_, _ = fmt.Fprintf(stdout, "场景 %d：%s …\n", s.sc, scenarioTitles[s.sc])
		if err := s.run(); err != nil {
			rep.fail(s.sc, fmt.Sprintf("%d.0", s.sc), "场景执行中断", err.Error())
			aborted = true
		}
	}
	if err := p.scenario7(); err != nil {
		rep.fail(7, "7.0", "场景执行中断", err.Error())
	}
	return rep, p.failureLogs()
}

// prepareWorkDir 要求目录不存在或为空，并创建它。
func prepareWorkDir(dir string) error {
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return fmt.Errorf("工作目录 %s 非空", dir)
	}
	return os.MkdirAll(dir, 0o755)
}

// killAll 尽力停止全部子进程并释放代理与会话（出错路径与正常结束都会调用，可重复）。
func (p *probe) killAll() {
	p.teardownSessions()
	var prs []*proc
	if p.kernel != nil {
		prs = append(prs, p.kernel.proc)
	}
	for _, g := range []*gateway{p.gwA, p.gwB, p.gwC} {
		if g != nil {
			prs = append(prs, g.proc)
		}
	}
	for _, pr := range prs {
		_, _ = pr.stop(gracefulStopLimit)
	}
}
