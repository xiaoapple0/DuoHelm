package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"
)

// minSampleRounds 是命令行采样要成为证据至少需要的轮数（候选打不开时子进程瞬间退出，采不到几轮）。
const minSampleRounds = 5

// childRun 是一次子进程运行的汇总。
type childRun struct {
	results  []Result
	stderr   string
	startup  time.Duration // 从 spawn 到子进程进入 main 的耗时（含各候选包的 init）
	timedOut bool
	exitErr  error
	hits     []string // 命令行采样命中的泄漏
	seen     []string // 采样看到的相关子进程
	rounds   int
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("p3-secret-store", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cands := fs.String("candidates", "keyring99,gokeyring,native", "要实测的候选，逗号分隔")
	mode := fs.String("mode", "normal", "normal=全部检查项；nobus=无 D-Bus 会话（仅 Linux）；locked=密钥库被锁定（仅 Linux / macOS 的一次性 runner）；sweep=只清理残留；passfile=候选 4 口令加密文件（三平台通用，纯本地，不碰系统密钥库；任何 FAIL 都非 0 退出）")
	require := fs.String("require", "", "这些候选（逗号分隔）不得出现任何 FAIL，否则非 0 退出")
	summary := fs.String("summary", "", "把 Markdown 结果表追加写到该文件（可选）")
	opTimeout := fs.Duration("op-timeout", defaultOpTimeout, "单次密钥库调用的超时")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ids, err := parseCandidates(*cands)
	if err != nil {
		say(stderr, "-candidates：%v\n", err)
		return 2
	}
	req := map[string]bool{}
	if *require != "" {
		rids, err := parseCandidates(*require)
		if err != nil {
			say(stderr, "-require：%v\n", err)
			return 2
		}
		for _, id := range rids {
			req[id] = true
		}
	}
	switch *mode {
	case "normal", "nobus", "locked", "sweep", "passfile":
	default:
		say(stderr, "-mode：未知模式 %q\n", *mode)
		return 2
	}
	if *mode == "passfile" {
		explicit := false
		fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "candidates" || f.Name == "require" })
		if explicit {
			say(stderr, "-mode passfile 只运行口令加密文件候选，不接受 -candidates / -require（它的任何 FAIL 一律非 0 退出）\n")
			return 2
		}
	}
	self, err := os.Executable()
	if err != nil {
		say(stderr, "无法确定自身路径：%v\n", err)
		return 2
	}
	marker, err := newMarker()
	if err != nil {
		say(stderr, "生成标记失败：%v\n", err)
		return 2
	}

	say(stdout, "探针 P3：%s/%s，%s，CGO_ENABLED=%s，模式 %s，服务名 %q\n", runtime.GOOS, runtime.GOARCH, runtime.Version(), buildCGO(), *mode, Service)

	if *mode == "passfile" {
		res := runPassfile(marker, timingRuns)
		return finish(stdout, *summary, res, map[string]bool{passfileID: true})
	}

	var results []Result
	add := func(rs ...Result) { results = append(results, rs...) }

	if *mode == "locked" {
		note, err := prepareLocked()
		switch {
		case errors.Is(err, errLockRefused):
			say(stderr, "%v\n", err)
			return 2
		case errors.Is(err, errLockNotApplicable):
			for _, id := range ids {
				add(Result{Candidate: id, Mode: "locked", Check: "locked", Status: StatusSkip, Detail: err.Error()})
			}
			return finish(stdout, *summary, results, req)
		case err != nil:
			// 环境本身锁不住（例如 session 集合不可锁）：如实记录为 SKIP，不算探针失败。
			for _, id := range ids {
				add(Result{Candidate: id, Mode: "locked", Check: "locked", Status: StatusSkip, Detail: "无法准备 locked 环境：" + shorten(err.Error(), 200)})
			}
			return finish(stdout, *summary, results, req)
		default:
			say(stdout, "locked 准备：%s\n", note)
		}
	}
	if *mode == "nobus" && runtime.GOOS != "linux" {
		for _, id := range ids {
			add(Result{Candidate: id, Mode: "nobus", Check: "nobus", Status: StatusSkip, Detail: "无 D-Bus 会话场景只在 Linux 上有意义"})
		}
		return finish(stdout, *summary, results, req)
	}

	for _, id := range ids {
		cr := runChildProc(self, id, *mode, marker, *opTimeout)
		add(summarizeChild(id, *mode, marker, cr)...)
		if *mode == "normal" {
			// 每个候选都再跑一次 sweep：崩溃 / 挂起留下的残留也要清掉并确认。
			sw := runChildProc(self, id, "sweep", marker, *opTimeout)
			add(summarizeChild(id, "sweep", marker, sw)...)
		}
	}
	return finish(stdout, *summary, results, req)
}

