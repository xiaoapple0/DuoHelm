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
	"fmt"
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
	if *timeout <= 0 {
		say(stderr, "-timeout 必须 > 0\n")
		return 2
	}
	trs, req, err := parseCandidates(*transports, *require)
	if err != nil {
		say(stderr, "%v\n", err)
		return 2
	}

	var results []candidateResult
	for _, tr := range trs {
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

// parseCandidates 在运行任何候选之前校验 -transport 与 -require：名称只能是 uds / tcp，
// -transport 不得为空或重复，-require 必须是 -transport 的子集。任何异常写法都是参数错误（exit 2），
// 绝不静默忽略——否则 "-require udp" 这类笔误会让“必须通过”的要求形同虚设。
func parseCandidates(transports, require string) ([]string, map[string]bool, error) {
	valid := func(n string) bool { return n == "uds" || n == "tcp" }
	var trs []string
	seen := map[string]bool{}
	for _, p := range strings.Split(transports, ",") {
		p = strings.TrimSpace(p)
		if !valid(p) {
			return nil, nil, fmt.Errorf("-transport 含未知候选 %q（只能是 uds、tcp）", p)
		}
		if seen[p] {
			return nil, nil, fmt.Errorf("-transport 重复指定 %q", p)
		}
		seen[p] = true
		trs = append(trs, p)
	}
	req := map[string]bool{}
	if strings.TrimSpace(require) == "" {
		return trs, req, nil
	}
	for _, p := range strings.Split(require, ",") {
		p = strings.TrimSpace(p)
		if !valid(p) {
			return nil, nil, fmt.Errorf("-require 含未知候选 %q（只能是 uds、tcp）", p)
		}
		if !seen[p] {
			return nil, nil, fmt.Errorf("-require 的候选 %q 不在 -transport 里，不会被运行", p)
		}
		req[p] = true
	}
	return trs, req, nil
}
