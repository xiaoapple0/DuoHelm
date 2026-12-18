package remote

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
)

// /api/ 的最后两层（认证由 [Security.Handler] 完成，进入 [Server.serveAPI] 时 context 里已经有设备）：
//
//  1. 角色裁决：[Authorize] 白名单、默认拒绝；KernelService 里没有登记的方法与不属于 KernelService 也不属于下面远程专用接口的路径
//     （含本机专用的 RemoteAdminService）一律拒绝或 404；
//  2. 二次验证：[Authorize] 返回 requireReauth 的方法必须带 [ReauthHeader] 授权令牌，经 [Reauth.Consume] 核验（单次、绑定设备与方法），
//     通过后把 reauth_method 与 reauth_cred_id 记入审计上下文，再交给 daemon 注入的 KernelService handler。
//
// # 远程专用接口
//
// 路径前缀 [OwnServicePrefix]，全部是 POST + JSON（解锁密钥库除外，见下），错误体与 Connect 一致（{"code","message"}，另带机器可读的 reason）。
// 它们是远程端口上**仅有**的非 KernelService 接口，没有任何一个能修改配置、开关远程、生成配对链接或改设备角色：
//
//	GetSession          只读会话信息（任一已认证角色）
//	UnlockSecrets       解锁密钥库（admin + 二次验证）；请求体是原始口令字节（application/octet-stream），不经 JSON 与 string
//	RedeemConfirmCode   路径 B：用本机确认码换取授权令牌
//	BeginAssertion / FinishAssertion      路径 A：Passkey 断言，换取授权令牌
//	BeginRegistration / FinishRegistration admin 设备为自身绑定 Passkey

const (
	// OwnServicePrefix 是远程专用接口的路径前缀（不含 /api）。[MethodUnlockSecrets] 也在它之下。
	OwnServicePrefix = "/duohelm.remote.v1/"

	MethodGetSession         = OwnServicePrefix + "GetSession"
	MethodRedeemConfirmCode  = OwnServicePrefix + "RedeemConfirmCode"
	MethodBeginAssertion     = OwnServicePrefix + "BeginAssertion"
	MethodFinishAssertion    = OwnServicePrefix + "FinishAssertion"
	MethodBeginRegistration  = OwnServicePrefix + "BeginRegistration"
	MethodFinishRegistration = OwnServicePrefix + "FinishRegistration"

	// ReauthHeader 是携带高危操作授权令牌的请求头；它在进入下游 handler 之前被删除。
	ReauthHeader = "Duohelm-Reauth-Token"
	// ReauthRequiredHeader 是被拒绝的响应上的提示头：值为 required 表示该请求缺少有效的授权令牌，应先完成二次验证。
	ReauthRequiredHeader = "Duohelm-Reauth"

	maxJSONBody = 64 << 10
)

// ownRoute 处理一个远程专用接口。dev 是认证出的设备；grant 在该接口要求二次验证（目前只有 UnlockSecrets）时是已核验的授权，否则为零值。
type ownRoute func(w http.ResponseWriter, r *http.Request, dev Device, grant ReauthGrant)

func (s *Server) ownRoutes() map[string]ownRoute {
	return map[string]ownRoute{
		MethodGetSession:         s.handleGetSession,
		MethodUnlockSecrets:      s.handleUnlockSecrets,
		MethodRedeemConfirmCode:  s.handleRedeemConfirmCode,
		MethodBeginAssertion:     s.handleBeginAssertion,
		MethodFinishAssertion:    s.handleFinishAssertion,
		MethodBeginRegistration:  s.handleBeginRegistration,
		MethodFinishRegistration: s.handleFinishRegistration,
	}
}

