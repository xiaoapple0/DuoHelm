package cli

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

func (f *fakeKernel) Halt(_ context.Context, r *connect.Request[kernelv1.HaltRequest]) (*connect.Response[kernelv1.HaltResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.HaltResponse{Halt: f.haltResp}), nil
}

func (f *fakeKernel) Resume(_ context.Context, r *connect.Request[kernelv1.ResumeRequest]) (*connect.Response[kernelv1.ResumeResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.ResumeResponse{Halt: f.haltResp}), nil
}

var haltedState = &kernelv1.HaltState{Halted: true, SinceNs: testNow.UnixNano(), Reason: "维护窗口", ByClient: "cli"}

func isTTY(io.Reader) bool     { return true }
func notTTY(io.Reader) bool    { return false }
func stdin(s string) io.Reader { return strings.NewReader(s) }

func TestHaltHuman(t *testing.T) {
	dir, fk := stateDir(t)
	fk.haltResp = haltedState
	r := exec(t, Env{}, "--data-dir", dir, "halt", "--reason", "维护窗口")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("code=%d stderr=%q", r.code, r.stderr)
	}
	for _, want := range []string{"!!! 已急停 !!!", "原因：维护窗口", "发起方：cli", "自：2026-12-13"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout 缺 %q: %q", want, r.stdout)
		}
	}
	reqs := fk.requests()
	if len(reqs) != 1 || reqs[0].(*kernelv1.HaltRequest).GetReason() != "维护窗口" {
		t.Errorf("请求 = %v", reqs)
	}
	assertCLIHeaders(t, fk)
}

// halt 立即执行：不读标准输入、不要求终端，也没有 --yes。
func TestHaltNeedsNoConfirmation(t *testing.T) {
	dir, fk := stateDir(t)
	fk.haltResp = haltedState
	r := exec(t, Env{Stdin: stdin(""), IsTerminal: notTTY}, "--data-dir", dir, "halt")
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	if got := fk.requests()[0].(*kernelv1.HaltRequest).GetReason(); got != "" {
		t.Errorf("省略 --reason 应发空串，实际 %q", got)
	}
}

func TestHaltJSON(t *testing.T) {
	dir, fk := stateDir(t)
	fk.haltResp = haltedState
	r := exec(t, Env{}, "--data-dir", dir, "--json", "halt")
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	for _, want := range []string{`"halted": true`, `"reason": "维护窗口"`, `"by_client": "cli"`} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("JSON 缺 %q: %s", want, r.stdout)
		}
	}
}

func TestHaltEscapesServerText(t *testing.T) {
	dir, fk := stateDir(t)
	fk.haltResp = &kernelv1.HaltState{Halted: true, SinceNs: testNow.UnixNano(), Reason: "a\x1b[2Jb\nc", ByClient: "x\ty"}
	r := exec(t, Env{}, "--data-dir", dir, "halt")
	if strings.ContainsAny(r.stdout, "\x1b\t") || strings.Count(r.stdout, "\n") != 4 {
		t.Errorf("stdout 含未转义的控制字符或多余换行: %q", r.stdout)
	}
	if !strings.Contains(r.stdout, `a\x1b[2Jb\x0ac`) {
		t.Errorf("原因应转义: %q", r.stdout)
	}
}

// status 里的急停原因同样是其他客户端给的文本，必须转义（与 halt 输出同一口径）。
func TestStatusEscapesHaltReason(t *testing.T) {
	dir, fk := stateDir(t)
	fk.status.Halt = &kernelv1.HaltState{Halted: true, SinceNs: testNow.UnixNano(), Reason: "r\x1b[2J", ByClient: "cli"}
	r := exec(t, Env{}, "--data-dir", dir, "status")
	if strings.Contains(r.stdout, "\x1b") || !strings.Contains(r.stdout, `r\x1b[2J`) {
		t.Errorf("status 的急停原因未转义: %q", r.stdout)
	}
}

// 内核返回的状态与契约不符（Halt 后不是已急停）时不能向用户报“已急停”。
func TestHaltContractMismatch(t *testing.T) {
	dir, fk := stateDir(t)
	fk.haltResp = &kernelv1.HaltState{} // 未急停
	r := exec(t, Env{}, "--data-dir", dir, "halt")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr+errString(r.err), "契约不一致") {
		t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
}

func TestHaltAndResumeRPCErrors(t *testing.T) {
	for _, cmd := range [][]string{{"halt", "--reason", "x"}, {"resume", "--yes"}} {
		dir, fk := stateDir(t)
		fk.rpcErr = connect.NewError(connect.CodeInvalidArgument, errors.New("reason 太长"))
		r := exec(t, Env{}, append([]string{"--data-dir", dir}, cmd...)...)
		if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "reason 太长") {
			t.Errorf("%v: code=%d stdout=%q err=%v", cmd, r.code, r.stdout, r.err)
		}
	}
}

func TestHaltResumeKernelNotRunning(t *testing.T) {
	for _, cmd := range [][]string{{"halt"}, {"resume", "--yes"}} {
		r := exec(t, Env{}, append([]string{"--data-dir", t.TempDir()}, cmd...)...)
		if r.code != 3 || r.stdout != "" {
			t.Errorf("%v: code=%d stdout=%q err=%v", cmd, r.code, r.stdout, r.err)
		}
	}
}

