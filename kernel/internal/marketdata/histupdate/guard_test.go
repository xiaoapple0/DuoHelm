package histupdate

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

// 守卫检查本包的非测试代码：导入限于白名单、不直接引用读系统时间或时区以及定时器的名字（context 里按墙钟
// 计时或启动协程的函数一并禁止）、没有 go 语句。它不追踪经其他包间接做的事。
var allowedImports = map[string]bool{
	"context": true, "database/sql": true, "errors": true, "fmt": true, "time": true,
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1": true,
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata":           true,
	"github.com/xiaoapple0/duohelm/kernel/internal/marketdata/barstore":  true,
	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil":      true,
	"github.com/xiaoapple0/duohelm/kernel/internal/store":                true,
}

var forbiddenNames = map[string]map[string]bool{
	"time": {
		"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
		"Tick": true, "NewTimer": true, "NewTicker": true, "Local": true, "LoadLocation": true,
	},
	"context": {
		"AfterFunc": true, "WithTimeout": true, "WithTimeoutCause": true, "WithDeadline": true, "WithDeadlineCause": true,
	},
}

func violations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	report := func(pos token.Pos, msg string) { out = append(out, fmt.Sprintf("%s: %s", fset.Position(pos), msg)) }
	locals := map[string]string{} // 本地名 → 包路径；同一个包可以有多个本地名
	for _, imp := range af.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if !allowedImports[p] {
			report(imp.Pos(), "不在导入白名单："+p)
		}
		if forbiddenNames[p] == nil {
			continue
		}
		switch {
		case imp.Name == nil:
			locals[p] = p
		case imp.Name.Name == ".":
			report(imp.Pos(), "禁止点导入 "+p)
		default:
			locals[imp.Name.Name] = p
		}
	}
	ast.Inspect(af, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt:
			report(n.Pos(), "不得启动协程")
		case *ast.SelectorExpr:
			if id, ok := n.X.(*ast.Ident); ok {
				if p, ok := locals[id.Name]; ok && forbiddenNames[p][n.Sel.Name] {
					report(n.Pos(), "不得使用 "+p+"."+n.Sel.Name)
				}
			}
		}
		return true
	})
	return out
}

func TestPackageGuard(t *testing.T) {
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

	for name, tc := range map[string]struct {
		src  string
		want int
	}{
		"禁用导入":          {`import ("os"; "log/slog"); var _, _ = os.Args, slog.Info`, 2},
		"历史入口包":         {`import _ "github.com/xiaoapple0/duohelm/kernel/internal/marketdata/history"`, 1},
		"审计与调度器":        {`import (_ "github.com/xiaoapple0/duohelm/kernel/internal/audit"; _ "github.com/xiaoapple0/duohelm/kernel/internal/scheduler")`, 2},
		"读系统时间":         {`import "time"; var _ = time.Now()`, 1},
		"别名与多别名":        {`import (a "time"; b "time"); var _, _ = a.Now, b.Local`, 2},
		"点导入":           {`import . "time"; var _ = Now`, 1},
		"context 墙钟与协程": {`import cx "context"; var _, _ = cx.WithTimeout, cx.AfterFunc`, 2},
		"协程":            {`func f() { go f() }`, 1},
		"允许的用法":         {`import ("context"; "time"); var _ time.Duration = time.Second; var _ = context.Background`, 0},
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
