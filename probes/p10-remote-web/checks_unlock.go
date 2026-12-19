package main

import (
	"crypto/x509"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// 本文件是探针 P10 的第 9 项（无桌面 Linux 重启后的密钥库解锁）与第 10 项里能自动判定的部分（窄屏布局的静态前提）。
//
// 第 9 项把“网页远程高危解锁”与“systemd-creds 自动解锁”放在同一台被测内核上实测对比：
//
//   - 凭据式启动（modeCredential）：`--secrets-backend file --secrets-passphrase-file <文件>`。这就是 systemd-creds 路径在运行期的形态——
//     unit 里的 LoadCredentialEncrypted= 在启动时由 systemd 解密，把口令放进只有服务用户可读的内存文件（$CREDENTIALS_DIRECTORY/<名字>，权限 0400），
//     daemon 读它即解锁。探针不能在没有 systemd 的容器里做加密 / 解密本身，所以只模拟它的运行期产物，并如实标注；
//   - 锁定态启动（modeDeferred）：`--secrets-backend file --secrets-deferred-unlock`，口令不在磁盘上，管理员经远程网页（admin + 二次验证）在内存中提交。
//
// 流程是真实的“重启”：先以凭据式启动（建立 secrets.enc、启用远程管理、配对设备），停掉进程，再用同一个数据目录以锁定态启动，
// 然后逐项核对：重启后远程服务与已配对设备自动恢复、锁定期间只读与急停可用、未带二次验证的解锁被拒、
// 错误口令保持锁定、确认码与 Passkey 两条路径解锁成功、解锁后密钥库真的可用、口令不落日志与审计。

// bootMode 是被测内核的启动方式。
type bootMode string

const (
	modeCredential bootMode = "credential" // --secrets-passphrase-file：启动即解锁（systemd-creds 路径的运行期形态）
	modeDeferred   bootMode = "deferred"   // --secrets-deferred-unlock：锁定态启动，稍后远程解锁
)

// host 是“能反复重启同一个内核”的环境：真实实现拉起 duohelm daemon 进程，单测用假内核。
type host interface {
	// Boot 以 mode 启动内核（同一个数据目录），返回本机一侧与启动到就绪的耗时。pass 是密钥库口令：凭据式启动时写进口令文件。
	Boot(mode bootMode, pass string) (control, time.Duration, error)
	// Stop 停掉当前内核。
	Stop() error
	// SecretsFileExists 报告数据目录里是否已有加密的密钥库文件 secrets.enc。
	SecretsFileExists() bool
	// Log 返回当前这次启动的 daemon 日志全文（泄露扫描用）。
	Log() string
	// BothFlags 以“同时给 --secrets-deferred-unlock 与 --secrets-passphrase-file”启动 daemon，返回退出码与输出。
	BothFlags() (code int, out string, err error)
	// MissingCredential 以指向不存在文件的 --secrets-passphrase-file 启动 daemon（凭据没有交付时的形态），返回退出码与输出。
	MissingCredential() (code int, out string, err error)
}

// unlockIDs 是第 9 项的全部检查 ID：前置失败时逐个登记为 SKIP，绝不无声缺席。
var unlockIDs = []string{
	"c9.credential-boot", "c9.reboot-restore", "c9.locked", "c9.unlock-denied", "c9.unlock-flow", "c9.recovered", "c9.no-leak", "c9.coexist",
}

func skipRest(rep *report, why string, ids ...string) {
	for _, id := range ids {
		if _, ok := rep.find(id); !ok {
			rep.add(id, "无桌面密钥库解锁（"+id+"）", skip, why)
		}
	}
}

// secretsSession 读取设备会话信息里的密钥库状态。
type secretsSession struct {
	Supported bool   `json:"supported"`
	Locked    bool   `json:"locked"`
	Backend   string `json:"backend"`
}

func (e *env) secretsOf(p *paired) (secretsSession, error) {
	rp, err := p.c.call(ownSvc+"GetSession", "", opts{})
	if err != nil {
		return secretsSession{}, err
	}
	if rp.Status != http.StatusOK {
		return secretsSession{}, fmt.Errorf("GetSession HTTP %d", rp.Status)
	}
	var s struct {
		Secrets secretsSession `json:"secrets"`
	}
	return s.Secrets, rp.decode(&s)
}

// unlockCall 以 token 为授权令牌、pass 为请求体（原始口令字节）调用远程解锁。
func unlockCall(p *paired, token, pass string) (reply, error) {
	o := opts{CT: octetType}
	if token != "" {
		o.Hdr = map[string]string{reauthTokenHeader: token}
	}
	return p.c.call(actUnlock, pass, o)
}

// bootEnv 在内核（重新）启动后等远程服务恢复，返回指向它的 env；用启动后导出的 CA 重建信任池。
func bootEnv(rep *report, ctl control, wantAddr string, wait time.Duration) (*env, remoteStatus, error) {
	deadline := time.Now().Add(wait)
	for {
		st, err := ctl.RemoteStatus()
		if err == nil && st.Enabled && st.Running && st.ActualAddr != "" {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM([]byte(st.CACertPEM)) {
				return nil, st, fmt.Errorf("重启后导出的 CA 证书不是有效的 PEM")
			}
			return &env{rep: rep, ctl: ctl, addr: st.ActualAddr, pool: pool}, st, nil
		}
		if time.Now().After(deadline) {
			return nil, st, fmt.Errorf("重启后 %s 内远程服务没有恢复监听（enabled=%v running=%v，%v）", wait, st.Enabled, st.Running, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runUnlockChecks 运行第 9 项。pass 是探针生成的密钥库口令（只在内存与口令文件里，不写进报告）。
func runUnlockChecks(cfg config, rep *report, h host, pass string) {
	defer func() { _ = h.Stop() }()
	wrong := randToken(18)
	var tA, tB time.Duration

	// ---- 凭据式启动：systemd-creds 路径的运行期形态 ----
	const credID, credTitle = "c9.credential-boot", "凭据式启动（--secrets-passphrase-file，systemd-creds 运行期形态）：无人值守启动即解锁，建立 secrets.enc，远程解锁入口不提供"
	ctlA, tA, err := h.Boot(modeCredential, pass)
	if err != nil {
		rep.add(credID, credTitle, fail, err.Error())
		skipRest(rep, "凭据式启动失败，无法继续", unlockIDs...)
		return
	}
	stA, err := enableLoopback(ctlA)
	if err != nil {
		rep.add(credID, credTitle, fail, "启用远程管理失败："+err.Error())
		skipRest(rep, "启用远程管理失败，无法继续", unlockIDs...)
		return
	}
	poolA := x509.NewCertPool()
	if !poolA.AppendCertsFromPEM([]byte(stA.CACertPEM)) {
		rep.add(credID, credTitle, fail, "导出的 CA 证书不是有效的 PEM")
		skipRest(rep, "无法信任远程端口的证书，无法继续", unlockIDs...)
		return
	}
	eA := &env{rep: rep, ctl: ctlA, addr: stA.ActualAddr, pool: poolA}
	adm, errAdm := eA.pair("admin", "p10-boot-admin")
	ro, errRo := eA.pair("readonly", "p10-boot-readonly")
	ops, errOps := eA.pair("ops", "p10-boot-ops")
	if errAdm != nil || errRo != nil || errOps != nil {
		rep.add(credID, credTitle, fail, fmt.Sprintf("配对设备失败：%v / %v / %v", errAdm, errRo, errOps))
		skipRest(rep, "配对设备失败，无法继续", unlockIDs...)
		return
	}
	{
		var f failures
		if !h.SecretsFileExists() {
			f.addf("启动后数据目录里没有 secrets.enc")
		}
		if unavailable, detail, err := ctlA.GatewayPairProbe(); err != nil || unavailable {
			f.addf("凭据式启动后密钥库应立即可用（网关配对预检 unavailable=%v，%v，%s）", unavailable, err, detail)
		}
		if s, err := eA.secretsOf(adm); err != nil || s.Supported || s.Locked {
			f.addf("凭据式启动时远程解锁入口应不提供且不处于锁定（supported=%v locked=%v，%v）", s.Supported, s.Locked, err)
		}
		rep.verdict(credID, credTitle, f.String())
	}
	if err := h.Stop(); err != nil {
		rep.add("setup.unlock-daemon-stop", "停掉凭据式启动的内核（模拟重启）", fail, err.Error())
		skipRest(rep, "停机失败，无法继续", unlockIDs...)
		return
	}

	// ---- 重启：同一个数据目录，锁定态启动 ----
	ctlB, tB, err := h.Boot(modeDeferred, pass)
	if err != nil {
		rep.add("c9.reboot-restore", "重启后远程服务与已配对设备自动恢复", fail, "锁定态启动失败："+err.Error())
		skipRest(rep, "锁定态启动失败，无法继续", unlockIDs...)
		return
	}
	eB, stB, err := bootEnv(rep, ctlB, stA.ActualAddr, 15*time.Second)
	{
		const id, title = "c9.reboot-restore", "重启后远程服务自动恢复（同一监听地址、同一自签 CA），已配对设备的 Cookie 仍有效，无需重新配对"
		var f failures
		if err != nil {
			f.addf("%v", err)
		} else {
			if stB.ActualAddr != stA.ActualAddr {
				f.addf("监听地址变了：%s → %s", stA.ActualAddr, stB.ActualAddr)
			}
			if stB.CACertPEM != stA.CACertPEM {
				f.addf("自签 CA 在重启后被重新生成（已信任它的浏览器 / 手机需要重新导入）")
			}
			rp, err := adm.c.call(kernelSvc+"GetStatus", "", opts{})
			f.status("重启后 admin 的旧 Cookie GetStatus", rp, err, http.StatusOK)
			rp, err = ro.c.call(kernelSvc+"GetStatus", "", opts{})
			f.status("重启后 readonly 的旧 Cookie GetStatus", rp, err, http.StatusOK)
		}
		rep.verdict(id, title, f.String())
		if err != nil {
			skipRest(rep, "重启后远程服务没有恢复，无法继续", unlockIDs...)
			return
		}
	}

	checkLocked(eB, ro)
	checkUnlockDenied(eB, ro, ops, adm)
	unlockDur := checkUnlockFlow(eB, adm, pass, wrong)
	checkRecovered(eB, ro, h, pass, wrong)
	if err := h.Stop(); err != nil {
		rep.add("setup.unlock-daemon-stop", "停掉锁定态启动的内核", fail, err.Error())
	}
	checkCoexist(rep, h)

	// ---- 实测数据与对比所需的环境事实：记录，不判定 ----
	rep.add("c9.measure", "实测耗时：凭据式启动就绪 / 锁定态启动就绪 / 远程解锁（口令校验含 Argon2id）", info,
		fmt.Sprintf("%s / %s / %s（锁定态启动之后还需要一位管理员经远程页面完成二次验证）", tA.Round(10*time.Millisecond), tB.Round(10*time.Millisecond), unlockDur.Round(10*time.Millisecond)))
	rep.add("c9.systemd-creds", "本机的 systemd-creds（加密凭据交付）", info, systemdCredsInfo())
}

// systemdCredsInfo 报告本机有没有 systemd-creds：探针不做加密 / 解密（容器里通常没有可用的 systemd 与 TPM / 主机密钥），只记录事实。
func systemdCredsInfo() string {
	path, err := exec.LookPath("systemd-creds")
	if err != nil {
		return "未找到 systemd-creds：凭据式启动只模拟了它的运行期产物（0400 的口令文件），没有实测加密 / 解密与 TPM2 绑定"
	}
	out, err := exec.Command(path, "--version").CombinedOutput()
	if err != nil {
		return "找到 " + path + " 但 --version 失败：" + err.Error()
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return "找到 " + path + "（" + first + "）；探针仍只模拟其运行期产物（0400 的口令文件），没有实测加密 / 解密与 TPM2 绑定"
}

// checkLocked：锁定期间只读与急停可用，且密钥库路径确实不可用。
func checkLocked(e *env, ro *paired) {
	const id, title = "c9.locked", "锁定态启动：会话信息报告 supported + locked；readonly 仍可查状态、插件、审计并一键急停；密钥库路径（网关配对）因密钥库不可用被拒"
	var f failures
	s, err := e.secretsOf(ro)
	if err != nil || !s.Supported || !s.Locked || s.Backend != "file" {
		f.addf("会话信息的密钥库状态应为 supported + locked + file：%+v（%v）", s, err)
	}
	for _, m := range []string{"GetStatus", "ListPlugins", "ListAudit", "GetHalt"} {
		rp, err := ro.c.call(kernelSvc+m, "", opts{})
		f.status("锁定期间 readonly "+m, rp, err, http.StatusOK)
	}
	rp, err := ro.c.call(kernelSvc+"Halt", `{"reason":"p10 locked halt"}`, opts{})
	f.status("锁定期间 readonly 急停", rp, err, http.StatusOK)
	if h, err := e.ctl.Halted(); err != nil || !h {
		f.addf("本机核对：锁定期间急停没有生效（halted=%v，%v）", h, err)
	}
	if err := e.ctl.Resume(); err != nil {
		f.addf("本机解除急停失败：%v", err)
	}
	if unavailable, detail, err := e.ctl.GatewayPairProbe(); err != nil || !unavailable {
		f.addf("锁定期间网关配对应因密钥库不可用被拒（unavailable=%v，%v，%s）", unavailable, err, detail)
	}
	e.rep.verdict(id, title, f.String())
}

// checkUnlockDenied：readonly / ops / 不带令牌的 admin 都解锁不了，且之后仍然锁定。
func checkUnlockDenied(e *env, ro, ops, adm *paired) {
	const id, title = "c9.unlock-denied", "未授权的解锁被拒：readonly 与 ops 403，admin 不带二次验证令牌 403 并提示需要二次验证，之后密钥库仍然锁定"
	var f failures
	rp, err := unlockCall(ro, "", "p10-guess")
	f.status("readonly 解锁", rp, err, http.StatusForbidden)
	rp, err = unlockCall(ops, "", "p10-guess")
	f.status("ops 解锁", rp, err, http.StatusForbidden)
	rp, err = unlockCall(adm, "", "p10-guess")
	f.reauthDenied("admin 不带令牌解锁", rp, err)
	rp, err = redeemCode(ops, actUnlock, "AAAAAAAA")
	f.status("ops 兑换解锁令牌", rp, err, http.StatusForbidden)
	if s, err := e.secretsOf(adm); err != nil || !s.Locked {
		f.addf("被拒的解锁之后密钥库应仍然锁定：%+v（%v）", s, err)
	}
	e.rep.verdict(id, title, f.String())
}

// checkUnlockFlow：错误口令保持锁定；确认码与 Passkey 两条路径各完成一次真实的二次验证；正确口令解锁；令牌单次有效。返回正确口令解锁的耗时。
func checkUnlockFlow(e *env, adm *paired, pass, wrong string) time.Duration {
	const id, title = "c9.unlock-flow", "远程高危解锁：确认码令牌 + 错误口令 → 400 bad_passphrase 且保持锁定；Passkey 令牌 + 正确口令 → 解锁；令牌单次有效；已解锁时再解锁 409"
	var f failures
	var took time.Duration
	host := localhostFor(adm)

	tok, err := e.codeToken(adm, actUnlock)
	if err != nil {
		e.rep.add(id, title, fail, "确认码路径取令牌失败："+err.Error())
		return 0
	}
	rp, err := unlockCall(adm, tok, wrong)
	if f.status("确认码令牌 + 错误口令", rp, err, http.StatusBadRequest) && rp.reason() != "bad_passphrase" {
		f.addf("错误口令的 reason = %q，期望 bad_passphrase", rp.reason())
	}
	if s, err := e.secretsOf(adm); err != nil || !s.Locked {
		f.addf("错误口令之后密钥库应保持锁定：%+v（%v）", s, err)
	}

	a, err := newSoftAuthenticator()
	if err == nil {
		err = e.registerPasskey(adm, host, a)
	}
	if err != nil {
		f.addf("登记 Passkey 失败：%v", err)
		e.rep.verdict(id, title, f.String())
		return 0
	}
	ptok, _, err := e.passkeyToken(adm, host, actUnlock, a, nil)
	if err != nil {
		f.addf("Passkey 路径取令牌失败：%v", err)
		e.rep.verdict(id, title, f.String())
		return 0
	}
	t0 := time.Now()
	rp, err = unlockCall(adm, ptok, pass)
	took = time.Since(t0)
	if f.status("Passkey 令牌 + 正确口令", rp, err, http.StatusOK) {
		var u struct {
			Locked *bool `json:"locked"`
		}
		if err := rp.decode(&u); err != nil || u.Locked == nil || *u.Locked {
			f.addf("解锁响应应为 locked=false：%s（%v）", tail(string(rp.Body), 80), err)
		}
	}
	if s, err := e.secretsOf(adm); err != nil || s.Locked || !s.Supported {
		f.addf("正确口令之后密钥库应已解锁：%+v（%v）", s, err)
	}
	rp, err = unlockCall(adm, ptok, pass)
	f.reauthDenied("重放已使用的令牌", rp, err)

	if ctok, err := e.codeToken(adm, actUnlock); err != nil {
		f.addf("已解锁后取令牌失败：%v", err)
	} else {
		rp, err = unlockCall(adm, ctok, pass)
		if f.status("已解锁时再次解锁", rp, err, http.StatusConflict) && rp.reason() != "already_unlocked" {
			f.addf("reason = %q，期望 already_unlocked", rp.reason())
		}
	}
	e.rep.verdict(id, title, f.String())
	return took
}

// checkRecovered：解锁之后密钥库真的可用，并且审计里有解锁记录。
func checkRecovered(e *env, ro *paired, h host, pass, wrong string) {
	const idR, titleR = "c9.recovered", "解锁后恢复可用：网关配对预检越过“密钥库不可用”（密钥库已可读写），审计里有 secrets.lock_state 与 remote.security 记录，急停仍可用"
	const idL, titleL = "c9.no-leak", "口令（含错误口令）不出现在 daemon 日志、审计与任何响应里"
	var f failures
	if unavailable, detail, err := e.ctl.GatewayPairProbe(); err != nil || unavailable {
		f.addf("解锁后网关配对预检应越过密钥库检查（unavailable=%v，%v，%s）", unavailable, err, detail)
	}
	rp, err := ro.c.call(kernelSvc+"ListAudit", `{"descending":true,"limit":500}`, opts{})
	audit := ""
	if f.status("ListAudit", rp, err, http.StatusOK) {
		audit = string(rp.Body)
		for _, want := range []string{"secrets.lock_state", "remote.security"} {
			if !strings.Contains(audit, want) {
				f.addf("审计里没有 %s 记录", want)
			}
		}
	}
	rp, err = ro.c.call(kernelSvc+"Halt", `{"reason":"p10 after unlock"}`, opts{})
	f.status("解锁后 readonly 急停", rp, err, http.StatusOK)
	if err := e.ctl.Resume(); err != nil {
		f.addf("本机解除急停失败：%v", err)
	}
	e.rep.verdict(idR, titleR, f.String())

	f = nil
	log := h.Log()
	for _, c := range []struct{ what, text string }{{"daemon 日志", log}, {"审计", audit}} {
		for _, secret := range []struct{ name, v string }{{"正确口令", pass}, {"错误口令", wrong}} {
			if strings.Contains(c.text, secret.v) {
				f.addf("%s里出现了%s", c.what, secret.name)
			}
		}
	}
	if audit == "" {
		f.addf("没有取到审计，无法核对审计里的泄露")
	}
	if log == "" {
		f.addf("daemon 日志为空，无法核对日志里的泄露")
	}
	e.rep.verdict(idL, titleL, f.String())
}

// checkCoexist：实测“二者并存”在进程层面的真实情形：两个开关互斥；凭据没有交付时 Fail-Closed，不会静默退回锁定态。
func checkCoexist(rep *report, h host) {
	const id, title = "c9.coexist", "二者不能在同一进程里并存：--secrets-deferred-unlock 与 --secrets-passphrase-file 同时给被拒；口令文件不存在时 daemon 拒绝启动（不静默退回锁定态）"
	var f failures
	code, out, err := h.BothFlags()
	switch {
	case err != nil:
		f.addf("两个开关同时给：%v", err)
	case code == 0:
		f.addf("两个开关同时给竟然启动成功（退出码 0）")
	case !strings.Contains(out, "不能同时使用"):
		f.addf("两个开关同时给的报错没有说明它们互斥：%s", tail(out, 160))
	}
	code, out, err = h.MissingCredential()
	switch {
	case err != nil:
		f.addf("口令文件不存在：%v", err)
	case code == 0:
		f.addf("口令文件不存在时 daemon 竟然启动成功（退出码 0），应当拒绝启动")
	case strings.TrimSpace(out) == "":
		f.addf("口令文件不存在时 daemon 退出了，却没有任何报错输出")
	}
	rep.verdict(id, title, f.String())
}

// ---- 第 10 项：窄屏布局的静态前提 ----

var maxWidthQuery = regexp.MustCompile(`@media\s*\(\s*max-width\s*:\s*(\d+)px\s*\)`)

// checkNarrowLayout 自动核对手机窄屏布局的前提：页面声明 viewport，样式表带窄屏断点（≤ 768px）。它不能替代真机视觉检查（见 README）。
func checkNarrowLayout(e *env) {
	const id, title = "c10.narrow-layout", "手机窄屏布局的静态前提：页面声明 width=device-width 的 viewport，样式表有窄屏断点（max-width ≤ 768px）；视觉检查见 README 的人工清单"
	var f failures
	anon := e.anon()
	rp, err := anon.get("/", opts{})
	if f.status("GET /", rp, err, http.StatusOK) {
		html := strings.ToLower(string(rp.Body))
		if !strings.Contains(html, `name="viewport"`) || !strings.Contains(html, "width=device-width") {
			f.addf("页面没有声明 width=device-width 的 viewport")
		}
	}
	rp, err = anon.get("/styles.css", opts{})
	if f.status("GET /styles.css", rp, err, http.StatusOK) {
		narrow := false
		for _, m := range maxWidthQuery.FindAllStringSubmatch(string(rp.Body), -1) {
			if w, err := strconv.Atoi(m[1]); err == nil && w >= 320 && w <= 768 {
				narrow = true
			}
		}
		if !narrow {
			f.addf("样式表里没有 320–768px 的 max-width 断点")
		}
	}
	e.rep.verdict(id, title, f.String())
	e.rep.add("c10.manual", "手机窄屏视觉检查与局域网 IP / Tailscale MagicDNS 真机复测（人工）", info, "探针不判定；按 README 的“手机窄屏检查项”与“真机复测步骤”人工完成，结果记入“实测结论”")
}
