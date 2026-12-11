package apistate

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var goodToken = strings.Repeat("ab", 32)

func good() State {
	return State{Addr: "127.0.0.1:43210", Token: goodToken, PID: 4242, Epoch: 123456789}
}

func TestWriteReadRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "state") // 目录不存在时要自动创建
	if err := Write(dir, good()); err != nil {
		t.Fatal(err)
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != good() {
		t.Fatalf("读回 %+v，想要 %+v", got, good())
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(Path(dir))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("状态文件权限 %v，要求 0600", fi.Mode().Perm())
		}
	}
	// 原子写入不得留下临时文件
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 {
		t.Fatalf("目录里应只有 %s，实际 %v", FileName, ents)
	}
}

func TestReadMissingIsNotExist(t *testing.T) {
	_, err := Read(t.TempDir())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("缺失文件应满足 ErrNotExist，实际 %v", err)
	}
}

// 读取或校验失败必须是错误，且不得与“文件不存在”混淆（调用方据此决定会不会再拉起一个内核）。
func TestReadRejectsBadContent(t *testing.T) {
	valid := `{"addr":"127.0.0.1:43210","token":"` + goodToken + `","pid":4242,"epoch":123456789}`
	cases := map[string]string{
		"空文件":             ``,
		"非 JSON":          `not json`,
		"被截断":             valid[:len(valid)/2],
		"缺 addr":          `{"token":"` + goodToken + `","pid":4242,"epoch":1}`,
		"未知字段":            strings.Replace(valid, `"pid"`, `"extra":1,"pid"`, 1),
		"JSON 之后有多余":      valid + `{}`,
		"JSON 之后有多余的 }":   valid + `}`,
		"JSON 之后有多余的 ]":   valid + `]`,
		"端口带加号":           strings.Replace(valid, "43210", "+43210", 1),
		"端口带前导零":          strings.Replace(valid, "43210", "043210", 1),
		"非回环地址":           strings.Replace(valid, "127.0.0.1", "10.0.0.5", 1),
		"主机名而非 IP":        strings.Replace(valid, "127.0.0.1", "localhost", 1),
		"IPv6 回环":         strings.Replace(valid, "127.0.0.1:43210", "[::1]:43210", 1),
		"端口为 0":           strings.Replace(valid, "43210", "0", 1),
		"端口超限":            strings.Replace(valid, "43210", "70000", 1),
		"token 太短":        strings.Replace(valid, goodToken, "abcd", 1),
		"token 非十六进制":     strings.Replace(valid, goodToken, strings.Repeat("zz", 32), 1),
		"pid 为 0":         strings.Replace(valid, `"pid":4242`, `"pid":0`, 1),
		"epoch 为 0":       strings.Replace(valid, `"epoch":123456789`, `"epoch":0`, 1),
		"epoch 超过 2^53-1": strings.Replace(valid, `"epoch":123456789`, `"epoch":9007199254740993`, 1),
		"epoch 为负":        strings.Replace(valid, `"epoch":123456789`, `"epoch":-5`, 1),
		"null":            `null`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(Path(dir), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Read(dir)
			if err == nil {
				t.Fatal("应当报错")
			}
			if errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("损坏的文件不得被当作不存在: %v", err)
			}
		})
	}
}

func TestWriteRejectsInvalidState(t *testing.T) {
	s := good()
	s.Addr = "0.0.0.0:80"
	dir := t.TempDir()
	if err := Write(dir, s); err == nil {
		t.Fatal("非回环地址不得写入")
	}
	if _, err := os.Stat(Path(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("校验失败不得留下状态文件: %v", err)
	}
}

func TestRemoveIfOwned(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, good()); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIfOwned(dir, good().Epoch+1); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); err != nil {
		t.Fatalf("别的实例的清理不得删掉新实例的状态文件: %v", err)
	}
	if err := RemoveIfOwned(dir, good().Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("自己的状态文件应被删除: %v", err)
	}
	if err := RemoveIfOwned(dir, good().Epoch); err != nil {
		t.Fatalf("文件已不存在不算错误: %v", err)
	}
}
