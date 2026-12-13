package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

// cmdResult 是一次外部命令调用的结果。Err 非 nil 表示没能得到退出码（无法启动或超时），此时 Code 为 -1。
type cmdResult struct {
	Stdout, Stderr string
	Code           int
	Dur            time.Duration
	Err            error
}

// cliFn 调用被测的 duohelm 客户端命令：参数原样传入，返回结果。
type cliFn func(args ...string) cmdResult

// waitDelay 是超时后等待子进程管道排空的时间。
const waitDelay = 2 * time.Second

// runCmd 运行 name（超时 timeout，stdin 为 nil 时是空设备），env 为 nil 时继承当前环境。
// 超时会杀掉直接子进程并返回 Err；非零退出码不是 Err，由调用方按 Code 判断。
func runCmd(ctx context.Context, timeout time.Duration, env []string, stdin io.Reader, name string, args ...string) cmdResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stdin = stdin
	cmd.WaitDelay = waitDelay
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	start := time.Now()
	err := cmd.Run()
	res := cmdResult{Stdout: so.String(), Stderr: se.String(), Dur: time.Since(start)}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee) && ctx.Err() == nil:
		res.Code = ee.ExitCode()
	case ctx.Err() != nil:
		res.Code, res.Err = -1, fmt.Errorf("%s 超过 %s 未结束，已终止: %w", name, timeout, ctx.Err())
	default:
		res.Code, res.Err = -1, err
	}
	return res
}

// cliRunner 返回调用 bin 的 cliFn；每次调用在参数末尾追加 --data-dir dataDir。
// 子命令参数里不得出现 "--"（cobra 之后的参数不再按标志解析）。
func cliRunner(ctx context.Context, bin, dataDir string, timeout time.Duration) cliFn {
	return func(args ...string) cmdResult {
		full := append(slices.Clone(args), "--data-dir", dataDir)
		return runCmd(ctx, timeout, nil, nil, bin, full...)
	}
}

// shQuote 把 s 变成 POSIX shell 里的一个单引号字面量。
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// hasLine 报告 screen 中是否有一行（去掉首尾空白后）恰好等于 want。
// 终端里用户键入的命令行会被回显，所以只判回显之外才会出现的“整行输出”，不能用子串。
func hasLine(screen, want string) bool {
	for _, ln := range strings.Split(screen, "\n") {
		if strings.TrimSpace(ln) == want {
			return true
		}
	}
	return false
}

// ansiHighlight 匹配“红底”的 SGR 参数：256 色 48;5;196、真彩色 48;2;255;0;0、基本色 41 与亮色 101。
var ansiHighlight = regexp.MustCompile(`\x1b\[(?:[0-9;]*;)?(?:48;5;196|48;2;255;0;0|41|101)(?:;[0-9;]*)?m`)

// hasHighlight 报告带转义序列的屏幕截取里是否出现红底高亮。
func hasHighlight(ansiScreen string) bool { return ansiHighlight.MatchString(ansiScreen) }

// median 返回非空切片的中位数（偶数个时取靠后的那个，不求平均，保持为实际观察到的值）。
func median(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[len(s)/2]
}

// tail 返回 s 的最后 n 个字节（丢弃被截断的残缺 UTF-8 前缀），用于把过长的输出截短写进报告。
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + strings.ToValidUTF8(s[len(s)-n:], "")
}
