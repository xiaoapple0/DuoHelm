package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

const (
	devA        = "0123456789abcdef0123456789abcdef"
	devB        = "fedcba9876543210fedcba9876543210"
	actResume   = kernelv1connect.KernelServiceResumeProcedure
	actUnlock   = MethodUnlockSecrets
	actPair     = kernelv1connect.KernelServicePairGatewayProcedure
	testCredID  = "AAAAAAAAAAAAAAAAAAAAAA"
	clientAddr  = "203.0.113.7:50000"
	otherClient = "198.51.100.9:50000"
)

func newReauth(cfg LimiterConfig) (*Reauth, *fakeClock, *lockRecorder) {
	clk := &fakeClock{t: time.Unix(0, startNs).UTC()}
	rec := &lockRecorder{}
	cfg.OnLockout = rec.on
	return NewReauth(clk, NewLimiter(clk, cfg)), clk, rec
}

// ---- 确认码生成 ----

func TestConfirmCodeShapeEntropyAndDefaultTTL(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	seen := map[string]bool{}
	hist := map[byte]int{}
	for i := 0; i < 400; i++ {
		c, err := r.CreateConfirmCode(0)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Code) != ConfirmCodeLen {
			t.Fatalf("确认码 %d 位，期望 %d", len(c.Code), ConfirmCodeLen)
		}
		for j := 0; j < len(c.Code); j++ {
			if strings.IndexByte(ConfirmCodeAlphabet, c.Code[j]) < 0 {
				t.Fatalf("确认码含字符集外字符 %q", c.Code[j])
			}
			hist[c.Code[j]]++
		}
		if seen[c.Code] {
			t.Fatal("两次生成了相同确认码")
		}
		seen[c.Code] = true
		if got := c.ExpiresAt.Sub(time.Unix(0, startNs)); got != DefaultConfirmCodeTTL {
			t.Fatalf("默认有效期 = %v，期望 %v", got, DefaultConfirmCodeTTL)
		}
		r.mu.Lock() // 腾出名额，继续生成
		r.codes = map[[32]byte]pendingCode{}
		r.mu.Unlock()
	}
	if len(ConfirmCodeAlphabet) != 32 || len(hist) != 32 {
		t.Fatalf("字符集大小 %d、实际出现 %d 种字符，期望都是 32", len(ConfirmCodeAlphabet), len(hist))
	}
}

func TestConfirmCodeTTLBoundsAndCap(t *testing.T) {
	r, clk, _ := newReauth(LimiterConfig{})
	for _, ttl := range []time.Duration{-time.Second, MaxConfirmCodeTTL + time.Nanosecond} {
		if _, err := r.CreateConfirmCode(ttl); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ttl %v err = %v，期望 ErrInvalid", ttl, err)
		}
	}
	if _, err := r.CreateConfirmCode(MaxConfirmCodeTTL); err != nil {
		t.Fatalf("上限 ttl 应可用: %v", err)
	}
	for i := 1; i < MaxPendingConfirmCodes; i++ {
		if _, err := r.CreateConfirmCode(time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.CreateConfirmCode(time.Minute); !errors.Is(err, ErrTooManyConfirmCodes) {
		t.Fatalf("超过上限 err = %v", err)
	}
	clk.Advance(time.Minute) // 1 分钟的码过期被清掉，仍有 1 个 10 分钟的码
	if _, err := r.CreateConfirmCode(time.Minute); err != nil {
		t.Fatalf("过期码应被清出名额: %v", err)
	}
}

// ---- 确认码核销 ----

func TestConfirmCodeRedeemSuccessAndReuseRejected(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	c, _ := r.CreateConfirmCode(0)
	tok, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume)
	if err != nil {
		t.Fatalf("正常核销: %v", err)
	}
	if len(tok.Value) != ReauthTokenLen || !validBase64URLToken(tok.Value, ReauthTokenLen) {
		t.Fatalf("授权令牌格式不对: %q", tok.Value)
	}
	if got := tok.ExpiresAt.Sub(time.Unix(0, startNs)); got != DefaultReauthTokenTTL {
		t.Fatalf("令牌默认有效期 = %v，期望 %v", got, DefaultReauthTokenTTL)
	}
	grant, err := r.Consume(tok.Value, devA, actResume)
	if err != nil || grant.Method != ReauthMethodConfirmCode || grant.CredID != "" {
		t.Fatalf("Consume = %+v, %v", grant, err)
	}
	// 重用被拒：同一确认码再核销（含另一设备、另一动作）一律 ErrConfirmCodeInvalid。
	for i, c2 := range []struct{ dev, act, addr string }{
		{devA, actResume, clientAddr}, {devB, actUnlock, otherClient},
	} {
		if _, err := r.RedeemConfirmCode(c.Code, c2.addr, c2.dev, c2.act); !errors.Is(err, ErrConfirmCodeInvalid) {
			t.Fatalf("第 %d 次重用 err = %v，期望 ErrConfirmCodeInvalid", i+1, err)
		}
	}
}

