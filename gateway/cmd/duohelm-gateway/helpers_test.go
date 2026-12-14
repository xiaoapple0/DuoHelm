package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// syncBuffer 是并发安全的输出缓冲（serve 的日志在另一个 goroutine 里写）。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// result 是一次命令行调用的结果。
type result struct {
	stdout, stderr string
	code           int
	err            error
}

// call 在沙箱环境下执行一次命令行调用（不含 serve 的长期运行场景）。
func call(t *testing.T, env Env, args ...string) result {
	t.Helper()
	var so, se syncBuffer
	env.Stdout, env.Stderr = &so, &se
	if env.Version == "" {
		env.Version = "test"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code, err := run(ctx, args, env)
	return result{stdout: so.String(), stderr: se.String(), code: code, err: err}
}

// errText 返回 main 会打印给用户的错误文本（没有错误时为空）。
func (r result) errText() string {
	if r.err == nil {
		return ""
	}
	return r.err.Error()
}

// gateway 是一个在本进程里运行的真实 duohelm-gateway serve（回环监听、临时数据目录）。
type gateway struct {
	t      *testing.T
	env    Env
	dir    string
	logs   *syncBuffer
	cancel context.CancelFunc
	done   chan struct{}
	err    error // serve 的返回值；done 关闭后可读

	mu      sync.Mutex
	outputs []string // 命令输出与日志，供敏感值检查
}

// startGateway 启动网关并等到管理服务就绪。dir 为空时在沙箱里建新目录；extra 是追加给 serve 的参数。
func startGateway(t *testing.T, env Env, dir string, extra ...string) *gateway {
	t.Helper()
	if dir == "" {
		dir = filepath.Join(testsandbox.New(t).Root, "gw")
	}
	g := &gateway{t: t, env: env, dir: dir, logs: &syncBuffer{}, done: make(chan struct{})}
	g.env.Stdout, g.env.Stderr = &syncBuffer{}, g.logs
	if g.env.Version == "" {
		g.env.Version = "test"
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	args := append([]string{"serve", "--data-dir", dir, "--listen", "127.0.0.1:0"}, extra...)
	go func() {
		defer close(g.done)
		g.err = execute(ctx, args, g.env)
	}()
	t.Cleanup(func() {
		g.stop()
		if g.err != nil {
			t.Errorf("serve 退出时返回错误: %v", g.err)
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := apistate.ReadFile(dir, "gateway-api.json"); err == nil {
			return g
		}
		select {
		case <-g.done:
			t.Fatalf("serve 启动期间退出: %v\n日志:\n%s", g.err, g.logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待网关就绪超时\n日志:\n%s", g.logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stop 请求停机并等待 serve 返回（可重复调用）。
func (g *gateway) stop() {
	g.t.Helper()
	g.cancel()
	select {
	case <-g.done:
	case <-time.After(30 * time.Second):
		g.t.Error("serve 停机超时")
	}
}

// run 对这个网关执行一条管理命令，并记录输出供敏感值检查（pair 的标准输出除外，见 runPair）。
func (g *gateway) run(args ...string) result {
	g.t.Helper()
	r := call(g.t, g.env, append(args, "--data-dir", g.dir)...)
	g.record(r.stderr, r.errText())
	if len(args) == 0 || args[0] != "pair" {
		g.record(r.stdout)
	}
	return r
}

func (g *gateway) record(s ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.outputs = append(g.outputs, s...)
}

// state 读取网关当前的状态文件。
func (g *gateway) state() apistate.State {
	g.t.Helper()
	s, err := apistate.ReadFile(g.dir, "gateway-api.json")
	if err != nil {
		g.t.Fatalf("读取 gateway-api.json: %v", err)
	}
	return s
}

// status 取 status --json 的结果。
func (g *gateway) status() map[string]any {
	g.t.Helper()
	r := g.run("status", "--json")
	if r.code != 0 {
		g.t.Fatalf("status --json 退出码 %d: %v", r.code, r.err)
	}
	return parseJSON(g.t, r.stdout)
}

// assertNoSecrets 检查记录下来的全部输出与日志里没有给定的敏感文本。
func (g *gateway) assertNoSecrets(secrets ...string) {
	g.t.Helper()
	g.mu.Lock()
	all := append([]string{g.logs.String()}, g.outputs...)
	g.mu.Unlock()
	for _, s := range secrets {
		if s == "" {
			g.t.Fatal("敏感值为空，检查没有意义")
		}
		for _, out := range all {
			if strings.Contains(out, s) {
				g.t.Errorf("敏感值出现在输出或日志里: %q 所在文本:\n%s", redact(s), out)
			}
		}
	}
	for _, out := range all {
		if strings.Contains(out, "PRIVATE KEY") {
			g.t.Errorf("私钥 PEM 出现在输出或日志里:\n%s", out)
		}
	}
}

// redact 让失败信息本身不再泄露敏感值。
func redact(s string) string {
	if len(s) <= 6 {
		return "***"
	}
	return s[:3] + "…" + s[len(s)-3:]
}

func parseJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("输出不是一个 JSON 对象: %v\n%s", err, s)
	}
	return m
}

// field 按路径（a.b.c）取 JSON 字段。
func field(t *testing.T, m map[string]any, path string) any {
	t.Helper()
	var cur any = m
	for _, k := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("路径 %q 在 %q 处不是对象", path, k)
		}
		cur, ok = obj[k]
		if !ok {
			t.Fatalf("JSON 缺少字段 %q（路径 %q）", k, path)
		}
	}
	return cur
}

var errNoBackend = errors.New("测试后端不提供连接")
