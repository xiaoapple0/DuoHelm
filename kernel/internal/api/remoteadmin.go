package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// 远程网页管理的本机管理面 RemoteAdminService（Issue #86 R3b）。
//
// 它是独立于 KernelService 的服务，**只**由 [Serve] 在本机回环控制 API 上挂载（套 Host / Origin / Bearer guard）。
// [NewServiceHandler]（远程 HTTPS 端口复用的无 guard handler）只构造 KernelService，结构上不含本服务，
// 所以远程端口访问它的路径得到 404，而不是靠角色表“拒绝”：远程设备无从开启 / 关闭远程管理、改监听地址、生成配对链接与确认码或吊销设备。
//
// 本包不导入 kernel/internal/remote（R16）：它需要的能力由 [RemoteAdminController] 描述，daemon 写适配器接线。
// 配对链接与确认码是一次性凭证，类型 [RemoteCredential] 在 fmt / slog / JSON 里只输出占位；本包的日志与返回给客户端的错误从不带它们。

const (
	// remoteOpTimeout 是 RemoteAdminService 写操作在服务端执行的总时限：启停监听器要等进行中的请求结束（上限 10 秒），留出余量。
	remoteOpTimeout = 60 * time.Second
	// MaxRemotePairTTLSeconds 与 MaxRemoteConfirmCodeTTLSeconds 是请求里有效期（秒）的上限，与 remote 包的 MaxPairTTL / MaxConfirmCodeTTL 一致；
	// 更精确的校验在适配器背后的 remote 包，这里只拒绝明显越界的值。
	MaxRemotePairTTLSeconds        = 3600
	MaxRemoteConfirmCodeTTLSeconds = 600
)

// RemoteRole 是远程设备角色，取值与 remote 包的角色同名。
type RemoteRole string

// 三个已知角色。
const (
	RemoteRoleReadonly RemoteRole = "readonly"
	RemoteRoleOps      RemoteRole = "ops"
	RemoteRoleAdmin    RemoteRole = "admin"
)

// RemoteTLSMode 是远程服务端证书的来源，取值与 remote 包的 TLS 模式同名；空串表示尚未配置。
type RemoteTLSMode string

// 两种证书来源。
const (
	RemoteTLSAutoCA RemoteTLSMode = "auto_ca"
	RemoteTLSFiles  RemoteTLSMode = "files"
)

func (r RemoteRole) toProto() kernelv1.RemoteRole {
	switch r {
	case RemoteRoleReadonly:
		return kernelv1.RemoteRole_REMOTE_ROLE_READONLY
	case RemoteRoleOps:
		return kernelv1.RemoteRole_REMOTE_ROLE_OPS
	case RemoteRoleAdmin:
		return kernelv1.RemoteRole_REMOTE_ROLE_ADMIN
	}
	return kernelv1.RemoteRole_REMOTE_ROLE_UNSPECIFIED // 不认识的角色按“未知”返回，客户端不得把它当作任何已知角色
}

func remoteRoleFromProto(r kernelv1.RemoteRole) (RemoteRole, bool) {
	switch r {
	case kernelv1.RemoteRole_REMOTE_ROLE_READONLY:
		return RemoteRoleReadonly, true
	case kernelv1.RemoteRole_REMOTE_ROLE_OPS:
		return RemoteRoleOps, true
	case kernelv1.RemoteRole_REMOTE_ROLE_ADMIN:
		return RemoteRoleAdmin, true
	}
	return "", false
}

func (m RemoteTLSMode) toProto() kernelv1.RemoteTlsMode {
	switch m {
	case RemoteTLSAutoCA:
		return kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_AUTO_CA
	case RemoteTLSFiles:
		return kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_FILES
	}
	return kernelv1.RemoteTlsMode_REMOTE_TLS_MODE_UNSPECIFIED
}

// RemoteCredential 是一次性凭证（配对链接、确认码）。String、GoString、fmt 的任何动词、slog 与 JSON / 文本编码都只输出 "[已隐藏]"，
// 只有 [RemoteCredential.Reveal] 能取出原文（服务端只在把它写进响应时调用）。
type RemoteCredential string

