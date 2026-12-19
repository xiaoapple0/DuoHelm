package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

func (f *fakeKernel) Shutdown(_ context.Context, r *connect.Request[kernelv1.ShutdownRequest]) (*connect.Response[kernelv1.ShutdownResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	if f.onShutdown != nil {
		resp, err := f.onShutdown(r.Msg)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(resp), nil
	}
	return connect.NewResponse(&kernelv1.ShutdownResponse{}), nil
}

// timerClock 是带真实定时器的时钟：shutdown 的等待经 client.Clock 计时，fixedClock 在被要求创建定时器时会 panic。
type timerClock struct{ fixedClock }

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time { return r.t.C }
func (r realTimer) Stop() bool          { return r.t.Stop() }

func (timerClock) NewTimer(at time.Time) client.Timer {
	return realTimer{time.NewTimer(10 * time.Millisecond)} // 测试里把轮询压到 10ms（忽略 at：固定的 Now 算不出真实的到点时刻）
}

// stopSoon 让假内核在响应送出后“退出”：删除状态文件并关闭监听，与真实 daemon 的停机结果一致。
func stopSoon(fk *fakeKernel, dir string) {
	go func() {
		time.Sleep(150 * time.Millisecond)
		// Windows 上并发读取状态文件的 WaitStopped 会让删除短暂因共享冲突失败，必须重试并确认文件真的消失，
		// 否则状态文件残留，WaitStopped 会一直等到超时。
		for i := 0; i < 200; i++ {
			st, err := apistate.Read(dir)
			if errors.Is(err, apistate.ErrNotRunning) {
				break
			}
			if err == nil {
				_ = apistate.Remove(dir, st)
			}
			time.Sleep(5 * time.Millisecond)
		}
		fk.srv.CloseClientConnections()
		fk.srv.Close()
	}()
}

func shutdownEnv() Env { return Env{Clock: timerClock{fixedClock{testNow}}} }

func TestShutdownWaitsForExitHuman(t *testing.T) {
	dir, fk := stateDir(t)
	fk.onShutdown = func(*kernelv1.ShutdownRequest) (*kernelv1.ShutdownResponse, error) {
		stopSoon(fk, dir)
		return &kernelv1.ShutdownResponse{}, nil
	}
	r := exec(t, shutdownEnv(), "--data-dir", dir, "shutdown", "--reason", "维护", "--wait", "20s")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("code=%d err=%v stderr=%q", r.code, r.err, r.stderr)
	}
	if !strings.Contains(r.stdout, "已受理") || !strings.Contains(r.stdout, "已退出") {
		t.Errorf("stdout = %q", r.stdout)
	}
	if _, err := apistate.Read(dir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Errorf("返回时状态文件应已消失: %v", err)
	}
	reqs := fk.requests()
	if len(reqs) != 1 || reqs[0].(*kernelv1.ShutdownRequest).GetReason() != "维护" {
		t.Errorf("请求 = %v", reqs)
	}
	assertCLIHeaders(t, fk)
}

func TestShutdownJSON(t *testing.T) {
	dir, fk := stateDir(t)
	fk.onShutdown = func(*kernelv1.ShutdownRequest) (*kernelv1.ShutdownResponse, error) {
		stopSoon(fk, dir)
		return &kernelv1.ShutdownResponse{AlreadyInProgress: true}, nil
	}
	r := exec(t, shutdownEnv(), "--data-dir", dir, "--json", "shutdown")
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	var doc map[string]bool
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("输出不是 JSON: %v\n%s", err, r.stdout)
	}
	if !doc["accepted"] || !doc["already_in_progress"] || !doc["stopped"] || len(doc) != 3 {
		t.Errorf("JSON = %v", doc)
	}
}

// --wait 0 只确认受理：不创建任何定时器（fixedClock 会 panic），stopped 为 false。
func TestShutdownWaitZeroDoesNotWait(t *testing.T) {
	dir, _ := stateDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "--json", "shutdown", "--wait", "0")
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	var doc map[string]bool
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || !doc["accepted"] || doc["stopped"] {
		t.Errorf("JSON = %s err=%v", r.stdout, err)
	}
	r = exec(t, Env{}, "--data-dir", dir, "shutdown", "--wait", "0")
	if r.code != 0 || !strings.Contains(r.stdout, "没有等待退出") {
		t.Errorf("人类输出 = %q code=%d", r.stdout, r.code)
	}
}

// 内核受理了但一直不退出：等待超时是运行期错误（退出码 1），stdout 不输出“成功”文档。
func TestShutdownWaitTimeout(t *testing.T) {
	dir, _ := stateDir(t)
	r := exec(t, shutdownEnv(), "--data-dir", dir, "--json", "shutdown", "--wait", "300ms")
	if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "没有确认退出") {
		t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
}

func TestShutdownRejectedByKernel(t *testing.T) {
	dir, fk := stateDir(t)
	fk.rpcErr = connect.NewError(connect.CodeInvalidArgument, errors.New("reason 不得含控制字符"))
	r := exec(t, shutdownEnv(), "--data-dir", dir, "shutdown", "--reason", "x")
	if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "reason 不得含控制字符") {
		t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
}

func TestShutdownKernelNotRunning(t *testing.T) {
	r := exec(t, Env{}, "--data-dir", t.TempDir(), "shutdown")
	if r.code != 3 || r.stdout != "" {
		t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
}

func TestShutdownUsageErrors(t *testing.T) {
	dir, fk := stateDir(t)
	for _, args := range [][]string{
		{"shutdown", "extra"},
		{"shutdown", "--wait", "-1s"},
		{"shutdown", "--wait", "abc"},
		{"shutdown", "--bogus"},
	} {
		r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...)
		if r.code != 2 || r.stdout != "" {
			t.Errorf("%v: code=%d stdout=%q err=%v", args, r.code, r.stdout, r.err)
		}
	}
	r := exec(t, Env{}, "--data-dir", "", "shutdown")
	if r.code != 2 {
		t.Errorf("显式空 --data-dir: code=%d", r.code)
	}
	if n := len(fk.requests()); n != 0 {
		t.Errorf("用法错误不得到达内核，实际 %d 次", n)
	}
}
