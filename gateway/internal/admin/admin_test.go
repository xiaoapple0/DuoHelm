package admin

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

func TestServeWritesStateFileAndShutdownRemovesIt(t *testing.T) {
	r := newRig(t)
	st, err := apistate.ReadFile(r.dir, StateFileName)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if st != r.srv.State() {
		t.Fatalf("状态文件内容 %v 与服务的 State %v 不一致", st, r.srv.State())
	}
	ap, err := netip.ParseAddrPort(st.Addr)
	if err != nil || ap.Addr() != netip.MustParseAddr("127.0.0.1") || ap.Port() == 0 {
		t.Fatalf("监听地址 %q 不是 127.0.0.1 上的非零端口", st.Addr)
	}
	if st.PID != os.Getpid() || st.StartedAtNs != r.clk.Now().UnixNano() {
		t.Fatalf("pid/started_at 不符: %+v", st)
	}
	// 网关的状态文件与内核的 api.json 是两个文件，互不相干。
	if _, err := apistate.Read(r.dir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Fatalf("api.json 不应存在: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := apistate.ReadFile(r.dir, StateFileName); !errors.Is(err, apistate.ErrNotRunning) {
		t.Fatalf("停机后状态文件应已删除: %v", err)
	}
	select {
	case <-r.srv.Done():
	default:
		t.Fatal("Shutdown 之后 Done 应已关闭")
	}
	if err := r.srv.Err(); err != nil {
		t.Fatalf("正常停机 Err = %v", err)
	}
	if err := r.srv.Shutdown(ctx); err != nil { // 重复调用返回第一次的结果
		t.Fatalf("重复 Shutdown: %v", err)
	}
	// 停机后端口不再接受请求。
	if _, err := r.hc.Post(r.base()+"/x", "application/json", strings.NewReader("{}")); err == nil {
		t.Fatal("停机后仍可连接")
	}
}

// 停机只删自己写的那份：状态文件已被别的实例换成另一个 Token 时不删。
func TestShutdownKeepsStateFileOfAnotherInstance(t *testing.T) {
	r := newRig(t)
	other := r.srv.State()
	other.Token = apistateToken(9)
	if err := apistate.WriteFile(r.dir, StateFileName, other); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := apistate.ReadFile(r.dir, StateFileName)
	if err != nil || got.Token != other.Token {
		t.Fatalf("别的实例的状态文件不应被删: %v, %v", got, err)
	}
}

func apistateToken(seed byte) string {
	return newTokenForTest(bytes.Repeat([]byte{seed}, apistate.TokenBytes))
}

func TestTokenIsRandom32BytesAndRotates(t *testing.T) {
	a := newRig(t)
	b := newRig(t)
	if a.token() == b.token() {
		t.Fatal("两个实例的 Token 相同")
	}
	for _, r := range []*rig{a, b} {
		if err := r.srv.State().Validate(); err != nil {
			t.Fatalf("State 不合法: %v", err)
		}
	}
}

// Token 随机源失败时 Serve 失败，不留下状态文件。
func TestServeTokenSourceFailureLeavesNothing(t *testing.T) {
	sb := newSandboxDir(t)
	_, err := newRigErr(t, sb, func(o *Options) { o.tokenSource = failReader{} })
	if err == nil {
		t.Fatal("期望 Serve 失败")
	}
	if _, err := apistate.ReadFile(sb, StateFileName); !errors.Is(err, apistate.ErrNotRunning) {
		t.Fatalf("不应留下状态文件: %v", err)
	}
}

func TestServeFailsWhenStateFileCannotBeWritten(t *testing.T) {
	sb := newSandboxDir(t)
	missing := filepath.Join(sb, "不存在的目录")
	_, err := newRigErr(t, sb, func(o *Options) { o.DataDir = missing })
	if err == nil {
		t.Fatal("数据目录不存在时 Serve 应失败")
	}
}

func TestServeRejectsMissingOptions(t *testing.T) {
	cases := map[string]func(*Options){
		"DataDir":   func(o *Options) { o.DataDir = "" },
		"Pairing":   func(o *Options) { o.Pairing = nil },
		"Peers":     func(o *Options) { o.Peers = nil },
		"Guard":     func(o *Options) { o.Guard = nil },
		"Safety":    func(o *Options) { o.Safety = nil },
		"Plugins":   func(o *Options) { o.Plugins = nil },
		"Isolator":  func(o *Options) { o.Isolator = nil },
		"GatewayID": func(o *Options) { o.GatewayID = "" },
		"指纹":        func(o *Options) { o.ServerFingerprint = "abc" },
	}
	sb := newSandboxDir(t)
	for name, mutate := range cases {
		if _, err := newRigErr(t, sb, mutate); err == nil {
			t.Errorf("缺 %s 时 Serve 应失败", name)
		}
	}
	if _, err := apistate.ReadFile(sb, StateFileName); !errors.Is(err, apistate.ErrNotRunning) {
		t.Fatalf("失败的 Serve 不应留下状态文件: %v", err)
	}
}

// 鉴权：缺少、错误、多个、方案不对的 Authorization 一律拒绝；正确的 Token（方案不区分大小写）通过。
func TestBearerAuth(t *testing.T) {
	r := newRig(t)
	tok := r.token()
	wrong := tok[:len(tok)-1] + "A"
	if wrong == tok {
		wrong = tok[:len(tok)-1] + "B"
	}
	for name, h := range map[string]http.Header{
		"缺少头":      {},
		"错误 Token": {"Authorization": {"Bearer " + wrong}},
		"空 Token":  {"Authorization": {"Bearer "}},
		"Basic":    {"Authorization": {"Basic " + tok}},
		"无方案":      {"Authorization": {tok}},
		"两个头":      {"Authorization": {"Bearer " + tok, "Bearer " + tok}},
		"Token 前缀": {"Authorization": {"Bearer " + tok[:20]}},
		"Token 加尾": {"Authorization": {"Bearer " + tok + "x"}},
	} {
		code, body := r.do(h, "")
		if code != http.StatusUnauthorized || strings.Contains(body, tok) {
			t.Errorf("%s: 状态 %d，期望 401（且响应不含 Token）: %s", name, code, body)
		}
	}
	for _, scheme := range []string{"Bearer", "bearer", "BEARER"} {
		code, body := r.do(http.Header{"Authorization": {scheme + " " + tok}}, "")
		if code != http.StatusOK {
			t.Errorf("方案 %q: 状态 %d: %s", scheme, code, body)
		}
	}
	// 经 Connect 客户端：无凭据是 Unauthenticated，带凭据成功。
	_, err := r.rawClient().GetGuard(context.Background(), connect.NewRequest(&gatewayv1.GetGuardRequest{}))
	wantConnectCode(t, err, connect.CodeUnauthenticated)
	if _, err := r.client().GetGuard(context.Background(), connect.NewRequest(&gatewayv1.GetGuardRequest{})); err != nil {
		t.Fatalf("带 Token 的调用: %v", err)
	}
}

// 任何路径（含未知路径）、任何方法都先鉴权：没有 Token 的请求拿不到 404 / 405 之类的路径信息。
func TestAuthAppliesToEveryPathAndMethod(t *testing.T) {
	r := newRig(t)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		for _, path := range []string{"/", "/nope", "/duohelm.gateway.v1.GatewayControlService/Pair", "/duohelm.gateway.v1.GatewayAdminService/Unpair"} {
			req, err := http.NewRequest(method, r.base()+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := r.hc.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s 无凭据: 状态 %d，期望 401", method, path, resp.StatusCode)
			}
		}
	}
	// 带 Token 时，管理服务以外的路径是 404（不会落入任何别的处理器）。
	req, _ := http.NewRequest(http.MethodPost, r.base()+"/duohelm.gateway.v1.GatewayControlService/Pair", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+r.token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("管理监听器上的 GatewayControlService 路径状态 %d，期望 404（该服务只在跨机 mTLS 端口上）", resp.StatusCode)
	}
}

