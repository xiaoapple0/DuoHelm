package pluginipc

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestNewTokenIs256BitAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 50 {
		tok := mustToken(t)
		raw, err := base64.RawURLEncoding.Strict().DecodeString(tok.Reveal())
		if err != nil || len(raw) != 32 {
			t.Fatalf("Token 必须是 32 字节的 Base64URL 无填充编码，得到 %d 字节, err=%v", len(raw), err)
		}
		if seen[tok.Reveal()] {
			t.Fatal("两次生成了相同的 Token")
		}
		seen[tok.Reveal()] = true
	}
}

func TestParseTokenFailsClosed(t *testing.T) {
	good := mustToken(t).Reveal()
	for name, in := range map[string]string{
		"空":        "",
		"过短":       good[:42],
		"过长":       good + "A",
		"含填充":      good[:42] + "=",
		"非 URL 字符": strings.Repeat("+", 43),
		"空白":       " " + good[:42],
		"非规范编码":    good[:42] + "B", // 末位的多余比特不为零时，严格解码必须拒绝（43 字符的最后一位只有 2 个有效比特）
	} {
		t.Run(name, func(t *testing.T) {
			tok, err := ParseToken(in)
			if err == nil {
				t.Fatalf("应拒绝 %q，却得到有效 Token", in)
			}
			if tok.Valid() {
				t.Fatal("出错时不得返回有效 Token")
			}
			if in != "" && strings.Contains(err.Error(), in) {
				t.Fatalf("错误信息泄露了输入: %v", err)
			}
		})
	}
	if tok, err := ParseToken(good); err != nil || tok.Reveal() != good {
		t.Fatalf("合法 Token 应被接受: %v", err)
	}
	var zero Token
	if zero.Valid() || zero.Reveal() != "" {
		t.Fatal("零值 Token 必须无效")
	}
}

// 所有打印路径都不得出现明文，包括 fmt 不会对未导出字段调用方法的情形。
func TestTokenNeverPrintsPlaintext(t *testing.T) {
	tok := mustToken(t)
	secret := tok.Reveal()

	type holder struct {
		tok Token  // 未导出字段
		Tok Token  // 导出字段
		ptr *Token // 指针
	}
	h := holder{tok: tok, Tok: tok, ptr: &tok}
	s := &Session{token: tok}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("x", "token", tok, slog.Any("holder", h))
	jsonOut, err := json.Marshal(map[string]any{"t": tok})
	if err != nil {
		t.Fatal(err)
	}

	outputs := []string{buf.String(), string(jsonOut)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T%v"} {
		for _, v := range []any{tok, &tok, h, &h, s, *s} {
			outputs = append(outputs, fmt.Sprintf(verb, v))
		}
	}
	outputs = append(outputs, fmt.Sprint(tok, h, s), tok.String(), tok.GoString())
	for _, out := range outputs {
		if strings.Contains(out, secret) {
			t.Fatalf("输出泄露了 Token 明文: %q", out)
		}
	}
}
