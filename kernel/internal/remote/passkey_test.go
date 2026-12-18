package remote

import (
	"bytes"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

const pkHost = "duohelm.example.ts.net:8443"

type pkEnv struct {
	*env
	p   *Passkeys
	r   *Reauth
	f   *waFixture
	dev Device
	req PasskeyRequest
}

func newPKEnv(t *testing.T) *pkEnv {
	t.Helper()
	e := newEnv(t)
	r := NewReauth(e.clk, NewLimiter(e.clk, LimiterConfig{}))
	p, err := NewPasskeys(e.s, r, e.clk, PasskeyOptions{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	dev := e.pair(t, "手机", RoleAdmin, 1)
	return &pkEnv{
		env: e, p: p, r: r, f: newWAFixture(t), dev: dev,
		req: PasskeyRequest{DeviceID: dev.DeviceID, Secure: true, Host: pkHost, RemoteAddr: clientAddr},
	}
}

func (pe *pkEnv) credID() string { return base64.RawURLEncoding.EncodeToString(pe.f.credID) }

// register 走完整的注册流程（挑战取自服务端），sign_count 为认证器初始值。
func (pe *pkEnv) register(t *testing.T, signCount uint32) Passkey {
	t.Helper()
	opts, err := pe.p.BeginRegistration(ctx(), pe.req)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	pe.f.challenge = mustB64(t, opts.Challenge)
	in := pe.f.registration(flagsUPUV, signCount)
	pk, err := pe.p.FinishRegistration(ctx(), pe.req, in.AttestationObject, in.ClientDataJSON)
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	return pk
}

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// assertion 签发断言挑战并构造认证器响应；返回的闭包提交它（可重复提交以测试重放）。
func (pe *pkEnv) assertion(t *testing.T, flags byte, signCount uint32) (AssertionInput, func() (ReauthToken, error)) {
	t.Helper()
	opts, err := pe.p.BeginAssertion(ctx(), pe.req, actResume)
	if err != nil {
		t.Fatalf("BeginAssertion: %v", err)
	}
	pe.f.challenge = mustB64(t, opts.Challenge)
	in := pe.f.assertion(flags, signCount)
	return in, func() (ReauthToken, error) {
		return pe.p.FinishAssertion(ctx(), pe.req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, in.Signature)
	}
}

func (pe *pkEnv) storedSignCount(t *testing.T) int64 {
	t.Helper()
	pk, err := pe.s.GetPasskey(ctx(), pe.credID())
	if err != nil {
		t.Fatal(err)
	}
	return pk.SignCount
}

func (pe *pkEnv) securityReasons(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, r := range pe.records(t) {
		if r.Action == ActionSecurity {
			out = append(out, payloadOf(t, r)["reason"].(string))
		}
	}
	return out
}

// ---- 来源校验：纯 IP / 明文被拒，给出结构化引导 ----

func TestCheckPasskeyOrigin(t *testing.T) {
	ok := map[string]PasskeyOrigin{
		"duohelm.example.ts.net:8443": {RPID: "duohelm.example.ts.net", Origin: "https://duohelm.example.ts.net:8443"},
		"Box.Example.TS.net":          {RPID: "box.example.ts.net", Origin: "https://box.example.ts.net"},
		"nas:8443":                    {RPID: "nas", Origin: "https://nas:8443"},
	}
	for host, want := range ok {
		got, err := CheckPasskeyOrigin(true, host)
		if err != nil || got != want {
			t.Errorf("CheckPasskeyOrigin(true,%q) = %+v, %v；期望 %+v", host, got, err, want)
		}
	}
	bad := map[string]string{
		"192.168.1.5:8443":    PasskeyReasonIPHost,
		"100.101.102.103":     PasskeyReasonIPHost, // Tailscale IP
		"[fd7a:115c::1]:8443": PasskeyReasonIPHost,
		"[::1]:8443":          PasskeyReasonIPHost,
		"127.0.0.1":           PasskeyReasonIPHost,
		"127.1":               PasskeyReasonIPHost, // 浏览器按 IPv4 解析
		"0x7f.1":              PasskeyReasonIPHost,
		"2130706433":          PasskeyReasonIPHost,
		"host.0x7f":           PasskeyReasonIPHost,
		"":                    PasskeyReasonInvalidHost,
		"a b":                 PasskeyReasonInvalidHost,
		"host.example.com.":   PasskeyReasonInvalidHost,
		"::1":                 PasskeyReasonInvalidHost,
	}
	for host, code := range bad {
		_, err := CheckPasskeyOrigin(true, host)
		var ue *PasskeyUnavailableError
		if !errors.Is(err, ErrPasskeyUnavailable) || !errors.As(err, &ue) || ue.Code != code {
			t.Errorf("CheckPasskeyOrigin(true,%q) = %v，期望原因 %s", host, err, code)
			continue
		}
		if !strings.Contains(ue.Hint, "duohelm remote confirm-code") {
			t.Errorf("%q 的引导文案应指向本机确认码：%q", host, ue.Hint)
		}
	}
	_, err := CheckPasskeyOrigin(false, "duohelm.example.ts.net")
	var ue *PasskeyUnavailableError
	if !errors.As(err, &ue) || ue.Code != PasskeyReasonInsecureTransport {
		t.Errorf("明文 HTTP 应被拒：%v", err)
	}
}

func TestPureIPAccessRejectedEverywhere(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0) // 先在域名下登记，证明被拒的只是访问方式
	for _, host := range []string{"192.168.1.5:8443", "100.64.0.9:8443", "[::1]:8443"} {
		req := pe.req
		req.Host = host
		if _, err := pe.p.BeginRegistration(ctx(), req); !errors.Is(err, ErrPasskeyUnavailable) {
			t.Errorf("%s: BeginRegistration = %v", host, err)
		}
		if _, err := pe.p.BeginAssertion(ctx(), req, actResume); !errors.Is(err, ErrPasskeyUnavailable) {
			t.Errorf("%s: BeginAssertion = %v", host, err)
		}
		if _, err := pe.p.FinishAssertion(ctx(), req, actResume, pe.credID(), []byte{1}, []byte{1}, []byte{1}); !errors.Is(err, ErrPasskeyUnavailable) {
			t.Errorf("%s: FinishAssertion = %v", host, err)
		}
		if _, err := pe.p.FinishRegistration(ctx(), req, []byte{1}, []byte{1}); !errors.Is(err, ErrPasskeyUnavailable) {
			t.Errorf("%s: FinishRegistration = %v", host, err)
		}
	}
	req := pe.req
	req.Secure = false
	if _, err := pe.p.BeginAssertion(ctx(), req, actResume); !errors.Is(err, ErrPasskeyUnavailable) {
		t.Errorf("明文 HTTP: BeginAssertion = %v", err)
	}
}

// ---- 合法全流程 ----

func TestFullFlowRegisterThenAssertIssuesToken(t *testing.T) {
	pe := newPKEnv(t)
	pk := pe.register(t, 0)
	if pk.CredID != pe.credID() || pk.DeviceID != pe.dev.DeviceID || pk.RPID != "duohelm.example.ts.net" || !bytes.Equal(pk.PublicKeyCOSE, pe.f.cose) {
		t.Fatalf("登记的 Passkey = %+v", pk)
	}
	reg := pe.lastRecord(t, 2) // remote.pair + remote.passkey_register
	p := payloadOf(t, reg)
	if reg.Action != ActionPasskeyRegister || p["client"] != "web" || p["remote_addr"] != "203.0.113.7" || p["cred_id"] != pe.credID() {
		t.Fatalf("注册审计 = %s %s", reg.Action, reg.Payload)
	}
	if strings.Contains(string(reg.Payload), base64.RawURLEncoding.EncodeToString(pe.f.cose)) {
		t.Error("审计不得含公钥")
	}

	_, finish := pe.assertion(t, byte(FlagUP|FlagUV), 0)
	tok, err := finish()
	if err != nil {
		t.Fatalf("FinishAssertion: %v", err)
	}
	if got := tok.ExpiresAt.Sub(pe.clk.Now()); got != DefaultReauthTokenTTL {
		t.Errorf("令牌有效期 %v", got)
	}
	// 令牌绑定设备与动作：换动作消费失败（并作废），原动作再消费也失败。
	if _, err := pe.r.Consume(tok.Value, pe.dev.DeviceID, actUnlock); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("挪用到别的动作应失败：%v", err)
	}
	if _, err := pe.r.Consume(tok.Value, pe.dev.DeviceID, actResume); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("绑定不符时令牌应已作废：%v", err)
	}
	_, finish = pe.assertion(t, byte(FlagUP|FlagUV), 0)
	tok, err = finish()
	if err != nil {
		t.Fatal(err)
	}
	g, err := pe.r.Consume(tok.Value, pe.dev.DeviceID, actResume)
	if err != nil || g.Method != ReauthMethodPasskey || g.CredID != pe.credID() {
		t.Fatalf("Consume = %+v, %v", g, err)
	}
	if got := pe.securityReasons(t); len(got) != 0 {
		t.Errorf("成功流程不应写 remote.security：%v", got)
	}
}

