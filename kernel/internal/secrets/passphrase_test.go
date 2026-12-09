package secrets

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestTrimOneNewline(t *testing.T) {
	tests := []struct{ in, want string }{
		{"pw", "pw"},
		{"pw\n", "pw"},
		{"pw\r\n", "pw"},
		{"pw\n\n", "pw\n"},       // 只去一个
		{"pw\r\n\r\n", "pw\r\n"}, // 只去一个
		{"pw\r", "pw\r"},         // 孤立的 \r 不是换行序列
		{"pw\n\r", "pw\n\r"},
		{" pw ", " pw "}, // 其他空白原样保留
		{"\tpw\t\n", "\tpw\t"},
		{"pw \n", "pw "},
		{"\n", ""},
		{"\r\n", ""},
		{"", ""},
		{"\n\n", "\n"},
		{"中文口令\n", "中文口令"},
	}
	for _, c := range tests {
		if got := string(trimOneNewline([]byte(c.in))); got != c.want {
			t.Errorf("trimOneNewline(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestReadPassphraseFile(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct{ content, want string }{
		{"pw", "pw"},
		{"pw\n", "pw"},
		{"pw\r\n", "pw"},
		{"pw\n\n", "pw\n"},
		{" a b \n", " a b "},
	} {
		e.writePass(c.content)
		got, err := readPassphraseFile(e.passFile)
		if err != nil || string(got) != c.want {
			t.Errorf("读取 %q = %q, %v，期望 %q", c.content, got, err, c.want)
		}
		zero(got)
	}
}

// 空口令（含只有一个换行）报错；超过大小上限或不是普通文件也报错。
func TestReadPassphraseFileRejects(t *testing.T) {
	e := newEnv(t)
	for _, content := range []string{"", "\n", "\r\n"} {
		e.writePass(content)
		got, err := readPassphraseFile(e.passFile)
		if !errors.Is(err, ErrInvalidArgument) || got != nil {
			t.Errorf("空口令 %q: 期望 ErrInvalidArgument，实际 %q, %v", content, got, err)
		}
	}
	e.writePass(strings.Repeat("x", maxPassphraseFileSize+1))
	if _, err := readPassphraseFile(e.passFile); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("超过上限: %v", err)
	}
	e.writePass(strings.Repeat("x", maxPassphraseFileSize))
	if got, err := readPassphraseFile(e.passFile); err != nil || len(got) != maxPassphraseFileSize {
		t.Errorf("恰好上限应通过：%d, %v", len(got), err)
	}
	if _, err := readPassphraseFile(e.dir); err == nil {
		t.Error("目录不应被当作口令文件")
	}
	if _, err := readPassphraseFile(e.passFile + ".missing"); err == nil {
		t.Error("不存在的口令文件应报错")
	}
	if _, err := readPassphraseFile(""); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("空路径: %v", err)
	}
}

// 端到端：口令文件的换行语义决定了到底用哪个口令派生密钥。
func TestPassphraseNewlineSemanticsEndToEnd(t *testing.T) {
	e := newEnv(t)
	e.writePass("pw\n")
	s := e.mustOpen()
	e.mustSet(s, "k", "v")
	_ = s.Close()

	// 同一口令的三种写法都能打开。
	for _, content := range []string{"pw", "pw\n", "pw\r\n"} {
		e.writePass(content)
		s, err := e.open()
		if err != nil {
			t.Errorf("口令文件 %q 应能打开：%v", content, err)
			continue
		}
		_ = s.Close()
	}
	// 不同口令：多一个换行、尾部空格、孤立 \r、大小写。
	for _, content := range []string{"pw\n\n", "pw \n", "pw\r", "PW\n", " pw\n"} {
		e.writePass(content)
		if _, err := e.open(); !errors.Is(err, ErrBadPassphrase) {
			t.Errorf("口令文件 %q 应判为错误口令，实际 %v", content, err)
		}
	}
	// 空口令（含只有换行）在派生密钥之前就报错，不运行 Argon2，也不动文件。
	before := e.readRaw()
	for _, content := range []string{"", "\n", "\r\n"} {
		e.writePass(content)
		e.rec.calls.Store(0)
		if _, err := e.open(); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("空口令 %q: 期望 ErrInvalidArgument，实际 %v", content, err)
		}
		if n := e.rec.calls.Load(); n != 0 {
			t.Errorf("空口令不应运行 Argon2（%d 次）", n)
		}
	}
	if string(e.readRaw()) != string(before) {
		t.Error("空口令改动了文件")
	}
	// 空口令不能用来新建密钥库。
	if err := os.Remove(e.path()); err != nil {
		t.Fatal(err)
	}
	e.writePass("\n")
	if _, err := e.open(); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("空口令新建: %v", err)
	}
	if _, err := os.Lstat(e.path()); err == nil {
		t.Error("空口令不应创建 secrets.enc")
	}
}
