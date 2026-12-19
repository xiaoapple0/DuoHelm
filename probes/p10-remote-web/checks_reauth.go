package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// 本文件是探针 P10 的高危操作二次验证检查（Issue #86 R4a-2：第 7 项与第 5 项的 Passkey 部分）。
//
// 高危操作（解除急停 Resume、解锁密钥库 UnlockSecrets）要求 admin 设备先完成二次验证并带上一次性授权令牌：
// 路径 B 是本机 `duohelm remote confirm-code` 生成的确认码，路径 A 是 Passkey（WebAuthn，仅 HTTPS + 非 IP 域名）。
// 探针用 [softAuthenticator] 扮演 Passkey；域名用 Host: localhost:<端口>——回环名恒在 Host 允许列表里，TLS 仍按连接的回环 IP 校验，
// 与手机经 Tailscale MagicDNS 域名访问时服务端看到的“HTTPS + 非 IP 主机名”是同一条代码路径。
//
// 防暴力限速提示：确认码与 Passkey 的失败尝试按来源 IP 计数（5 次 / 5 分钟即锁定 15 分钟），成功会清零计数。
// 所以每个检查里连续的失败尝试不超过 3 次，且后面一定跟一次成功的二次验证，探针不会把自己锁住。

const (
	actResume = kernelSvc + "Resume"
	actUnlock = ownSvc + "UnlockSecrets"

	reauthTokenHeader    = "Duohelm-Reauth-Token" // 携带授权令牌的请求头
	reauthRequiredHeader = "Duohelm-Reauth"       // 被拒响应上的提示头：值为 required
)

// errReason 返回远程专用接口错误体里的机器可读 reason；解析不了返回空串。
func (r reply) reason() string {
	var e struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(r.Body, &e) != nil {
		return ""
	}
	return e.Reason
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // 只编码探针自己构造的 map / 字符串
	}
	return string(b)
}

// localhostFor 返回设备所连端口上的回环域名 Host（localhost:<端口>）。
func localhostFor(p *paired) string {
	_, port, _ := net.SplitHostPort(p.c.addr)
	return "localhost:" + port
}

// haltAs 经远程端口让 p 急停，并在本机核对内核确实进入急停（高危检查需要一个“已急停”的起点）。
func (e *env) haltAs(p *paired) error {
	rp, err := p.c.call(kernelSvc+"Halt", `{"reason":"p10 reauth"}`, opts{})
	if err != nil || rp.Status != http.StatusOK {
		return fmt.Errorf("急停请求失败（HTTP %d，%v）", rp.Status, err)
	}
	if h, err := e.ctl.Halted(); err != nil || !h {
		return fmt.Errorf("本机核对：内核没有进入急停（halted=%v，%v）", h, err)
	}
	return nil
}

// tokenReply 是 RedeemConfirmCode / FinishAssertion 成功时的响应。
type tokenReply struct {
	Token  string `json:"token"`
	Action string `json:"action"`
}

func parseToken(rp reply, err error, action string) (string, error) {
	if err != nil {
		return "", err
	}
	if rp.Status != http.StatusOK {
		return "", fmt.Errorf("HTTP %d（reason=%q）", rp.Status, rp.reason())
	}
	var t tokenReply
	if err := rp.decode(&t); err != nil || t.Token == "" || t.Action != action {
		return "", fmt.Errorf("响应里没有绑定 %s 的授权令牌（%v）", action, err)
	}
	return t.Token, nil
}

// redeemCode 用确认码为 action 换取授权令牌（原始响应一并返回，便于断言失败原因）。
func redeemCode(p *paired, action, code string) (reply, error) {
	return p.c.call(ownSvc+"RedeemConfirmCode", mustJSON(map[string]string{"action": action, "code": code}), opts{})
}

// codeToken 走路径 B：本机生成确认码 → 远程兑换授权令牌。
func (e *env) codeToken(p *paired, action string) (string, error) {
	code, err := e.ctl.ConfirmCode()
	if err != nil {
		return "", fmt.Errorf("生成确认码：%w", err)
	}
	rp, err := redeemCode(p, action, code)
	return parseToken(rp, err, action)
}

