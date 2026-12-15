package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// 本文件是 G3b-1 的控制 API 网关 RPC 单测：ListGateways / PairGateway / UnpairGateway、错误映射、配对码不进日志与错误、
// 操作与客户端连接脱钩，以及 gateway.state 事件映射。网关控制器用假实现，不联网。

// 一个合法形态的配对码（48 个 base32 字符，带分隔符）：本包不解析它，测试只关心它不被泄露。
const testPairingCode = "ABCD-EFGH-IJKL-MNOP-QRST-UVWX-YZ23-4567-ABCD-EFGH-IJKL-MNOP"

type pairCall struct {
	actor string
	req   GatewayPairRequest
}

type unpairCall struct{ actor, id string }

// gatewayFake 是 GatewayController 的假实现，挂在 fakeWriter 上（fakeWriter.gw）。
type gatewayFake struct {
	mu      sync.Mutex
	list    []GatewayInfo
	listErr error
	pair    GatewayPairResult
	pairErr error
	unpErr  error

	pairs   []pairCall
	unpairs []unpairCall
	calls   int

	// hook 非 nil 时在 PairGateway / UnpairGateway 里调用（不持有 mu），收到操作的 context；返回值作为这次调用的错误（nil 则按 pairErr / unpErr）。
	hook func(ctx context.Context) error
}

func (g *gatewayFake) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func (w *fakeWriter) ListGateways(context.Context) ([]GatewayInfo, error) {
	w.gw.mu.Lock()
	defer w.gw.mu.Unlock()
	w.gw.calls++
	return append([]GatewayInfo(nil), w.gw.list...), w.gw.listErr
}

func (w *fakeWriter) PairGateway(ctx context.Context, actor string, req GatewayPairRequest) (GatewayPairResult, error) {
	w.gw.mu.Lock()
	w.gw.calls++
	w.gw.pairs = append(w.gw.pairs, pairCall{actor, req})
	hook, res, err := w.gw.hook, w.gw.pair, w.gw.pairErr
	w.gw.mu.Unlock()
	if hook != nil {
		if herr := hook(ctx); herr != nil {
			return GatewayPairResult{}, herr
		}
	}
	return res, err
}

func (w *fakeWriter) UnpairGateway(ctx context.Context, actor, id string) error {
	w.gw.mu.Lock()
	w.gw.calls++
	w.gw.unpairs = append(w.gw.unpairs, unpairCall{actor, id})
	hook, err := w.gw.hook, w.gw.unpErr
	w.gw.mu.Unlock()
	if hook != nil {
		if herr := hook(ctx); herr != nil {
			return herr
		}
	}
	return err
}

func sampleGateway(id string, st GatewayState) GatewayInfo {
	return GatewayInfo{GatewayID: id, Name: "网关-" + id, Addr: "192.168.1.9:7443", ServerFingerprint: strings.Repeat("ab", 32), State: st, Enabled: true, PairedAtNs: 1234}
}

