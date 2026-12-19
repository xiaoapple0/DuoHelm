package update

import "testing"

func TestParseSemVerRejectsNonStrict(t *testing.T) {
	bad := []string{
		"", "dev", "1", "1.2", "1.2.3.4", "v1.2.3", "V1.2.3", " 1.2.3", "1.2.3 ", "1.2.3\n", "01.2.3", "1.02.3", "1.2.03",
		"1.2.3+build", "1.2.3-rc.1+build", "1.2.3-", "1.2.3-rc..1", "1.2.3-01", "1.2.3-rc.01", "1.2.3-rc_1", "-1.2.3",
		"1.2.-3", "1.2.3-rc.", "99999999999999999999.0.0", "１.2.3",
	}
	for _, s := range bad {
		if _, err := ParseSemVer(s); err == nil {
			t.Errorf("ParseSemVer(%q) 应当被拒绝", s)
		}
	}
}

func TestParseSemVerRoundTrip(t *testing.T) {
	for _, s := range []string{"0.0.0", "1.2.3", "10.20.30", "1.0.0-rc.1", "1.0.0-alpha-1.0", "1.0.0-0", "1.0.0-x.7.z.92"} {
		v, err := ParseSemVer(s)
		if err != nil {
			t.Fatalf("ParseSemVer(%q): %v", s, err)
		}
		if v.String() != s {
			t.Errorf("往返不一致：%q → %q", s, v.String())
		}
	}
}

// 优先级链来自 SemVer 2.0.0 规范第 11 条的示例，相邻两项必须严格递增，且比较满足反对称。
func TestSemVerPrecedence(t *testing.T) {
	chain := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0",
		"1.0.1", "1.1.0", "2.0.0", "10.0.0"}
	for i := 0; i+1 < len(chain); i++ {
		a, _ := ParseSemVer(chain[i])
		b, _ := ParseSemVer(chain[i+1])
		if a.Compare(b) != -1 || b.Compare(a) != 1 || a.Compare(a) != 0 {
			t.Errorf("%s 应当严格低于 %s", chain[i], chain[i+1])
		}
	}
	// 数值标识符超出 uint64 时仍按数值比较而不是溢出。
	a, _ := ParseSemVer("1.0.0-99999999999999999999")
	b, _ := ParseSemVer("1.0.0-100000000000000000000")
	if a.Compare(b) != -1 {
		t.Error("超长数字预发布标识符比较错误")
	}
}
