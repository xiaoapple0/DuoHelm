package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 本文件是跨机网关的端到端测试（Issue #85 G3b-2）：真实的 duohelm 与 duohelm-gateway 两个二进制（由测试按当前源码构建），
// 各自一个真实进程、各用独立的临时数据目录，经回环地址上的真实 mTLS 通信；网关用进程内模拟回声后端（不带 --plugin-dir）。
// 全程只通过两个二进制的命令行驱动与观察：duohelm gateway pair|list|unpair、duohelm halt|resume 与 duohelm-gateway pair|status。
// 不联网、不读写宿主的真实配置与密钥库（密钥库用 file 后端 + 沙箱里的口令文件）。

const (
	e2eBuildTimeout = 5 * time.Minute
	e2eCmdTimeout   = 30 * time.Second
	e2eWait         = 60 * time.Second // 等待某个状态出现的上限；内核重连有 1s 起翻倍的退避，留足余量
	e2ePoll         = 100 * time.Millisecond
)

var e2eBuild struct {
	once           sync.Once
	dir            string
	duohelm, gwBin string
	err            error
}

func TestMain(m *testing.M) {
	if os.Getenv(fakeUVEnv) != "" { // 假 uv：daemon 自动准备环境的测试把本测试二进制当作 uv 运行（见 daemon_venv_test.go）
		os.Exit(fakeUVMain(os.Args[1:]))
	}
	code := m.Run()
	if e2eBuild.dir != "" {
		_ = os.RemoveAll(e2eBuild.dir)
	}
	os.Exit(code)
}

// e2eBinaries 构建并返回两个真实二进制的路径。必须在 testsandbox.New 之前调用（构建需要宿主的 Go 环境，沙箱会改写用户目录）。
func e2eBinaries(t *testing.T) (duohelm, gateway string) {
	t.Helper()
	e2eBuild.once.Do(func() {
		root, err := e2eModuleRoot()
		if err != nil {
			e2eBuild.err = err
			return
		}
		if e2eBuild.dir, err = os.MkdirTemp("", "gateway-e2e-"); err != nil {
			e2eBuild.err = err
			return
		}
		ext := ""
		if runtime.GOOS == "windows" {
			ext = ".exe"
		}
		e2eBuild.duohelm = filepath.Join(e2eBuild.dir, "duohelm"+ext)
		e2eBuild.gwBin = filepath.Join(e2eBuild.dir, "duohelm-gateway"+ext)
		ctx, cancel := context.WithTimeout(context.Background(), e2eBuildTimeout)
		defer cancel()
		for out, pkg := range map[string]string{e2eBuild.duohelm: "./kernel/cmd/duohelm", e2eBuild.gwBin: "./gateway/cmd/duohelm-gateway"} {
			cmd := exec.CommandContext(ctx, "go", "build", "-o", out, pkg)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0") // 与发布口径一致：纯 Go、无 CGO
			if b, err := cmd.CombinedOutput(); err != nil {
				e2eBuild.err = fmt.Errorf("构建 %s 失败: %w\n%s", pkg, err, b)
				return
			}
		}
	})
	if e2eBuild.err != nil {
		t.Fatal(e2eBuild.err)
	}
	return e2eBuild.duohelm, e2eBuild.gwBin
}

// e2eModuleRoot 从当前目录向上找根模块的 go.mod。
func e2eModuleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.TrimSpace(line) == "module github.com/xiaoapple0/duohelm" {
					return dir, nil
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("找不到根模块的 go.mod")
		}
		dir = parent
	}
}

// e2eFreePort 取一个当前空闲的回环端口。网关重启必须沿用同一个端口（内核按配对时的地址重连），所以不能用端口 0。
func e2eFreePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

type e2eEnv struct {
	t                *testing.T
	sb               *testsandbox.Sandbox
	duohelm, gwBin   string
	kernelDir, gwDir string
	gwAddr           string
	logs             map[string]string // 名称 → 日志文件路径
}

