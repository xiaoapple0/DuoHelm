package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

const (
	haltReason  = "桌面外壳托盘急停"
	haltTimeout = 10 * time.Second
)

// haltFunc 触发全局急停。
type haltFunc func(ctx context.Context) error

// kernelHalt 返回经根模块 kernel/client 直接调用 Halt 的实现：每次现读 <dataDir>/api.json 建立连接，
// 不经过 WebView、前端或同源代理，所以窗口已销毁、页面崩溃甚至代理没有目标时托盘急停仍然可用。
func kernelHalt(dataDir string) haltFunc {
	return func(ctx context.Context) error {
		c, err := client.Dial(ctx, client.Options{DataDir: dataDir, ClientType: client.TypeDesktop})
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: haltReason}))
		return err
	}
}

// notifier 发送系统通知。实现不返回错误：通知失败不得影响调用方（Fail-Open），只记日志。
type notifier interface {
	Notify(title, body string)
}

// runHalt 执行一次托盘急停并把结果通知用户：失败必须让用户知道（急停没有生效），所以失败也发通知。
// Halt 在内核侧幂等：已处于急停时同样成功。
func runHalt(halt haltFunc, n notifier, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), haltTimeout)
	defer cancel()
	if err := halt(ctx); err != nil {
		log.Error("托盘急停失败", "error", err.Error())
		n.Notify("DuoHelm 急停未生效", haltFailure(err))
		return
	}
	log.Warn("托盘急停已触发")
	n.Notify("DuoHelm 已全局急停", "内核已停止放行任务；在主窗口底部状态栏解除急停。")
}

// haltFailure 给出面向用户的失败说明（不含地址、Token 等细节，细节只在日志里）。
func haltFailure(err error) string {
	switch {
	case errors.Is(err, client.ErrNotRunning):
		return "内核没有运行，无需急停；请检查并启动内核，主窗口会自动重连。"
	case errors.Is(err, client.ErrUnauthenticated), errors.Is(err, client.ErrStateInvalid):
		return "无法通过状态文件连接内核，请用命令行 duohelm halt 重试。"
	}
	return "急停请求失败，请用命令行 duohelm halt 重试；详情见日志。"
}

// sender 是系统通知的发送端（生产里是 Wails 的通知服务，测试里是假的）。
type sender interface {
	Send(title, body string) error
}

// systemNotifier 在第一次通知时才启动系统通知服务，之后复用；启动或发送失败只记日志。
// 刻意不把服务注册进 application.Options.Services：注册会把它的方法绑定给前端，而本项目前端与外壳之间只有同源 HTTP 一条通道。
type systemNotifier struct {
	log   *slog.Logger
	start func() (sender, error)

	once sync.Once
	s    sender
}

func newSystemNotifier(log *slog.Logger) *systemNotifier {
	return &systemNotifier{log: log, start: startWailsNotifier}
}

func (n *systemNotifier) Notify(title, body string) {
	defer func() {
		if r := recover(); r != nil { // 原生通知层的异常同样不能拖垮外壳
			n.log.Warn("系统通知异常，已忽略", "panic", fmt.Sprint(r))
		}
	}()
	n.once.Do(func() {
		s, err := n.start()
		if err != nil {
			n.log.Warn("系统通知不可用，已忽略", "error", err.Error())
			return
		}
		n.s = s
	})
	if n.s == nil {
		return
	}
	if err := n.s.Send(title, body); err != nil {
		n.log.Warn("发送系统通知失败，已忽略", "error", err.Error())
	}
}

type wailsSender struct {
	svc *notifications.NotificationService
	seq atomic.Uint64
}

func startWailsNotifier() (sender, error) {
	svc := notifications.New()
	if err := svc.ServiceStartup(context.Background(), application.ServiceOptions{}); err != nil {
		return nil, err
	}
	return &wailsSender{svc: svc}, nil
}

func (w *wailsSender) Send(title, body string) error {
	return w.svc.SendNotification(notifications.NotificationOptions{
		ID: fmt.Sprintf("duohelm-desktop-%d", w.seq.Add(1)), Title: title, Body: body,
	})
}
