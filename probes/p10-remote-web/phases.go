package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// config 是一次运行的配置（已校验）。
type config struct {
	Bin     string // duohelm 二进制的绝对路径
	WorkDir string // 工作目录（数据目录、日志、沙箱的用户目录都在其下）
	Strict  bool   // 要求的环境（非回环网卡）缺失记为 FAIL 而不是 SKIP

	HeartbeatWait time.Duration // 等 WatchEvents 心跳的时限；0 用默认值（服务端间隔 30 秒）
}

const (
	cmdTimeout      = 30 * time.Second // 启用 / 吊销要停启监听器，比查询慢
	daemonReadyWait = 30 * time.Second
	daemonStopWait  = 30 * time.Second
)

// freePort 返回 ip 上当前空闲的 TCP 端口（先监听再释放；远程配置不接受端口 0，所以只能这样选）。
func freePort(ip string) (int, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// nonLoopbackIPv4 从网卡地址里挑第一个可用于监听的非回环、非链路本地的 IPv4 地址。
func nonLoopbackIPv4(addrs []net.Addr) (string, bool) {
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		v4 := ipn.IP.To4() // 网卡地址常是 16 字节形式；To4 对非 IPv4 返回 nil
		if v4 == nil {
			continue
		}
		ip, ok := netip.AddrFromSlice(v4)
		if !ok || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		return ip.String(), true
	}
	return "", false
}

// enableLoopback 在空闲的回环端口上启用远程管理；端口在选出与启用之间被抢占时重试。
func enableLoopback(ctl control) (remoteStatus, error) {
	var lastErr error
	for range 3 {
		port, err := freePort("127.0.0.1")
		if err != nil {
			return remoteStatus{}, err
		}
		st, err := ctl.Enable(net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
		if err == nil {
			return st, nil
		}
		lastErr = err
	}
	return remoteStatus{}, lastErr
}

// runAccess 拉起真实 duohelm daemon，经本机 CLI 启用远程管理，依次运行访问控制类检查（第 1–4、6 项与第 5 项的 Cookie 部分）。
func runAccess(ctx context.Context, cfg config, rep *report) {
	home := filepath.Join(cfg.WorkDir, "home")
	dir := filepath.Join(cfg.WorkDir, "p10")
	for _, d := range append(sandboxDirs(home), dir) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			rep.add("setup.workdir", "创建工作目录", fail, err.Error())
			return
		}
	}
	childEnv := sandboxEnv(os.Environ(), home)
	d, dataDir, err := startDaemon(cfg.Bin, dir, childEnv)
	if err != nil {
		rep.add("setup.daemon-up", "拉起真实 duohelm daemon（沙箱数据目录与用户目录）并就绪", fail, err.Error())
		return
	}
	defer d.kill()
	cli := cliRunner(ctx, cfg.Bin, dataDir, childEnv, cmdTimeout)
	if err := d.waitReady(ctx, daemonReadyWait, func() bool {
		r := cli("status")
		return r.Err == nil && r.Code == 0
	}); err != nil {
		rep.add("setup.daemon-up", "拉起真实 duohelm daemon（沙箱数据目录与用户目录）并就绪", fail, err.Error())
		return
	}
	rep.add("setup.daemon-up", "拉起真实 duohelm daemon（沙箱数据目录与用户目录）并就绪", pass, "")
	ctl := cliControl{run: cli}

	runAccessChecks(cfg, rep, ctl)

	code, err := d.stop(daemonStopWait)
	switch {
	case errors.Is(err, errNoSigterm):
		rep.add("setup.daemon-stop", "SIGTERM 后 daemon 有序退出（退出码 0）", info, fmt.Sprintf("%s（%s）：有序停机没有在本平台验证", err, runtime.GOOS))
	case err != nil:
		rep.add("setup.daemon-stop", "SIGTERM 后 daemon 有序退出（退出码 0）", fail, err.Error())
	case code != 0:
		rep.add("setup.daemon-stop", "SIGTERM 后 daemon 有序退出（退出码 0）", fail, fmt.Sprintf("退出码 %d；日志：%s", code, d.logTail(400)))
	default:
		rep.add("setup.daemon-stop", "SIGTERM 后 daemon 有序退出（退出码 0）", pass, "")
	}
}

// runUnlock 运行第 9 项：在独立的数据目录上先以凭据式启动、再重启为锁定态启动，对比两条解锁路径。
func runUnlock(ctx context.Context, cfg config, rep *report) {
	home := filepath.Join(cfg.WorkDir, "home")
	dir := filepath.Join(cfg.WorkDir, "p10-unlock")
	if err := os.MkdirAll(home, 0o700); err != nil {
		rep.add("setup.unlock-workdir", "创建第二阶段工作目录", fail, err.Error())
		skipRest(rep, "创建工作目录失败，无法继续", unlockIDs...)
		return
	}
	for _, d := range sandboxDirs(home) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			rep.add("setup.unlock-workdir", "创建第二阶段工作目录", fail, err.Error())
			skipRest(rep, "创建工作目录失败，无法继续", unlockIDs...)
			return
		}
	}
	h, err := newDaemonHost(ctx, cfg.Bin, dir, sandboxEnv(os.Environ(), home))
	if err != nil {
		rep.add("setup.unlock-workdir", "创建第二阶段工作目录", fail, err.Error())
		skipRest(rep, "创建工作目录失败，无法继续", unlockIDs...)
		return
	}
	runUnlockChecks(cfg, rep, h, randToken(24))
}

