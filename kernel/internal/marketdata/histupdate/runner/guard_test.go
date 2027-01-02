package runner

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

// 口径与 kernel/internal/marketdata/calendar 的时间守卫相同：非测试代码只能经注入的 scheduler.Clock 取时间与计时，
// context 里按墙钟计时或启动协程的函数同样禁止，也不写 go 语句。本包没有任何豁免文件；不追踪经其他包间接做的事。
var forbiddenFuncs = map[string]map[string]bool{
	"time": {
		"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
		"Tick": true, "NewTimer": true, "NewTicker": true,
	},
	"context": {
		"AfterFunc": true, "WithTimeout": true, "WithTimeoutCause": true, "WithDeadline": true, "WithDeadlineCause": true,
	},
}

func timeViolations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	report := func(pos token.Pos, msg string) { out = append(out, fmt.Sprintf("%s: %s", fset.Position(pos), msg)) }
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
			report(imp.Pos(), "禁止点导入 "+p)
		case imp.Name.Name != "_":
			locals[imp.Name.Name] = p
		}
	}
	ast.Inspect(af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt:
			report(n.Pos(), "不得启动协程")
		case *ast.SelectorExpr:
			if id, ok := n.X.(*ast.Ident); ok {
				if p, ok := locals[id.Name]; ok && forbiddenFuncs[p][n.Sel.Name] {
					report(n.Pos(), "不得使用 "+p+"."+n.Sel.Name)
				}
			}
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
		"import \"time\"; var _ = time.Now":                               1,
		"import (a \"time\"; b \"time\"); var _, _ = a.After, b.NewTimer": 2,
		"import . \"time\"": 1,
		"import cx \"context\"; var _, _ = cx.WithTimeout, cx.AfterFunc": 2,
		"func f() { go f() }": 1,
		"import \"context\"; var _, _ = context.WithCancelCause, context.Cause": 0,
	} {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "x.go", "package p; "+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := timeViolations(fset, af); len(got) != want {
			t.Errorf("%q: 违规 %v，期望 %d 处", src, got, want)
		}
	}
}
