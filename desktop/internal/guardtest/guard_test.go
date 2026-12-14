package guardtest

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// 本文件是根模块 internal/netguard/guard_test.go 在 desktop 模块里的同口径副本：
// desktop/ 是独立模块，根模块的扫描遇到 desktop/go.mod 会整体跳过，覆盖不到这里。
// 项目代码（非测试文件）不得绕过 internal/netguard 直接拨号，出站一律经根模块的 netguard。
//
// 禁止的写法（只看包级标识符，按 import 路径而不是包名识别，别名导入同样会被发现）：
//   - net：Dial、DialTimeout、DialTCP、DialUDP、DialIP、DialUnix、Dialer；
//   - net/http：DefaultClient、DefaultTransport、Get、Head、Post、PostForm、Transport（含字面量）；
//     以及没有非 nil Transport 的 http.Client{} 字面量和 new(http.Client)，它们会悄悄使用 DefaultTransport；
//   - crypto/tls、net/smtp、net/rpc、net/textproto 的拨号入口；
//   - google.golang.org/grpc：Dial、DialContext、NewClient 的调用参数里必须出现 netguard.*；
//   - 点导入上述任何一个包（`import . "net/http"` 之后直接写 Get 不会出现包名选择器，会绕过标识符检查，所以点导入本身就是违规）。
//
// 与根守卫的差异：多了点导入检查，且真实扫描要求至少扫到一个源文件（扫不到任何文件的守卫等于没有守卫）。
// 不覆盖（需要时人工审查）：声明为零值的 var c http.Client；其他第三方客户端库（websocket 等）；
// 经反射或接口间接取得的拨号器；net.Listen 等监听行为。
// 本文件的禁止清单与根守卫是两份拷贝：根守卫新增条目时需要同步这里（它们没有机械的漂移检查）。

const netguardImport = "github.com/xiaoapple0/duohelm/internal/netguard"

// forbidden 按 import 路径列出被禁止的包级标识符。
var forbidden = map[string]map[string]bool{
	"net": {
		"Dial": true, "DialTimeout": true, "DialTCP": true, "DialUDP": true, "DialIP": true, "DialUnix": true, "Dialer": true,
	},
	"net/http": {
		"DefaultClient": true, "DefaultTransport": true, "Get": true, "Head": true, "Post": true, "PostForm": true, "Transport": true,
	},
	"crypto/tls":    {"Dial": true, "DialWithDialer": true, "Dialer": true},
	"net/smtp":      {"Dial": true},
	"net/rpc":       {"Dial": true, "DialHTTP": true, "DialHTTPPath": true},
	"net/textproto": {"Dial": true},
}

// grpcDialFuncs 是必须在参数里引用 netguard 的 gRPC 拨号函数。
var grpcDialFuncs = map[string]bool{"Dial": true, "DialContext": true, "NewClient": true}

// scanDirectDials 扫描 root 下（含子目录）所有非测试 Go 文件，返回违规位置与扫描过的文件数。
// 自带 go.mod 的子目录是独立模块，不属于本模块，跳过。
func scanDirectDials(root string) (found []string, scanned int, err error) {
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch {
			case d.Name() == ".git" || d.Name() == "node_modules":
				return filepath.SkipDir
			case rel != ".":
				isModule, err := hasGoMod(p)
				if err != nil {
					return err
				}
				if isModule {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("解析 %s: %w", rel, err)
		}
		scanned++
		found = append(found, scanFile(fset, file, rel)...)
		return nil
	})
	sort.Strings(found)
	return found, scanned, err
}

// hasGoMod 判断目录 dir 是否自带 go.mod（即独立模块）。只有普通文件才算；名为 go.mod 的目录或符号链接等非常规写法，
// 以及除“不存在”之外的任何 Lstat 错误，一律返回错误（Fail-Closed），不能被当成“不是模块”而悄悄纳入或跳过扫描。
func hasGoMod(dir string) (bool, error) {
	p := filepath.Join(dir, "go.mod")
	info, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("检查 %s: %w", p, err)
	case !info.Mode().IsRegular():
		return false, fmt.Errorf("%s 存在但不是普通文件（%v）", p, info.Mode().Type())
	}
	return true, nil
}

