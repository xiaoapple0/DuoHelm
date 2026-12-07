package main

// 单个候选（UDS 或回环 TCP）的完整验证流程与报告。

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// 检查项状态：PASS / FAIL / INFO（仅记录观察，不影响通过与否）。
const (
	statPass = "PASS"
	statFail = "FAIL"
	statInfo = "INFO"
)

// 候选整体结论：PASS / FAIL / UNSUPPORTED（服务端明确报告该传输在本平台不可用）。
const outUnsupported = "UNSUPPORTED"

type check struct{ name, status, detail string }

func pass(name, detail string) check    { return check{name, statPass, detail} }
func fail(name string, err error) check { return check{name, statFail, err.Error()} }
func info(name, detail string) check    { return check{name, statInfo, detail} }
func verdict(name string, err error) check {
	if err != nil {
		return fail(name, err)
	}
	return pass(name, "")
}

type candidateResult struct {
	transport string
	outcome   string // PASS / FAIL / UNSUPPORTED
	env       string // 服务端报告的版本信息 JSON
	checks    []check
}

func (r candidateResult) label() string {
	if r.transport == "uds" {
		return "候选 A（UDS）"
	}
	return "候选 B（回环 TCP）"
}

// runCandidate 跑完一个候选的全部检查。无论成败，退出前保证子进程已回收、私有目录已删除。
func runCandidate(ctx context.Context, python, script, transport string, n int) (res candidateResult) {
	res.transport = transport
	add := func(c ...check) { res.checks = append(res.checks, c...) }
	defer func() {
		if res.outcome == outUnsupported {
			return
		}
		res.outcome = statPass
		for _, c := range res.checks {
			if c.status == statFail {
				res.outcome = statFail
			}
		}
		if res.outcome == statPass && len(res.checks) == 0 {
			res.outcome = statFail
		}
	}()

	token, err := newToken()
	if err != nil {
		add(fail("生成会话 Token", err))
		return
	}
	dir, err := privateDir(transport)
	if err != nil {
		add(fail("创建私有目录", err))
		return
	}
	defer os.RemoveAll(dir) //nolint:errcheck // 探针清理，失败不影响结论

	endpoint, ready := "127.0.0.1:0", filepath.Join(dir, "ready")
	sock := ""
	if transport == "uds" {
		sock = filepath.Join(dir, "s.sock")
		endpoint = sock
		if err := checkSocketPathLen(sock); err != nil {
			add(fail("UDS 路径长度", err))
			return
		}
	}

	srv, err := startServer(serverConfig{python: python, script: script, transport: transport, endpoint: endpoint, readyFile: ready, token: token})
	if err != nil {
		add(fail("启动 Python 服务端", err))
		return
	}
	defer srv.kill() // 兜底：任何提前返回路径都不留下子进程

	readyCtx, cancelReady := context.WithTimeout(ctx, 20*time.Second)
	got, err := srv.waitReady(readyCtx, ready)
	cancelReady()
	if err != nil {
		if u, ok := err.(*errUnsupported); ok {
			res.outcome = outUnsupported
			res.checks = nil
			add(info("服务端无法在本平台监听该传输", u.reason))
			res.env = srv.envLine()
			return
		}
		add(fail("等待就绪文件", err))
		return
	}
	res.env = srv.envLine()
	add(pass("就绪文件原子写出并被读取", got))

	// fail-closed：端点或权限校验任何一项失败，就不再拨号，更不会把会话 Token 发给未经校验的端点。
	checks := preflight(transport, got, endpoint, checkPrivate(dir, sock))
	add(checks...)
	if hasFail(checks) {
		return
	}
	endpoint = got
	_ = os.Remove(ready)

	add(runAuthChecks(ctx, transport, endpoint, token+"x")...)
	add(runRoundTrip(ctx, transport, endpoint, token, n)...)

	// 优雅关闭：关闭 stdin → 服务端 stop + 清理 → 进程退出码 0。
	add(verdict("服务端在关闭 stdin 后优雅退出（退出码 0）", srv.stop(15*time.Second)))
	if transport == "uds" {
		_, statErr := os.Lstat(sock)
		add(verdict("退出后无残留 socket 文件、私有目录为空", checkNoResidue(statErr, listDir(dir))))
	} else {
		add(verdict("退出后私有目录为空", checkNoResidue(os.ErrNotExist, listDir(dir))))
	}
	add(verdict("退出后端点已不可连接", checkRefused(dialOnce(transport, endpoint))))

	if transport == "uds" {
		add(extraResidueObservations(ctx, python, script, dir)...)
	}
	return
}

