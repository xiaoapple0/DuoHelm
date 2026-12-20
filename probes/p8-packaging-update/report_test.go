package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReportCountsAndStatus(t *testing.T) {
	var progress bytes.Buffer
	r := &report{progress: &progress}
	r.add("a.ok", "ok", pass, "")
	r.add("b.warn", "w", warn, "d")
	r.add("c.nr", "n", notrun, "无凭证")
	r.verdict("d.v1", "v", "")
	r.verdict("d.v2", "v", "原因")
	if r.status("d.v1") != pass || r.status("d.v2") != fail || r.status("none") != "" {
		t.Fatal("status/verdict")
	}
	if f := r.failed(); len(f) != 1 || f[0].ID != "d.v2" {
		t.Fatalf("failed：%+v", f)
	}
	if r.count(pass) != 2 || r.count(notrun) != 1 || r.count(warn) != 1 {
		t.Fatal("count")
	}
	// NOT RUN 与 WARN 都不是失败。
	only := &report{}
	only.add("x", "x", notrun, "")
	only.add("y", "y", warn, "")
	if len(only.failed()) != 0 {
		t.Error("NOT RUN / WARN 不应计为失败")
	}
	if !strings.Contains(progress.String(), "[FAIL] d.v2 v —— 原因") {
		t.Errorf("进度输出：%q", progress.String())
	}
	r.addMetric("size", "1", "说明")
	r.addEnv("平台", "x")
	var tb, md bytes.Buffer
	r.writeTable(&tb)
	r.writeMarkdown(&md, "标题")
	if !strings.Contains(tb.String(), "合计：PASS 2，FAIL 1，WARN 1，INFO 0，SKIP 0，NOT RUN 1") {
		t.Errorf("表：%s", tb.String())
	}
	if !strings.Contains(md.String(), "### 标题") || !strings.Contains(md.String(), "| FAIL | d.v2 | v | 原因 |") {
		t.Errorf("Markdown：%s", md.String())
	}
}

func TestMarkdownEscapesCells(t *testing.T) {
	r := &report{}
	r.add("a", "t|t", fail, "x|y\nz")
	var md bytes.Buffer
	r.writeMarkdown(&md, "t")
	if !strings.Contains(md.String(), `t\|t`) || !strings.Contains(md.String(), `x\|y ⏎ z`) {
		t.Errorf("竖线与换行必须转义，否则会破坏表格：%s", md.String())
	}
}

func TestAppendSummaryAppends(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.md")
	if err := os.WriteFile(p, []byte("既有内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &report{}
	r.add("a", "t", pass, "")
	if err := appendSummary(p, r, "T"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if !strings.HasPrefix(string(b), "既有内容\n") || !strings.Contains(string(b), "### T") {
		t.Errorf("应追加而不是覆盖：%s", b)
	}
	if err := appendSummary(filepath.Join(t.TempDir(), "no", "dir", "s.md"), r, "T"); err == nil {
		t.Error("写不进去必须报错")
	}
}

func TestPythonOnPath(t *testing.T) {
	d := t.TempDir()
	if got := pythonOnPath([]string{d}); len(got) != 0 {
		t.Fatalf("空目录：%v", got)
	}
	name := "python3"
	if runtime.GOOS == "windows" {
		name = "python3.exe"
	}
	writeFile(t, filepath.Join(d, name), "x")
	writeFile(t, filepath.Join(d, "notpython"), "x")
	if got := pythonOnPath([]string{d, filepath.Join(d, "missing")}); len(got) != 1 {
		t.Fatalf("应只找到 1 个：%v", got)
	}
	// 目录同名不算。
	if err := os.Mkdir(filepath.Join(d, "py"+map[bool]string{true: ".exe", false: ""}[runtime.GOOS == "windows"]), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := pythonOnPath([]string{d}); len(got) != 1 {
		t.Fatalf("目录不应算 Python：%v", got)
	}
}

func TestSandboxEnvStripsInheritedState(t *testing.T) {
	t.Setenv("UV_PYTHON_INSTALL_DIR", "/leak")
	t.Setenv("PYTHONPATH", "/leak")
	t.Setenv("VIRTUAL_ENV", "/leak")
	t.Setenv("DUOHELM_TOKEN", "leak")
	t.Setenv("XDG_DATA_HOME", "/leak")
	t.Setenv("P8_KEEP_ME", "kept")
	sb, err := newSandbox(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(sb.env("EXTRA=1"), "\n")
	for _, bad := range []string{"UV_PYTHON_INSTALL_DIR", "PYTHONPATH=", "VIRTUAL_ENV", "DUOHELM_TOKEN", "=/leak", "=leak"} {
		if strings.Contains(env, bad) {
			t.Errorf("沙箱环境泄漏了 %q", bad)
		}
	}
	if !strings.Contains(env, "P8_KEEP_ME=kept") || !strings.Contains(env, "EXTRA=1") {
		t.Error("无关变量与 extra 必须保留")
	}
	home := ""
	for _, kv := range sb.env() {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v
		}
	}
	if home == "" || !strings.HasPrefix(home, filepath.Dir(sb.home)) {
		t.Errorf("HOME 必须指向沙箱：%q", home)
	}
}

func TestNoNetworkPointsAtDeadPort(t *testing.T) {
	for _, kv := range noNetwork {
		k, v, _ := strings.Cut(kv, "=")
		if strings.Contains(strings.ToLower(k), "no_proxy") {
			if !strings.Contains(v, "127.0.0.1") {
				t.Errorf("%s 必须让回环直连", k)
			}
			continue
		}
		if v != "http://127.0.0.1:9" {
			t.Errorf("%s=%s：代理必须指向本机无服务端口", k, v)
		}
	}
}
