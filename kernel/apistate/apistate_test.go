package apistate

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func newDir(t *testing.T) string {
	t.Helper()
	testsandbox.New(t)
	return privateDir(t, t.TempDir())
}

// tokenOf 生成确定性的合法 token（32 字节，按 seed 填充）。
func tokenOf(seed byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{seed}, TokenBytes))
}

func goodState() State {
	return State{Addr: "127.0.0.1:43210", Token: tokenOf(7), PID: 4242, StartedAtNs: 1_700_000_000_000_000_000}
}

func writeRaw(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(Path(dir), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// docJSON 按字段构造文件内容，便于逐项破坏。
func docJSON(version, addr, token, pid, started string) string {
	return fmt.Sprintf(`{"version":%s,"addr":%s,"token":%s,"pid":%s,"started_at_ns":%s}`, version, addr, token, pid, started)
}

func TestWriteReadRoundTrip(t *testing.T) {
	dir := newDir(t)
	want := goodState()
	if err := Write(dir, want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got != want {
		t.Fatalf("Read = %+v，期望 %+v", got.Redacted(), want.Redacted())
	}
	// 文件格式固定：字段名与取值逐字核对（不经本包的解析器）。
	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 5 || m["version"] != float64(1) || m["addr"] != want.Addr || m["token"] != want.Token ||
		m["pid"] != float64(want.PID) || m["started_at_ns"] != float64(want.StartedAtNs) {
		t.Fatalf("状态文件内容与固定格式不符: %s", raw)
	}
	if filepath.Base(Path(dir)) != "api.json" {
		t.Fatalf("文件名 = %s", Path(dir))
	}
}

func TestWriteReplacesAndLeavesNoTempFiles(t *testing.T) {
	dir := newDir(t)
	first, second := goodState(), goodState()
	second.Token = tokenOf(9)
	second.PID = 99
	if err := Write(dir, first); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, second); err != nil {
		t.Fatal(err)
	}
	got, err := Read(dir)
	if err != nil || got != second {
		t.Fatalf("Read = %+v, %v，期望第二次写入的内容", got.Redacted(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != FileName {
		t.Fatalf("数据目录里应该只有 api.json，实际 %v", entries)
	}
}

func TestWriteRejectsInvalidStateWithoutTouchingFile(t *testing.T) {
	dir := newDir(t)
	good := goodState()
	if err := Write(dir, good); err != nil {
		t.Fatal(err)
	}
	bad := good
	bad.Addr = "10.0.0.1:80"
	if err := Write(dir, bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Write 非回环地址 err = %v，期望 ErrInvalid", err)
	}
	if got, err := Read(dir); err != nil || got != good {
		t.Fatalf("非法写入不应改动原文件: %+v, %v", got.Redacted(), err)
	}
	for _, sep := range []string{"\n", "\r\n", "\r"} {
		nl := good
		nl.Token = good.Token + sep
		if err := Write(dir, nl); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Write 带换行 token %q err = %v，期望 ErrInvalid", sep, err)
		}
		nl.Token = good.Token[:20] + sep + good.Token[20:]
		if err := Write(dir, nl); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Write 中间嵌入换行 %q err = %v，期望 ErrInvalid", sep, err)
		}
	}
	if err := Write("", good); err == nil {
		t.Fatal("空数据目录必须报错")
	}
	if err := Write(filepath.Join(dir, "missing"), good); err == nil {
		t.Fatal("数据目录不存在必须报错")
	}
}

func TestWriteFailureKeepsOldFileAndRemovesTemp(t *testing.T) {
	dir := newDir(t)
	// api.json 是一个目录：重命名必然失败。
	if err := os.Mkdir(Path(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, goodState()); err == nil {
		t.Fatal("重命名失败必须返回错误")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != FileName {
		t.Fatalf("失败后不应遗留临时文件: %v", entries)
	}
}

func TestReadNotRunning(t *testing.T) {
	dir := newDir(t)
	_, err := Read(dir)
	if !errors.Is(err, ErrNotRunning) || errors.Is(err, ErrInvalid) {
		t.Fatalf("文件不存在 err = %v，期望且仅为 ErrNotRunning", err)
	}
	// 数据目录本身不存在同样是“未运行”，不是“无效”。
	if _, err := Read(filepath.Join(dir, "nope")); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("数据目录不存在 err = %v，期望 ErrNotRunning", err)
	}
}

func TestReadFailClosed(t *testing.T) {
	tok := `"` + tokenOf(1) + `"`
	addr := `"127.0.0.1:5000"`
	cases := map[string]string{
		"空文件":            ``,
		"不是 JSON":        `not json`,
		"JSON 数组":        `[]`,
		"版本 0":           docJSON("0", addr, tok, "1", "1"),
		"版本 2":           docJSON("2", addr, tok, "1", "1"),
		"版本是字符串":         docJSON(`"1"`, addr, tok, "1", "1"),
		"缺 version":      `{"addr":` + addr + `,"token":` + tok + `,"pid":1,"started_at_ns":1}`,
		"缺 addr":         `{"version":1,"token":` + tok + `,"pid":1,"started_at_ns":1}`,
		"缺 token":        `{"version":1,"addr":` + addr + `,"pid":1,"started_at_ns":1}`,
		"缺 pid":          `{"version":1,"addr":` + addr + `,"token":` + tok + `,"started_at_ns":1}`,
		"缺 started":      `{"version":1,"addr":` + addr + `,"token":` + tok + `,"pid":1}`,
		"字段为 null":       docJSON("1", addr, "null", "1", "1"),
		"多余字段":           `{"version":1,"addr":` + addr + `,"token":` + tok + `,"pid":1,"started_at_ns":1,"extra":1}`,
		"重复键":            `{"version":1,"addr":"10.0.0.1:1","addr":` + addr + `,"token":` + tok + `,"pid":1,"started_at_ns":1}`,
		"键名大小写不符":        `{"version":1,"Addr":` + addr + `,"token":` + tok + `,"pid":1,"started_at_ns":1}`,
		"对象之后有多余内容":      docJSON("1", addr, tok, "1", "1") + ` {}`,
		"对象未结束":          `{"version":1`,
		"非回环 IPv4":       docJSON("1", `"192.168.1.10:5000"`, tok, "1", "1"),
		"通配地址":           docJSON("1", `"0.0.0.0:5000"`, tok, "1", "1"),
		"主机名 localhost":  docJSON("1", `"localhost:5000"`, tok, "1", "1"),
		"缺端口":            docJSON("1", `"127.0.0.1"`, tok, "1", "1"),
		"端口 0":           docJSON("1", `"127.0.0.1:0"`, tok, "1", "1"),
		"端口越界":           docJSON("1", `"127.0.0.1:65536"`, tok, "1", "1"),
		"IPv4 映射回环":      docJSON("1", `"[::ffff:127.0.0.1]:5000"`, tok, "1", "1"),
		"IPv6 zone":      docJSON("1", `"[::1%eth0]:5000"`, tok, "1", "1"),
		"非规范 IPv6 写法":    docJSON("1", `"[0:0:0:0:0:0:0:1]:5000"`, tok, "1", "1"),
		"非回环 IPv6":       docJSON("1", `"[2001:db8::1]:5000"`, tok, "1", "1"),
		"地址空串":           docJSON("1", `""`, tok, "1", "1"),
		"token 空串":       docJSON("1", addr, `""`, "1", "1"),
		"token 太短":       docJSON("1", addr, `"abc"`, "1", "1"),
		"token 带填充":      docJSON("1", addr, `"`+base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+`"`, "1", "1"),
		"token 非法字符":     docJSON("1", addr, `"`+strings.Repeat("+", 43)+`"`, "1", "1"),
		"token 末尾带 LF":   docJSON("1", addr, `"`+tokenOf(1)+`\n"`, "1", "1"),
		"token 末尾带 CRLF": docJSON("1", addr, `"`+tokenOf(1)+`\r\n"`, "1", "1"),
		"token 中间嵌入 LF":  docJSON("1", addr, `"`+tokenOf(1)[:20]+`\n`+tokenOf(1)[20:]+`"`, "1", "1"),
		"token 中间嵌入 CR":  docJSON("1", addr, `"`+tokenOf(1)[:20]+`\r`+tokenOf(1)[20:]+`"`, "1", "1"),
		"pid 0":          docJSON("1", addr, tok, "0", "1"),
		"pid 负数":         docJSON("1", addr, tok, "-5", "1"),
		"pid 是小数":        docJSON("1", addr, tok, "1.5", "1"),
		"started 0":      docJSON("1", addr, tok, "1", "0"),
		"started 是字符串":   docJSON("1", addr, tok, "1", `"1"`),
		"超过大小上限":         docJSON("1", addr, `"`+strings.Repeat("A", maxFileBytes)+`"`, "1", "1"),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := newDir(t)
			writeRaw(t, dir, content)
			_, err := Read(dir)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v，期望 ErrInvalid（Fail-Closed）", err)
			}
			if errors.Is(err, ErrNotRunning) {
				t.Fatalf("无效文件不得同时判为未运行: %v", err)
			}
			if strings.Contains(err.Error(), tokenOf(1)) {
				t.Fatalf("错误信息泄露 token: %v", err)
			}
			if strings.HasPrefix(name, "缺 ") && !strings.Contains(err.Error(), "缺少字段") {
				t.Fatalf("缺字段应报“缺少字段”而不是别的原因: %v", err)
			}
		})
	}
}

func TestReadAcceptsIPv6Loopback(t *testing.T) {
	dir := newDir(t)
	s := goodState()
	s.Addr = "[::1]:5000"
	if err := Write(dir, s); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(dir); err != nil || got != s {
		t.Fatalf("Read = %+v, %v", got.Redacted(), err)
	}
}

func TestReadRejectsDirectory(t *testing.T) {
	dir := newDir(t)
	if err := os.Mkdir(Path(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("api.json 是目录 err = %v，期望 ErrInvalid", err)
	}
}

func TestReadRejectsSymlink(t *testing.T) {
	dir := newDir(t)
	target := filepath.Join(dir, "real.json")
	writeRaw(t, dir, "")
	if err := os.Rename(Path(dir), target); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(docJSON("1", `"127.0.0.1:5000"`, `"`+tokenOf(1)+`"`, "1", "1")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, Path(dir)); err != nil {
		t.Skipf("当前环境不能创建符号链接（常见于未开启开发者模式的 Windows）: %v", err)
	}
	if _, err := Read(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("符号链接 err = %v，期望 ErrInvalid", err)
	}
	// 悬空符号链接是“存在但不可信”，不能被当作“未运行”。
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); !errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotRunning) {
		t.Fatalf("悬空符号链接 err = %v，期望 ErrInvalid 而非 ErrNotRunning", err)
	}
}

