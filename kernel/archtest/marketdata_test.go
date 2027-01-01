package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 历史行情唯一入口的源码扫描：baostock 有每日次数上限且不能并发，内核里对历史契约的调用都要经
// kernel/internal/marketdata/history。import 依赖图分不出“只用请求类型”与“直接调用服务”，所以这里扫源码。
//
// 范围：根模块（不含自带 go.mod 的子目录）里除入口包目录与 gen/ 之外的非测试 .go 文件，不论构建约束。
// 只识别下面三种写法，运行时拼接出的方法名、反射等不在检查范围内：
//   - 标识符 NewHistoryServiceClient，或以 HistoryService_ 开头的标识符；
//   - 导入历史契约的 historyv1connect 包；
//   - 以 /duohelm.marketdata.history.v1. 开头的字符串字面量。
const (
	historyEntryDir      = "kernel/internal/marketdata/history"
	historyConnectSuffix = "/gen/go/duohelm/marketdata/history/v1/historyv1connect"
	historyMethodPrefix  = "/duohelm.marketdata.history.v1."
)

// checkHistoryEntry 返回 root 下绕过入口的写法。读取或解析失败、没有扫描到入口包都返回错误（未知不当作没有违规）。
func checkHistoryEntry(root string) ([]string, error) {
	var out []string
	sawEntry := false
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			// 以 "." 开头的目录不能出现在 import 路径里。testdata 与 "_" 开头的目录仍能被显式导入，照常扫描。
			if strings.HasPrefix(name, ".") || rel == "gen" {
				return filepath.SkipDir
			}
			if _, err := os.Lstat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			} else if !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		// go 工具不编译以 "." 或 "_" 开头的文件。
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			return nil
		}
		if strings.HasPrefix(rel, historyEntryDir+"/") && strings.Count(rel, "/") == strings.Count(historyEntryDir, "/")+1 {
			sawEntry = true
			return nil
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return fmt.Errorf("解析 %s: %w", rel, err)
		}
		report := func(pos token.Pos, what string) {
			out = append(out, fmt.Sprintf("%s:%d: %s；历史行情只能经 %s 调用", rel, fset.Position(pos).Line, what, historyEntryDir))
		}
		ast.Inspect(af, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				if ip, err := strconv.Unquote(n.Path.Value); err == nil && strings.HasSuffix(ip, historyConnectSuffix) {
					report(n.Pos(), "导入了历史契约的 historyv1connect")
				}
				return false
			case *ast.Ident:
				if n.Name == "NewHistoryServiceClient" || strings.HasPrefix(n.Name, "HistoryService_") {
					report(n.Pos(), "使用了 "+n.Name)
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					if s, err := strconv.Unquote(n.Value); err == nil && strings.HasPrefix(s, historyMethodPrefix) {
						report(n.Pos(), "写了历史契约的方法名 "+n.Value)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sawEntry {
		return nil, fmt.Errorf("没有扫描到入口包 %s，守卫无法生效", historyEntryDir)
	}
	return out, nil
}

func TestHistoryServiceHasSingleEntry(t *testing.T) {
	testsandbox.New(t)
	violations, err := checkHistoryEntry(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations {
		t.Error(v)
	}

	const (
		entry   = historyEntryDir + "/client.go"
		genImp  = `"github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"`
		bypass  = "package bad\n\nimport h " + genImp + "\n\nvar _ = h.NewHistoryServiceClient\n"
		imports = "package bad\n\nimport _ \"github.com/xiaoapple0/duohelm" + historyConnectSuffix + "\"\n"
	)
	for name, tc := range map[string]struct {
		file, src string
		want      int
	}{
		"生成的客户端构造函数":     {"kernel/cmd/x/a.go", bypass, 1},
		"点导入后直接用构造函数":    {"kernel/cmd/x/a.go", "package bad\n\nimport . " + genImp + "\n\nvar _ = NewHistoryServiceClient\n", 1},
		"服务描述":           {"kernel/x/a.go", "package bad\n\nimport h " + genImp + "\n\nvar _ = h.HistoryService_ServiceDesc\n", 1},
		"方法名常量":          {"kernel/x/a.go", "package bad\n\nimport h " + genImp + "\n\nvar _ = h.HistoryService_ListBars_FullMethodName\n", 1},
		"connect 包":      {"gateway/x/a.go", imports, 1},
		"方法名字符串":         {"internal/x/a.go", "package bad\n\nvar _ = \"/duohelm.marketdata.history.v1.HistoryService/ListBars\"\n", 1},
		"原始与转义字符串":       {"internal/x/a.go", "package bad\n\nvar _, _ = `/duohelm.marketdata.history.v1.X/Y`, \"\\x2fduohelm.marketdata.history.v1.X/Y\"\n", 2},
		"带构建约束的文件":       {"kernel/x/a_plan9.go", "//go:build plan9\n\n" + bypass, 1},
		"testdata 下的包":   {"kernel/x/testdata/a.go", bypass, 1},
		"入口包的子目录":        {historyEntryDir + "/sub/a.go", bypass, 1},
		"入口包旁边同前缀的目录":    {historyEntryDir + "x/a.go", bypass, 1},
		"只用请求与响应类型":      {"kernel/x/a.go", "package ok\n\nimport h " + genImp + "\n\nvar _ h.ListBarsRequest\nvar _ = \"duohelm.marketdata.history.v1\"\n", 0},
		"测试文件":           {"kernel/x/a_test.go", bypass, 0},
		"gen 目录":         {"gen/go/x/a.go", bypass, 0},
		"独立模块":           {"probes/p/a.go", bypass, 0},
		"go 不编译的下划线开头文件": {"kernel/x/_a.go", bypass, 0},
	} {
		files := map[string]string{entry: bypass, "probes/p/go.mod": "module example.com/p\n", tc.file: tc.src}
		got, err := checkHistoryEntry(writeModule(t, files))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != tc.want {
			t.Errorf("%s: 违规 %v，期望 %d 处", name, got, tc.want)
		}
	}

	for name, files := range map[string]map[string]string{
		"解析失败":      {entry: bypass, "kernel/x/a.go": "package bad\nfunc {"},
		"没有入口包":     {"kernel/x/a.go": "package ok\n"},
		"入口包只剩测试文件": {historyEntryDir + "/a_test.go": "package history\n"},
	} {
		if got, err := checkHistoryEntry(writeModule(t, files)); err == nil {
			t.Errorf("%s: 应当判失败，实际违规 %v", name, got)
		}
	}
}
