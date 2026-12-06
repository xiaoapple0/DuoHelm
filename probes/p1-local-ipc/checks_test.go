package main

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// 这些测试证明判定函数在“坏输入”上真的报错：探针的结论依赖它们，判定函数若永远返回 nil，
// 探针就会把任何实现都报成通过。只含纯逻辑，不启动子进程、不联网。

func TestWantCode(t *testing.T) {
	unauth := status.Error(codes.Unauthenticated, "no")
	if err := wantCode(unauth, codes.Unauthenticated); err != nil {
		t.Fatalf("UNAUTHENTICATED 应判通过：%v", err)
	}
	for name, err := range map[string]error{
		"调用成功（未被拒绝）":        nil,
		"其他状态码":             status.Error(codes.Unavailable, "down"),
		"非 gRPC 错误":         errors.New("boom"),
		"PERMISSION_DENIED": status.Error(codes.PermissionDenied, "x"),
	} {
		if wantCode(err, codes.Unauthenticated) == nil {
			t.Errorf("%s 不应被判为 UNAUTHENTICATED", name)
		}
	}
}

func TestCheckEchoes(t *testing.T) {
	sent := makeMsgs(20)
	good := make([]string, len(sent))
	for i, m := range sent {
		good[i] = "echo:" + m
	}
	if err := checkEchoes(sent, good); err != nil {
		t.Fatalf("完整回显应通过：%v", err)
	}
	swapped := append([]string(nil), good...)
	swapped[3], swapped[4] = swapped[4], swapped[3]
	dup := append(append([]string(nil), good[:5]...), good[4:]...)
	for name, got := range map[string][]string{
		"丢帧": good[:19], "多帧": append(append([]string(nil), good...), "echo:extra"), "乱序": swapped,
		"内容被改": append(append([]string(nil), good[:19]...), "echo:tampered"), "重复": dup, "空": nil,
	} {
		if checkEchoes(sent, got) == nil {
			t.Errorf("%s 应判失败", name)
		}
	}
}

func TestValidateTCPEndpoint(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:1", "127.0.0.1:65535", "127.0.0.1:54321"} {
		if err := validateTCPEndpoint(ok); err != nil {
			t.Errorf("%q 应通过：%v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "127.0.0.1", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:-1", "127.0.0.1:080", "127.0.0.1:+80", "127.0.0.1:",
		"0.0.0.0:80", "localhost:80", "::1:80", "[::1]:80", "10.0.0.1:80", "127.0.0.2:80", "127.0.0.1.evil.com:80", "example.com:80",
		"127.0.0.1:80\n", " 127.0.0.1:80",
	} {
		if validateTCPEndpoint(bad) == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
}

func TestValidateUDSEndpoint(t *testing.T) {
	if err := validateUDSEndpoint("/tmp/p1/s.sock", "/tmp/p1/s.sock"); err != nil {
		t.Fatal(err)
	}
	if validateUDSEndpoint("/tmp/other.sock", "/tmp/p1/s.sock") == nil || validateUDSEndpoint("", "/tmp/p1/s.sock") == nil {
		t.Fatal("与分配路径不一致的端点应被拒绝")
	}
}

func TestCheckSocketPathLen(t *testing.T) {
	if err := checkSocketPathLen(strings.Repeat("a", maxSocketPath)); err != nil {
		t.Fatal(err)
	}
	if checkSocketPathLen(strings.Repeat("a", maxSocketPath+1)) == nil {
		t.Fatal("超长路径应被拒绝")
	}
}

func TestCheckNoResidue(t *testing.T) {
	if err := checkNoResidue(fs.ErrNotExist, nil); err != nil {
		t.Fatalf("socket 不存在且目录为空应通过：%v", err)
	}
	for name, c := range map[string]struct {
		statErr  error
		leftover []string
	}{
		"socket 仍存在":   {nil, nil},
		"权限错误视为未知而非通过": {fs.ErrPermission, nil},
		"目录里有残留":       {fs.ErrNotExist, []string{"ready"}},
	} {
		if checkNoResidue(c.statErr, c.leftover) == nil {
			t.Errorf("%s 应判失败", name)
		}
	}
}

func TestCheckRefused(t *testing.T) {
	if checkRefused(nil) == nil {
		t.Fatal("退出后仍能拨通应判失败")
	}
	if err := checkRefused(errors.New("refused")); err != nil {
		t.Fatal(err)
	}
}

func TestExitCode(t *testing.T) {
	pass := candidateResult{transport: "uds", outcome: statPass}
	failed := candidateResult{transport: "tcp", outcome: statFail}
	unsup := candidateResult{transport: "uds", outcome: outUnsupported}
	tcpPass := candidateResult{transport: "tcp", outcome: statPass}
	for name, c := range map[string]struct {
		res  []candidateResult
		req  map[string]bool
		want int
	}{
		"全部通过":                  {[]candidateResult{pass, tcpPass}, nil, 0},
		"任何 FAIL 即失败":           {[]candidateResult{pass, failed}, nil, 1},
		"UNSUPPORTED 但另一个 PASS": {[]candidateResult{unsup, tcpPass}, nil, 0},
		"-require 的候选不支持即失败":    {[]candidateResult{unsup, tcpPass}, map[string]bool{"uds": true}, 1},
		"没有任何 PASS":             {[]candidateResult{unsup}, nil, 1},
		"空结果":                   {nil, nil, 1},
	} {
		if got := exitCode(c.res, c.req); got != c.want {
			t.Errorf("%s：退出码 %d，期望 %d", name, got, c.want)
		}
	}
}

// 端到端：只在显式提供 venv 解释器时运行（P1_PYTHON=<python 路径>），默认跳过，不进入任何默认测试路径。
func TestEndToEnd(t *testing.T) {
	python := os.Getenv("P1_PYTHON")
	if python == "" {
		t.Skip("未设置 P1_PYTHON，跳过端到端（手动运行见 README.md）")
	}
	for _, tr := range []string{"uds", "tcp"} {
		r := runCandidate(t.Context(), python, "server.py", tr, 25)
		for _, c := range r.checks {
			if c.status == statFail {
				t.Errorf("%s：%s：%s", tr, c.name, c.detail)
			}
		}
		if r.outcome == outUnsupported {
			t.Logf("%s 在本平台不支持：%v", tr, r.checks)
		}
	}
}