// run 运行一次命令行并返回 stdout、stderr 与退出码（启动失败或超时直接让测试失败）。
func (e *e2eEnv) run(bin string, args ...string) (stdout, stderr string, code int) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), e2eCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			e.t.Fatalf("运行 %s %v: %v", filepath.Base(bin), args, err)
		}
		return so.String(), se.String(), ee.ExitCode()
	}
	return so.String(), se.String(), 0
}

// kernelCLI 运行 duohelm --data-dir <内核目录> --json <args…>。
func (e *e2eEnv) kernelCLI(args ...string) (string, string, int) {
	e.t.Helper()
	return e.run(e.duohelm, append([]string{"--data-dir", e.kernelDir, "--json"}, args...)...)
}

func (e *e2eEnv) gatewayCLI(args ...string) (string, string, int) {
	e.t.Helper()
	return e.run(e.gwBin, append([]string{"--data-dir", e.gwDir}, args...)...)
}

// start 启动一个长期运行的进程，stderr 写进日志文件（失败时随测试输出）。
func (e *e2eEnv) start(name, bin string, args ...string) *testsandbox.Proc {
	e.t.Helper()
	logPath := filepath.Join(e.sb.Root, name+".log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // 子进程已继承句柄，父进程这份可以关
	e.logs[name] = logPath
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = f, f
	p, err := e.sb.Start(cmd)
	if err != nil {
		e.t.Fatalf("启动 %s: %v", name, err)
	}
	return p
}

// logText 返回全部日志文件的文本（用于“配对码不进日志”的断言与失败时的现场）。
func (e *e2eEnv) logText() string {
	var b strings.Builder
	for name, p := range e.logs {
		data, _ := os.ReadFile(p)
		fmt.Fprintf(&b, "=== %s ===\n%s\n", name, data)
	}
	return b.String()
}

// await 轮询 cond 直到为真；超时让测试失败并附上两个进程的日志。
func (e *e2eEnv) await(what string, cond func() (bool, string)) {
	e.t.Helper()
	deadline := time.Now().Add(e2eWait)
	last := ""
	for {
		ok, detail := cond()
		if ok {
			return
		}
		last = detail
		if time.Now().After(deadline) {
			e.t.Fatalf("%v 内没有等到 %s；最后一次观察: %s\n%s", e2eWait, what, last, e.logText())
		}
		time.Sleep(e2ePoll)
	}
}

type gwStatus struct {
	Paired bool `json:"paired"`
	State  struct {
		Isolated          bool `json:"isolated"`
		Halted            bool `json:"halted"`
		ExecutionDisabled bool `json:"execution_disabled"`
	} `json:"state"`
}

// gatewayStatus 读网关本机的 status --json；网关未运行时 ok 为 false。
func (e *e2eEnv) gatewayStatus() (st gwStatus, ok bool, raw string) {
	e.t.Helper()
	out, stderr, code := e.gatewayCLI("status", "--json")
	if code != 0 {
		return st, false, fmt.Sprintf("exit=%d stderr=%s", code, stderr)
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		e.t.Fatalf("网关 status --json 不是 JSON: %v\n%s", err, out)
	}
	return st, true, out
}

type listedGateway struct {
	GatewayID string `json:"gateway_id"`
	Name      string `json:"name"`
	Addr      string `json:"addr"`
	State     string `json:"state"`
	Enabled   bool   `json:"enabled"`
}

func (e *e2eEnv) listGateways() []listedGateway {
	e.t.Helper()
	out, stderr, code := e.kernelCLI("gateway", "list")
	if code != 0 {
		e.t.Fatalf("duohelm gateway list 退出码 %d: %s", code, stderr)
	}
	var doc struct {
		Gateways []listedGateway `json:"gateways"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		e.t.Fatalf("gateway list --json 不是 JSON: %v\n%s", err, out)
	}
	return doc.Gateways
}

// awaitKernelState 等内核报告唯一的网关处于 want 状态。
func (e *e2eEnv) awaitKernelState(want string) listedGateway {
	e.t.Helper()
	var got listedGateway
	e.await("内核报告网关 "+want, func() (bool, string) {
		gws := e.listGateways()
		if len(gws) != 1 {
			return false, fmt.Sprintf("网关数 = %d", len(gws))
		}
		got = gws[0]
		return got.State == want, "state=" + got.State
	})
	return got
}

func (e *e2eEnv) awaitGatewayHalted(halted bool) {
	e.t.Helper()
	e.await(fmt.Sprintf("网关 halted=%v 且已解除失联保护", halted), func() (bool, string) {
		st, ok, raw := e.gatewayStatus()
		return ok && st.Paired && !st.State.Isolated && st.State.Halted == halted, raw
	})
}

func TestGatewayEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("端到端测试需要构建并启动两个真实二进制，-short 下跳过")
	}
	duohelm, gwBin := e2eBinaries(t)
	sb := testsandbox.New(t)
	e := &e2eEnv{
		t: t, sb: sb, duohelm: duohelm, gwBin: gwBin,
		kernelDir: filepath.Join(sb.Root, "kernel-data"), gwDir: filepath.Join(sb.Root, "gateway-data"),
		gwAddr: e2eFreePort(t), logs: map[string]string{},
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("进程日志:\n%s", e.logText())
		}
	})

	// 口令文件必须仅本人可访问（Windows 上校验 DACL）：放进私有目录。
	pwDir := filepath.Join(sb.Root, "pw")
	mkPrivateDir(t, pwDir)
	pw := filepath.Join(pwDir, "passphrase")
	writeSecretFile(t, pw, "e2e correct horse\n")
	pluginsDir := filepath.Join(sb.Root, "plugins")
	if err := os.Mkdir(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	startGateway := func() *testsandbox.Proc {
		p := e.start("gateway", gwBin, "--data-dir", e.gwDir, "serve", "--listen", e.gwAddr)
		e.await("网关管理服务就绪", func() (bool, string) {
			select {
			case <-p.Done():
				e.t.Fatalf("网关在就绪前退出: %v\n%s", p.Wait(), e.logText())
			default:
			}
			_, ok, raw := e.gatewayStatus()
			return ok, raw
		})
		return p
	}
	gw := startGateway()
	e.start("daemon", duohelm, "daemon", "--plugins-dir", pluginsDir, "--data-dir", e.kernelDir,
		"--secrets-backend", "file", "--secrets-passphrase-file", pw)
	e.await("内核控制 API 就绪", func() (bool, string) {
		_, stderr, code := e.kernelCLI("status")
		return code == 0, fmt.Sprintf("exit=%d %s", code, stderr)
	})
	if gws := e.listGateways(); len(gws) != 0 {
		t.Fatalf("配对前不应有网关: %+v", gws)
	}

	// ---- 1. 配对：网关本机生成配对码，内核用 duohelm gateway pair 配对 ----
	out, stderr, code := e.gatewayCLI("pair", "--json")
	if code != 0 {
		t.Fatalf("duohelm-gateway pair 退出码 %d: %s", code, stderr)
	}
	var pairing struct {
		PairingCode           string `json:"pairing_code"`
		ServerCertFingerprint string `json:"server_cert_fingerprint"`
		GatewayID             string `json:"gateway_id"`
	}
	if err := json.Unmarshal([]byte(out), &pairing); err != nil || pairing.PairingCode == "" || len(pairing.ServerCertFingerprint) != 64 {
		t.Fatalf("配对码输出不合法: %v\n%s", err, out)
	}
	pout, pstderr, pcode := e.kernelCLI("gateway", "pair", "--name", "e2e网关", "--addr", e.gwAddr,
		"--code", pairing.PairingCode, "--fingerprint", pairing.ServerCertFingerprint)
	if pcode != 0 {
		t.Fatalf("duohelm gateway pair 退出码 %d: %s\n%s", pcode, pstderr, e.logText())
	}
	var paired struct {
		Gateway listedGateway `json:"gateway"`
	}
	if err := json.Unmarshal([]byte(pout), &paired); err != nil || paired.Gateway.GatewayID != pairing.GatewayID || paired.Gateway.Name != "e2e网关" {
		t.Fatalf("配对响应与网关给出的标识不符: %v\n%s", err, pout)
	}
	// 配对码一次性：同一个码再配对必须失败（退出码 1），且错误里没有它。
	_, rstderr, rcode := e.kernelCLI("gateway", "pair", "--name", "重复", "--addr", e.gwAddr, "--code", pairing.PairingCode)
	if rcode != 1 || strings.Contains(strings.ToLower(rstderr), strings.ToLower(pairing.PairingCode)) {
		t.Errorf("重复使用配对码: 退出码 %d（期望 1），stderr=%q", rcode, rstderr)
	}

	// ---- 2. 在线查询：内核报告 online，网关本机报告已配对且已解除失联保护 ----
	gwInfo := e.awaitKernelState("GATEWAY_STATE_ONLINE")
	if gwInfo.GatewayID != pairing.GatewayID || gwInfo.Addr != e.gwAddr || !gwInfo.Enabled {
		t.Errorf("gateway list = %+v", gwInfo)
	}
	e.awaitGatewayHalted(false)
	if hout, hstderr, hcode := e.run(duohelm, "--data-dir", e.kernelDir, "gateway", "list"); hcode != 0 || !strings.Contains(hout, "online") || hstderr != "" {
		t.Errorf("人类输出: exit=%d stdout=%q stderr=%q", hcode, hout, hstderr)
	}

	// ---- 3. duohelm halt 同步到网关：网关进入急停态，拒绝转发（连接保持在线） ----
	if _, hstderr, hcode := e.kernelCLI("halt", "--reason", "e2e 急停"); hcode != 0 {
		t.Fatalf("duohelm halt 退出码 %d: %s", hcode, hstderr)
	}
	e.awaitGatewayHalted(true)
	if got := e.listGateways(); len(got) != 1 || got[0].State != "GATEWAY_STATE_ONLINE" {
		t.Errorf("急停不应断开网关连接: %+v", got)
	}

	// ---- 4. 停网关：内核立即 Fail-Closed 报离线 ----
	if err := gw.Cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-gw.Done()
	e.awaitKernelState("GATEWAY_STATE_OFFLINE")

	// ---- 5. 重启网关：内核自动重连、重新对账，并把急停状态重新同步给全新的网关实例 ----
	gw = startGateway()
	e.awaitKernelState("GATEWAY_STATE_ONLINE")
	e.awaitGatewayHalted(true) // 新网关实例启动时是未急停的失联保护态；只有内核重新同步后才会是 halted=true 且已解除失联保护

	// ---- 6. 解除急停同步到网关；解除配对后内核不再有网关 ----
	if _, rstderr, rcode := e.kernelCLI("resume", "--yes"); rcode != 0 {
		t.Fatalf("duohelm resume 退出码 %d: %s", rcode, rstderr)
	}
	e.awaitGatewayHalted(false)

	if _, ustderr, ucode := e.kernelCLI("gateway", "unpair", pairing.GatewayID); ucode != 0 {
		t.Fatalf("duohelm gateway unpair 退出码 %d: %s", ucode, ustderr)
	}
	if gws := e.listGateways(); len(gws) != 0 {
		t.Errorf("解除配对后不应有网关: %+v", gws)
	}
	if _, _, ucode := e.kernelCLI("gateway", "unpair", pairing.GatewayID); ucode != 1 {
		t.Errorf("重复 unpair 退出码 = %d，期望 1", ucode)
	}
	select {
	case <-gw.Done():
		t.Fatalf("网关不应在内核侧 unpair 后退出: %v", gw.Wait())
	default:
	}

	// ---- 7. 配对码从不进入任何持久化或日志：两个进程的日志、内核审计 ----
	aout, astderr, acode := e.kernelCLI("audit", "tail", "--limit", "200")
	if acode != 0 {
		t.Fatalf("duohelm audit tail 退出码 %d: %s", acode, astderr)
	}
	canon := strings.ReplaceAll(pairing.PairingCode, "-", "")
	for name, text := range map[string]string{"进程日志": e.logText(), "内核审计": aout} {
		low := strings.ToLower(text)
		if strings.Contains(low, strings.ToLower(pairing.PairingCode)) || strings.Contains(low, strings.ToLower(canon)) {
			t.Errorf("%s含配对码", name)
		}
	}
	if !strings.Contains(aout, "gateway.pair") || !strings.Contains(aout, "gateway.unpair") {
		t.Errorf("审计应记录配对与解除配对: %s", aout)
	}
}
