package client

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// forbiddenTimeFuncs 是本包非 clock.go 文件里禁止直接使用的 time 函数：时间与定时必须经注入的 Clock。
var forbiddenTimeFuncs = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true,
}

// timeViolations 返回 af 里对 time 包的违规使用。按导入本地名收集（多别名、点导入都覆盖），不靠文件里写没写 "time."。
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
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && locals[id.Name] && forbiddenTimeFuncs[sel.Sel.Name] {
			out = append(out, fmt.Sprintf("%s: 直接使用 time.%s；时间必须经 Clock 注入", fset.Position(sel.Pos()), sel.Sel.Name))
		}
		return true
	})
	return out
}

func TestNoDirectSystemTimeOutsideClockFile(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "clock.go" {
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

// 守卫自身的对抗性用例：别名、同一文件多个别名、点导入、不相干的同名标识符与合法用法。
func TestTimeViolationsFixtures(t *testing.T) {
	cases := map[string]struct {
		src  string
		want int
	}{
		"time.Now":  {"package p\nimport \"time\"\nvar _ = time.Now\n", 1},
		"别名":        {"package p\nimport tm \"time\"\nvar _ = tm.Sleep\n", 1},
		"多别名":       {"package p\nimport (\n\t\"time\"\n\ttm \"time\"\n)\nvar _ = tm.After\nvar _ = time.Since\n", 2},
		"点导入":       {"package p\nimport . \"time\"\n", 1},
		"同名非time包":  {"package p\nimport time \"example.com/other\"\nvar _ = time.Now\n", 0},
		"time.Date": {"package p\nimport \"time\"\nvar _ = time.Date\n", 0},
		"Duration":  {"package p\nimport \"time\"\nvar _ time.Duration\n", 0},
	}
	for name, c := range cases {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "x.go", c.src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := timeViolations(fset, af); len(got) != c.want {
			t.Errorf("%s: 违规 %d 处 %v，期望 %d", name, len(got), got, c.want)
		}
	}
}
