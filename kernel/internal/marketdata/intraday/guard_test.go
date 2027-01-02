package intraday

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

// clockFile 是唯一可以调用 Clock.Now 的文件。
const clockFile = "clock.go"

// 直接读取系统时间或创建定时器的函数。context.WithTimeout / WithDeadline 只用来限制读写库的时长，不在其中。
var forbiddenTimeFuncs = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true,
}

func timeViolations(fset *token.FileSet, name string, af *ast.File) []string {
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
			return true
		}
		// 方法调用与方法值（传出 clock.Now）都算。
		if sel.Sel.Name == "Now" && name != clockFile {
			out = append(out, fmt.Sprintf("%s: 只有 %s 可以调用 Now", fset.Position(sel.Pos()), clockFile))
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
	checked, sawClock := 0, false
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		checked++
		sawClock = sawClock || f == clockFile
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		for _, v := range timeViolations(fset, f, af) {
			t.Error(v)
		}
	}
	if checked == 0 || !sawClock {
		t.Fatal("没有检查到源文件或 clock.go，守卫本身失效")
	}

	for _, tc := range []struct {
		name, src string
		want      int
	}{
		{"x.go", "package p\nimport \"time\"\nvar _ = time.Now\n", 1},
		{clockFile, "package p\nimport \"time\"\nvar _ = time.Now\n", 1},
		{"x.go", "package p\nimport (\n\t\"time\"\n\ttm \"time\"\n)\nvar _, _ = tm.NewTimer, time.Since\n", 2},
		{"x.go", "package p\nimport . \"time\"\n", 1},
		{"x.go", "package p\nfunc f(c interface{ Now() int }) { c.Now() }\n", 1},
		{"x.go", "package p\ntype s struct{ c interface{ Now() int } }\nfunc (v s) f() func() int { return v.c.Now }\n", 1},
		{clockFile, "package p\nfunc f(c interface{ Now() int }) { c.Now() }\n", 0},
		{"x.go", "package p\nimport \"context\"\nvar _ = context.WithTimeout\n", 0},
	} {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, tc.name, tc.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := timeViolations(fset, tc.name, af); len(got) != tc.want {
			t.Errorf("%s %q: 违规 %v，期望 %d 处", tc.name, tc.src, got, tc.want)
		}
	}
}