func TestRegistrationOptionsExcludeExistingAndCarryDevice(t *testing.T) {
	pe := newPKEnv(t)
	opts, err := pe.p.BeginRegistration(ctx(), pe.req)
	if err != nil || len(opts.ExcludeCredIDs) != 0 || opts.UserID != pe.dev.DeviceID || opts.UserName != "手机" ||
		opts.RPID != "duohelm.example.ts.net" || opts.Origin != "https://"+pkHost || len(mustB64(t, opts.Challenge)) != PasskeyChallengeBytes {
		t.Fatalf("opts = %+v, %v", opts, err)
	}
	pe.register(t, 0)
	opts, err = pe.p.BeginRegistration(ctx(), pe.req)
	if err != nil || len(opts.ExcludeCredIDs) != 1 || opts.ExcludeCredIDs[0] != pe.credID() {
		t.Fatalf("已登记凭据应在排除列表：%+v, %v", opts, err)
	}
	// 同一凭据再次登记被拒（凭据 ID 全局唯一）。
	pe.f.challenge = mustB64(t, opts.Challenge)
	in := pe.f.registration(flagsUPUV, 0)
	if _, err := pe.p.FinishRegistration(ctx(), pe.req, in.AttestationObject, in.ClientDataJSON); !errors.Is(err, ErrPasskeyExists) {
		t.Fatalf("重复登记 = %v", err)
	}
}

