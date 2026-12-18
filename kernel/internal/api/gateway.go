package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// 跨机网关的三个 RPC（Issue #85 G3b-1）：ListGateways、PairGateway、UnpairGateway，以及 gateway.state 事件的映射（events.go）。
// 本包不导入 kernel/internal/gatewayclient（R16）：它需要的能力由 [GatewayController] 描述，daemon 写适配器接线。
// 配对与解除配对的审计（gateway.pair / gateway.unpair，actor = user）由网关客户端在持久化的同一事务里写入，本包不重复写，
// 也不把配对码交给任何审计、日志或错误信息。

const (
	// maxGatewayErrorBytes 是返回给客户端的网关错误说明的字节数上限。
	maxGatewayErrorBytes = 512

	// gatewayOpTimeout 是 PairGateway / UnpairGateway 在服务端执行的总时限。
	// 操作与客户端连接脱钩（见 [kernelHandler.gatewayOpContext]），所以必须有自己的上限，否则不可达的地址会一直占着请求。
	gatewayOpTimeout = 60 * time.Second
)

// GatewayState 是一个已配对网关的连接状态，取值与内核网关客户端的四个状态同名。
type GatewayState string

// 四种已知的网关状态。
const (
	GatewayLocked      GatewayState = "locked"
	GatewayOffline     GatewayState = "offline"
	GatewayReconciling GatewayState = "reconciling"
	GatewayOnline      GatewayState = "online"
)

// gatewayStateToProto 把状态映射到契约枚举；不认识的取值返回 GATEWAY_STATE_UNSPECIFIED 与 false（客户端按“未知”处理，绝不当作 ONLINE）。
func gatewayStateToProto(s GatewayState) (kernelv1.GatewayState, bool) {
	switch s {
	case GatewayLocked:
		return kernelv1.GatewayState_GATEWAY_STATE_LOCKED, true
	case GatewayOffline:
		return kernelv1.GatewayState_GATEWAY_STATE_OFFLINE, true
	case GatewayReconciling:
		return kernelv1.GatewayState_GATEWAY_STATE_RECONCILING, true
	case GatewayOnline:
		return kernelv1.GatewayState_GATEWAY_STATE_ONLINE, true
	}
	return kernelv1.GatewayState_GATEWAY_STATE_UNSPECIFIED, false
}

// GatewayInfo 是一个已配对网关的快照，字段与契约中的 GatewayInfo 一一对应。不含私钥与证书内容。
type GatewayInfo struct {
	GatewayID         string
	Name              string
	Addr              string
	ServerFingerprint string
	State             GatewayState
	Enabled           bool
	PairedAtNs        int64
}

// PairingCode 是一次性配对码。它是凭证：String、GoString、fmt 的任何动词与 slog 都只输出 "[已隐藏]"，
// 只有 [PairingCode.Reveal] 能取出原文（适配器把它交给网关客户端配对时才调用）。
type PairingCode string

const redactedCode = "[已隐藏]"

// String 实现 fmt.Stringer，不泄露原文。
func (PairingCode) String() string { return redactedCode }

// GoString 实现 fmt.GoStringer（%#v），不泄露原文。
func (PairingCode) GoString() string { return redactedCode }

// Format 实现 fmt.Formatter：任何动词都只输出占位。
func (PairingCode) Format(f fmt.State, _ rune) { _, _ = fmt.Fprint(f, redactedCode) }

// LogValue 实现 slog.LogValuer，不让结构化日志带出原文。
func (PairingCode) LogValue() slog.Value { return slog.StringValue(redactedCode) }

// MarshalText 实现 encoding.TextMarshaler：encoding/json（含 slog.JSONHandler 序列化嵌套结构）与其他文本编码都只得到占位。
func (PairingCode) MarshalText() ([]byte, error) { return []byte(redactedCode), nil }

// Reveal 返回配对码原文。
func (c PairingCode) Reveal() string { return string(c) }

// GatewayPairRequest 是 [GatewayController.PairGateway] 的参数。除 PairingCode 外都是普通字段；
// 校验（长度、字符集、配对码格式、指纹与配对码前缀是否一致）全部由适配器背后的网关客户端负责，本包不复制它的规则。
type GatewayPairRequest struct {
	Name              string
	Addr              string
	PairingCode       PairingCode
	ServerFingerprint string // 可选
}

// GatewayPairResult 是配对结果。
type GatewayPairResult struct {
	Gateway  GatewayInfo
	Warnings []string
}