func scanFile(fset *token.FileSet, file *ast.File, rel string) []string {
	var out []string
	report := func(pos token.Pos, format string, args ...any) {
		out = append(out, fmt.Sprintf("%s:%d: %s", rel, fset.Position(pos).Line, fmt.Sprintf(format, args...)))
	}
	// 本文件里 import 名 -> import 路径
	names := map[string]string{}
	for _, imp := range file.Imports {
		importPath, _ := strconv.Unquote(imp.Path.Value)
		name := path.Base(importPath)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." && (forbidden[importPath] != nil || importPath == "google.golang.org/grpc") {
			report(imp.Pos(), "点导入 %s 会绕过包级标识符检查，请改用带包名的写法", importPath)
		}
		names[name] = importPath
	}
	pkgOf := func(e ast.Expr) string {
		if id, ok := e.(*ast.Ident); ok {
			return names[id.Name]
		}
		return ""
	}
	isHTTPClient := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		return ok && pkgOf(sel.X) == "net/http" && sel.Sel.Name == "Client"
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if p := pkgOf(n.X); forbidden[p][n.Sel.Name] {
				report(n.Pos(), "直接使用 %s.%s，请改用 internal/netguard", p, n.Sel.Name)
			}
		case *ast.CompositeLit:
			if isHTTPClient(n.Type) {
				hasTransport := false
				for _, el := range n.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Transport" {
							// 显式写 Transport: nil 与不写等价，运行时同样回退到 http.DefaultTransport
							if v, ok := kv.Value.(*ast.Ident); !ok || v.Name != "nil" {
								hasTransport = true
							}
						}
					}
				}
				if !hasTransport {
					report(n.Pos(), "http.Client 字面量没有设置非 nil 的 Transport，会使用 http.DefaultTransport；请用 netguard.NewHTTPClient()")
				}
			}
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "new" && len(n.Args) == 1 && isHTTPClient(n.Args[0]) {
				report(n.Pos(), "new(http.Client) 会使用 http.DefaultTransport；请用 netguard.NewHTTPClient()")
			}
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && pkgOf(sel.X) == "google.golang.org/grpc" && grpcDialFuncs[sel.Sel.Name] {
				usesGuard := false
				for _, arg := range n.Args {
					ast.Inspect(arg, func(m ast.Node) bool {
						if s, ok := m.(*ast.SelectorExpr); ok && pkgOf(s.X) == netguardImport {
							usesGuard = true
						}
						return !usesGuard
					})
				}
				if !usesGuard {
					report(n.Pos(), "grpc.%s 的参数里没有引用 netguard（应使用 grpc.WithContextDialer(netguard.GRPCDialer(\"tcp\"))）", sel.Sel.Name)
				}
			}
		}
		return true
	})
	return out
}

// 真实 desktop 模块：项目代码不得绕过受控入口直接拨号。
func TestNoDirectDialInDesktop(t *testing.T) {
	root := moduleRoot(t)
	found, scanned, err := scanDirectDials(root)
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatalf("在 %s 下没有扫描到任何非测试 Go 文件，守卫本身失效", root)
	}
	for _, f := range found {
		t.Errorf("绕过受控拨号入口: %s", f)
	}
}

// moduleRoot 返回 desktop 模块根目录，并确认它确实是 desktop 模块（防止在目录结构变化后悄悄扫到别处）。
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			if !strings.HasPrefix(strings.ReplaceAll(string(data), "\r\n", "\n"), "module github.com/xiaoapple0/duohelm/desktop\n") {
				t.Fatalf("%s/go.mod 不是 desktop 模块", dir)
			}
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("找不到 desktop/go.mod，无法确定模块根目录")
		}
		dir = parent
	}
}

