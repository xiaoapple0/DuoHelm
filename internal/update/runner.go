package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

// 外部命令（Issue #87 P8.2b-2）：渠道安装器要执行的外部程序——新二进制的 --version 冒烟、codesign、hdiutil、ditto 与 NSIS 安装包——
// 都经 [Runner]。Runner 是可注入的接缝：单元测试用假实现在任何平台上验证“执行了什么命令、失败时怎样回滚”，
// 默认实现 [ExecRunner] 才真正启动子进程。
//
// 默认实现的口径：
//   - 环境变量最小化：只带 PATH、系统目录、临时目录与 HOME 一类运行所需变量，再追加调用方显式给出的项；
//     更新器自己的进程环境里可能有口令、令牌或代理设置，不应原样交给刚下载的新二进制；
//   - 输出合并后只保留前 [maxCommandOutput] 字节，超出部分丢弃但继续读空，避免子进程因管道写满而卡死；
//   - ctx 取消或超时即强杀，并最多再等 [killWaitDelay] 让输出管道关闭，孙进程占着管道也不会让更新器无限等待。

const (
	maxCommandOutput = 64 << 10
	killWaitDelay    = 5 * time.Second
)

// Command 描述一次外部命令。
type Command struct {
	Path string
	Args []string
	// Env 是在最小环境之上追加的 KEY=VALUE；nil 表示只用最小环境。
	Env []string
	// Verbatim 仅 Windows 有效：命令行原样拼接 Args 而不做 CommandLineToArgv 转义。
	// NSIS 要求 /D=<目录> 不得带引号（即使路径含空格），默认转义会破坏它。其他平台忽略。
	Verbatim bool
}

// Runner 运行一条外部命令并返回合并后的输出（已截断）。命令以非零状态退出时必须返回非 nil 错误。
type Runner interface {
	Run(ctx context.Context, cmd Command) ([]byte, error)
}

// ExecRunner 是启动真实子进程的 [Runner]。
type ExecRunner struct{}

var minimalEnvNames = []string{"PATH", "SYSTEMROOT", "WINDIR", "TMP", "TEMP", "TMPDIR", "HOME", "USERPROFILE", "LANG", "LC_ALL"}

// minimalEnv 从当前进程环境里只取运行所需的变量，再追加 extra（同名时 extra 在后、优先生效）。
func minimalEnv(extra []string) []string {
	var out []string
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		for _, allow := range minimalEnvNames {
			if strings.EqualFold(name, allow) {
				out = append(out, kv)
				break
			}
		}
	}
	return append(out, extra...)
}

// capBuffer 保留前 limit 字节，之后的写入被丢弃但仍报告写入成功。
type capBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if room := c.limit - c.buf.Len(); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		c.buf.Write(p[:room])
	}
	return len(p), nil
}

// Run 实现 [Runner]。
func (ExecRunner) Run(ctx context.Context, c Command) ([]byte, error) {
	if c.Path == "" {
		return nil, errors.New("外部命令路径为空")
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Env = minimalEnv(c.Env)
	cmd.WaitDelay = killWaitDelay
	applyVerbatim(cmd, c)
	out := &capBuffer{limit: maxCommandOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	if err != nil && c.Verbatim {
		if o, handled, e := elevatedFallback(ctx, c, err); handled {
			return o, e
		}
	}
	return out.buf.Bytes(), err
}

// runCmd 执行命令并把失败包装成带输出摘要的错误。输出来自外部程序，只取尾部有限字节、去掉控制字符后附在错误里。
func runCmd(ctx context.Context, r Runner, timeout time.Duration, c Command) ([]byte, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	out, err := r.Run(ctx, c)
	if err != nil {
		return out, fmt.Errorf("执行 %s 失败: %w（输出: %s）", baseName(c.Path), err, summarizeOutput(out))
	}
	return out, nil
}

func baseName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func summarizeOutput(out []byte) string {
	const keep = 300
	s := strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, string(out))
	s = strings.TrimSpace(s)
	if len(s) > keep {
		// 按字节截断后起点可能落在多字节字符中间：前移到下一个字符边界，避免产生非法 UTF-8。
		i := len(s) - keep
		for i < len(s) && !utf8.RuneStart(s[i]) {
			i++
		}
		s = "…" + s[i:]
	}
	if s == "" {
		return "（空）"
	}
	return s
}

// checkVersionOutput 要求 --version 的输出里存在与 want 完全相等的词（允许前导 "v"）。
// 输出形如 "duohelm 1.2.0"；子串匹配会把 "1.2.01" 或 "11.2.0" 误判为通过，所以按空白切词后精确比较。
func checkVersionOutput(out []byte, want string) error {
	for _, tok := range strings.Fields(string(out)) {
		if strings.TrimPrefix(tok, "v") == want {
			return nil
		}
	}
	return fmt.Errorf("%w: 期望 %s，实际输出 %s", ErrVersionMismatch, want, summarizeOutput(out))
}
