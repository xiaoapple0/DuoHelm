package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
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
		"-require 的候选没有运行即失败":   {[]candidateResult{tcpPass}, map[string]bool{"uds": true, "tcp": true}, 1},
		"-require 全部已运行且通过":     {[]candidateResult{pass, tcpPass}, map[string]bool{"uds": true, "tcp": true}, 0},
		"-require 的候选 FAIL":     {[]candidateResult{failed, pass}, map[string]bool{"uds": true}, 1},
	} {
		if got := exitCode(c.res, c.req); got != c.want {
			t.Errorf("%s：退出码 %d，期望 %d", name, got, c.want)
		}
	}
}

func TestParseCandidates(t *testing.T) {
	trs, req, err := parseCandidates("uds, tcp", "tcp")
	if err != nil || len(trs) != 2 || trs[0] != "uds" || trs[1] != "tcp" || !req["tcp"] || req["uds"] {
		t.Fatalf("合法参数应通过：%v %v %v", trs, req, err)
	}
	if _, req, err := parseCandidates("uds", ""); err != nil || len(req) != 0 {
		t.Fatalf("空 -require 合法：%v %v", req, err)
	}
	for name, c := range map[string][2]string{
		"-transport 未知":          {"udp", ""},
		"-transport 为空":          {"", ""},
		"-transport 含空项":         {"uds,", ""},
		"-transport 重复":          {"uds,uds", ""},
		"-transport 大小写":         {"UDS", ""},
		"-require 未知（笔误）":        {"uds,tcp", "udp"},
		"-require 含空项":           {"uds,tcp", "uds,"},
		"-require 不在 -transport": {"uds", "tcp"},
		"-require 大小写":           {"uds", "UDS"},
	} {
		if _, _, err := parseCandidates(c[0], c[1]); err == nil {
			t.Errorf("%s 应被拒绝", name)
		}
	}
}

// run 在启动任何候选之前就拒绝非法参数：退出码 2，且不应触碰 Python。
func TestRunRejectsBadFlagsBeforeRunning(t *testing.T) {
	out, err := os.Create(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	for name, args := range map[string][]string{
		"-require 笔误":            {"-python", "no-such-python", "-require", "udp"},
		"-require 不在 -transport": {"-python", "no-such-python", "-transport", "uds", "-require", "tcp"},
		"-transport 未知":          {"-python", "no-such-python", "-transport", "uds,udp"},
		"-timeout 为 0":           {"-python", "no-such-python", "-timeout", "0s"},
		"-timeout 为负":            {"-python", "no-such-python", "-timeout", "-1s"},
		"-messages 过小":           {"-python", "no-such-python", "-messages", "5"},
	} {
		if got := run(args, out, out); got != 2 {
			t.Errorf("%s：退出码 %d，期望 2（参数错误）", name, got)
		}
	}
}

func TestPreflight(t *testing.T) {
	has := func(cs []check) bool { return hasFail(cs) }
	if cs := preflight("tcp", "127.0.0.1:5000", "127.0.0.1:0", nil); has(cs) {
		t.Fatalf("合法 TCP 端点应通过：%v", cs)
	}
	if cs := preflight("uds", "/tmp/p1/s.sock", "/tmp/p1/s.sock", nil); has(cs) {
		t.Fatalf("合法 UDS 端点应通过：%v", cs)
	}
	for name, cs := range map[string][]check{
		"TCP 端点为 0.0.0.0": preflight("tcp", "0.0.0.0:5000", "", nil),
		"TCP 端点为主机名":      preflight("tcp", "localhost:5000", "", nil),
		"UDS 端点被篡改":       preflight("uds", "/tmp/evil.sock", "/tmp/p1/s.sock", nil),
		"UDS 权限/存在性校验失败":  preflight("uds", "/tmp/p1/s.sock", "/tmp/p1/s.sock", errors.New("perm")),
		"TCP 私有目录校验失败":    preflight("tcp", "127.0.0.1:5000", "", errors.New("perm")),
	} {
		if !has(cs) {
			t.Errorf("%s 应产生 FAIL（调用方据此停止，不得拨号）：%v", name, cs)
		}
	}
}

// 第二道防线：tcp 拨号函数自己也拒绝非严格回环端点，不依赖上游校验。
// 用一个真实可连的监听端证明“被拒绝”来自校验，而不是碰巧连接失败。
func TestDialFuncRefusesNonLoopbackTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, ep := range []string{"localhost:" + port, "[::1]:" + port, "127.0.0.1:0", "0.0.0.0:1", ""} {
		c, err := dialFunc("tcp", ep)(ctx, "")
		if err == nil {
			_ = c.Close()
			t.Errorf("tcp 端点 %q 不应被拨号", ep)
		}
	}
	if n := accepted.Load(); n != 0 {
		t.Errorf("监听端收到 %d 个连接，应为 0", n)
	}
	// 对照：严格的 127.0.0.1:<端口> 必须能拨通，证明上面的拒绝不是监听端坏了。
	c, err := dialFunc("tcp", "127.0.0.1:"+port)(ctx, "")
	if err != nil {
		t.Fatalf("严格回环端点应可拨通：%v", err)
	}
	_ = c.Close()
}