// 重复登记（探测已登记 cred_id）与其他注册失败一样计入限速并写 remote.security 审计，探测不能不受限。
func TestDuplicateRegistrationIsRateLimitedAndAudited(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	if got := pe.securityReasons(t); len(got) != 0 {
		t.Fatalf("成功注册不应写 remote.security：%v", got)
	}
	for i := 0; i < DefaultIPThreshold; i++ {
		opts, err := pe.p.BeginRegistration(ctx(), pe.req)
		if err != nil {
			t.Fatalf("第 %d 次 Begin: %v", i, err)
		}
		pe.f.challenge = mustB64(t, opts.Challenge)
		in := pe.f.registration(flagsUPUV, 0)
		if _, err := pe.p.FinishRegistration(ctx(), pe.req, in.AttestationObject, in.ClientDataJSON); !errors.Is(err, ErrPasskeyExists) {
			t.Fatalf("第 %d 次重复登记 = %v", i, err)
		}
	}
	reasons := pe.securityReasons(t)
	if len(reasons) != DefaultIPThreshold {
		t.Fatalf("每次重复登记都应写一条 remote.security：%v", reasons)
	}
	for _, r := range reasons {
		if r != ReasonRegistrationFailed {
			t.Errorf("reason = %q，期望 %q", r, ReasonRegistrationFailed)
		}
	}
	opts, err := pe.p.BeginRegistration(ctx(), pe.req)
	if err != nil {
		t.Fatal(err)
	}
	pe.f.challenge = mustB64(t, opts.Challenge)
	in := pe.f.registration(flagsUPUV, 0)
	if _, err := pe.p.FinishRegistration(ctx(), pe.req, in.AttestationObject, in.ClientDataJSON); !errors.Is(err, ErrLocked) {
		t.Fatalf("达到阈值后应被锁定：%v", err)
	}
}

// 非法 device_id 在检查限速、消耗挑战与写审计之前就以 ErrInvalid 拒绝，不把未校验的值写进审计。
func TestFinishRegistrationRejectsMalformedDeviceIDBeforeAudit(t *testing.T) {
	pe := newPKEnv(t)
	in := pe.f.registration(flagsUPUV, 0)
	for _, id := range []string{"", "ZZ", pe.dev.DeviceID + "00", "../x"} {
		req := pe.req
		req.DeviceID = id
		if _, err := pe.p.FinishRegistration(ctx(), req, in.AttestationObject, in.ClientDataJSON); !errors.Is(err, ErrInvalid) {
			t.Errorf("DeviceID=%q: %v，期望 ErrInvalid", id, err)
		}
	}
	if got := pe.securityReasons(t); len(got) != 0 {
		t.Errorf("非法 device_id 不应写审计：%v", got)
	}
}

