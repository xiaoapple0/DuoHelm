package remote

import "context"

// ClientWeb 是远程网页管理写进审计的客户端类型（与 api.ClientWeb 同值；本包因 archtest R17 不能导入 api，故在此重复定义）。
const ClientWeb = "web"

// 审计元数据的键名。它们进入审计 payload，所以不得含 audit 会脱敏的子串（secret / token / password / passphrase / credential / private_key）。
const (
	MetaDeviceID     = "device_id"
	MetaRole         = "role"
	MetaRemoteAddr   = "remote_addr"
	MetaReauthCredID = "reauth_cred_id"
	MetaReauthMethod = "reauth_method"
)

// AuditInfo 是认证中间件为一个已认证的远程请求构造的审计上下文：这个请求是谁（哪台设备、什么角色）、从哪来、
// 若是高危操作则是用哪个凭据完成的二次验证。它不是认证凭据，只用于审计记录。
type AuditInfo struct {
	Client       string // 固定 [ClientWeb]
	DeviceID     string
	Role         Role
	RemoteAddr   string // 只含 IP（无端口）；无法解析时为空。不信任 X-Forwarded-For 一类头
	ReauthCredID string // 二次验证所用 Passkey 的 cred_id；没有（未做二次验证或走本机确认码）时为空
	ReauthMethod string // 二次验证所用路径（passkey / confirm_code，见 [ReauthMethod]）；没有做二次验证时为空
}

// Meta 返回写进审计 payload 的元数据：device_id 与 role 恒有；remote_addr、reauth_method 与 reauth_cred_id 非空才有。
// 每次返回新 map，调用方可以随意修改。
func (i AuditInfo) Meta() map[string]any {
	m := map[string]any{MetaDeviceID: i.DeviceID, MetaRole: string(i.Role)}
	if i.RemoteAddr != "" {
		m[MetaRemoteAddr] = i.RemoteAddr
	}
	if i.ReauthMethod != "" {
		m[MetaReauthMethod] = i.ReauthMethod
	}
	if i.ReauthCredID != "" {
		m[MetaReauthCredID] = i.ReauthCredID
	}
	return m
}

// AuditInjector 把 [AuditInfo] 注入控制 API 的审计上下文。本包不能导入 kernel/internal/api（archtest R17），
// 所以由 daemon 提供适配器：
//
//	func(ctx context.Context, info remote.AuditInfo) context.Context {
//		return api.WithAuditMeta(api.WithClient(ctx, info.Client), info.Meta())
//	}
//
// 之后 api 写出的审计 payload 与 halt 的 kernel.halt 审计就带上 client、device_id、role、remote_addr 与 reauth_cred_id。
type AuditInjector func(ctx context.Context, info AuditInfo) context.Context

type (
	deviceCtxKey struct{}
	auditCtxKey  struct{}
)

// DeviceFrom 返回认证中间件放进 context 的设备；没有经过认证中间件的 context 返回 false。
func DeviceFrom(ctx context.Context) (Device, bool) {
	d, ok := ctx.Value(deviceCtxKey{}).(Device)
	return d, ok
}

// AuditInfoFrom 返回认证中间件放进 context 的审计上下文；没有经过认证中间件的 context 返回 false。
func AuditInfoFrom(ctx context.Context) (AuditInfo, bool) {
	i, ok := ctx.Value(auditCtxKey{}).(AuditInfo)
	return i, ok
}
