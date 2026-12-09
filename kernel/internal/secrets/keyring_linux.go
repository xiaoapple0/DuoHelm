package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// Linux 后端：经 github.com/godbus/dbus/v5 直接使用 freedesktop Secret Service（纯 Go，无 CGO，不起子进程）。
//
//   - 每次操作新建一条私有会话总线连接、用完即关（不用 dbus.SessionBus() 的进程级单例，也不留长连接）；
//   - 总线地址只取 $DBUS_SESSION_BUS_ADDRESS，其次 $XDG_RUNTIME_DIR/bus 与 /run/user/<uid>/bus；
//     **不会**像 dbus.ConnectSessionBus 那样在没有地址时 autolaunch（dbus-launch 会起外部进程与守护进程）；
//     地址为 "autolaunch:" 时按未设置处理。地址按 D-Bus 规范原样交给 dbus.Dial（环境变量由同一用户控制，
//     与所有 D-Bus 客户端一致，例如 unixexec: 地址会运行其中指定的程序）。
//     没有会话总线（无图形会话的服务器、容器）时直接返回错误，由 keyringStore 归为 ErrUnavailable；
//   - 会话用 "plain" 算法：值在会话总线上明文传输（会话总线只对同一用户开放；go-keyring 与 99designs 同样如此）；
//   - 条目放在默认集合（default 别名），属性 service=DuoHelm、account=<id>；
//   - 每个调用都用 ctx，被锁定的集合需要交互 Prompt 时有界等待（受同一个 ctx 截止时间约束），
//     没有 UI 可处理时超时失败，并尽力 Dismiss 掉遗留的 Prompt。

const (
	ssDest   = "org.freedesktop.secrets"
	ssPath   = dbus.ObjectPath("/org/freedesktop/secrets")
	ssSvc    = "org.freedesktop.Secret.Service"
	ssColl   = "org.freedesktop.Secret.Collection"
	ssItem   = "org.freedesktop.Secret.Item"
	ssPrompt = "org.freedesktop.Secret.Prompt"

	ssDefaultAlias = dbus.ObjectPath("/org/freedesktop/secrets/aliases/default")
	ssNoPrompt     = dbus.ObjectPath("/")

	// ssDismissTimeout 是超时后尽力 Dismiss 遗留 Prompt 的上限。
	ssDismissTimeout = time.Second
)

// ssSecret 对应 Secret Service 的 Secret 结构（签名 (oayays)）。
type ssSecret struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

type linuxKeyring struct{}

func newPlatformKeyring() (keyringBackend, error) { return linuxKeyring{}, nil }

// sessionBusAddress 返回会话总线地址；找不到时返回错误（不 autolaunch）。
func sessionBusAddress() (string, error) {
	// "autolaunch:" 是 D-Bus 的“自动拉起”地址：按未设置处理，继续找现成的 socket，绝不起 dbus-launch。
	if a := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); a != "" && !strings.HasPrefix(a, "autolaunch:") {
		return a, nil
	}
	candidates := make([]string, 0, 2)
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		candidates = append(candidates, filepath.Join(d, "bus"))
	}
	candidates = append(candidates, fmt.Sprintf("/run/user/%d/bus", os.Getuid()))
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && st.Mode()&os.ModeSocket != 0 {
			return "unix:path=" + p, nil
		}
	}
	return "", errors.New("没有 D-Bus 会话总线（未设置 DBUS_SESSION_BUS_ADDRESS，也没有 $XDG_RUNTIME_DIR/bus 或 /run/user/<uid>/bus）")
}

// connect 建立并认证一条私有会话总线连接；ctx 到期会关闭连接，使卡住的握手立刻失败。
func connect(ctx context.Context) (*dbus.Conn, error) {
	addr, err := sessionBusAddress()
	if err != nil {
		return nil, err
	}
	conn, err := dbus.Dial(addr, dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("连接会话总线失败：%w", err)
	}
	// Auth 与 Hello 不接受 ctx：到期时由 AfterFunc 关闭连接，让它们返回错误。
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.Auth(nil); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("D-Bus 认证失败：%w", err)
	}
	if err := conn.Hello(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("D-Bus Hello 失败：%w", err)
	}
	return conn, nil
}