// withToken 以授权令牌调用高危方法。
func withToken(p *paired, method, body, ct, token string) (reply, error) {
	return p.c.call(method, body, opts{CT: ct, Hdr: map[string]string{reauthTokenHeader: token}})
}

// passkeyOptions 是 BeginAssertion 的响应。
type passkeyOptions struct {
	Challenge    string   `json:"challenge"`
	RPID         string   `json:"rpId"`
	AllowCredIDs []string `json:"allowCredIds"`
}

func (e *env) beginAssertion(p *paired, host, action string) (passkeyOptions, reply, error) {
	var o passkeyOptions
	rp, err := p.c.call(ownSvc+"BeginAssertion", mustJSON(map[string]string{"action": action}), opts{Host: host})
	if err == nil && rp.Status == http.StatusOK {
		err = rp.decode(&o)
	}
	return o, rp, err
}

// finishAssertion 提交断言；cred 为空时用认证器自己的凭据 ID。
func (e *env) finishAssertion(p *paired, host, action, cred string, as assertion) (reply, error) {
	return p.c.call(ownSvc+"FinishAssertion", mustJSON(map[string]string{
		"action": action, "credId": cred,
		"authenticatorData": b64(as.AuthData), "clientDataJson": b64(as.ClientData), "signature": b64(as.Signature),
	}), opts{Host: host})
}

// registerPasskey 为 p（admin）在 host 域名下登记认证器 a。
func (e *env) registerPasskey(p *paired, host string, a *softAuthenticator) error {
	rp, err := p.c.call(ownSvc+"BeginRegistration", "", opts{Host: host})
	if err != nil || rp.Status != http.StatusOK {
		return fmt.Errorf("BeginRegistration：HTTP %d（reason=%q，%v）", rp.Status, rp.reason(), err)
	}
	var o struct {
		Challenge string `json:"challenge"`
		RPID      string `json:"rpId"`
		Origin    string `json:"origin"`
	}
	if err := rp.decode(&o); err != nil {
		return fmt.Errorf("BeginRegistration 响应不合法：%w", err)
	}
	ch, err := decodeChallenge(o.Challenge)
	if err != nil {
		return err
	}
	ao, cdj := a.register(o.RPID, o.Origin, ch)
	rp, err = p.c.call(ownSvc+"FinishRegistration", mustJSON(map[string]string{"attestationObject": b64(ao), "clientDataJson": b64(cdj)}), opts{Host: host})
	if err != nil || rp.Status != http.StatusOK {
		return fmt.Errorf("FinishRegistration：HTTP %d（reason=%q，%v）", rp.Status, rp.reason(), err)
	}
	var fin struct {
		CredID string `json:"credId"`
	}
	if err := rp.decode(&fin); err != nil || fin.CredID != a.credIDText() {
		return fmt.Errorf("FinishRegistration 返回的凭据 ID 与认证器不符（%v）", err)
	}
	return nil
}

// passkeyToken 走路径 A：BeginAssertion → 认证器签名 → FinishAssertion → 授权令牌。mutate 非 nil 时在提交前改动断言（构造坏响应）。
func (e *env) passkeyToken(p *paired, host, action string, a *softAuthenticator, mutate func(*assertion)) (string, reply, error) {
	o, rp, err := e.beginAssertion(p, host, action)
	if err != nil || rp.Status != http.StatusOK {
		return "", rp, fmt.Errorf("BeginAssertion：HTTP %d（reason=%q，%v）", rp.Status, rp.reason(), err)
	}
	ch, err := decodeChallenge(o.Challenge)
	if err != nil {
		return "", rp, err
	}
	as := a.assert(o.RPID, "https://"+host, ch)
	if mutate != nil {
		mutate(&as)
	}
	rp, err = e.finishAssertion(p, host, action, a.credIDText(), as)
	tok, terr := parseToken(rp, err, action)
	return tok, rp, terr
}

