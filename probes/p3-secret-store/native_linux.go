//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"
)

// 自研薄封装（Linux）：经 github.com/godbus/dbus/v5 直接调用 freedesktop Secret Service（纯 Go，无 CGO，不依赖 secret-tool 等外部命令）。
// 会话使用 "plain" 算法：值在会话总线上以明文传输（会话总线只对同一用户开放；go-keyring 与 99designs 的实现同样如此）。
// 每个调用都带 context 超时；遇到需要交互的 Prompt 时有界等待，不无限阻塞。

const (
	ssDest   = "org.freedesktop.secrets"
	ssPath   = dbus.ObjectPath("/org/freedesktop/secrets")
	ssSvc    = "org.freedesktop.Secret.Service"
	ssColl   = "org.freedesktop.Secret.Collection"
	ssItem   = "org.freedesktop.Secret.Item"
	ssPrompt = "org.freedesktop.Secret.Prompt"

	ssDefaultAlias = dbus.ObjectPath("/org/freedesktop/secrets/aliases/default")
	ssNoPrompt     = dbus.ObjectPath("/")

	// nativePromptWait 是等待交互式 Prompt 完成的上限：没有 UI 的会话里，没人能点确定。
	nativePromptWait = 5 * time.Second
	// nativeCallTimeout 是单次 D-Bus 调用的上限。
	nativeCallTimeout = 8 * time.Second
)

// ssSecret 对应 Secret Service 的 Secret 结构（签名 (oayays)）。
type ssSecret struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

type nativeLinux struct {
	conn    *dbus.Conn
	session dbus.ObjectPath
}

func openNativeStore(ctx context.Context) (Store, string, error) {
	conn, err := dialSessionBus(ctx)
	if err != nil {
		return nil, "", err
	}
	n := &nativeLinux{conn: conn}
	var out dbus.Variant
	cctx, cancel := context.WithTimeout(ctx, nativeCallTimeout)
	defer cancel()
	if err := n.svc().CallWithContext(cctx, ssSvc+".OpenSession", 0, "plain", dbus.MakeVariant("")).Store(&out, &n.session); err != nil {
		_ = conn.Close()
		return nil, "", fmt.Errorf("OpenSession 失败：%w", err)
	}
	return n, "godbus/dbus/v5 → org.freedesktop.secrets（plain 会话，默认集合）", nil
}

// dialSessionBus 连接会话总线（私有连接，不用 dbus.SessionBus() 的进程级单例）。
func dialSessionBus(ctx context.Context) (*dbus.Conn, error) {
	return dbus.ConnectSessionBus(dbus.WithContext(ctx))
}

func (n *nativeLinux) svc() dbus.BusObject { return n.conn.Object(ssDest, ssPath) }

func (n *nativeLinux) collection(ctx context.Context) (dbus.ObjectPath, error) {
	var p dbus.ObjectPath
	if err := n.svc().CallWithContext(ctx, ssSvc+".ReadAlias", 0, "default").Store(&p); err != nil {
		return "", fmt.Errorf("ReadAlias(default) 失败：%w", err)
	}
	if p == ssNoPrompt || p == "" {
		return ssDefaultAlias, nil
	}
	return p, nil
}

