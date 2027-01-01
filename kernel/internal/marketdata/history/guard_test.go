package history

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 口径与 kernel/internal/scheduler 的时间守卫相同：非测试代码只能经 Clock 取时间与计时，
// context.WithTimeout / WithDeadline 内部用墙钟，同样禁止。整个 clock.go 文件豁免。
var forbiddenFuncs = map[string]map[string]bool{
	"time": {
		"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
		"Tick": true, "NewTimer": true, "NewTicker": true,
	},
	"context": {
		"WithTimeout": true, "WithTimeoutCause": true, "WithDeadline": true, "WithDeadlineCause": true,
	},
}

func timeViolations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	locals := map[string]string{} // 本地名 → 包路径；同一个包可以有多个本地名
	for _, imp := range af.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if forbiddenFuncs[p] == nil {
			continue
		}
		switch {
		case imp.Name == nil:
			locals[path.Base(p)] = p
		case imp.Name.Name == ".":
			out = append(out, fmt.Sprintf("%s: 禁止点导入 %s", fset.Position(imp.Pos()), p))
		case imp.Name.Name != "_":
			locals[imp.Name.Name] = p
		}
	}
	ast.Inspect(af, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok {
			if p, ok := locals[id.Name]; ok && forbiddenFuncs[p][sel.Sel.Name] {
				out = append(out, fmt.Sprintf("%s: 直接使用 %s.%s，应经 Clock", fset.Position(sel.Pos()), p, sel.Sel.Name))
			}
		}
		return true
	})
	return out
}

func TestNoDirectSystemTimeOutsideClockFile(t *testing.T) {
	testsandbox.New(t)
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

	for src, want := range map[string]int{
		"package p\nimport \"time\"\nvar _ = time.Now\n":                                       1,
		"package p\nimport (\n\t\"time\"\n\ttm \"time\"\n)\nvar _, _ = tm.After, time.Since\n": 2,
		"package p\nimport . \"time\"\n":                                                       1,
		"package p\nimport cx \"context\"\nvar _ = cx.WithTimeout\n":                           1,
		"package p\nimport \"context\"\nvar _ = context.WithCancelCause\n":                     0,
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