// resumeOK 要求 Resume 带令牌成功，并在本机核对内核真的解除了急停。
func (e *env) resumeOK(p *paired, token string) error {
	rp, err := withToken(p, actResume, `{"reason":"p10 reauth"}`, "", token)
	if err != nil || rp.Status != http.StatusOK {
		return fmt.Errorf("带令牌的 Resume：HTTP %d（%v）", rp.Status, err)
	}
	if h, err := e.ctl.Halted(); err != nil || h {
		return fmt.Errorf("本机核对：Resume 之后内核仍处于急停（halted=%v，%v）", h, err)
	}
	return nil
}

// reauthDenied 断言一次高危调用被拒：403 且带二次验证提示头，并核对内核仍处于急停。
func (f *failures) reauthDenied(what string, rp reply, err error) {
	if !f.status(what, rp, err, http.StatusForbidden) {
		return
	}
	if rp.Header.Get(reauthRequiredHeader) != "required" {
		f.addf("%s：被拒响应缺少 %s: required 提示头", what, reauthRequiredHeader)
	}
}

// checkReauth 运行第 7 项（高危操作的二次验证）与第 5 项的 Passkey 部分。
func checkReauth(e *env) {
	adm, err := e.pair("admin", "p10-reauth")
	if err != nil {
		const why = "配对 admin 设备失败："
		for _, id := range []string{"c7.required", "c7.confirm-code", "c7.passkey-origin", "c7.passkey", "c7.passkey-signcount", "c5.passkey"} {
			e.rep.add(id, "高危操作二次验证", fail, why+err.Error())
		}
		return
	}
	checkReauthRequired(e, adm)
	checkConfirmCode(e, adm)
	checkPasskeyOrigin(e, adm)
	if a := checkPasskey(e, adm); a != nil {
		checkSignCount(e, adm, a)
	}
	checkPasskeyRevoke(e)
}

func checkReauthRequired(e *env, adm *paired) {
	const id, title = "c7.required", "高危操作（Resume 与解锁密钥库）未带二次验证被拒：缺令牌、假令牌、绑定别的动作或别的设备的令牌都 403 并提示需要二次验证"
	var f failures
	if err := e.haltAs(adm); err != nil {
		e.rep.add(id, title, fail, err.Error())
		return
	}
	rp, err := adm.c.call(actResume, `{"reason":"p10 no token"}`, opts{})
	f.reauthDenied("admin 不带令牌 Resume", rp, err)
	rp, err = withToken(adm, actResume, `{"reason":"p10 fake"}`, "", randToken(32))
	f.reauthDenied("admin 带随机令牌 Resume", rp, err)
	rp, err = adm.c.call(actUnlock, "x", opts{CT: octetType})
	f.reauthDenied("admin 不带令牌解锁密钥库", rp, err)

	if other, err := e.pair("admin", "p10-reauth-other"); err != nil {
		f.addf("配对第二台 admin 设备失败：%v", err)
	} else {
		// 令牌绑定动作：为解锁密钥库签发的令牌不能用来解除急停。
		if tok, err := e.codeToken(adm, actUnlock); err != nil {
			f.addf("为 UnlockSecrets 取令牌失败：%v", err)
		} else {
			rp, err = withToken(adm, actResume, `{"reason":"p10 wrong action"}`, "", tok)
			f.reauthDenied("绑定 UnlockSecrets 的令牌用于 Resume", rp, err)
		}
		// 令牌绑定设备：admin A 的令牌不能被 admin B 使用。
		if tok, err := e.codeToken(adm, actResume); err != nil {
			f.addf("为 Resume 取令牌失败：%v", err)
		} else {
			rp, err = withToken(other, actResume, `{"reason":"p10 wrong device"}`, "", tok)
			f.reauthDenied("设备 A 的令牌被设备 B 使用", rp, err)
		}
	}
	if h, err := e.ctl.Halted(); err != nil || !h {
		f.addf("被拒的 Resume 之后内核不应解除急停（halted=%v，%v）", h, err)
	}
	e.rep.verdict(id, title, f.String())
}

