package secrets

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 本包的非测试代码：
//   - 不得引入 regexp（id 的格式以 manifest.ValidateIdentifier 为真相源，不得复制正则）；
//   - 不得导入 log / log/slog，也不得调用 fmt.Print*（本包自身不写任何日志，敏感值不落日志）。
func TestNoRegexpAndNoLogging(t *testing.T) {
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
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			switch p {
			case "regexp":
				t.Errorf("%s: 禁止导入 regexp（id 格式复用 manifest.ValidateIdentifier）", f)
			case "log", "log/slog":
				t.Errorf("%s: 禁止导入 %q（本包不写日志，敏感值不落日志）", f, p)
			}
		}
		ast.Inspect(af, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == "fmt" && strings.HasPrefix(sel.Sel.Name, "Print") {
				t.Errorf("%s: 禁止调用 fmt.%s（会把内容写到标准输出）", f, sel.Sel.Name)
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatal("没有检查到任何非测试源文件，守卫本身失效")
	}
}
