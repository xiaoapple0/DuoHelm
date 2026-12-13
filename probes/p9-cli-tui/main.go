// Command p9-cli-tui 是探针 P9：无桌面 Linux 与 SSH 验证。
//
// 它回答：内核 + CLI + TUI 这一个纯 Go 二进制（CGO_ENABLED=0），能否在没有任何图形库的 Linux 上，
// 由普通用户运行 daemon 与全部 CLI 操作，并经 SSH 会话在 tmux 里正常渲染与操作 `duohelm tui`。
// 运行方法、通过标准与实测结论见 README.md。
//
// 探针是一个驱动程序：接收被测 duohelm 二进制的路径，依次执行检查并输出结果表；它不 import 根模块，
// 只通过命令行与被测二进制、ssh、tmux 打交道。手动运行，不进入默认 CI 与发布物，不使用任何真实凭证，
// 数据目录、日志与 tmux 套接字都放在临时工作目录里。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

var (
	termName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,31}$`)
	hostName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)
)

// parseTerms 解析逗号分隔的 TERM 列表：每项必须是安全的终端名（它会被拼进窗格里键入的命令行），不得重复。
func parseTerms(s string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, t := range strings.Split(s, ",") {
		t = strings.TrimSpace(t)
		if !termName.MatchString(t) {
			return nil, fmt.Errorf("非法的 TERM 名 %q", t)
		}
		if seen[t] {
			return nil, fmt.Errorf("TERM %q 重复", t)
		}
		seen[t] = true
		out = append(out, t)
	}
	return out, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("p9-cli-tui", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bin := fs.String("duohelm", "", "被测 duohelm 二进制的路径（必填）")
	phase := fs.String("phase", "all", "cli（静态链接 + daemon + CLI 全流程）、tui（ssh + tmux 下的 TUI）或 all")
	workDir := fs.String("work-dir", "", "工作目录（默认新建临时目录，结束后删除；给定时保留）")
	summary := fs.String("summary", "", "把 Markdown 结果追加写到该文件（可选）")
	terms := fs.String("terms", "xterm-256color,vt100,dumb", "tui 阶段依次测试的 TERM，逗号分隔")
	requireTerms := fs.String("require-terms", "xterm-256color", "失败会让探针失败的 TERM（必须在 -terms 里）；其余 TERM 的失败只记 WARN")
	sshHost := fs.String("ssh-host", "localhost", "tui 阶段 ssh 登录的主机（需已配置免密登录）")
	strict := fs.Bool("strict", false, "要求的外部工具（dpkg-query、jq、tmux、ssh）缺失时记 FAIL 而不是 SKIP")
	timeout := fs.Duration("timeout", 15*time.Minute, "整次运行的总时限")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		say(stderr, "多余的参数：%v\n", fs.Args())
		return 2
	}
	if *phase != "cli" && *phase != "tui" && *phase != "all" {
		say(stderr, "-phase 只能是 cli、tui 或 all，实际 %q\n", *phase)
		return 2
	}
	if *bin == "" {
		say(stderr, "必须用 -duohelm 指定被测二进制\n")
		return 2
	}
	abs, err := filepath.Abs(*bin)
	if err != nil {
		say(stderr, "-duohelm：%v\n", err)
		return 2
	}
	if st, err := os.Stat(abs); err != nil || !st.Mode().IsRegular() {
		say(stderr, "-duohelm %q 不是可读取的普通文件：%v\n", abs, err)
		return 2
	}
	termList, err := parseTerms(*terms)
	if err != nil {
		say(stderr, "-terms：%v\n", err)
		return 2
	}
	req := map[string]bool{}
	if strings.TrimSpace(*requireTerms) != "" {
		reqList, err := parseTerms(*requireTerms)
		if err != nil {
			say(stderr, "-require-terms：%v\n", err)
			return 2
		}
		for _, t := range reqList {
			if !slices.Contains(termList, t) {
				say(stderr, "-require-terms 的 %q 不在 -terms 里\n", t)
				return 2
			}
			req[t] = true
		}
	}
	if !hostName.MatchString(*sshHost) {
		say(stderr, "-ssh-host %q 不是合法的主机名\n", *sshHost)
		return 2
	}

	if runtime.GOOS != "linux" {
		say(stderr, "探针 P9 只能在 Linux 上运行（要读 /proc、用 tmux 与 sshd），当前是 %s\n", runtime.GOOS)
		return 2
	}

	work := *workDir
	if work == "" {
		work, err = os.MkdirTemp("", "p9-probe-")
		if err != nil {
			say(stderr, "创建临时目录失败：%v\n", err)
			return 2
		}
		defer func() { _ = os.RemoveAll(work) }()
	} else if err := os.MkdirAll(work, 0o700); err != nil {
		say(stderr, "创建工作目录失败：%v\n", err)
		return 2
	}
	if work, err = filepath.Abs(work); err != nil {
		say(stderr, "-work-dir：%v\n", err)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	cfg := config{Bin: abs, WorkDir: work, Strict: *strict, Terms: termList, RequireTerms: req, SSHHost: *sshHost, Out: os.Stderr}
	rep := &report{progress: stdout}
	if *phase == "cli" || *phase == "all" {
		runCLIPhase(ctx, cfg, rep)
	}
	if *phase == "tui" || *phase == "all" {
		runTUIPhase(ctx, cfg, rep)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		rep.add("run.timeout", "整次运行在总时限内完成", fail, fmt.Sprintf("超过 %s", *timeout))
	}

	say(stdout, "\n")
	rep.writeTable(stdout)
	if *summary != "" {
		if err := appendSummary(*summary, rep, "探针 P9（"+*phase+"）"); err != nil {
			say(stderr, "写 -summary 失败：%v\n", err)
			return 1
		}
	}
	if n := len(rep.failed()); n > 0 {
		say(stderr, "探针 P9 不通过：%d 项 FAIL\n", n)
		return 1
	}
	return 0
}

// appendSummary 把报告以 Markdown 追加到 path（GITHUB_STEP_SUMMARY 也是追加语义）。
func appendSummary(path string, rep *report, title string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	rep.writeMarkdown(f, title)
	return f.Close()
}
