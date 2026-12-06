// Command p1-local-ipc 是探针 P1：验证内核（Go gRPC 客户端）与 Python grpcio 服务端在本机的通信方案。
//
// 候选 A：Unix Domain Socket；候选 B：127.0.0.1 随机端口回环 TCP + 就绪文件。
// 两者都带 authorization: Bearer <会话 Token>，覆盖一元调用与 ≥20 条消息的双向流，并检查退出后无残留。
// 候选 C（stdio 管道）只做文字评估，见 README.md。运行方法、通过标准与实测结论见 README.md。
//
// 探针是手动运行的一次性程序，不进入 CI 与发布物，不使用任何真实凭证；会话 Token 每次运行随机生成，从不打印。
package main

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr *os.File) int {
	fs := flag.NewFlagSet("p1-local-ipc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	python := fs.String("python", defaultPython(), "venv 里的 Python 解释器路径")
	script := fs.String("server", "server.py", "Python 服务端脚本路径")
	transports := fs.String("transport", "uds,tcp", "要验证的候选，逗号分隔：uds（候选 A）、tcp（候选 B）")
	require := fs.String("require", "", "必须 PASS 的候选（逗号分隔）；其中任何一个 UNSUPPORTED 也算失败。默认只要求没有 FAIL 且至少一个 PASS")
	msgs := fs.Int("messages", 50, "双向流消息条数（≥20）")
	timeout := fs.Duration("timeout", 60*time.Second, "单个候选的总超时")
	summary := fs.String("summary", "", "把 Markdown 结果表写到该文件（可选）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *msgs < 20 {
		say(stderr, "-messages 必须 ≥ 20\n")
		return 2
	}
	req := splitSet(*require)

	var results []candidateResult
	for _, tr := range strings.Split(*transports, ",") {
		tr = strings.TrimSpace(tr)
		if tr != "uds" && tr != "tcp" {
			say(stderr, "未知候选 %q\n", tr)
			return 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		r := runCandidate(ctx, *python, *script, tr, *msgs)
		cancel()
		results = append(results, r)
	}

	report(stdout, results)
	if *summary != "" {
		if err := os.WriteFile(*summary, []byte(markdown(results)), 0o644); err != nil {
			say(stderr, "写入 -summary 失败：%v\n", err)
			return 1
		}
	}
	return exitCode(results, req)
}

func defaultPython() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(".venv", "Scripts", "python.exe")
	}
	return filepath.Join(".venv", "bin", "python")
}

func splitSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			m[p] = true
		}
	}
	return m
}