func checkConfirmCode(e *env, adm *paired) {
	const id, title = "c7.confirm-code", "路径 B：本机确认码经 admin 兑换令牌后 Resume 通过；令牌与确认码单次有效，readonly 兑换被拒且不消耗确认码"
	var f failures
	if h, err := e.ctl.Halted(); err != nil || !h {
		if err := e.haltAs(adm); err != nil {
			e.rep.add(id, title, fail, err.Error())
			return
		}
	}
	ro, err := e.pair("readonly", "p10-reauth-ro")
	if err != nil {
		e.rep.add(id, title, fail, "配对 readonly 设备失败："+err.Error())
		return
	}
	code, err := e.ctl.ConfirmCode()
	if err != nil {
		e.rep.add(id, title, fail, "生成确认码失败："+err.Error())
		return
	}
	if len(code) != 8 {
		f.addf("确认码长度 = %d，期望 8", len(code))
	}
	rp, err := redeemCode(ro, actResume, code)
	if f.status("readonly 兑换 Resume 令牌", rp, err, http.StatusForbidden) && rp.reason() != "role_not_allowed" {
		f.addf("readonly 兑换被拒的 reason = %q，期望 role_not_allowed", rp.reason())
	}
	rp, err = redeemCode(adm, actResume, code)
	tok, err := parseToken(rp, err, actResume)
	if err != nil {
		f.addf("readonly 被拒之后 admin 兑换同一个确认码失败（确认码被误消耗？）：%v", err)
		e.rep.verdict(id, title, f.String())
		return
	}
	if err := e.resumeOK(adm, tok); err != nil {
		f.addf("%v", err)
	}
	// 令牌重放：再次急停后，同一令牌不能再解除。
	if err := e.haltAs(adm); err != nil {
		f.addf("%v", err)
	} else {
		rp, err = withToken(adm, actResume, `{"reason":"p10 replay"}`, "", tok)
		f.reauthDenied("重放已使用的令牌", rp, err)
		if h, err := e.ctl.Halted(); err != nil || !h {
			f.addf("重放令牌之后内核不应解除急停（halted=%v，%v）", h, err)
		}
	}
	// 确认码单次：同一个码不能再兑换；乱写的码也不行。
	rp, err = redeemCode(adm, actResume, code)
	if f.status("重用已兑换的确认码", rp, err, http.StatusForbidden) && rp.reason() != "confirm_code_invalid" {
		f.addf("重用确认码的 reason = %q，期望 confirm_code_invalid", rp.reason())
	}
	rp, err = redeemCode(adm, actResume, "AAAAAAAA")
	f.status("乱写的确认码", rp, err, http.StatusForbidden)
	// 一次成功的二次验证：收尾并清零失败计数。
	if tok, err := e.codeToken(adm, actResume); err != nil {
		f.addf("失败之后新确认码兑换失败：%v", err)
	} else if err := e.resumeOK(adm, tok); err != nil {
		f.addf("%v", err)
	}
	e.rep.verdict(id, title, f.String())
}

// checkPasskeyOrigin 核对 IP 访问时 Passkey 不可用并给出明确原因（引导走路径 B），域名访问时可用。
func checkPasskeyOrigin(e *env, adm *paired) {
	const id, title = "c7.passkey-origin", "IP 地址访问时 Passkey 不可用并给出原因（ip_host，引导确认码），回环域名下可用"
	var f failures
	var pk struct {
		Passkey struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
			Hint      string `json:"hint"`
			RPID      string `json:"rpId"`
		} `json:"passkey"`
	}
	rp, err := adm.c.call(ownSvc+"GetSession", "", opts{})
	if f.status("IP 访问 GetSession", rp, err, http.StatusOK) && rp.decode(&pk) == nil {
		if pk.Passkey.Available || pk.Passkey.Reason != "ip_host" || !strings.Contains(pk.Passkey.Hint, "confirm-code") {
			f.addf("IP 访问时会话信息应报告 Passkey 不可用、reason=ip_host 并引导 confirm-code：%+v", pk.Passkey)
		}
	}
	rp, err = adm.c.call(ownSvc+"BeginRegistration", "", opts{})
	if f.status("IP 访问 BeginRegistration", rp, err, http.StatusBadRequest) && rp.reason() != "ip_host" {
		f.addf("IP 访问 BeginRegistration 的 reason = %q，期望 ip_host", rp.reason())
	}
	rp, err = adm.c.call(ownSvc+"GetSession", "", opts{Host: localhostFor(adm)})
	if f.status("域名访问 GetSession", rp, err, http.StatusOK) && rp.decode(&pk) == nil {
		if !pk.Passkey.Available || pk.Passkey.RPID != "localhost" {
			f.addf("回环域名访问时 Passkey 应可用且 rpId=localhost：%+v", pk.Passkey)
		}
	}
	e.rep.verdict(id, title, f.String())
}

