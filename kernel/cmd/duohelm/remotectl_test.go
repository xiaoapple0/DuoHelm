package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/remote"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// 本文件是远程服务控制器 [remoteController] 的单元测试：用假的 KernelService handler 代替 api，不起 daemon，
// 全部只监听 127.0.0.1，证书与数据目录在沙箱临时目录。

const (
	streamProc = kernelv1connect.KernelServiceWatchEventsProcedure // readonly 即可访问、且会长时间阻塞的方法
	plainProc  = kernelv1connect.KernelServiceGetStatusProcedure
)

// freePort 返回一个当前空闲的回环端口（先监听再关闭；测试内串行使用，竞争窗口可以忽略）。
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func loopAddr(port int) string { return "127.0.0.1:" + strconv.Itoa(port) }

// refused 断言 addr 上没有任何监听（连接被拒绝）。
func refused(t *testing.T, addr string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		_ = c.Close()
		t.Fatalf("%s 上仍有监听，期望连接被拒绝", addr)
	}
}

// autoCASettings 是回环 + 自签 CA 的配置。
func autoCASettings(addr string) remote.Settings {
	return remote.Settings{ListenAddr: addr, TLSMode: remote.TLSAutoCA}
}

var cliOrigin = remote.Origin{Actor: "user", Client: "cli"}

// remoteHTTP 是带 CA 信任、同源 Origin 与设备 Cookie 的 HTTP 客户端。
type remoteTransport struct {
	base   http.RoundTripper
	origin string
	cookie *http.Cookie
	header map[string]string
}

func (r remoteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if req.Header.Get("Origin") == "" {
		req.Header.Set("Origin", r.origin)
	}
	if r.cookie != nil {
		req.AddCookie(r.cookie)
	}
	for k, v := range r.header {
		req.Header.Set(k, v)
	}
	return r.base.RoundTrip(req)
}

func newRemoteHTTPClient(t *testing.T, caPEM []byte, addr string, cookie *http.Cookie) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("CA PEM 无法解析")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{
		Transport:     remoteTransport{base: tr, origin: "https://" + addr, cookie: cookie},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}
}

// redeemPairing 经真实的 POST /pair/<token> 兑换配对令牌，返回设备 Cookie。
func redeemPairing(t *testing.T, hc *http.Client, addr, token string) *http.Cookie {
	t.Helper()
	resp, err := hc.Post("https://"+addr+remote.PairPathPrefix+token, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatalf("兑换配对令牌: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSeeOther {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("兑换配对令牌 = %d %s，期望 303", resp.StatusCode, b)
	}
	for _, c := range resp.Cookies() {
		if c.Name == remote.CookieNameSecure {
			return c
		}
	}
	t.Fatalf("兑换响应没有会话 Cookie：%v", resp.Header)
	return nil
}

// ctlEnv 是控制器单测环境：真实 store / audit / remote.Store，假的 KernelService handler。
type ctlEnv struct {
	t       *testing.T
	dataDir string
	st      *store.Store
	rs      *remote.Store
	ctl     *remoteController
	logs    *logBuf

	mu        sync.Mutex
	streamCtx []context.Context // 每次启动传给 NewAPI 的流级 context
	streamEnd chan struct{}     // 每有一条 streamProc 请求结束就写一次
	streaming atomic.Int32      // 正在阻塞中的 streamProc 请求数
}

func newCtlEnv(t *testing.T, mod func(*remoteControllerOptions)) *ctlEnv {
	t.Helper()
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rs, err := remote.New(st, audit.New(st, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &ctlEnv{t: t, dataDir: dataDir, st: st, rs: rs, logs: &logBuf{}, streamEnd: make(chan struct{}, 64)}
	opts := remoteControllerOptions{
		Store: rs, DataDir: dataDir, Logger: e.logs.logger(), StopTimeout: 30 * time.Second, // 远大于优雅停止所需，区分“取消长流”与“超时强杀”
		NewAPI: func(streamCtx context.Context) (string, http.Handler) {
			e.mu.Lock()
			e.streamCtx = append(e.streamCtx, streamCtx)
			e.mu.Unlock()
			return "/duohelm.kernel.v1.KernelService/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/WatchEvents") {
					e.streaming.Add(1)
					defer func() { e.streaming.Add(-1); e.streamEnd <- struct{}{} }()
					w.Header().Set("Content-Type", "application/octet-stream")
					w.WriteHeader(http.StatusOK)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case <-streamCtx.Done():
					case <-r.Context().Done():
					}
					return
				}
				_, _ = io.WriteString(w, "ok")
			})
		},
	}
	if mod != nil {
		mod(&opts)
	}
	ctl, err := newRemoteController(opts)
	if err != nil {
		t.Fatal(err)
	}
	e.ctl = ctl
	t.Cleanup(func() { _ = ctl.Close(context.WithoutCancel(context.Background())) })
	return e
}

