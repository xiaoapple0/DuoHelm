package scheduler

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

// 本包与 civil 子包的非测试代码不得直接读取系统时间或使用定时器：时间只能由调用方作为参数传入
// （运行引擎引入后经可注入的时钟），否则测试就只能靠 sleep 与墙钟。目前没有任何豁免文件。
var forbiddenTimeFuncs = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true,
}

// timeViolations 返回 af 中对 "time" 包禁用函数的直接使用，以及无法静态判定的点导入。
// 同一文件可能以多个本地名（含别名）导入 "time"，所以收集全部本地名。
func timeViolations(fset *token.FileSet, af *ast.File) []string {
	var out []string
	locals := map[string]bool{}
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
	if len(locals) == 0 {
		return out
	}
	ast.Inspect(af, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && locals[id.Name] && forbiddenTimeFuncs[sel.Sel.Name] {
			out = append(out, fmt.Sprintf("%s: 直接使用 time.%s；时间必须由调用方传入", fset.Position(sel.Pos()), sel.Sel.Name))
		}
		return true
	})
	return out
}

func TestNoDirectSystemTime(t *testing.T) {
	testsandbox.New(t)
	checked := 0
	for _, dir := range []string{".", "civil"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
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
		"time.Now":    {"package p\nimport \"time\"\nvar _ = time.Now\n", 1},
		"别名":          {"package p\nimport tm \"time\"\nvar _ = tm.Sleep\n", 1},
		"多别名":         {"package p\nimport (\n\t\"time\"\n\ttm \"time\"\n)\nvar _ = tm.After\nvar _ = time.Since\n", 2},
		"点导入":         {"package p\nimport . \"time\"\n", 1},
		"time.Date合法": {"package p\nimport \"time\"\nvar _ = time.Date\n", 0},
		"同名非time包":    {"package p\nimport time \"example.com/other\"\nvar _ = time.Now\n", 0},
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
