package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

func TestVersion(t *testing.T) {
	testsandbox.New(t)
	r := call(t, Env{Version: "dev"}, "--version")
	if r.code != 0 || r.err != nil {
		t.Fatalf("--version 退出码 %d, 错误 %v", r.code, r.err)
	}
	if want := "duohelm-gateway dev\n"; r.stdout != want {
		t.Errorf("--version 输出 = %q, 期望 %q", r.stdout, want)
	}
}

// 所有用法错误都必须是退出码 2、stdout 为空；并且用法错误优先于“无法连接网关”（参数校验发生在拨号之前）。
func TestUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"无参数":                         nil,
		"未知参数":                        {"--bogus"},
		"版本后多余参数":                     {"--version", "extra"},
		"未知子命令":                       {"frobnicate"},
		"serve 缺少 --listen":           {"serve"},
		"serve --listen 无端口":          {"serve", "--listen", "127.0.0.1"},
		"serve --listen 端口越界":         {"serve", "--listen", "127.0.0.1:65536"},
		"serve --listen 端口带符号":        {"serve", "--listen", "127.0.0.1:+80"},
		"serve --listen 端口前导零":        {"serve", "--listen", "127.0.0.1:0080"},
		"serve --listen 空白":           {"serve", "--listen", "  "},
		"serve 心跳超时为 0":               {"serve", "--listen", "127.0.0.1:0", "--heartbeat-timeout", "0"},
		"serve 心跳超时为负":                {"serve", "--listen", "127.0.0.1:0", "--heartbeat-timeout", "-1s"},
		"serve 心跳超时无法解析":              {"serve", "--listen", "127.0.0.1:0", "--heartbeat-timeout", "soon"},
		"serve 多余位置参数":                {"serve", "--listen", "127.0.0.1:0", "extra"},
		"显式空 --data-dir（serve）":       {"serve", "--listen", "127.0.0.1:0", "--data-dir", ""},
		"显式空 --data-dir（status）":      {"status", "--data-dir", ""},
		"纯空白 --data-dir":              {"status", "--data-dir", "   "},
		"pair --ttl 0":                {"pair", "--ttl", "0"},
		"pair --ttl 过大":               {"pair", "--ttl", "2h"},
		"pair --ttl 非整秒":              {"pair", "--ttl", "1500ms"},
		"pair --ttl 为负":               {"pair", "--ttl", "-5m"},
		"pair 多余位置参数":                 {"pair", "extra"},
		"unpair 不认识 --ttl":            {"unpair", "--ttl", "1m"},
		"status 未知参数":                 {"status", "--bogus"},
		"guard --max-per-minute 0":    {"guard", "--max-per-minute", "0"},
		"guard --max-per-minute 为负":   {"guard", "--max-per-minute", "-1"},
		"guard --max-per-minute 过大":   {"guard", "--max-per-minute", "4294967296"},
		"guard --max-per-minute 非数字":  {"guard", "--max-per-minute", "many"},
		"disable-execution 多余参数":      {"disable-execution", "now"},
		"enable-execution 不认识 --json": {"enable-execution", "--json"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			sb := testsandbox.New(t)
			// 数据目录里没有网关在运行：如果参数校验晚于拨号，这里会得到 3 而不是 2。
			full := append(append([]string{}, args...), "--data-dir", filepath.Join(sb.Root, "none"))
			if hasDataDir(args) {
				full = args
			}
			r := call(t, Env{}, full...)
			if r.code != exitUsage {
				t.Errorf("run(%q) 退出码 = %d (%v), 期望 2", full, r.code, r.err)
			}
			if r.stdout != "" {
				t.Errorf("用法错误时 stdout 应为空, 实际 %q", r.stdout)
			}
			if r.err == nil {
				t.Errorf("用法错误必须返回错误")
			}
		})
	}
}

func hasDataDir(args []string) bool {
	for _, a := range args {
		if a == "--data-dir" {
			return true
		}
	}
	return false
}

// 每个管理命令在网关不可达时都必须是退出码 3、stdout 为空，且错误文本不含 Token。
func TestUnreachableExitCode(t *testing.T) {
	adminCmds := [][]string{
		{"pair"}, {"pair", "--json"}, {"unpair"}, {"unpair", "--json"}, {"status"}, {"status", "--json"},
		{"guard"}, {"guard", "--json"}, {"guard", "--max-per-minute", "10"}, {"disable-execution"}, {"enable-execution"},
	}
	const (
		validToken = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" // 43 个字符的合法 Token 形态
	)

	setups := map[string]func(t *testing.T, dir string){
		"状态文件不存在": func(t *testing.T, dir string) {},
		"状态文件内容无效": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "gateway-api.json"), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"状态文件是目录": func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "gateway-api.json"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"状态文件残留且端口无人监听": func(t *testing.T, dir string) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			_ = ln.Close()
			st := apistate.State{Addr: addr, Token: validToken, PID: 1, StartedAtNs: 1}
			if err := apistate.WriteFile(dir, "gateway-api.json", st); err != nil {
				t.Fatal(err)
			}
		},
	}
	for sname, setup := range setups {
		for _, args := range adminCmds {
			t.Run(sname+"/"+strings.Join(args, " "), func(t *testing.T) {
				dir := filepath.Join(testsandbox.New(t).Root, "gw")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				setup(t, dir)
				r := call(t, Env{}, append(append([]string{}, args...), "--data-dir", dir)...)
				if r.code != exitUnreachable {
					t.Fatalf("退出码 = %d (%v), 期望 3", r.code, r.err)
				}
				if r.stdout != "" {
					t.Errorf("无法连接时 stdout 应为空, 实际 %q", r.stdout)
				}
				if strings.Contains(r.errText(), validToken) {
					t.Errorf("错误文本含 Token: %v", r.err)
				}
			})
		}
	}
}

func TestExitCodeMapping(t *testing.T) {
	if got := exitCode(nil); got != 0 {
		t.Errorf("exitCode(nil) = %d", got)
	}
	if got := exitCode(usagef("x")); got != 2 {
		t.Errorf("用法错误 = %d", got)
	}
	if got := exitCode(&unreachableError{msg: "x"}); got != 3 {
		t.Errorf("不可达 = %d", got)
	}
	if got := exitCode(errNoBackend); got != 1 {
		t.Errorf("其他错误 = %d", got)
	}
}