func TestConfirmCodeExpiryBoundary(t *testing.T) {
	r, clk, _ := newReauth(LimiterConfig{})
	c, _ := r.CreateConfirmCode(0)
	early, _ := r.CreateConfirmCode(0)
	clk.Advance(DefaultConfirmCodeTTL - time.Nanosecond)
	if _, err := r.RedeemConfirmCode(early.Code, clientAddr, devA, actResume); err != nil {
		t.Fatalf("到期前一刻应有效: %v", err)
	}
	clk.Advance(time.Nanosecond)
	if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); !errors.Is(err, ErrConfirmCodeInvalid) {
		t.Fatalf("恰在到期时刻应已失效，err = %v", err)
	}
	r.mu.Lock()
	n := len(r.codes)
	r.mu.Unlock()
	if n != 0 {
		t.Fatalf("过期与已核销的码应被清出内存，剩余 %d", n)
	}
}

func TestConfirmCodeNormalizationAndMalformed(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{IPThreshold: 1000, GlobalThreshold: 1000})
	c, _ := r.CreateConfirmCode(0)
	hand := strings.ToLower(c.Code[:4]) + "-" + c.Code[4:]
	if _, err := r.RedeemConfirmCode(" "+hand+" ", clientAddr, devA, actResume); err != nil {
		t.Fatalf("手抄的小写 / 连字符 / 空格写法应被接受: %v", err)
	}
	c2, _ := r.CreateConfirmCode(0)
	for name, bad := range map[string]string{
		"空":      "",
		"过短":     c2.Code[:7],
		"过长":     c2.Code + "0",
		"超长":     strings.Repeat("A", 4096),
		"字符集外":   c2.Code[:7] + "U",
		"换行":     c2.Code[:7] + "\n",
		"NUL":    c2.Code[:7] + "\x00",
		"全角":     c2.Code[:6] + "ＡＢ",
		"完全不同的码": "ZZZZZZZZ",
	} {
		if bad == "ZZZZZZZZ" && c2.Code == bad {
			continue
		}
		if _, err := r.RedeemConfirmCode(bad, clientAddr, devA, actResume); !errors.Is(err, ErrConfirmCodeInvalid) {
			t.Errorf("%s: err = %v，期望 ErrConfirmCodeInvalid", name, err)
		}
	}
	if _, err := r.RedeemConfirmCode(c2.Code, clientAddr, devA, actResume); err != nil {
		t.Fatalf("畸形尝试不应消费真实确认码: %v", err)
	}
}