func TestRemoveOnlyOwnFile(t *testing.T) {
	t.Run("内容仍是自己的则删除", func(t *testing.T) {
		dir := newDir(t)
		s := goodState()
		if err := Write(dir, s); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir, s); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(dir); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("删除后 Read err = %v，期望 ErrNotRunning", err)
		}
	})
	t.Run("已被新实例覆盖则保留", func(t *testing.T) {
		dir := newDir(t)
		old, fresh := goodState(), goodState()
		fresh.Token = tokenOf(8)
		if err := Write(dir, fresh); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir, old); err != nil {
			t.Fatal(err)
		}
		if got, err := Read(dir); err != nil || got != fresh {
			t.Fatalf("新实例的文件被误删或改动: %+v, %v", got.Redacted(), err)
		}
	})
	t.Run("文件不存在不是错误", func(t *testing.T) {
		if err := Remove(newDir(t), goodState()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("内容无法解析则报错且保留", func(t *testing.T) {
		dir := newDir(t)
		writeRaw(t, dir, "garbage")
		if err := Remove(dir, goodState()); !errors.Is(err, ErrInvalid) {
			t.Fatalf("err = %v，期望 ErrInvalid", err)
		}
		if _, err := os.Stat(Path(dir)); err != nil {
			t.Fatalf("无法确认归属的文件不应被删除: %v", err)
		}
	})
	t.Run("空 token 的 expect 不会匹配任何文件", func(t *testing.T) {
		dir := newDir(t)
		if err := Write(dir, goodState()); err != nil {
			t.Fatal(err)
		}
		if err := Remove(dir, State{}); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(dir); err != nil {
			t.Fatalf("空 expect 不应删除文件: %v", err)
		}
	})
}

// Token 不得经任何格式化路径泄露：fmt 全部动词、slog（文本与 JSON）、json.Marshal、指针与嵌套结构。
func TestStateNeverPrintsToken(t *testing.T) {
	s := goodState()
	tok := s.Token
	check := func(name, out string) {
		t.Helper()
		if strings.Contains(out, tok) {
			t.Errorf("%s 输出泄露了 token: %s", name, out)
		}
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d", "%T"} {
		check(verb, fmt.Sprintf(verb, s))
		check(verb+" 指针", fmt.Sprintf(verb, &s))
		check(verb+" 嵌套", fmt.Sprintf(verb, struct{ S State }{s}))
		check(verb+" 切片", fmt.Sprintf(verb, []State{s}))
	}
	check("String", s.String())
	check("Redacted", s.Redacted().String())
	if !strings.Contains(s.String(), RedactedToken) {
		t.Errorf("String 应该包含占位 %s: %s", RedactedToken, s.String())
	}
	if s.Redacted().Token != RedactedToken || s.Redacted().Addr != s.Addr {
		t.Errorf("Redacted = %+v", s.Redacted())
	}
	js, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	check("json.Marshal", string(js))
	for name, mk := range map[string]func(*bytes.Buffer) *slog.Logger{
		"slog 文本":   func(b *bytes.Buffer) *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) },
		"slog JSON": func(b *bytes.Buffer) *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) },
	} {
		var buf bytes.Buffer
		mk(&buf).Info("state", "state", s, slog.Any("ptr", &s))
		check(name, buf.String())
		if !strings.Contains(buf.String(), RedactedToken) {
			t.Errorf("%s 应输出占位符: %s", name, buf.String())
		}
	}
}

// 校验错误信息不得带 token（包括非法 token 本身）。
func TestValidateErrorsDoNotEchoToken(t *testing.T) {
	s := goodState()
	s.Token = "secret-token-value!"
	err := s.Validate()
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), s.Token) {
		t.Fatalf("错误信息回显了 token: %v", err)
	}
}
