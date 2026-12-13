package tui

import (
	"context"
	"fmt"
	"sync"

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

// EventStream 是事件流，约定同 [client.EventStream]：Receive 返回 false 表示结束（原因见 Err），结束后必须 Close；
// 不是并发安全的，Receive / Event / Err / Close 都不得与 Receive 并发调用。
type EventStream interface {
	Receive() bool
	Event() *kernelv1.Event
	Err() error
	Close() error
}

// API 是 Model 唯一的 I/O 入口，生产实现见 [NewAPI]，测试注入替身。
type API interface {
	// Snapshot 取一次状态快照；任一调用失败都返回错误（不返回部分结果）。
	Snapshot(ctx context.Context) (Snapshot, error)
	// PluginOp 对名为 name 的插件执行 op，返回操作返回时刻的插件快照。
	PluginOp(ctx context.Context, op PluginOp, name string) (*kernelv1.PluginInfo, error)
	// Halt 全局急停，Resume 解除急停；返回内核操作后的急停状态。reason 为空表示不写原因。
	Halt(ctx context.Context, reason string) (*kernelv1.HaltState, error)
	Resume(ctx context.Context, reason string) (*kernelv1.HaltState, error)
	// Tasks 列出全部任务；TaskRuns 列出任务最近的运行记录（内核顺序：最新在前）。
	Tasks(ctx context.Context) ([]*kernelv1.TaskInfo, error)
	TaskRuns(ctx context.Context, taskID string, limit int32) ([]*kernelv1.TaskRun, error)
	// Watch 订阅全部内核事件，立即返回（订阅在后台建立）；ctx 取消即结束该流。调用方必须 Close。
	Watch(ctx context.Context) EventStream
	// Redial 重新读取状态文件并换用新的连接：内核重启后地址与 Token 都会变，重连前必须调用。
	// 没有可重读的来源（NewAPI 的 redial 为 nil）时是空操作。状态文件缺失、非法等错误原样返回。
	Redial(ctx context.Context) error
}

// clientAPI 把 kernel/client 适配成 [API]。当前连接可被 Redial 整体替换，所以经互斥锁读取。
type clientAPI struct {
	redial func(context.Context) (*client.Client, error)

	mu sync.Mutex
	c  *client.Client
}

// NewAPI 把 kernel/client 的客户端适配成 [API]。redial 在 [API.Redial] 时重新拨号（读取最新的状态文件）；nil 表示不支持重新拨号。
// 返回的 [API] 还实现了 io.Closer，用来关闭当前连接。
func NewAPI(c *client.Client, redial func(context.Context) (*client.Client, error)) API {
	return &clientAPI{c: c, redial: redial}
}

func (a *clientAPI) cur() *client.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.c
}

// Close 关闭当前连接的空闲连接。
func (a *clientAPI) Close() error {
	a.cur().Close()
	return nil
}

func (a *clientAPI) Redial(ctx context.Context) error {
	if a.redial == nil {
		return nil
	}
	nc, err := a.redial(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	old := a.c
	a.c = nc
	a.mu.Unlock()
	old.Close() // 只关闭空闲连接；旧事件流等进行中的调用由各自的 ctx 结束
	return nil
}

func (a *clientAPI) Snapshot(ctx context.Context) (Snapshot, error) {
	c := a.cur()
	st, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
	if err != nil {
		return Snapshot{}, fmt.Errorf("读取内核状态: %w", err)
	}
	pl, err := c.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{}))
	if err != nil {
		return Snapshot{}, fmt.Errorf("列出插件: %w", err)
	}
	return Snapshot{Status: st.Msg, Plugins: pl.Msg.GetPlugins()}, nil
}

func (a *clientAPI) PluginOp(ctx context.Context, op PluginOp, name string) (*kernelv1.PluginInfo, error) {
	c := a.cur()
	switch op {
	case OpStart:
		r, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: name}))
		if err != nil {
			return nil, err
		}
		return r.Msg.GetPlugin(), nil
	case OpStop:
		r, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: name}))
		if err != nil {
			return nil, err
		}
		return r.Msg.GetPlugin(), nil
	case OpPause:
		r, err := c.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{Name: name}))
		if err != nil {
			return nil, err
		}
		return r.Msg.GetPlugin(), nil
	}
	return nil, fmt.Errorf("未知的插件操作 %d", int(op))
}

func (a *clientAPI) Halt(ctx context.Context, reason string) (*kernelv1.HaltState, error) {
	r, err := a.cur().Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: reason}))
	if err != nil {
		return nil, err
	}
	return r.Msg.GetHalt(), nil
}

func (a *clientAPI) Resume(ctx context.Context, reason string) (*kernelv1.HaltState, error) {
	r, err := a.cur().Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: reason}))
	if err != nil {
		return nil, err
	}
	return r.Msg.GetHalt(), nil
}

func (a *clientAPI) Tasks(ctx context.Context) ([]*kernelv1.TaskInfo, error) {
	r, err := a.cur().ListTasks(ctx, connect.NewRequest(&kernelv1.ListTasksRequest{}))
	if err != nil {
		return nil, err
	}
	return r.Msg.GetTasks(), nil
}

func (a *clientAPI) TaskRuns(ctx context.Context, taskID string, limit int32) ([]*kernelv1.TaskRun, error) {
	r, err := a.cur().ListTaskRuns(ctx, connect.NewRequest(&kernelv1.ListTaskRunsRequest{TaskId: taskID, Limit: limit}))
	if err != nil {
		return nil, err
	}
	return r.Msg.GetRuns(), nil
}

func (a *clientAPI) Watch(ctx context.Context) EventStream {
	return a.cur().Watch(ctx, nil)
}