// 网关写操作可预期的错误，由适配器返回（用 fmt.Errorf("%w: %w", 哨兵, 原因) 包装，原因文本会作为说明返回给客户端，
// 其中出现的配对码会被抹掉）。适配器还可返回 [ErrNotFound]（网关不存在，NotFound）与 [ErrInvalidArgument]（参数不合法，InvalidArgument）。
var (
	// ErrGatewaySecretsUnavailable：密钥库不可用，配对与解除配对都不可做。映射为 FailedPrecondition。
	ErrGatewaySecretsUnavailable = errors.New("api: 密钥库不可用，请先以 --secrets-backend keyring 或 file 启动 daemon")
	// ErrGatewayPairFailed：配对没有完成且没有任何持久化（网关拒绝、无法连接、握手指纹不符、响应与握手身份不一致、该网关已配对、内核已关闭等）。
	// 映射为 FailedPrecondition，说明里带原因。
	ErrGatewayPairFailed = errors.New("api: 配对失败")
	// ErrGatewayPairPersist：网关已接受配对（配对码已作废），但内核没能持久化。映射为 Internal，说明提示在网关本机 unpair 后重新配对。
	ErrGatewayPairPersist = errors.New("api: 网关已接受配对但内核持久化失败")
	// ErrGatewayKeyCleanup：配对记录已删除，但随后清理私钥条目失败。映射为 Internal，说明写明“已解除配对”。
	ErrGatewayKeyCleanup = errors.New("api: 网关已解除配对但私钥条目清理失败")
)

// GatewayController 提供网关的读写操作。适配器背后是内核网关客户端（连接管理、配对、持久化）。
type GatewayController interface {
	// ListGateways 返回全部已配对网关及其当前连接状态，顺序不限（服务端按 gateway_id 排序）。
	// 读不到列表（含存储的行不合法）一律返回错误，不得返回空列表。
	ListGateways(ctx context.Context) ([]GatewayInfo, error)
	// PairGateway 完成一次配对并持久化，成功后开始连接。actor 是审计的操作者（服务端传 [ActorUser]）。
	// 实现不得把 req.PairingCode 写进日志、审计或错误信息。
	PairGateway(ctx context.Context, actor string, req GatewayPairRequest) (GatewayPairResult, error)
	// UnpairGateway 解除配对：断开连接、删除配对记录与私钥。没有该网关返回 [ErrNotFound]。
	UnpairGateway(ctx context.Context, actor, gatewayID string) error
}

func gatewayToProto(h *kernelHandler, g GatewayInfo) *kernelv1.GatewayInfo {
	state, known := gatewayStateToProto(g.State)
	if !known {
		h.s.log.Error("网关状态不被识别，按未知返回", "gateway_id", g.GatewayID, "state", string(g.State))
	}
	return &kernelv1.GatewayInfo{
		GatewayId: g.GatewayID, Name: g.Name, Addr: g.Addr, ServerFingerprint: g.ServerFingerprint,
		State: state, Enabled: g.Enabled, PairedAtNs: g.PairedAtNs,
	}
}

// gatewayOpContext 返回 PairGateway / UnpairGateway 用的 context：脱离客户端连接（客户端取消或断开不会把操作中断在“网关已消耗配对码、
// 内核尚未持久化”的半途），但在服务端 Shutdown 时被取消，并有 [gatewayOpTimeout] 的总时限。
func (h *kernelHandler) gatewayOpContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return h.s.detachedOpContext(ctx, gatewayOpTimeout)
}

// detachedOpContext 返回脱离客户端连接、在 Server 的流级 context 被取消（Shutdown）时取消、并有 timeout 总时限的 context。
func (s *Server) detachedOpContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(ctx)
	sctx, cancel := context.WithTimeout(base, timeout)
	stop := context.AfterFunc(s.streamCtx, cancel)
	return sctx, func() {
		stop()
		cancel()
	}
}

// ListGateways 列出已配对网关，按 gateway_id 升序。
func (h *kernelHandler) ListGateways(ctx context.Context, _ *connect.Request[kernelv1.ListGatewaysRequest]) (*connect.Response[kernelv1.ListGatewaysResponse], error) {
	list, err := h.s.opts.Gateways.ListGateways(ctx)
	if err != nil {
		return nil, h.internalError("读取网关列表", err)
	}
	sorted := slices.Clone(list)
	slices.SortFunc(sorted, func(a, b GatewayInfo) int { return strings.Compare(a.GatewayID, b.GatewayID) })
	out := make([]*kernelv1.GatewayInfo, 0, len(sorted))
	for _, g := range sorted {
		out = append(out, gatewayToProto(h, g))
	}
	return connect.NewResponse(&kernelv1.ListGatewaysResponse{Gateways: out}), nil
}

