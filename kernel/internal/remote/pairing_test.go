package remote

import (
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newPairings() (*Pairings, *fakeClock) {
	clk := &fakeClock{t: time.Unix(0, startNs).UTC()}
	return NewPairings(clk), clk
}

func TestPairingTokenShapeAndEntropy(t *testing.T) {
	p, _ := newPairings()
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		tk, err := p.Create("phone", RoleReadonly, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(tk.Token) != PairTokenLen || !validBase64URLToken(tk.Token, PairTokenLen) {
			t.Fatalf("令牌 %q 不是 %d 个 base64url 字符", tk.Token, PairTokenLen)
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(tk.Token)
		if err != nil || len(raw) != PairTokenBytes {
			t.Fatalf("令牌应解码为 %d 字节，得到 %d / %v", PairTokenBytes, len(raw), err)
		}
		if seen[tk.Token] {
			t.Fatal("两次签发出相同令牌")
		}
		seen[tk.Token] = true
		if got := tk.ExpiresAt.Sub(time.Unix(0, startNs)); got != DefaultPairTTL {
			t.Fatalf("默认有效期 = %v，期望 %v", got, DefaultPairTTL)
		}
	}
}

func TestPairingSingleUse(t *testing.T) {
	p, _ := newPairings()
	tk, _ := p.Create("phone", RoleOps, 0)
	info, err := p.consume(tk.Token)
	if err != nil || info.Name != "phone" || info.Role != RoleOps {
		t.Fatalf("首次兑换 = %+v, %v", info, err)
	}
	for i := 0; i < 3; i++ {
		if _, err := p.consume(tk.Token); !errors.Is(err, ErrPairInvalid) {
			t.Fatalf("第 %d 次重复兑换 err = %v，期望 ErrPairInvalid", i+2, err)
		}
	}
	if _, err := p.Peek(tk.Token); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("已兑换的令牌 Peek err = %v", err)
	}
}

// 防预览误消费：Peek（GET 确认页走的路径）任意次都不消费令牌。
func TestPairingPeekNeverConsumes(t *testing.T) {
	p, _ := newPairings()
	tk, _ := p.Create("phone", RoleAdmin, 0)
	for i := 0; i < 50; i++ {
		info, err := p.Peek(tk.Token)
		if err != nil || info.Name != "phone" || info.Role != RoleAdmin {
			t.Fatalf("第 %d 次 Peek = %+v, %v", i, info, err)
		}
	}
	if _, err := p.consume(tk.Token); err != nil {
		t.Fatalf("Peek 之后仍应可兑换: %v", err)
	}
}

func TestPairingExpiryBoundary(t *testing.T) {
	p, clk := newPairings()
	tk, _ := p.Create("phone", RoleReadonly, 0)
	clk.Advance(DefaultPairTTL - time.Nanosecond)
	if _, err := p.Peek(tk.Token); err != nil {
		t.Fatalf("到期前一刻应有效: %v", err)
	}
	clk.Advance(time.Nanosecond)
	if _, err := p.Peek(tk.Token); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("恰到期应无效: %v", err)
	}
	if _, err := p.consume(tk.Token); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("过期令牌不可兑换: %v", err)
	}
}

func TestPairingRejectsMalformedTokens(t *testing.T) {
	p, _ := newPairings()
	tk, _ := p.Create("phone", RoleReadonly, 0)
	bad := []string{
		"", "x", tk.Token[:PairTokenLen-1], tk.Token + "A", tk.Token[:10] + "\n" + tk.Token[11:], tk.Token[:42] + "\n",
		tk.Token + "\n", " " + tk.Token[1:], strings.Repeat("A", PairTokenLen), strings.ToLower(tk.Token) + "=", tk.Token[:5] + "+" + tk.Token[6:],
	}
	for _, b := range bad {
		if b == tk.Token {
			continue
		}
		if _, err := p.Peek(b); !errors.Is(err, ErrPairInvalid) {
			t.Errorf("Peek(%q) err = %v，期望 ErrPairInvalid", b, err)
		}
		if _, err := p.consume(b); !errors.Is(err, ErrPairInvalid) {
			t.Errorf("consume(%q) err = %v，期望 ErrPairInvalid", b, err)
		}
	}
	if _, err := p.Peek(tk.Token); err != nil {
		t.Fatalf("错误令牌不应影响有效令牌: %v", err)
	}
}

func TestPairingCreateValidation(t *testing.T) {
	p, _ := newPairings()
	cases := []struct {
		name string
		role Role
		ttl  time.Duration
	}{
		{"", RoleReadonly, 0}, {"x", Role("root"), 0}, {"x", "", 0}, {"x", RoleReadonly, -time.Second},
		{"x", RoleReadonly, MaxPairTTL + time.Nanosecond}, {strings.Repeat("a", MaxNameBytes+1), RoleReadonly, 0}, {"a\nb", RoleReadonly, 0},
	}
	for _, c := range cases {
		if _, err := p.Create(c.name, c.role, c.ttl); !errors.Is(err, ErrInvalid) {
			t.Errorf("Create(%q,%q,%v) err = %v，期望 ErrInvalid", c.name, c.role, c.ttl, err)
		}
	}
	if _, err := p.Create("x", RoleReadonly, MaxPairTTL); err != nil {
		t.Errorf("上限值应允许: %v", err)
	}
}

func TestPairingPendingCapReclaimsExpired(t *testing.T) {
	p, clk := newPairings()
	var first PairTicket
	for i := 0; i < MaxPendingPairings; i++ {
		tk, err := p.Create("d", RoleReadonly, time.Minute)
		if err != nil {
			t.Fatalf("第 %d 个: %v", i, err)
		}
		if i == 0 {
			first = tk
		}
	}
	if _, err := p.Create("d", RoleReadonly, time.Minute); !errors.Is(err, ErrTooManyPairings) {
		t.Fatalf("超出上限 err = %v", err)
	}
	clk.Advance(time.Minute)
	if _, err := p.Create("d", RoleReadonly, time.Minute); err != nil {
		t.Fatalf("过期的应被回收: %v", err)
	}
	if _, err := p.Peek(first.Token); !errors.Is(err, ErrPairInvalid) {
		t.Fatalf("已回收的令牌应无效: %v", err)
	}
}

// 并发兑换同一令牌：恰有一个成功。
func TestPairingConcurrentConsumeExactlyOnce(t *testing.T) {
	p, _ := newPairings()
	tk, _ := p.Create("phone", RoleReadonly, 0)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.consume(tk.Token); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("并发兑换成功 %d 次，期望恰好 1 次", ok.Load())
	}
}