// ---- 只有 admin 可绑定 / 使用 ----

func TestOnlyAdminCanRegisterOrAssert(t *testing.T) {
	pe := newPKEnv(t)
	ops := pe.pair(t, "ops 设备", RoleOps, 2)
	ro := pe.pair(t, "只读设备", RoleReadonly, 3)
	for _, d := range []Device{ops, ro} {
		req := pe.req
		req.DeviceID = d.DeviceID
		if _, err := pe.p.BeginRegistration(ctx(), req); !errors.Is(err, ErrRoleNotAllowed) {
			t.Errorf("%s 不应能绑定 Passkey：%v", d.Role, err)
		}
		if _, err := pe.p.FinishRegistration(ctx(), req, []byte{1}, []byte{1}); !errors.Is(err, ErrPasskeyChallengeInvalid) {
			t.Errorf("%s 没有挑战应被拒：%v", d.Role, err)
		}
		if _, err := pe.p.BeginAssertion(ctx(), req, actResume); !errors.Is(err, ErrRoleNotAllowed) {
			t.Errorf("%s 不应能做 Resume 断言：%v", d.Role, err)
		}
	}
	if _, err := pe.p.BeginRegistration(ctx(), PasskeyRequest{DeviceID: devB, Secure: true, Host: pkHost}); !errors.Is(err, ErrDeviceNotFound) {
		t.Errorf("未知设备 = %v", err)
	}
	if _, err := pe.p.BeginAssertion(ctx(), pe.req, "/duohelm.kernel.v1.KernelService/Halt"); !errors.Is(err, ErrInvalid) {
		t.Errorf("非高危动作不应签发断言挑战：%v", err)
	}
}

func TestBeginAssertionWithoutPasskeyGuidesToConfirmCode(t *testing.T) {
	pe := newPKEnv(t)
	if _, err := pe.p.BeginAssertion(ctx(), pe.req, actResume); !errors.Is(err, ErrNoPasskey) {
		t.Fatalf("没有 Passkey = %v", err)
	}
	// 在另一个域名下登记的 Passkey 不能用于当前域名。
	pe.register(t, 0)
	req := pe.req
	req.Host = "other.example.ts.net:8443"
	if _, err := pe.p.BeginAssertion(ctx(), req, actResume); !errors.Is(err, ErrNoPasskey) {
		t.Fatalf("别的域名 = %v", err)
	}
}

// ---- 挑战过期与重放 ----

func TestChallengeExpiry(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)

	_, finish := pe.assertion(t, byte(FlagUP|FlagUV), 0)
	pe.clk.Advance(DefaultPasskeyChallengeTTL - time.Nanosecond)
	if _, err := finish(); err != nil {
		t.Fatalf("到期前一刻应通过：%v", err)
	}

	_, finish = pe.assertion(t, byte(FlagUP|FlagUV), 0)
	pe.clk.Advance(DefaultPasskeyChallengeTTL)
	if _, err := finish(); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		t.Fatalf("到期时刻应被拒：%v", err)
	}
	if got := pe.securityReasons(t); len(got) != 1 || got[0] != ReasonChallengeInvalid {
		t.Errorf("过期应写 remote.security：%v", got)
	}

	// 注册挑战同样过期。
	opts, err := pe.p.BeginRegistration(ctx(), pe.req)
	if err != nil {
		t.Fatal(err)
	}
	pe.f.challenge = mustB64(t, opts.Challenge)
	pe.f.credID = append([]byte{9}, pe.f.credID[1:]...)
	in := pe.f.registration(flagsUPUV, 0)
	pe.clk.Advance(DefaultPasskeyChallengeTTL)
	if _, err := pe.p.FinishRegistration(ctx(), pe.req, in.AttestationObject, in.ClientDataJSON); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		t.Fatalf("注册挑战过期应被拒：%v", err)
	}
}

