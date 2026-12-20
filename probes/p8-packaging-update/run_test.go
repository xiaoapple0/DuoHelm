package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runArgs(args ...string) (int, string) {
	var o, e bytes.Buffer
	code := run(args, &o, &e)
	return code, o.String() + e.String()
}

func TestRunUsageErrors(t *testing.T) {
	dir := t.TempDir()
	a := writeTarGz(t, dir, "a.tar.gz", []fileSpec{{Name: "pkg/x", Body: "x"}})
	b := writeTarGz(t, dir, "b.tar.gz", []fileSpec{{Name: "pkg/x", Body: "y"}})
	bad := filepath.Join(dir, "c.rar")
	writeFile(t, bad, "x")
	full := []string{"-package", a, "-new-package", b, "-version", "1.0.0", "-new-version", "1.1.0"}
	with := func(over ...string) []string { return append(append([]string{}, full...), over...) }
	nonEmpty := filepath.Join(dir, "ne")
	writeFile(t, filepath.Join(nonEmpty, "f"), "x")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"无参数", nil, "必须指定"},
		{"缺新包", []string{"-package", a, "-version", "1.0.0", "-new-version", "1.1.0"}, "-new-package"},
		{"版本非法", []string{"-package", a, "-new-package", b, "-version", "1.0", "-new-version", "1.1.0"}, "-version"},
		{"新版本非法", []string{"-package", a, "-new-package", b, "-version", "1.0.0", "-new-version", "v1.1.0"}, "-new-version"},
		{"新版本不高于旧版本", []string{"-package", a, "-new-package", b, "-version", "1.1.0", "-new-version", "1.1.0"}, "必须高于"},
		{"新版本更低", []string{"-package", a, "-new-package", b, "-version", "1.2.0", "-new-version", "1.1.0"}, "必须高于"},
		{"包不存在", []string{"-package", filepath.Join(dir, "no.tar.gz"), "-new-package", b, "-version", "1.0.0", "-new-version", "1.1.0"}, "不是可读取的普通文件"},
		{"包是目录", []string{"-package", dir, "-new-package", b, "-version", "1.0.0", "-new-version", "1.1.0"}, "不是可读取的普通文件"},
		{"格式不支持", []string{"-package", bad, "-new-package", b, "-version", "1.0.0", "-new-version", "1.1.0"}, "不是 .tar.gz 或 .zip"},
		{"同一个包", []string{"-package", a, "-new-package", a, "-version", "1.0.0", "-new-version", "1.1.0"}, "不能是同一个文件"},
		{"多余参数", with("extra"), "多余的参数"},
		{"未知标志", with("-nope"), ""},
		{"工作目录非空", with("-work-dir", nonEmpty), "必须不存在或为空"},
	}
	for _, c := range cases {
		code, out := runArgs(c.args...)
		if code != 2 || !strings.Contains(out, c.want) {
			t.Errorf("%s：退出码 %d（期望 2），输出 %q 应含 %q", c.name, code, out, c.want)
		}
	}
	if _, err := os.Stat(filepath.Join(nonEmpty, "f")); err != nil {
		t.Error("拒绝非空工作目录时不得动其中的文件")
	}
}

// 伪造的包能被解压，但里面没有 duohelm：探针必须报 FAIL 退出 1，而不是静默通过或 panic。
func TestRunFailsOnBogusPackage(t *testing.T) {
	dir := t.TempDir()
	a := writeTarGz(t, dir, "a.tar.gz", []fileSpec{{Name: "pkg/readme", Body: "x"}})
	b := writeTarGz(t, dir, "b.tar.gz", []fileSpec{{Name: "pkg/readme", Body: "y"}})
	work := filepath.Join(dir, "work")
	sum := filepath.Join(dir, "sum.md")
	code, out := runArgs("-package", a, "-new-package", b, "-version", "1.0.0", "-new-version", "1.1.0", "-work-dir", work, "-summary", sum, "-timeout", "2m")
	if code != 1 {
		t.Fatalf("退出码 %d，输出：%s", code, out)
	}
	for _, want := range []string{"[FAIL]", "venv.skipped", "update.skipped", "NOT RUN"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺 %q", want)
		}
	}
	if b, err := os.ReadFile(sum); err != nil || !strings.Contains(string(b), "| FAIL |") {
		t.Errorf("summary：%v %s", err, b)
	}
}

func TestFindProcsSeesChildAndMissesAbsent(t *testing.T) {
	if os.Getenv("P8_HELPER_SLEEP") == "1" {
		time.Sleep(30 * time.Second)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestFindProcsSeesChildAndMissesAbsent", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), "P8_HELPER_SLEEP=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	needle := "TestFindProcsSeesChildAndMissesAbsent"
	var got []string
	for i := 0; i < 20 && len(got) == 0; i++ {
		var err error
		if got, err = findProcs(ctx, needle); err != nil {
			t.Fatalf("进程表必须可读：%v", err)
		}
		if len(got) == 0 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	if len(got) == 0 {
		t.Fatal("拉起的子进程没有被测量到：findProcs 会把“没测到”当成“没有残留”")
	}
	none, err := findProcs(ctx, "p8-needle-that-matches-nothing-"+t.Name())
	if err != nil || len(none) != 0 {
		t.Fatalf("不存在的进程：%v %v", none, err)
	}
}
