package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// 本文件测试 duohelm gateway list|pair|unpair（Issue #85 G3b-2）：对进程内假内核，不联网。

func (f *fakeKernel) ListGateways(_ context.Context, r *connect.Request[kernelv1.ListGatewaysRequest]) (*connect.Response[kernelv1.ListGatewaysResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.ListGatewaysResponse{Gateways: f.gateways}), nil
}

func (f *fakeKernel) PairGateway(_ context.Context, r *connect.Request[kernelv1.PairGatewayRequest]) (*connect.Response[kernelv1.PairGatewayResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(f.pairResp), nil
}

func (f *fakeKernel) UnpairGateway(_ context.Context, r *connect.Request[kernelv1.UnpairGatewayRequest]) (*connect.Response[kernelv1.UnpairGatewayResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&kernelv1.UnpairGatewayResponse{}), nil
}

const (
	testPairCode = "ABCD-EFGH-JKLM-NPQR"
	testGWFinger = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func twoGateways() []*kernelv1.GatewayInfo {
	return []*kernelv1.GatewayInfo{
		{GatewayId: "00112233445566778899aabbccddeeff", Name: "办公室", Addr: "10.0.0.5:7443", ServerFingerprint: testGWFinger,
			State: kernelv1.GatewayState_GATEWAY_STATE_ONLINE, Enabled: true, PairedAtNs: testNow.UnixNano()},
		{GatewayId: "ffeeddccbbaa99887766554433221100", Name: "家里\n伪造行", Addr: "100.64.0.9:7443", ServerFingerprint: testGWFinger,
			State: kernelv1.GatewayState_GATEWAY_STATE_UNSPECIFIED, Enabled: false, PairedAtNs: testNow.UnixNano()},
	}
}

func TestGatewayListHuman(t *testing.T) {
	dir, fk := stateDir(t)
	fk.gateways = twoGateways()
	r := exec(t, Env{}, "--data-dir", dir, "gateway", "list")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("code=%d err=%v stderr=%q", r.code, r.err, r.stderr)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("应是表头加两行（服务端文本里的换行必须被转义）: %q", r.stdout)
	}
	for _, want := range []string{"ID", "NAME", "ADDR", "STATE", "ENABLED", "PAIRED AT"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("表头缺 %q: %q", want, lines[0])
		}
	}
	if !strings.Contains(lines[1], "办公室") || !strings.Contains(lines[1], "online") || !strings.Contains(lines[1], "yes") {
		t.Errorf("第一行 = %q", lines[1])
	}
	// 未设置的状态必须显示为 unknown，绝不当作 online。
	if !strings.Contains(lines[2], "unknown") || strings.Contains(lines[2], "online") || !strings.Contains(lines[2], `\x0a`) {
		t.Errorf("第二行 = %q", lines[2])
	}
	assertCLIHeaders(t, fk)
}

func TestGatewayListEmpty(t *testing.T) {
	dir, _ := stateDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "gateway", "list")
	if r.code != 0 || r.stdout != "没有已配对的网关\n" {
		t.Fatalf("code=%d stdout=%q", r.code, r.stdout)
	}
}