func TestListGatewaysSortedAndMapped(t *testing.T) {
	e := newEnv(t, nil)
	e.w.gw.list = []GatewayInfo{
		sampleGateway("c", GatewayOnline), sampleGateway("a", GatewayLocked),
		sampleGateway("b", GatewayReconciling), sampleGateway("d", GatewayOffline),
	}
	e.w.gw.list[3].Enabled = false
	resp, err := e.client().ListGateways(context.Background(), connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	want := map[string]kernelv1.GatewayState{
		"a": kernelv1.GatewayState_GATEWAY_STATE_LOCKED, "b": kernelv1.GatewayState_GATEWAY_STATE_RECONCILING,
		"c": kernelv1.GatewayState_GATEWAY_STATE_ONLINE, "d": kernelv1.GatewayState_GATEWAY_STATE_OFFLINE,
	}
	for _, g := range resp.Msg.GetGateways() {
		ids = append(ids, g.GetGatewayId())
		if g.GetState() != want[g.GetGatewayId()] {
			t.Errorf("网关 %s 的状态 = %v，期望 %v", g.GetGatewayId(), g.GetState(), want[g.GetGatewayId()])
		}
	}
	if fmt.Sprint(ids) != "[a b c d]" {
		t.Errorf("应按 gateway_id 升序，实际 %v", ids)
	}
	g := resp.Msg.GetGateways()[0]
	if g.GetName() != "网关-a" || g.GetAddr() != "192.168.1.9:7443" || g.GetServerFingerprint() != strings.Repeat("ab", 32) || !g.GetEnabled() || g.GetPairedAtNs() != 1234 {
		t.Errorf("字段映射不符: %v", g)
	}
	if resp.Msg.GetGateways()[3].GetEnabled() {
		t.Error("enabled=false 必须原样返回")
	}
}

func TestListGatewaysEmptyAndUnknownState(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	resp, err := c.ListGateways(context.Background(), connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
	if err != nil || len(resp.Msg.GetGateways()) != 0 {
		t.Fatalf("没有网关应返回空列表: %v %v", resp, err)
	}
	e.w.gw.list = []GatewayInfo{sampleGateway("a", "weird")}
	resp, err = c.ListGateways(context.Background(), connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Msg.GetGateways()[0].GetState(); got != kernelv1.GatewayState_GATEWAY_STATE_UNSPECIFIED {
		t.Errorf("不认识的状态必须是 UNSPECIFIED（绝不当作 ONLINE），实际 %v", got)
	}
	if !strings.Contains(e.logs.String(), "网关状态不被识别") {
		t.Errorf("应记错误日志: %s", e.logs.String())
	}
}

// 读不到列表是 Internal，绝不返回空列表冒充“没有网关”；底层错误文本不回显。
func TestListGatewaysFailureIsInternal(t *testing.T) {
	e := newEnv(t, nil)
	e.w.gw.listErr = errors.New("gateway_peers 的行不合法: SECRET-DETAIL")
	_, err := e.client().ListGateways(context.Background(), connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
	wantErr(t, err, connect.CodeInternal)
	if strings.Contains(err.Error(), "SECRET-DETAIL") {
		t.Errorf("响应不应回显底层错误: %v", err)
	}
}

func pairReq() *kernelv1.PairGatewayRequest {
	return &kernelv1.PairGatewayRequest{Name: "办公室", Addr: "192.168.1.9:7443", PairingCode: testPairingCode, ServerFingerprint: strings.Repeat("cd", 32)}
}

func TestPairGatewayForwardsAndReturnsResult(t *testing.T) {
	e := newEnv(t, nil)
	e.w.gw.pair = GatewayPairResult{Gateway: sampleGateway("g1", GatewayReconciling), Warnings: []string{"建议使用虚拟内网"}}
	resp, err := e.clientWith(httpClient(false, e.authHeader("tui"))).PairGateway(context.Background(), connect.NewRequest(pairReq()))
	if err != nil {
		t.Fatal(err)
	}
	if g := resp.Msg.GetGateway(); g.GetGatewayId() != "g1" || g.GetState() != kernelv1.GatewayState_GATEWAY_STATE_RECONCILING {
		t.Errorf("响应网关 = %v", g)
	}
	if fmt.Sprint(resp.Msg.GetWarnings()) != "[建议使用虚拟内网]" {
		t.Errorf("warnings = %v", resp.Msg.GetWarnings())
	}
	e.w.gw.mu.Lock()
	defer e.w.gw.mu.Unlock()
	if len(e.w.gw.pairs) != 1 {
		t.Fatalf("应调用一次: %+v", e.w.gw.pairs)
	}
	got := e.w.gw.pairs[0]
	if got.actor != "user" || got.req.Name != "办公室" || got.req.Addr != "192.168.1.9:7443" ||
		got.req.PairingCode.Reveal() != testPairingCode || got.req.ServerFingerprint != strings.Repeat("cd", 32) {
		t.Errorf("转发的参数不符: actor=%q req=%+v", got.actor, got.req)
	}
	// 成功路径的日志同样不得出现配对码。
	if strings.Contains(e.logs.String(), testPairingCode) || strings.Contains(e.logs.String(), strings.ReplaceAll(testPairingCode, "-", "")) {
		t.Errorf("日志出现了配对码: %s", e.logs.String())
	}
}

func TestPairGatewayErrorMapping(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		code     connect.Code
		contains []string
		absent   []string
	}{
		{"参数不合法带原因", fmt.Errorf("%w: %w", ErrInvalidArgument, errors.New("名称过长")), connect.CodeInvalidArgument, []string{"名称过长"}, []string{"api: 参数不合法"}},
		{"密钥库不可用", fmt.Errorf("底层: %w", ErrGatewaySecretsUnavailable), connect.CodeFailedPrecondition, []string{"--secrets-backend"}, nil},
		{"配对失败带原因", fmt.Errorf("%w: %w", ErrGatewayPairFailed, errors.New("网关拒绝配对: 配对码已过期")), connect.CodeFailedPrecondition, []string{"配对码已过期"}, []string{"api: 配对失败"}},
		{"网关已接受但持久化失败", fmt.Errorf("%w: %w", ErrGatewayPairPersist, errors.New("写表失败 DB-DETAIL")), connect.CodeInternal, []string{"unpair", "重新配对"}, []string{"DB-DETAIL"}},
		{"未分类错误", errors.New("意外 INTERNAL-DETAIL"), connect.CodeInternal, []string{"配对网关失败"}, []string{"INTERNAL-DETAIL"}},
		{"取消", context.Canceled, connect.CodeCanceled, nil, nil},
		{"超时", fmt.Errorf("拨号: %w", context.DeadlineExceeded), connect.CodeCanceled, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.w.gw.pairErr = tc.err
			_, err := e.client().PairGateway(context.Background(), connect.NewRequest(pairReq()))
			wantErr(t, err, tc.code, tc.contains...)
			for _, a := range tc.absent {
				if strings.Contains(err.Error(), a) {
					t.Errorf("错误信息 %q 不应包含 %q", err.Error(), a)
				}
			}
		})
	}
}

// 配对码严禁出现在返回给客户端的错误、warnings 与日志里：即使适配器（违约地）把它放进了错误文本，也在出站前被抹掉。
func TestPairGatewayNeverLeaksPairingCode(t *testing.T) {
	forms := map[string]string{
		"原文":     testPairingCode,
		"规范写法":   strings.ReplaceAll(testPairingCode, "-", ""),
		"小写规范写法": strings.ToLower(strings.ReplaceAll(testPairingCode, "-", "")),
	}
	errs := map[string]func(form string) error{
		"参数不合法": func(f string) error { return fmt.Errorf("%w: 配对码 %s 无效", ErrInvalidArgument, f) },
		"配对失败":  func(f string) error { return fmt.Errorf("%w: 网关拒绝 %s", ErrGatewayPairFailed, f) },
		"持久化失败": func(f string) error { return fmt.Errorf("%w: 提交 %s", ErrGatewayPairPersist, f) },
		"未分类错误": func(f string) error { return fmt.Errorf("意外 %s", f) },
		"键清理失败": func(f string) error { return fmt.Errorf("%w: %s", ErrGatewayKeyCleanup, f) },
		"嵌入长文本中": func(f string) error {
			return fmt.Errorf("%w: %s%s%s", ErrGatewayPairFailed, strings.Repeat("x", 100), f, strings.Repeat("y", 100))
		},
	}
	for fname, form := range forms {
		for ename, mk := range errs {
			t.Run(fname+"/"+ename, func(t *testing.T) {
				e := newEnv(t, nil)
				e.w.gw.pairErr = mk(form)
				e.w.gw.pair.Warnings = nil
				_, err := e.client().PairGateway(context.Background(), connect.NewRequest(pairReq()))
				if err == nil {
					t.Fatal("期望失败")
				}
				for _, probe := range []string{testPairingCode, strings.ReplaceAll(testPairingCode, "-", ""), strings.ToLower(strings.ReplaceAll(testPairingCode, "-", ""))} {
					if strings.Contains(err.Error(), probe) {
						t.Errorf("错误信息泄露了配对码: %v", err)
					}
					if strings.Contains(e.logs.String(), probe) {
						t.Errorf("日志泄露了配对码: %s", e.logs.String())
					}
				}
			})
		}
	}
}

func TestPairGatewayWarningsRedacted(t *testing.T) {
	e := newEnv(t, nil)
	e.w.gw.pair = GatewayPairResult{Gateway: sampleGateway("g1", GatewayOffline), Warnings: []string{"提示 " + testPairingCode}}
	resp, err := e.client().PairGateway(context.Background(), connect.NewRequest(pairReq()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(resp.Msg.GetWarnings(), ""), "ABCD") {
		t.Errorf("warnings 泄露了配对码: %v", resp.Msg.GetWarnings())
	}
}

// PairingCode 在 fmt 的任何动词与 slog 的任何处理器下都只输出占位。
func TestPairingCodeFormattingRedacts(t *testing.T) {
	req := GatewayPairRequest{Name: "n", Addr: "a:1", PairingCode: PairingCode(testPairingCode)}
	outs := []string{
		fmt.Sprint(req.PairingCode), fmt.Sprintf("%v %+v %#v %s %q %x %d", req, req, req, req.PairingCode, req.PairingCode, req.PairingCode, req.PairingCode),
		fmt.Sprintf("%+v", struct{ Req GatewayPairRequest }{req}), fmt.Sprintf("%#v", &req),
	}
	var tb, jb bytes.Buffer
	slog.New(slog.NewTextHandler(&tb, nil)).Info("x", "code", req.PairingCode, "req", req)
	slog.New(slog.NewJSONHandler(&jb, nil)).Info("x", "code", req.PairingCode, "req", req)
	outs = append(outs, tb.String(), jb.String())
	for _, o := range outs {
		if strings.Contains(o, "ABCD") || strings.Contains(o, "4567") {
			t.Errorf("输出泄露了配对码: %s", o)
		}
	}
	if !json.Valid(jb.Bytes()) || !strings.Contains(jb.String(), "已隐藏") {
		t.Errorf("JSON 日志应含占位: %s", jb.String())
	}
	if req.PairingCode.Reveal() != testPairingCode {
		t.Error("Reveal 必须返回原文")
	}
}

// 操作与客户端连接脱钩：客户端在操作进行中取消，适配器收到的 context 不能被取消（否则网关已消耗配对码而内核没持久化）。
func TestPairGatewayDetachedFromClientCancel(t *testing.T) {
	e := newEnv(t, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	ctxErr := make(chan error, 1)
	e.w.gw.pair = GatewayPairResult{Gateway: sampleGateway("g1", GatewayOffline)}
	e.w.gw.hook = func(ctx context.Context) error {
		close(started)
		<-release
		ctxErr <- ctx.Err()
		return nil
	}
	cctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := e.client().PairGateway(cctx, connect.NewRequest(pairReq()))
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; err == nil || codeOf(t, err) != connect.CodeCanceled {
		t.Fatalf("客户端取消后调用应返回 Canceled，实际 %v", err)
	}
	close(release)
	select {
	case err := <-ctxErr:
		if err != nil {
			t.Errorf("客户端取消不得取消适配器的 context，实际 %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("适配器没有返回")
	}
}

// 服务端 Shutdown 会取消进行中的配对与解除配对，避免它们拖住停机。
func TestGatewayOpsCancelledOnShutdown(t *testing.T) {
	for name, call := range map[string]func(e *env) error{
		"PairGateway": func(e *env) error {
			_, err := e.client().PairGateway(context.Background(), connect.NewRequest(pairReq()))
			return err
		},
		"UnpairGateway": func(e *env) error {
			_, err := e.client().UnpairGateway(context.Background(), connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: "g1"}))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			started := make(chan struct{})
			e.w.gw.hook = func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			done := make(chan error, 1)
			go func() { done <- call(e) }()
			<-started
			sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := e.srv.Shutdown(sctx); err != nil {
				t.Fatalf("Shutdown 不应因进行中的网关操作而超时: %v", err)
			}
			if err := <-done; err == nil {
				t.Error("被 Shutdown 取消的操作应返回错误")
			}
		})
	}
}

func TestUnpairGateway(t *testing.T) {
	e := newEnv(t, nil)
	if _, err := e.client().UnpairGateway(context.Background(), connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: "g1"})); err != nil {
		t.Fatal(err)
	}
	e.w.gw.mu.Lock()
	defer e.w.gw.mu.Unlock()
	if len(e.w.gw.unpairs) != 1 || e.w.gw.unpairs[0] != (unpairCall{"user", "g1"}) {
		t.Errorf("转发 = %+v", e.w.gw.unpairs)
	}
}

func TestUnpairGatewayErrorMapping(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		code     connect.Code
		contains string
	}{
		{"不存在", fmt.Errorf("g1: %w", ErrNotFound), connect.CodeNotFound, "网关不存在"},
		{"标识不合法", fmt.Errorf("%w: %w", ErrInvalidArgument, errors.New("gateway_id 必须是 32 位十六进制")), connect.CodeInvalidArgument, "32 位十六进制"},
		{"密钥库不可用", ErrGatewaySecretsUnavailable, connect.CodeFailedPrecondition, "--secrets-backend"},
		{"私钥清理失败", fmt.Errorf("%w: 删除条目", ErrGatewayKeyCleanup), connect.CodeInternal, "已解除配对"},
		{"未分类错误", errors.New("DB-DETAIL"), connect.CodeInternal, "解除网关配对失败"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.w.gw.unpErr = tc.err
			_, err := e.client().UnpairGateway(context.Background(), connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: "g1"}))
			wantErr(t, err, tc.code, tc.contains)
			if strings.Contains(err.Error(), "DB-DETAIL") {
				t.Errorf("响应不应回显底层错误: %v", err)
			}
		})
	}
}