func (e *ctlEnv) enable(s remote.Settings) {
	e.t.Helper()
	if _, err := e.rs.Enable(context.Background(), cliOrigin, s); err != nil {
		e.t.Fatalf("Enable: %v", err)
	}
}

// pair 在运行实例上配对一台设备，返回它的 Cookie 与访问用客户端。
func (e *ctlEnv) pair(role remote.Role) (*http.Client, *http.Cookie, string) {
	e.t.Helper()
	ticket, addr, err := e.ctl.CreatePairing("设备-"+string(role), role, 0)
	if err != nil {
		e.t.Fatalf("CreatePairing: %v", err)
	}
	ca, err := e.ctl.CACertPEM()
	if err != nil {
		e.t.Fatal(err)
	}
	cookie := redeemPairing(e.t, newRemoteHTTPClient(e.t, ca, addr, nil), addr, ticket.Token)
	return newRemoteHTTPClient(e.t, ca, addr, cookie), cookie, addr
}

func (e *ctlEnv) status() remoteStatus { return e.ctl.Status() }

// openStream 在已配对的客户端上打开会长时间阻塞的 streamProc 请求，等到服务端 handler 进入阻塞后返回；done 在请求结束时收到结果。
func (e *ctlEnv) openStream(hc *http.Client, addr string) <-chan error {
	e.t.Helper()
	done := make(chan error, 1)
	req, err := http.NewRequest(http.MethodPost, "https://"+addr+"/api"+streamProc, strings.NewReader("{}"))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		e.t.Fatalf("打开流: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("打开流 = %d %s", resp.StatusCode, b)
	}
	go func() {
		_, err := io.Copy(io.Discard, resp.Body) // 服务端结束流（或断开连接）时返回
		_ = resp.Body.Close()
		done <- err
	}()
	eventually(e.t, 10*time.Second, "服务端 handler 已进入阻塞", func() bool { return e.streaming.Load() == 1 })
	return done
}

func waitDone(t *testing.T, done <-chan error, what string) {
	t.Helper()
	select {
	case err := <-done:
		_ = err // 流结束的具体错误不重要，只关心它已结束
	case <-time.After(10 * time.Second):
		t.Fatalf("10 秒内没有结束：%s", what)
	}
}