func TestHaltUsageErrors(t *testing.T) {
	dir, fk := stateDir(t)
	for _, args := range [][]string{
		{"--data-dir", dir, "halt", "extra"}, {"--data-dir", dir, "halt", "--yes"}, {"--data-dir", dir, "halt", "--bogus"},
		{"--data-dir", " ", "halt"}, {"--data-dir", " ", "resume", "--yes"},
	} {
		r := exec(t, Env{}, args...)
		if r.code != 2 || r.stdout != "" {
			t.Errorf("%v: code=%d stdout=%q", args, r.code, r.stdout)
		}
	}
	if n := len(fk.requests()); n != 0 {
		t.Errorf("用法错误不应发请求，实际 %d 个", n)
	}
}

// ---- resume：三种确认路径 ----

func TestResumeYesSkipsConfirmation(t *testing.T) {
	for name, env := range map[string]Env{
		"非终端":         {Stdin: stdin(""), IsTerminal: notTTY},
		"终端":          {Stdin: stdin(""), IsTerminal: isTTY}, // 有 --yes 时不读标准输入
		"没有注入标准输入与检测": {},
	} {
		t.Run(name, func(t *testing.T) {
			dir, fk := stateDir(t)
			fk.haltResp = &kernelv1.HaltState{}
			r := exec(t, env, "--data-dir", dir, "resume", "--yes", "--reason", "窗口结束")
			if r.code != 0 || !strings.Contains(r.stdout, "已解除") || r.stderr != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q err=%v", r.code, r.stdout, r.stderr, r.err)
			}
			if reqs := fk.requests(); len(reqs) != 1 || reqs[0].(*kernelv1.ResumeRequest).GetReason() != "窗口结束" {
				t.Errorf("请求 = %v", reqs)
			}
		})
	}
}

func TestResumeTerminalConfirm(t *testing.T) {
	dir, fk := stateDir(t)
	fk.haltResp = &kernelv1.HaltState{}
	r := exec(t, Env{Stdin: stdin("  resume \n"), IsTerminal: isTTY}, "--data-dir", dir, "--json", "resume")
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	if !strings.Contains(r.stderr, "resume") {
		t.Errorf("提示应写在 stderr: %q", r.stderr)
	}
	if !strings.Contains(r.stdout, `"halted": false`) || strings.Contains(r.stdout, "确认") {
		t.Errorf("--json 时 stdout 只应有结果文档: %q", r.stdout)
	}
	if len(fk.requests()) != 1 {
		t.Errorf("确认后应发 1 个请求")
	}
}

func TestResumeTerminalWrongAnswer(t *testing.T) {
	for name, in := range map[string]string{"别的词": "yes\n", "大小写": "RESUME\n", "空行": "\n", "EOF": "", "EOF 前无换行的别的词": "no"} {
		t.Run(name, func(t *testing.T) {
			dir, fk := stateDir(t)
			r := exec(t, Env{Stdin: stdin(in), IsTerminal: isTTY}, "--data-dir", dir, "resume")
			if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "未解除急停") {
				t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
			}
			if n := len(fk.requests()); n != 0 {
				t.Errorf("未确认不应发请求，实际 %d 个", n)
			}
		})
	}
}

func TestResumeNonTerminalRefused(t *testing.T) {
	for name, env := range map[string]Env{
		"非终端":      {Stdin: stdin("resume\n"), IsTerminal: notTTY}, // 即使管道里喂了 resume 也不接受
		"没有注入检测":   {Stdin: stdin("resume\n")},
		"没有注入标准输入": {IsTerminal: isTTY},
	} {
		t.Run(name, func(t *testing.T) {
			dir, fk := stateDir(t)
			r := exec(t, env, "--data-dir", dir, "resume")
			if r.code != 2 || r.stdout != "" || !strings.Contains(errString(r.err), "--yes") {
				t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
			}
			if n := len(fk.requests()); n != 0 {
				t.Errorf("被拒绝不应发请求，实际 %d 个", n)
			}
		})
	}
}

// 在等待输入时收到停止请求（Ctrl+C）要及时返回而不是卡在读标准输入。
func TestResumeConfirmCancelled(t *testing.T) {
	dir, fk := stateDir(t)
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	var out strings.Builder
	done := make(chan error, 1)
	go func() {
		done <- Execute(ctx, []string{"--data-dir", dir, "resume"}, Env{Stdout: &out, Stderr: io.Discard, Stdin: pr, IsTerminal: isTTY, Clock: fixedClock{testNow}})
	}()
	cancel()
	if err := <-done; err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "未解除急停") {
		t.Errorf("err = %v", err)
	}
	if n := len(fk.requests()); n != 0 {
		t.Errorf("取消后不应发请求，实际 %d 个", n)
	}
}

func TestResumeContractMismatch(t *testing.T) {
	dir, fk := stateDir(t)
	fk.haltResp = haltedState // Resume 后仍是已急停
	r := exec(t, Env{}, "--data-dir", dir, "resume", "--yes")
	if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "契约不一致") {
		t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
}

// assertCLIHeaders 断言内核收到的每个请求都带 cli 客户端类型与会话 Token（加锁读取，handler 在别的 goroutine 里写）。
func assertCLIHeaders(t *testing.T, fk *fakeKernel) {
	t.Helper()
	fk.mu.Lock()
	defer fk.mu.Unlock()
	if len(fk.clients) == 0 {
		t.Error("内核没有收到任何请求")
	}
	for i := range fk.clients {
		if fk.clients[i] != "cli" || fk.auths[i] != "Bearer "+testToken {
			t.Errorf("请求头 = %q / %q", fk.clients[i], fk.auths[i])
		}
	}
}
