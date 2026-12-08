package scheduler

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// tzHelperEnv 让本测试二进制自己充当“没有任何时区数据来源”的另一个进程：设置它时 TestMain 不跑测试，
// 只经本包的 Location 加载 Asia/Shanghai 并检查 2026-12-01 的偏移是 +08:00。
// 子进程用于绕开 Go 对 ZONEINFO 环境变量“进程内只读一次”的缓存，让用例不依赖执行顺序。
// 名称不以 DUOHELM_ / GIT_ 开头，不会被沙箱清除（它只经 cmd.Env 传给子进程）。
const tzHelperEnv = "SCHEDULER_TZ_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(tzHelperEnv) != "" {
		os.Exit(tzHelperMain())
	}
	os.Exit(m.Run())
}

func tzHelperMain() int {
	l, err := Location()
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper: %v\n", err)
		return 1
	}
	name, off := time.Date(2026, time.December, 1, 12, 0, 0, 0, l).Zone()
	if off != 8*3600 {
		fmt.Fprintf(os.Stderr, "helper: 偏移 = %d（%s），期望 28800\n", off, name)
		return 1
	}
	return 0
}

// 把 ZONEINFO 指向空目录、GOROOT 指向空目录（切断 GOROOT/lib/time/zoneinfo.zip 这条回退），
// 在没有系统时区数据库的系统（如 Windows）上，Asia/Shanghai 只能来自嵌入的 time/tzdata。
// 已知盲区：Linux / macOS 上系统时区目录（/usr/share/zoneinfo 等）仍然存在，本用例即使去掉 tzdata 导入也会通过；
// 那两个平台由 TestPackageImportsTzdata 的静态检查兜底。
func TestLocationLoadsWithoutZoneinfoSources(t *testing.T) {
	sb := testsandbox.New(t)
	empty := filepath.Join(sb.Root, "empty-zoneinfo")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	// 重复的环境变量以最后一个为准，所以追加在最后。
	cmd.Env = append(os.Environ(), tzHelperEnv+"=1", "ZONEINFO="+empty, "GOROOT="+empty)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	proc, err := sb.Start(cmd)
	if err != nil {
		t.Fatalf("启动子进程: %v", err)
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("ZONEINFO 与 GOROOT 都指向空目录时 Asia/Shanghai 无法加载: %v\n%s", err, out.String())
	}
}

func TestLocationIsShanghaiAndStable(t *testing.T) {
	testsandbox.New(t)
	l, err := Location()
	if err != nil {
		t.Fatal(err)
	}
	if l.String() != ExchangeTimeZone {
		t.Errorf("Location = %q，期望 %q", l, ExchangeTimeZone)
	}
	if l2, _ := Location(); l2 != l {
		t.Error("Location 应返回缓存的同一实例")
	}
	// 上海没有夏令时：全年固定 +08:00。
	for _, m := range []time.Month{time.January, time.July} {
		if _, off := time.Date(2026, m, 15, 12, 0, 0, 0, l).Zone(); off != 8*3600 {
			t.Errorf("%v 偏移 = %d", m, off)
		}
	}
}

// 静态兜底：本包的非测试文件必须含空白导入 time/tzdata，否则没有系统时区数据库的平台会在运行期失去 Asia/Shanghai。
func TestPackageImportsTzdata(t *testing.T) {
	testsandbox.New(t)
	if !packageImportsTzdata(t, ".") {
		t.Fatal(`本包没有任何非测试文件含空白导入 _ "time/tzdata"`)
	}
}

func packageImportsTzdata(t *testing.T, dir string) bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		if fileImportsTzdata(t, f, nil) {
			return true
		}
	}
	return false
}

func fileImportsTzdata(t *testing.T, name string, src any) bool {
	t.Helper()
	af, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("解析 %s: %v", name, err)
	}
	for _, imp := range af.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if p == "time/tzdata" && imp.Name != nil && imp.Name.Name == "_" {
			return true
		}
	}
	return false
}

func TestTzdataImportDetectorRejectsLookalikes(t *testing.T) {
	testsandbox.New(t)
	for name, c := range map[string]struct {
		src  string
		want bool
	}{
		"空白导入":    {"package p\nimport _ \"time/tzdata\"\n", true},
		"普通导入":    {"package p\nimport \"time/tzdata\"\n", false},
		"别名导入":    {"package p\nimport z \"time/tzdata\"\n", false},
		"只导入time": {"package p\nimport _ \"time\"\n", false},
		"无导入":     {"package p\n", false},
	} {
		if got := fileImportsTzdata(t, "x.go", c.src); got != c.want {
			t.Errorf("%s: = %v，期望 %v", name, got, c.want)
		}
	}
}