func (e *ctlEnv) statusCode(hc *http.Client, addr, proc string) int {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://"+addr+"/api"+proc, strings.NewReader("{}"))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		e.t.Fatalf("请求 %s: %v", proc, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// 默认关闭：没有配置时 Start 什么都不做，不监听、不能生成配对链接。
func TestRemoteControllerDefaultOffNeverListens(t *testing.T) {
	e := newCtlEnv(t, nil)
	if err := e.ctl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st := e.status(); st.Running || st.Addr != "" || st.LastError != "" {
		t.Fatalf("默认配置下不得运行：%+v", st)
	}
	if len(e.streamCtx) != 0 {
		t.Error("未启用时不应构造 KernelService handler")
	}
	if _, _, err := e.ctl.CreatePairing("x", remote.RoleReadonly, 0); !errors.Is(err, errRemoteNotRunning) {
		t.Errorf("未运行时 CreatePairing = %v，期望 errRemoteNotRunning", err)
	}
	if _, err := e.ctl.CreateConfirmCode(0); !errors.Is(err, errRemoteNotRunning) {
		t.Errorf("未运行时 CreateConfirmCode = %v", err)
	}
	// 已 Disable 的配置（enabled = 0 但保留地址）同样不监听。
	port := freePort(t)
	e.enable(autoCASettings(loopAddr(port)))
	if err := e.rs.Disable(context.Background(), cliOrigin); err != nil {
		t.Fatal(err)
	}
	if err := e.ctl.Reconfigure(context.Background()); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if err := e.ctl.Start(context.Background()); err != nil { // 启动路径同样只认 enabled = 1
		t.Fatalf("Start: %v", err)
	}
	refused(t, loopAddr(port))
	if e.status().Running {
		t.Error("enabled = 0 时不得运行")
	}
}

// 经控制器 enable / disable：监听器随配置启停，未配对 401，配对后可访问；停用时活跃长流被断开，已配对设备在重新启用后仍有效。
func TestRemoteControllerEnableDisableHotSwitch(t *testing.T) {
	e := newCtlEnv(t, nil)
	port := freePort(t)
	addr := loopAddr(port)
	ctx := context.Background()
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	refused(t, addr)

	e.enable(autoCASettings(addr))
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatalf("Reconfigure（启用）: %v", err)
	}
	if st := e.status(); !st.Running || st.Addr != addr || st.NonLoopback {
		t.Fatalf("启用后状态 = %+v", st)
	}
	ca, err := e.ctl.CACertPEM()
	if err != nil {
		t.Fatal(err)
	}
	if got := e.statusCode(newRemoteHTTPClient(t, ca, addr, nil), addr, plainProc); got != http.StatusUnauthorized {
		t.Errorf("未配对访问 = %d，期望 401", got)
	}
	hc, _, _ := e.pair(remote.RoleReadonly)
	if got := e.statusCode(hc, addr, plainProc); got != http.StatusOK {
		t.Errorf("已配对访问 = %d", got)
	}
	done := e.openStream(hc, addr)

	if err := e.rs.Disable(ctx, cliOrigin); err != nil {
		t.Fatal(err)
	}
	stopStart := time.Now()
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatalf("Reconfigure（停用）: %v", err)
	}
	if d := time.Since(stopStart); d > 5*time.Second {
		t.Errorf("停用耗时 %v：应取消流级 context 优雅结束，而不是等到 StopTimeout 后强制关闭", d)
	}
	waitDone(t, done, "停用后活跃长流应被断开")
	refused(t, addr)
	if st := e.status(); st.Running {
		t.Errorf("停用后仍在运行：%+v", st)
	}
	e.mu.Lock()
	first := e.streamCtx[0]
	e.mu.Unlock()
	if first.Err() == nil {
		t.Error("停止时必须取消该实例的流级 context")
	}

	// 重新启用：库里的设备与 Cookie 仍有效（停止只丢内存状态，不吊销设备）。
	e.enable(autoCASettings(addr))
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatal(err)
	}
	ca2, err := e.ctl.CACertPEM()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ca, ca2) {
		t.Error("重新启用不得重建自签 CA")
	}
	if got := e.statusCode(hc, addr, plainProc); got != http.StatusOK {
		t.Errorf("重新启用后已配对设备 = %d，期望仍可访问", got)
	}
}

// 修改监听地址：旧端口立即关闭、活跃长流断开、新端口提供服务；旧实例内存里的配对链接随之作废，库里的设备 Cookie 仍有效。
func TestRemoteControllerChangeListenAddr(t *testing.T) {
	e := newCtlEnv(t, nil)
	ctx := context.Background()
	oldAddr, newAddr := loopAddr(freePort(t)), loopAddr(freePort(t))
	e.enable(autoCASettings(oldAddr))
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	hc, _, _ := e.pair(remote.RoleReadonly)
	done := e.openStream(hc, oldAddr)
	pending, _, err := e.ctl.CreatePairing("未兑换", remote.RoleAdmin, 0)
	if err != nil {
		t.Fatal(err)
	}

	e.enable(autoCASettings(newAddr))
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatalf("Reconfigure（改地址）: %v", err)
	}
	waitDone(t, done, "改地址后旧实例的活跃长流应被断开")
	refused(t, oldAddr)
	if st := e.status(); !st.Running || st.Addr != newAddr {
		t.Fatalf("改地址后状态 = %+v", st)
	}
	ca, err := e.ctl.CACertPEM()
	if err != nil {
		t.Fatal(err)
	}
	// 新地址上用旧 Cookie（设备在库里）可以访问。
	cookie := cookieOf(t, hc, oldAddr)
	if got := e.statusCode(newRemoteHTTPClient(t, ca, newAddr, cookie), newAddr, plainProc); got != http.StatusOK {
		t.Errorf("新地址上的已配对设备 = %d", got)
	}
	// 旧实例内存里的配对链接已作废（新实例新建了配对表）。
	resp, err := newRemoteHTTPClient(t, ca, newAddr, nil).Post("https://"+newAddr+remote.PairPathPrefix+pending.Token, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("旧实例的配对链接在新实例上 = %d，期望 404", resp.StatusCode)
	}
}