func TestReplayRejected(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	_, finish := pe.assertion(t, byte(FlagUP|FlagUV), 1)
	if _, err := finish(); err != nil {
		t.Fatal(err)
	}
	// 1) 原样重放：挑战已被消耗。
	if _, err := finish(); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		t.Fatalf("原样重放应被拒：%v", err)
	}
	// 2) 重新取挑战后重放旧响应：旧响应里的 challenge 与新挑战不符。
	_, old := pe.assertion(t, byte(FlagUP|FlagUV), 2)
	if _, err := old(); err != nil {
		t.Fatal(err)
	}
	if _, err := pe.p.BeginAssertion(ctx(), pe.req, actResume); err != nil {
		t.Fatal(err)
	}
	if _, err := old(); !errors.Is(err, ErrWebAuthnMismatch) || !errors.Is(err, ErrPasskeyInvalid) {
		t.Fatalf("旧响应配新挑战应因 challenge 不符被拒：%v", err)
	}
	if n := pe.storedSignCount(t); n != 2 {
		t.Errorf("重放不应改动计数：%d", n)
	}
}

func TestFailedFinishBurnsChallenge(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	in, finish := pe.assertion(t, byte(FlagUP|FlagUV), 0)
	bad := append([]byte(nil), in.Signature...)
	bad[len(bad)-1] ^= 0xff
	if _, err := pe.p.FinishAssertion(ctx(), pe.req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, bad); !errors.Is(err, ErrWebAuthnSignature) || !errors.Is(err, ErrPasskeyInvalid) {
		t.Fatalf("签名被篡改应被拒：%v", err)
	}
	if _, err := finish(); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		t.Fatalf("失败的尝试应已消耗挑战：%v", err)
	}
	if got := pe.securityReasons(t); len(got) != 2 || got[0] != ReasonAssertionRejected || got[1] != ReasonChallengeInvalid {
		t.Errorf("remote.security = %v", got)
	}
}

// ---- 数据校验失败 ----

func TestAssertionRejections(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	cases := map[string]func(in *AssertionInput, credID *string){
		"凭据 ID 不存在": func(_ *AssertionInput, c *string) { *c = "AAAAAAAAAAAAAAAAAAAAAA" },
		"凭据 ID 非法":  func(_ *AssertionInput, c *string) { *c = "bad id!" },
		"origin 不符": func(in *AssertionInput, _ *string) {
			in.ClientDataJSON = buildClientData(ClientDataTypeGet, in.Challenge, "https://evil.example")
			in.Signature = pe.f.sign(in.AuthData, in.ClientDataJSON)
		},
		"UV 未置位": func(in *AssertionInput, _ *string) {
			in.AuthData = buildAuthData(pe.f.rpID, byte(FlagUP), 0, nil)
			in.Signature = pe.f.sign(in.AuthData, in.ClientDataJSON)
		},
		"rpIdHash 不符": func(in *AssertionInput, _ *string) {
			in.AuthData = buildAuthData("evil.example", flagsUPUV, 0, nil)
			in.Signature = pe.f.sign(in.AuthData, in.ClientDataJSON)
		},
	}
	for name, mod := range cases {
		in, _ := pe.assertion(t, flagsUPUV, 0)
		credID := pe.credID()
		mod(&in, &credID)
		tok, err := pe.p.FinishAssertion(ctx(), pe.req, actResume, credID, in.AuthData, in.ClientDataJSON, in.Signature)
		if !errors.Is(err, ErrPasskeyInvalid) || tok.Value != "" {
			t.Errorf("%s: 应被拒：%v", name, err)
		}
	}
}

func TestAssertionRejectsOtherDevicesPasskey(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	other := pe.pair(t, "另一台 admin", RoleAdmin, 2)
	req := pe.req
	req.DeviceID = other.DeviceID
	// other 自己要先有一个 Passkey 才能签发挑战。
	pe2 := &pkEnv{env: pe.env, p: pe.p, r: pe.r, f: newWAFixture(t), dev: other, req: req}
	pe2.register(t, 0)

	opts, err := pe.p.BeginAssertion(ctx(), req, actResume)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.AllowCredIDs) != 1 || opts.AllowCredIDs[0] != pe2.credID() {
		t.Fatalf("allowCredentials 只应含本设备的凭据：%+v", opts.AllowCredIDs)
	}
	// other 拿第一台设备的凭据 ID（并用其私钥签名）也不能换到令牌。
	pe.f.challenge = mustB64(t, opts.Challenge)
	in := pe.f.assertion(flagsUPUV, 0)
	if _, err := pe.p.FinishAssertion(ctx(), req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, in.Signature); !errors.Is(err, ErrPasskeyInvalid) {
		t.Fatalf("别的设备的 Passkey 应被拒：%v", err)
	}
}

