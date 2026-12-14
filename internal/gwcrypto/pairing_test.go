package gwcrypto

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

const pairingFP = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func mustCode(t *testing.T, fp string) PairingCode {
	t.Helper()
	c, err := GeneratePairingCode(fp)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPairingCodeRoundTrip(t *testing.T) {
	c := mustCode(t, pairingFP)
	text := c.Reveal()

	// 48 个 Base32 字符，每 4 个一组，用 "-" 分隔。
	groups := strings.Split(text, "-")
	if len(groups) != PairingCodeLen/4 || PairingCodeLen != 48 {
		t.Fatalf("分组数 %d，明文 %d 个字符", len(groups), PairingCodeLen)
	}
	for _, g := range groups {
		if len(g) != 4 || strings.Trim(g, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
			t.Fatalf("非法分组 %q", g)
		}
	}

	back, err := ParsePairingCode(text)
	if err != nil {
		t.Fatal(err)
	}
	if back.Reveal() != text {
		t.Error("往返后明文应一致")
	}
	if back.FingerprintPrefixHex() != pairingFP[:20] || c.FingerprintPrefixHex() != pairingFP[:20] {
		t.Errorf("内嵌指纹前缀 = %q，want %q（指纹前 10 字节）", back.FingerprintPrefixHex(), pairingFP[:20])
	}

	// 输入宽容：小写、无分隔符、空格分隔、前后无多余字符。
	for name, in := range map[string]string{
		"小写":    strings.ToLower(text),
		"无分隔符":  strings.ReplaceAll(text, "-", ""),
		"空格分隔":  strings.ReplaceAll(text, "-", " "),
		"混合大小写": text[:20] + strings.ToLower(text[20:]),
	} {
		got, err := ParsePairingCode(in)
		if err != nil || got.Reveal() != text {
			t.Errorf("%s: 应解析成同一个配对码: %v", name, err)
		}
	}
}

func TestPairingCodeLayoutAndEntropy(t *testing.T) {
	// 注入确定的随机源，证明 16 字节（128 bit）秘密来自随机源并全部参与比较。
	src := bytes.NewReader(bytes.Repeat([]byte{0xA5}, 64))
	c, err := generatePairingCode(src, pairingFP)
	if err != nil {
		t.Fatal(err)
	}
	if src.Len() != 64-16 {
		t.Errorf("应恰好读取 16 字节随机数，剩余 %d", src.Len())
	}
	if pairingSecretLen*8 < 128 {
		t.Errorf("熵不足 128 bit: %d", pairingSecretLen*8)
	}

	// 秘密的每一个字节只要有 1 位不同，VerifyPairingCode 就必须拒绝。
	for i := 0; i < pairingSecretLen; i++ {
		other := c
		other.secret[i] ^= 0x01
		if VerifyPairingCode(c, other.Reveal()) {
			t.Fatalf("秘密第 %d 字节不同却通过", i)
		}
	}
	// 内嵌指纹前缀不同同样拒绝。
	other := c
	other.prefix[9] ^= 0x01
	if VerifyPairingCode(c, other.Reveal()) {
		t.Error("指纹前缀不同却通过")
	}

	a, b := mustCode(t, pairingFP), mustCode(t, pairingFP)
	if a.Reveal() == b.Reveal() {
		t.Error("两次生成的配对码不应相同")
	}
}

func TestGeneratePairingCodeFailsClosed(t *testing.T) {
	if _, err := generatePairingCode(&failingReader{}, pairingFP); err == nil {
		t.Error("随机源失败必须返回错误而不是弱配对码")
	}
	if _, err := generatePairingCode(io.LimitReader(bytes.NewReader(make([]byte, 64)), 8), pairingFP); err == nil {
		t.Error("随机数读取不足 16 字节必须报错")
	}
	for name, fp := range map[string]string{"空指纹": "", "短指纹": pairingFP[:20], "非十六进制": strings.Repeat("z", 64)} {
		c, err := GeneratePairingCode(fp)
		if err == nil || c.Reveal() != "" {
			t.Errorf("%s: 必须拒绝", name)
		}
	}
}

type failingReader struct{}

func (*failingReader) Read([]byte) (int, error) { return 0, errors.New("rng broken") }

func TestParsePairingCodeRejects(t *testing.T) {
	good := mustCode(t, pairingFP).Reveal()
	compact := strings.ReplaceAll(good, "-", "")

	// 改动任何一个字符都必须被校验位或版本字节拒绝（单字符替换总会改变 30 字节载荷中的某些位）。
	for i := 0; i < len(compact); i++ {
		repl := byte('A')
		if compact[i] == 'A' {
			repl = 'B'
		}
		mut := compact[:i] + string(repl) + compact[i+1:]
		if _, err := ParsePairingCode(mut); err == nil {
			t.Fatalf("第 %d 个字符被改动后仍解析成功", i)
		}
	}

	bad := map[string]string{
		"空":         "",
		"过短":        compact[:47],
		"过长":        compact + "A",
		"含换行":       compact[:20] + "\n" + compact[20:],
		"含回车":       compact[:20] + "\r" + compact[20:],
		"含制表符":      compact[:20] + "\t" + compact[20:],
		"尾随换行":      good + "\n",
		"含非法字母 1":   compact[:47] + "1",
		"含非法字母 0":   compact[:47] + "0",
		"含等号填充":     compact[:47] + "=",
		"含非 ASCII":  compact[:46] + "é",
		"含全角大写字母":   compact[:47] + "Ａ",
		"超长输入":      strings.Repeat("A", 4096),
		"全 A（校验位错）": strings.Repeat("A", 48),
		"指纹而不是配对码":  pairingFP,
	}
	for name, in := range bad {
		c, err := ParsePairingCode(in)
		if err == nil {
			t.Errorf("%s: 应拒绝", name)
			continue
		}
		if !errors.Is(err, ErrInvalidPairingCode) || c.Reveal() != "" {
			t.Errorf("%s: 错误类型或返回值不对: %v", name, err)
		}
		if in != "" && len(in) >= 8 && strings.Contains(err.Error(), in[:8]) {
			t.Errorf("%s: 错误文本不应回显输入: %v", name, err)
		}
	}
}

func TestParsePairingCodeRejectsUnknownVersion(t *testing.T) {
	c := mustCode(t, pairingFP)
	raw := c.payload()
	raw[0] = 2
	copy(raw[len(raw)-pairingCheckLen:], pairingCheck(raw[:len(raw)-pairingCheckLen])) // 校验位合法，仅版本不认识
	enc := pairingEnc.EncodeToString(raw)
	if _, err := ParsePairingCode(enc); err == nil || !strings.Contains(err.Error(), "版本") {
		t.Errorf("未知版本应被拒绝: %v", err)
	}
}

func TestVerifyPairingCode(t *testing.T) {
	c := mustCode(t, pairingFP)
	other := mustCode(t, pairingFP)

	if !VerifyPairingCode(c, c.Reveal()) {
		t.Error("正确的配对码应通过")
	}
	if !VerifyPairingCode(c, strings.ToLower(strings.ReplaceAll(c.Reveal(), "-", ""))) {
		t.Error("宽容的写法应通过")
	}
	if VerifyPairingCode(c, other.Reveal()) {
		t.Error("另一个配对码不应通过")
	}
	for name, in := range map[string]string{"空": "", "乱码": "not-a-code", "尾随换行": c.Reveal() + "\n"} {
		if VerifyPairingCode(c, in) {
			t.Errorf("%s 不应通过", name)
		}
	}
	// 零值 expected 永远不通过，即使对端提交了“全零秘密”的合法配对码。
	var zero PairingCode
	forged := PairingCode{ok: true}
	copy(forged.prefix[:], c.prefix[:])
	if VerifyPairingCode(zero, forged.Reveal()) || VerifyPairingCode(zero, "") || VerifyPairingCode(zero, c.Reveal()) {
		t.Error("零值 expected 不能通过校验")
	}
	if zero.Reveal() != "" || zero.FingerprintPrefixHex() != "" || zero.MatchesFingerprint(pairingFP) {
		t.Error("零值配对码必须是无效的")
	}
}

func TestPairingCodeMatchesFingerprint(t *testing.T) {
	c := mustCode(t, pairingFP)
	parsed, err := ParsePairingCode(c.Reveal())
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.MatchesFingerprint(pairingFP) || !parsed.MatchesFingerprint(strings.ToUpper(pairingFP)) {
		t.Fatal("完整指纹以内嵌前缀开头时应匹配")
	}
	// 前缀范围内（前 10 字节 = 前 20 个十六进制字符）的任意 1 个字符被篡改都必须不匹配。
	for i := 0; i < 20; i++ {
		if parsed.MatchesFingerprint(flipHex(pairingFP, i)) {
			t.Fatalf("指纹前缀第 %d 位被篡改仍匹配", i)
		}
	}
	// 前缀之外的部分不在配对码里，不参与匹配（由后续的完整指纹校验负责）。
	if !parsed.MatchesFingerprint(flipHex(pairingFP, 40)) {
		t.Error("前缀之外的字符不属于配对码内嵌范围")
	}
	for _, bad := range []string{"", pairingFP[:20], "zz", pairingFP + "0"} {
		if parsed.MatchesFingerprint(bad) {
			t.Errorf("非法指纹 %q 不应匹配", bad)
		}
	}
}
