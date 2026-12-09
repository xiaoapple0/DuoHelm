package scheduler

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

// 本包与 civil 子包的非测试代码不得直接读取系统时间、使用定时器或基于墙钟的 context 超时：时间只能由调用方
// 作为参数传入，或经可注入的 Clock，否则测试就只能靠 sleep 与墙钟。context.WithTimeout / WithDeadline 内部用墙钟，
// 同样禁止（handler 超时必须用 Clock 的定时器配合 context.WithCancelCause 实现）。
// 唯一例外是 clock.go：守卫整个文件豁免（口径是文件级，不是只放行 systemClock 的某个方法）。
var forbiddenFuncs = map[string]map[string]bool{
	"time": {
		"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
		"Tick": true, "NewTimer": true, "NewTicker": true,
	},
	"context": {
		"WithTimeout": true, "WithTimeoutCause": true, "WithDeadline": true, "WithDeadlineCause": true,
	},
}

// timeViolations 返回 af 中对 "time" 与 "context" 包禁用函数的直接使用，以及无法静态判定的点导入。
// 同一文件可能以多个本地名（含别名）导入同一个包，所以收集全部本地名。
func timeViolations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	locals := map[string]string{} // 本地名 → 包路径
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
	if len(locals) == 0 {
		return out
	}
	ast.Inspect(af, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok {
			if p, ok := locals[id.Name]; ok && forbiddenFuncs[p][sel.Sel.Name] {
				out = append(out, fmt.Sprintf("%s: 直接使用 %s.%s；时间必须由调用方传入或经 Clock 注入", fset.Position(sel.Pos()), p, sel.Sel.Name))
			}
		}
		return true
	})
	return out
}

// clockFile 是唯一允许直接读取系统时间的文件。
const clockFile = "clock.go"

func TestNoDirectSystemTime(t *testing.T) {
	testsandbox.New(t)
	checked := 0
	for _, dir := range []string{".", "civil"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") || (dir == "." && filepath.Base(f) == clockFile) {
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
	}
	if checked == 0 {
		t.Fatal("没有检查到任何非测试源文件，守卫本身失效")
	}
}

func TestTimeViolationsFixtures(t *testing.T) {
	testsandbox.New(t)
	cases := map[string]struct {
		src  string
		want int
	}{
		"time.Now":                  {"package p\nimport \"time\"\nvar _ = time.Now\n", 1},
		"别名":                        {"package p\nimport tm \"time\"\nvar _ = tm.Sleep\n", 1},
		"多别名":                       {"package p\nimport (\n\t\"time\"\n\ttm \"time\"\n)\nvar _ = tm.After\nvar _ = time.Since\n", 2},
		"点导入":                       {"package p\nimport . \"time\"\n", 1},
		"time.Date合法":               {"package p\nimport \"time\"\nvar _ = time.Date\n", 0},
		"同名非time包":                  {"package p\nimport time \"example.com/other\"\nvar _ = time.Now\n", 0},
		"context.WithTimeout":       {"package p\nimport \"context\"\nvar _ = context.WithTimeout\n", 1},
		"context.WithDeadlineCause": {"package p\nimport \"context\"\nvar _ = context.WithDeadlineCause\n", 1},
		"context别名WithTimeoutCause": {"package p\nimport cx \"context\"\nvar _ = cx.WithTimeoutCause\n", 1},
		"context点导入":                {"package p\nimport . \"context\"\n", 1},
		"context.WithCancelCause合法": {"package p\nimport \"context\"\nvar _ = context.WithCancelCause\n", 0},
		"context.WithoutCancel合法":   {"package p\nimport \"context\"\nvar _ = context.WithoutCancel\n", 0},
		"同名非context包":               {"package p\nimport context \"example.com/other\"\nvar _ = context.WithTimeout\n", 0},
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
