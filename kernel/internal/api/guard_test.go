package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 本包的非测试代码不得直接读取系统时间或使用定时器：时间只能经 Clock 注入，否则测试就只能靠 sleep 与墙钟。
// 唯一例外是 clock.go：守卫整个文件豁免（口径是文件级，不是只放行 systemClock.Now）。
var forbiddenTimeFuncs = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true,
}

// timeViolations 返回 af 中对 "time" 包禁用函数的直接使用，以及无法静态判定的点导入。
// 同一文件可能以多个本地名（含别名）导入 "time"，所以收集全部本地名，而不是只记最后一个。
func timeViolations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	locals := map[string]bool{}
	for _, imp := range af.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if p != "time" {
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
	if len(locals) == 0 {
		return out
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

const clockFile = "clock.go"

func TestNoDirectSystemTimeOutsideClockFile(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == clockFile {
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

// 守卫自身的对抗性用例：别名、同一文件多个别名、点导入、不相干的同名标识符。
func TestTimeViolationsFixtures(t *testing.T) {
	cases := map[string]struct {
		src  string
		want int
	}{
		"time.Now":    {"package p\nimport \"time\"\nvar _ = time.Now\n", 1},
		"别名":          {"package p\nimport tm \"time\"\nvar _ = tm.Sleep\n", 1},
		"多别名":         {"package p\nimport (\n\t\"time\"\n\ttm \"time\"\n)\nvar _ = tm.After\nvar _ = time.Since\n", 2},
		"点导入":         {"package p\nimport . \"time\"\n", 1},
		"time.Date合法": {"package p\nimport \"time\"\nvar _ = time.Date\n", 0},
		"同名非time包":    {"package p\nimport time \"example.com/other\"\nvar _ = time.Now\n", 0},
		"time.Unix合法": {"package p\nimport \"time\"\nvar _ = time.Unix\n", 0},
		"NewTicker":   {"package p\nimport \"time\"\nvar _ = time.NewTicker\n", 1},
		"AfterFunc":   {"package p\nimport \"time\"\nvar _ = time.AfterFunc\n", 1},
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

// 本包不得导入其他 kernel/internal 包（archtest R16 的就近守卫：archtest 的模块级扫描失败时，这里能最先定位）。
func TestNoKernelInternalImports(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if strings.Contains(p, "/kernel/internal/") && !strings.HasSuffix(p, "/kernel/internal/api") {
				t.Errorf("%s 导入了 %s：api 包不得依赖其他 kernel/internal 包", f, p)
			}
		}
	}
}