func TestConfirmCodeFailuresFeedLimiterAndLockoutDoesNotConsume(t *testing.T) {
	r, clk, rec := newReauth(LimiterConfig{Lockout: time.Minute})
	c, _ := r.CreateConfirmCode(MaxConfirmCodeTTL)
	for i := 0; i < DefaultIPThreshold; i++ {
		if _, err := r.RedeemConfirmCode("ZZZZZZZZ", clientAddr, devA, actResume); !errors.Is(err, ErrConfirmCodeInvalid) {
			t.Fatalf("第 %d 次错误确认码 err = %v", i+1, err)
		}
	}
	if evs := rec.get(); len(evs) != 1 || evs[0].Scope != ScopeIP || evs[0].Source != "203.0.113.7" {
		t.Fatalf("应触发一次来源锁定，得到 %+v", evs)
	}
	// 锁定期间：即使是正确的确认码也返回 ErrLocked，且不被消费、不计失败。
	_, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume)
	var le *LockedError
	if !errors.Is(err, ErrLocked) || !errors.As(err, &le) || le.RetryAfter != time.Minute {
		t.Fatalf("锁定期间 err = %v", err)
	}
	// 别的来源不受影响，且确认码仍然有效（证明锁定期间没有被消费）。
	clk.Advance(time.Minute)
	if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); err != nil {
		t.Fatalf("锁定结束后确认码仍应可用: %v", err)
	}
}

func TestConfirmCodeSuccessClearsSourceFailures(t *testing.T) {
	r, _, rec := newReauth(LimiterConfig{})
	for round := 0; round < 3; round++ { // 每轮 4 次失败 + 1 次成功：从不累计到阈值 5
		for i := 0; i < DefaultIPThreshold-1; i++ {
			_, _ = r.RedeemConfirmCode("ZZZZZZZZ", clientAddr, devA, actResume)
		}
		c, _ := r.CreateConfirmCode(0)
		if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); err != nil {
			t.Fatalf("第 %d 轮: %v", round, err)
		}
	}
	if evs := rec.get(); len(evs) != 0 {
		t.Fatalf("成功应清掉来源失败计数，却触发了锁定 %+v", evs)
	}
}

func TestConfirmCodeBadBindingDoesNotTouchCodeOrLimiter(t *testing.T) {
	r, _, rec := newReauth(LimiterConfig{IPThreshold: 2})
	c, _ := r.CreateConfirmCode(0)
	for name, b := range map[string][2]string{
		"设备 ID 非法": {"not-a-device", actResume},
		"动作非高危":    {devA, kernelv1connect.KernelServiceGetStatusProcedure},
		"动作是急停（对所有角色开放）": {devA, kernelv1connect.KernelServiceHaltProcedure},
		"动作未登记": {devA, "/duohelm.kernel.v1.KernelService/Nope"},
		"动作为空":  {devA, ""},
	} {
		for i := 0; i < 5; i++ {
			if _, err := r.RedeemConfirmCode(c.Code, clientAddr, b[0], b[1]); !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s: err = %v，期望 ErrInvalid", name, err)
			}
		}
	}
	if len(rec.get()) != 0 {
		t.Fatal("绑定参数非法不应计入限速")
	}
	if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); err != nil {
		t.Fatalf("绑定参数非法不应消费确认码: %v", err)
	}
}

func TestConfirmCodeTokenCapKeepsCode(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	r.mu.Lock()
	for i := 0; i < MaxPendingReauthTokens; i++ {
		var k [32]byte
		k[0], k[1] = byte(i), byte(i>>8)
		r.tokens[k] = pendingToken{deviceID: devB, action: actUnlock, method: ReauthMethodConfirmCode, expires: time.Unix(0, startNs).Add(time.Hour)}
	}
	r.mu.Unlock()
	c, _ := r.CreateConfirmCode(0)
	if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); !errors.Is(err, ErrTooManyReauthTokens) {
		t.Fatalf("令牌已满 err = %v", err)
	}
	r.mu.Lock()
	r.tokens = map[[32]byte]pendingToken{}
	r.mu.Unlock()
	if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); err != nil {
		t.Fatalf("令牌签发失败不应消费确认码: %v", err)
	}
}

