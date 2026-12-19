package update

import (
	"errors"
	"testing"
	"time"
)

func TestOpenRejectsExpiredManifest(t *testing.T) {
	m, sig := signed(t, validManifest()) // expires_at = 2027-02-01T00:00:00Z
	expires := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		now     time.Time
		expired bool
	}{
		{"有效期内", expires.Add(-time.Hour), false},
		{"恰在 expires_at 时刻", expires, false},
		{"晚于 expires_at 一纳秒", expires.Add(time.Nanosecond), true},
		{"晚于 expires_at 一年", expires.AddDate(1, 0, 0), true},
	}
	for _, c := range cases {
		_, err := newVerifier(t, c.now, "release").Open(m, sig)
		if c.expired != errors.Is(err, ErrManifestExpired) || (!c.expired && err != nil) {
			t.Errorf("%s：expired=%v，实际 err=%v", c.name, c.expired, err)
		}
	}
	// 过期判定在验签之后：被篡改的过期清单报验签失败，而不是泄露“已过期”。
	tampered := append([]byte(nil), m...)
	tampered[len(tampered)-2] ^= 1
	if _, err := newVerifier(t, expires.AddDate(1, 0, 0), "release").Open(tampered, sig); !errors.Is(err, ErrBadSignature) {
		t.Errorf("篡改且过期的清单应先报 ErrBadSignature，实际 %v", err)
	}
}

func TestVerifierDefaultsToSystemClock(t *testing.T) {
	// 2027-01-01 .. 2027-02-01 的清单在真实时钟（2026-12-19 起）下尚未过期，但 expires_at 取得足够远的清单必然通过；
	// 这里只验证 Now 为空时不 panic 且使用真实时钟：一份早已过期的清单必须被拒绝。
	raw := mutateManifest(t, func(m map[string]any) {
		m["published_at"] = "2001-01-01T00:00:00Z"
		m["expires_at"] = "2001-02-01T00:00:00Z"
	})
	m, sig := signed(t, raw)
	v := newVerifier(t, testNow, "release")
	v.Now = nil
	if _, err := v.Open(m, sig); !errors.Is(err, ErrManifestExpired) {
		t.Fatalf("真实时钟下 2001 年的清单应已过期，实际 %v", err)
	}
}

func TestCheckUpgradeRules(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m, sig := signed(t, validManifest()) // version 1.2.0, min_from_version 1.0.0
	cases := []struct {
		current string
		want    error
	}{
		{"1.0.0", nil},
		{"1.1.9", nil},
		{"1.2.0-rc.1", nil}, // 预发布低于同号正式版，可升级
		{"1.2.0", ErrUpToDate},
		{"1.2.1", ErrDowngrade},
		{"2.0.0", ErrDowngrade},
		{"1.3.0-rc.1", ErrDowngrade},
		{"0.9.9", ErrBelowMinFrom},
		{"1.0.0-rc.1", ErrBelowMinFrom},
		{"dev", ErrDevVersion},
		{"", ErrInvalidVersion},
		{"v1.1.0", ErrInvalidVersion},
		{"1.1", ErrInvalidVersion},
		{"DEV", ErrInvalidVersion},
		{" dev", ErrInvalidVersion},
		{"1.1.0+build", ErrInvalidVersion},
	}
	for _, c := range cases {
		got, err := v.Check(m, sig, c.current)
		if c.want == nil {
			if err != nil || got == nil || got.Version.String() != "1.2.0" {
				t.Errorf("当前 %q：期望可更新，实际 %v", c.current, err)
			}
			continue
		}
		if !errors.Is(err, c.want) || got != nil {
			t.Errorf("当前 %q：期望 %v，实际 %v", c.current, c.want, err)
		}
	}
}

// dev 构建在读取清单之前就拒绝：即使清单与签名全是垃圾也报 ErrDevVersion，且不会因为清单合法而放行。
func TestCheckRejectsDevVersionBeforeAnything(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	if _, err := v.Check([]byte("garbage"), []byte("garbage"), DevVersion); !errors.Is(err, ErrDevVersion) {
		t.Errorf("垃圾输入 + dev 应 ErrDevVersion，实际 %v", err)
	}
	m, sig := signed(t, validManifest())
	if _, err := v.Check(m, sig, DevVersion); !errors.Is(err, ErrDevVersion) {
		t.Errorf("合法清单 + dev 应 ErrDevVersion，实际 %v", err)
	}
	parsed, err := v.Open(m, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := parsed.CheckUpgrade(DevVersion); !errors.Is(err, ErrDevVersion) {
		t.Errorf("CheckUpgrade(dev) 应 ErrDevVersion，实际 %v", err)
	}
}

// Check 的顺序：验签先于版本判定；篡改清单即使版本合适也报验签失败。
func TestCheckVerifiesBeforeVersionDecision(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m, sig := signed(t, validManifest())
	tampered := append([]byte(nil), m...)
	tampered[10] ^= 1
	if _, err := v.Check(tampered, sig, "1.1.0"); !errors.Is(err, ErrBadSignature) {
		t.Errorf("篡改清单应 ErrBadSignature，实际 %v", err)
	}
	if _, err := v.Check(m, signWith(t, "release", "ghost", m), "1.1.0"); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("未知 key_id 应 ErrUnknownKey，实际 %v", err)
	}
}

func TestNilVerifierFailsClosed(t *testing.T) {
	m, sig := signed(t, validManifest())
	if _, err := (&Verifier{}).Open(m, sig); err == nil {
		t.Error("没有信任集的 Verifier 必须拒绝")
	}
	var nilV *Verifier
	if _, err := nilV.Check(m, sig, "1.0.0"); err == nil {
		t.Error("nil Verifier 必须拒绝")
	}
}
