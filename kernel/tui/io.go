package tui

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// Snapshot 是一次刷新取得的内核状态：GetStatus 与 ListPlugins 两次调用的结果（两次调用之间状态可能变化，不是原子快照）。
type Snapshot struct {
	Status  *kernelv1.GetStatusResponse
	Plugins []*kernelv1.PluginInfo
}

// PluginOp 是对插件的操作。
type PluginOp int

// 插件操作：启动（恢复）、停用（持久化“用户停用”）、暂停。
const (
	OpStart PluginOp = iota + 1
	OpStop
	OpPause
)

// verb 是操作在界面里的动词。
func (o PluginOp) verb() string {
	switch o {
	case OpStart:
		return "启动"
	case OpStop:
		return "停用"
	case OpPause:
		return "暂停"
	}
	return "操作"
}

// API 是 Model 唯一的 I/O 入口，生产实现见 [NewAPI]，测试注入替身。
type API interface {
	// Snapshot 取一次状态快照；任一调用失败都返回错误（不返回部分结果）。
	Snapshot(ctx context.Context) (Snapshot, error)
	// PluginOp 对名为 name 的插件执行 op，返回操作返回时刻的插件快照。
	PluginOp(ctx context.Context, op PluginOp, name string) (*kernelv1.PluginInfo, error)
}

type clientAPI struct{ c *client.Client }

// NewAPI 把 kernel/client 的客户端适配成 [API]。
func NewAPI(c *client.Client) API { return clientAPI{c: c} }

func (a clientAPI) Snapshot(ctx context.Context) (Snapshot, error) {
	st, err := a.c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		return Snapshot{}, fmt.Errorf("读取内核状态: %w", err)
	}
	pl, err := a.c.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{}))
	if err != nil {
		return Snapshot{}, fmt.Errorf("列出插件: %w", err)
	}
	return Snapshot{Status: st.Msg, Plugins: pl.Msg.GetPlugins()}, nil
}

func (a clientAPI) PluginOp(ctx context.Context, op PluginOp, name string) (*kernelv1.PluginInfo, error) {
	switch op {
	case OpStart:
		r, err := a.c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: name}))
		if err != nil {
			return nil, err
		}
		return r.Msg.GetPlugin(), nil
	case OpStop:
		r, err := a.c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: name}))
		if err != nil {
			return nil, err
		}
		return r.Msg.GetPlugin(), nil
	case OpPause:
		r, err := a.c.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{Name: name}))
		if err != nil {
			return nil, err
		}
		return r.Msg.GetPlugin(), nil
	}
	return nil, fmt.Errorf("未知的插件操作 %d", int(op))
}