func parseCandidates(s string) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, fmt.Errorf("含空项：%q", s)
		}
		if _, ok := findCandidate(p); !ok {
			return nil, fmt.Errorf("未知候选 %q", p)
		}
		if seen[p] {
			return nil, fmt.Errorf("重复候选 %q", p)
		}
		seen[p] = true
		ids = append(ids, p)
	}
	return ids, nil
}

// newMarker 生成 12 字节的随机标记（"P3LK" + 8 个十六进制字符）。长度是 3 的倍数，base64 前缀稳定。
func newMarker() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "P3LK" + hex.EncodeToString(b), nil
}

// childEnv 构造子进程环境：先去掉上一层可能带来的探针变量，再加本次的。
func childEnv(id, mode, marker string, opTimeout time.Duration) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(kv), "P3_ROLE=") || strings.HasPrefix(strings.ToUpper(kv), "P3_CANDIDATE=") ||
			strings.HasPrefix(strings.ToUpper(kv), "P3_MODE=") || strings.HasPrefix(strings.ToUpper(kv), "P3_MARKER=") ||
			strings.HasPrefix(strings.ToUpper(kv), "P3_OP_TIMEOUT=") {
			continue
		}
		if mode == "nobus" {
			// 模拟“没有桌面 / 没有 D-Bus 会话”：去掉会话总线地址与显示变量，运行时目录指向空目录（没有 $XDG_RUNTIME_DIR/bus）。
			u := strings.ToUpper(kv)
			if strings.HasPrefix(u, "DBUS_SESSION_BUS_ADDRESS=") || strings.HasPrefix(u, "DISPLAY=") ||
				strings.HasPrefix(u, "WAYLAND_DISPLAY=") || strings.HasPrefix(u, "XDG_RUNTIME_DIR=") {
				continue
			}
		}
		env = append(env, kv)
	}
	env = append(env, envRole+"=child", envCandidate+"="+id, envMode+"="+mode, envMarker+"="+marker, envOpTimeout+"="+opTimeout.String())
	return env
}

// childTimeout 是整个子进程的总超时：normal 要写读大量条目，nobus / locked 只做三次调用。
func childTimeout(mode string, op time.Duration) time.Duration {
	switch mode {
	case "nobus", "locked":
		return 4*op + 10*time.Second
	default:
		return 60*op + 30*time.Second
	}
}

func runChildProc(self, id, mode, marker string, opTimeout time.Duration) *childRun {
	cr := &childRun{}
	ctx, cancel := context.WithTimeout(context.Background(), childTimeout(mode, opTimeout))
	defer cancel()
	cmd := exec.CommandContext(ctx, self)
	cmd.Env = childEnv(id, mode, marker, opTimeout)
	var tmp string
	if mode == "nobus" {
		d, err := os.MkdirTemp("", "p3-nobus-")
		if err == nil {
			tmp = d
			cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR="+d)
			defer os.RemoveAll(tmp) //nolint:errcheck
		}
	}
	cmd.WaitDelay = 3 * time.Second
	var stderrBuf syncBuffer
	cmd.Stderr = &stderrBuf
	out, err := cmd.StdoutPipe()
	if err != nil {
		cr.exitErr = err
		return cr
	}
	spawn := time.Now()
	if err := cmd.Start(); err != nil {
		cr.exitErr = err
		return cr
	}
	var smp *sampler
	if mode == "normal" {
		smp = startSampler(cmd.Process.Pid, leakNeedles(marker))
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var w wire
		if json.Unmarshal(sc.Bytes(), &w) != nil {
			continue
		}
		switch w.Event {
		case "start":
			cr.startup = time.Unix(0, w.UnixNano).Sub(spawn)
		case "result":
			cr.results = append(cr.results, w.Result)
		}
	}
	cr.exitErr = cmd.Wait()
	cr.timedOut = ctx.Err() != nil
	cr.stderr = stderrBuf.String()
	if smp != nil {
		cr.hits, cr.seen, cr.rounds = smp.stop()
	}
	return cr
}