// cookieOf 取出 hc 的传输层里携带的设备 Cookie。
func cookieOf(t *testing.T, hc *http.Client, _ string) *http.Cookie {
	t.Helper()
	rt, ok := hc.Transport.(remoteTransport)
	if !ok || rt.cookie == nil {
		t.Fatal("客户端没有设备 Cookie")
	}
	return rt.cookie
}

// 配置没有变化的 Reconfigure 是空操作：不断开已有连接、不丢配对链接。
func TestRemoteControllerReconfigureUnchangedKeepsSession(t *testing.T) {
	e := newCtlEnv(t, nil)
	ctx := context.Background()
	addr := loopAddr(freePort(t))
	e.enable(autoCASettings(addr))
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	hc, _, _ := e.pair(remote.RoleReadonly)
	done := e.openStream(hc, addr)
	ticket, _, err := e.ctl.CreatePairing("保留", remote.RoleReadonly, 0)
	if err != nil {
		t.Fatal(err)
	}
	e.enable(autoCASettings(addr)) // 同样的配置再写一次（updated_at_ns 变化，监听相关字段不变）
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("配置未变化时不得断开活跃长流（流以 %v 结束）", err)
	case <-time.After(300 * time.Millisecond):
	}
	if n := len(e.streamCtx); n != 1 {
		t.Errorf("配置未变化时不得重建实例：NewAPI 调用 %d 次", n)
	}
	ca, _ := e.ctl.CACertPEM()
	cookie := redeemPairing(t, newRemoteHTTPClient(t, ca, addr, nil), addr, ticket.Token) // 配对链接仍然有效
	if cookie == nil {
		t.Fatal("配对链接应仍可兑换")
	}
}