// String 实现 fmt.Stringer，不泄露原文。
func (RemoteCredential) String() string { return redactedCode }

// GoString 实现 fmt.GoStringer（%#v），不泄露原文。
func (RemoteCredential) GoString() string { return redactedCode }

// Format 实现 fmt.Formatter：任何动词都只输出占位。
func (RemoteCredential) Format(f fmt.State, _ rune) { _, _ = fmt.Fprint(f, redactedCode) }

// LogValue 实现 slog.LogValuer，不让结构化日志带出原文。
func (RemoteCredential) LogValue() slog.Value { return slog.StringValue(redactedCode) }

// MarshalText 实现 encoding.TextMarshaler：encoding/json 与其他文本编码都只得到占位。
func (RemoteCredential) MarshalText() ([]byte, error) { return []byte(redactedCode), nil }

// Reveal 返回凭证原文。
func (c RemoteCredential) Reveal() string { return string(c) }

// RemoteStatus 是远程管理的配置与运行状态快照，字段与契约中的 RemoteStatus 一一对应（Warnings 由服务端按状态生成之外，适配器也可追加）。
type RemoteStatus struct {
	Enabled      bool
	Running      bool
	ListenAddr   string
	ActualAddr   string
	TLSMode      RemoteTLSMode
	TLSCertPath  string
	TLSKeyPath   string
	AllowedHosts []string
	NonLoopback  bool
	LastError    string
	UpdatedAtNs  int64
	DeviceCount  int
	Warnings     []string
	CACertPEM    string
}

// RemoteEnableRequest 是 [RemoteAdminController.Enable] 的参数。证书路径要么都给（files 模式）要么都不给（auto_ca 模式）：
// 这一点与路径是否为绝对路径一样由适配器背后的 remote 包校验，本包只负责把请求原样交给它。
type RemoteEnableRequest struct {
	ListenAddr   string
	TLSCertPath  string
	TLSKeyPath   string
	AllowedHosts []string
}

// RemotePairRequest 是 [RemoteAdminController.CreatePairing] 的参数。TTL 为 0 取默认值。
type RemotePairRequest struct {
	Name string
	Role RemoteRole
	TTL  time.Duration
}

// RemotePairResult 是一次性配对链接。PairURL 是凭证。
type RemotePairResult struct {
	PairURL   RemoteCredential
	ExpiresAt time.Time
	Name      string
	Role      RemoteRole
	Warnings  []string
}

// RemoteDevice 是一台已配对的设备快照，字段与契约中的 RemoteDevice 一一对应。不含会话令牌与 Passkey 公钥。
type RemoteDevice struct {
	DeviceID    string
	Name        string
	Role        RemoteRole
	CreatedAtNs int64
	LastSeenNs  int64
	RevokedAtNs int64
}

// RemoteConfirmCode 是本机一次性确认码。Code 是凭证。
type RemoteConfirmCode struct {
	Code      RemoteCredential
	ExpiresAt time.Time
}

// 本机远程管理操作可预期的错误，由适配器返回（用 fmt.Errorf("%w: %w", 哨兵, 原因) 包装，原因文本作为说明返回给客户端）。
// 适配器还可返回 [ErrNotFound]（设备不存在，NotFound）与 [ErrInvalidArgument]（参数不合法，InvalidArgument）。
var (
	// ErrRemoteNotRunning：远程服务当前没有监听，无法生成配对链接与确认码。映射为 FailedPrecondition。
	ErrRemoteNotRunning = errors.New("api: 远程管理服务未运行")
	// ErrRemoteApplyFailed：配置已保存（或已清除），但让监听器与之一致时失败（端口被占用、证书无效、控制器已关闭……），当前保持停止（Fail-Closed）。
	// 映射为 FailedPrecondition，说明里带原因。
	ErrRemoteApplyFailed = errors.New("api: 配置已保存但远程管理服务未能按它启动")
	// ErrRemoteTooMany：同时未使用的配对链接或确认码已达上限。映射为 ResourceExhausted。
	ErrRemoteTooMany = errors.New("api: 未使用的凭证过多")
)