// summarizeChild 把子进程的结果与父进程独有的观察（启动延迟、命令行采样、stderr 扫描、异常退出）合并成最终结果。
func summarizeChild(id, mode, marker string, cr *childRun) []Result {
	rs := append([]Result(nil), cr.results...)
	add := func(check string, st Status, harness bool, format string, a ...any) {
		rs = append(rs, Result{Candidate: id, Mode: mode, Check: check, Status: st, Detail: fmt.Sprintf(format, a...), Harness: harness})
	}
	if mode != "sweep" && cr.startup > 0 {
		add("startup", StatusInfo, false, "进程启动到 main 耗时 %s（含全部候选包的 init；仅 Linux 上 99designs/keyring 的后端会在 init 里连接 D-Bus）", cr.startup.Round(time.Millisecond))
	}
	if cr.timedOut {
		add("child", StatusFail, true, "子进程超过总超时被强杀（已输出的结果保留；%d 项）", len(cr.results))
	} else if cr.exitErr != nil {
		add("child", StatusFail, true, "子进程异常退出：%v；stderr：%s", cr.exitErr, shorten(cr.stderr, 300))
	}
	if len(cr.results) == 0 && !cr.timedOut && cr.exitErr == nil {
		add("child", StatusFail, true, "子进程没有输出任何检查结果")
	}
	if mode == "normal" {
		if n, ok := containsLeak(cr.stderr, marker); ok {
			add("leak-stderr", StatusFail, false, "子进程 stderr 含有密钥值（匹配 %q）", shorten(n, 20))
		} else {
			add("leak-stderr", StatusPass, false, "子进程 stderr（%d 字节）里没有密钥值", len(cr.stderr))
		}
		sort.Strings(cr.seen)
		switch {
		case len(cr.hits) > 0:
			add("leak-argv", StatusFail, false, "采样到命令行含密钥值（%d 轮采样）：%s", cr.rounds, strings.Join(cr.hits[:min(len(cr.hits), 3)], " | "))
		case runtime.GOOS == "windows" && cr.rounds >= minSampleRounds:
			if len(cr.seen) == 0 {
				add("leak-argv", StatusPass, false, "%d 轮采样内没有任何后代进程（三个候选都是 syscall 直连，不经子进程，命令行无从泄漏）", cr.rounds)
			} else {
				add("leak-argv", StatusInfo, false, "采样到后代进程（命令行未读取）：%s", strings.Join(cr.seen, ", "))
			}
		case cr.rounds < minSampleRounds:
			add("leak-argv", StatusInfo, false, "进程表只采样了 %d 轮（不足 %d 轮），不作判定", cr.rounds, minSampleRounds)
		default:
			extra := ""
			if len(cr.seen) > 0 {
				extra = "；采样看到的相关子进程命令行（不含密钥值）：" + strings.Join(cr.seen[:min(len(cr.seen), 3)], " | ")
			}
			add("leak-argv", StatusPass, false, "%d 轮进程表采样（含原文 / base64 / 十六进制三种形式）未发现密钥值%s（采样只是佐证，源码证据见 README）", cr.rounds, extra)
		}
	}
	return rs
}

// finish 打印结果表、写 summary，并给出退出码。
func finish(stdout io.Writer, summaryPath string, results []Result, req map[string]bool) int {
	table := renderTable(results)
	say(stdout, "\n%s\n", table)
	if summaryPath != "" {
		f, err := os.OpenFile(summaryPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			say(stdout, "写 summary 失败：%v\n", err)
			return 1
		}
		_, werr := fmt.Fprintf(f, "\n### 探针 P3（%s/%s，%s）\n\n%s\n", runtime.GOOS, runtime.GOARCH, runtime.Version(), table)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			say(stdout, "写 summary 失败：%v\n", werr)
			return 1
		}
	}
	return exitCode(results, req)
}

// exitCode：探针自身的问题（Harness）或必需候选出现 FAIL 时返回 1，否则 0。
func exitCode(results []Result, req map[string]bool) int {
	code := 0
	for _, r := range results {
		if r.Status == StatusFail && (r.Harness || req[r.Candidate]) {
			code = 1
		}
	}
	return code
}

func renderTable(results []Result) string {
	var b strings.Builder
	b.WriteString("| 候选 | 模式 | 检查项 | 判定 | 说明 |\n|---|---|---|---|---|\n")
	for _, r := range results {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", r.Candidate, r.Mode, r.Check, r.Status, strings.ReplaceAll(r.Detail, "|", "\\|"))
	}
	pass, fail, info, skip := 0, 0, 0, 0
	for _, r := range results {
		switch r.Status {
		case StatusPass:
			pass++
		case StatusFail:
			fail++
		case StatusInfo:
			info++
		case StatusSkip:
			skip++
		}
	}
	fmt.Fprintf(&b, "\n合计：PASS %d，FAIL %d，INFO %d，SKIP %d\n", pass, fail, info, skip)
	return b.String()
}
