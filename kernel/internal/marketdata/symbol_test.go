package marketdata

import (
	"errors"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestParseSymbolSegments(t *testing.T) {
	testsandbox.New(t)
	// 独立抄写方案的号段表，避免测试与实现共用同一份数据。
	groups := []struct {
		suffix   string
		exchange Exchange
		typ      SecurityType
		prefixes []string
	}{
		{"SH", ExchangeSH, TypeStock, []string{"600", "601", "603", "605", "688", "689"}},
		{"SH", ExchangeSH, TypeETF, []string{"510", "511", "512", "513", "515", "516", "517", "518", "520", "530", "551", "560", "561", "562", "563", "588", "589"}},
		{"SZ", ExchangeSZ, TypeStock, []string{"000", "001", "002", "003", "300", "301", "302"}},
		{"SZ", ExchangeSZ, TypeETF, []string{"159"}},
	}
	total := 0
	for _, g := range groups {
		for _, p := range g.prefixes {
			total++
			for _, code := range []string{p + "000", p + "999"} {
				in := code + "." + g.suffix
				s, err := ParseSymbol(in)
				if err != nil {
					t.Errorf("ParseSymbol(%q)：%v", in, err)
					continue
				}
				if !s.IsValid() || s.String() != in || s.Code() != code || s.Exchange() != g.exchange || s.Type() != g.typ {
					t.Errorf("ParseSymbol(%q) = %q %q %v %v", in, s, s.Code(), s.Exchange(), s.Type())
				}
				built, err := NewSymbol(code, g.exchange)
				if err != nil || built != s {
					t.Errorf("NewSymbol(%q, %v) = %v, %v，期望与 ParseSymbol 相等", code, g.exchange, built, err)
				}
			}
		}
	}
	if got := len(segments[ExchangeSH]) + len(segments[ExchangeSZ]); got != total {
		t.Errorf("号段表有 %d 项，期望 %d", got, total)
	}
}

func TestParseSymbolUnsupported(t *testing.T) {
	testsandbox.New(t)
	cases := []struct {
		in string
		bj bool
	}{
		{"430047.BJ", true},
		{"920002.BJ", true},
		{"600000.BJ", true},
		{"430047.SZ", true},
		{"830799.SH", true},
		{"920002.SH", true},
		{"920002.SZ", true},
		{"900901.SH", false}, // 沪 B
		{"200002.SZ", false}, // 深 B
		{"000001.SH", false}, // 上证指数
		{"399001.SZ", false}, // 深证指数
		{"019547.SH", false}, // 国债
		{"113050.SH", false}, // 可转债
		{"501018.SH", false}, // LOF
		{"161725.SZ", false}, // LOF
		{"508000.SH", false}, // REITs
		{"180101.SZ", false}, // REITs
		{"600000.SZ", false}, // 号段与交易所不匹配
		{"159915.SH", false},
	}
	for _, c := range cases {
		s, err := ParseSymbol(c.in)
		if !errors.Is(err, ErrUnsupportedSecurity) || errors.Is(err, ErrInvalidSymbol) || s != (Symbol{}) {
			t.Errorf("ParseSymbol(%q) = %v, %v，期望 ErrUnsupportedSecurity", c.in, s, err)
			continue
		}
		if got := strings.Contains(err.Error(), "北交所"); got != c.bj {
			t.Errorf("ParseSymbol(%q) 的错误 %q：提到北交所 = %v，期望 %v", c.in, err, got, c.bj)
		}
	}
	if s, err := ParseSymbol("000001.SZ"); err != nil || s.Type() != TypeStock {
		t.Errorf("000001.SZ 是股票，应接受：%v %v", s, err)
	}
}

func TestParseSymbolInvalid(t *testing.T) {
	testsandbox.New(t)
	for _, in := range []string{
		"", ".", "600000", "600000.", ".SH",
		"600000.sh", "600000.Sh", "430047.bj", "600000.HK", "600000.SHX",
		" 600000.SH", "600000.SH ", "600000 .SH", "600000. SH", "600000.SH\n", "\t600000.SH",
		"60000.SH", "6000000.SH", "60000a.SH", "-00000.SH", "+00000.SH",
		"６０００００.SH", "６00000.SH", "600000．SH",
		"sh600000", "sh.600000", "SH600000", "SH.600000", "600000SH", "600000-SH", "600000..SH", "600000.SH.SH",
	} {
		s, err := ParseSymbol(in)
		if !errors.Is(err, ErrInvalidSymbol) || errors.Is(err, ErrUnsupportedSecurity) || s != (Symbol{}) {
			t.Errorf("ParseSymbol(%q) = %v, %v，期望 ErrInvalidSymbol", in, s, err)
		}
	}
	for _, c := range []struct {
		code     string
		exchange Exchange
	}{{"60000", ExchangeSH}, {"６00000", ExchangeSH}, {"600000", 0}, {"600000", 3}} {
		if _, err := NewSymbol(c.code, c.exchange); !errors.Is(err, ErrInvalidSymbol) {
			t.Errorf("NewSymbol(%q, %d) 的错误 = %v，期望 ErrInvalidSymbol", c.code, c.exchange, err)
		}
	}
}

func TestZeroSymbolIsInvalid(t *testing.T) {
	testsandbox.New(t)
	var s Symbol
	if s.IsValid() || s.String() != "" || s.Code() != "" || s.Exchange() != 0 || s.Type() != 0 {
		t.Errorf("零值应无效：%q %v %v", s, s.Exchange(), s.Type())
	}
}
