package netguard

import (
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

// 本文件是“共用入口”的守卫：项目代码（非测试文件）不得绕过 internal/netguard 直接拨号。
//
// 禁止的写法（只看包级标识符，按 import 路径而不是包名识别，别名导入同样会被发现）：
//   - net：Dial、DialTimeout、DialTCP、DialUDP、DialIP、DialUnix、Dialer；
//   - net/http：DefaultClient、DefaultTransport、Get、Head、Post、PostForm、Transport（含字面量）；
//     以及没有 Transport 字段的 http.Client{} 字面量和 new(http.Client)，它们会悄悄使用 DefaultTransport；
//   - google.golang.org/grpc：Dial、DialContext、NewClient 的调用参数里必须出现 netguard.* 或 egress.*
//     （通常是 grpc.WithContextDialer(netguard.GRPCDialer("tcp"))；egress 是显式允许非回环白名单目标的另一个受控入口，
//     谁能导入它由 archtest R24 锁定）；
//   - http.Client 字面量的 Transport 缺失或显式为 nil 都会回退到 DefaultTransport，同样视为违规。
//
// 豁免：internal/netguard 与 internal/egress 本身（它们是受控入口的实现，必须直接使用 net.Dialer 与 http.Transport），
// 豁免按这两个目录的精确路径跳过整棵目录树；名字相近的目录（如 internal/egressx）与别处同名的目录
// （如 kernel/internal/egress）都照常扫描。
//
// 不覆盖（需要时人工审查）：声明为零值的 var c http.Client；其他第三方客户端库（websocket 等）；
// 经反射或接口间接取得的拨号器；net.Listen 等监听行为。

const (
	netguardImport = "github.com/xiaoapple0/duohelm/internal/netguard"
	egressImport   = "github.com/xiaoapple0/duohelm/internal/egress"
)

// exemptDirs 是实现受控入口本身、不受扫描约束的目录（相对模块根，精确匹配路径，整棵目录树都跳过）。
var exemptDirs = map[string]bool{"internal/netguard": true, "internal/egress": true}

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

// scanDirectDials 扫描 root 下（含子目录）所有非测试 Go 文件，返回违规位置。
// 自带 go.mod 的子目录是独立模块（如 probes/），不属于根模块，跳过；internal/netguard 与 internal/egress 自身也跳过。
func scanDirectDials(root string) ([]string, error) {
	var found []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch {
			case d.Name() == ".git" || d.Name() == "node_modules":
				return filepath.SkipDir
			case exemptDirs[rel]:
				return filepath.SkipDir
			case rel != "." && fileExists(filepath.Join(p, "go.mod")):
				return filepath.SkipDir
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
		found = append(found, scanFile(fset, file, rel)...)
		return nil
	})
	sort.Strings(found)
	return found, err
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func scanFile(fset *token.FileSet, file *ast.File, rel string) []string {
	// 本文件里 import 名 -> import 路径
	names := map[string]string{}
	for _, imp := range file.Imports {
		importPath, _ := strconv.Unquote(imp.Path.Value)
		name := path.Base(importPath)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[name] = importPath
	}
	pkgOf := func(e ast.Expr) string {
		if id, ok := e.(*ast.Ident); ok {
			return names[id.Name]
		}
		return ""
	}
	var out []string
	report := func(pos token.Pos, format string, args ...any) {
		out = append(out, fmt.Sprintf("%s:%d: %s", rel, fset.Position(pos).Line, fmt.Sprintf(format, args...)))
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
						if s, ok := m.(*ast.SelectorExpr); ok && (pkgOf(s.X) == netguardImport || pkgOf(s.X) == egressImport) {
							usesGuard = true
						}
						return !usesGuard
					})
				}
				if !usesGuard {
					report(n.Pos(), "grpc.%s 的参数里没有引用 netguard 或 egress（应使用 grpc.WithContextDialer(netguard.GRPCDialer(\"tcp\"))）", sel.Sel.Name)
				}
			}
		}
		return true
	})
	return out
}