// RemoteAdminController 提供远程网页管理的本机管理操作。适配器背后是 remote.Store（配置与设备）与 daemon 的热生效控制器。
// 所有写操作的 actor 固定由服务端传 [ActorUser]，client 是本机控制 API 解析出的客户端类型（cli / tui / desktop / unknown，不会是 web：
// 远程端口不挂载本服务）。实现不得把配对链接与确认码写进日志、审计或错误信息。
type RemoteAdminController interface {
	// Enable 保存配置并让监听器热生效。配置已保存而监听器没有启动成功时返回 [ErrRemoteApplyFailed]。
	Enable(ctx context.Context, actor, client string, req RemoteEnableRequest) (RemoteStatus, []string, error)
	// Disable 保存“关闭”并立即停止监听。本来就关闭时幂等。
	Disable(ctx context.Context, actor, client string) (RemoteStatus, error)
	// Status 返回当前配置与运行状态。读取配置失败（含行不合法）一律返回错误，不得当作“未启用”。
	Status(ctx context.Context) (RemoteStatus, error)
	// CreatePairing 生成一次性配对链接。未运行返回 [ErrRemoteNotRunning]，未兑换的链接过多返回 [ErrRemoteTooMany]。
	CreatePairing(ctx context.Context, actor, client string, req RemotePairRequest) (RemotePairResult, error)
	// ListDevices 返回设备列表（按配对时间升序）。读取失败返回错误，不得返回空列表。
	ListDevices(ctx context.Context, includeRevoked bool) ([]RemoteDevice, error)
	// RevokeDevice 吊销设备并返回吊销后的快照与“本次是否真的吊销”。设备不存在返回 [ErrNotFound]，标识格式不合法返回 [ErrInvalidArgument]。
	RevokeDevice(ctx context.Context, actor, client, deviceID string) (RemoteDevice, bool, error)
	// CreateConfirmCode 生成本机一次性确认码。ttl 为 0 取默认值。未运行返回 [ErrRemoteNotRunning]，确认码过多返回 [ErrRemoteTooMany]。
	CreateConfirmCode(ctx context.Context, actor, client string, ttl time.Duration) (RemoteConfirmCode, error)
}

// remoteAdminHandler 实现 RemoteAdminService。
type remoteAdminHandler struct {
	kernelv1connect.UnimplementedRemoteAdminServiceHandler
	s *Server
}

// remoteAdminService 构造 RemoteAdminService 的 Connect handler；Options.RemoteAdmin 为 nil 时返回 ok = false（不挂载）。
func (s *Server) remoteAdminService() (path string, h http.Handler, ok bool) {
	if s.opts.RemoteAdmin == nil {
		return "", nil, false
	}
	path, h = kernelv1connect.NewRemoteAdminServiceHandler(&remoteAdminHandler{s: s}, connect.WithReadMaxBytes(maxRequestBytes))
	return path, h, true
}

// ctl 返回控制器（remoteAdminService 只在它非空时构造 handler）。
func (h *remoteAdminHandler) ctl() RemoteAdminController { return h.s.opts.RemoteAdmin }

// opContext 返回写操作用的 context：脱离客户端连接（取消或断开不会把操作中断在“配置已保存、监听器尚未收敛”的半途），
// 但在服务端 Shutdown 时被取消，并有 [remoteOpTimeout] 的总时限。
func (h *remoteAdminHandler) opContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return h.s.detachedOpContext(ctx, remoteOpTimeout)
}

func (h *remoteAdminHandler) statusToProto(st RemoteStatus) *kernelv1.RemoteStatus {
	return &kernelv1.RemoteStatus{
		Enabled: st.Enabled, Running: st.Running, ListenAddr: st.ListenAddr, ActualAddr: st.ActualAddr,
		TlsMode: st.TLSMode.toProto(), TlsCertPath: st.TLSCertPath, TlsKeyPath: st.TLSKeyPath,
		AllowedHosts: slices.Clone(st.AllowedHosts), NonLoopback: st.NonLoopback, LastError: scrub(st.LastError),
		UpdatedAtNs: st.UpdatedAtNs, DeviceCount: int32(min(max(st.DeviceCount, 0), 1<<31-1)),
		Warnings: slices.Clone(st.Warnings), CaCertPem: st.CACertPEM,
	}
}