// serveAPI 是 /api/ 的处理器。
func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	dev, ok := DeviceFrom(r.Context())
	if !ok { // 不应发生：认证中间件总会放入设备。Fail-Closed。
		s.log.Error("远程 API 请求的 context 里没有设备")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, APIPathPrefix)
	route, own := s.own[rest]
	kernel := strings.HasPrefix(rest, s.apiPath)
	if !own && !kernel {
		s.writeConnectErr(w, r, connect.CodeNotFound, "没有这个接口")
		return
	}

	var grant ReauthGrant
	// 内核方法一律过角色表；远程专用接口只有登记在角色表里的（UnlockSecrets）才裁决，其余对任一已认证角色开放（各自再校验）。
	if _, governed := rules[rest]; kernel || governed {
		allowed, needReauth := Authorize(dev.Role, rest)
		if !allowed {
			s.writeConnectErr(w, r, connect.CodePermissionDenied, "当前设备角色无权执行此操作")
			return
		}
		if needReauth {
			g, err := s.reauth.Consume(r.Header.Get(ReauthHeader), dev.DeviceID, rest)
			if err != nil {
				w.Header().Set(ReauthRequiredHeader, "required")
				s.writeConnectErr(w, r, connect.CodePermissionDenied, "此操作需要先完成二次验证（Passkey 或本机一次性确认码）")
				return
			}
			grant = g
		}
	}
	r.Header.Del(ReauthHeader) // 授权令牌到此为止，不进入下游 handler 与其日志

	if own {
		route(w, r, dev, grant)
		return
	}
	ctx := s.sec.WithReauthGrant(r.Context(), grant)
	http.StripPrefix(APIPathPrefix, s.api).ServeHTTP(w, r.WithContext(ctx))
}

// writeConnectErr 按请求的 Content-Type 写 Connect 规范的错误；Content-Type 不被 Connect 支持时退回纯文本状态码。
func (s *Server) writeConnectErr(w http.ResponseWriter, r *http.Request, code connect.Code, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	ew := connect.NewErrorWriter()
	if ew.IsSupported(r) {
		if err := ew.Write(w, r, connect.NewError(code, errors.New(msg))); err != nil {
			s.log.Warn("写远程 API 错误响应出错", "error", err)
		}
		return
	}
	http.Error(w, code.String(), httpStatus(code))
}

// ---- JSON 工具 ----

