package web

import (
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"testing"
)

// isNonRuntime 判断磁盘上的文件是否不属于运行时资源：Go 源码、node:test 测试与类型声明。
func isNonRuntime(name string) bool {
	return strings.HasSuffix(name, ".go") ||
		strings.HasSuffix(name, ".test.mjs") ||
		strings.HasSuffix(name, ".d.ts")
}

func walkFiles(t *testing.T, fsys fs.FS) []string {
	t.Helper()
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历文件系统失败: %v", err)
	}
	sort.Strings(out)
	return out
}

// 测试文件与类型声明不得进入嵌入清单：它们体积无用，也会把 node:test 夹具暴露给前端。
func TestEmbeddedFilesExcludeTestsAndTypes(t *testing.T) {
	got := walkFiles(t, Files())
	if len(got) == 0 {
		t.Fatal("嵌入清单为空")
	}
	for _, p := range got {
		if strings.HasSuffix(p, ".test.mjs") || strings.HasSuffix(p, ".d.ts") || strings.HasSuffix(p, ".go") {
			t.Errorf("嵌入清单含不应嵌入的文件 %q", p)
		}
	}
}

// 磁盘上的每个运行文件都必须在嵌入清单里（同类点：新增页面或模块却忘了在 //go:embed 追加），反之亦然。
func TestEmbeddedFilesMatchRuntimeFilesOnDisk(t *testing.T) {
	var disk []string
	for _, p := range walkFiles(t, os.DirFS(".")) {
		if !isNonRuntime(path.Base(p)) {
			disk = append(disk, p)
		}
	}
	embedded := walkFiles(t, Files())
	if strings.Join(disk, "\n") != strings.Join(embedded, "\n") {
		t.Fatalf("磁盘上的运行文件与嵌入清单不一致\n磁盘: %v\n嵌入: %v", disk, embedded)
	}
}

func TestFilesServesConnectModule(t *testing.T) {
	b, err := fs.ReadFile(Files(), "lib/connect.js")
	if err != nil {
		t.Fatalf("读取 lib/connect.js 失败: %v", err)
	}
	if !strings.Contains(string(b), "export async function callUnary") {
		t.Error("lib/connect.js 缺少导出的 callUnary")
	}
}