func TestRedactTextBoundsAndSanitizes(t *testing.T) {
	long := strings.Repeat("急", maxGatewayErrorBytes) // 3 字节字符：截断必须落在 rune 边界上
	got := redactText(long, "")
	if len(got) > maxGatewayErrorBytes+len("…") || !strings.HasSuffix(got, "…") {
		t.Errorf("应截断到上限并加省略号: len=%d", len(got))
	}
	for _, r := range got {
		if r == 0xFFFD {
			t.Fatal("截断产生了非法 UTF-8")
		}
	}
	if got := redactText("a\nb\x1b[31mc\x00", ""); strings.ContainsAny(got, "\n\x1b\x00") {
		t.Errorf("控制字符必须被替换: %q", got)
	}
	if got := redactText("keep "+testPairingCode, PairingCode(testPairingCode)); strings.Contains(got, "ABCD") || !strings.HasPrefix(got, "keep ") {
		t.Errorf("redactText = %q", got)
	}
	// 保留分隔符但大小写变了的配对码同样要抹掉（原文形式也大小写不敏感）。
	if got := redactText("x "+strings.ToLower(testPairingCode)+" y "+strings.ToUpper(testPairingCode), PairingCode(testPairingCode)); strings.Contains(strings.ToLower(got), strings.ToLower(testPairingCode)) {
		t.Errorf("大小写变化的原文配对码未被抹掉: %q", got)
	}
	// 空配对码不能把整段文本替换掉。
	if got := redactText("abc", ""); got != "abc" {
		t.Errorf("空配对码不应改动文本: %q", got)
	}
}