// checkPasskey 走路径 A 的完整流程：注册、断言换令牌、Resume；以及坏断言（篡改签名、重放挑战、RP ID / origin 不符、缺 UV）全部被拒。
// 返回已登记的认证器（供后续检查复用），登记失败返回 nil。
func checkPasskey(e *env, adm *paired) *softAuthenticator {
	const id, title = "c7.passkey", "路径 A：软件认证器注册 Passkey 后断言换令牌，Resume 通过；篡改签名、重放挑战、RP ID / origin 不符、缺 UV 的断言全部被拒"
	var f failures
	host := localhostFor(adm)
	a, err := newSoftAuthenticator()
	if err != nil {
		e.rep.add(id, title, fail, err.Error())
		return nil
	}
	if _, rp, err := e.passkeyToken(adm, host, actResume, a, nil); err == nil {
		f.addf("注册之前 BeginAssertion 不应成功")
	} else if rp.reason() != "no_passkey" {
		f.addf("没有 Passkey 时的 reason = %q，期望 no_passkey（%v）", rp.reason(), err)
	}
	if err := e.registerPasskey(adm, host, a); err != nil {
		e.rep.add(id, title, fail, "注册 Passkey 失败："+err.Error())
		return nil
	}
	// good 完成一次合法的二次验证并解除急停：既是正向判定，也清零前面失败尝试的计数。
	good := func(what string) {
		if err := e.haltAs(adm); err != nil {
			f.addf("%s：%v", what, err)
			return
		}
		tok, _, err := e.passkeyToken(adm, host, actResume, a, nil)
		if err != nil {
			f.addf("%s：合法断言被拒：%v", what, err)
			return
		}
		if err := e.resumeOK(adm, tok); err != nil {
			f.addf("%s：%v", what, err)
		}
	}
	good("合法断言")
	// 坏断言：被拒（403 passkey_invalid 或 400 challenge_invalid），不签发令牌。
	bad := func(what, wantReason string, host string, a *softAuthenticator, mutate func(*assertion)) {
		tok, rp, err := e.passkeyToken(adm, host, actResume, a, mutate)
		switch {
		case err == nil:
			f.addf("%s：被接受并签发了令牌（%d 字符）", what, len(tok))
		case rp.Status != http.StatusForbidden && rp.Status != http.StatusBadRequest:
			f.addf("%s：HTTP %d，期望 403 / 400（%v）", what, rp.Status, err)
		case wantReason != "" && rp.reason() != wantReason:
			f.addf("%s：reason = %q，期望 %s", what, rp.reason(), wantReason)
		}
	}
	bad("篡改签名", "passkey_invalid", host, a, func(x *assertion) { x.Signature[len(x.Signature)-1] ^= 0xff })
	good("篡改签名被拒之后的合法断言")

	// 挑战单次：同一个挑战的第二次提交被拒。
	if o, rp, err := e.beginAssertion(adm, host, actResume); err != nil || rp.Status != http.StatusOK {
		f.addf("BeginAssertion 失败：HTTP %d（%v）", rp.Status, err)
	} else if ch, err := decodeChallenge(o.Challenge); err != nil {
		f.addf("%v", err)
	} else {
		as := a.assert(o.RPID, "https://"+host, ch)
		rp1, err1 := e.finishAssertion(adm, host, actResume, a.credIDText(), as)
		if _, err := parseToken(rp1, err1, actResume); err != nil {
			f.addf("首次提交合法断言失败：%v", err)
		}
		rp, err = e.finishAssertion(adm, host, actResume, a.credIDText(), as)
		if f.status("重放同一个挑战的断言", rp, err, http.StatusBadRequest, http.StatusForbidden) && rp.reason() != "challenge_invalid" {
			f.addf("重放挑战的 reason = %q，期望 challenge_invalid", rp.reason())
		}
	}
	// 断言必须绑定真实的 RP ID 与 origin：认证器按别的域名签名，服务端必须拒绝。
	bad("RP ID 不符（认证器按 evil.example 签名）", "passkey_invalid", host, a, func(x *assertion) {
		copy(x.AuthData[:32], rpIDHash("evil.example"))
		x.Signature = a.sign(x.AuthData, x.ClientData)
	})
	bad("origin 不符（clientDataJSON 的 origin 是 https://evil.example）", "passkey_invalid", host, a, func(x *assertion) {
		var cd map[string]any
		if json.Unmarshal(x.ClientData, &cd) == nil {
			cd["origin"] = "https://evil.example"
			x.ClientData = []byte(mustJSON(cd))
			x.Signature = a.sign(x.AuthData, x.ClientData)
		}
	})
	good("RP ID / origin 不符被拒之后的合法断言")
	bad("缺少用户验证 UV（只有 UP）", "passkey_invalid", host, a, func(x *assertion) {
		x.AuthData[32] = flagUP
		x.Signature = a.sign(x.AuthData, x.ClientData)
	})
	good("缺 UV 被拒之后的合法断言")
	e.rep.verdict(id, title, f.String())
	return a
}

