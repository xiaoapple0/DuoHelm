package archtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// pkgInfo 是一个项目内包的 import 信息，各系统的解析结果取并集。
type pkgInfo struct {
	Path        string   // 完整 import 路径
	Imports     []string // 生产代码的 import
	TestImports []string // 包内与外部测试包的 import
}

// graph 是根模块的包依赖图。
type graph struct {
	Module string
	Pkgs   map[string]*pkgInfo
}

// scanContexts 返回要解析的构建环境：{linux, windows, darwin} × {amd64, arm64} × {cgo 开, cgo 关}。
// 系统、架构专属文件和 //go:build !cgo 文件都会随发布物编译（CI 有 CGO_ENABLED=0 构建），
// 任何一种漏扫，里面的违规 import 就不会被发现。
func scanContexts() []build.Context {
	var out []build.Context
	for _, goos := range []string{"linux", "windows", "darwin"} {
		for _, goarch := range []string{"amd64", "arm64"} {
			for _, cgo := range []bool{true, false} {
				c := build.Default
				c.GOOS = goos
				c.GOARCH = goarch
				c.CgoEnabled = cgo
				out = append(out, c)
			}
		}
	}
	return out
}

// loadGraph 解析 root（根模块目录）下所有包。任何无法解析的目录都返回错误，不静默跳过。
func loadGraph(root, module string) (*graph, error) {
	g := &graph{Module: module, Pkgs: map[string]*pkgInfo{}}
	ctxs := scanContexts()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel != "." {
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
				name == "testdata" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			// 自带 go.mod 的子目录是独立模块（probes/ 下的探针），不属于根模块
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}
		imports, testImports := map[string]bool{}, map[string]bool{}
		found := false
		for _, ctx := range ctxs {
			pkg, err := ctx.ImportDir(p, 0)
			var noGo *build.NoGoError
			if errors.As(err, &noGo) {
				continue
			}
			if err != nil {
				return fmt.Errorf("解析 %s（GOOS=%s）: %w", rel, ctx.GOOS, err)
			}
			found = true
			for _, s := range pkg.Imports {
				imports[s] = true
			}
			for _, s := range pkg.TestImports {
				testImports[s] = true
			}
			for _, s := range pkg.XTestImports {
				testImports[s] = true
			}
		}
		if !found {
			return nil
		}
		importPath := module
		if rel != "." {
			importPath = module + "/" + rel
		}
		g.Pkgs[importPath] = &pkgInfo{Path: importPath, Imports: sortedKeys(imports), TestImports: sortedKeys(testImports)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return g, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// modFile 是 `go mod edit -json` 输出里本包关心的部分。
type modFile struct {
	Module  struct{ Path string }
	Require []struct{ Path string }
	Replace []struct {
		Old struct{ Path string }
		New struct{ Path, Version string }
	}
}

// readModFile 用 go mod edit -json 解析 go.mod（该命令只读本地文件，不联网）。
// 子进程经沙箱启动，保证测试结束前被回收，且不读写开发者真实的 Go 配置与缓存。
func readModFile(t testing.TB, goMod string) (*modFile, error) {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, fmt.Errorf("找不到 go 命令: %w", err)
	}
	sb := testsandbox.New(t)
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(goBin, "mod", "edit", "-json", goMod)
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off", "GOPROXY=off")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	proc, err := sb.Start(cmd)
	if err != nil {
		return nil, err
	}
	if err := proc.Wait(); err != nil {
		return nil, fmt.Errorf("go mod edit -json %s: %w: %s", goMod, err, strings.TrimSpace(stderr.String()))
	}
	var mf modFile
	if err := json.Unmarshal(stdout.Bytes(), &mf); err != nil {
		return nil, fmt.Errorf("解析 go mod edit 输出: %w", err)
	}
	if mf.Module.Path == "" {
		return nil, fmt.Errorf("%s 没有 module 指令", goMod)
	}
	return &mf, nil
}
