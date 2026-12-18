package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
)

// 本文件测试 Client.RemoteAdmin（Issue #86 R3b）：它与 KernelService 客户端共用同一个 HTTP 客户端与拦截器，
// 因此同样带会话 Token 与客户端类型，服务端错误码原样保留。

type fakeRemoteAdmin struct {
	kernelv1connect.UnimplementedRemoteAdminServiceHandler
	mu   sync.Mutex
	seen []seen
	err  error
}

func (f *fakeRemoteAdmin) GetRemoteStatus(context.Context, *connect.Request[kernelv1.GetRemoteStatusRequest]) (*connect.Response[kernelv1.GetRemoteStatusResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&kernelv1.GetRemoteStatusResponse{Status: &kernelv1.RemoteStatus{Enabled: true, DeviceCount: 3}}), nil
}

func TestClientRemoteAdminSendsTokenAndClientType(t *testing.T) {
	fr := &fakeRemoteAdmin{}
	_, h := kernelv1connect.NewRemoteAdminServiceHandler(fr)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fr.mu.Lock()
		fr.seen = append(fr.seen, seen{Auth: r.Header.Get("Authorization"), Client: r.Header.Get("DuoHelm-Client"), Path: r.URL.Path})
		fr.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	writeState(t, dir, srv.Listener.Addr().String())
	c, err := Dial(context.Background(), Options{DataDir: dir, ClientType: TypeCLI})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := c.RemoteAdmin.GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
	if err != nil || !res.Msg.GetStatus().GetEnabled() || res.Msg.GetStatus().GetDeviceCount() != 3 {
		t.Fatalf("GetRemoteStatus = %v, %v", res, err)
	}
	fr.mu.Lock()
	got := append([]seen(nil), fr.seen...)
	fr.err = connect.NewError(connect.CodeFailedPrecondition, errTest("远程管理服务未运行"))
	fr.mu.Unlock()
	if len(got) != 1 || got[0].Auth != "Bearer "+testToken || got[0].Client != TypeCLI || got[0].Path != kernelv1connect.RemoteAdminServiceGetRemoteStatusProcedure {
		t.Errorf("请求缺 Token / 客户端类型或路径不对: %+v", got)
	}
	// 服务端错误码原样保留，不被归为“内核未运行”。
	_, err = c.RemoteAdmin.GetRemoteStatus(ctx, connect.NewRequest(&kernelv1.GetRemoteStatusRequest{}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("错误码应保留为 FailedPrecondition，实际 %v", err)
	}
}
