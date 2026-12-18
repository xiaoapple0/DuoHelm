package remote

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestIsLoopbackAddr(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:8443", true},
		{"127.5.6.7:8443", true},
		{"[::1]:8443", true},
		{"[::ffff:127.0.0.1]:8443", true},
		// 非回环：监听全部网卡、局域网、Tailscale CGNAT、公网、IPv4-mapped 的非回环地址
		{"0.0.0.0:8443", false},
		{"[::]:8443", false},
		{"192.168.1.10:8443", false},
		{"100.64.0.1:8443", false},
		{"8.8.8.8:8443", false},
		{"[::ffff:192.168.1.10]:8443", false},
		{"[fe80::1%eth0]:8443", false},
		// 主机名一律不算回环（解析结果取决于 hosts 文件与 DNS）
		{"localhost:8443", false},
		{"LOCALHOST:8443", false},
		{"example.com:8443", false},
		{"127.0.0.1.example.com:8443", false},
	}
	for _, c := range cases {
		got, err := IsLoopbackAddr(c.addr)
		if err != nil {
			t.Errorf("IsLoopbackAddr(%q): %v", c.addr, err)
			continue
		}
		if got != c.want {
			t.Errorf("IsLoopbackAddr(%q) = %v，期望 %v", c.addr, got, c.want)
		}
	}
}

func TestIsLoopbackAddrRejectsMalformed(t *testing.T) {
	for _, addr := range []string{"", "127.0.0.1", ":8443", "127.0.0.1:0", "127.0.0.1:99999", "127.0.0.1:+80", "a b:80", "[::1]"} {
		if _, err := IsLoopbackAddr(addr); !errors.Is(err, ErrInvalid) {
			t.Errorf("IsLoopbackAddr(%q) 应返回 ErrInvalid，得到 %v", addr, err)
		}
	}
}

// 非回环地址没有 TLS 配置（mode 为空）必须被拒；回环地址无论有无 TLS 配置、哪种模式都放行；未知模式一律拒。
func TestCheckListenMatrix(t *testing.T) {
	nonLoopback := []string{"0.0.0.0:8443", "[::]:8443", "192.168.1.10:8443", "100.64.0.1:8443", "localhost:8443", "example.com:8443", "[::ffff:10.0.0.1]:8443"}
	loopback := []string{"127.0.0.1:8443", "[::1]:8443"}
	for _, addr := range nonLoopback {
		err := CheckListen(addr, "")
		if !errors.Is(err, ErrTLSRequired) || !errors.Is(err, ErrInvalid) {
			t.Errorf("CheckListen(%q, \"\") 应同时满足 ErrTLSRequired 与 ErrInvalid，得到 %v", addr, err)
		}
		for _, m := range []TLSMode{TLSAutoCA, TLSFiles} {
			if err := CheckListen(addr, m); err != nil {
				t.Errorf("CheckListen(%q, %q) 应放行: %v", addr, m, err)
			}
		}
	}
	for _, addr := range loopback {
		for _, m := range []TLSMode{"", TLSAutoCA, TLSFiles} {
			if err := CheckListen(addr, m); err != nil {
				t.Errorf("CheckListen(%q, %q) 应放行: %v", addr, m, err)
			}
		}
	}
	for _, addr := range append(nonLoopback, loopback...) {
		for _, m := range []TLSMode{"http", "plain", "none", "AUTO_CA", "off", " files"} {
			if err := CheckListen(addr, m); !errors.Is(err, ErrInvalid) || errors.Is(err, ErrTLSRequired) {
				t.Errorf("CheckListen(%q, %q) 应返回 ErrInvalid（未知模式），得到 %v", addr, m, err)
			}
		}
	}
}

// 选项结构里不得有“跳过 TLS / 允许非回环明文”之类的字段：没有布尔字段，字段名不含这类词。
func TestTLSOptionsHaveNoPlaintextSwitch(t *testing.T) {
	banned := []string{"plain", "insecure", "skip", "disable", "notls", "cleartext", "http", "allow", "unsafe", "bypass", "off"}
	for _, typ := range []reflect.Type{reflect.TypeFor[TLSOptions](), reflect.TypeFor[TLS]()} {
		for i := range typ.NumField() {
			f := typ.Field(i)
			if f.Type.Kind() == reflect.Bool {
				t.Errorf("%s.%s 是布尔字段：TLS 层不得有开关", typ.Name(), f.Name)
			}
			low := strings.ToLower(f.Name)
			for _, b := range banned {
				if strings.Contains(low, b) {
					t.Errorf("%s.%s 的名字含 %q：TLS 层不得有跳过 TLS 的选项", typ.Name(), f.Name, b)
				}
			}
		}
	}
}

// 非测试源码不得出现 InsecureSkipVerify，也不得调用 ListenAndServe（明文监听）。口径：只检查标识符名，不分析数据流，
// 所以它挡住的是最直白的写法；真正的约束是 CheckListen 与 TLSOptions 的结构（见上面的测试）。
func TestNoInsecureTLSIdentifiersInSource(t *testing.T) {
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
		ast.Inspect(af, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			switch id.Name {
			case "InsecureSkipVerify", "ListenAndServe":
				t.Errorf("%s: 禁止使用 %s", f, id.Name)
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatal("没有检查到任何非测试源文件，守卫本身失效")
	}
}