// waitPrompt 触发并有界等待一个 Prompt；用户没有处理（无 UI）时返回超时错误。
func (n *nativeLinux) waitPrompt(ctx context.Context, prompt dbus.ObjectPath) error {
	if prompt == ssNoPrompt || prompt == "" {
		return nil
	}
	ch := make(chan *dbus.Signal, 8)
	n.conn.Signal(ch)
	defer n.conn.RemoveSignal(ch)
	if err := n.conn.AddMatchSignalContext(ctx, dbus.WithMatchObjectPath(prompt), dbus.WithMatchInterface(ssPrompt), dbus.WithMatchMember("Completed")); err != nil {
		return err
	}
	if err := n.conn.Object(ssDest, prompt).CallWithContext(ctx, ssPrompt+".Prompt", 0, "").Err; err != nil {
		return fmt.Errorf("调用 Prompt 失败：%w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, nativePromptWait)
	defer cancel()
	for {
		select {
		case sig := <-ch:
			if sig.Path != prompt || sig.Name != ssPrompt+".Completed" {
				continue
			}
			if len(sig.Body) > 0 {
				if dismissed, ok := sig.Body[0].(bool); ok && dismissed {
					return errors.New("交互提示被取消（dismissed）")
				}
			}
			return nil
		case <-pctx.Done():
			return fmt.Errorf("等待交互提示超过 %s（无 UI 可处理）：%w", nativePromptWait, pctx.Err())
		}
	}
}

// ensureUnlocked 与 go-keyring 的做法一致：每次操作前对集合调用 Unlock，需要交互时有界等待。
func (n *nativeLinux) ensureUnlocked(ctx context.Context, coll dbus.ObjectPath) error {
	var unlocked []dbus.ObjectPath
	var prompt dbus.ObjectPath
	if err := n.svc().CallWithContext(ctx, ssSvc+".Unlock", 0, []dbus.ObjectPath{coll}).Store(&unlocked, &prompt); err != nil {
		return fmt.Errorf("调用 Unlock 失败：%w", err)
	}
	return n.waitPrompt(ctx, prompt)
}

func (n *nativeLinux) Set(account string, value []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), nativeCallTimeout+nativePromptWait)
	defer cancel()
	coll, err := n.collection(ctx)
	if err != nil {
		return err
	}
	if err := n.ensureUnlocked(ctx, coll); err != nil {
		return err
	}
	props := map[string]dbus.Variant{
		ssItem + ".Label":      dbus.MakeVariant(Service),
		ssItem + ".Attributes": dbus.MakeVariant(map[string]string{"service": Service, "account": account}),
	}
	sec := ssSecret{Session: n.session, Parameters: []byte{}, Value: value, ContentType: "text/plain"}
	var item, prompt dbus.ObjectPath
	if err := n.conn.Object(ssDest, coll).CallWithContext(ctx, ssColl+".CreateItem", 0, props, sec, true).Store(&item, &prompt); err != nil {
		return fmt.Errorf("CreateItem 失败（值 %d 字节）：%w", len(value), err)
	}
	return n.waitPrompt(ctx, prompt)
}

// find 返回匹配的条目路径；没有则返回 ErrNotFound。
func (n *nativeLinux) find(ctx context.Context, account string) (dbus.ObjectPath, error) {
	var unlocked, locked []dbus.ObjectPath
	attrs := map[string]string{"service": Service, "account": account}
	if err := n.svc().CallWithContext(ctx, ssSvc+".SearchItems", 0, attrs).Store(&unlocked, &locked); err != nil {
		return "", fmt.Errorf("SearchItems 失败：%w", err)
	}
	switch {
	case len(unlocked) > 0:
		return unlocked[0], nil
	case len(locked) > 0:
		coll, err := n.collection(ctx)
		if err != nil {
			return "", err
		}
		if err := n.ensureUnlocked(ctx, coll); err != nil {
			return "", err
		}
		return locked[0], nil
	}
	return "", fmt.Errorf("%w（SearchItems 无结果）", ErrNotFound)
}

func (n *nativeLinux) Get(account string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), nativeCallTimeout+nativePromptWait)
	defer cancel()
	item, err := n.find(ctx, account)
	if err != nil {
		return nil, err
	}
	var sec ssSecret
	if err := n.conn.Object(ssDest, item).CallWithContext(ctx, ssItem+".GetSecret", 0, n.session).Store(&sec); err != nil {
		return nil, fmt.Errorf("GetSecret 失败：%w", err)
	}
	return sec.Value, nil
}

func (n *nativeLinux) Delete(account string) error {
	ctx, cancel := context.WithTimeout(context.Background(), nativeCallTimeout+nativePromptWait)
	defer cancel()
	item, err := n.find(ctx, account)
	if err != nil {
		return err
	}
	var prompt dbus.ObjectPath
	if err := n.conn.Object(ssDest, item).CallWithContext(ctx, ssItem+".Delete", 0).Store(&prompt); err != nil {
		return fmt.Errorf("Item.Delete 失败：%w", err)
	}
	return n.waitPrompt(ctx, prompt)
}

func (n *nativeLinux) Close() error { return n.conn.Close() }

// lockDefaultCollection 锁定默认集合（仅 locked 模式、仅在一次性 runner 会话里使用）。
func lockDefaultCollection(ctx context.Context) error {
	conn, err := dialSessionBus(ctx)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck
	n := &nativeLinux{conn: conn}
	coll, err := n.collection(ctx)
	if err != nil {
		return err
	}
	var locked []dbus.ObjectPath
	var prompt dbus.ObjectPath
	if err := n.svc().CallWithContext(ctx, ssSvc+".Lock", 0, []dbus.ObjectPath{coll}).Store(&locked, &prompt); err != nil {
		return fmt.Errorf("调用 Lock 失败：%w", err)
	}
	if prompt != ssNoPrompt && prompt != "" {
		return fmt.Errorf("锁定需要交互提示 %s", prompt)
	}
	if len(locked) == 0 {
		return errors.New("锁定调用没有锁定任何对象")
	}
	return nil
}
