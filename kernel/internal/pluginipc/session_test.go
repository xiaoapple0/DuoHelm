package pluginipc

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakePlugin 扮演插件进程：只读取 Session.Env 给出的环境变量（不读宿主环境），
// 用其中的 Token 与端点启动服务，并按就绪文件契约写出实际端点。
func fakePlugin(t *testing.T, s *Session, svc *echoServer) {
	t.Helper()
	env := map[string]string{}
	for _, kv := range s.Env(nil) {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	tr, err := ParseTransport(env[EnvTransport])
	if err != nil {
		t.Fatal(err)
	}
	tok, err := ParseToken(env[EnvSessionToken])
	if err != nil {
		t.Fatal(err)
	}
	addr := servePlugin(t, tr, env[EnvEndpoint], tok, svc)
	mustNoErr(t, WriteReadyFile(env[EnvReadyFile], addr))
}

func TestSessionEndToEnd(t *testing.T) {
	for _, tr := range []Transport{TransportTCP, TransportUDS} {
		t.Run(string(tr), func(t *testing.T) {
			var s *Session
			if tr == TransportUDS {
				s = newTestUDSSession(t)
			} else {
				s = newTestSession(t, tr)
			}
			svc := &echoServer{}
			fakePlugin(t, s, svc)

			cc, err := s.Dial(ctxMillis(t, 10000), fastWait())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cc.Close() })
			if err := callEcho(ctxTimeout(t), cc); err != nil {
				t.Fatalf("带 Token 的调用应成功: %v", err)
			}
			if svc.calls.Load() != 1 {
				t.Fatalf("handler 调用次数 = %d", svc.calls.Load())
			}
		})
	}
}

// 每次（重）启动用新 Session：Token 与目录都不同，旧 Token 对新插件无效。
func TestSessionTokenRotatesPerSession(t *testing.T) {
	s1 := newTestSession(t, TransportTCP)
	s2 := newTestSession(t, TransportTCP)
	if s1.Token().Reveal() == s2.Token().Reveal() {
		t.Fatal("两次会话的 Token 相同")
	}
	if s1.Dir().Path() == s2.Dir().Path() {
		t.Fatal("两次会话的私有目录相同")
	}
	fakePlugin(t, s2, &echoServer{})
	// 用 s1 的 Token 直接拨 s2 的插件：UNAUTHENTICATED。
	ep, err := s2.WaitReady(ctxMillis(t, 5000), fastWait())
	if err != nil {
		t.Fatal(err)
	}
	cc, err := Dial(DialConfig{Transport: TransportTCP, Endpoint: ep, Token: s1.Token()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	if got := status.Code(callEcho(ctxTimeout(t), cc)); got != codes.Unauthenticated {
		t.Fatalf("旧 Token 应 UNAUTHENTICATED，得到 %s", got)
	}
}

func TestSessionEnv(t *testing.T) {
	s := newTestSession(t, TransportTCP)
	base := []string{"PATH=/bin", "duohelm_session_token=stale", "DUOHELM_PLUGIN_ENDPOINT=evil:1", "Duohelm_Ready_File=x", "FOO=bar=baz"}
	env := s.Env(base)

	counts := map[string]int{}
	vals := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		counts[strings.ToUpper(k)]++
		vals[k] = v
	}
	for _, n := range envNames {
		if counts[n] != 1 {
			t.Errorf("%s 出现 %d 次，期望恰好 1 次", n, counts[n])
		}
	}
	if vals["PATH"] != "/bin" || vals["FOO"] != "bar=baz" {
		t.Errorf("无关变量应原样保留: %v", vals)
	}
	if vals[EnvTransport] != "tcp" || vals[EnvEndpoint] != TCPListenEndpoint || vals[EnvReadyFile] != s.Dir().ReadyFilePath() {
		t.Errorf("注入值不符: %v", vals)
	}
	if vals[EnvSessionToken] != s.Token().Reveal() {
		t.Error("注入的 Token 与会话 Token 不一致")
	}
	if len(vals[EnvSessionToken]) != 43 {
		t.Errorf("Token 应为 256 位（base64url 无填充 43 字符），长度 %d", len(vals[EnvSessionToken]))
	}
	for _, kv := range base { // 不修改入参
		if strings.Contains(kv, s.Token().Reveal()) {
			t.Fatal("Env 修改了入参")
		}
	}
}

func TestSessionUDSEnvEndpointIsAllocatedPath(t *testing.T) {
	s := newTestUDSSession(t)
	var ep string
	for _, kv := range s.Env(nil) {
		if v, ok := strings.CutPrefix(kv, EnvEndpoint+"="); ok {
			ep = v
		}
	}
	if ep != s.Dir().SocketPath() {
		t.Fatalf("UDS 端点 = %q，期望分配的 socket 路径 %q", ep, s.Dir().SocketPath())
	}
}

// Token 不得经 fmt、错误链或日志式打印泄露。
func TestSessionDoesNotLeakToken(t *testing.T) {
	s := newTestSession(t, TransportTCP)
	secret := s.Token().Reveal()
	for _, out := range []string{
		fmt.Sprintf("%v", s), fmt.Sprintf("%+v", s), fmt.Sprintf("%#v", s), fmt.Sprint(s.Token()),
		fmt.Sprintf("%v", *s),
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("格式化输出泄露了 Token: %s", out)
		}
	}
	// 失败路径的错误信息：就绪文件缺失（超时）与恶意内容。
	_, err := s.Dial(ctxMillis(t, 50), fastWait())
	if err == nil {
		t.Fatal("没有插件时 Dial 应失败")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("错误泄露 Token: %v", err)
	}
	writeFile(t, s.Dir().ReadyFilePath(), "evil.example.com:1")
	_, err = s.Dial(ctxMillis(t, 2000), fastWait())
	if !errors.Is(err, ErrInvalidEndpoint) || strings.Contains(err.Error(), secret) {
		t.Fatalf("应为不含 Token 的 ErrInvalidEndpoint: %v", err)
	}
}

func TestSessionCloseRemovesDirAndIsIdempotent(t *testing.T) {
	sb := testsandboxSession(t)
	s, err := NewSession(TransportTCP, sb)
	if err != nil {
		t.Fatal(err)
	}
	dir := s.Dir().Path()
	mustNoErr(t, WriteReadyFile(s.Dir().ReadyFilePath(), "127.0.0.1:1"))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("Close 后私有目录应不存在: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("重复 Close 应无错误: %v", err)
	}
}

func TestSessionRejectsUnknownTransport(t *testing.T) {
	if _, err := NewSession(Transport("pipe"), testsandboxSession(t)); err == nil {
		t.Fatal("未知传输方式应被拒绝")
	}
}