func (h *remoteAdminHandler) deviceToProto(d RemoteDevice) *kernelv1.RemoteDevice {
	if d.Role.toProto() == kernelv1.RemoteRole_REMOTE_ROLE_UNSPECIFIED {
		h.s.log.Error("远程设备角色不被识别，按未知返回", "device_id", d.DeviceID, "role", string(d.Role))
	}
	return &kernelv1.RemoteDevice{
		DeviceId: d.DeviceID, Name: d.Name, Role: d.Role.toProto(),
		CreatedAtNs: d.CreatedAtNs, LastSeenNs: d.LastSeenNs, RevokedAtNs: d.RevokedAtNs,
	}
}

// Enable 启用远程管理。
func (h *remoteAdminHandler) Enable(ctx context.Context, req *connect.Request[kernelv1.EnableRequest]) (*connect.Response[kernelv1.EnableResponse], error) {
	m := req.Msg
	if strings.TrimSpace(m.GetListenAddr()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("listen_addr 不能为空"))
	}
	octx, cancel := h.opContext(ctx)
	defer cancel()
	st, warnings, err := h.ctl().Enable(octx, ActorUser, ClientFrom(ctx), RemoteEnableRequest{
		ListenAddr: m.GetListenAddr(), TLSCertPath: m.GetTlsCertPath(), TLSKeyPath: m.GetTlsKeyPath(), AllowedHosts: m.GetAllowedHosts(),
	})
	if err != nil {
		return nil, h.remoteError("启用远程管理", err)
	}
	return connect.NewResponse(&kernelv1.EnableResponse{Status: h.statusToProto(st), Warnings: slices.Clone(warnings)}), nil
}

// Disable 关闭远程管理。
func (h *remoteAdminHandler) Disable(ctx context.Context, _ *connect.Request[kernelv1.DisableRequest]) (*connect.Response[kernelv1.DisableResponse], error) {
	octx, cancel := h.opContext(ctx)
	defer cancel()
	st, err := h.ctl().Disable(octx, ActorUser, ClientFrom(ctx))
	if err != nil {
		return nil, h.remoteError("关闭远程管理", err)
	}
	return connect.NewResponse(&kernelv1.DisableResponse{Status: h.statusToProto(st)}), nil
}

// GetRemoteStatus 返回远程管理的配置与运行状态。
func (h *remoteAdminHandler) GetRemoteStatus(ctx context.Context, _ *connect.Request[kernelv1.GetRemoteStatusRequest]) (*connect.Response[kernelv1.GetRemoteStatusResponse], error) {
	st, err := h.ctl().Status(ctx)
	if err != nil {
		return nil, h.remoteError("读取远程管理状态", err)
	}
	return connect.NewResponse(&kernelv1.GetRemoteStatusResponse{Status: h.statusToProto(st)}), nil
}

// CreatePairing 生成一次性配对链接。链接只写进响应，不进日志与审计（适配器写的审计不含它）。
func (h *remoteAdminHandler) CreatePairing(ctx context.Context, req *connect.Request[kernelv1.CreatePairingRequest]) (*connect.Response[kernelv1.CreatePairingResponse], error) {
	m := req.Msg
	role, ok := remoteRoleFromProto(m.GetRole())
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("role 必须是 readonly、ops 或 admin"))
	}
	if m.GetTtlSeconds() < 0 || m.GetTtlSeconds() > MaxRemotePairTTLSeconds {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("ttl_seconds 必须在 [0, %d] 内（0 为默认值）", MaxRemotePairTTLSeconds))
	}
	octx, cancel := h.opContext(ctx)
	defer cancel()
	res, err := h.ctl().CreatePairing(octx, ActorUser, ClientFrom(ctx), RemotePairRequest{
		Name: m.GetName(), Role: role, TTL: time.Duration(m.GetTtlSeconds()) * time.Second,
	})
	if err != nil {
		return nil, h.remoteError("生成配对链接", err)
	}
	return connect.NewResponse(&kernelv1.CreatePairingResponse{
		PairUrl: res.PairURL.Reveal(), ExpiresAtNs: res.ExpiresAt.UnixNano(), Name: res.Name, Role: res.Role.toProto(),
		Warnings: slices.Clone(res.Warnings),
	}), nil
}