func TestGatewayListJSON(t *testing.T) {
	dir, fk := stateDir(t)
	fk.gateways = twoGateways()
	r := exec(t, Env{}, "--data-dir", dir, "--json", "gateway", "list")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("code=%d err=%v stderr=%q", r.code, r.err, r.stderr)
	}
	var doc struct {
		Gateways []struct {
			GatewayID string `json:"gateway_id"`
			State     string `json:"state"`
			Enabled   bool   `json:"enabled"`
		} `json:"gateways"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout 不是一个 JSON 文档: %v\n%s", err, r.stdout)
	}
	if len(doc.Gateways) != 2 || doc.Gateways[0].State != "GATEWAY_STATE_ONLINE" || !doc.Gateways[0].Enabled {
		t.Errorf("JSON = %+v", doc)
	}
}

func TestGatewayPairHumanWithWarning(t *testing.T) {
	dir, fk := stateDir(t)
	fk.pairResp = &kernelv1.PairGatewayResponse{
		Gateway:  twoGateways()[0],
		Warnings: []string{"目标地址既不是回环也不是私网地址：建议先用 WireGuard 或 Tailscale 等虚拟内网"},
	}
	r := exec(t, Env{}, "--data-dir", dir, "gateway", "pair", "--name", "办公室", "--addr", "203.0.113.7:7443",
		"--code", testPairCode, "--fingerprint", testGWFinger)
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	if !strings.Contains(r.stdout, "办公室") || !strings.Contains(r.stdout, "online") {
		t.Errorf("stdout 应是新网关的表: %q", r.stdout)
	}
	// 非私网地址的安全提示写到 stderr，不混进可解析的 stdout。
	if !strings.Contains(r.stderr, "警告: ") || !strings.Contains(r.stderr, "WireGuard") || !strings.Contains(r.stderr, "Tailscale") {
		t.Errorf("stderr 缺 WireGuard / Tailscale 提示: %q", r.stderr)
	}
	if strings.Contains(r.stdout, "WireGuard") {
		t.Errorf("提示不得写进 stdout: %q", r.stdout)
	}
	reqs := fk.requests()
	req, ok := reqs[0].(*kernelv1.PairGatewayRequest)
	if len(reqs) != 1 || !ok || req.GetName() != "办公室" || req.GetAddr() != "203.0.113.7:7443" ||
		req.GetPairingCode() != testPairCode || req.GetServerFingerprint() != testGWFinger {
		t.Errorf("请求 = %v", reqs)
	}
	assertNoCode(t, r)
}

func TestGatewayPairPrivateAddrHasNoWarning(t *testing.T) {
	dir, fk := stateDir(t)
	fk.pairResp = &kernelv1.PairGatewayResponse{Gateway: twoGateways()[0]}
	r := exec(t, Env{}, "--data-dir", dir, "gateway", "pair", "--name", "n", "--addr", "10.0.0.5:7443", "--code", testPairCode)
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("code=%d stderr=%q", r.code, r.stderr)
	}
	if got := fk.requests()[0].(*kernelv1.PairGatewayRequest).GetServerFingerprint(); got != "" {
		t.Errorf("省略 --fingerprint 应发空串，实际 %q", got)
	}
}

func TestGatewayPairJSON(t *testing.T) {
	dir, fk := stateDir(t)
	fk.pairResp = &kernelv1.PairGatewayResponse{Gateway: twoGateways()[0], Warnings: []string{"提示 WireGuard"}}
	r := exec(t, Env{}, "--data-dir", dir, "--json", "gateway", "pair", "--name", "n", "--addr", "10.0.0.5:7443", "--code", testPairCode)
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("code=%d err=%v stderr=%q", r.code, r.err, r.stderr)
	}
	var doc struct {
		Gateway struct {
			GatewayID string `json:"gateway_id"`
		} `json:"gateway"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout 不是一个 JSON 文档: %v\n%s", err, r.stdout)
	}
	if doc.Gateway.GatewayID == "" || len(doc.Warnings) != 1 {
		t.Errorf("JSON = %+v", doc)
	}
	assertNoCode(t, r)
}