func TestRegistrationRejections(t *testing.T) {
	pe := newPKEnv(t)
	try := func(name string, mod func(in *RegistrationInput), want error) {
		t.Helper()
		opts, err := pe.p.BeginRegistration(ctx(), pe.req)
		if err != nil {
			t.Fatal(err)
		}
		pe.f.challenge = mustB64(t, opts.Challenge)
		in := pe.f.registration(flagsUPUV, 0)
		mod(&in)
		if _, err := pe.p.FinishRegistration(ctx(), pe.req, in.AttestationObject, in.ClientDataJSON); !errors.Is(err, want) {
			t.Errorf("%s: %v，期望 %v", name, err, want)
		}
	}
	try("origin 不符", func(in *RegistrationInput) {
		in.ClientDataJSON = buildClientData(ClientDataTypeCreate, in.Challenge, "https://evil.example")
	}, ErrWebAuthnMismatch)
	try("type 不符", func(in *RegistrationInput) {
		in.ClientDataJSON = buildClientData(ClientDataTypeGet, in.Challenge, in.Origin)
	}, ErrWebAuthnMismatch)
	try("UV 未置位", func(in *RegistrationInput) {
		ad := buildAuthData(pe.f.rpID, byte(FlagUP|FlagAT), 0, buildAttested(pe.f.aaguid, pe.f.credID, pe.f.cose))
		in.AttestationObject = buildAttObj("none", encMap(), ad)
	}, ErrWebAuthnFlags)
	try("非 none attestation", func(in *RegistrationInput) {
		ad := buildAuthData(pe.f.rpID, flagsUPUV|byte(FlagAT), 0, buildAttested(pe.f.aaguid, pe.f.credID, pe.f.cose))
		in.AttestationObject = buildAttObj("packed", encMap(), ad)
	}, ErrWebAuthnUnsupported)
	if pks, _ := pe.s.ListPasskeys(ctx(), pe.dev.DeviceID, true); len(pks) != 0 {
		t.Errorf("失败的注册不应写库：%+v", pks)
	}
	if got := pe.securityReasons(t); len(got) != 4 {
		t.Errorf("四次失败应写四条 remote.security：%v", got)
	}
}

// ---- sign_count 规则 ----

func TestSignCountAllZeroAllowedForSyncedPasskeys(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	for i := 0; i < 3; i++ {
		_, finish := pe.assertion(t, byte(FlagUP|FlagUV|FlagBE|FlagBS), 0)
		if _, err := finish(); err != nil {
			t.Fatalf("第 %d 次全零断言应放行：%v", i, err)
		}
	}
	if n := pe.storedSignCount(t); n != 0 {
		t.Errorf("sign_count = %d", n)
	}
	if got := pe.securityReasons(t); len(got) != 0 {
		t.Errorf("全零放行不应写安全审计：%v", got)
	}
}

func TestSignCountStrictlyIncreasingAndRegressionRejected(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	steps := []struct {
		got    uint32
		wantOK bool
		stored int64
	}{
		{1, true, 1}, {5, true, 5}, {6, true, 6},
		{6, false, 6}, // 相等：重放或克隆
		{4, false, 6}, // 回退
		{0, false, 6}, // 已用过非零计数的凭据又回到 0
		{7, true, 7},
	}
	for i, s := range steps {
		_, finish := pe.assertion(t, flagsUPUV, s.got)
		tok, err := finish()
		if s.wantOK != (err == nil) {
			t.Fatalf("步骤 %d（sign_count=%d）: err=%v，期望通过=%v", i, s.got, err, s.wantOK)
		}
		if !s.wantOK {
			if !errors.Is(err, ErrSignCountRegression) || tok.Value != "" {
				t.Fatalf("步骤 %d 应是 sign_count 回退且没有令牌：%v", i, err)
			}
		}
		if n := pe.storedSignCount(t); n != s.stored {
			t.Fatalf("步骤 %d 后 sign_count = %d，期望 %d", i, n, s.stored)
		}
	}
	got := pe.securityReasons(t)
	if len(got) != 3 {
		t.Fatalf("三次回退应写三条 remote.security：%v", got)
	}
	for _, r := range got {
		if r != ReasonSignCountRegression {
			t.Errorf("reason = %s", r)
		}
	}
	var last map[string]any
	for _, r := range pe.records(t) {
		if r.Action == ActionSecurity {
			last = payloadOf(t, r)
		}
	}
	if last["device_id"] != pe.dev.DeviceID || last["cred_id"] != pe.credID() || last["stored"] != float64(6) || last["received"] != float64(0) ||
		last["client"] != "web" || last["remote_addr"] != "203.0.113.7" {
		t.Errorf("回退审计 payload = %v", last)
	}
}

