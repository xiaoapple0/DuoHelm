package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// dev 构建（本测试二进制没有注入版本与渠道）的内置更新配置必须是空的：没有更新源、信任公钥与默认清单地址。
func TestUpdateEnvEmptyForDevBuild(t *testing.T) {
	env := updateEnv()
	if len(env.Sources) != 0 || len(env.TrustKeys) != 0 || env.DefaultManifestURL != "" {
		t.Fatalf("dev 构建的内置更新配置应为空，实际 %+v", env)
	}
}

// run 装配的 cli.Env.Update 必须来自 updateEnv()（即 builtin.For(version)）：
// 写成字面量 updatecli.Env{...} 会让发布构建的渠道注入形同虚设，或把更新源写成不经审计的常量。
func TestRunWiresBuiltinUpdateEnv(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Update" {
			return true
		}
		found = true
		call, ok := kv.Value.(*ast.CallExpr)
		fn, isIdent := ast.Expr(nil), false
		if ok {
			fn = call.Fun
			_, isIdent = fn.(*ast.Ident)
		}
		if !ok || !isIdent || fn.(*ast.Ident).Name != "updateEnv" || len(call.Args) != 0 {
			t.Errorf("main.go 里 Update 字段必须是 updateEnv()，实际是 %T", kv.Value)
		}
		return true
	})
	if !found {
		t.Fatal("main.go 里没有找到 Update 字段的装配")
	}
}
