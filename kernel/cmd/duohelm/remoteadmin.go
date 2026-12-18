package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/remote"
)

// 本文件是本机 RemoteAdminService（Issue #86 R3b）的适配器：api 包不导入 kernel/internal/remote（R16），
// 它需要的 [api.RemoteAdminController] 由 daemon 在这里用 remote.Store（配置与设备的唯一真相源）与 [remoteController]（监听器热生效）实现。
//
// 配置写库与监听器收敛是两步：先 remote.Store 写 remote_settings（同事务审计 remote.enable / remote.disable），再 remoteController.Reconfigure
// 让监听器与库一致。第二步失败（端口被占用、证书无效……）时配置已保存、监听器保持停止（Fail-Closed），返回 [api.ErrRemoteApplyFailed]；
// 下次 daemon 启动或再次 Enable 会按已保存的配置重试。配对链接与确认码只存在于运行实例的内存里（见 remoteController.CreatePairing）。
//
// 本适配器只经本机控制 API（回环 + Bearer Token）可达：远程 HTTPS 端口不挂载 RemoteAdminService（api.NewServiceHandler 不含它），
// 所以远程设备无法改配置、生成链接 / 确认码或吊销设备。

// 风险提示文案（CLI 原样显示）。
const (
	warnNonLoopback = "安全风险：远程管理监听在非回环地址，同一网络中的其他设备可以连接它。请只在可信网络（Tailscale / WireGuard / 受控局域网）中使用，不要直接暴露到公网；" +
		"并为不再使用的设备及时执行 duohelm remote devices revoke。"
	warnAdminRole = "admin 设备拥有高危权限（解除急停、解锁密钥库等，需二次验证），只配对给你完全信任的设备。"
	warnPairOnce  = "配对链接是一次性凭证：用一次即作废，有效期内持有它的人都能配对，请只交给要配对的设备，不要发到聊天群或写进日志。"
	warnWildcard  = "监听地址是通配地址：请把链接里的主机换成该设备实际访问的主机名或 IP（它必须在 allowed_hosts 里或就是监听地址）。"
)

// remoteAdminAdapter 实现 [api.RemoteAdminController]。
type remoteAdminAdapter struct {
	store *remote.Store
	ctl   *remoteController
	alog  *audit.Log
	log   *slog.Logger
}

func newRemoteAdminAdapter(store *remote.Store, ctl *remoteController, alog *audit.Log, log *slog.Logger) *remoteAdminAdapter {
	return &remoteAdminAdapter{store: store, ctl: ctl, alog: alog, log: log}
}

func toRemoteRole(r api.RemoteRole) remote.Role { return remote.Role(r) }

func toAPIRemoteDevice(d remote.Device) api.RemoteDevice {
	return api.RemoteDevice{
		DeviceID: d.DeviceID, Name: d.Name, Role: api.RemoteRole(d.Role),
		CreatedAtNs: d.CreatedAtNs, LastSeenNs: d.LastSeenNs, RevokedAtNs: d.RevokedAtNs,
	}
}

// mapRemoteErr 把 remote 包与控制器的可预期错误映射为 api 的哨兵（原错误保留在链上，文本作为说明返回），其余原样返回（api 层按 Internal 处理）。
func mapRemoteErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errRemoteNotRunning):
		return fmt.Errorf("%w: %w", api.ErrRemoteNotRunning, err)
	case errors.Is(err, remote.ErrTooManyPairings), errors.Is(err, remote.ErrTooManyConfirmCodes):
		return fmt.Errorf("%w: %w", api.ErrRemoteTooMany, err)
	case errors.Is(err, remote.ErrDeviceNotFound):
		return fmt.Errorf("%w: %w", api.ErrNotFound, err)
	case errors.Is(err, remote.ErrInvalid):
		return fmt.Errorf("%w: %w", api.ErrInvalidArgument, err)
	}
	return err
}

func (a *remoteAdminAdapter) origin(actor, client string) remote.Origin {
	return remote.Origin{Actor: actor, Client: client}
}