func TestStoredNonZeroRegistrationCounterContinues(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 10) // 认证器注册时就带非零计数
	if _, finish := pe.assertion(t, flagsUPUV, 10); true {
		if _, err := finish(); !errors.Is(err, ErrSignCountRegression) {
			t.Fatalf("等于注册时计数应被拒：%v", err)
		}
	}
	if _, finish := pe.assertion(t, flagsUPUV, 11); true {
		if _, err := finish(); err != nil {
			t.Fatal(err)
		}
	}
}

// ---- 设备吊销后 Passkey 失效 ----

func TestRevokedDeviceInvalidatesPasskey(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	_, finish := pe.assertion(t, flagsUPUV, 0) // 吊销前已拿到挑战与响应
	if _, err := pe.s.Revoke(ctx(), cli, pe.dev.DeviceID); err != nil {
		t.Fatal(err)
	}
	if pk, err := pe.s.GetPasskey(ctx(), pe.credID()); err != nil || !pk.Revoked() {
		t.Fatalf("吊销设备应同时使 Passkey 失效：%+v, %v", pk, err)
	}
	if tok, err := finish(); !errors.Is(err, ErrDeviceRevoked) || tok.Value != "" {
		t.Fatalf("吊销后的断言应被拒：%v", err)
	}
	if _, err := pe.p.BeginAssertion(ctx(), pe.req, actResume); !errors.Is(err, ErrDeviceRevoked) {
		t.Fatalf("吊销后不能再取挑战：%v", err)
	}
	if _, err := pe.p.BeginRegistration(ctx(), pe.req); !errors.Is(err, ErrDeviceRevoked) {
		t.Fatalf("吊销后不能再注册：%v", err)
	}
	// 存储层也独立拒绝（纵深防御）：Passkey 已失效。
	if err := pe.s.AdvancePasskeySignCount(ctx(), Origin{Actor: "user", Client: "web"}, pe.credID(), 5); !errors.Is(err, ErrPasskeyRevoked) {
		t.Fatalf("AdvancePasskeySignCount = %v", err)
	}
}

func TestRevokedPasskeyRowRejectedEvenIfDeviceLive(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	_, finish := pe.assertion(t, flagsUPUV, 0)
	if err := pe.exec(t, `UPDATE remote_passkeys SET revoked_at_ns = ? WHERE cred_id = ?`, startNs+1, pe.credID()); err != nil {
		t.Fatal(err)
	}
	if _, err := finish(); !errors.Is(err, ErrPasskeyInvalid) {
		t.Fatalf("已失效的 Passkey 应被拒：%v", err)
	}
}

// ---- 限速 ----

func TestFailuresAreRateLimited(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	for i := 0; i < DefaultIPThreshold; i++ {
		in, _ := pe.assertion(t, flagsUPUV, 0)
		bad := append([]byte(nil), in.Signature...)
		bad[len(bad)-1] ^= 1
		if _, err := pe.p.FinishAssertion(ctx(), pe.req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, bad); !errors.Is(err, ErrPasskeyInvalid) {
			t.Fatalf("第 %d 次失败 = %v", i, err)
		}
	}
	in, finish := pe.assertion(t, flagsUPUV, 0)
	if _, err := finish(); !errors.Is(err, ErrLocked) {
		t.Fatalf("达到阈值后合法断言也应被锁定：%v", err)
	}
	// 锁定期间挑战不被消耗；时间推进后恢复。
	pe.clk.Advance(DefaultLockout + time.Second)
	if _, err := pe.p.FinishAssertion(ctx(), pe.req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, in.Signature); !errors.Is(err, ErrPasskeyChallengeInvalid) {
		// 挑战在推进的时间里已过期（TTL 2 分钟 < 锁定 15 分钟），这是预期的。
		t.Fatalf("恢复后挑战已过期：%v", err)
	}
	_, finish = pe.assertion(t, flagsUPUV, 0)
	if _, err := finish(); err != nil {
		t.Fatalf("锁定期满后应恢复：%v", err)
	}
}