// extraResidueObservations 单独观察两件事（仅 INFO，不影响通过与否）：
// 1) 服务端显式 unlink 被关闭时，grpcio 自身在优雅停止后是否清理 socket 文件；
// 2) 服务端被强杀（模拟崩溃）后 socket 文件是否残留——说明内核必须自己删除私有目录。
func extraResidueObservations(ctx context.Context, python, script, dir string) []check {
	var out []check
	for _, mode := range []struct {
		name string
		kill bool
	}{{"优雅停止且关闭显式 unlink 时 grpcio 自身是否清理 socket", false}, {"服务端被强杀后 socket 是否残留", true}} {
		sub, err := os.MkdirTemp(dir, "x-")
		if err != nil {
			out = append(out, info(mode.name, "无法创建子目录："+err.Error()))
			continue
		}
		sock, ready := filepath.Join(sub, "s.sock"), filepath.Join(sub, "ready")
		if err := checkSocketPathLen(sock); err != nil {
			out = append(out, info(mode.name, "路径过长，跳过："+err.Error()))
			continue
		}
		token, _ := newToken()
		srv, err := startServer(serverConfig{python: python, script: script, transport: "uds", endpoint: sock, readyFile: ready, token: token, skipUnlink: !mode.kill})
		if err != nil {
			out = append(out, info(mode.name, err.Error()))
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, err = srv.waitReady(rctx, ready)
		cancel()
		if err != nil {
			srv.kill()
			out = append(out, info(mode.name, "服务端未就绪："+err.Error()))
			continue
		}
		if mode.kill {
			srv.kill()
		} else if err := srv.stop(15 * time.Second); err != nil {
			out = append(out, info(mode.name, err.Error()))
			continue
		}
		_, statErr := os.Lstat(sock)
		switch {
		case statErr == nil:
			out = append(out, info(mode.name, "残留（需要内核/调用方删除私有目录）"))
		case isNotExist(statErr):
			out = append(out, info(mode.name, "不残留"))
		default:
			out = append(out, info(mode.name, "未知："+statErr.Error()))
		}
	}
	return out
}

// privateDir 创建 0700 私有目录（os.MkdirTemp 底层 O_EXCL + 0700 + 随机名）。
// UDS 路径过长（典型：macOS 的 $TMPDIR）时在 POSIX 上回退到 /tmp。
func privateDir(transport string) (string, error) {
	dir, err := os.MkdirTemp("", "p1-")
	if err != nil {
		return "", err
	}
	if transport == "uds" && checkSocketPathLen(filepath.Join(dir, "s.sock")) != nil && runtime.GOOS != "windows" {
		_ = os.RemoveAll(dir)
		return os.MkdirTemp("/tmp", "p1-")
	}
	return dir, nil
}

// preflight 在拨号前校验就绪文件端点与私有目录/socket 属性。permErr 是 checkPrivate 的结果
// （由调用方传入以保持本函数与平台无关、可单元测试）。返回的检查项里只要有 FAIL，调用方就必须停止，不得拨号。
func preflight(transport, got, allocated string, permErr error) []check {
	var cs []check
	permName := "私有目录 0700、属主为当前用户（POSIX）"
	if transport == "uds" {
		cs = append(cs, verdict("就绪文件端点等于内核分配的 socket 路径", validateUDSEndpoint(got, allocated)))
		permName = "私有目录 0700、socket 0600、属主为当前用户（POSIX）"
	} else {
		cs = append(cs, verdict("就绪文件端点严格为 127.0.0.1:<1..65535>", validateTCPEndpoint(got)))
	}
	if !permChecked {
		cs = append(cs, info("POSIX 权限位", "Windows 不适用：chmod/umask 不设置 NTFS DACL，仅确认文件存在"))
		if permErr != nil {
			cs = append(cs, fail("目录与 socket 存在", permErr))
		}
		return cs
	}
	return append(cs, verdict(permName, permErr))
}

func hasFail(cs []check) bool {
	for _, c := range cs {
		if c.status == statFail {
			return true
		}
	}
	return false
}

func listDir(dir string) []string {
	es, err := os.ReadDir(dir)
	if err != nil {
		return []string{"<读取失败：" + err.Error() + ">"}
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func dialOnce(transport, endpoint string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := dialFunc(transport, endpoint)(ctx, "")
	if err == nil {
		_ = c.Close()
	}
	return err
}

// exitCode：任何 FAIL → 1；-require 中的每个候选都必须已运行且 PASS（没运行、UNSUPPORTED 都不算）；
// 否则至少一个候选 PASS。
func exitCode(results []candidateResult, require map[string]bool) int {
	anyPass := false
	code := 0
	ran := map[string]string{}
	for _, r := range results {
		ran[r.transport] = r.outcome
		switch r.outcome {
		case statPass:
			anyPass = true
		case statFail:
			code = 1
		}
	}
	for tr := range require {
		if ran[tr] != statPass {
			code = 1
		}
	}
	if !anyPass {
		code = 1
	}
	return code
}

// say 向 w 输出一行诊断；写诊断输出失败没有补救办法，显式忽略。
func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func report(w io.Writer, results []candidateResult) {
	say(w, "环境：%s/%s，%s\n", runtime.GOOS, runtime.GOARCH, runtime.Version())
	for _, r := range results {
		say(w, "\n== %s：%s ==\n", r.label(), r.outcome)
		if r.env != "" {
			say(w, "   服务端环境：%s\n", r.env)
		}
		for _, c := range r.checks {
			line := fmt.Sprintf("   [%s] %s", c.status, c.name)
			if c.detail != "" {
				line += "：" + c.detail
			}
			say(w, "%s\n", line)
		}
	}
}

func markdown(results []candidateResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### P1 实测（%s/%s，%s）\n\n", runtime.GOOS, runtime.GOARCH, runtime.Version())
	for _, r := range results {
		fmt.Fprintf(&b, "**%s：%s**", r.label(), r.outcome)
		if r.env != "" {
			fmt.Fprintf(&b, "（服务端环境 `%s`）", r.env)
		}
		b.WriteString("\n\n| 检查项 | 结果 | 说明 |\n| --- | --- | --- |\n")
		for _, c := range r.checks {
			fmt.Fprintf(&b, "| %s | %s | %s |\n", c.name, c.status, strings.ReplaceAll(strings.NewReplacer("\r", " ", "\n", " ").Replace(c.detail), "|", "\\|"))
		}
		b.WriteString("\n")
	}
	return b.String()
}
