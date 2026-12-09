package secrets

import (
	"go/ast"
	"go/build/constraint"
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
		mentions, hasTag, err := realkeyringHeader(src)
		switch {
		case err != nil:
			t.Errorf("%s: 无法解析文件头部的构建约束（守卫按失败处理）：%v", f, err)
		case mentions && !hasTag:
			t.Errorf("%s: 构建约束提到了 realkeyring，但它不是必需条件（否定或 || 会让文件进入默认构建）", f)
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

// realkeyringConstraint 解析一行 //go:build，返回它是否提到 realkeyring 标签，以及 realkeyring 是否是必需条件
// （realkeyring 为假时整个约束为假，其余标签按真处理：realkeyring、realkeyring && darwin 是必需；
// !realkeyring、realkeyring || linux 不是）。不是 //go:build 行时两者皆为 false。
// 用标准库 go/build/constraint 解析，不自己切字符串：否定、括号、||、行尾注释都按真实语义处理；解析失败返回错误。
func realkeyringConstraint(line string) (mentions, gated bool, err error) {
	line = strings.TrimSpace(line)
	if !constraint.IsGoBuild(line) {
		return false, false, nil
	}
	expr, err := constraint.Parse(line)
	if err != nil {
		return false, false, err
	}
	mentions = strings.Contains(line, "realkeyring")
	if !mentions {
		return false, false, nil
	}
	return true, !expr.Eval(func(tag string) bool { return tag != "realkeyring" }), nil
}

func TestRealkeyringConstraint(t *testing.T) {
	cases := []struct {
		line           string
		mentions, gate bool
		wantErr        bool
	}{
		{"//go:build realkeyring", true, true, false},
		{"//go:build realkeyring && darwin", true, true, false},
		{"//go:build (realkeyring && darwin)", true, true, false},
		{"//go:build realkeyring // 行尾注释不是合法约束", false, false, true}, // 解析失败 → 守卫按失败处理
		{"//go:build !realkeyring", true, false, false},
		{"//go:build realkeyring || linux", true, false, false},
		{"//go:build linux", false, false, false},
		{"// go:build realkeyring", false, false, false}, // 不是约束行（有空格）
		{"package secrets", false, false, false},
		{"//go:build realkeyring &&", false, false, true},
	}
	for _, c := range cases {
		m, g, err := realkeyringConstraint(c.line)
		if (err != nil) != c.wantErr || m != c.mentions || g != c.gate {
			t.Errorf("%q → mentions=%v gated=%v err=%v；期望 %v %v err=%v", c.line, m, g, err, c.mentions, c.gate, c.wantErr)
		}
	}
}

// realkeyringHeader 只在 Go 真正认的位置找构建约束：package 子句之前、独立成行的 // 行注释，且不是包文档注释
// （紧贴 package、中间没有空行的那一组）。放在 /* */ 里、package 之后、或原始字符串里的 //go:build 行都不是约束——
// 文件仍然会进入默认构建，所以守卫必须把它当作“没有标签”去扫描，而不是被一行文本骗过去。
func realkeyringHeader(src []byte) (mentions, gated bool, err error) {
	af, err := parser.ParseFile(token.NewFileSet(), "", src, parser.ParseComments|parser.PackageClauseOnly)
	if err != nil {
		return false, false, err
	}
	for _, group := range af.Comments {
		if group.End() > af.Package || group == af.Doc {
			continue
		}
		for _, c := range group.List {
			if !strings.HasPrefix(c.Text, "//") {
				continue
			}
			m, g, err := realkeyringConstraint(c.Text)
			if err != nil {
				return false, false, err
			}
			mentions = mentions || m
			gated = gated || g
		}
	}
	return mentions, gated, nil
}

func TestRealkeyringHeader(t *testing.T) {
	cases := []struct {
		name           string
		src            string
		mentions, gate bool
		wantErr        bool
	}{
		{"头部必需标签", "//go:build realkeyring\n\npackage x\n", true, true, false},
		{"头部 && 其他平台", "//go:build realkeyring && darwin\n\npackage x\n", true, true, false},
		{"头部否定", "//go:build !realkeyring\n\npackage x\n", true, false, false},
		{"头部 ||", "//go:build realkeyring || linux\n\npackage x\n", true, false, false},
		{"版权注释之后的约束", "// Copyright\n\n//go:build realkeyring\n\npackage x\n", true, true, false},
		{"package 之后的约束不算", "package x\n\n//go:build realkeyring\n\nvar _ = 1\n", false, false, false},
		{"头部 /* */ 块里的约束不算", "/*\n//go:build realkeyring\n*/\n\npackage x\n", false, false, false},
		{"原始字符串里的约束不算", "package x\n\nvar s = `\n//go:build realkeyring\n`\n", false, false, false},
		{"紧贴 package 的包文档注释不算", "//go:build realkeyring\npackage x\n", false, false, false},
		{"头部约束语法错误", "//go:build realkeyring &&\n\npackage x\n", false, false, true},
		{"无法解析的源码", "this is not go", false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, g, err := realkeyringHeader([]byte(c.src))
			if (err != nil) != c.wantErr || m != c.mentions || g != c.gate {
				t.Errorf("mentions=%v gated=%v err=%v；期望 %v %v err=%v", m, g, err, c.mentions, c.gate, c.wantErr)
			}
		})
	}
}
