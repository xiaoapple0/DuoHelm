package archtest

import (
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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
				// 清空 GOROOT / GOPATH：ImportDir 只读目录里的源文件，用不到它们；留着的话每次调用都要对
				// 它们做 EvalSymlinks，在 Windows 上单次解析一个包要多花几十毫秒，反例用例多了会让本包变成最慢的测试。
				c.GOROOT = ""
				c.GOPATH = ""
				c.GOOS = goos
				c.GOARCH = goarch
				c.CgoEnabled = cgo
				out = append(out, c)
			}
		}
	}
	return out
}

// statFile 是读取文件状态的入口，测试里替换它来模拟 os.Stat 的非“不存在”错误。
var statFile = os.Stat

// loadGraph 解析 root（根模块目录）下所有包。任何无法解析的目录都返回错误，不静默跳过。
func loadGraph(root, module string) (*graph, error) {
	return loadGraphIn(root, module, scanContexts())
}

// loadGraphIn 与 loadGraph 相同，但由调用方指定要解析的构建环境（desktop 模块要额外解析 -tags gtk3 的 Linux 环境）。
func loadGraphIn(root, module string, ctxs []build.Context) (*graph, error) {
	g := &graph{Module: module, Pkgs: map[string]*pkgInfo{}}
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
			if info, err := statFile(filepath.Join(p, "go.mod")); err == nil {
				if !info.IsDir() { // 名为 go.mod 的目录不是模块文件
					return filepath.SkipDir
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("读取 %s/go.mod 的状态: %w", rel, err) // 未知不等于不存在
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
				return fmt.Errorf("解析 %s（GOOS=%s GOARCH=%s CGO=%v）: %w", rel, ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, err)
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

// modFile 是 go.mod 里本包关心的部分：module 路径、require 与 replace。
type modFile struct {
	Module  struct{ Path string }
	Require []struct{ Path string }
	Replace []struct {
		Old struct{ Path string }
		New struct{ Path, Version string }
	}
}

// readModFile 读取并解析 go.mod。
func readModFile(goMod string) (*modFile, error) {
	b, err := os.ReadFile(goMod)
	if err != nil {
		return nil, err
	}
	mf, err := parseGoMod(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", goMod, err)
	}
	return mf, nil
}

// goModDirectives 是 go.mod 允许出现的指令；遇到其他指令按“未知”报错，不当作没有。
var goModDirectives = map[string]bool{
	"module": true, "go": true, "toolchain": true, "godebug": true, "require": true,
	"exclude": true, "replace": true, "retract": true, "tool": true, "ignore": true,
}

// goModBlockDirectives 是允许写成 `指令 ( ... )` 括号块的指令；module、go、toolchain 只能单行。
var goModBlockDirectives = map[string]bool{
	"godebug": true, "require": true, "exclude": true, "replace": true, "retract": true, "tool": true, "ignore": true,
}

// parseGoMod 解析 go.mod 的 module、require、replace（含括号块写法、行尾注释、带引号的路径）。
// 不再起 `go mod edit` 子进程：子进程会在沙箱 HOME 里写 telemetry 文件，
// 与 t.TempDir 的清理在 macOS 上竞态（CI 实测 "directory not empty"）。
func parseGoMod(src string) (*modFile, error) {
	mf := &modFile{}
	block := "" // 当前所在块的指令名，空表示不在块内
	for n, raw := range strings.Split(src, "\n") {
		toks, err := goModTokens(raw)
		if err != nil {
			return nil, fmt.Errorf("第 %d 行: %w", n+1, err)
		}
		if len(toks) == 0 {
			continue
		}
		if block != "" {
			if len(toks) == 1 && toks[0] == ")" {
				block = ""
				continue
			}
			if err := mf.apply(block, toks); err != nil {
				return nil, fmt.Errorf("第 %d 行: %w", n+1, err)
			}
			continue
		}
		directive := toks[0]
		if !goModDirectives[directive] {
			return nil, fmt.Errorf("第 %d 行: 未知的 go.mod 指令 %q", n+1, directive)
		}
		if len(toks) == 2 && toks[1] == "(" {
			if !goModBlockDirectives[directive] {
				return nil, fmt.Errorf("第 %d 行: %s 指令不能使用括号块", n+1, directive)
			}
			block = directive
			continue
		}
		if err := mf.apply(directive, toks[1:]); err != nil {
			return nil, fmt.Errorf("第 %d 行: %w", n+1, err)
		}
	}
	if block != "" {
		return nil, fmt.Errorf("%s 块没有结束的右括号", block)
	}
	if mf.Module.Path == "" {
		return nil, errors.New("没有 module 指令")
	}
	return mf, nil
}

func (mf *modFile) apply(directive string, args []string) error {
	switch directive {
	case "module":
		if len(args) != 1 {
			return fmt.Errorf("module 需要 1 个参数，实际 %d 个", len(args))
		}
		if mf.Module.Path != "" {
			return fmt.Errorf("重复的 module 指令：%q 之后又出现 %q", mf.Module.Path, args[0])
		}
		mf.Module.Path = args[0]
	case "require":
		if len(args) != 2 {
			return fmt.Errorf("require 需要“路径 版本”，实际 %v", args)
		}
		mf.Require = append(mf.Require, struct{ Path string }{args[0]})
	case "replace":
		arrow := -1
		for i, a := range args {
			if a == "=>" {
				arrow = i
				break
			}
		}
		left, right := args[:max(arrow, 0)], []string(nil)
		if arrow >= 0 {
			right = args[arrow+1:]
		}
		if arrow < 0 || len(left) < 1 || len(left) > 2 || len(right) < 1 || len(right) > 2 {
			return fmt.Errorf("replace 需要“旧路径 [版本] => 新路径 [版本]”，实际 %v", args)
		}
		var r struct {
			Old struct{ Path string }
			New struct{ Path, Version string }
		}
		r.Old.Path = left[0]
		r.New.Path = right[0]
		if len(right) == 2 {
			r.New.Version = right[1]
		}
		mf.Replace = append(mf.Replace, r)
	}
	return nil
}

// goModTokens 把一行拆成词：去掉 // 行尾注释，支持 "..." 与 `...` 引号。
func goModTokens(line string) ([]string, error) {
	var toks []string
	for i := 0; i < len(line); {
		c := line[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '/' && i+1 < len(line) && line[i+1] == '/':
			return toks, nil
		case c == '"' || c == '`':
			j := i + 1
			for j < len(line) && line[j] != c {
				if c == '"' && line[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(line) {
				return nil, errors.New("引号没有结束")
			}
			s := line[i : j+1]
			if c == '"' {
				u, err := strconv.Unquote(s)
				if err != nil {
					return nil, err
				}
				s = u
			} else {
				s = s[1 : len(s)-1]
			}
			toks = append(toks, s)
			i = j + 1
		default:
			j := i
			for j < len(line) && !strings.ContainsRune(" \t\r", rune(line[j])) &&
				(line[j] != '/' || j+1 >= len(line) || line[j+1] != '/') {
				j++
			}
			toks = append(toks, line[i:j])
			i = j
		}
	}
	return toks, nil
}