// 服务端返回的错误或提示即便夹带了配对码（原文、大小写变体、去掉连字符的写法），CLI 也在输出前抹掉；
// 退出码仍按原错误链判定。
func TestGatewayPairRedactsCodeEverywhere(t *testing.T) {
	leaks := map[string]string{
		"原文":     "网关拒绝 " + testPairCode,
		"小写":     "网关拒绝 " + strings.ToLower(testPairCode),
		"去连字符":   "网关拒绝 " + strings.ReplaceAll(testPairCode, "-", ""),
		"去连字符小写": "网关拒绝 " + strings.ToLower(strings.ReplaceAll(testPairCode, "-", "")),
	}
	for name, msg := range leaks {
		t.Run("错误/"+name, func(t *testing.T) {
			dir, fk := stateDir(t)
			fk.rpcErr = connect.NewError(connect.CodeFailedPrecondition, errors.New(msg))
			for _, json := range []bool{false, true} {
				args := []string{"--data-dir", dir, "gateway", "pair", "--name", "n", "--addr", "10.0.0.5:7443", "--code", testPairCode}
				if json {
					args = append([]string{"--json"}, args...)
				}
				r := exec(t, Env{}, args...)
				if r.code != 1 || r.stdout != "" {
					t.Fatalf("json=%v code=%d stdout=%q err=%v", json, r.code, r.stdout, r.err)
				}
				assertNoCode(t, r)
				if !strings.Contains(r.err.Error(), "网关拒绝") || !strings.Contains(r.err.Error(), redactedCode) {
					t.Errorf("错误应保留原因并以 %s 替换配对码: %v", redactedCode, r.err)
				}
			}
		})
		t.Run("提示/"+name, func(t *testing.T) {
			dir, fk := stateDir(t)
			fk.pairResp = &kernelv1.PairGatewayResponse{Gateway: twoGateways()[0], Warnings: []string{msg}}
			for _, json := range []bool{false, true} {
				args := []string{"--data-dir", dir, "gateway", "pair", "--name", "n", "--addr", "10.0.0.5:7443", "--code", testPairCode}
				if json {
					args = append([]string{"--json"}, args...)
				}
				r := exec(t, Env{}, args...)
				if r.code != 0 {
					t.Fatalf("json=%v code=%d err=%v", json, r.code, r.err)
				}
				assertNoCode(t, r)
			}
		})
	}
}

// 抹掉配对码不能改变退出码的判定：连接内核失败仍是 3。
func TestGatewayPairCannotReachKernelExitCode3(t *testing.T) {
	r := exec(t, Env{}, "--data-dir", t.TempDir(), "gateway", "pair", "--name", "n", "--addr", "10.0.0.5:7443", "--code", testPairCode)
	if r.code != 3 || !errors.Is(r.err, client.ErrNotRunning) {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	assertNoCode(t, r)
}

func TestGatewayPairErrorExitCodes(t *testing.T) {
	for _, code := range []connect.Code{connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeInternal} {
		dir, fk := stateDir(t)
		fk.rpcErr = connect.NewError(code, errors.New("内核说不行"))
		r := exec(t, Env{}, "--data-dir", dir, "gateway", "pair", "--name", "n", "--addr", "10.0.0.5:7443", "--code", testPairCode)
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "内核说不行") {
			t.Errorf("%v: code=%d stdout=%q err=%v", code, r.code, r.stdout, r.err)
		}
	}
	dir, fk := stateDir(t)
	fk.rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("nope"))
	if r := exec(t, Env{}, "--data-dir", dir, "gateway", "pair", "--name", "n", "--addr", "a:1", "--code", testPairCode); r.code != 3 {
		t.Errorf("鉴权失败退出码 = %d，期望 3", r.code)
	}
}

// 用法错误（退出码 2）：缺参数、空白参数、多余位置参数；都不发请求，也不回显 --code 的取值。
func TestGatewayPairUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"缺 --name":         {"gateway", "pair", "--addr", "a:1", "--code", testPairCode},
		"缺 --addr":         {"gateway", "pair", "--name", "n", "--code", testPairCode},
		"缺 --code":         {"gateway", "pair", "--name", "n", "--addr", "a:1"},
		"--name 空白":        {"gateway", "pair", "--name", " ", "--addr", "a:1", "--code", testPairCode},
		"--addr 空白":        {"gateway", "pair", "--name", "n", "--addr", "", "--code", testPairCode},
		"--code 空白":        {"gateway", "pair", "--name", "n", "--addr", "a:1", "--code", "  "},
		"--fingerprint 空白": {"gateway", "pair", "--name", "n", "--addr", "a:1", "--code", testPairCode, "--fingerprint", " "},
		"多余位置参数":           {"gateway", "pair", "--name", "n", "--addr", "a:1", "--code", testPairCode, testPairCode},
		"未知参数":             {"gateway", "pair", "--name", "n", "--addr", "a:1", "--code", testPairCode, "--bogus"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			dir, fk := stateDir(t)
			r := exec(t, Env{}, append([]string{"--data-dir", dir}, args...)...)
			if r.code != 2 || r.stdout != "" {
				t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
			}
			if n := len(fk.requests()); n != 0 {
				t.Errorf("用法错误不应发请求，实际 %d 个", n)
			}
			assertNoCode(t, r)
		})
	}
}