// 与 Auth 共用限速器：配对令牌兑换失败与确认码失败累计在同一个来源桶。
func TestConfirmCodeSharesAuthLimiter(t *testing.T) {
	ae := newAuthEnv(t, AuthOptions{})
	r := NewReauth(ae.clk, ae.a.Limiter())
	if ae.a.Limiter() == nil {
		t.Fatal("Auth.Limiter 不应为 nil")
	}
	for i := 0; i < DefaultIPThreshold-1; i++ {
		if _, err := ae.a.Redeem(context.Background(), strings.Repeat("A", PairTokenLen), clientAddr); !errors.Is(err, ErrPairInvalid) {
			t.Fatalf("配对失败 err = %v", err)
		}
	}
	if _, err := r.RedeemConfirmCode("ZZZZZZZZ", clientAddr, devA, actResume); !errors.Is(err, ErrConfirmCodeInvalid) {
		t.Fatalf("err = %v", err)
	}
	c, _ := r.CreateConfirmCode(0)
	if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); !errors.Is(err, ErrLocked) {
		t.Fatalf("配对失败与确认码失败应合计触发锁定，err = %v", err)
	}
}

// ---- 授权令牌 ----

func issue(t *testing.T, r *Reauth, dev, act string) ReauthToken {
	t.Helper()
	tok, err := r.IssueToken(dev, act, ReauthMethodPasskey, testCredID, 0)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestTokenBoundToActionCannotBeRepurposed(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	tok := issue(t, r, devA, actResume)
	if _, err := r.Consume(tok.Value, devA, actUnlock); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("Resume 令牌用于 UnlockSecrets err = %v，期望 ErrReauthInvalid", err)
	}
	// 挪用失败后令牌作废：真正的动作也不能再用它。
	if _, err := r.Consume(tok.Value, devA, actResume); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("挪用尝试后令牌应已作废，err = %v", err)
	}
	// 每个高危动作的令牌只能用于自己。
	acts := []string{actResume, actUnlock, actPair, kernelv1connect.KernelServiceUnpairGatewayProcedure}
	for _, a := range acts {
		for _, b := range acts {
			tk := issue(t, r, devA, a)
			_, err := r.Consume(tk.Value, devA, b)
			if (a == b) != (err == nil) {
				t.Errorf("令牌绑定 %s 用于 %s: err = %v", a, b, err)
			}
		}
	}
}

func TestTokenBoundToDevice(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	tok := issue(t, r, devA, actResume)
	if _, err := r.Consume(tok.Value, devB, actResume); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("别的设备使用 err = %v", err)
	}
	if _, err := r.Consume(tok.Value, devA, actResume); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("别的设备尝试后令牌应已作废，err = %v", err)
	}
	for _, dev := range []string{"", devA[:31], strings.ToUpper(devA)} {
		tk := issue(t, r, devA, actResume)
		if _, err := r.Consume(tk.Value, dev, actResume); !errors.Is(err, ErrReauthInvalid) {
			t.Fatalf("device_id %q err = %v", dev, err)
		}
	}
}

func TestTokenSingleUseAndGrantContents(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	tok := issue(t, r, devA, actResume)
	grant, err := r.Consume(tok.Value, devA, actResume)
	if err != nil || grant.Method != ReauthMethodPasskey || grant.CredID != testCredID {
		t.Fatalf("Consume = %+v, %v", grant, err)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.Consume(tok.Value, devA, actResume); !errors.Is(err, ErrReauthInvalid) {
			t.Fatalf("第 %d 次重复使用 err = %v", i+2, err)
		}
	}
}

func TestTokenExpiryBoundary(t *testing.T) {
	r, clk, _ := newReauth(LimiterConfig{})
	tok := issue(t, r, devA, actResume)
	late := issue(t, r, devA, actUnlock)
	clk.Advance(DefaultReauthTokenTTL - time.Nanosecond)
	if _, err := r.Consume(tok.Value, devA, actResume); err != nil {
		t.Fatalf("到期前一刻应有效: %v", err)
	}
	clk.Advance(time.Nanosecond)
	if _, err := r.Consume(late.Value, devA, actUnlock); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("恰在到期时刻应已失效，err = %v", err)
	}
	r.mu.Lock()
	n := len(r.tokens)
	r.mu.Unlock()
	if n != 0 {
		t.Fatalf("已用与过期令牌应被清出内存，剩余 %d", n)
	}
}

