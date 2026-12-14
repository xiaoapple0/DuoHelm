package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// kernelPeer 是测试里的“内核”：用真实 mTLS 连接网关的跨机端口。
type kernelPeer struct {
	t       *testing.T
	control gatewayv1.GatewayControlServiceClient
	cc      *grpc.ClientConn
}

func dialKernel(t *testing.T, listenAddr, serverFingerprint string, cert tls.Certificate) *kernelPeer {
	t.Helper()
	cfg, err := gwcrypto.NewPinnedClientTLSConfig(cert, serverFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	cc, err := grpc.NewClient("passthrough:///"+listenAddr,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return netguard.DialContext(ctx, "tcp", listenAddr)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return &kernelPeer{t: t, control: gatewayv1.NewGatewayControlServiceClient(cc), cc: cc}
}

func newKernelCert(t *testing.T) tls.Certificate {
	t.Helper()
	id, err := gwcrypto.GenerateIdentity("test-kernel", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := id.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func rpcCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// eventually 在 limit 内轮询 cond（只用于等待异步的服务端状态变化）。
func eventually(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 完整流程：serve → status → pair（真实 mTLS Pair）→ 心跳与同步解除失联保护 → guard / disable-execution →
// unpair → 停机；全程核对退出码、JSON 结构与“敏感值不出现在日志与其他输出里”。
func TestServeEndToEnd(t *testing.T) {
	g := startGateway(t, Env{}, "")
	token := g.state().Token

	// 初始状态：未配对、处于失联保护、从未收到心跳。
	st := g.status()
	if field(t, st, "paired") != false || field(t, st, "state.isolated") != true || st["last_heartbeat_at_ns"] != nil {
		t.Fatalf("初始状态不符: %v", st)
	}
	fp := field(t, st, "server_cert_fingerprint").(string)
	listenAddr := field(t, st, "listen_addr").(string)
	if len(fp) != 64 || len(field(t, st, "gateway_id").(string)) != 32 || strings.HasSuffix(listenAddr, ":0") {
		t.Fatalf("身份字段不合法: fp=%q listen=%q gateway_id=%v", fp, listenAddr, st["gateway_id"])
	}
	if got := field(t, st, "guard.max_calls_per_minute"); got != float64(60) {
		t.Errorf("默认限额 = %v, 期望 60", got)
	}
	human := g.run("status")
	if human.code != 0 || !strings.Contains(human.stdout, "配对：未配对") || !strings.Contains(human.stdout, "失联保护：已进入") || !strings.Contains(human.stdout, fp) {
		t.Errorf("status 人类输出不符 (code=%d):\n%s", human.code, human.stdout)
	}

	// pair：人类输出与 --json 都带配对码与完整服务端指纹，且是两个不同的码（每次生成都作废上一个）。
	pj := g.run("pair", "--json", "--ttl", "90s")
	if pj.code != 0 {
		t.Fatalf("pair --json 退出码 %d: %v", pj.code, pj.err)
	}
	pm := parseJSON(t, pj.stdout)
	code1 := field(t, pm, "pairing_code").(string)
	if code1 == "" || field(t, pm, "server_cert_fingerprint") != fp || field(t, pm, "gateway_id") != st["gateway_id"] {
		t.Fatalf("pair --json 内容不符: %v", pm)
	}
	ph := g.run("pair")
	if ph.code != 0 {
		t.Fatalf("pair 退出码 %d: %v", ph.code, ph.err)
	}
	m := strings.SplitN(strings.SplitN(ph.stdout, "配对码：", 2)[1], "\n", 2)[0]
	code2 := strings.TrimSpace(m)
	if code2 == "" || code2 == code1 || !strings.Contains(ph.stdout, fp) {
		t.Fatalf("pair 人类输出不符（两个配对码是否相同: %v）:\n%s", code2 == code1, ph.stdout)
	}
	if g.status()["pairing_code_pending"] != true {
		t.Error("生成配对码后 pairing_code_pending 应为 true")
	}

	// 真实内核用最新的配对码经 mTLS 完成配对；旧码已作废。
	cert := newKernelCert(t)
	peer := dialKernel(t, listenAddr, fp, cert)
	if _, err := peer.control.Pair(rpcCtx(t), &gatewayv1.PairRequest{PairingCode: code1, KernelId: "kernel-1"}); err == nil {
		t.Fatal("旧配对码应已作废")
	}
	if _, err := peer.control.Pair(rpcCtx(t), &gatewayv1.PairRequest{PairingCode: code2, KernelId: "kernel-1"}); err != nil {
		t.Fatalf("Pair: %v", err)
	}
	st = g.status()
	if st["paired"] != true || field(t, st, "paired_kernel_id") != "kernel-1" || st["pairing_code_pending"] != false {
		t.Fatalf("配对后状态不符: %v", st)
	}
	if got, want := field(t, st, "paired_kernel_fingerprint"), gwcrypto.CertFingerprintSHA256(cert.Leaf); got != want {
		t.Errorf("paired_kernel_fingerprint = %v, 期望 %v", got, want)
	}

	// 单内核约束：已配对时再生成配对码是运行期错误（1），不是用法错误。
	if r := g.run("pair"); r.code != exitRuntime || r.stdout != "" || !strings.Contains(r.errText(), "unpair") {
		t.Errorf("已配对时 pair: 退出码 %d, stdout %q, 错误 %v", r.code, r.stdout, r.err)
	}

	// 心跳 + 同步 → 解除失联保护；status 报告最近心跳。
	hbCtx, hbCancel := context.WithCancel(context.Background())
	defer hbCancel()
	stream, err := peer.control.Heartbeat(hbCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&gatewayv1.HeartbeatPing{Seq: 1, SentAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("心跳应答: %v", err)
	}
	if _, err := peer.control.SyncSafetyState(rpcCtx(t), &gatewayv1.SyncSafetyStateRequest{Halted: false, ReconcileNonce: "n-1"}); err != nil {
		t.Fatal(err)
	}
	st = g.status()
	if field(t, st, "state.isolated") != false || st["last_heartbeat_at_ns"] == nil {
		t.Fatalf("同步后应解除失联保护并有最近心跳: %v", st)
	}
	if r := g.run("status"); !strings.Contains(r.stdout, "失联保护：未进入") || strings.Contains(r.stdout, "最近心跳：从未收到") {
		t.Errorf("status 人类输出应反映已解除失联保护:\n%s", r.stdout)
	}

	// 限额只能调低，且持久化。
	if r := g.run("guard", "--json"); r.code != 0 || field(t, parseJSON(t, r.stdout), "guard.max_calls_per_minute") != float64(60) {
		t.Fatalf("guard --json: %d %v\n%s", r.code, r.err, r.stdout)
	}
	if r := g.run("guard", "--max-per-minute", "10", "--json"); r.code != 0 || field(t, parseJSON(t, r.stdout), "guard.max_calls_per_minute") != float64(10) {
		t.Fatalf("guard --max-per-minute 10: %d %v\n%s", r.code, r.err, r.stdout)
	}
	if r := g.run("guard", "--max-per-minute", "11"); r.code != exitRuntime || r.stdout != "" {
		t.Errorf("放宽限额应是运行期错误: 退出码 %d, stdout %q, 错误 %v", r.code, r.stdout, r.err)
	}
	if r := g.run("guard"); r.code != 0 || !strings.Contains(r.stdout, "每分钟最多 10 次") {
		t.Errorf("guard 人类输出: %d\n%s", r.code, r.stdout)
	}

	// 本地禁止执行开关。
	if r := g.run("disable-execution"); r.code != 0 || !strings.Contains(r.stdout, "已开启本地禁止执行") {
		t.Fatalf("disable-execution: %d %v\n%s", r.code, r.err, r.stdout)
	}
	if field(t, g.status(), "state.execution_disabled") != true {
		t.Error("disable-execution 之后应为 true")
	}
	if r := g.run("enable-execution"); r.code != 0 || !strings.Contains(r.stdout, "已关闭本地禁止执行") {
		t.Fatalf("enable-execution: %d %v\n%s", r.code, r.err, r.stdout)
	}
	if field(t, g.status(), "state.execution_disabled") != false {
		t.Error("enable-execution 之后应为 false")
	}

	// unpair：作废指纹并立即进入失联保护；再次 unpair 幂等。
	if r := g.run("unpair", "--json"); r.code != 0 || field(t, parseJSON(t, r.stdout), "was_paired") != true {
		t.Fatalf("unpair --json: %d %v\n%s", r.code, r.err, r.stdout)
	}
	st = g.status()
	if st["paired"] != false || field(t, st, "state.isolated") != true {
		t.Errorf("unpair 之后应未配对且失联保护: %v", st)
	}
	if r := g.run("unpair"); r.code != 0 || !strings.Contains(r.stdout, "没有已配对") {
		t.Errorf("重复 unpair: %d\n%s", r.code, r.stdout)
	}
	// 解除配对后可以再次生成配对码。
	if r := g.run("pair", "--json"); r.code != 0 {
		t.Errorf("unpair 之后 pair: %d %v", r.code, r.err)
	}

	// 敏感值：Token、配对码（pair 自己的标准输出除外）、私钥都不在日志与其余输出里。
	g.assertNoSecrets(token, code1, code2, identityKeyBody(t, g.dir))
}

// identityKeyBody 取网关私钥 PEM 里 Base64 正文的一段，用来检查它没有出现在任何输出里。
func identityKeyBody(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		KeyPEM string `json:"key_pem"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(doc.KeyPEM), "\n")
	if len(lines) < 3 || len(lines[1]) < 32 {
		t.Fatalf("私钥 PEM 形态意外: %d 行", len(lines))
	}
	return lines[1][:32]
}

// 鉴权失败（Token 与运行中的网关不一致）是退出码 3，且错误文本既不含状态文件里的 Token，也不含真实 Token。
func TestWrongTokenIsUnreachable(t *testing.T) {
	g := startGateway(t, Env{}, "")
	real := g.state()
	forged := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32)) // 合法形态但不是网关的 Token
	bad := real
	bad.Token = forged
	if err := apistate.WriteFile(g.dir, "gateway-api.json", bad); err != nil {
		t.Fatal(err)
	}
	// 无论测试是否通过都还原状态文件，让 serve 停机时能删除它自己写的那一份。
	defer func() {
		if err := apistate.WriteFile(g.dir, "gateway-api.json", real); err != nil {
			t.Fatal(err)
		}
	}()
	for _, args := range [][]string{{"status"}, {"pair"}, {"guard", "--max-per-minute", "5"}, {"disable-execution"}, {"unpair"}} {
		r := g.run(args...)
		if r.code != exitUnreachable || r.stdout != "" {
			t.Errorf("%v: 退出码 %d, stdout %q, 错误 %v; 期望 3 且 stdout 为空", args, r.code, r.stdout, r.err)
		}
		if strings.Contains(r.errText(), forged) || strings.Contains(r.errText(), real.Token) {
			t.Errorf("%v: 错误文本含 Token: %v", args, r.err)
		}
	}
	if r := g.run("guard"); r.code != exitUnreachable {
		t.Errorf("伪造 Token 之后 guard 查询退出码 = %d, 期望 3", r.code)
	}
	g.assertNoSecrets(forged, real.Token)
}

// 同一数据目录下已有网关在运行时，第二个 serve 必须拒绝启动，且不影响第一个。
func TestSecondServeOnSameDataDirRefused(t *testing.T) {
	g := startGateway(t, Env{}, "")
	r := call(t, Env{}, "serve", "--data-dir", g.dir, "--listen", "127.0.0.1:0")
	if r.code != exitRuntime || !strings.Contains(r.errText(), "已有网关在运行") {
		t.Fatalf("第二个 serve: 退出码 %d, 错误 %v", r.code, r.err)
	}
	if st := g.status(); st["paired"] != false {
		t.Errorf("第一个网关应不受影响: %v", st)
	}
}

// 停机：serve 返回 nil、状态文件被删除、之后管理命令得到退出码 3；重启后身份与本地禁止执行开关保持。
func TestRestartKeepsIdentityAndExecutionSwitch(t *testing.T) {
	g := startGateway(t, Env{}, "")
	id1 := g.status()["server_cert_fingerprint"]
	if r := g.run("disable-execution"); r.code != 0 {
		t.Fatalf("disable-execution: %d %v", r.code, r.err)
	}
	g.stop()
	if g.err != nil {
		t.Fatalf("serve 停机应返回 nil, 实际 %v", g.err)
	}
	if _, err := os.Stat(filepath.Join(g.dir, "gateway-api.json")); !os.IsNotExist(err) {
		t.Errorf("停机后状态文件应已删除, Stat 错误 = %v", err)
	}
	if r := call(t, Env{}, "status", "--data-dir", g.dir); r.code != exitUnreachable {
		t.Errorf("停机后 status 退出码 = %d, 期望 3", r.code)
	}

	g2 := startGateway(t, Env{}, g.dir)
	st := g2.status()
	if st["server_cert_fingerprint"] != id1 {
		t.Errorf("重启后服务端指纹变了: %v -> %v", id1, st["server_cert_fingerprint"])
	}
	if field(t, st, "state.execution_disabled") != true {
		t.Error("重启后本地禁止执行开关应保持开启")
	}
}

// fakeBackend 记录 Close，并提供含控制字符的插件名，验证 serve 把后端装配进管理服务且人类输出转义控制字符。
type fakeBackend struct{ closed atomic.Bool }

func (b *fakeBackend) Conn(context.Context) (grpc.ClientConnInterface, error) {
	return nil, errNoBackend
}
func (b *fakeBackend) Close() { b.closed.Store(true) }
func (b *fakeBackend) Plugins() []*gatewayv1.HostedPlugin {
	return []*gatewayv1.HostedPlugin{
		{Name: "sim-echo", PluginId: "com.duohelm.sim-echo", PluginVersion: "0.1.0", State: gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_ACTIVE},
		{Name: "evil\x1b[2Jname", State: gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_FAILED},
	}
}

func TestBackendWiringAndClose(t *testing.T) {
	fb := &fakeBackend{}
	var gotDir atomic.Value
	g := startGateway(t, Env{NewBackend: func(dir string) (Backend, error) { gotDir.Store(dir); return fb, nil }}, "", "--plugin-dir", "plugins/sim-echo")
	if gotDir.Load() != "plugins/sim-echo" {
		t.Errorf("NewBackend 收到的 --plugin-dir = %v", gotDir.Load())
	}
	r := g.run("status")
	if r.code != 0 || !strings.Contains(r.stdout, "sim-echo") || !strings.Contains(r.stdout, "active") {
		t.Fatalf("status 应列出托管插件 (code=%d):\n%s", r.code, r.stdout)
	}
	if strings.ContainsRune(r.stdout, 0x1b) || !strings.Contains(r.stdout, `evil\x1b[2Jname`) {
		t.Errorf("人类输出必须转义插件名里的控制字符:\n%q", r.stdout)
	}
	g.stop()
	if !fb.closed.Load() {
		t.Error("停机时必须关闭后端")
	}
}

// 默认后端是进程内模拟回声后端；指定 --plugin-dir 在真实托管落地前是明确的运行期错误，且不留下监听或状态文件。
func TestDefaultBackend(t *testing.T) {
	g := startGateway(t, Env{}, "")
	if r := g.run("status"); r.code != 0 || !strings.Contains(r.stdout, "sim-echo") {
		t.Errorf("默认应托管进程内模拟回声插件 (code=%d):\n%s", r.code, r.stdout)
	}

	dir := filepath.Join(filepath.Dir(g.dir), "gw2")
	r := call(t, Env{}, "serve", "--data-dir", dir, "--listen", "127.0.0.1:0", "--plugin-dir", "plugins/sim-echo")
	if r.code != exitRuntime || !strings.Contains(r.errText(), "--plugin-dir") {
		t.Fatalf("--plugin-dir: 退出码 %d, 错误 %v", r.code, r.err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gateway-api.json")); !os.IsNotExist(err) {
		t.Errorf("启动失败不应留下状态文件, Stat 错误 = %v", err)
	}
}

// --heartbeat-timeout 必须真的传给安全状态机：用 2s 超时，同步后立即不是失联保护，随后不发心跳就会进入失联保护
// （默认值 15s 远大于轮询上限，flag 被忽略时这里会超时失败）。
func TestHeartbeatTimeoutFlagIsWired(t *testing.T) {
	g := startGateway(t, Env{}, "", "--heartbeat-timeout", "2s")
	st := g.status()
	fp, listenAddr := field(t, st, "server_cert_fingerprint").(string), field(t, st, "listen_addr").(string)
	pj := parseJSON(t, g.run("pair", "--json").stdout)
	code := field(t, pj, "pairing_code").(string)
	peer := dialKernel(t, listenAddr, fp, newKernelCert(t))
	if _, err := peer.control.Pair(rpcCtx(t), &gatewayv1.PairRequest{PairingCode: code, KernelId: "k"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := peer.control.Heartbeat(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&gatewayv1.HeartbeatPing{Seq: 1, SentAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.control.SyncSafetyState(rpcCtx(t), &gatewayv1.SyncSafetyStateRequest{ReconcileNonce: "n"}); err != nil {
		t.Fatal(err)
	}
	if field(t, g.status(), "state.isolated") != false {
		t.Fatal("同步后应已解除失联保护")
	}
	// 上限 10s 小于默认心跳超时 15s：flag 没传下去时这里会超时失败。
	eventually(t, 10*time.Second, "心跳超时后进入失联保护", func() bool { return g.status()["state"].(map[string]any)["isolated"] == true })
}
