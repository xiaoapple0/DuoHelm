package gwcrypto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"testing"
)

// verbs 覆盖所有常见格式化动词，其中 %x 与 %v 对 []byte 会输出原始字节。
var verbs = []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T-%v"}

func checkNoLeak(t *testing.T, what, out string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(out, s) {
			t.Errorf("%s 泄露了敏感值（%d 字节的片段）：%q", what, len(s), out)
		}
	}
}

// keySecrets 返回私钥里不可能被占位文本、端口或时间拼出的片段：PEM 正文的多段子串、其 Base64 与十六进制形式。
func keySecrets(t *testing.T, id Identity) []string {
	t.Helper()
	pemText := string(id.Key.Bytes())
	body := strings.Join(strings.Split(strings.TrimSpace(pemText), "\n")[1:4], "")
	return []string{
		pemText, body, body[:24], body[len(body)-24:],
		fmt.Sprintf("%x", id.Key.Bytes()), fmt.Sprintf("%X", id.Key.Bytes()),
		fmt.Sprintf("%v", []byte(id.Key.Bytes()))[:40],
	}
}

func TestPrivateKeyAndIdentityNeverLeakViaFormatting(t *testing.T) {
	id, _ := newIdentity(t, "leak", 0, newClock(epoch))
	secrets := keySecrets(t, id)

	values := map[string]any{
		"Identity":         id,
		"*Identity":        &id,
		"Identity 切片":      []Identity{id},
		"Identity map":     map[string]Identity{"k": id},
		"PrivateKeyPEM":    id.Key,
		"*PrivateKeyPEM":   &id.Key,
		"PrivateKeyPEM 切片": []PrivateKeyPEM{id.Key},
		"含 Key 的匿名结构体":     struct{ Key PrivateKeyPEM }{id.Key},
		"含 Identity 的结构体":  struct{ ID Identity }{id},
	}
	for name, v := range values {
		for _, verb := range verbs {
			checkNoLeak(t, name+" "+verb, fmt.Sprintf(verb, v), secrets...)
		}
		checkNoLeak(t, name+" Sprint", fmt.Sprint(v), secrets...)
		checkNoLeak(t, name+" Sprintln", fmt.Sprintln(v), secrets...)
		checkNoLeak(t, name+" Errorf", fmt.Errorf("失败: %v / %w", v, errors.New("x")).Error(), secrets...)
	}
	if got := id.Key.String(); got != Redacted {
		t.Errorf("String = %q", got)
	}
	if !strings.Contains(fmt.Sprintf("%v", id), id.Fingerprint) {
		t.Error("Identity 的文本应保留（公开的）指纹便于排障")
	}
}

func TestPrivateKeyAndIdentityNeverLeakViaLogAndJSON(t *testing.T) {
	id, _ := newIdentity(t, "leak", 0, newClock(epoch))
	secrets := keySecrets(t, id)

	var text, jsonBuf, std bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("身份", "id", id, "key", id.Key, "keyptr", &id.Key, "all", []any{id, id.Key})
	slog.New(slog.NewJSONHandler(&jsonBuf, nil)).Info("身份", "id", id, "key", id.Key, "grp", slog.Group("g", "k", id.Key))
	log.New(&std, "", 0).Printf("%v %+v %s", id, id, id.Key)
	for name, out := range map[string]string{"slog text": text.String(), "slog json": jsonBuf.String(), "log": std.String()} {
		checkNoLeak(t, name, out, secrets...)
	}
	if !strings.Contains(text.String(), Redacted) || !strings.Contains(jsonBuf.String(), Redacted) {
		t.Errorf("日志里应出现占位文本: %s / %s", text.String(), jsonBuf.String())
	}

	for name, v := range map[string]any{"PrivateKeyPEM": id.Key, "*PrivateKeyPEM": &id.Key, "Identity": id, "含 Key 的 map": map[string]any{"k": id.Key}, "含 Key 的结构体": struct{ K PrivateKeyPEM }{id.Key}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		checkNoLeak(t, "json "+name, string(b), secrets...)
	}
}

func TestPairingCodeNeverLeaks(t *testing.T) {
	c := mustCode(t, pairingFP)
	plain := c.Reveal()
	compact := strings.ReplaceAll(plain, "-", "")
	secrets := []string{plain, compact, compact[:16], compact[16:32], compact[32:], fmt.Sprintf("%x", c.secret), fmt.Sprintf("%v", c.secret)}

	values := map[string]any{
		"PairingCode":      c,
		"*PairingCode":     &c,
		"PairingCode 切片":   []PairingCode{c},
		"PairingCode map":  map[string]PairingCode{"k": c},
		"含 PairingCode 结构": struct{ Code PairingCode }{c},
		"零值":               PairingCode{},
	}
	for name, v := range values {
		for _, verb := range verbs {
			checkNoLeak(t, name+" "+verb, fmt.Sprintf(verb, v), secrets...)
		}
		checkNoLeak(t, name+" Sprint", fmt.Sprint(v), secrets...)
		checkNoLeak(t, name+" Errorf", fmt.Errorf("配对失败: %v", v).Error(), secrets...)
	}
	if c.String() != Redacted || fmt.Sprintf("%s", c) != Redacted || fmt.Sprintf("%#v", c) != Redacted {
		t.Errorf("String / %%s / %%#v 都应是 %s", Redacted)
	}

	var text, jsonBuf, std bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("配对", "code", c, "codeptr", &c, "list", []any{c})
	slog.New(slog.NewJSONHandler(&jsonBuf, nil)).Info("配对", "code", c)
	log.New(&std, "", 0).Printf("%v %+v %s", c, c, &c)
	for name, out := range map[string]string{"slog text": text.String(), "slog json": jsonBuf.String(), "log": std.String()} {
		checkNoLeak(t, name, out, secrets...)
	}
	for name, v := range map[string]any{"值": c, "指针": &c, "map": map[string]any{"c": c}, "结构体": struct{ C PairingCode }{c}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		checkNoLeak(t, "json "+name, string(b), secrets...)
	}

	// 解析与校验的错误文本不回显配对码（包括格式只差一点的输入）。
	near := compact[:47] + "1"
	_, err := ParsePairingCode(near)
	if err == nil {
		t.Fatal("应拒绝")
	}
	checkNoLeak(t, "ParsePairingCode 错误", err.Error(), compact[:16], near)
}