func TestTokenMissingMalformedUnknown(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	tok := issue(t, r, devA, actResume)
	for name, v := range map[string]string{
		"空":     "",
		"过短":    tok.Value[:42],
		"过长":    tok.Value + "A",
		"换行":    tok.Value[:42] + "\n",
		"字符集外":  tok.Value[:42] + "+",
		"从未签发":  strings.Repeat("A", ReauthTokenLen),
		"确认码冒充": "ZZZZZZZZ",
	} {
		if _, err := r.Consume(v, devA, actResume); !errors.Is(err, ErrReauthInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := r.Consume(tok.Value, devA, actResume); err != nil {
		t.Fatalf("畸形尝试不应影响真实令牌: %v", err)
	}
}

func TestTokenReissueSupersedesAndCap(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	first := issue(t, r, devA, actResume)
	second := issue(t, r, devA, actResume)
	if _, err := r.Consume(first.Value, devA, actResume); !errors.Is(err, ErrReauthInvalid) {
		t.Fatalf("同一设备同一动作再签发后旧令牌应作废，err = %v", err)
	}
	if _, err := r.Consume(second.Value, devA, actResume); err != nil {
		t.Fatalf("新令牌应有效: %v", err)
	}
	keep := issue(t, r, devA, actUnlock)
	_ = issue(t, r, devB, actUnlock) // 不同设备不互相顶替
	if _, err := r.Consume(keep.Value, devA, actUnlock); err != nil {
		t.Fatalf("不同设备的签发不应顶替: %v", err)
	}
}

func TestIssueTokenValidation(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	cases := map[string]struct {
		dev, act string
		m        ReauthMethod
		cred     string
		ttl      time.Duration
	}{
		"设备非法":            {"x", actResume, ReauthMethodPasskey, testCredID, 0},
		"动作非高危":           {devA, kernelv1connect.KernelServiceStartPluginProcedure, ReauthMethodPasskey, testCredID, 0},
		"动作未登记":           {devA, "/x/Y", ReauthMethodPasskey, testCredID, 0},
		"passkey 缺 cred":  {devA, actResume, ReauthMethodPasskey, "", 0},
		"passkey cred 非法": {devA, actResume, ReauthMethodPasskey, "a b", 0},
		"确认码带 cred":       {devA, actResume, ReauthMethodConfirmCode, testCredID, 0},
		"未知方式":            {devA, actResume, "sms", "", 0},
		"ttl 为负":          {devA, actResume, ReauthMethodPasskey, testCredID, -time.Second},
		"ttl 超上限":         {devA, actResume, ReauthMethodPasskey, testCredID, MaxReauthTokenTTL + 1},
	}
	for name, c := range cases {
		if _, err := r.IssueToken(c.dev, c.act, c.m, c.cred, c.ttl); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v，期望 ErrInvalid", name, err)
		}
	}
	if _, err := r.IssueToken(devA, actResume, ReauthMethodConfirmCode, "", MaxReauthTokenTTL); err != nil {
		t.Fatalf("合法签发（上限 ttl）: %v", err)
	}
}

// 同类点：规则表里每个 reauth=true 的方法都能签发令牌，其余方法（含对所有角色开放的急停）都不能。
func TestIssueTokenAcceptsExactlyTheReauthMethods(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	n := 0
	for m, rule := range rules {
		_, err := r.IssueToken(devA, m, ReauthMethodConfirmCode, "", 0)
		if rule.reauth {
			n++
			if err != nil {
				t.Errorf("%s 需要二次验证，签发应成功: %v", m, err)
			}
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s 不需要二次验证，签发应被拒，err = %v", m, err)
		}
	}
	if n == 0 {
		t.Fatal("规则表里没有任何高危方法，测试失效")
	}
}

func TestTokenConcurrentConsumeAtMostOnce(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	tok := issue(t, r, devA, actResume)
	var ok atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := r.Consume(tok.Value, devA, actResume); err == nil {
				ok.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("并发消费成功 %d 次，期望恰好 1 次", ok.Load())
	}
}

func TestConfirmCodeConcurrentRedeemAtMostOnce(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{IPThreshold: 1000, GlobalThreshold: 1000})
	c, _ := r.CreateConfirmCode(0)
	var ok atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := r.RedeemConfirmCode(c.Code, clientAddr, devA, actResume); err == nil {
				ok.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("并发核销成功 %d 次，期望恰好 1 次", ok.Load())
	}
}

