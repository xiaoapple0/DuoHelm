// Command p2-process-tree 是探针 P2：三平台进程树清理的实测与选型。
//
// 模拟“父进程（内核）→ 子进程（插件）→ 孙进程（含忽略 SIGTERM 的阻塞进程）”三层结构，实测 6 类场景：
// 正常停用、父进程崩溃、父进程强杀、POSIX 孙进程脱离进程组、Python 链路（.venv 直启与 uv run）、Windows 嵌套 Job。
// 运行方法、通过标准与实测结论见 README.md。
//
// 探针是手动运行的一次性程序，不进入 CI 默认流水线与发布物，不使用任何真实凭证，全程只在临时目录里读写。
// 同一个可执行文件按环境变量 P2_ROLE 重入扮演 kernel / plugin / 孙进程 / watchdog，无 CGO。
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

func main() {
	if role := os.Getenv(envRole); role != "" {
		os.Exit(runRole(role))
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("p2-process-tree", flag.ContinueOnError)
	fs.SetOutput(stderr)
	scenarios := fs.String("scenarios", "1,2,3,4,5,6", "要运行的场景编号，逗号分隔（场景 6 只在 Windows 有意义）")
	require := fs.String("require", "", "必须实际运行且全部通过的场景编号（逗号分隔）；其中任何一个无法运行也算失败")
	only := fs.String("case", "", "只运行用例 ID 含该子串的用例（调试用）")
	uv := fs.String("uv", "uv", "uv 可执行文件（场景 5）")
	basePython := fs.String("python", "", "传给 `uv venv --python` 的解释器（场景 5，默认让 uv 自选已安装的解释器）")
	summary := fs.String("summary", "", "把 Markdown 结果表写到该文件（可选）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	run, err := parseScenarioList(*scenarios)
	if err != nil {
		say(stderr, "-scenarios：%v\n", err)
		return 2
	}
	req, err := parseScenarioList(*require)
	if err != nil && *require != "" {
		say(stderr, "-require：%v\n", err)
		return 2
	}
	for n := range req {
		if !run[n] {
			say(stderr, "-require 的场景 %d 不在 -scenarios 里\n", n)
			return 2
		}
	}
	self, err := os.Executable()
	if err != nil {
		say(stderr, "无法确定自身路径：%v\n", err)
		return 2
	}
	root, err := os.MkdirTemp("", "p2-probe-")
	if err != nil {
		say(stderr, "创建临时目录失败：%v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(root) }()

	var cases []testCase
	var unsupported []string
	for _, tc := range buildCases(runtime.GOOS) {
		if run[tc.scenario] && strings.Contains(tc.id, *only) {
			cases = append(cases, tc)
		}
	}
	envInfo := environment()
	if run[5] {
		if e, err := preparePython(root, *uv, *basePython); err != nil {
			unsupported = append(unsupported, fmt.Sprintf("场景 5：无法准备 Python/uv 环境：%v", err))
		} else {
			envInfo += "；" + e.versions
			for _, tc := range pythonCases(runtime.GOOS, e) {
				if strings.Contains(tc.id, *only) {
					cases = append(cases, tc)
				}
			}
		}
	}
	if run[6] && runtime.GOOS != "windows" {
		unsupported = append(unsupported, "场景 6：嵌套 Job 只在 Windows 上有意义")
	}

	var results []caseResult
	for _, tc := range cases {
		say(stdout, "… %s\n", tc.id)
		results = append(results, runCase(self, root, tc))
	}
	md := markdown(envInfo, results, unsupported)
	say(stdout, "%s", md)
	if *summary != "" {
		if err := os.WriteFile(*summary, []byte(md), 0o644); err != nil {
			say(stderr, "写入 -summary 失败：%v\n", err)
			return 1
		}
	}
	return exitCode(results, req)
}

func environment() string {
	return fmt.Sprintf("os=%s/%s go=%s；harness 已在 Job 内=%s", runtime.GOOS, runtime.GOARCH, runtime.Version(), harnessInJob())
}

// parseScenarioList 解析 "1,2,3"：只接受 1–6，不允许空项、重复与其他字符。
func parseScenarioList(s string) (map[int]bool, error) {
	out := map[int]bool{}
	if s == "" {
		return out, fmt.Errorf("为空")
	}
	for _, p := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 1 || n > 6 {
			return nil, fmt.Errorf("无效的场景编号 %q（只能是 1–6）", p)
		}
		if out[n] {
			return nil, fmt.Errorf("场景编号 %d 重复", n)
		}
		out[n] = true
	}
	return out, nil
}

// exitCode：任何 FAIL 返回 1；-require 的场景没有任何通过的用例（没跑起来）也返回 1。
func exitCode(results []caseResult, require map[int]bool) int {
	pass := map[int]int{}
	code := 0
	for _, r := range results {
		switch r.verdict {
		case "FAIL":
			code = 1
		case "PASS":
			pass[r.tc.scenario]++
		}
	}
	var need []int
	for n := range require {
		need = append(need, n)
	}
	sort.Ints(need)
	for _, n := range need {
		if pass[n] == 0 {
			code = 1
		}
	}
	return code
}

func markdown(envInfo string, results []caseResult, unsupported []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## P2 进程树清理实测\n\n环境：%s\n\n", envInfo)
	b.WriteString("| 用例 | 场景 | 机制 | 2 秒后仍存活 | 期望存活 | 判定 |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, r := range results {
		fmt.Fprintf(&b, "| `%s` | %d | %s | %s | %s | %s |\n", r.tc.id, r.tc.scenario, r.tc.mech,
			nameList(r.alive), wantText(r.tc), r.verdict)
	}
	b.WriteString("\n### 用例明细\n\n")
	for _, r := range results {
		fmt.Fprintf(&b, "- **%s**（%s，%.1fs）%s\n", r.tc.id, r.verdict, r.elapsed.Seconds(), r.tc.title)
		if r.chain != "" {
			fmt.Fprintf(&b, "  - 进程层级：%s\n", r.chain)
		}
		for _, f := range r.failures {
			fmt.Fprintf(&b, "  - ❌ %s\n", f)
		}
		for _, n := range r.notes {
			fmt.Fprintf(&b, "  - %s\n", n)
		}
	}
	for _, u := range unsupported {
		fmt.Fprintf(&b, "\n> 未运行：%s\n", u)
	}
	return b.String()
}

func wantText(tc testCase) string {
	if tc.info {
		return "（仅记录）"
	}
	return nameList(append([]string(nil), tc.wantAlive...))
}