// runAccessChecks 在已就绪的内核（ctl 是它的本机一侧）上运行全部访问控制检查；与进程拉起分开，便于对假内核做单测。
func runAccessChecks(cfg config, rep *report, ctl control) {
	const title = "默认关闭：没有启用前远程服务不监听"
	if st, err := ctl.RemoteStatus(); err != nil {
		rep.add("setup.default-off", title, fail, err.Error())
		return
	} else if st.Enabled || st.Running || st.ActualAddr != "" {
		rep.add("setup.default-off", title, fail, fmt.Sprintf("全新数据目录下 enabled=%v running=%v actual_addr=%q", st.Enabled, st.Running, st.ActualAddr))
		return
	}
	rep.add("setup.default-off", title, pass, "")

	st, err := enableLoopback(ctl)
	const enableTitle = "本机 duohelm remote enable 在回环端口上启用（自签 CA + HTTPS）并立即监听"
	switch {
	case err != nil:
		rep.add("setup.enable", enableTitle, fail, err.Error())
		return
	case !st.Running || st.ActualAddr == "" || st.TLSMode != "REMOTE_TLS_MODE_AUTO_CA" || st.NonLoopback || st.CACertPEM == "":
		rep.add("setup.enable", enableTitle, fail, fmt.Sprintf("状态不符：running=%v actual_addr=%q tls_mode=%s non_loopback=%v ca=%v",
			st.Running, st.ActualAddr, st.TLSMode, st.NonLoopback, st.CACertPEM != ""))
		return
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(st.CACertPEM)) {
		rep.add("setup.enable", enableTitle, fail, "导出的 CA 证书不是有效的 PEM")
		return
	}
	rep.add("setup.enable", enableTitle, pass, "")

	e := &env{rep: rep, ctl: ctl, addr: st.ActualAddr, pool: pool, heartbeatWait: cfg.HeartbeatWait}
	checkUnpaired(e)
	if p, err := e.pair("readonly", "p10-guards"); err != nil {
		rep.add("c2.control", "对照：已配对设备带正常浏览器请求头访问得到 200", fail, "配对失败："+err.Error())
	} else {
		checkGuards(e, p)
	}
	checkNoPlainSwitch(e)
	checkPairing(e)
	if p, err := e.pair("readonly", "p10-readonly"); err != nil {
		rep.add("c4.read", "readonly 可查状态、插件卡片、任务、审计与校验、急停状态", fail, "配对失败："+err.Error())
	} else {
		checkReadonly(e, p)
	}
	checkRevoke(e)
	checkNoConfigAPI(e)
	checkReauth(e)
	checkStream(e)
	checkNarrowLayout(e)

	runNonLoopback(cfg, e)
}

// runNonLoopback 把监听热切换到本机的非回环 IPv4 上，运行明文被拒与风险提示的检查。没有可用网卡时 SKIP（-strict 下 FAIL）。
func runNonLoopback(cfg config, e *env) {
	const id, title = "c2.nonloop-listen", "非回环监听：启用后自签 HTTPS 生效并带风险提示（回环之外的明文检查依赖它）"
	addrs, err := net.InterfaceAddrs()
	ip, ok := nonLoopbackIPv4(addrs)
	if !e.rep.need(id, title, err == nil && ok, fmt.Sprintf("本机没有可用于监听的非回环 IPv4 地址（%v）", err), cfg.Strict) {
		return
	}
	var st remoteStatus
	var lastErr error
	for range 3 {
		port, err := freePort(ip)
		if err != nil {
			e.rep.add(id, title, fail, fmt.Sprintf("无法在 %s 上监听：%v", ip, err))
			return
		}
		if st, lastErr = e.ctl.Enable(net.JoinHostPort(ip, fmt.Sprint(port))); lastErr == nil {
			break
		}
	}
	switch {
	case lastErr != nil:
		e.rep.add(id, title, fail, fmt.Sprintf("在 %s 上启用远程管理失败（已重试 3 次）：%v", ip, lastErr))
		return
	case !st.Running || !st.NonLoopback || st.TLSMode != "REMOTE_TLS_MODE_AUTO_CA" || len(st.Warnings) == 0:
		e.rep.add(id, title, fail, fmt.Sprintf("running=%v non_loopback=%v tls_mode=%s 风险提示 %d 条（期望运行中、非回环、自签 CA、至少 1 条提示）",
			st.Running, st.NonLoopback, st.TLSMode, len(st.Warnings)))
		return
	case !e.pool.AppendCertsFromPEM([]byte(st.CACertPEM)):
		e.rep.add(id, title, fail, "非回环监听的 CA 证书不是有效的 PEM")
		return
	}
	e.rep.add(id, title, pass, "")
	checkNonLoopback(e, st.ActualAddr)
	if err := e.ctl.Disable(); err != nil {
		e.rep.add("setup.disable", "本机 duohelm remote disable 关闭远程服务（清理）", info, err.Error())
	}
}