func TestTailIsUTF8Safe(t *testing.T) {
	// 末尾加一个 ASCII 字符使总长不是 3 的倍数，截取起点必然落在某个“中”的中间。
	s := strings.Repeat("中", 400) + "a"
	got := tail(s)
	if !strings.HasPrefix(got, "…") || !utf8Valid(got) {
		t.Fatalf("tail 切开了多字节字符：%q", got)
	}
	if tail("  short ") != "short" {
		t.Fatal("短文本应原样（去首尾空白）返回")
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "\uFFFD") == s }

func TestMarkdownDetailIsSingleLine(t *testing.T) {
	md := markdown([]candidateResult{{transport: "uds", outcome: statFail, checks: []check{{"n", statFail, "a|b\nc\r\nd"}}}})
	for _, l := range strings.Split(strings.TrimSpace(md), "\n") {
		if strings.HasPrefix(l, "| n |") && !strings.HasSuffix(l, "|") {
			t.Fatalf("表格行被换行截断：%q", l)
		}
	}
	if strings.Contains(md, "c\nd") || strings.Contains(md, "\r") {
		t.Fatalf("detail 中的换行未被替换：%q", md)
	}
}

// 子进程助手：由 TestWaitReadyExitCodes 以本测试二进制自身充当“服务端”，按 DUOHELM_PLUGIN_TRANSPORT 的值退出。
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("DUOHELM_PLUGIN_TRANSPORT")
	if !strings.HasPrefix(mode, "helper-") {
		t.Skip("仅作为子进程助手使用")
	}
	if strings.HasSuffix(mode, "-marker") {
		_, _ = fmt.Fprintln(os.Stderr, "P1-UNSUPPORTED: helper says no")
	}
	switch mode {
	case "helper-exit3-marker":
		os.Exit(3)
	case "helper-exit0-marker":
		os.Exit(0)
	case "helper-exit1-marker":
		os.Exit(1)
	case "helper-exit3-nomarker":
		os.Exit(3)
	}
	os.Exit(9)
}

