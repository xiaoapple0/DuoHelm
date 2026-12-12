// check74 是探针 P7 验证项 7.4（资源占用）的实测程序：用真实构建 / 安装出的外壳与 mock-daemon，
// 按 README“7.4 阈值与测量口径”测冷启动（内核已运行 / 需外壳拉起内核各 N 次取中位数）、窗口打开的空闲内存、
// 关窗驻留托盘的内存（销毁 WebView 与只隐藏窗口各一次）与安装包大小，再与实测前写定的阈值逐项比较。用法见 ../../README.md。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// pkgFlags 是可重复的 --package。
type pkgFlags []string

func (p *pkgFlags) String() string     { return strings.Join(*p, ",") }
func (p *pkgFlags) Set(v string) error { *p = append(*p, v); return nil }

func main() {
	shellBin := flag.String("shell-bin", "", "外壳可执行文件（必填；测安装后的形态就传安装目录里的那份）")
	daemonBin := flag.String("daemon-bin", "", "mock-daemon 可执行文件（必填）")
	workDir := flag.String("work-dir", "", "工作目录（必填，须为临时目录）")
	summary := flag.String("summary", "", "把 Markdown 结果表追加写入该文件（如 $GITHUB_STEP_SUMMARY）")
	runs := flag.Int("runs", 5, "冷启动每种情况测几次取中位数（Issue 要求 5；另有 1 次首次启动单独记录、不计入）")
	settle := flag.Duration("settle", 30*time.Second, "窗口打开 / 关窗之后等多久再采样（让页面与 WebView 稳定）")
	enforce := flag.Bool("enforce", false, "超过阈值（OVER）时也让退出码非 0；默认只有“没测成”（ERROR）才非 0，因为超阈值是要记录的发现")
	var pkgs pkgFlags
	flag.Var(&pkgs, "package", "要比较大小的安装包文件，可重复")
	flag.Parse()
	if *shellBin == "" || *daemonBin == "" || *workDir == "" || *runs < 1 || *settle < 0 {
		fmt.Fprintln(os.Stderr, "必须指定 --shell-bin、--daemon-bin、--work-dir，且 runs ≥ 1、settle ≥ 0")
		os.Exit(2)
	}
	abs := func(p string) string { a, _ := filepath.Abs(p); return a }
	r := &runner{shellBin: abs(*shellBin), daemonBin: abs(*daemonBin), dir: abs(*workDir), runs: *runs, settle: *settle,
		instance: fmt.Sprintf("com.duohelm.probe.p7check74.p%d", os.Getpid())}
	m := r.run()
	for _, p := range pkgs {
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			fmt.Fprintf(os.Stderr, "--package %s 不是可读的文件: %v\n", p, err)
			os.Exit(2)
		} else {
			m.pkgs = append(m.pkgs, pkgSize{name: filepath.Base(p), bytes: st.Size()})
		}
	}
	rs := judge(m)
	out := table(fmt.Sprintf("7.4 资源占用（%s/%s，%s）", runtime.GOOS, runtime.GOARCH, m.metricName()), rs) +
		detailTable("窗口打开的空闲内存", m.idle) + detailTable("关窗销毁 WebView 后", m.trayDestroy) + detailTable("关窗只隐藏窗口后", m.trayHide)
	fmt.Print(out)
	if *summary != "" {
		if f, err := os.OpenFile(*summary, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(out + "\n")
			_ = f.Close()
		}
	}
	if n := failures(rs, *enforce); n > 0 {
		fmt.Fprintf(os.Stderr, "%d 项没测成或超阈值\n", n)
		os.Exit(1)
	}
}

// metricName 返回本次实际使用的内存指标，写进标题。
func (m measurement) metricName() string {
	for _, r := range []*memResult{m.idle, m.trayDestroy, m.trayHide} {
		if r != nil {
			return r.sample.Metric
		}
	}
	return "内存未测成"
}
