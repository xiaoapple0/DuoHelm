package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/gatewayclient"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
)

// 本文件是密钥库延迟解锁的 daemon 装配（Issue #86 R2c）：--secrets-deferred-unlock 时密钥库以锁定态启动，
// 锁态变化经 [lockStateHook] 写 secrets.lock_state 审计并发布 secrets.lock_state 事件，解锁后经 [secretsUnlockForwarder]
// 通知网关客户端自动连接。口令本身从不进入本文件：Unlock 由远程解锁接口（remote.Server 的 UnlockSecrets，R3a-1；由 remotectl.go 的 remoteController 装配进 daemon，R3a-2）调用。

const (
	// actionLockState 是锁态变化的审计 action。payload 只有 {"locked": bool}：键名不得含 secret / passphrase /
	// token 等子串（audit 会按键名把值替换成 [REDACTED]，那样审计里就看不到到底是锁上还是解锁）。
	actionLockState = "secrets.lock_state"
	// lockStateAuditTimeout 是回调里写一条审计的上限：回调持有 LockedStore 的回调串行锁，不能无限等待。
	lockStateAuditTimeout = 10 * time.Second
	// lockStateBuffer 是网关解锁转发订阅的缓冲区容量：锁态变化很少发生，64 足够。
	lockStateBuffer = 64
)

// lockStateHook 把 [secrets.LockedOptions.OnStateChange] 延后到事件总线与审计就绪之后再接上：
// 密钥库在装配的第 3 步就要创建，而总线与审计在其后。set 之前的变化被丢弃（此时没有任何人持有 Unlock 的入口）。
// fire 在执行回调期间持有锁，所以 set(nil) 返回后保证没有回调还在运行或将要运行。
type lockStateHook struct {
	mu sync.Mutex
	fn func(locked bool)
}

func (h *lockStateHook) set(fn func(locked bool)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = fn
}

func (h *lockStateHook) fire(locked bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fn != nil {
		h.fn(locked)
	}
}

// lockStateRecorder 返回锁态变化的回调：写一条 secrets.lock_state 审计（actor 为内核；谁触发的解锁由调用方——远程接口——自己写审计），
// 再发布 [secrets.TopicLockState] 事件。审计写入失败只记日志、不撤销状态变化（解锁已经发生，回滚没有意义），事件仍然发布。
func lockStateRecorder(ctx context.Context, alog *audit.Log, bus *eventbus.Bus, logger *slog.Logger) func(locked bool) {
	return func(locked bool) {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockStateAuditTimeout)
		defer cancel()
		if _, err := alog.Append(actx, audit.Entry{Actor: kernelActor, Action: actionLockState, Payload: map[string]any{"locked": locked}}); err != nil {
			logger.Error("写入 secrets.lock_state 审计失败（锁态已变化）", "locked", locked, "error", err)
		}
		bus.Publish(eventbus.Event{Topic: secrets.TopicLockState, Payload: secrets.LockStateEvent{Locked: locked}})
		logger.Warn("密钥库锁态变化", "locked", locked)
	}
}

// secretsUnlockForwarder 订阅 secrets.lock_state，在密钥库解锁时通知网关客户端 Manager（[gatewayclient.Manager.Unlock]）：
// 锁定态启动时全部网关为 locked 且不连接，解锁后自动转为 offline 并开始连接。
// 重新锁回不会断开已建立的连接：Manager 没有“重新锁定”入口，锁回后新的私钥读取返回 [secrets.ErrLocked]，
// 之后的重连 Fail-Closed（已知限制，见 docs/subsystems/secrets.md）。
type secretsUnlockForwarder struct {
	sub  *eventbus.Subscription
	done chan struct{}
	once sync.Once
}

func startSecretsUnlockForwarder(ctx context.Context, bus *eventbus.Bus, mgr *gatewayclient.Manager, sec secrets.Store, logger *slog.Logger) *secretsUnlockForwarder {
	f := &secretsUnlockForwarder{sub: bus.Subscribe(secrets.TopicLockState, lockStateBuffer), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		for ev := range f.sub.C() {
			st, ok := ev.Payload.(secrets.LockStateEvent)
			if !ok || st.Locked {
				continue
			}
			if err := mgr.Unlock(context.WithoutCancel(ctx), sec); err != nil {
				logger.Error("密钥库已解锁，但通知网关客户端失败", "error", err)
			}
		}
	}()
	return f
}

// close 取消订阅并等转发协程退出，可重复调用。
func (f *secretsUnlockForwarder) close() {
	f.once.Do(f.sub.Close)
	<-f.done
}
