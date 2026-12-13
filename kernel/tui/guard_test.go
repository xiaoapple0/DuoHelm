package tui

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// 本包取当前时间只经注入的 client.Clock：非测试文件不得直接使用 time 包里读系统时间或创建定时器的函数。
var forbiddenTimeFuncs = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true,
}

func timeViolations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	locals := map[string]bool{}
	for _, imp := range af.Imports {
		if strings.Trim(imp.Path.Value, `"`) != "time" {
			continue
		}
		switch {
		case imp.Name == nil:
			locals["time"] = true
		case imp.Name.Name == ".":
			out = append(out, fmt.Sprintf("%s: 点导入 time 会绕过检查", fset.Position(imp.Pos())))
		case imp.Name.Name != "_":
			locals[imp.Name.Name] = true
		}
	}
	ast.Inspect(af, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && locals[id.Name] && forbiddenTimeFuncs[sel.Sel.Name] {
				out = append(out, fmt.Sprintf("%s: 直接使用 time.%s；时间必须经 Config.Clock 注入", fset.Position(sel.Pos()), sel.Sel.Name))
			}
		}
		return true
	})
	return out
}

func TestNoDirectSystemTime(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		checked++
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		for _, v := range timeViolations(fset, af) {
			t.Error(v)
		}
	}
	if checked == 0 {
		t.Fatal("没有检查到任何非测试源文件，守卫本身失效")
	}
}

func TestTimeViolationsFixtures(t *testing.T) {
	cases := map[string]struct {
		src  string
		want int
	}{
		"time.Now":    {"package p\nimport \"time\"\nvar _ = time.Now\n", 1},
		"别名":          {"package p\nimport tm \"time\"\nvar _ = tm.Since\n", 1},
		"点导入":         {"package p\nimport . \"time\"\n", 1},
		"time.Unix合法": {"package p\nimport \"time\"\nvar _ = time.Unix\n", 0},
		"同名非time包":    {"package p\nimport time \"example.com/other\"\nvar _ = time.Now\n", 0},
	}
	for name, c := range cases {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "x.go", c.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := timeViolations(fset, af); len(got) != c.want {
			t.Errorf("%s: 违规 %d 处 %v，期望 %d", name, len(got), got, c.want)
		}
	}
}