// ---- 不泄露 ----

// 所有失败路径的错误、以及令牌 / 确认码值的任何格式化输出与 slog 输出，都不含明文。
func TestSecretsNeverLeakIntoErrorsFormattingOrLogs(t *testing.T) {
	r, clk, _ := newReauth(LimiterConfig{Lockout: time.Minute})
	code, _ := r.CreateConfirmCode(0)
	tok := issue(t, r, devA, actResume)
	const badCode = "BADBAD99"
	badToken := strings.Repeat("Q", ReauthTokenLen)

	var errs []error
	collect := func(err error) { errs = append(errs, err) }
	_, err := r.RedeemConfirmCode(badCode, clientAddr, devA, actResume)
	collect(err)
	_, err = r.RedeemConfirmCode(code.Code[:7], clientAddr, devA, actResume)
	collect(err)
	_, err = r.RedeemConfirmCode(code.Code, clientAddr, "bad-device", actResume)
	collect(err)
	_, err = r.Consume(badToken, devA, actResume)
	collect(err)
	_, err = r.Consume(tok.Value, devA, actUnlock) // 挪用
	collect(err)
	_, err = r.Consume(tok.Value, devA, actResume) // 重用
	collect(err)
	for i := 0; i < DefaultIPThreshold; i++ {
		_, _ = r.RedeemConfirmCode(badCode, clientAddr, devA, actResume)
	}
	_, err = r.RedeemConfirmCode(code.Code, clientAddr, devA, actResume) // 锁定
	collect(err)
	clk.Advance(time.Minute)
	_, err = r.IssueToken(devA, actResume, ReauthMethodPasskey, "", 0)
	collect(err)

	secrets := []string{code.Code, tok.Value, badCode, badToken, strings.ToLower(code.Code)}
	for i, e := range errs {
		if e == nil {
			t.Fatalf("第 %d 条路径应返回错误", i)
		}
		for _, s := range secrets {
			if strings.Contains(e.Error(), s) || strings.Contains(fmt.Sprintf("%+v %#v", e, e), s) {
				t.Errorf("错误 %q 含明文 %q", e.Error(), s)
			}
		}
	}

	var logbuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logbuf, nil))
	log.Info("x", "code", code, "tok", tok, "ptrcode", &code, "ptrtok", &tok)
	log.Info("y", slog.Any("grant", ReauthGrant{Method: ReauthMethodConfirmCode}))
	out := logbuf.String() + fmt.Sprintf("%v|%+v|%#v|%s|%q|%d|%v|%+v", code, code, code, code, code, code, tok, &tok) +
		fmt.Sprintf("%v|%+v|%#v|%s", tok, tok, tok, tok)
	for _, s := range []string{code.Code, tok.Value} {
		if strings.Contains(out, s) {
			t.Errorf("格式化或日志输出含明文 %q: %s", s, out)
		}
	}
	if !strings.Contains(out, redacted) {
		t.Error("格式化输出应显示 [REDACTED]")
	}
}

// 内存里只存哈希：确认码与令牌的明文不作为任何 map 键或字段值保存。
func TestOnlyHashesAreHeldInMemory(t *testing.T) {
	r, _, _ := newReauth(LimiterConfig{})
	code, _ := r.CreateConfirmCode(0)
	tok := issue(t, r, devA, actResume)
	r.mu.Lock()
	defer r.mu.Unlock()
	dump := fmt.Sprintf("%v %#v", r.codes, r.tokens)
	for _, s := range []string{code.Code, tok.Value} {
		if strings.Contains(dump, s) {
			t.Fatalf("内存结构含明文 %q", s)
		}
	}
}
