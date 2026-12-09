package secrets

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestValidateID(t *testing.T) {
	valid := []string{"a", "0", "_", "a.b-c_d", "api_key.v2", "a" + strings.Repeat("b", MaxIDLen-1)}
	invalid := []struct{ name, id string }{
		{"空串", ""},
		{"含大写", "Abc"},
		{"全大写", "ABC"},
		{"中间大写", "abC"},
		{"超长 129 字节", strings.Repeat("a", MaxIDLen+1)},
		{"以连字符开头", "-abc"},
		{"以点开头", ".abc"},
		{"含空格", "a b"},
		{"非 ASCII", "密钥"},
		{"末尾换行", "abc\n"},
		{"含斜杠", "a/b"},
		{"含反斜杠", `a\b`},
		{"含单引号", "a'b"},
		{"含 NUL", "a\x00b"},
	}
	for _, id := range valid {
		if err := validateID(id); err != nil {
			t.Errorf("validateID(%.20q) 期望通过，实际：%v", id, err)
		}
	}
	for _, c := range invalid {
		err := validateID(c.id)
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: validateID(%.20q) 期望 ErrInvalidArgument，实际：%v", c.name, c.id, err)
		}
	}
	if len(strings.Repeat("a", MaxIDLen)) != 128 {
		t.Fatal("MaxIDLen 应为 128")
	}
}

// 非法 id 与超长值在三个操作上都被拒绝，且不改动磁盘上的文件。
func TestInvalidInputsRejectedWithoutTouchingFile(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	ctx := context.Background()
	before := e.readRaw()

	for _, id := range []string{"", "Upper", strings.Repeat("a", MaxIDLen+1)} {
		if err := s.Set(ctx, id, []byte("v")); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Set(%.10q): %v", id, err)
		}
		if _, err := s.Get(ctx, id); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Get(%.10q): %v", id, err)
		}
		if err := s.Delete(ctx, id); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Delete(%.10q): %v", id, err)
		}
	}
	tooBig := make([]byte, MaxValueSize+1)
	if err := s.Set(ctx, "ok", tooBig); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("Set 超长值（%d 字节）: %v", len(tooBig), err)
	}
	if got := string(e.readRaw()); got != string(before) {
		t.Error("被拒绝的调用改动了 secrets.enc")
	}
}

func TestValueSizeBoundary(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	ctx := context.Background()

	for _, n := range []int{0, 1, MaxValueSize} {
		v := make([]byte, n)
		for i := range v {
			v[i] = byte(i % 251)
		}
		if err := s.Set(ctx, "sz", v); err != nil {
			t.Fatalf("Set %d 字节: %v", n, err)
		}
		got, err := s.Get(ctx, "sz")
		if err != nil {
			t.Fatalf("Get %d 字节: %v", n, err)
		}
		if string(got) != string(v) {
			t.Errorf("%d 字节往返不一致", n)
		}
	}
	if MaxValueSize != 2560 {
		t.Errorf("MaxValueSize = %d，P3 结论为 2560", MaxValueSize)
	}
}

// Open 必须显式选择后端，不做静默回退。
func TestOpenBackendSelection(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	if _, err := Open(ctx, Options{DataDir: e.dir, PassphraseFile: e.passFile}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("空 backend: %v", err)
	}
	if _, err := Open(ctx, Options{Backend: "File", DataDir: e.dir, PassphraseFile: e.passFile}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("大小写不同的 backend: %v", err)
	}
	if _, err := Open(ctx, Options{Backend: "nope", DataDir: e.dir, PassphraseFile: e.passFile}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("未知 backend: %v", err)
	}
	// keyring 后端尚未实现：返回 ErrUnavailable，并且绝不悄悄改用文件后端（不创建 secrets.enc）。
	s, err := Open(ctx, Options{Backend: BackendKeyring, DataDir: e.dir, PassphraseFile: e.passFile})
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("keyring: 期望 ErrUnavailable，实际 %v", err)
	}
	if s != nil {
		t.Error("失败时必须返回 nil 接口（不能是带类型的 nil）")
	}
	if _, statErr := os.Lstat(e.path()); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("keyring 失败后不应创建 secrets.enc：%v", statErr)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(canceled, e.options()); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的 ctx: %v", err)
	}
	if _, statErr := os.Lstat(e.path()); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("已取消的 Open 不应创建 secrets.enc：%v", statErr)
	}
}

func TestOpenRejectsBadOptions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tests := []struct {
		name string
		opts Options
	}{
		{"DataDir 为空", Options{Backend: BackendFile, PassphraseFile: e.passFile}},
		{"DataDir 相对路径", Options{Backend: BackendFile, DataDir: "rel/dir", PassphraseFile: e.passFile}},
		{"DataDir 是文件", Options{Backend: BackendFile, DataDir: e.passFile, PassphraseFile: e.passFile}},
		{"没有 PassphraseFile", Options{Backend: BackendFile, DataDir: e.dir}},
	}
	for _, c := range tests {
		s, err := openFile(ctx, c.opts, e.deps)
		if err == nil {
			_ = s.Close()
			t.Errorf("%s: 期望报错", c.name)
		}
	}
	// 数据目录不存在：不由本包创建（目录的创建与 0700 权限归 store）。
	missing := e.dir + "-missing"
	if _, err := openFile(ctx, Options{Backend: BackendFile, DataDir: missing, PassphraseFile: e.passFile}, e.deps); err == nil {
		t.Error("数据目录不存在时应报错")
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Error("本包不应创建数据目录")
	}
}

// 生产常量钉住 Maintainer 在 P3 门禁中确认的值。改动它们需要新的决策。
func TestProductionConstants(t *testing.T) {
	if defaultKDFMemoryKiB != 131072 || defaultKDFTime != 3 || defaultKDFThreads != 4 || saltLen != 32 || derivedKeyLen != 32 {
		t.Errorf("Argon2id 新建参数应为 memory_kib=131072,time=3,threads=4,salt=32,key=32；实际 %d/%d/%d/%d/%d",
			defaultKDFMemoryKiB, defaultKDFTime, defaultKDFThreads, saltLen, derivedKeyLen)
	}
	l := productionDeps().limits
	want := kdfLimits{minTime: 1, maxTime: 10, minMemKiB: 65536, maxMemKiB: 1048576, minThreads: 1, maxThreads: 16, minSalt: 16, maxSalt: 64}
	if l != want {
		t.Errorf("kdf 上下限 = %+v，期望 %+v", l, want)
	}
	if err := l.check(productionDeps().newParams, saltLen); err != nil {
		t.Errorf("新建参数必须落在上下限内：%v", err)
	}
	if formatVersion != 1 || kdfAlgArgon2 != "argon2id" || checkPlaintext != "duohelm.secrets.check.v1" || aadPrefix != "duohelm.secrets.v1" {
		t.Error("格式常量与规格不符")
	}
}