// 失败一律 Fail-Closed 保持停止：端口被占用、证书无效、配置行损坏。旧实例已停止，LastError 记录原因。
func TestRemoteControllerFailuresStayStopped(t *testing.T) {
	ctx := context.Background()

	t.Run("端口被占用", func(t *testing.T) {
		e := newCtlEnv(t, nil)
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = busy.Close() }()
		okAddr := loopAddr(freePort(t))
		e.enable(autoCASettings(okAddr))
		if err := e.ctl.Start(ctx); err != nil {
			t.Fatal(err)
		}
		e.enable(autoCASettings(busy.Addr().String()))
		if err := e.ctl.Reconfigure(ctx); err == nil {
			t.Fatal("端口被占用时 Reconfigure 应返回错误")
		}
		refused(t, okAddr) // 旧配置不会继续暴露
		if st := e.status(); st.Running || st.LastError == "" {
			t.Errorf("失败后状态 = %+v，期望已停止并带 LastError", st)
		}
		// 恢复：改回可用地址即可再次启动，LastError 清空。
		e.enable(autoCASettings(okAddr))
		if err := e.ctl.Reconfigure(ctx); err != nil {
			t.Fatal(err)
		}
		if st := e.status(); !st.Running || st.LastError != "" {
			t.Errorf("恢复后状态 = %+v", st)
		}
	})

	t.Run("证书文件无效", func(t *testing.T) {
		e := newCtlEnv(t, nil)
		addr := loopAddr(freePort(t))
		s := remote.Settings{ListenAddr: addr, TLSMode: remote.TLSFiles,
			TLSCertPath: filepath.Join(t.TempDir(), "nope.crt"), TLSKeyPath: filepath.Join(t.TempDir(), "nope.key")}
		e.enable(s)
		if err := e.ctl.Start(ctx); err == nil {
			t.Fatal("证书文件不存在时 Start 应返回错误")
		}
		refused(t, addr)
		if st := e.status(); st.Running || st.LastError == "" {
			t.Errorf("状态 = %+v", st)
		}
	})

	t.Run("配置行损坏", func(t *testing.T) {
		e := newCtlEnv(t, nil)
		addr := loopAddr(freePort(t))
		e.enable(autoCASettings(addr))
		err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			_, err := tx.ExecContext(ctx, `UPDATE remote_settings SET listen_addr = 'not-an-address'`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		err = e.ctl.Start(ctx)
		if !errors.Is(err, remote.ErrCorrupt) {
			t.Fatalf("Start = %v，期望 ErrCorrupt", err)
		}
		refused(t, addr)
		if e.status().Running {
			t.Error("配置损坏时绝不监听")
		}
	})

	t.Run("运行中配置变损坏", func(t *testing.T) {
		e := newCtlEnv(t, nil)
		addr := loopAddr(freePort(t))
		e.enable(autoCASettings(addr))
		if err := e.ctl.Start(ctx); err != nil {
			t.Fatal(err)
		}
		err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			_, err := tx.ExecContext(ctx, `UPDATE remote_settings SET listen_addr = 'not-an-address'`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.ctl.Reconfigure(ctx); !errors.Is(err, remote.ErrCorrupt) {
			t.Fatalf("Reconfigure = %v，期望 ErrCorrupt", err)
		}
		refused(t, addr) // 配置状态未知：停止，不继续按旧配置暴露
	})
}

// Close 之后控制器不再接受启动与重新配置（停机过程中并发的启停请求不得重新打开监听）。
func TestRemoteControllerCloseRejectsFurtherUse(t *testing.T) {
	e := newCtlEnv(t, nil)
	ctx := context.Background()
	addr := loopAddr(freePort(t))
	e.enable(autoCASettings(addr))
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.ctl.Close(ctx); err != nil {
		t.Fatal(err)
	}
	refused(t, addr)
	if err := e.ctl.Reconfigure(ctx); !errors.Is(err, errRemoteClosed) {
		t.Errorf("Close 后 Reconfigure = %v", err)
	}
	if err := e.ctl.Start(ctx); !errors.Is(err, errRemoteClosed) {
		t.Errorf("Close 后 Start = %v", err)
	}
	refused(t, addr)
	if err := e.ctl.Close(ctx); err != nil { // 幂等
		t.Errorf("重复 Close = %v", err)
	}
}

// 重复 Start 返回 errRemoteRunning；Stop 幂等且不改配置，之后 Reconfigure 能重新启动。
func TestRemoteControllerStartTwiceAndStop(t *testing.T) {
	e := newCtlEnv(t, nil)
	ctx := context.Background()
	addr := loopAddr(freePort(t))
	e.enable(autoCASettings(addr))
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.ctl.Start(ctx); !errors.Is(err, errRemoteRunning) {
		t.Errorf("重复 Start = %v", err)
	}
	if err := e.ctl.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.ctl.Stop(ctx); err != nil {
		t.Errorf("重复 Stop = %v", err)
	}
	refused(t, addr)
	if s, err := e.rs.GetSettings(ctx); err != nil || !s.Enabled {
		t.Errorf("Stop 不得改 remote_settings：%+v %v", s, err)
	}
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatal(err)
	}
	if !e.status().Running {
		t.Error("Reconfigure 应按库里的配置重新启动")
	}
}

// 回环监听不记风险日志。
func TestRemoteControllerLoopbackLogsNoRisk(t *testing.T) {
	e := newCtlEnv(t, func(o *remoteControllerOptions) { o.RiskLogInterval = 5 * time.Millisecond })
	e.enable(autoCASettings(loopAddr(freePort(t))))
	if err := e.ctl.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // 反向断言：给假想的风险日志循环足够多个间隔（不是等待某个事件）
	if strings.Contains(e.logs.String(), "安全风险") {
		t.Errorf("回环监听不应记风险日志：%s", e.logs.String())
	}
}

