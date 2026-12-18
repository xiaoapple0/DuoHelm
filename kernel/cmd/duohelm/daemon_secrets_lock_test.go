package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
)

// 本文件是密钥库延迟解锁（Issue #86 R2c）的 daemon 装配测试：锁定态启动 → 内存解锁 → 锁回，
// 核对审计、事件、网关客户端状态与“口令不进日志 / 审计”。

const deferredTestPass = "SENTINEL-DEFERRED-PASS-5d1c0b7e-62a4-4f0e-9b3a-8c71e4d2f6a9"

func waitLockEvent(t *testing.T, sub *eventbus.Subscription, wantLocked bool) {
	t.Helper()
	select {
	case ev := <-sub.C():
		st, ok := ev.Payload.(secrets.LockStateEvent)
		if ev.Topic != secrets.TopicLockState || !ok || st.Locked != wantLocked {
			t.Fatalf("事件 = %+v，期望 %s Locked=%v", ev, secrets.TopicLockState, wantLocked)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("30 秒内没有收到 Locked=%v 的 %s 事件", wantLocked, secrets.TopicLockState)
	}
}

func TestDaemonDeferredUnlockLifecycle(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	// 没有口令文件：锁定态启动不读任何口令文件，也不创建 secrets.enc。
	h := startDaemonLogged(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: dataDir, SecretsBackend: "file", SecretsDeferredUnlock: true,
	}, logger)
	ls := h.ready.LockedSecrets
	if ls == nil {
		t.Fatal("延迟解锁时 daemonReady.LockedSecrets 应非 nil")
	}
	if _, err := os.Lstat(filepath.Join(dataDir, "secrets.enc")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("锁定态启动不得创建 secrets.enc：%v", err)
	}
	if b, locked := ls.Status(); b != secrets.BackendFile || !locked {
		t.Fatalf("Status = %q, %v", b, locked)
	}
	if _, err := ls.Get(context.Background(), "k"); !errors.Is(err, secrets.ErrLocked) {
		t.Errorf("锁定态 Get = %v，期望 ErrLocked", err)
	}
	if !h.ready.Gateways.Locked() {
		t.Error("锁定态下网关客户端必须是 locked（不拿到密钥库）")
	}

	sub := h.ready.Bus.Subscribe(secrets.TopicLockState, 8)
	defer sub.Close()
	ctx := context.Background()
	if err := ls.Unlock(ctx, []byte(deferredTestPass)); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	waitLockEvent(t, sub, false)
	if err := ls.Set(ctx, "api_key", []byte("v")); err != nil {
		t.Fatalf("解锁后 Set: %v", err)
	}
	// 网关客户端经 secrets.lock_state 事件换上密钥库（异步转发）。
	deadline := time.Now().Add(30 * time.Second)
	for h.ready.Gateways.Locked() {
		if time.Now().After(deadline) {
			t.Fatal("解锁后网关客户端仍是 locked")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := ls.Lock(); err != nil {
		t.Fatal(err)
	}
	waitLockEvent(t, sub, true)
	if _, err := ls.Get(ctx, "api_key"); !errors.Is(err, secrets.ErrLocked) {
		t.Errorf("锁回后 Get = %v", err)
	}
	if err := ls.Unlock(ctx, []byte(deferredTestPass)); err != nil { // 以解锁态停机：覆盖停机时清零密钥
		t.Fatal(err)
	}
	waitLockEvent(t, sub, false)

	if err := h.stop(t); err != nil {
		t.Fatalf("daemon 退出: %v", err)
	}
	if _, err := ls.Get(ctx, "api_key"); !errors.Is(err, secrets.ErrClosed) {
		t.Errorf("停机后密钥库应已关闭：%v", err)
	}

	rows := readAudit(t, dataDir)
	start := rows[0]
	if start.Action != "kernel.start" || start.Payload["keyring_backend"] != "file" ||
		start.Payload["keyring_locked"] != true || start.Payload["keyring_deferred_unlock"] != true {
		t.Errorf("kernel.start 应记录锁定态启动（且字段不被脱敏）：%+v", start)
	}
	var states []bool
	stopSeq := int64(-1)
	for _, r := range rows {
		switch r.Action {
		case "secrets.lock_state":
			if stopSeq >= 0 {
				t.Errorf("kernel.stop 之后不得再写 secrets.lock_state 审计：%+v", r)
			}
			v, ok := r.Payload["locked"].(bool)
			if !ok || r.Actor != kernelActor {
				t.Errorf("secrets.lock_state 审计异常（actor 应为 kernel，locked 不得被脱敏）：%+v", r)
			}
			states = append(states, v)
		case "kernel.stop":
			stopSeq = r.Seq
		}
	}
	if len(states) != 3 || states[0] || !states[1] || states[2] {
		t.Errorf("secrets.lock_state 审计序列 = %v，期望 [false true false]", states)
	}
	for _, r := range rows {
		if b, err := json.Marshal(r.Payload); err != nil || strings.Contains(string(b), deferredTestPass) {
			t.Errorf("审计 seq %d 的 payload 含口令或无法序列化：%v", r.Seq, err)
		}
	}
	if strings.Contains(logs.String(), deferredTestPass) {
		t.Error("日志含口令")
	}
	if raw, err := os.ReadFile(filepath.Join(dataDir, "secrets.enc")); err != nil || bytes.Contains(raw, []byte(deferredTestPass)) {
		t.Errorf("secrets.enc 不得含口令明文：%v", err)
	}
	if !strings.Contains(logs.String(), "锁定态启动") {
		t.Error("应记录明确的锁定态启动日志")
	}
}

// 不使用延迟解锁时 daemonReady.LockedSecrets 为 nil，kernel.start 不带 keyring_locked 字段（既有 payload 不变）。
func TestDaemonWithoutDeferredUnlockHasNoLockedStore(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	fake := &fakeSecrets{}
	h := startDaemon(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: dataDir, SecretsBackend: "keyring",
		openSecrets: func(context.Context, secrets.Options) (secrets.Store, error) { return fake, nil },
	})
	if h.ready.LockedSecrets != nil {
		t.Error("没有延迟解锁时 LockedSecrets 应为 nil")
	}
	if h.ready.Gateways.Locked() {
		t.Error("keyring 后端可用时网关客户端不应是 locked")
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	rows := readAudit(t, dataDir)
	if _, has := rows[0].Payload["keyring_locked"]; has {
		t.Errorf("非延迟解锁的 kernel.start 不应带 keyring_locked：%+v", rows[0].Payload)
	}
	if countAction(rows, "secrets.lock_state") != 0 {
		t.Error("非延迟解锁不应有 secrets.lock_state 审计")
	}
}

// runDaemon 对直接构造的 daemonConfig 同样校验延迟解锁的组合（命令行之外的入口不能绕过）。
func TestRunDaemonRejectsBadDeferredUnlockCombos(t *testing.T) {
	testsandbox.New(t)
	for name, cfg := range map[string]daemonConfig{
		"none + 延迟解锁":        {SecretsBackend: "none", SecretsDeferredUnlock: true},
		"keyring + 延迟解锁":     {SecretsBackend: "keyring", SecretsDeferredUnlock: true},
		"file + 口令文件 + 延迟解锁": {SecretsBackend: "file", SecretsPassphraseFile: "pw", SecretsDeferredUnlock: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.PluginsDir = t.TempDir()
			cfg.DataDir = filepath.Join(t.TempDir(), "data")
			err := runDaemon(context.Background(), cfg, discardLogger())
			var u *usageError
			if !errors.As(err, &u) {
				t.Errorf("err = %v，期望 usageError", err)
			}
			if _, statErr := os.Stat(cfg.DataDir); statErr == nil {
				t.Error("参数非法时不得创建数据目录")
			}
		})
	}
}