// Enable 实现 [api.RemoteAdminController]。
func (a *remoteAdminAdapter) Enable(ctx context.Context, actor, client string, req api.RemoteEnableRequest) (api.RemoteStatus, []string, error) {
	var mode remote.TLSMode
	switch {
	case req.TLSCertPath == "" && req.TLSKeyPath == "":
		mode = remote.TLSAutoCA
	case req.TLSCertPath != "" && req.TLSKeyPath != "":
		mode = remote.TLSFiles
	default:
		return api.RemoteStatus{}, nil, fmt.Errorf("%w: 证书与私钥路径必须同时给出（files 模式），或都不给（由内核生成自签 CA）", api.ErrInvalidArgument)
	}
	// 这里只会选 auto_ca 或 files，不存在“没有 TLS”的模式（没有允许明文 HTTP 的选项）；监听地址与路径等字段格式由 remote.Store 在落库前校验，不合规的配置不落库。
	if _, err := a.store.Enable(ctx, a.origin(actor, client), remote.Settings{
		ListenAddr: req.ListenAddr, TLSMode: mode, TLSCertPath: req.TLSCertPath, TLSKeyPath: req.TLSKeyPath, AllowedHosts: req.AllowedHosts,
	}); err != nil {
		return api.RemoteStatus{}, nil, mapRemoteErr(err)
	}
	if err := a.ctl.Reconfigure(ctx); err != nil {
		return api.RemoteStatus{}, nil, fmt.Errorf("%w: %w", api.ErrRemoteApplyFailed, err)
	}
	st, err := a.Status(ctx)
	if err != nil {
		return api.RemoteStatus{}, nil, err
	}
	return st, st.Warnings, nil
}

// Disable 实现 [api.RemoteAdminController]。
func (a *remoteAdminAdapter) Disable(ctx context.Context, actor, client string) (api.RemoteStatus, error) {
	if err := a.store.Disable(ctx, a.origin(actor, client)); err != nil {
		return api.RemoteStatus{}, mapRemoteErr(err)
	}
	if err := a.ctl.Reconfigure(ctx); err != nil {
		return api.RemoteStatus{}, fmt.Errorf("%w: %w", api.ErrRemoteApplyFailed, err)
	}
	return a.Status(ctx)
}

// Status 实现 [api.RemoteAdminController]：配置读自库（读取失败或行不合法一律返回错误，不当作“未启用”），运行状态读自控制器。
func (a *remoteAdminAdapter) Status(ctx context.Context) (api.RemoteStatus, error) {
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return api.RemoteStatus{}, fmt.Errorf("读取远程管理配置: %w", err)
	}
	devices, err := a.store.ListDevices(ctx, false)
	if err != nil {
		return api.RemoteStatus{}, fmt.Errorf("读取设备列表: %w", err)
	}
	rs := a.ctl.Status()
	st := api.RemoteStatus{
		Enabled: settings.Enabled, Running: rs.Running, ListenAddr: settings.ListenAddr, ActualAddr: rs.Addr,
		TLSMode: api.RemoteTLSMode(settings.TLSMode), TLSCertPath: settings.TLSCertPath, TLSKeyPath: settings.TLSKeyPath,
		AllowedHosts: settings.AllowedHosts, NonLoopback: rs.Running && rs.NonLoopback, LastError: rs.LastError,
		UpdatedAtNs: settings.UpdatedAtNs, DeviceCount: len(devices),
	}
	if rs.Running && settings.TLSMode == remote.TLSAutoCA {
		if pem, err := a.ctl.CACertPEM(); err == nil {
			st.CACertPEM = string(pem)
		} else {
			a.log.Warn("读取远程管理的自签 CA 证书失败", "error", err)
		}
	}
	// 风险提示以“配置的监听地址”为准：启动失败时配置里写的仍是向网络暴露的地址，同样要提示。
	if settings.Enabled && nonLoopbackAddr(settings.ListenAddr) {
		st.Warnings = append(st.Warnings, warnNonLoopback)
	}
	if settings.Enabled && !rs.Running {
		st.Warnings = append(st.Warnings, "远程管理已启用但当前没有监听（见 last_error）；修正后再次执行 duohelm remote enable 即可重试。")
	}
	return st, nil
}

// CreatePairing 实现 [api.RemoteAdminController]：链接只返回给调用方，审计只写设备名、角色与有效期。
func (a *remoteAdminAdapter) CreatePairing(ctx context.Context, actor, client string, req api.RemotePairRequest) (api.RemotePairResult, error) {
	ticket, addr, err := a.ctl.CreatePairing(req.Name, toRemoteRole(req.Role), req.TTL)
	if err != nil {
		return api.RemotePairResult{}, mapRemoteErr(err)
	}
	rs := a.ctl.Status()
	link, warnings := pairURL(addr, rs.Settings.AllowedHosts, ticket.Token)
	// 先写审计再交出链接：写不进审计就不把凭证交给调用方（Fail-Closed）；链接只存在于内存里，丢弃后无人知晓。
	if _, err := a.alog.Append(ctx, audit.Entry{Actor: actor, Action: remote.ActionPairLink, Payload: map[string]any{
		"name": ticket.Name, "role": string(ticket.Role), "client": client,
		"expires_at_ns": ticket.ExpiresAt.UnixNano(), "non_loopback": rs.NonLoopback,
	}}); err != nil {
		return api.RemotePairResult{}, fmt.Errorf("写入 %s 审计: %w", remote.ActionPairLink, err)
	}
	if ticket.Role == remote.RoleAdmin {
		warnings = append(warnings, warnAdminRole)
	}
	warnings = append(warnings, warnPairOnce)
	if rs.NonLoopback {
		warnings = append(warnings, warnNonLoopback)
	}
	return api.RemotePairResult{
		PairURL: api.RemoteCredential(link), ExpiresAt: ticket.ExpiresAt, Name: ticket.Name, Role: api.RemoteRole(ticket.Role), Warnings: warnings,
	}, nil
}