// 守卫自身的反例：每一种违规写法都必须被扫出，合规写法一个都不能误报。
func TestScanDirectDialsFixtures(t *testing.T) {
	write := func(t *testing.T, root, rel, src string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	violations := map[string]string{
		"net.Dial":              `package x; import "net"; func f() { net.Dial("tcp", "a:1") }`,
		"net.DialTimeout":       `package x; import "net"; func f() { net.DialTimeout("tcp", "a:1", 0) }`,
		"net.Dialer":            `package x; import "net"; var d = &net.Dialer{}`,
		"别名导入的 net":             `package x; import n "net"; func f() { n.Dial("tcp", "a:1") }`,
		"http.Get":              `package x; import "net/http"; func f() { http.Get("http://a") }`,
		"http.Post":             `package x; import "net/http"; func f() { http.Post("http://a", "", nil) }`,
		"http.DefaultClient":    `package x; import "net/http"; var c = http.DefaultClient`,
		"http.DefaultTransport": `package x; import "net/http"; var c = http.DefaultTransport`,
		"别名导入的 http":            `package x; import h "net/http"; func f() { h.Post("http://a", "", nil) }`,
		"无 Transport 的 Client":  `package x; import "net/http"; var c = &http.Client{Timeout: 1}`,
		"Transport 显式为 nil":     `package x; import "net/http"; var c = &http.Client{Transport: nil, Timeout: 1}`,
		"new(http.Client)":      `package x; import "net/http"; var c = new(http.Client)`,
		"裸 http.Transport{}":    `package x; import "net/http"; var t = &http.Transport{}`,
		"tls.Dial":              `package x; import "crypto/tls"; func f() { tls.Dial("tcp", "a:1", nil) }`,
		"tls.DialWithDialer":    `package x; import "crypto/tls"; func f() { tls.DialWithDialer(nil, "tcp", "a:1", nil) }`,
		"tls.Dialer":            `package x; import "crypto/tls"; var d = &tls.Dialer{}`,
		"smtp.Dial":             `package x; import "net/smtp"; func f() { smtp.Dial("a:25") }`,
		"rpc.DialHTTP":          `package x; import "net/rpc"; func f() { rpc.DialHTTP("tcp", "a:1") }`,
		"textproto.Dial":        `package x; import "net/textproto"; func f() { textproto.Dial("tcp", "a:1") }`,
		"grpc.NewClient 无守卫":    `package x; import "google.golang.org/grpc"; func f() { grpc.NewClient("a:1") }`,
		"grpc.Dial 无守卫":         `package x; import "google.golang.org/grpc"; func f() { grpc.Dial("a:1") }`,
		"点导入 net/http":          `package x; import . "net/http"; func f() { Get("http://a") }`,
		"点导入 net":               `package x; import . "net"; func f() { Dial("tcp", "a:1") }`,
	}
	for name, src := range violations {
		t.Run("违规/"+name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "go.mod", "module fixture\n")
			write(t, root, "pkg/x.go", src)
			found, scanned, err := scanDirectDials(root)
			if err != nil {
				t.Fatal(err)
			}
			if scanned != 1 {
				t.Fatalf("应扫描 1 个文件，实际 %d", scanned)
			}
			if len(found) == 0 {
				t.Errorf("守卫没有发现违规写法: %s", src)
			}
		})
	}

	allowed := map[string]string{
		"net.Listen 与 JoinHostPort": `package x; import "net"; func f() { net.Listen("tcp", "127.0.0.1:0"); net.JoinHostPort("a", "1") }`,
		"http.NewRequest 与 Server":  `package x; import "net/http"; var s = &http.Server{}; func f() { http.NewRequest("GET", "http://a", nil) }`,
		"带 Transport 的 Client":      `package x; import ("net/http"; "github.com/xiaoapple0/duohelm/internal/netguard"); var c = &http.Client{Transport: netguard.NewTransport(), Timeout: 1}`,
		"Client 作为类型使用":             `package x; import "net/http"; func f(c *http.Client) *http.Client { return c }`,
		"经 netguard 的 gRPC":         `package x; import ("google.golang.org/grpc"; "github.com/xiaoapple0/duohelm/internal/netguard"); func f() { grpc.NewClient("a:1", grpc.WithContextDialer(nil), grpc.WithAuthority("x"), grpc.WithContextDialer(netguard.GRPCDialer("tcp"))) }`,
		"同名局部变量不是 net 包":            `package x; type d struct{}; func (d) Dial() {}; func f() { var net d; net.Dial() }`,
		"下划线导入":                     `package x; import _ "net/http"`,
	}
	for name, src := range allowed {
		t.Run("合规/"+name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "go.mod", "module fixture\n")
			write(t, root, "pkg/x.go", src)
			found, _, err := scanDirectDials(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(found) != 0 {
				t.Errorf("守卫误报: %v", found)
			}
		})
	}

	t.Run("豁免/测试文件与独立模块", func(t *testing.T) {
		root := t.TempDir()
		bad := `package x; import "net"; func f() { net.Dial("tcp", "a:1") }`
		write(t, root, "go.mod", "module fixture\n")
		write(t, root, "pkg/x_test.go", bad)
		write(t, root, "nested/go.mod", "module nested\n")
		write(t, root, "nested/main.go", bad)
		found, scanned, err := scanDirectDials(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 0 || scanned != 0 {
			t.Errorf("应被豁免的位置被扫出: %v（扫描文件数 %d）", found, scanned)
		}
	})

	t.Run("名为 go.mod 的目录是错误而不是模块边界", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "go.mod", "module fixture\n")
		write(t, root, "pkg/go.mod/keep.txt", "x")
		write(t, root, "pkg/x.go", `package x; import "net"; func f() { net.Dial("tcp", "a:1") }`)
		if _, _, err := scanDirectDials(root); err == nil {
			t.Error("pkg/go.mod 是目录：守卫必须报错（fail-closed），不能当成独立模块跳过整个 pkg")
		}
	})

	t.Run("无法解析的源文件是错误而不是跳过", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "go.mod", "module fixture\n")
		write(t, root, "pkg/x.go", "package x; func (")
		if _, _, err := scanDirectDials(root); err == nil {
			t.Error("语法错误的文件必须让守卫报错（fail-closed），不能静默跳过")
		}
	})
}