func TestGatewayUnpair(t *testing.T) {
	dir, fk := stateDir(t)
	r := exec(t, Env{}, "--data-dir", dir, "gateway", "unpair", "00112233445566778899aabbccddeeff")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("code=%d err=%v stderr=%q", r.code, r.err, r.stderr)
	}
	if !strings.Contains(r.stdout, "00112233445566778899aabbccddeeff") || !strings.Contains(r.stdout, "duohelm-gateway unpair") {
		t.Errorf("stdout 应点明网关主机上仍需 unpair: %q", r.stdout)
	}
	reqs := fk.requests()
	if len(reqs) != 1 || reqs[0].(*kernelv1.UnpairGatewayRequest).GetGatewayId() != "00112233445566778899aabbccddeeff" {
		t.Errorf("请求 = %v", reqs)
	}
	assertCLIHeaders(t, fk)

	rj := exec(t, Env{}, "--data-dir", dir, "--json", "gateway", "unpair", "abc")
	if rj.code != 0 || rj.stderr != "" {
		t.Fatalf("--json: code=%d err=%v", rj.code, rj.err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(rj.stdout), &doc); err != nil {
		t.Errorf("--json 输出不是 JSON 文档: %v\n%s", err, rj.stdout)
	}
}

func TestGatewayUnpairErrors(t *testing.T) {
	dir, fk := stateDir(t)
	fk.rpcErr = connect.NewError(connect.CodeNotFound, errors.New("没有该网关"))
	r := exec(t, Env{}, "--data-dir", dir, "gateway", "unpair", "abc")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "没有该网关") {
		t.Errorf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
	for name, args := range map[string][]string{
		"缺网关 ID":  {"gateway", "unpair"},
		"空白网关 ID": {"gateway", "unpair", " "},
		"多余参数":    {"gateway", "unpair", "a", "b"},
	} {
		d2, f2 := stateDir(t)
		if r := exec(t, Env{}, append([]string{"--data-dir", d2}, args...)...); r.code != 2 || len(f2.requests()) != 0 {
			t.Errorf("%s: code=%d err=%v", name, r.code, r.err)
		}
	}
	if r := exec(t, Env{}, "--data-dir", t.TempDir(), "gateway", "unpair", "abc"); r.code != 3 {
		t.Errorf("内核未运行退出码 = %d，期望 3", r.code)
	}
}

func TestGatewayListErrors(t *testing.T) {
	dir, fk := stateDir(t)
	fk.rpcErr = connect.NewError(connect.CodeInternal, errors.New("读库失败"))
	r := exec(t, Env{}, "--data-dir", dir, "--json", "gateway", "list")
	if r.code != 1 || r.stdout != "" {
		t.Errorf("code=%d stdout=%q", r.code, r.stdout)
	}
	if r := exec(t, Env{}, "--data-dir", t.TempDir(), "gateway", "list"); r.code != 3 {
		t.Errorf("内核未运行退出码 = %d，期望 3", r.code)
	}
	if r := exec(t, Env{}, "--data-dir", dir, "gateway"); r.code != 2 || r.stdout != "" {
		t.Errorf("缺子命令: code=%d stdout=%q", r.code, r.stdout)
	}
	if r := exec(t, Env{}, "--data-dir", dir, "gateway", "list", "extra"); r.code != 2 {
		t.Errorf("多余参数: code=%d", r.code)
	}
}

// assertNoCode 断言配对码（原文与去连字符的规范写法，不区分大小写）没有出现在 stdout、stderr 与错误信息里。
func assertNoCode(t *testing.T, r result) {
	t.Helper()
	for name, s := range map[string]string{"stdout": r.stdout, "stderr": r.stderr, "error": errString(r.err)} {
		low := strings.ToLower(s)
		for _, c := range []string{testPairCode, strings.ReplaceAll(testPairCode, "-", "")} {
			if strings.Contains(low, strings.ToLower(c)) {
				t.Errorf("%s 含配对码: %q", name, s)
			}
		}
	}
}
