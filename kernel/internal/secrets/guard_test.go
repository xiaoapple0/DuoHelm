package secrets

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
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

// 默认（不带 realkeyring 标签）的测试文件绝不能走生产的系统密钥库路径：
// 引用 BackendKeyring、productionKeyringDeps 或把 newPlatformKeyring 当作生产后端打开，都会在开发机上读写真实密钥库。
// 默认测试一律用假后端（fakeKeyring）、假 security（TestMain 再执行）或沙箱里的假总线地址。
// 同时钉住：至少有一个文件带 `//go:build realkeyring`，且该标签只出现在手动测试文件里。
func TestDefaultTestsNeverTouchRealKeyring(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := map[string]bool{"BackendKeyring": true, "productionKeyringDeps": true}
	tagged := 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		hasTag := false
		for _, line := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(line, "//go:build") && strings.Contains(line, "realkeyring") {
				hasTag = true
			}
		}
		if hasTag {
			tagged++
			if !strings.HasSuffix(f, "_realkeyring_test.go") {
				t.Errorf("%s: realkeyring 标签只允许出现在 *_realkeyring_test.go 里", f)
			}
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, src, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if ok && forbidden[id.Name] && f != "guard_test.go" {
				t.Errorf("%s: 默认测试不得引用 %s（会触碰真实系统密钥库；请用假后端，真实测试放 *_realkeyring_test.go）", f, id.Name)
			}
			return true
		})
	}
	if tagged == 0 {
		t.Error("没有找到带 //go:build realkeyring 的手动测试文件，守卫失效或手动测试被删除")
	}
}
