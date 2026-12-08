package eventbus

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 本包的非测试代码不得直接读取系统时间或使用定时器：时间只能经 Clock 注入（clock.go 里的
// systemClock 是唯一例外），否则测试就只能靠 sleep 与墙钟。
var forbiddenTimeFuncs = map[string]bool{
	"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true,
	"Tick": true, "NewTimer": true, "NewTicker": true,
}

func TestNoDirectSystemTimeOutsideClockFile(t *testing.T) {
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
		// 找出 "time" 包在本文件中的本地名（含别名）；点导入无法静态判定，直接禁止。
		local := ""
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p != "time" {
				continue
			}
			switch {
			case imp.Name == nil:
				local = "time"
			case imp.Name.Name == ".":
				t.Errorf("%s: 禁止点导入 time", f)
			case imp.Name.Name != "_":
				local = imp.Name.Name
			}
		}
		if local == "" {
			continue
		}
		ast.Inspect(af, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == local && forbiddenTimeFuncs[sel.Sel.Name] {
				t.Errorf("%s: 直接使用 time.%s；时间必须经 Clock 注入", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatal("没有检查到任何非测试源文件，守卫本身失效")
	}
}