// PairGateway 与网关配对。配对码只在 req 与适配器之间传递：本方法的日志与返回给客户端的错误都先抹掉它。
func (h *kernelHandler) PairGateway(ctx context.Context, req *connect.Request[kernelv1.PairGatewayRequest]) (*connect.Response[kernelv1.PairGatewayResponse], error) {
	code := PairingCode(req.Msg.GetPairingCode())
	octx, cancel := h.gatewayOpContext(ctx)
	defer cancel()
	res, err := h.s.opts.Gateways.PairGateway(octx, ActorUser, GatewayPairRequest{
		Name: req.Msg.GetName(), Addr: req.Msg.GetAddr(), PairingCode: code, ServerFingerprint: req.Msg.GetServerFingerprint(),
	})
	if err != nil {
		return nil, h.gatewayError("配对网关", err, code)
	}
	warnings := make([]string, 0, len(res.Warnings))
	for _, w := range res.Warnings {
		warnings = append(warnings, redactText(w, code))
	}
	return connect.NewResponse(&kernelv1.PairGatewayResponse{Gateway: gatewayToProto(h, res.Gateway), Warnings: warnings}), nil
}

// UnpairGateway 解除配对。
func (h *kernelHandler) UnpairGateway(ctx context.Context, req *connect.Request[kernelv1.UnpairGatewayRequest]) (*connect.Response[kernelv1.UnpairGatewayResponse], error) {
	octx, cancel := h.gatewayOpContext(ctx)
	defer cancel()
	if err := h.s.opts.Gateways.UnpairGateway(octx, ActorUser, req.Msg.GetGatewayId()); err != nil {
		return nil, h.gatewayError("解除网关配对", err, "")
	}
	return connect.NewResponse(&kernelv1.UnpairGatewayResponse{}), nil
}

// gatewayError 把适配器返回的错误映射为 Connect 错误。任何会离开本包的文本（返回给客户端的错误、日志）都先经 [redactText] 抹掉配对码。
func (h *kernelHandler) gatewayError(op string, err error, code PairingCode) error {
	detail := func(kind error) string { return redactText(strings.TrimPrefix(err.Error(), kind.Error()+": "), code) }
	switch {
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("网关不存在"))
	case errors.Is(err, ErrInvalidArgument):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("参数不合法："+detail(ErrInvalidArgument)))
	case errors.Is(err, ErrGatewaySecretsUnavailable):
		return connect.NewError(connect.CodeFailedPrecondition, ErrGatewaySecretsUnavailable)
	case errors.Is(err, ErrGatewayPairFailed):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("配对失败："+detail(ErrGatewayPairFailed)))
	case errors.Is(err, ErrGatewayPairPersist):
		h.s.log.Error(op+"失败：网关已接受配对但内核持久化失败", "err", redactText(err.Error(), code))
		return connect.NewError(connect.CodeInternal, errors.New("网关已接受配对（配对码已作废），但内核未能保存配对结果：请在网关本机执行 unpair 后重新配对"))
	case errors.Is(err, ErrGatewayKeyCleanup):
		h.s.log.Error(op+"：配对记录已删除，私钥条目清理失败", "err", redactText(err.Error(), code))
		return connect.NewError(connect.CodeInternal, errors.New("网关已解除配对，但内核保存的私钥条目清理失败"))
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, errors.New("操作已取消或超时"))
	}
	h.s.log.Error(op+"失败", "err", redactText(err.Error(), code))
	return connect.NewError(connect.CodeInternal, errors.New(op+"失败"))
}

// redactText 抹掉 s 中出现的配对码（原文，以及去掉 '-' 与空格后的规范写法，大小写不敏感），把控制字符换成空格，并把长度限制在
// [maxGatewayErrorBytes] 字节内（按 rune 边界截断）。code 为空时只做后两项。
func redactText(s string, code PairingCode) string {
	if raw := code.Reveal(); raw != "" {
		s = replaceFold(s, raw, redactedCode)
		if canon := canonicalCode(raw); canon != "" {
			s = replaceFold(s, canon, redactedCode)
		}
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > maxGatewayErrorBytes {
		cut := maxGatewayErrorBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// canonicalCode 去掉配对码里的分隔符 '-' 与空格。
func canonicalCode(raw string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, raw)
}

// replaceFold 把 s 中所有与 old 大小写不敏感相等的片段换成 repl（逐 rune 窗口用 strings.EqualFold 比较，不依赖 ToLower 保持字节长度）。
func replaceFold(s, old, repl string) string {
	var b strings.Builder
	rs := []rune(s)
	n := len([]rune(old))
	for i := 0; i < len(rs); {
		if i+n <= len(rs) && strings.EqualFold(string(rs[i:i+n]), old) {
			b.WriteString(repl)
			i += n
			continue
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}