func httpStatus(c connect.Code) int {
	switch c {
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeOutOfRange:
		return http.StatusBadRequest
	case connect.CodeUnauthenticated:
		return http.StatusUnauthorized
	case connect.CodePermissionDenied:
		return http.StatusForbidden
	case connect.CodeNotFound, connect.CodeUnimplemented:
		return http.StatusNotFound
	case connect.CodeAlreadyExists, connect.CodeAborted:
		return http.StatusConflict
	case connect.CodeResourceExhausted:
		return http.StatusTooManyRequests
	case connect.CodeUnavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

type errBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"`
}

// writeErr 写远程专用接口的错误：与 Connect 的一元 JSON 错误同形，另带机器可读的 reason（前端据此决定引导）。msg 不含任何用户输入。
func writeErr(w http.ResponseWriter, code connect.Code, reason, msg string) {
	writeJSONStatus(w, httpStatus(code), errBody{Code: code.String(), Message: msg, Reason: reason})
}

func writeJSON(w http.ResponseWriter, v any) { writeJSONStatus(w, http.StatusOK, v) }

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeLockedErr(w http.ResponseWriter, wait time.Duration) {
	secs := int((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeErr(w, connect.CodeResourceExhausted, "locked", "尝试过于频繁，已临时锁定，请稍后再试")
}

// readJSON 严格解码请求体：Content-Type 必须是 application/json、限长、拒绝未知字段与尾部多余内容。失败时已写出 400 并返回 false。
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeErr(w, connect.CodeInvalidArgument, "bad_request", "Content-Type 必须是 application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, connect.CodeInvalidArgument, "bad_request", "请求体不是合法的 JSON 或字段不符")
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeErr(w, connect.CodeInvalidArgument, "bad_request", "请求体含有多余内容")
		return false
	}
	return true
}

// decodeB64 严格解码 base64url（无填充、规范编码）字段；空串视为非法。
func decodeB64(s string) ([]byte, bool) {
	if s == "" {
		return nil, false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	// 标准库的 Strict() 仍会静默忽略 \r 与 \n：再编码回环比对，与 webauthn.go 同一口径。
	if err != nil || base64.RawURLEncoding.EncodeToString(b) != s {
		return nil, false
	}
	return b, true
}

// ---- 会话信息 ----

type deviceInfo struct {
	DeviceID    string `json:"deviceId"`
	Name        string `json:"name"`
	Role        Role   `json:"role"`
	CreatedAtNs int64  `json:"createdAtNs,string"`
	LastSeenNs  int64  `json:"lastSeenNs,string"`
	Current     bool   `json:"current"`
}

type secretsInfo struct {
	// Supported 为 false 表示本进程没有可远程解锁的密钥库（启动时已打开，或后端不是口令文件）。
	Supported bool   `json:"supported"`
	Locked    bool   `json:"locked"`
	Backend   string `json:"backend,omitempty"`
}

type passkeyInfo struct {
	// Available 表示当前访问方式（HTTPS + 非 IP 域名）能用 Passkey；否则 Reason / Hint 说明原因并引导使用本机确认码。
	Available  bool   `json:"available"`
	RPID       string `json:"rpId,omitempty"`
	Registered int    `json:"registered"`
	Reason     string `json:"reason,omitempty"`
	Hint       string `json:"hint,omitempty"`
}

type sessionInfo struct {
	Device deviceInfo `json:"device"`
	// Devices：readonly / ops 只有本设备一项；admin 是全部未吊销设备。
	Devices           []deviceInfo `json:"devices"`
	ListenNonLoopback bool         `json:"listenNonLoopback"`
	RiskNotice        string       `json:"riskNotice,omitempty"`
	Secrets           secretsInfo  `json:"secrets"`
	Passkey           passkeyInfo  `json:"passkey"`
}

const riskNotice = "远程管理正监听在非回环地址上，同一网络里的其他设备可以连接到它。请只在可信网络（Tailscale / WireGuard / 受控局域网）里使用，" +
	"并及时在本机吊销不再使用的设备。"

func toDeviceInfo(d Device, current bool) deviceInfo {
	return deviceInfo{DeviceID: d.DeviceID, Name: d.Name, Role: d.Role, CreatedAtNs: d.CreatedAtNs, LastSeenNs: d.LastSeenNs, Current: current}
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request, dev Device, _ ReauthGrant) {
	ctx := r.Context()
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		s.internalErr(w, "读取远程配置", err)
		return
	}
	addr := settings.ListenAddr
	if p := s.listenAddr.Load(); p != nil {
		addr = *p
	}
	nonLoopback := true // 地址未知或无法解析时按有风险提示（fail toward warning）
	if lb, err := IsLoopbackAddr(addr); err == nil {
		nonLoopback = !lb
	}

	out := sessionInfo{Device: toDeviceInfo(dev, true), ListenNonLoopback: nonLoopback}
	if nonLoopback {
		out.RiskNotice = riskNotice
	}
	out.Devices = []deviceInfo{out.Device}
	if dev.Role == RoleAdmin {
		all, err := s.store.ListDevices(ctx, false)
		if err != nil {
			s.internalErr(w, "列出设备", err)
			return
		}
		out.Devices = make([]deviceInfo, 0, len(all))
		for _, d := range all {
			out.Devices = append(out.Devices, toDeviceInfo(d, d.DeviceID == dev.DeviceID))
		}
	}
	if s.secrets != nil {
		backend, locked := s.secrets.Status()
		out.Secrets = secretsInfo{Supported: true, Locked: locked, Backend: string(backend)}
	}
	po, err := CheckPasskeyOrigin(r.TLS != nil, r.Host)
	var unavailable *PasskeyUnavailableError
	switch {
	case errors.As(err, &unavailable):
		out.Passkey = passkeyInfo{Reason: unavailable.Code, Hint: unavailable.Hint}
	case err != nil:
		s.internalErr(w, "判断 Passkey 可用性", err)
		return
	default:
		pks, err := s.store.ListPasskeys(ctx, dev.DeviceID, false)
		if err != nil {
			s.internalErr(w, "列出 Passkey", err)
			return
		}
		n := 0
		for _, pk := range pks {
			if pk.RPID == po.RPID {
				n++
			}
		}
		out.Passkey = passkeyInfo{Available: true, RPID: po.RPID, Registered: n}
	}
	writeJSON(w, out)
}

// ---- 远程解锁密钥库 ----

type unlockResult struct {
	Locked bool `json:"locked"`
}

// handleUnlockSecrets 解锁密钥库：角色（admin）与二次验证已由 serveAPI 裁决。请求体就是口令的原始字节，用 [secrets.ReadPassphrase] 流式读进
// []byte 后交给 Unlock（它接管并尽力清零）；口令不经 JSON、string、日志、审计或错误信息。口令错误计入来源限速并写 remote.security 审计。
func (s *Server) handleUnlockSecrets(w http.ResponseWriter, r *http.Request, dev Device, grant ReauthGrant) {
	if s.secrets == nil {
		writeErr(w, connect.CodeFailedPrecondition, "not_supported", "此内核没有可远程解锁的密钥库")
		return
	}
	src := SourceKey(r.RemoteAddr)
	if wait, locked := s.unlockLimiter.Check(src); locked {
		writeLockedErr(w, wait)
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/octet-stream" {
		writeErr(w, connect.CodeInvalidArgument, "bad_request", "Content-Type 必须是 application/octet-stream，请求体是原始口令")
		return
	}
	pass, err := secrets.ReadPassphrase(r.Body)
	if err != nil {
		writeErr(w, connect.CodeInvalidArgument, "bad_passphrase_input", "口令为空、过长或读取失败")
		return
	}
	switch err := s.secrets.Unlock(r.Context(), pass); { // Unlock 接管并清零 pass
	case err == nil:
		s.unlockLimiter.Succeed(src)
		s.recordUnlock(r, dev, grant, ReasonSecretsUnlocked)
		writeJSON(w, unlockResult{Locked: false})
	case errors.Is(err, secrets.ErrBadPassphrase):
		s.unlockLimiter.Fail(src)
		s.recordUnlock(r, dev, grant, ReasonSecretsUnlockFailed)
		writeErr(w, connect.CodeInvalidArgument, "bad_passphrase", "口令错误")
	case errors.Is(err, secrets.ErrAlreadyUnlocked):
		writeErr(w, connect.CodeAlreadyExists, "already_unlocked", "密钥库已经解锁")
	case errors.Is(err, secrets.ErrInvalidArgument):
		writeErr(w, connect.CodeInvalidArgument, "bad_passphrase_input", "口令为空或过长")
	case errors.Is(err, secrets.ErrClosed):
		writeErr(w, connect.CodeUnavailable, "closed", "密钥库已关闭")
	default:
		s.internalErr(w, "解锁密钥库", err) // secrets 保证错误信息不含口令
	}
}

// recordUnlock 写 remote.security 审计：只含设备、角色与二次验证路径，不含口令。审计失败只记日志，不改变已发生的结果。
func (s *Server) recordUnlock(r *http.Request, dev Device, grant ReauthGrant, reason string) {
	fields := map[string]any{"device_id": dev.DeviceID, "role": string(dev.Role), MetaReauthMethod: string(grant.Method)}
	if grant.CredID != "" {
		fields[MetaReauthCredID] = grant.CredID
	}
	o := Origin{Actor: "user", Client: ClientWeb, RemoteAddr: remoteAddrForAudit(r.RemoteAddr)}
	// Unlock（Argon2）不可取消：客户端中途断连时 r.Context() 已取消，但解锁结果已经发生，审计不能因此丢失。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := s.store.RecordSecurity(ctx, o, reason, fields); err != nil {
		s.log.Error("写 remote.security 审计失败", "reason", reason, "error", err)
	}
}

// ---- 二次验证 ----

type tokenResult struct {
	Token       string `json:"token"`
	Action      string `json:"action"`
	ExpiresAtNs int64  `json:"expiresAtNs,string"`
}

func (s *Server) pkReq(r *http.Request, dev Device) PasskeyRequest {
	return PasskeyRequest{DeviceID: dev.DeviceID, Secure: r.TLS != nil, Host: r.Host, RemoteAddr: r.RemoteAddr}
}

func (s *Server) handleRedeemConfirmCode(w http.ResponseWriter, r *http.Request, dev Device, _ ReauthGrant) {
	var req struct {
		Action string `json:"action"`
		Code   string `json:"code"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	// 角色不允许的高危动作不给签发令牌，也不碰确认码（不消费、不计失败）。
	if allowed, needReauth := Authorize(dev.Role, req.Action); !allowed || !needReauth {
		writeErr(w, connect.CodePermissionDenied, "role_not_allowed", "当前设备角色无权执行此高危操作")
		return
	}
	tok, err := s.reauth.RedeemConfirmCode(req.Code, r.RemoteAddr, dev.DeviceID, req.Action)
	if err != nil {
		s.writeDomainErr(w, err)
		return
	}
	writeJSON(w, tokenResult{Token: tok.Value, Action: req.Action, ExpiresAtNs: tok.ExpiresAt.UnixNano()})
}

type assertionOptionsResult struct {
	Challenge    string   `json:"challenge"`
	RPID         string   `json:"rpId"`
	Action       string   `json:"action"`
	AllowCredIDs []string `json:"allowCredIds"`
	ExpiresAtNs  int64    `json:"expiresAtNs,string"`
}

func (s *Server) handleBeginAssertion(w http.ResponseWriter, r *http.Request, dev Device, _ ReauthGrant) {
	var req struct {
		Action string `json:"action"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	o, err := s.passkeys.BeginAssertion(r.Context(), s.pkReq(r, dev), req.Action)
	if err != nil {
		s.writeDomainErr(w, err)
		return
	}
	writeJSON(w, assertionOptionsResult{Challenge: o.Challenge, RPID: o.RPID, Action: o.Action, AllowCredIDs: o.AllowCredIDs, ExpiresAtNs: o.ExpiresAt.UnixNano()})
}

func (s *Server) handleFinishAssertion(w http.ResponseWriter, r *http.Request, dev Device, _ ReauthGrant) {
	var req struct {
		Action            string `json:"action"`
		CredID            string `json:"credId"`
		AuthenticatorData string `json:"authenticatorData"`
		ClientDataJSON    string `json:"clientDataJson"`
		Signature         string `json:"signature"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	ad, ok1 := decodeB64(req.AuthenticatorData)
	cd, ok2 := decodeB64(req.ClientDataJSON)
	sig, ok3 := decodeB64(req.Signature)
	if !ok1 || !ok2 || !ok3 {
		writeErr(w, connect.CodeInvalidArgument, "bad_request", "authenticatorData、clientDataJson 与 signature 必须是 base64url（无填充）")
		return
	}
	tok, err := s.passkeys.FinishAssertion(r.Context(), s.pkReq(r, dev), req.Action, req.CredID, ad, cd, sig)
	if err != nil {
		s.writeDomainErr(w, err)
		return
	}
	writeJSON(w, tokenResult{Token: tok.Value, Action: req.Action, ExpiresAtNs: tok.ExpiresAt.UnixNano()})
}

type registrationOptionsResult struct {
	Challenge      string   `json:"challenge"`
	RPID           string   `json:"rpId"`
	Origin         string   `json:"origin"`
	UserID         string   `json:"userId"`
	UserName       string   `json:"userName"`
	ExcludeCredIDs []string `json:"excludeCredIds"`
	ExpiresAtNs    int64    `json:"expiresAtNs,string"`
}

func (s *Server) handleBeginRegistration(w http.ResponseWriter, r *http.Request, dev Device, _ ReauthGrant) {
	o, err := s.passkeys.BeginRegistration(r.Context(), s.pkReq(r, dev))
	if err != nil {
		s.writeDomainErr(w, err)
		return
	}
	writeJSON(w, registrationOptionsResult{
		Challenge: o.Challenge, RPID: o.RPID, Origin: o.Origin, UserID: o.UserID, UserName: o.UserName,
		ExcludeCredIDs: o.ExcludeCredIDs, ExpiresAtNs: o.ExpiresAt.UnixNano(),
	})
}

func (s *Server) handleFinishRegistration(w http.ResponseWriter, r *http.Request, dev Device, _ ReauthGrant) {
	var req struct {
		AttestationObject string `json:"attestationObject"`
		ClientDataJSON    string `json:"clientDataJson"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	att, ok1 := decodeB64(req.AttestationObject)
	cd, ok2 := decodeB64(req.ClientDataJSON)
	if !ok1 || !ok2 {
		writeErr(w, connect.CodeInvalidArgument, "bad_request", "attestationObject 与 clientDataJson 必须是 base64url（无填充）")
		return
	}
	pk, err := s.passkeys.FinishRegistration(r.Context(), s.pkReq(r, dev), att, cd)
	if err != nil {
		s.writeDomainErr(w, err)
		return
	}
	writeJSON(w, struct {
		CredID string `json:"credId"`
		RPID   string `json:"rpId"`
	}{CredID: pk.CredID, RPID: pk.RPID})
}

// writeDomainErr 把二次验证相关的领域错误映射成结构化响应；未识别的错误只记日志、不回显（500）。
func (s *Server) writeDomainErr(w http.ResponseWriter, err error) {
	var (
		locked      *LockedError
		unavailable *PasskeyUnavailableError
	)
	switch {
	case errors.As(err, &locked):
		writeLockedErr(w, locked.RetryAfter)
	case errors.As(err, &unavailable):
		writeErr(w, connect.CodeFailedPrecondition, unavailable.Code, unavailable.Error())
	case errors.Is(err, ErrNoPasskey):
		writeErr(w, connect.CodeFailedPrecondition, "no_passkey", "该设备在当前域名下还没有 Passkey。"+confirmCodeHint)
	case errors.Is(err, ErrConfirmCodeInvalid):
		writeErr(w, connect.CodePermissionDenied, "confirm_code_invalid", "确认码无效、已过期或已使用")
	case errors.Is(err, ErrPasskeyChallengeInvalid):
		writeErr(w, connect.CodeFailedPrecondition, "challenge_invalid", "Passkey 挑战无效、已过期或已使用，请重新开始")
	case errors.Is(err, ErrPasskeyInvalid), errors.Is(err, ErrSignCountRegression):
		writeErr(w, connect.CodePermissionDenied, "passkey_invalid", "Passkey 校验未通过")
	case errors.Is(err, ErrRoleNotAllowed):
		writeErr(w, connect.CodePermissionDenied, "role_not_allowed", "当前设备角色无权执行此操作")
	case errors.Is(err, ErrPasskeyExists):
		writeErr(w, connect.CodeAlreadyExists, "passkey_exists", "该 Passkey 已经登记")
	case errors.Is(err, ErrTooManyConfirmCodes), errors.Is(err, ErrTooManyReauthTokens), errors.Is(err, ErrTooManyPasskeyChallenges):
		writeErr(w, connect.CodeResourceExhausted, "too_many_pending", "未完成的二次验证过多，请稍后再试")
	case errors.Is(err, ErrDeviceNotFound), errors.Is(err, ErrDeviceRevoked):
		writeErr(w, connect.CodeUnauthenticated, "device_unavailable", "设备不可用，请重新配对")
	case errors.Is(err, ErrInvalid):
		writeErr(w, connect.CodeInvalidArgument, "bad_request", "请求参数不合法")
	default:
		s.internalErr(w, "二次验证", err)
	}
}

// internalErr 记录内部错误并返回不含细节的 500。
func (s *Server) internalErr(w http.ResponseWriter, what string, err error) {
	s.log.Error("远程接口内部错误", "op", what, "error", err)
	writeErr(w, connect.CodeInternal, "internal", "内部错误")
}
