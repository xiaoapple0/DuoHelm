package proctree

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// jobInfoWrappers：x/sys/windows 里以 uintptr 接收缓冲区地址的 Job 函数 → 本包唯一允许使用它的封装（见 proctree_windows.go）。
var jobInfoWrappers = map[string]string{
	"SetInformationJobObject":   "setJobInfo",
	"QueryInformationJobObject": "queryJobInfo",
}

// jobInfoViolations 按标识符名查找，不看限定名，所以导入别名、点导入与取函数值都算使用；字符串与注释不算。
// 封装内还必须有对 Pin 的调用：设置路径读到旧栈时内容往往还在，行为测试不一定能发现漏掉固定。
// 它不检查 Pin 的参数与先后顺序，也不检查经 LazyProc.Call 的调用（Call 带 //go:uintptrescapes，参数会逃逸到堆上）。
func jobInfoViolations(fset *token.FileSet, af *ast.File) (violations, wrapped []string) {
	for _, decl := range af.Decls {
		owner := ""
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			owner = fn.Name.Name
		}
		var used []string
		pins := false
		ast.Inspect(decl, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Pin" {
					pins = true
				}
			case *ast.Ident:
				wrapper, ok := jobInfoWrappers[n.Name]
				switch {
				case !ok:
				case owner != wrapper:
					violations = append(violations, fmt.Sprintf("%s: 直接使用 %s；必须经 %s", fset.Position(n.Pos()), n.Name, wrapper))
				default:
					used = append(used, n.Name)
				}
			}
			return true
		})
		if len(used) > 0 && !pins {
			violations = append(violations, fmt.Sprintf("%s: %s 没有用 runtime.Pinner 固定缓冲区", fset.Position(decl.Pos()), owner))
		}
		wrapped = append(wrapped, used...)
	}
	return violations, wrapped
}

func TestJobInfoOnlyThroughPinnedWrappers(t *testing.T) {
	files, err := filepath.Glob("*.go") // 含测试文件与其他平台的文件
	if err != nil {
		t.Fatal(err)
	}
	var wrapped []string
	for _, name := range files {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		v, w := jobInfoViolations(fset, af)
		for _, msg := range v {
			t.Error(msg)
		}
		wrapped = append(wrapped, w...)
	}
	slices.Sort(wrapped)
	if want := []string{"QueryInformationJobObject", "SetInformationJobObject"}; !slices.Equal(wrapped, want) {
		t.Errorf("封装内的调用 = %v，期望恰为 %v（封装改名或移走时须同步更新本守卫）", wrapped, want)
	}
}

func TestJobInfoGuardDetectsBypasses(t *testing.T) {
	const pinned = "func queryJobInfo() { var p runtime.Pinner; p.Pin(x); windows.QueryInformationJobObject() }"
	cases := map[string]struct {
		src  string
		want string // 空表示应当放行
	}{
		"封装内且已固定":     {pinned, ""},
		"注释与字符串":      {"// QueryInformationJobObject\nvar s = \"SetInformationJobObject\"", ""},
		"封装外直接调用":     {"func f() { windows.QueryInformationJobObject() }", "必须经 queryJobInfo"},
		"导入别名":        {"func f() { w.SetInformationJobObject() }", "必须经 setJobInfo"},
		"点导入":         {"func f() { SetInformationJobObject() }", "必须经 setJobInfo"},
		"取函数值":        {"var q = windows.QueryInformationJobObject", "必须经 queryJobInfo"},
		"同名方法不是封装":    {"func (t *tree) queryJobInfo() { p.Pin(x); windows.QueryInformationJobObject() }", "必须经 queryJobInfo"},
		"用错封装":        {"func setJobInfo() { p.Pin(x); windows.QueryInformationJobObject() }", "必须经 queryJobInfo"},
		"封装内漏掉固定":     {"func setJobInfo() { windows.SetInformationJobObject() }", "没有用 runtime.Pinner"},
		"只提到 Pin 不调用": {"func setJobInfo() { _ = p.Pin; windows.SetInformationJobObject() }", "没有用 runtime.Pinner"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, "x.go", "package p\n"+tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			v, _ := jobInfoViolations(fset, af)
			if tc.want == "" {
				if len(v) != 0 {
					t.Fatalf("应当放行，实际 %v", v)
				}
				return
			}
			if len(v) != 1 || !strings.Contains(v[0], tc.want) {
				t.Fatalf("违规 = %v，期望恰有一条且含 %q", v, tc.want)
			}
		})
	}
}