// 真实仓库：除 internal/netguard 与 internal/egress（两个受控入口本身）外，项目代码不得绕过受控入口直接拨号。
func TestNoDirectDialOutsideNetguard(t *testing.T) {
	root := moduleRoot(t)
	found, err := scanDirectDials(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Errorf("绕过受控拨号入口: %s", f)
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if fileExists(filepath.Join(dir, "go.mod")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("找不到 go.mod，无法确定模块根目录")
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
		"http.DefaultClient":    `package x; import "net/http"; var c = http.DefaultClient`,
		"http.DefaultTransport": `package x; import "net/http"; var c = http.DefaultTransport`,
		"别名导入的 http":            `package x; import h "net/http"; func f() { h.Post("http://a", "", nil) }`,
		"无 Transport 的 Client":  `package x; import "net/http"; var c = &http.Client{Timeout: 1}`,
		"Transport 显式为 nil":     `package x; import "net/http"; var c = &http.Client{Transport: nil, Timeout: 1}`,
		"new(http.Client)":      `package x; import "net/http"; var c = new(http.Client)`,
		"自建 http.Transport":     `package x; import "net/http"; var t = &http.Transport{}`,
		"tls.Dial":              `package x; import "crypto/tls"; func f() { tls.Dial("tcp", "a:1", nil) }`,
		"tls.DialWithDialer":    `package x; import "crypto/tls"; func f() { tls.DialWithDialer(nil, "tcp", "a:1", nil) }`,
		"tls.Dialer":            `package x; import "crypto/tls"; var d = &tls.Dialer{}`,
		"smtp.Dial":             `package x; import "net/smtp"; func f() { smtp.Dial("a:25") }`,
		"rpc.DialHTTP":          `package x; import "net/rpc"; func f() { rpc.DialHTTP("tcp", "a:1") }`,
		"textproto.Dial":        `package x; import "net/textproto"; func f() { textproto.Dial("tcp", "a:1") }`,
		"grpc.NewClient 无守卫":    `package x; import "google.golang.org/grpc"; func f() { grpc.NewClient("a:1") }`,
		"grpc.Dial 无守卫":         `package x; import "google.golang.org/grpc"; func f() { grpc.Dial("a:1") }`,
	}
	for name, src := range violations {
		t.Run("违规/"+name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "go.mod", "module fixture\n")
			write(t, root, "pkg/x.go", src)
			found, err := scanDirectDials(root)
			if err != nil {
				t.Fatal(err)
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
		"经 egress 的 gRPC":           `package x; import ("google.golang.org/grpc"; "github.com/xiaoapple0/duohelm/internal/egress"); func f() { grpc.NewClient("a:1", grpc.WithContextDialer(egress.GRPCDialer(egress.Policy{}))) }`,
		"同名局部变量不是 net 包":            `package x; type d struct{}; func (d) Dial() {}; func f() { var net d; net.Dial() }`,
	}
	for name, src := range allowed {
		t.Run("合规/"+name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "go.mod", "module fixture\n")
			write(t, root, "pkg/x.go", src)
			found, err := scanDirectDials(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(found) != 0 {
				t.Errorf("守卫误报: %v", found)
			}
		})
	}

	t.Run("豁免/netguard 与 egress 自身、测试文件与独立模块", func(t *testing.T) {
		root := t.TempDir()
		bad := `package x; import "net"; func f() { net.Dial("tcp", "a:1") }`
		write(t, root, "go.mod", "module fixture\n")
		write(t, root, "internal/netguard/n.go", bad)
		write(t, root, "internal/egress/e.go", bad)
		write(t, root, "pkg/x_test.go", bad)
		write(t, root, "probes/p1/go.mod", "module probe\n")
		write(t, root, "probes/p1/main.go", bad)
		found, err := scanDirectDials(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 0 {
			t.Errorf("应被豁免的位置被扫出: %v", found)
		}
	})
}

// 豁免只认 internal/netguard 与 internal/egress 这两个精确路径：名字相近或别处同名的目录里的违规必须被扫出。
func TestExemptionIsExactPathOnly(t *testing.T) {
	bad := `package x; import "net"; func f() { net.Dial("tcp", "a:1") }`
	for _, rel := range []string{"internal/egressx/e.go", "internal/netguardx/n.go", "kernel/internal/egress/e.go", "gateway/internal/netguard/n.go", "internal/egress2/e.go"} {
		t.Run(rel, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range map[string]string{"go.mod": "module fixture\n", rel: bad} {
				p := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			found, err := scanDirectDials(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(found) == 0 {
				t.Errorf("%s 不在豁免范围内，违规必须被扫出", rel)
			}
		})
	}
}

// 本机插件通信包 kernel/internal/pluginipc 必须被守卫覆盖：真实的 dial.go 合规，
// 而把其中的 netguard 拨号器去掉（或改成直接 net.Dial）必须被扫出。
func TestScanCoversPluginIPCDial(t *testing.T) {
	realSrc, err := os.ReadFile(filepath.Join(moduleRoot(t), "kernel", "internal", "pluginipc", "dial.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(realSrc)
	const guarded = "grpc.WithContextDialer(netguard.GRPCDialer(network))"
	if !strings.Contains(src, guarded) {
		t.Fatalf("dial.go 不再包含 %q，请同步更新本守卫夹具", guarded)
	}
	scan := func(t *testing.T, content string) []string {
		t.Helper()
		root := t.TempDir()
		for rel, c := range map[string]string{
			"go.mod":                            "module fixture\n",
			"kernel/internal/pluginipc/dial.go": content,
		} {
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		found, err := scanDirectDials(root)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if found := scan(t, src); len(found) != 0 {
		t.Errorf("真实 dial.go 不应被扫出: %v", found)
	}
	if found := scan(t, strings.Replace(src, guarded, "grpc.WithAuthority(\"x\")", 1)); len(found) == 0 {
		t.Error("去掉 netguard 拨号器后 pluginipc/dial.go 必须被守卫扫出")
	}
	if found := scan(t, "package pluginipc\n\nimport \"net\"\n\nfunc f() { net.Dial(\"tcp\", \"127.0.0.1:1\") }\n"); len(found) == 0 {
		t.Error("pluginipc 包内的直接 net.Dial 必须被守卫扫出")
	}
}