// ssClient 是一次操作内使用的连接与 Secret Service 会话。
type ssClient struct {
	conn    *dbus.Conn
	session dbus.ObjectPath
}

func openClient(ctx context.Context) (*ssClient, error) {
	conn, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	c := &ssClient{conn: conn}
	var out dbus.Variant
	if err := c.svc().CallWithContext(ctx, ssSvc+".OpenSession", 0, "plain", dbus.MakeVariant("")).Store(&out, &c.session); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("调用 Secret Service 的 OpenSession 失败：%w", err)
	}
	return c, nil
}

func (c *ssClient) close() { _ = c.conn.Close() }

func (c *ssClient) svc() dbus.BusObject { return c.conn.Object(ssDest, ssPath) }

func (c *ssClient) collection(ctx context.Context) (dbus.ObjectPath, error) {
	var p dbus.ObjectPath
	if err := c.svc().CallWithContext(ctx, ssSvc+".ReadAlias", 0, "default").Store(&p); err != nil {
		return "", fmt.Errorf("ReadAlias(default) 失败：%w", err)
	}
	if p == ssNoPrompt || p == "" {
		return ssDefaultAlias, nil
	}
	return p, nil
}

// waitPrompt 触发并有界等待一个 Prompt（上限就是 ctx 的截止时间）；没人处理（无 UI）时返回 ctx 错误。
func (c *ssClient) waitPrompt(ctx context.Context, prompt dbus.ObjectPath) error {
	if prompt == ssNoPrompt || prompt == "" {
		return nil
	}
	ch := make(chan *dbus.Signal, 8)
	c.conn.Signal(ch)
	defer c.conn.RemoveSignal(ch)
	if err := c.conn.AddMatchSignalContext(ctx, dbus.WithMatchObjectPath(prompt), dbus.WithMatchInterface(ssPrompt), dbus.WithMatchMember("Completed")); err != nil {
		return err
	}
	if err := c.conn.Object(ssDest, prompt).CallWithContext(ctx, ssPrompt+".Prompt", 0, "").Err; err != nil {
		return fmt.Errorf("调用 Prompt 失败：%w", err)
	}
	err := awaitCompleted(ctx, ch, prompt)
	if ctx.Err() != nil {
		// 尽力撤掉遗留的 Prompt，别让一个没人理的弹窗留在用户桌面上。
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ssDismissTimeout)
		defer cancel()
		_ = c.conn.Object(ssDest, prompt).CallWithContext(dctx, ssPrompt+".Dismiss", 0).Err
	}
	return err
}

// awaitCompleted 在信号通道上等待指定 Prompt 的 Completed 信号。
//
// godbus 在连接关闭时会关闭已登记的信号通道（总线守护进程崩溃、会话结束，或者本包在 ctx 到期时自己关闭连接），
// 此时从通道读到的是 nil 与 ok=false：必须按“连接已断开”返回错误，不能解引用 nil 信号。
// ctx 到期与通道关闭可能同时就绪，select 的选择是随机的，所以两条路径都得给出同样可判别的结果。
func awaitCompleted(ctx context.Context, ch <-chan *dbus.Signal, prompt dbus.ObjectPath) error {
	for {
		select {
		case sig, ok := <-ch:
			if !ok || sig == nil {
				if err := ctx.Err(); err != nil {
					return fmt.Errorf("等待交互提示未完成（没有 UI 可处理）：%w", err)
				}
				return errors.New("等待交互提示期间 D-Bus 连接已断开")
			}
			if sig.Path != prompt || sig.Name != ssPrompt+".Completed" {
				continue
			}
			if len(sig.Body) > 0 {
				if dismissed, ok := sig.Body[0].(bool); ok && dismissed {
					return errors.New("交互提示被取消（dismissed）")
				}
			}
			return nil
		case <-ctx.Done():
			return fmt.Errorf("等待交互提示未完成（没有 UI 可处理）：%w", ctx.Err())
		}
	}
}