// checkSignCount 核对 sign_count 规则：回退被拒；同步型 Passkey（计数恒为 0）放行。
func checkSignCount(e *env, adm *paired, a *softAuthenticator) {
	const id, title = "c7.passkey-signcount", "sign_count 规则：计数回退的断言被拒，同步型 Passkey（计数恒为 0）放行"
	var f failures
	host := localhostFor(adm)
	use := func(what string, auth *softAuthenticator, wantOK bool) {
		if err := e.haltAs(adm); err != nil {
			f.addf("%s：%v", what, err)
			return
		}
		tok, rp, err := e.passkeyToken(adm, host, actResume, auth, nil)
		switch {
		case wantOK && err != nil:
			f.addf("%s：应被接受：%v", what, err)
		case wantOK:
			if err := e.resumeOK(adm, tok); err != nil {
				f.addf("%s：%v", what, err)
			}
		case err == nil:
			f.addf("%s：应被拒绝却签发了令牌", what)
		case rp.reason() != "passkey_invalid":
			f.addf("%s：reason = %q，期望 passkey_invalid（%v）", what, rp.reason(), err)
		}
	}
	use("计数前进", a, true)
	high := a.signCount
	a.signCount = 1 // 回退到比库里记录更小的值
	use("计数回退", a, false)
	a.signCount = high + 1
	use("回退被拒之后计数继续前进", a, true)

	synced, err := newSoftAuthenticator()
	if err == nil {
		synced.fixedZero = true
		err = e.registerPasskey(adm, host, synced)
	}
	if err != nil {
		f.addf("登记同步型认证器失败：%v", err)
	} else {
		use("同步型 Passkey 第 1 次（计数 0）", synced, true)
		use("同步型 Passkey 第 2 次（计数仍为 0）", synced, true)
	}
	e.rep.verdict(id, title, f.String())
}

