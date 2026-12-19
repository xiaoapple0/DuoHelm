package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// cmdResult 是一次外部命令调用的结果。Err 非 nil 表示没能得到退出码（无法启动或超时），此时 Code 为 -1。
type cmdResult struct {
	Stdout, Stderr string
	Code           int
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
	err := cmd.Run()
	res := cmdResult{Stdout: so.String(), Stderr: se.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee) && ctx.Err() == nil:
		res.Code = ee.ExitCode()
	case ctx.Err() != nil:
		res.Code, res.Err = -1, fmt.Errorf("%s 超过 %s 未结束，已终止: %w", filepath.Base(name), timeout, ctx.Err())
	default:
		res.Code, res.Err = -1, err
	}
	return res
}

// cliRunner 返回调用 bin 的 cliFn：每次调用都在参数末尾追加 --data-dir dataDir，子进程只看到 env（沙箱环境）。
// 子命令参数里不得出现 "--"（cobra 之后的参数不再按标志解析）。
func cliRunner(ctx context.Context, bin, dataDir string, env []string, timeout time.Duration) cliFn {
	return func(args ...string) cmdResult {
		full := append(slices.Clone(args), "--data-dir", dataDir)
		return runCmd(ctx, timeout, env, nil, bin, full...)
	}
}

// sandboxEnv 返回子进程用的零污染环境：只保留定位可执行文件与系统库所需的变量，
// 其余用户目录、配置目录、临时目录与缓存目录一律改到 home 之下，这样即使被测程序漏掉 --data-dir 也读写不到宿主机真实配置。
func sandboxEnv(base []string, home string) []string {
	keep := map[string]bool{"PATH": true, "SYSTEMROOT": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true, "LANG": true}
	var out []string
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && keep[strings.ToUpper(k)] {
			out = append(out, kv)
		}
	}
	join := func(name string) string { return filepath.Join(home, name) }
	return append(out,
		"HOME="+home, "USERPROFILE="+home,
		"XDG_CONFIG_HOME="+join("config"), "XDG_DATA_HOME="+join("share"), "XDG_CACHE_HOME="+join("cache"), "XDG_RUNTIME_DIR="+join("xdg-run"),
		"APPDATA="+join("appdata"), "LOCALAPPDATA="+join("localappdata"),
		"TMPDIR="+join("tmp"), "TEMP="+join("tmp"), "TMP="+join("tmp"),
	)
}

// sandboxDirs 返回 sandboxEnv 指向的、必须真实存在的目录（临时目录与 XDG_RUNTIME_DIR）：子进程调用 os.CreateTemp 等不会替它们建目录。
func sandboxDirs(home string) []string {
	return []string{home, filepath.Join(home, "tmp"), filepath.Join(home, "xdg-run")}
}

// tail 返回 s 的最后 n 个字节（丢弃被截断的残缺 UTF-8 前缀），用于把过长的输出截短写进报告。
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + strings.ToValidUTF8(s[len(s)-n:], "")
}