// unlock 对集合调用 Unlock；需要交互时有界等待。
func (c *ssClient) unlock(ctx context.Context, coll dbus.ObjectPath) error {
	var unlocked []dbus.ObjectPath
	var prompt dbus.ObjectPath
	if err := c.svc().CallWithContext(ctx, ssSvc+".Unlock", 0, []dbus.ObjectPath{coll}).Store(&unlocked, &prompt); err != nil {
		return fmt.Errorf("调用 Unlock 失败：%w", err)
	}
	return c.waitPrompt(ctx, prompt)
}

// find 返回匹配的条目路径；没有则返回 ErrNotFound。条目被锁时先解锁。
func (c *ssClient) find(ctx context.Context, id string) (dbus.ObjectPath, error) {
	var unlocked, locked []dbus.ObjectPath
	attrs := map[string]string{"service": KeyringService, "account": id}
	if err := c.svc().CallWithContext(ctx, ssSvc+".SearchItems", 0, attrs).Store(&unlocked, &locked); err != nil {
		return "", fmt.Errorf("SearchItems 失败：%w", err)
	}
	switch {
	case len(unlocked) > 0:
		return unlocked[0], nil
	case len(locked) > 0:
		coll, err := c.collection(ctx)
		if err != nil {
			return "", err
		}
		if err := c.unlock(ctx, coll); err != nil {
			return "", err
		}
		return locked[0], nil
	}
	return "", ErrNotFound
}

func (linuxKeyring) probe(ctx context.Context) error {
	c, err := openClient(ctx)
	if err != nil {
		return err
	}
	c.close()
	return nil
}

func (linuxKeyring) set(ctx context.Context, id string, value []byte) error {
	c, err := openClient(ctx)
	if err != nil {
		return err
	}
	defer c.close()
	coll, err := c.collection(ctx)
	if err != nil {
		return err
	}
	if err := c.unlock(ctx, coll); err != nil {
		return err
	}
	props := map[string]dbus.Variant{
		ssItem + ".Label":      dbus.MakeVariant(KeyringService + ":" + id),
		ssItem + ".Attributes": dbus.MakeVariant(map[string]string{"service": KeyringService, "account": id}),
	}
	sec := ssSecret{Session: c.session, Parameters: []byte{}, Value: value, ContentType: "application/octet-stream"}
	var item, prompt dbus.ObjectPath
	if err := c.conn.Object(ssDest, coll).CallWithContext(ctx, ssColl+".CreateItem", 0, props, sec, true).Store(&item, &prompt); err != nil {
		return fmt.Errorf("CreateItem 失败：%w", err)
	}
	return c.waitPrompt(ctx, prompt)
}

func (linuxKeyring) get(ctx context.Context, id string) ([]byte, error) {
	c, err := openClient(ctx)
	if err != nil {
		return nil, err
	}
	defer c.close()
	item, err := c.find(ctx, id)
	if err != nil {
		return nil, err
	}
	var sec ssSecret
	if err := c.conn.Object(ssDest, item).CallWithContext(ctx, ssItem+".GetSecret", 0, c.session).Store(&sec); err != nil {
		return nil, fmt.Errorf("GetSecret 失败：%w", err)
	}
	return sec.Value, nil
}

func (linuxKeyring) delete(ctx context.Context, id string) error {
	c, err := openClient(ctx)
	if err != nil {
		return err
	}
	defer c.close()
	item, err := c.find(ctx, id)
	if err != nil {
		return err
	}
	var prompt dbus.ObjectPath
	if err := c.conn.Object(ssDest, item).CallWithContext(ctx, ssItem+".Delete", 0).Store(&prompt); err != nil {
		return fmt.Errorf("Item.Delete 失败：%w", err)
	}
	return c.waitPrompt(ctx, prompt)
}
