package config

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 本包的非测试代码不得自己引入正则（namespace / key 的格式以 manifest 导出的校验函数为唯一真相源，
// 不得复制正则），也不得直接读取系统时间（时间经 audit.Clock 注入）。
func TestNoRegexpAndNoDirectSystemTime(t *testing.T) {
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
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("解析 %s: %v", f, err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == "regexp" || p == "time" {
				t.Errorf("%s: 禁止导入 %q（格式校验复用 manifest，时间经 audit.Clock 注入）", f, p)
			}
		}
	}
	if checked == 0 {
		t.Fatal("没有检查到任何非测试源文件，守卫本身失效")
	}
}
