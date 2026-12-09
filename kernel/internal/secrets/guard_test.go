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

// 默认（不带 realkeyring 标签）的测试文件绝不能走生产的系统密钥库路径，否则会在开发机上读写真实密钥库。
// 默认测试一律用假后端（fakeKeyring）、假 security（TestMain 再执行）或沙箱里的假总线地址。本守卫机械检查两类东西：
//   - 标识符：生产入口与平台后端的构造 / 真实 DLL 过程（BackendKeyring、productionKeyringDeps、newPlatformKeyring、
//     windowsKeyring、linuxKeyring、securityBin、procCredWriteW / procCredReadW / procCredDelete）；
//   - 字符串字面量："keyring"（绕过 BackendKeyring 标识符的 Options{Backend: "keyring"}）与 "/usr/bin/security"。
//
// 并钉住：至少有一个文件带 //go:build realkeyring，且该标签只出现在 *_realkeyring_test.go 里。
// 它不是沙箱：写成别的办法（如反射、拼接字符串）仍能绕过，那类写法靠代码审查。
func TestDefaultTestsNeverTouchRealKeyring(t *testing.T) {
	forbiddenIdents := map[string]bool{
		"BackendKeyring": true, "productionKeyringDeps": true, "newPlatformKeyring": true,
		"windowsKeyring": true, "linuxKeyring": true, "securityBin": true,
		"procCredWriteW": true, "procCredReadW": true, "procCredDelete": true,
	}
	forbiddenLiterals := map[string]bool{"keyring": true, "/usr/bin/security": true}
	// 例外：keyring_linux_test.go 经 openLinuxWithBus 使用 newPlatformKeyring，而 openLinuxWithBus 总是先把
	// DBUS_SESSION_BUS_ADDRESS 指向沙箱里的假地址 / 假监听（该环境变量优先于所有回退路径），所以不会连接真实总线。
	exempt := map[string]map[string]bool{"keyring_linux_test.go": {"newPlatformKeyring": true}}

	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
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
		if f == "guard_test.go" {
			continue // 本文件的禁用清单自己会命中
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, src, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if forbiddenIdents[x.Name] && !exempt[f][x.Name] {
					t.Errorf("%s: 默认测试不得引用 %s（会触碰真实系统密钥库；请用假后端，真实测试放 *_realkeyring_test.go）", f, x.Name)
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					if v, err := strconv.Unquote(x.Value); err == nil && forbiddenLiterals[v] {
						t.Errorf("%s: 默认测试不得使用字符串字面量 %q（会选择真实系统密钥库后端或真实 security）", f, v)
					}
				}
			}
			return true
		})
	}
	if tagged == 0 {
		t.Error("没有找到带 //go:build realkeyring 的手动测试文件，守卫失效或手动测试被删除")
	}
}
