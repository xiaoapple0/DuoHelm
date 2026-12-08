package eventbus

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

// 本包的非测试代码不得直接读取系统时间或使用定时器：时间只能经 Clock 注入，否则测试就只能靠
// sleep 与墙钟。唯一例外是 clock.go：守卫整个文件豁免（口径是文件级，不是只放行 systemClock.Now）。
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

// clockFile 整个文件豁免：它是本包唯一定义 systemClock 的地方（守卫的口径是“文件级”，不是“函数级”）。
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
func TestTimeViolationsAdversarialFixtures(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want int
	}{
		{"plain", `package p
import "time"
var _ = time.Now()
`, 1},
		{"alias", `package p
import t1 "time"
var _ = t1.Now()
`, 1},
		{"two aliases, use of the first", `package p
import (
	t1 "time"
	t2 "time"
)
var _ = t1.Now()
var _ = t2.Sleep
`, 2},
		{"alias and plain", `package p
import (
	"time"
	t2 "time"
)
var _ = time.After(0)
var _ = t2.Tick
`, 2},
		{"dot import", `package p
import . "time"
var _ = Now()
`, 1},
		{"allowed use of time types", `package p
import "time"
var _ time.Duration
var _ = time.Second
`, 0},
		{"unrelated identifier named like the package", `package p
var time struct{ Now func() }
var _ = time.Now
`, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, "x.go", tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := timeViolations(fset, af); len(got) != tc.want {
				t.Fatalf("违规 %d 处，期望 %d：%v", len(got), tc.want, got)
			}
		})
	}
}
