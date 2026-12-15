package client

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

// gatewayFake 记录假内核收到的网关 RPC 请求内容，并返回预设的响应或错误（Issue #85 G3b-1）。
type gatewayFake struct {
	mu       sync.Mutex
	pairReq  *kernelv1.PairGatewayRequest
	unpairID string
	pairErr  error
}

var gwFake gatewayFake

func (fk *fakeKernel) ListGateways(context.Context, *connect.Request[kernelv1.ListGatewaysRequest]) (*connect.Response[kernelv1.ListGatewaysResponse], error) {
	return connect.NewResponse(&kernelv1.ListGatewaysResponse{Gateways: []*kernelv1.GatewayInfo{
		{GatewayId: "gw-1", Name: "办公室", State: kernelv1.GatewayState_GATEWAY_STATE_ONLINE, Enabled: true},
	}}), nil
}

func (fk *fakeKernel) PairGateway(_ context.Context, req *connect.Request[kernelv1.PairGatewayRequest]) (*connect.Response[kernelv1.PairGatewayResponse], error) {
	gwFake.mu.Lock()
	defer gwFake.mu.Unlock()
	gwFake.pairReq = req.Msg
	if gwFake.pairErr != nil {
		return nil, gwFake.pairErr
	}
	return connect.NewResponse(&kernelv1.PairGatewayResponse{Gateway: &kernelv1.GatewayInfo{GatewayId: "gw-1", Name: req.Msg.GetName()}}), nil
}

func (fk *fakeKernel) UnpairGateway(_ context.Context, req *connect.Request[kernelv1.UnpairGatewayRequest]) (*connect.Response[kernelv1.UnpairGatewayResponse], error) {
	gwFake.mu.Lock()
	defer gwFake.mu.Unlock()
	gwFake.unpairID = req.Msg.GetGatewayId()
	return connect.NewResponse(&kernelv1.UnpairGatewayResponse{}), nil
}

// 客户端经嵌入的生成客户端直接获得三个网关方法：它们同样经拦截器带上 Token 与客户端类型，错误码原样保留。
func TestClientGatewayMethods(t *testing.T) {
	gwFake = gatewayFake{}
	c, fk := dialFake(t, false, Options{ClientType: TypeCLI})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	list, err := c.ListGateways(ctx, connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
	if err != nil || len(list.Msg.GetGateways()) != 1 || list.Msg.GetGateways()[0].GetState() != kernelv1.GatewayState_GATEWAY_STATE_ONLINE {
		t.Fatalf("ListGateways = %v, %v", list, err)
	}
	pair, err := c.PairGateway(ctx, connect.NewRequest(&kernelv1.PairGatewayRequest{Name: "办公室", Addr: "127.0.0.1:1", PairingCode: "ABCD-EFGH", ServerFingerprint: "fp"}))
	if err != nil || pair.Msg.GetGateway().GetName() != "办公室" {
		t.Fatalf("PairGateway = %v, %v", pair, err)
	}
	if _, err := c.UnpairGateway(ctx, connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: "gw-1"})); err != nil {
		t.Fatalf("UnpairGateway: %v", err)
	}
	gwFake.mu.Lock()
	gotReq, gotID := gwFake.pairReq, gwFake.unpairID
	gwFake.mu.Unlock()
	if gotReq.GetAddr() != "127.0.0.1:1" || gotReq.GetPairingCode() != "ABCD-EFGH" || gotReq.GetServerFingerprint() != "fp" || gotID != "gw-1" {
		t.Errorf("请求内容没有原样到达服务端: %v / %q", gotReq, gotID)
	}

	reqs := fk.Requests()
	if len(reqs) != 3 {
		t.Fatalf("假内核收到 %d 个请求，期望 3: %+v", len(reqs), reqs)
	}
	for _, r := range reqs {
		if r.Auth != "Bearer "+testToken || r.Client != TypeCLI || !strings.Contains(r.Path, "Gateway") {
			t.Errorf("请求缺 Token / 客户端类型或路径不对: %+v", r)
		}
	}

	// 服务端的错误码原样保留（配对失败不是连接问题，不能被归为“内核未运行”）。
	gwFake.mu.Lock()
	gwFake.pairErr = connect.NewError(connect.CodeFailedPrecondition, errTest("密钥库未开启"))
	gwFake.mu.Unlock()
	_, err = c.PairGateway(ctx, connect.NewRequest(&kernelv1.PairGatewayRequest{Name: "x", Addr: "127.0.0.1:1", PairingCode: "ABCD-EFGH"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("错误码应保留为 FailedPrecondition，实际 %v", err)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
