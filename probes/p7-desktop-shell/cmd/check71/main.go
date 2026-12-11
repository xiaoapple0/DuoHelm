// check71 是探针 P7 验证项 7.1（进程关系）的自动化检查：用真实构建出的外壳与 mock-daemon 逐条验证，输出结果表。
// 只运行可自动化的部分；托盘交互与窗口激活是手动项，见 ../../README.md。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type status string

const (
	pass status = "PASS"
	fail status = "FAIL"
	info status = "INFO" // 只记录观察到的事实，不判定
	skip status = "SKIP"
)

type result struct {
	id, name string
	st       status
	detail   string
}

func main() {
	shellBin := flag.String("shell-bin", "", "外壳可执行文件（必填）")
	daemonBin := flag.String("daemon-bin", "", "mock-daemon 可执行文件（必填）")
	workDir := flag.String("work-dir", "", "工作目录，每个场景在其下用独立的 state-dir（必填，须为临时目录）")
	summary := flag.String("summary", "", "把 Markdown 结果表追加写入该文件（如 $GITHUB_STEP_SUMMARY）")
	flag.Parse()
	if *shellBin == "" || *daemonBin == "" || *workDir == "" {
		fmt.Fprintln(os.Stderr, "必须指定 --shell-bin、--daemon-bin、--work-dir")
		os.Exit(2)
	}
	abs := func(p string) string { a, _ := filepath.Abs(p); return a }
	c := &checker{shellBin: abs(*shellBin), daemonBin: abs(*daemonBin), root: abs(*workDir)}
	if err := os.MkdirAll(c.root, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	c.runAll()
	c.cleanup()

	var sb strings.Builder
	sb.WriteString("### 7.1 进程关系自动化检查\n\n| 编号 | 检查 | 结果 | 说明 |\n|---|---|---|---|\n")
	failed := 0
	for _, r := range c.results {
		if r.st == fail {
			failed++
		}
		fmt.Fprintf(&sb, "| %s | %s | %s | %s |\n", r.id, r.name, r.st, detailCell(r.detail))
	}
	fmt.Print(sb.String())
	if *summary != "" {
		if f, err := os.OpenFile(*summary, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(sb.String() + "\n")
			_ = f.Close()
		}
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "%d 项 FAIL\n", failed)
		os.Exit(1)
	}
}

// detailCell 把 detail 转成 Markdown 表格的单元格：转义竖线，换行换成空格，失败日志多行时不会撑破表格。
func detailCell(s string) string {
	return strings.NewReplacer("|", "\\|", "\r\n", " ", "\n", " ").Replace(s)
}
