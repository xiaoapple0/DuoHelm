package backfill

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 直接读取系统时间或创建定时器的函数。本包只经注入的 scheduler.Clock 取时间与计时；context.WithTimeout 只用来
// 限制一次请求或写库的时长，不在其中。
var forbiddenTimeFuncs = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true,
}

func timeViolations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	locals := map[string]bool{} // time 包的本地名，可以有多个
	for _, imp := range af.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p != "time" {
			continue
		}
		switch {
		case imp.Name == nil:
			locals["time"] = true
		case imp.Name.Name == ".":
			out = append(out, fmt.Sprintf("%s: 禁止点导入 time", fset.Position(imp.Pos())))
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
			out = append(out, fmt.Sprintf("%s: 直接使用 time.%s，应经 Clock", fset.Position(sel.Pos()), sel.Sel.Name))
		}
		return true
	})
	return out
}

func TestNoDirectSystemTime(t *testing.T) {
	testsandbox.New(t)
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

	for src, want := range map[string]int{
		"package p\nimport \"time\"\nvar _ = time.Now\n":                                          1,
		"package p\nimport (\n\t\"time\"\n\ttm \"time\"\n)\nvar _, _ = tm.NewTimer, time.Since\n": 2,
		"package p\nimport . \"time\"\n":                                                          1,
		"package p\nimport \"time\"\nfunc f() { time.Sleep(time.Second) }\n":                      1,
		"package p\nimport \"context\"\nvar _ = context.WithTimeout\n":                            0,
	} {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "x.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := timeViolations(fset, af); len(got) != want {
			t.Errorf("%q: 违规 %v，期望 %d 处", src, got, want)
		}
	}
}
