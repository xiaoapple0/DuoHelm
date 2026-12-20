package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 端到端测试需要两份真实产物（node packaging/build.mjs --product cli --format archive 的产物），用环境变量给出；
// 没给出时显式跳过并说明原因。CI 里这条路径由 probe-p8 工作流本身真实执行，不靠这里。
func e2eInputs(t *testing.T) (oldPkg, newPkg, oldVer, newVer string) {
	t.Helper()
	oldPkg, newPkg = os.Getenv("P8_E2E_OLD_PACKAGE"), os.Getenv("P8_E2E_NEW_PACKAGE")
	oldVer, newVer = os.Getenv("P8_E2E_OLD_VERSION"), os.Getenv("P8_E2E_NEW_VERSION")
	if oldPkg == "" || newPkg == "" || oldVer == "" || newVer == "" {
		t.Skip("未设置 P8_E2E_OLD_PACKAGE / P8_E2E_NEW_PACKAGE / P8_E2E_OLD_VERSION / P8_E2E_NEW_VERSION（需要 build.mjs 产出的两份真实产物）")
	}
	return
}

func TestE2EFullProbe(t *testing.T) {
	oldPkg, newPkg, oldVer, newVer := e2eInputs(t)
	code, out := runArgs("-package", oldPkg, "-new-package", newPkg, "-version", oldVer, "-new-version", newVer, "-work-dir", filepath.Join(t.TempDir(), "w"))
	if code != 0 {
		t.Fatalf("退出码 %d：\n%s", code, out)
	}
	for _, id := range []string{"nopro.archive-old", "update.reject.tamper-body", "update.reject.downgrade", "update.apply"} {
		if !strings.Contains(out, "[PASS] "+id) {
			t.Errorf("缺少 PASS %s", id)
		}
	}
}

// Red 路径：往旧版本产物里注入 probes/ 条目，探针必须判 FAIL 并以退出码 1 结束。
func TestE2EInjectedProbesFails(t *testing.T) {
	oldPkg, newPkg, oldVer, newVer := e2eInputs(t)
	bad := injectEntry(t, oldPkg, t.TempDir(), "probes/zz-demo/main.go")
	code, out := runArgs("-package", bad, "-new-package", newPkg, "-version", oldVer, "-new-version", newVer, "-work-dir", filepath.Join(t.TempDir(), "w"))
	if code != 1 {
		t.Fatalf("含 probes/ 的产物必须使探针退出码为 1，实际 %d：\n%s", code, out)
	}
	if !strings.Contains(out, "[FAIL] nopro.archive-old") || !strings.Contains(out, "[FAIL] nopro.tree-old") {
		t.Errorf("应在条目名与目录树两处报 FAIL：\n%s", out)
	}
}

// injectEntry 复制 src 到 dir，并在顶层目录下追加一个名为 rel 的条目，返回新文件路径。
func injectEntry(t *testing.T, src, dir, rel string) string {
	t.Helper()
	names, err := archiveNames(src)
	if err != nil || len(names) == 0 {
		t.Fatalf("读不到 %s：%v", src, err)
	}
	top := strings.SplitN(names[0], "/", 2)[0]
	dst := filepath.Join(dir, filepath.Base(src))
	in, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if strings.HasSuffix(src, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(in), int64(len(in)))
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(&out)
		for _, f := range zr.File {
			if err := zw.Copy(f); err != nil {
				t.Fatal(err)
			}
		}
		w, err := zw.Create(top + "/" + rel)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("package main\n"))
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		gr, err := gzip.NewReader(bytes.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(gr)
		gw := gzip.NewWriter(&out)
		tw := tar.NewWriter(gw)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(tw, tr); err != nil {
				t.Fatal(err)
			}
		}
		body := []byte("package main\n")
		if err := tw.WriteHeader(&tar.Header{Name: top + "/" + rel, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(body)
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(dst, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}
