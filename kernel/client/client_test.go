package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

func callStatus(t *testing.T, c *Client) (*kernelv1.GetStatusResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// 一元调用与服务端流在 HTTP/1.1、HTTP/1.1+h2c 与纯 h2c 三种组合下都可用，且每个请求都带 Token 与客户端类型。
func TestClientWorksOverHTTP1AndH2C(t *testing.T) {
	cases := []struct {
		name        string
		serverH2C   bool
		clientH2C   bool
		wantProto   string
		wantClient  string
		clientTypeV string
	}{
		{"默认客户端对 HTTP/1.1 服务端", false, false, "HTTP/1.1", TypeCLI, TypeCLI},
		{"默认客户端对支持 h2c 的服务端（两者同时启用时 http:// 用 HTTP/1.1）", true, false, "HTTP/1.1", TypeTUI, TypeTUI},
		{"纯 h2c 客户端对支持 h2c 的服务端", true, true, "HTTP/2.0", TypeDesktop, TypeDesktop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fk := dialFake(t, tc.serverH2C, Options{ClientType: tc.clientTypeV, h2cOnly: tc.clientH2C})
			st, err := callStatus(t, c)
			if err != nil {
				t.Fatal(err)
			}
			if st.GetKernelVersion() != "fake" {
				t.Errorf("GetStatus = %v", st)
			}

			fk.events <- heartbeatEvent(1)
			fk.events <- heartbeatEvent(2)
			s := c.Watch(context.Background(), nil)
			defer func() { _ = s.Close() }()
			for want := int64(1); want <= 2; want++ {
				if !s.Receive() {
					t.Fatalf("Receive 在第 %d 条时返回 false: %v", want, s.Err())
				}
				if got := s.Event().GetSeq(); got != want {
					t.Errorf("seq = %d，期望 %d", got, want)
				}
			}
			close(fk.events)
			if s.Receive() {
				t.Fatal("通道关闭后流应正常结束")
			}
			if err := s.Err(); err != nil {
				t.Errorf("服务端正常结束流，Err 应为 nil，实际 %v", err)
			}

			reqs := fk.Requests()
			if len(reqs) != 2 {
				t.Fatalf("假内核收到 %d 个请求，期望 2: %+v", len(reqs), reqs)
			}
			for _, r := range reqs {
				if r.Proto != tc.wantProto {
					t.Errorf("%s 用了 %s，期望 %s", r.Path, r.Proto, tc.wantProto)
				}
				if r.Auth != "Bearer "+testToken {
					t.Errorf("%s 的 Authorization 不对（长度 %d）", r.Path, len(r.Auth))
				}
				if r.Client != tc.wantClient {
					t.Errorf("%s 的 DuoHelm-Client = %q，期望 %q", r.Path, r.Client, tc.wantClient)
				}
			}
		})
	}
}

// 流客户端的 http.Client 必须没有整体超时，否则服务端流会被它切断。
func TestHTTPClientHasNoTimeout(t *testing.T) {
	c, _ := dialFake(t, false, Options{})
	if c.http.Timeout != 0 {
		t.Errorf("http.Client.Timeout = %v，必须为 0", c.http.Timeout)
	}
}

func TestDialUsesStateFileAddress(t *testing.T) {
	c, fk := dialFake(t, false, Options{})
	if c.Addr() != fk.srv.Listener.Addr().String() {
		t.Errorf("Addr() = %q", c.Addr())
	}
	if c.StartedAtNs() != 1_700_000_000_000_000_000 {
		t.Errorf("StartedAtNs() = %d", c.StartedAtNs())
	}
	if filepath.Base(c.StatePath()) != apistate.FileName {
		t.Errorf("StatePath() = %q", c.StatePath())
	}
}