// 风险日志循环：启动时立即记一次、之后每个间隔再记，停止后不再记；循环随实例停止而退出。
func TestRemoteRiskLoopLogsRepeatedlyUntilStopped(t *testing.T) {
	logs := &logBuf{}
	c, err := newRemoteController(remoteControllerOptions{
		Store: &remote.Store{}, DataDir: t.TempDir(), Logger: logs.logger(), RiskLogInterval: 5 * time.Millisecond,
		NewAPI: func(context.Context) (string, http.Handler) { return "/x/", http.NotFoundHandler() },
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &remoteRun{addr: "0.0.0.0:8443", settings: remote.Settings{TLSMode: remote.TLSAutoCA}, riskStop: make(chan struct{}), riskDone: make(chan struct{})}
	go c.riskLoop(r)
	count := func() int { return strings.Count(logs.String(), "安全风险") }
	eventually(t, 10*time.Second, "风险日志至少重复 3 次", func() bool { return count() >= 3 })
	close(r.riskStop)
	waitDone(t, closedAsErr(r.riskDone), "风险日志循环应随 riskStop 退出")
	n := count()
	time.Sleep(50 * time.Millisecond) // 反向断言：停止后不再增长
	if count() != n {
		t.Errorf("停止后风险日志仍在增长：%d → %d", n, count())
	}
	if !strings.Contains(logs.String(), "0.0.0.0:8443") {
		t.Errorf("风险日志应带监听地址：%s", logs.String())
	}
}

// Serve 异常退出（这里经关闭底层监听器制造真实的 Accept 失败）后，“是否运行中”在所有判定点口径一致：
// Status 报未运行，CreatePairing / CreateConfirmCode / CACertPEM 不再为死监听器签发东西，Start 清理旧实例后按配置重新启动而不是误报 errRemoteRunning。
func TestRemoteControllerServeExitedUnifiedRunningView(t *testing.T) {
	e := newCtlEnv(t, nil)
	ctx := context.Background()
	addr := loopAddr(freePort(t))
	e.enable(autoCASettings(addr))
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	e.ctl.mu.Lock()
	ln := e.ctl.run.ln
	e.ctl.mu.Unlock()
	_ = ln.Close() // Serve 的 Accept 失败 → 异常退出
	eventually(t, 10*time.Second, "Status 报告 Serve 已异常退出", func() bool { return !e.status().Running })
	if st := e.status(); st.LastError == "" {
		t.Errorf("异常退出应带原因：%+v", st)
	}
	if _, _, err := e.ctl.CreatePairing("x", remote.RoleReadonly, 0); !errors.Is(err, errRemoteNotRunning) {
		t.Errorf("Serve 已退出时 CreatePairing = %v，期望 errRemoteNotRunning", err)
	}
	if _, err := e.ctl.CreateConfirmCode(0); !errors.Is(err, errRemoteNotRunning) {
		t.Errorf("Serve 已退出时 CreateConfirmCode = %v，期望 errRemoteNotRunning", err)
	}
	if _, err := e.ctl.CACertPEM(); !errors.Is(err, errRemoteNotRunning) {
		t.Errorf("Serve 已退出时 CACertPEM = %v，期望 errRemoteNotRunning", err)
	}
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatalf("Serve 已退出后 Start 应清理旧实例并重新启动：%v", err)
	}
	if st := e.status(); !st.Running || st.LastError != "" {
		t.Fatalf("重新启动后应运行且清空错误：%+v", st)
	}
	if _, _, err := e.ctl.CreatePairing("x", remote.RoleReadonly, 0); err != nil {
		t.Errorf("重新启动后 CreatePairing: %v", err)
	}
}

// Serve 退出后风险日志循环自行结束（不必等到 Stop / Reconfigure / Close）。
func TestRemoteRiskLoopStopsWhenServeExits(t *testing.T) {
	logs := &logBuf{}
	c, err := newRemoteController(remoteControllerOptions{
		Store: &remote.Store{}, DataDir: t.TempDir(), Logger: logs.logger(), RiskLogInterval: time.Hour,
		NewAPI: func(context.Context) (string, http.Handler) { return "/x/", http.NotFoundHandler() },
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &remoteRun{addr: "0.0.0.0:8443", settings: remote.Settings{TLSMode: remote.TLSAutoCA},
		riskStop: make(chan struct{}), riskDone: make(chan struct{}), serveDone: make(chan struct{})}
	go c.riskLoop(r)
	eventually(t, 10*time.Second, "启动时先记一次风险日志", func() bool { return strings.Contains(logs.String(), "安全风险") })
	close(r.serveDone) // 模拟 Serve 退出；riskStop 不关闭
	waitDone(t, closedAsErr(r.riskDone), "Serve 退出后风险日志循环应自行结束")
}

func closedAsErr(c <-chan struct{}) <-chan error {
	out := make(chan error, 1)
	go func() { <-c; out <- nil }()
	return out
}

func TestNonLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8443": false, "[::1]:8443": false, "127.9.9.9:1": false, "[::ffff:127.0.0.1]:1": false,
		"0.0.0.0:8443": true, "[::]:8443": true, "192.168.1.5:8443": true, "100.64.0.1:1": true, "8.8.8.8:443": true,
		"localhost:8443": true, "example.com:443": true, "garbage": true, "": true, "127.0.0.1": true,
	}
	for addr, want := range cases {
		if got := nonLoopbackAddr(addr); got != want {
			t.Errorf("nonLoopbackAddr(%q) = %v，期望 %v", addr, got, want)
		}
	}
}

func TestAllowedHostsFor(t *testing.T) {
	cases := []struct {
		name string
		s    remote.Settings
		want []string
	}{
		{"通配地址不自动放行", remote.Settings{ListenAddr: "0.0.0.0:8443", AllowedHosts: []string{"a.example"}}, []string{"a.example"}},
		{"IPv6 通配", remote.Settings{ListenAddr: "[::]:8443"}, nil},
		{"具体地址并入", remote.Settings{ListenAddr: "192.168.1.5:8443", AllowedHosts: []string{"a.example"}}, []string{"a.example", "192.168.1.5:8443"}},
		{"IPv6 具体地址带方括号", remote.Settings{ListenAddr: "[fd00::5]:8443"}, []string{"[fd00::5]:8443"}},
	}
	for _, c := range cases {
		got := allowedHostsFor(c.s)
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: allowedHostsFor = %v，期望 %v", c.name, got, c.want)
		}
	}
}