func TestSuccessClearsSourceFailures(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	for round := 0; round < 3; round++ {
		for i := 0; i < DefaultIPThreshold-1; i++ {
			in, _ := pe.assertion(t, flagsUPUV, 0)
			in.Signature[len(in.Signature)-1] ^= 1
			if _, err := pe.p.FinishAssertion(ctx(), pe.req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, in.Signature); !errors.Is(err, ErrPasskeyInvalid) {
				t.Fatal(err)
			}
		}
		_, finish := pe.assertion(t, flagsUPUV, 0)
		if _, err := finish(); err != nil {
			t.Fatalf("第 %d 轮成功应清空失败计数：%v", round, err)
		}
	}
}

// ---- 并发与资源上限 ----

func TestConcurrentFinishAtMostOneSucceeds(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	_, finish := pe.assertion(t, flagsUPUV, 1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := finish(); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("同一断言并发提交成功了 %d 次，期望 1", ok)
	}
}

func TestPendingChallengesBounded(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	pe.p.mu.Lock()
	for i := 0; i < MaxPendingPasskeyChallenges; i++ {
		pe.p.pending[challengeKey{deviceID: devB, kind: kindAssert, action: string(rune('a'+i%26)) + strings.Repeat("x", i)}] =
			pendingChallenge{expires: pe.clk.Now().Add(time.Hour)}
	}
	pe.p.mu.Unlock()
	if _, err := pe.p.BeginAssertion(ctx(), pe.req, actResume); !errors.Is(err, ErrTooManyPasskeyChallenges) {
		t.Fatalf("挑战数满应被拒：%v", err)
	}
	pe.clk.Advance(2 * time.Hour) // 全部过期后自动清理
	if _, err := pe.p.BeginAssertion(ctx(), pe.req, actResume); err != nil {
		t.Fatalf("过期清理后应恢复：%v", err)
	}
}

func TestNewPasskeysValidation(t *testing.T) {
	e := newEnv(t)
	r := NewReauth(e.clk, nil)
	if _, err := NewPasskeys(nil, r, e.clk, PasskeyOptions{}); err == nil {
		t.Error("nil Store 应报错")
	}
	if _, err := NewPasskeys(e.s, nil, e.clk, PasskeyOptions{}); err == nil {
		t.Error("nil Reauth 应报错")
	}
	for _, d := range []time.Duration{-time.Second, MaxPasskeyChallengeTTL + 1} {
		if _, err := NewPasskeys(e.s, r, e.clk, PasskeyOptions{ChallengeTTL: d}); !errors.Is(err, ErrInvalid) {
			t.Errorf("ChallengeTTL=%v: %v", d, err)
		}
	}
	for _, d := range []time.Duration{-time.Second, MaxReauthTokenTTL + 1} {
		if _, err := NewPasskeys(e.s, r, e.clk, PasskeyOptions{TokenTTL: d}); !errors.Is(err, ErrInvalid) {
			t.Errorf("TokenTTL=%v 应在构造时快速失败：%v", d, err)
		}
	}
	if _, err := NewPasskeys(e.s, r, nil, PasskeyOptions{}); err != nil {
		t.Errorf("默认参数: %v", err)
	}
}

func TestAuditNeverContainsChallengeOrSignature(t *testing.T) {
	pe := newPKEnv(t)
	pe.register(t, 0)
	in, _ := pe.assertion(t, flagsUPUV, 0)
	in.Signature[len(in.Signature)-1] ^= 1
	_, _ = pe.p.FinishAssertion(ctx(), pe.req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, in.Signature)
	_, _ = pe.p.FinishAssertion(ctx(), pe.req, actResume, pe.credID(), in.AuthData, in.ClientDataJSON, in.Signature)
	secrets := []string{
		base64.RawURLEncoding.EncodeToString(in.Challenge), base64.RawURLEncoding.EncodeToString(in.Signature),
		base64.RawURLEncoding.EncodeToString(in.ClientDataJSON),
	}
	for _, r := range pe.records(t) {
		for _, s := range secrets {
			if strings.Contains(string(r.Payload), s) {
				t.Errorf("审计 %s 含敏感材料：%s", r.Action, r.Payload)
			}
		}
	}
}