// 只有“退出码恰为 3 且带标记”才是 UNSUPPORTED；其余提前退出一律是失败（不得掩盖崩溃）。
func TestWaitReadyExitCodes(t *testing.T) {
	for mode, wantUnsupported := range map[string]bool{
		"helper-exit3-marker":   true,
		"helper-exit0-marker":   false,
		"helper-exit1-marker":   false,
		"helper-exit3-nomarker": false,
	} {
		dir := t.TempDir()
		srv, err := startServer(serverConfig{python: os.Args[0], script: "-test.run=^TestHelperProcess$", transport: mode, endpoint: "x", readyFile: dir + "/ready", token: "t"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = srv.waitReady(ctx, dir+"/ready")
		cancel()
		srv.kill()
		var u *errUnsupported
		if got := errors.As(err, &u); got != wantUnsupported {
			t.Errorf("%s：UNSUPPORTED=%v，期望 %v（err=%v）", mode, got, wantUnsupported, err)
		}
		if err == nil {
			t.Errorf("%s：不应成功就绪", mode)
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
		// 不能只“没有 FAIL”：整体退出码必须为 0（即至少一个 PASS）。
		if code := exitCode([]candidateResult{r}, map[string]bool{tr: r.outcome == statPass}); code != 0 {
			t.Errorf("%s：结论 %s，退出码 %d", tr, r.outcome, code)
		}
	}
}

// 服务端配置自检：坏配置必须以非 0 退出，并且不得写出就绪文件（fail-closed）。
func TestServerRejectsBadConfig(t *testing.T) {
	python := os.Getenv("P1_PYTHON")
	if python == "" {
		t.Skip("未设置 P1_PYTHON，跳过")
	}
	for name, c := range map[string]serverConfig{
		"空 Token":   {transport: "tcp", endpoint: "127.0.0.1:0", token: ""},
		"tcp 非回环端点": {transport: "tcp", endpoint: "0.0.0.0:0", token: "t"},
		"tcp 固定端口":  {transport: "tcp", endpoint: "127.0.0.1:5", token: "t"},
		"未知传输":      {transport: "pipe", endpoint: "x", token: "t"},
	} {
		dir := t.TempDir()
		c.python, c.script, c.readyFile = python, "server.py", dir+"/ready"
		srv, err := startServer(c)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = srv.waitReady(ctx, c.readyFile)
		cancel()
		srv.kill()
		var u *errUnsupported
		if err == nil || errors.As(err, &u) {
			t.Errorf("%s：应以普通错误退出（非就绪、非 UNSUPPORTED）：%v", name, err)
		}
		if _, statErr := os.Stat(c.readyFile); statErr == nil {
			t.Errorf("%s：不应写出就绪文件", name)
		}
	}
}

// 服务端对重复的 authorization 条目 fail-closed：即便两个条目都是正确 Token，也必须拒绝；单个正确条目才通过。
func TestServerRejectsMultipleAuthorization(t *testing.T) {
	python := os.Getenv("P1_PYTHON")
	if python == "" {
		t.Skip("未设置 P1_PYTHON，跳过")
	}
	token, err := newToken()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ready := dir + "/ready"
	srv, err := startServer(serverConfig{python: python, script: "server.py", transport: "tcp", endpoint: "127.0.0.1:0", readyFile: ready, token: token})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.kill()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ep, err := srv.waitReady(ctx, ready)
	if err != nil {
		t.Fatal(err)
	}
	cc, err := newClient("tcp", ep, "") // 拦截器不加头，头由下面的 ctx 手工给出
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	bearer := "Bearer " + token
	two := metadata.AppendToOutgoingContext(ctx, "authorization", bearer, "authorization", bearer)
	if _, err := callUnary(two, cc, "x"); wantCode(err, codes.Unauthenticated) != nil {
		t.Errorf("两个 authorization 条目应被拒绝：%v", err)
	}
	if _, err := callBidi(two, cc, makeMsgs(3)); wantCode(err, codes.Unauthenticated) != nil {
		t.Errorf("流式：两个 authorization 条目应被拒绝：%v", err)
	}
	one := metadata.AppendToOutgoingContext(ctx, "authorization", bearer)
	if got, err := callUnary(one, cc, "x"); err != nil || got != "echo:x" {
		t.Errorf("单个正确条目应通过：%q %v", got, err)
	}
	if err := srv.stop(15 * time.Second); err != nil {
		t.Error(err)
	}
}

// 子进程助手：充当有缺陷的服务端，把 localhost:<TESTONLY_BAD_PORT>（主机不是严格的 127.0.0.1，但确实可连）
// 写进就绪文件，然后阻塞到 stdin EOF。端口经环境变量传入（startServer 只过滤 DUOHELM_ 与 P1_ 前缀）。
func TestHelperBadReady(t *testing.T) {
	ready, port := os.Getenv("DUOHELM_READY_FILE"), os.Getenv("TESTONLY_BAD_PORT")
	if ready == "" || port == "" {
		t.Skip("仅作为子进程助手使用")
	}
	if err := os.WriteFile(ready, []byte("localhost:"+port), 0o600); err != nil {
		os.Exit(8)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// fail-closed：就绪文件端点校验失败后，探针必须立即停止——不得继续跑鉴权/往返检查，更不得带着 Token 去拨号。
func TestRunCandidateStopsAfterBadEndpoint(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	t.Setenv("TESTONLY_BAD_PORT", port)

	r := runCandidate(t.Context(), os.Args[0], "-test.run=^TestHelperBadReady$", "tcp", 20)
	if r.outcome != statFail {
		t.Fatalf("端点校验失败的候选应判 FAIL，实际 %s：%v", r.outcome, r.checks)
	}
	for _, c := range r.checks {
		if strings.Contains(c.name, "Token") || strings.Contains(c.name, "往返") || strings.Contains(c.name, "双向流") {
			t.Errorf("校验失败后不应继续执行 %q", c.name)
		}
	}
	if n := accepted.Load(); n != 0 {
		t.Errorf("校验失败后不应有任何拨号，监听端收到 %d 个连接", n)
	}
}