// 带 Origin 头一律 403（即使 Token 正确、即使值为空），且不会产生任何副作用。
func TestOriginAlwaysForbiddenWithoutSideEffects(t *testing.T) {
	r := newRig(t)
	for _, origin := range []string{"https://evil.example", "http://127.0.0.1", "null", ""} {
		h := r.authHeader()
		h["Origin"] = []string{origin}
		if code, _ := r.do(h, ""); code != http.StatusForbidden {
			t.Errorf("Origin %q: 状态 %d，期望 403", origin, code)
		}
	}
	// 同样不能借 Origin 头做有副作用的调用。
	req, _ := http.NewRequest(http.MethodPost, r.base()+"/duohelm.gateway.v1.GatewayAdminService/CreatePairingCode", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+r.token())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := r.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("状态 %d，期望 403", resp.StatusCode)
	}
	if r.pairing.Active() {
		t.Fatal("被 403 拒绝的 CreatePairingCode 不应产生配对会话")
	}
	// Origin 检查先于鉴权：没有 Token 也是 403（而不是 401）。
	if code, _ := r.do(http.Header{"Origin": {"https://evil.example"}}, ""); code != http.StatusForbidden {
		t.Fatalf("无 Token 带 Origin: 状态 %d，期望 403", code)
	}
}