// ListDevices 列出已配对设备。
func (h *remoteAdminHandler) ListDevices(ctx context.Context, req *connect.Request[kernelv1.ListDevicesRequest]) (*connect.Response[kernelv1.ListDevicesResponse], error) {
	list, err := h.ctl().ListDevices(ctx, req.Msg.GetIncludeRevoked())
	if err != nil {
		return nil, h.remoteError("读取设备列表", err)
	}
	out := make([]*kernelv1.RemoteDevice, 0, len(list))
	for _, d := range list {
		out = append(out, h.deviceToProto(d))
	}
	return connect.NewResponse(&kernelv1.ListDevicesResponse{Devices: out}), nil
}

// RevokeDevice 吊销设备。
func (h *remoteAdminHandler) RevokeDevice(ctx context.Context, req *connect.Request[kernelv1.RevokeDeviceRequest]) (*connect.Response[kernelv1.RevokeDeviceResponse], error) {
	if req.Msg.GetDeviceId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("device_id 不能为空"))
	}
	octx, cancel := h.opContext(ctx)
	defer cancel()
	d, newly, err := h.ctl().RevokeDevice(octx, ActorUser, ClientFrom(ctx), req.Msg.GetDeviceId())
	if err != nil {
		return nil, h.remoteError("吊销设备", err)
	}
	return connect.NewResponse(&kernelv1.RevokeDeviceResponse{Device: h.deviceToProto(d), NewlyRevoked: newly}), nil
}

// CreateConfirmCode 生成本机一次性确认码。确认码只写进响应。
func (h *remoteAdminHandler) CreateConfirmCode(ctx context.Context, req *connect.Request[kernelv1.CreateConfirmCodeRequest]) (*connect.Response[kernelv1.CreateConfirmCodeResponse], error) {
	if req.Msg.GetTtlSeconds() < 0 || req.Msg.GetTtlSeconds() > MaxRemoteConfirmCodeTTLSeconds {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("ttl_seconds 必须在 [0, %d] 内（0 为默认值）", MaxRemoteConfirmCodeTTLSeconds))
	}
	octx, cancel := h.opContext(ctx)
	defer cancel()
	res, err := h.ctl().CreateConfirmCode(octx, ActorUser, ClientFrom(ctx), time.Duration(req.Msg.GetTtlSeconds())*time.Second)
	if err != nil {
		return nil, h.remoteError("生成确认码", err)
	}
	return connect.NewResponse(&kernelv1.CreateConfirmCodeResponse{Code: res.Code.Reveal(), ExpiresAtNs: res.ExpiresAt.UnixNano()}), nil
}

// remoteError 把适配器返回的错误映射为 Connect 错误。会离开本包的文本（返回给客户端的错误、日志）都先经 [scrub] 去掉控制字符并限长；
// 未识别的错误只记日志，返回给客户端的是不含细节的 Internal。
func (h *remoteAdminHandler) remoteError(op string, err error) error {
	detail := func(kind error) string { return scrub(strings.TrimPrefix(err.Error(), kind.Error()+": ")) }
	switch {
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("设备不存在"))
	case errors.Is(err, ErrInvalidArgument):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("参数不合法："+detail(ErrInvalidArgument)))
	case errors.Is(err, ErrRemoteNotRunning):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("远程管理服务未运行：请先执行 duohelm remote enable，并用 duohelm remote status 确认它正在监听"))
	case errors.Is(err, ErrRemoteApplyFailed):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("配置已保存，但远程管理服务当前未监听（保持停止）："+detail(ErrRemoteApplyFailed)))
	case errors.Is(err, ErrRemoteTooMany):
		return connect.NewError(connect.CodeResourceExhausted, errors.New("未使用的凭证过多，请等待其过期或被使用后再试"))
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, errors.New("操作已取消或超时"))
	}
	h.s.log.Error(op+"失败", "err", scrub(err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New(op+"失败"))
}

// scrub 把控制字符换成空格并把长度限制在 [maxGatewayErrorBytes] 字节内（按 rune 边界截断）。
func scrub(s string) string { return redactText(s, "") }
