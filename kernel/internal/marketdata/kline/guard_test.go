package kline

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

// 本包只做计算。守卫检查非测试代码：导入限于白名单、不直接引用 time 包里读系统时间或时区以及定时器的
// 名字、没有 go 语句。它不追踪经其他包间接做的事。
var allowedImports = map[string]bool{
	"cmp": true, "errors": true, "fmt": true, "math": true, "slices": true, "time": true,
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata":      true,
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil": true,
}

var forbiddenTimeNames = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true, "Local": true, "LoadLocation": true,
}

func violations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	report := func(pos token.Pos, msg string) { out = append(out, fmt.Sprintf("%s: %s", fset.Position(pos), msg)) }
	timeNames := map[string]bool{}
	for _, imp := range af.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if !allowedImports[p] {
			report(imp.Pos(), "不在导入白名单："+p)
		}
		if p != "time" {
			continue
		}
		switch {
		case imp.Name == nil:
			timeNames["time"] = true
		case imp.Name.Name == ".":
			report(imp.Pos(), "禁止点导入 time")
		default:
			timeNames[imp.Name.Name] = true
		}
	}
	ast.Inspect(af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt:
			report(n.Pos(), "不得启动协程")
		case *ast.SelectorExpr:
			if id, ok := n.X.(*ast.Ident); ok && timeNames[id.Name] && forbiddenTimeNames[n.Sel.Name] {
				report(n.Pos(), "不得使用 time."+n.Sel.Name)
			}
		}
		return true
	})
	return out
}

func TestPureComputationGuard(t *testing.T) {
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
		for _, v := range violations(fset, af) {
			t.Error(v)
		}
	}
	if checked == 0 {
		t.Fatal("没有检查到任何非测试源文件，守卫本身失效")
	}
}

func TestGuardFixtures(t *testing.T) {
	testsandbox.New(t)
	for name, tc := range map[string]struct {
		src  string
		want int
	}{
		"禁用导入":    {`import ("os"; "net/http"); var _, _ = os.Args, http.Get`, 2},
		"调度器包":    {`import _ "github.com/xiaoapple0/duohelm/kernel/internal/scheduler"`, 1},
		"读系统时间":   {`import "time"; var _ = time.Now()`, 1},
		"别名与多别名":  {`import (a "time"; b "time"); var _, _ = a.Now, b.Local`, 2},
		"点导入":     {`import . "time"; var _ = Now`, 1},
		"协程":      {`func f() { go f() }`, 1},
		"允许的时间类型": {`import "time"; var _ time.Duration = time.Second`, 0},
	} {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, "x.go", "package p; "+tc.src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := violations(fset, af); len(got) != tc.want {
			t.Errorf("%s：违规 %d 处，期望 %d：%v", name, len(got), tc.want, got)
		}
	}
}
