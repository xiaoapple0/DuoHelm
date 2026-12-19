// Command p10-remote-web 是探针 P10：远程网页管理的安全与可用性实测。
//
// 它拉起真实的 duohelm daemon，经本机 CLI 启用远程管理、生成一次性配对链接、吊销设备，再用信任自签 CA 的 HTTPS 客户端
// 像浏览器一样访问远程端口，逐项判定访问控制是否按设计生效。覆盖 P10 的全部 10 项：访问控制（1–6）、高危二次验证（7，含探针自带的软件 WebAuthn 认证器）、
// 长流与心跳（8）、无桌面重启后的密钥库锁定态启动与远程高危解锁（9，含与凭据式启动的对比）、窄屏布局的静态前提（10）。
// 运行方法、通过标准、对比结论与人工清单见 README.md。
//
// 探针是一个驱动程序：只依赖标准库，不 import 根模块，只通过命令行与被测二进制和它的回环 / 非回环 HTTPS 端口打交道。
// 手动运行，不进入默认 CI 与发布物，不访问外网，不使用任何真实凭证；数据目录、用户目录与临时目录都在临时工作目录里。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("p10-remote-web", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bin := fs.String("duohelm", "", "被测 duohelm 二进制的路径（必填）")
	workDir := fs.String("work-dir", "", "工作目录（默认新建临时目录，结束后删除；给定时保留，其中含 daemon 日志）")
	summary := fs.String("summary", "", "把 Markdown 结果追加写到该文件（可选）")
	strict := fs.Bool("strict", false, "要求的环境（非回环网卡）缺失时记 FAIL 而不是 SKIP")
	timeout := fs.Duration("timeout", 10*time.Minute, "整次运行的总时限")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		say(stderr, "多余的参数：%v\n", fs.Args())
		return 2
	}
	if *bin == "" {
		say(stderr, "必须用 -duohelm 指定被测二进制\n")
		return 2
	}
	if *timeout <= 0 {
		say(stderr, "-timeout 必须为正\n")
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

	work := *workDir
	if work == "" {
		if work, err = os.MkdirTemp("", "p10-probe-"); err != nil {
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
	rep := &report{progress: stdout}
	cfg := config{Bin: abs, WorkDir: work, Strict: *strict}
	runAccess(ctx, cfg, rep)
	runUnlock(ctx, cfg, rep)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		rep.add("run.timeout", "整次运行在总时限内完成", fail, fmt.Sprintf("超过 %s", *timeout))
	}

	say(stdout, "\n")
	rep.writeTable(stdout)
	if *summary != "" {
		if err := appendSummary(*summary, rep, "探针 P10（检查 1–10）"); err != nil {
			say(stderr, "写 -summary 失败：%v\n", err)
			return 1
		}
	}
	if n := len(rep.failed()); n > 0 {
		say(stderr, "探针 P10 不通过：%d 项 FAIL\n", n)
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
