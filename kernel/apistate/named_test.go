package apistate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testGatewayName = "gateway-api.json"

func TestValidateFileName(t *testing.T) {
	for _, ok := range []string{"api.json", "gateway-api.json", "a.json"} {
		if err := ValidateFileName(ok); err != nil {
			t.Errorf("ValidateFileName(%q) = %v，期望通过", ok, err)
		}
	}
	for _, bad := range []string{
		"", ".", "..", "x", "x.txt", "x.JSON.bak", "../x.json", "a/b.json", `a\b.json`, "/abs.json", "x\x00.json", `C:x.json`, `C:\x.json`, "dir/",
		// 冒号在三平台一律拒绝：Windows 盘符前缀 C:x.json 在 Unix 上 filepath.VolumeName 看不出来，NTFS 备用数据流 x.json:s.json 在 Windows 上也不会被 VolumeName 拦下。
		"x:y.json", "x.json:stream.json", "gateway-api.json:Zone.Identifier.json",
		// 没有文件名主体：Unix 上是隐藏文件，与 ".json" 后缀约束的本意不符。
		".json",
	} {
		if err := ValidateFileName(bad); err == nil {
			t.Errorf("ValidateFileName(%q) 期望失败", bad)
		}
	}
}

// 自定义文件名与默认的 api.json 互不干扰：各写各的、各读各的、各删各的。
func TestNamedFileIsIndependentOfDefault(t *testing.T) {
	dir := newDir(t)
	kernel, gw := goodState(), goodState()
	gw.Token, gw.Addr = tokenOf(9), "127.0.0.1:50000"
	if err := Write(dir, kernel); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(dir, testGatewayName, gw); err != nil {
		t.Fatal(err)
	}
	gotGW, err := ReadFile(dir, testGatewayName)
	if err != nil || gotGW != gw {
		t.Fatalf("ReadFile = %+v, %v", gotGW, err)
	}
	gotK, err := Read(dir)
	if err != nil || gotK != kernel {
		t.Fatalf("Read = %+v, %v", gotK, err)
	}
	if err := RemoveFile(dir, testGatewayName, gw); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(dir, testGatewayName); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("删除后 err = %v，期望 ErrNotRunning", err)
	}
	if _, err := Read(dir); err != nil {
		t.Fatalf("api.json 不应被波及: %v", err)
	}
}

func TestNamedWriteLeavesNoTempFilesAndReplaces(t *testing.T) {
	dir := newDir(t)
	for _, seed := range []byte{1, 2} {
		s := goodState()
		s.Token = tokenOf(seed)
		if err := WriteFile(dir, testGatewayName, s); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != testGatewayName {
		t.Fatalf("目录内容 = %v，期望只有 %s", entries, testGatewayName)
	}
	got, err := ReadFile(dir, testGatewayName)
	if err != nil || got.Token != tokenOf(2) {
		t.Fatalf("ReadFile = %+v, %v，期望读到第二次写入", got, err)
	}
}

// 不合法的文件名在写、读、删三条路径上都 fail-closed，且不会在数据目录之外创建任何东西。
func TestNamedFileRejectsBadNameEverywhere(t *testing.T) {
	dir := newDir(t)
	for _, bad := range []string{"", "x.txt", "../escape.json", "sub/x.json"} {
		if err := WriteFile(dir, bad, goodState()); err == nil {
			t.Errorf("WriteFile(%q) 期望失败", bad)
		}
		if _, err := ReadFile(dir, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("ReadFile(%q) err = %v，期望 ErrInvalid", bad, err)
		}
		if err := RemoveFile(dir, bad, goodState()); err == nil {
			t.Errorf("RemoveFile(%q) 期望失败", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("../escape.json 不应被创建: %v", err)
	}
}

// 自定义文件走与 api.json 同一套严格解析（缺字段、非回环地址一律 ErrInvalid），报错里带的是自定义文件名。
func TestNamedFileReadIsFailClosed(t *testing.T) {
	dir := newDir(t)
	p := filepath.Join(dir, testGatewayName)
	for name, content := range map[string]string{
		"缺字段":   `{"version":1,"addr":"127.0.0.1:1"}`,
		"非回环地址": docJSON("1", `"10.0.0.1:43210"`, `"`+tokenOf(7)+`"`, "4242", "1700000000000000000"),
		"未知版本":  docJSON("2", `"127.0.0.1:43210"`, `"`+tokenOf(7)+`"`, "4242", "1700000000000000000"),
	} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadFile(dir, testGatewayName); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v，期望 ErrInvalid", name, err)
		}
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := ReadFile(dir, testGatewayName)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), testGatewayName) {
		t.Fatalf("目录: err = %v，期望 ErrInvalid 且带文件名 %s", err, testGatewayName)
	}
}

// RemoveFile 只删内容仍是自己写的那份（比较 token），与 Remove 同一口径。
func TestNamedRemoveOnlyOwnFile(t *testing.T) {
	dir := newDir(t)
	mine, theirs := goodState(), goodState()
	theirs.Token = tokenOf(8)
	if err := WriteFile(dir, testGatewayName, theirs); err != nil {
		t.Fatal(err)
	}
	if err := RemoveFile(dir, testGatewayName, mine); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(dir, testGatewayName); err != nil {
		t.Fatalf("别人的文件不应被删: %v", err)
	}
	if err := RemoveFile(dir, testGatewayName, theirs); err != nil {
		t.Fatal(err)
	}
	if err := RemoveFile(dir, testGatewayName, theirs); err != nil {
		t.Fatalf("文件已不存在应返回 nil: %v", err)
	}
}