// Host 只允许回环写法加实际监听端口（防 DNS 重绑定）；检查先于 Origin 与鉴权。
func TestHostMustBeLoopbackWithPort(t *testing.T) {
	r := newRig(t)
	port := r.srv.Addr()[strings.LastIndex(r.srv.Addr(), ":")+1:]
	for _, host := range []string{"evil.example:" + port, "evil.example", "127.0.0.1", "127.0.0.1:1", "localhost", "10.0.0.1:" + port, "127.0.0.1.evil.example:" + port, "[::2]:" + port} {
		if code, _ := r.do(r.authHeader(), host); code != http.StatusForbidden {
			t.Errorf("Host %q: 状态 %d，期望 403", host, code)
		}
	}
	// 无 Token 的错误 Host 也是 403 而不是 401：不向非回环 Host 泄露鉴权信息。
	if code, _ := r.do(http.Header{}, "evil.example:"+port); code != http.StatusForbidden {
		t.Errorf("无 Token 错误 Host: 状态 %d，期望 403", code)
	}
	for _, host := range []string{"127.0.0.1:" + port, "localhost:" + port, "LOCALHOST:" + port, "[::1]:" + port} {
		if code, body := r.do(r.authHeader(), host); code != http.StatusOK {
			t.Errorf("Host %q: 状态 %d，期望 200: %s", host, code, body)
		}
	}
}

// JSON 与二进制编码都能用（Connect 协议，HTTP/1.1）。
func TestBothWireEncodings(t *testing.T) {
	r := newRig(t)
	for name, opts := range map[string][]connect.ClientOption{
		"二进制":  nil,
		"JSON": {connect.WithProtoJSON()},
	} {
		resp, err := r.client(opts...).GetGuard(context.Background(), connect.NewRequest(&gatewayv1.GetGuardRequest{}))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if resp.Msg.GetGuard().GetMaxCallsPerMinute() != 60 {
			t.Fatalf("%s: guard = %v", name, resp.Msg.GetGuard())
		}
	}
}

// Token 与配对码不进日志：跑过成功与失败的各类请求之后，日志里既没有会话 Token，也没有配对码明文，也没有 Authorization 头的值。
func TestTokenAndPairingCodeNeverLogged(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := r.client()
	created, err := c.CreatePairingCode(ctx, connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	code := created.Msg.GetPairingCode()
	if _, err := c.GetLocalStatus(ctx, connect.NewRequest(&gatewayv1.GetLocalStatusRequest{})); err != nil {
		t.Fatal(err)
	}
	_, _ = c.SetGuard(ctx, connect.NewRequest(&gatewayv1.SetGuardRequest{MaxCallsPerMinute: ptr(uint32(1000))})) // 放宽被拒
	_, _ = c.SetExecutionDisabled(ctx, connect.NewRequest(&gatewayv1.SetExecutionDisabledRequest{Disabled: true}))
	_, _ = c.Unpair(ctx, connect.NewRequest(&gatewayv1.UnpairRequest{}))
	_, _ = r.rawClient().GetGuard(ctx, connect.NewRequest(&gatewayv1.GetGuardRequest{})) // 鉴权失败
	r.do(http.Header{"Authorization": {"Bearer wrong-" + r.token()[:10]}}, "")           // 带着半截真 Token 的失败请求
	r.do(r.authHeader(), "evil.example:1")                                               // Host 拒绝
	h := r.authHeader()
	h["Origin"] = []string{"https://evil.example"}
	r.do(h, "") // Origin 拒绝

	logs := r.logs.String()
	for what, secret := range map[string]string{
		"完整 Token": r.token(),
		"Token 前缀": r.token()[:12],
		"配对码明文":    code,
		"配对码（无分隔）": strings.ReplaceAll(code, "-", ""),
	} {
		if secret == "" || strings.Contains(logs, secret) {
			t.Errorf("日志含%s", what)
		}
	}
	if !strings.Contains(logs, "鉴权失败") || !strings.Contains(logs, "Origin") {
		t.Fatalf("前提不成立：日志应记录拒绝事件，实际:\n%s", logs)
	}
	// State 在任何格式化路径上都屏蔽 Token。
	for _, s := range []string{r.srv.State().String(), strings.TrimSpace(fmtAll(r.srv.State()))} {
		if strings.Contains(s, r.token()) {
			t.Fatalf("State 的格式化输出含 Token: %s", s)
		}
	}
}

func ptr[T any](v T) *T { return &v }