// checkPasskeyRevoke 是第 5 项的 Passkey 部分：吊销设备后，它的 Passkey 立即不能再换出令牌——
// 旧 Cookie 调 BeginAssertion / FinishAssertion / 用吊销前换到的令牌 Resume 全部 401，其他设备拿它的凭据也换不到令牌。
func checkPasskeyRevoke(e *env) {
	const id, title = "c5.passkey", "设备吊销后已绑定的 Passkey 立即失效：旧 Cookie 换不出也用不了令牌，其他设备用它的凭据同样被拒，其他设备自己的 Passkey 不受影响"
	d, errD := e.pair("admin", "p10-pk-revoke")
	k, errK := e.pair("admin", "p10-pk-keep")
	if errD != nil || errK != nil {
		e.rep.add(id, title, fail, fmt.Sprintf("配对两台 admin 设备失败：%v / %v", errD, errK))
		return
	}
	host := localhostFor(d)
	ad, errA := newSoftAuthenticator()
	ak, errB := newSoftAuthenticator()
	if errA != nil || errB != nil {
		e.rep.add(id, title, fail, fmt.Sprintf("生成认证器失败：%v / %v", errA, errB))
		return
	}
	if err := e.registerPasskey(d, host, ad); err != nil {
		e.rep.add(id, title, fail, "设备 D 注册 Passkey 失败："+err.Error())
		return
	}
	if err := e.registerPasskey(k, host, ak); err != nil {
		e.rep.add(id, title, fail, "设备 K 注册 Passkey 失败："+err.Error())
		return
	}
	var f failures
	if err := e.haltAs(d); err != nil {
		e.rep.add(id, title, fail, err.Error())
		return
	}
	// 吊销之前：D 换到一个未使用的令牌，并开始一次断言（挑战待决）。
	tok, _, err := e.passkeyToken(d, host, actResume, ad, nil)
	if err != nil {
		e.rep.add(id, title, fail, "吊销前 D 的合法断言被拒："+err.Error())
		return
	}
	o, rp, err := e.beginAssertion(d, host, actResume)
	if err != nil || rp.Status != http.StatusOK {
		e.rep.add(id, title, fail, fmt.Sprintf("吊销前 D 的 BeginAssertion 失败：HTTP %d（%v）", rp.Status, err))
		return
	}
	ch, err := decodeChallenge(o.Challenge)
	if err != nil {
		e.rep.add(id, title, fail, err.Error())
		return
	}
	pending := ad.assert(o.RPID, "https://"+host, ch)

	if err := e.ctl.Revoke(d.id); err != nil {
		e.rep.add(id, title, fail, "吊销失败："+err.Error())
		return
	}
	_, rp, err = e.beginAssertion(d, host, actResume)
	f.status("吊销后 D 的 BeginAssertion", rp, err, http.StatusUnauthorized)
	rp, err = e.finishAssertion(d, host, actResume, ad.credIDText(), pending)
	f.status("吊销后 D 提交吊销前就绪的断言", rp, err, http.StatusUnauthorized)
	rp, err = withToken(d, actResume, `{"reason":"p10 revoked"}`, "", tok)
	f.status("吊销后 D 用吊销前换到的令牌 Resume", rp, err, http.StatusUnauthorized)
	if h, err := e.ctl.Halted(); err != nil || !h {
		f.addf("吊销后的 Resume 不应生效（halted=%v，%v）", h, err)
	}

	// 其他设备拿 D 的凭据：K 开始断言，却用 D 的私钥与凭据 ID 作答——被拒，且不签发令牌。
	ko, rp, err := e.beginAssertion(k, host, actResume)
	if err != nil || rp.Status != http.StatusOK {
		f.addf("K 的 BeginAssertion 失败：HTTP %d（%v）", rp.Status, err)
	} else if kch, err := decodeChallenge(ko.Challenge); err != nil {
		f.addf("%v", err)
	} else {
		forged := ad.assert(ko.RPID, "https://"+host, kch)
		rp, err = e.finishAssertion(k, host, actResume, ad.credIDText(), forged)
		if f.status("K 用已吊销设备 D 的凭据作答", rp, err, http.StatusForbidden) && rp.reason() != "passkey_invalid" {
			f.addf("reason = %q，期望 passkey_invalid", rp.reason())
		}
	}
	// K 自己的 Passkey 不受影响。
	ktok, _, err := e.passkeyToken(k, host, actResume, ak, nil)
	if err != nil {
		f.addf("K 自己的 Passkey 在 D 被吊销后失效：%v", err)
	} else if err := e.resumeOK(k, ktok); err != nil {
		f.addf("%v", err)
	}
	e.rep.verdict(id, title, f.String())
}