// pairURL 构造 https://<主机>/pair/<令牌>。监听具体地址时主机取实际监听地址；监听通配地址（0.0.0.0 / ::）时取 allowed_hosts 的第一项
// （缺端口时补上监听端口），没有可用主机时保留实际监听地址并返回提示。
func pairURL(actualAddr string, allowedHosts []string, token string) (link string, warnings []string) {
	host, port, err := net.SplitHostPort(actualAddr)
	authority := actualAddr
	if err == nil {
		if ip, perr := netip.ParseAddr(host); perr == nil && ip.IsUnspecified() {
			if len(allowedHosts) > 0 {
				authority = allowedHosts[0]
				if _, _, serr := net.SplitHostPort(authority); serr != nil {
					// 无端口的方括号 IPv6（如 [2001:db8::1]）是 remote 中间件接受的写法：先剥掉外层方括号，JoinHostPort 会重新加上。
					if strings.HasPrefix(authority, "[") && strings.HasSuffix(authority, "]") {
						authority = authority[1 : len(authority)-1]
					}
					authority = net.JoinHostPort(authority, port)
				}
			} else {
				warnings = append(warnings, warnWildcard)
			}
		}
	}
	u := url.URL{Scheme: "https", Host: authority, Path: "/pair/" + token}
	return u.String(), warnings
}

// ListDevices 实现 [api.RemoteAdminController]。
func (a *remoteAdminAdapter) ListDevices(ctx context.Context, includeRevoked bool) ([]api.RemoteDevice, error) {
	list, err := a.store.ListDevices(ctx, includeRevoked)
	if err != nil {
		return nil, err
	}
	out := make([]api.RemoteDevice, 0, len(list))
	for _, d := range list {
		out = append(out, toAPIRemoteDevice(d))
	}
	return out, nil
}

// RevokeDevice 实现 [api.RemoteAdminController]：吊销与 Passkey 失效在 remote.Store 的同一事务里完成并写 remote.revoke 审计；
// 既有 Cookie 的下一次请求即被认证中间件拒绝（401）。
func (a *remoteAdminAdapter) RevokeDevice(ctx context.Context, actor, client, deviceID string) (api.RemoteDevice, bool, error) {
	before, err := a.store.GetDevice(ctx, deviceID)
	if err != nil {
		return api.RemoteDevice{}, false, mapRemoteErr(err)
	}
	d, err := a.store.Revoke(ctx, a.origin(actor, client), deviceID)
	if err != nil {
		return api.RemoteDevice{}, false, mapRemoteErr(err)
	}
	return toAPIRemoteDevice(d), !before.Revoked(), nil
}

// CreateConfirmCode 实现 [api.RemoteAdminController]：确认码只返回给调用方，审计只写有效期。
func (a *remoteAdminAdapter) CreateConfirmCode(ctx context.Context, actor, client string, ttl time.Duration) (api.RemoteConfirmCode, error) {
	cc, err := a.ctl.CreateConfirmCode(ttl)
	if err != nil {
		return api.RemoteConfirmCode{}, mapRemoteErr(err)
	}
	if _, err := a.alog.Append(ctx, audit.Entry{Actor: actor, Action: remote.ActionConfirmCode, Payload: map[string]any{
		"client": client, "expires_at_ns": cc.ExpiresAt.UnixNano(),
	}}); err != nil {
		return api.RemoteConfirmCode{}, fmt.Errorf("写入 %s 审计: %w", remote.ActionConfirmCode, err)
	}
	return api.RemoteConfirmCode{Code: api.RemoteCredential(cc.Code), ExpiresAt: cc.ExpiresAt}, nil
}

var _ api.RemoteAdminController = (*remoteAdminAdapter)(nil)
