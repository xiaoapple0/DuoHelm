package marketdata

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidSymbol 表示写法不符合 `600000.SH` 格式。
	ErrInvalidSymbol = errors.New("marketdata: 证券代码格式错误")
	// ErrUnsupportedSecurity 表示格式正确，但不是受支持的沪深股票或 ETF。
	ErrUnsupportedSecurity = errors.New("marketdata: 不支持的证券")
)

// Exchange 是交易所。零值无效。
type Exchange uint8

// 受支持的交易所。
const (
	ExchangeSH Exchange = iota + 1
	ExchangeSZ
)

// String 返回代码后缀 SH 或 SZ；无效值返回空串。
func (e Exchange) String() string {
	switch e {
	case ExchangeSH:
		return "SH"
	case ExchangeSZ:
		return "SZ"
	}
	return ""
}

// SecurityType 是证券品种。零值无效。
type SecurityType uint8

// 受支持的品种。股票含科创板存托凭证。
const (
	TypeStock SecurityType = iota + 1
	TypeETF
)

// String 返回 stock 或 etf；无效值返回空串。
func (t SecurityType) String() string {
	switch t {
	case TypeStock:
		return "stock"
	case TypeETF:
		return "etf"
	}
	return ""
}

// segments 是号段表：按交易所和代码前三位判断品种，不在表里的一律拒绝。
// 交易所启用新号段后在这里追加。本表取自方案 #198，尚未与上交所、深交所公布的代码段文件核对。
var segments = func() map[Exchange]map[string]SecurityType {
	table := map[Exchange]map[string]SecurityType{ExchangeSH: {}, ExchangeSZ: {}}
	add := func(e Exchange, t SecurityType, prefixes string) {
		for _, p := range strings.Fields(prefixes) {
			table[e][p] = t
		}
	}
	add(ExchangeSH, TypeStock, "600 601 603 605 688 689")
	add(ExchangeSH, TypeETF, "510 511 512 513 515 516 517 518 520 530 551 560 561 562 563 588 589")
	add(ExchangeSZ, TypeStock, "000 001 002 003 300 301 302")
	add(ExchangeSZ, TypeETF, "159")
	return table
}()

// Symbol 是沪深股票或 ETF 的统一代码。它是可比较的值类型，只能经 ParseSymbol 或 NewSymbol 得到；
// 零值无效。
type Symbol struct {
	code     string
	exchange Exchange
	typ      SecurityType
}

// ParseSymbol 严格解析 `600000.SH` 形式的代码：恰好 6 位 ASCII 数字、一个点、大写交易所后缀。
// 小写、空白、全角字符和 sh600000、sh.600000 等写法都返回 ErrInvalidSymbol，不自动纠正。
// 北交所（.BJ）等格式正确但不支持的证券返回 ErrUnsupportedSecurity。
func ParseSymbol(s string) (Symbol, error) {
	code, suffix, found := strings.Cut(s, ".")
	if !found || !isCode(code) {
		return Symbol{}, fmt.Errorf("%w：%q 应形如 600000.SH", ErrInvalidSymbol, s)
	}
	switch suffix {
	case "SH":
		return NewSymbol(code, ExchangeSH)
	case "SZ":
		return NewSymbol(code, ExchangeSZ)
	case "BJ":
		return Symbol{}, fmt.Errorf("%w：%q，不支持北交所", ErrUnsupportedSecurity, s)
	}
	return Symbol{}, fmt.Errorf("%w：%q 的交易所后缀应是大写 SH 或 SZ", ErrInvalidSymbol, s)
}

// NewSymbol 由 6 位代码和交易所构造 Symbol，判断口径与 ParseSymbol 相同。
func NewSymbol(code string, exchange Exchange) (Symbol, error) {
	if !isCode(code) {
		return Symbol{}, fmt.Errorf("%w：代码 %q 应是 6 位数字", ErrInvalidSymbol, code)
	}
	if exchange.String() == "" {
		return Symbol{}, fmt.Errorf("%w：未知的交易所 %d", ErrInvalidSymbol, exchange)
	}
	if typ, ok := segments[exchange][code[:3]]; ok {
		return Symbol{code: code, exchange: exchange, typ: typ}, nil
	}
	if code[0] == '4' || code[0] == '8' || strings.HasPrefix(code, "920") {
		return Symbol{}, fmt.Errorf("%w：%s.%s，不支持北交所", ErrUnsupportedSecurity, code, exchange)
	}
	return Symbol{}, fmt.Errorf("%w：%s.%s 不是沪深股票或 ETF", ErrUnsupportedSecurity, code, exchange)
}

// isCode 报告 s 是否恰好是 6 个 ASCII 数字。按字节判断，全角数字等多字节字符不会通过。
func isCode(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// IsValid 报告 s 是否由构造函数得到（零值无效）。
func (s Symbol) IsValid() bool { return s.typ != 0 }

// Code 返回 6 位代码。
func (s Symbol) Code() string { return s.code }

// Exchange 返回交易所。
func (s Symbol) Exchange() Exchange { return s.exchange }

// Type 返回品种。
func (s Symbol) Type() SecurityType { return s.typ }

// String 返回 `600000.SH` 形式；零值返回空串。
func (s Symbol) String() string {
	if !s.IsValid() {
		return ""
	}
	return s.code + "." + s.exchange.String()
}