func gatewayEv(ts int64, id string, from, to GatewayState) SourceEvent {
	return SourceEvent{Topic: TopicGatewayState, TsNs: ts, Payload: GatewayStateEvent{GatewayID: id, From: from, To: to, Reason: "原因-" + id}}
}

func TestWatchEventsMapsGatewayState(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false, "gateway")
	w.sub.push(pluginEv(1, "a", PluginOff, PluginStarting)) // 前缀过滤：不是 gateway.*，不转发
	w.sub.push(gatewayEv(2, "g1", GatewayReconciling, GatewayOnline))
	ev := w.recv()
	if ev.GetTopic() != "gateway.state" || ev.GetTsNs() != 2 || ev.GetSeq() != 1 {
		t.Errorf("事件头不符: %v", ev)
	}
	gc := ev.GetGatewayStateChanged()
	if gc.GetGatewayId() != "g1" || gc.GetFrom() != kernelv1.GatewayState_GATEWAY_STATE_RECONCILING ||
		gc.GetTo() != kernelv1.GatewayState_GATEWAY_STATE_ONLINE || gc.GetReason() != "原因-g1" {
		t.Errorf("payload 不符: %v", gc)
	}
}

func TestWatchEventsGatewayStateUnknownAndMismatch(t *testing.T) {
	e := newEnv(t, nil)
	w := e.openWatch(t, false)
	w.sub.push(SourceEvent{Topic: TopicGatewayState, TsNs: 1, Payload: "不是 GatewayStateEvent"}) // 丢弃并记日志，不中断流
	w.sub.push(gatewayEv(2, "g1", "weird", GatewayOnline))
	ev := w.recv()
	gc := ev.GetGatewayStateChanged()
	if gc.GetFrom() != kernelv1.GatewayState_GATEWAY_STATE_UNSPECIFIED || gc.GetTo() != kernelv1.GatewayState_GATEWAY_STATE_ONLINE {
		t.Errorf("状态映射不符: %v", gc)
	}
	if ev.GetSeq() != 1 {
		t.Errorf("被丢弃的事件不占 seq: %v", ev.GetSeq())
	}
	if !strings.Contains(e.logs.String(), "插件或网关状态不认识") || !strings.Contains(e.logs.String(), "Payload 类型不符") {
		t.Errorf("应记两条日志: %s", e.logs.String())
	}
}