func TestDialErrors(t *testing.T) {
	t.Run("状态文件不存在是 ErrNotRunning", func(t *testing.T) {
		_, err := Dial(context.Background(), Options{DataDir: t.TempDir(), ClientType: TypeCLI})
		if !errors.Is(err, ErrNotRunning) {
			t.Fatalf("err = %v，期望 ErrNotRunning", err)
		}
		if !errors.Is(err, apistate.ErrNotRunning) {
			t.Errorf("底层原因应保留 apistate.ErrNotRunning: %v", err)
		}
		if !strings.Contains(err.Error(), apistate.FileName) {
			t.Errorf("错误信息应写明状态文件: %v", err)
		}
	})
	t.Run("状态文件内容非法是 ErrStateInvalid 且不连接", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, apistate.FileName), []byte(`{"version":2}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Dial(context.Background(), Options{DataDir: dir, ClientType: TypeCLI})
		if !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v，期望 ErrStateInvalid", err)
		}
		if errors.Is(err, ErrNotRunning) {
			t.Error("无效状态文件不应被当作“未运行”")
		}
	})
	t.Run("addr 不是回环地址是 ErrStateInvalid", func(t *testing.T) {
		dir := t.TempDir()
		doc := fmt.Sprintf(`{"version":1,"addr":"10.0.0.1:80","token":%q,"pid":1,"started_at_ns":1}`, testToken)
		if err := os.WriteFile(filepath.Join(dir, apistate.FileName), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Dial(context.Background(), Options{DataDir: dir, ClientType: TypeCLI})
		if !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v，期望 ErrStateInvalid", err)
		}
		if strings.Contains(err.Error(), testToken) {
			t.Error("错误信息含 Token")
		}
	})
	t.Run("非法参数", func(t *testing.T) {
		for name, o := range map[string]Options{
			"客户端类型为空":  {DataDir: t.TempDir()},
			"客户端类型未知":  {DataDir: t.TempDir(), ClientType: "bogus"},
			"数据目录纯空白":  {DataDir: "  ", ClientType: TypeCLI},
			"客户端类型大小写": {DataDir: t.TempDir(), ClientType: "CLI"},
		} {
			if _, err := Dial(context.Background(), o); err == nil || errors.Is(err, ErrNotRunning) {
				t.Errorf("%s: err = %v，期望参数错误", name, err)
			}
		}
	})
	t.Run("ctx 已取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := Dial(ctx, Options{DataDir: t.TempDir(), ClientType: TypeCLI}); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v，期望 context.Canceled", err)
		}
	})
}

// 省略 DataDir 时用与 daemon 相同的默认数据目录。
func TestDialDefaultDataDir(t *testing.T) {
	testsandbox.New(t)
	def, err := apistate.DefaultDataDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	fk := startFakeKernel(t, false)
	writeState(t, def, fk.srv.Listener.Addr().String())
	c, err := Dial(context.Background(), Options{ClientType: TypeCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := callStatus(t, c); err != nil {
		t.Fatal(err)
	}
}

func TestCallErrorClassification(t *testing.T) {
	t.Run("鉴权失败（一元）", func(t *testing.T) {
		c, fk := dialFake(t, false, Options{})
		fk.statusErr = connect.NewError(connect.CodeUnauthenticated, errors.New("bad token"))
		_, err := callStatus(t, c)
		if !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("err = %v，期望 ErrUnauthenticated", err)
		}
		if !strings.Contains(err.Error(), "Token") || strings.Contains(err.Error(), testToken) {
			t.Errorf("提示应说明 Token 不一致且不含 Token 本身: %v", err)
		}
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("底层 Connect 错误码应保留，实际 %v", connect.CodeOf(err))
		}
	})
	t.Run("鉴权失败（流）", func(t *testing.T) {
		c, fk := dialFake(t, false, Options{})
		fk.watchErr = connect.NewError(connect.CodeUnauthenticated, errors.New("bad token"))
		s := c.Watch(context.Background(), nil)
		defer func() { _ = s.Close() }()
		if s.Receive() {
			t.Fatal("鉴权失败的流不应收到消息")
		}
		if err := s.Err(); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("Err = %v，期望 ErrUnauthenticated", err)
		}
	})
	t.Run("其他 RPC 错误原样返回", func(t *testing.T) {
		c, fk := dialFake(t, false, Options{})
		fk.statusErr = connect.NewError(connect.CodeNotFound, errors.New("nope"))
		_, err := callStatus(t, c)
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("err = %v", err)
		}
		for _, k := range []error{ErrNotRunning, ErrStateInvalid, ErrUnauthenticated, ErrStreamIdle} {
			if errors.Is(err, k) {
				t.Errorf("普通 RPC 错误不应被分类为 %v", k)
			}
		}
	})
	t.Run("连接被拒绝提示状态文件可能残留", func(t *testing.T) {
		fk := startFakeKernel(t, false)
		dir := t.TempDir()
		writeState(t, dir, fk.srv.Listener.Addr().String())
		c, err := Dial(context.Background(), Options{DataDir: dir, ClientType: TypeCLI})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fk.srv.Close() // 内核已退出，状态文件残留
		_, err = callStatus(t, c)
		if !errors.Is(err, ErrNotRunning) {
			t.Fatalf("err = %v，期望 ErrNotRunning", err)
		}
		if !strings.Contains(err.Error(), "残留") {
			t.Errorf("提示应说明状态文件可能残留: %v", err)
		}
		if strings.Contains(err.Error(), testToken) {
			t.Error("错误信息含 Token")
		}
	})
	t.Run("调用方取消不被分类", func(t *testing.T) {
		c, _ := dialFake(t, false, Options{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
		if connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("err = %v，期望 CodeCanceled", err)
		}
		for _, k := range []error{ErrNotRunning, ErrUnauthenticated} {
			if errors.Is(err, k) {
				t.Errorf("取消不应被分类为 %v", k)
			}
		}
	})
}

// isConnRefused 的判别：本机真实被拒绝的拨号在各平台都要识别；无关错误不识别。
func TestIsConnRefused(t *testing.T) {
	if isConnRefused(errors.New("boom")) || isConnRefused(nil) || isConnRefused(context.Canceled) {
		t.Error("无关错误不应被识别为连接被拒绝")
	}
	if !isConnRefused(fmt.Errorf("wrap: %w", errnoConnRefused())) {
		t.Error("本平台的连接被拒绝错误应被识别")
	}
}

// Token 不出现在 Client 的任何格式化输出里。
func TestClientNeverFormatsToken(t *testing.T) {
	c, _ := dialFake(t, false, Options{})
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		if out := fmt.Sprintf(verb, c); strings.Contains(out, testToken) {
			t.Errorf("Sprintf(%s, client) 泄露了 Token: %q", verb, out)
		}
	}
	ic := &interceptor{auth: "Bearer " + testToken}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		if out := fmt.Sprintf(verb, ic); strings.Contains(out, testToken) {
			t.Errorf("Sprintf(%s, interceptor) 泄露了 Token: %q", verb, out)
		}
	}
	if out := fmt.Sprintf("%v", c.state); strings.Contains(out, testToken) {
		t.Errorf("state 泄露了 Token: %q", out)
	}
}

func TestNewHTTPClientProtocols(t *testing.T) {
	hc := newHTTPClient(false)
	if hc.Timeout != 0 {
		t.Errorf("Timeout = %v", hc.Timeout)
	}
	if hc.Transport == nil {
		t.Fatal("必须使用显式的 Transport（netguard），不能用 http.DefaultTransport")
	}
}