// files 模式：替换证书文件后 Reconfigure 立即热加载（不等轮询间隔）；替换成损坏文件保留旧证书并返回错误。
func TestRemoteControllerFilesCertReloadOnReconfigure(t *testing.T) {
	e := newCtlEnv(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "srv.crt"), filepath.Join(dir, "srv.key")
	cert1 := writeSelfSigned(t, certPath, keyPath, 1)
	addr := loopAddr(freePort(t))
	e.enable(remote.Settings{ListenAddr: addr, TLSMode: remote.TLSFiles, TLSCertPath: certPath, TLSKeyPath: keyPath})
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := serverCertSerial(t, addr, cert1); got != 1 {
		t.Fatalf("初始证书序列号 = %d", got)
	}
	cert2 := writeSelfSigned(t, certPath, keyPath, 2)
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatalf("Reconfigure（证书替换）: %v", err)
	}
	if got := serverCertSerial(t, addr, cert2); got != 2 {
		t.Fatalf("热加载后证书序列号 = %d，期望 2", got)
	}
	if err := os.WriteFile(certPath, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.ctl.Reconfigure(ctx); err == nil {
		t.Error("证书文件损坏时 Reconfigure 应报错")
	}
	if !e.status().Running {
		t.Error("证书文件损坏不得中断服务")
	}
	if got := serverCertSerial(t, addr, cert2); got != 2 {
		t.Errorf("损坏后应保留旧证书，序列号 = %d", got)
	}
}

// writeSelfSigned 生成给 127.0.0.1 的自签证书写入文件，返回证书 PEM（作为客户端信任根）。
func writeSelfSigned(t *testing.T, certPath, keyPath string, serial int64) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "duohelm-test"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPEM
}

// serverCertSerial 以 trustPEM 为唯一信任根握手 addr，返回服务端出示证书的序列号；握手失败（出示的不是该证书）即失败。
func serverCertSerial(t *testing.T, addr string, trustPEM []byte) int64 {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(trustPEM) {
		t.Fatal("信任根无法解析")
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("握手 %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

// 并发 Reconfigure / Stop 互相串行，不 panic、不泄漏监听（-race 在 Linux / macOS CI 上检查）。
func TestRemoteControllerConcurrentReconfigure(t *testing.T) {
	e := newCtlEnv(t, nil)
	ctx := context.Background()
	addrA, addrB := loopAddr(freePort(t)), loopAddr(freePort(t))
	e.enable(autoCASettings(addrA))
	if err := e.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 4 {
			case 0:
				_ = e.ctl.Reconfigure(ctx)
			case 1:
				_ = e.ctl.Stop(ctx)
			case 2:
				_ = e.ctl.Status()
			case 3:
				_, _, _ = e.ctl.CreatePairing("并发", remote.RoleReadonly, 0)
			}
		}()
	}
	wg.Wait()
	e.enable(autoCASettings(addrB))
	if err := e.ctl.Reconfigure(ctx); err != nil {
		t.Fatal(err)
	}
	refused(t, addrA)
	if st := e.status(); !st.Running || st.Addr != addrB {
		t.Fatalf("并发之后的最终状态 = %+v", st)
	}
}
