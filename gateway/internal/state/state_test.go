package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestOpenCreatesPrivateDirAndIsReopenable(t *testing.T) {
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "a", "b", "gw")
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if s.Dir() != dir {
		t.Errorf("Dir = %q", s.Dir())
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkDirPerm(dir, fi, currentUID()); err != nil {
		t.Errorf("新建的数据目录必须是私有的: %v", err)
	}
	if _, err := Open(dir); err != nil {
		t.Errorf("已存在的私有目录应能再次打开: %v", err)
	}
}

func TestOpenRejectsRelativeAndFilePaths(t *testing.T) {
	sb := testsandbox.New(t)
	if _, err := Open("relative/dir"); !errors.Is(err, ErrDataDir) {
		t.Errorf("相对路径应被拒绝: %v", err)
	}
	if _, err := Open(""); !errors.Is(err, ErrDataDir) {
		t.Errorf("空路径应被拒绝: %v", err)
	}
	f := filepath.Join(sb.Root, "file")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(f); !errors.Is(err, ErrDataDir) {
		t.Errorf("普通文件不是数据目录: %v", err)
	}
}

func TestPrepareDataDirMkdirRaceOnlyValidates(t *testing.T) {
	// mkdir 返回 ErrExist 表示目录被别人先建好：只做校验，不对它设权。
	sb := testsandbox.New(t)
	dir := filepath.Join(sb.Root, "raced")
	if err := mkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	called := 0
	err := prepareDataDir(dir, currentUID(), func(string) error { called++; return os.ErrExist })
	if err != nil {
		t.Errorf("已存在的私有目录应通过校验: %v", err)
	}
	if called != 0 {
		t.Errorf("目录已存在时不应再创建，mkdir 被调用 %d 次", called)
	}
	other := filepath.Join(sb.Root, "raced2")
	if err := prepareDataDir(other, currentUID(), func(p string) error {
		if err := mkdirPrivate(p); err != nil {
			return err
		}
		return os.ErrExist
	}); err != nil {
		t.Errorf("并发创建者先建好的私有目录只做校验: %v", err)
	}
}

func TestAtomicWriteLeavesNoTempFilesAndRoundTrips(t *testing.T) {
	s, dir := newStore(t)
	if err := s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k1", PairedAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConfig(DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadOrCreateIdentity(DefaultCommonName, nil); err != nil {
		t.Fatal(err)
	}
	noTempFiles(t, dir)
}

func TestDecodeStrictRejectsAbnormalJSON(t *testing.T) {
	type doc struct {
		Version int `json:"version"`
		N       int `json:"n"`
	}
	cases := map[string]string{
		"空":       ``,
		"非对象":     `[1]`,
		"缺字段":     `{"version":1}`,
		"多字段":     `{"version":1,"n":2,"x":3}`,
		"重复键":     `{"version":1,"n":2,"n":3}`,
		"重复键凑数":   `{"version":1,"version":1}`,
		"大小写变体":   `{"version":1,"N":2}`,
		"类型不符":    `{"version":1,"n":"2"}`,
		"尾随内容":    `{"version":1,"n":2} {}`,
		"尾随括号":    `{"version":1,"n":2}}`,
		"数字为null": `{"version":1,"n":null}`,
		"版本为null": `{"version":null,"n":2}`,
	}
	for name, in := range cases {
		var d doc
		if err := decodeStrict("t.json", []byte(in), &d, "version", "n"); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: 应返回 ErrCorrupt，得到 %v", name, err)
		}
	}
	var d doc
	if err := decodeStrict("t.json", []byte(`{"n":2,"version":1}`+"\n"), &d, "version", "n"); err != nil || d.N != 2 {
		t.Errorf("合法内容（键序任意、末尾换行）应通过: %v %+v", err, d)
	}
}
