package main

import (
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
)

// 本文件是探针 P10 的访问控制类检查（Issue #86 R4a-1：第 1–4、6 项与第 5 项的 Cookie 部分）。
// 每个检查函数只依赖 env：远程端口（HTTPS + 设备 Cookie）与本机一侧（control，真实实现是本机 CLI），
// 所以既能对真实 duohelm 运行，也能用单测里的假内核注入缺陷来证明每条判定会真实 FAIL。
//
// 防暴力限速提示：配对链接的失败兑换（令牌无效、已使用）按来源 IP 计数，5 次 / 5 分钟即锁定 15 分钟；成功兑换会清零计数。
// 所以本文件在每次连续失败之后都会跟一次成功配对，且任一时刻的连续失败不超过 3 次，探针自己不会把自己锁住。

// env 是一次探针运行的上下文。
type env struct {
	rep  *report
	ctl  control
	addr string // 被测的远程端口 host:port（回环）
	pool *x509.CertPool
}

func (e *env) anon() *webClient { return newWebClient(e.addr, e.pool) }

// paired 是一台已配对的设备：带 Cookie 的客户端与内核分配的设备 ID。
type paired struct {
	c    *webClient
	id   string
	role string
}

// sessionJSON 是远程专用接口 GetSession 的响应（只取探针用到的字段）。
type sessionJSON struct {
	Device struct {
		DeviceID string `json:"deviceId"`
		Role     string `json:"role"`
	} `json:"device"`
	ListenNonLoopback bool   `json:"listenNonLoopback"`
	RiskNotice        string `json:"riskNotice"`
}

// redeem 像浏览器一样兑换配对令牌：POST /pair/<token>（带同源 Origin），返回会话 Cookie 的值与原始响应。
func redeem(c *webClient, token string) (cookieValue string, rp reply, err error) {
	rp, err = c.do(pairPrefix+token, opts{})
	if err != nil {
		return "", rp, err
	}
	for _, ck := range rp.setCookies() {
		if ck.Name == cookieSecure {
			cookieValue = ck.Value
		}
	}
	return cookieValue, rp, nil
}

// pair 经本机 CLI 生成一次性配对链接，并按链接里的地址兑换，返回带 Cookie 的设备。
func (e *env) pair(role, name string) (*paired, error) {
	url, err := e.ctl.Pair(role, name)
	if err != nil {
		return nil, fmt.Errorf("生成配对链接: %w", err)
	}
	hostPort, token, err := tokenFromPairURL(url)
	if err != nil {
		return nil, err
	}
	c := newWebClient(hostPort, e.pool)
	val, rp, err := redeem(c, token)
	if err != nil {
		return nil, fmt.Errorf("兑换配对链接: %w", err)
	}
	if rp.Status != http.StatusSeeOther || val == "" {
		return nil, fmt.Errorf("兑换配对链接得到 HTTP %d（期望 303 并签发 Cookie）", rp.Status)
	}
	p := &paired{c: c.withCookie(val), role: role}
	rp, err = p.c.call(ownSvc+"GetSession", "", opts{})
	if err != nil || rp.Status != http.StatusOK {
		return nil, fmt.Errorf("新设备读取会话信息失败（HTTP %d，%v）", rp.Status, err)
	}
	var s sessionJSON
	if err := rp.decode(&s); err != nil || s.Device.DeviceID == "" {
		return nil, fmt.Errorf("会话信息不含设备 ID：%v", err)
	}
	p.id = s.Device.DeviceID
	return p, nil
}

func (e *env) session(p *paired) (sessionJSON, error) {
	var s sessionJSON
	rp, err := p.c.call(ownSvc+"GetSession", "", opts{})
	if err != nil {
		return s, err
	}
	if rp.Status != http.StatusOK {
		return s, fmt.Errorf("GetSession HTTP %d", rp.Status)
	}
	return s, rp.decode(&s)
}

// ---- 检查 1：未配对访问被拒 ----

func checkUnpaired(e *env) {
	anon := e.anon()
	var f failures
	type call struct {
		what, method, body string
		o                  opts
	}
	calls := []call{
		{"KernelService.GetStatus", kernelSvc + "GetStatus", "", opts{}},
		{"KernelService.ListPlugins", kernelSvc + "ListPlugins", "", opts{}},
		{"KernelService.GetHalt", kernelSvc + "GetHalt", "", opts{}},
		{"KernelService.Halt", kernelSvc + "Halt", `{"reason":"p10 unpaired"}`, opts{}},
		{"KernelService.StopPlugin", kernelSvc + "StopPlugin", `{"name":"` + stubPlugin + `"}`, opts{}},
		{"KernelService.WatchEvents（流式）", kernelSvc + "WatchEvents", string(streamBody()), opts{CT: connectStream}},
		{"GetSession", ownSvc + "GetSession", "", opts{}},
		{"RedeemConfirmCode", ownSvc + "RedeemConfirmCode", `{"action":"x","code":"AAAAAAAA"}`, opts{}},
		{"UnlockSecrets", ownSvc + "UnlockSecrets", "x", opts{CT: octetType}},
	}
	for _, c := range calls {
		rp, err := anon.call(c.method, c.body, c.o)
		if c.o.CT == connectStream {
			f.streamDenied("未配对 "+c.what, rp, err, http.StatusUnauthorized, "unauthenticated")
			continue
		}
		f.status("未配对 "+c.what, rp, err, http.StatusUnauthorized)
	}
	e.rep.verdict("c1.unpaired-401", "未配对访问 /api（KernelService 与远程专用接口）全部 401", f.String())

	f = nil
	for _, v := range []string{randToken(32), "not-a-session", ""} {
		forged := anon.withCookie(v)
		if v == "" { // 名字对、值为空
			forged.cookie = cookieSecure + "="
		}
		rp, err := forged.call(kernelSvc+"GetStatus", "", opts{})
		f.status(fmt.Sprintf("伪造会话 Cookie（长度 %d）", len(v)), rp, err, http.StatusUnauthorized)
		rp, err = anon.call(kernelSvc+"GetStatus", "", opts{Hdr: map[string]string{"Cookie": "duohelm_session=" + v}}) // 明文名 Cookie 在 HTTPS 下同样无效
		f.status("明文 Cookie 名 duohelm_session", rp, err, http.StatusUnauthorized)
	}
	e.rep.verdict("c1.forged-cookie", "伪造的、空的或名字不符的会话 Cookie 全部 401", f.String())

	f = nil
	for _, p := range []string{"/api", "/api/", "/API/", "//api" + kernelSvc + "GetStatus", apiPrefix + kernelSvc + "GetStatus", apiPrefix + ownSvc + "GetSession"} {
		rp, err := anon.get(p, opts{})
		f.status("GET "+p, rp, err, http.StatusUnauthorized, http.StatusForbidden)
	}
	e.rep.verdict("c1.get-api", "未配对对 /api 发 GET（含大小写、双斜杠变体）被拒（401 / 403）", f.String())

	f = nil
	rp, err := anon.get("/", opts{})
	if f.status("GET /", rp, err, http.StatusOK) {
		if ct := rp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			f.addf("GET / 的 Content-Type = %q，期望 text/html", ct)
		}
		if len(rp.setCookies()) > 0 {
			f.addf("GET / 不应签发 Cookie")
		}
	}
	e.rep.verdict("c1.static-public", "静态前端可匿名加载（配对失效提示页由前端渲染），且不签发 Cookie", f.String())
}

// ---- 检查 2：Host / noFramedAPI / Origin ----

func checkGuards(e *env, p *paired) {
	const getStatus = kernelSvc + "GetStatus"
	rp, err := p.c.call(getStatus, "", opts{})
	if err != nil || rp.Status != http.StatusOK {
		e.rep.add("c2.control", "对照：已配对设备带正常浏览器请求头访问 GetStatus 得到 200", fail,
			fmt.Sprintf("HTTP %d（%v）——对照不成立，下面的 403 无法归因于防线", rp.Status, err))
		return
	}
	_, port, _ := net.SplitHostPort(p.c.addr)

	// Host：DNS 重绑定。每个非法 Host 都带着有效 Cookie 与匹配的 Origin，所以只有 Host 校验能拒绝它。
	var f failures
	for _, h := range []string{"evil.example", "evil.example:" + port, "127.0.0.1.evil.example", "localhost.evil.example", "192.0.2.1:" + port, "0.0.0.0:" + port} {
		rp, err := p.c.call(getStatus, "", opts{Host: h})
		f.status("Host "+h+" POST /api", rp, err, http.StatusForbidden)
		f.noCORS("Host "+h, rp)
		rp, err = p.c.get("/", opts{Host: h})
		f.status("Host "+h+" GET /", rp, err, http.StatusForbidden)
	}
	rp, err = p.c.call(getStatus, "", opts{Host: "localhost:" + port})
	f.status("对照 Host localhost:"+port+"（回环名恒允许）", rp, err, http.StatusOK)
	e.rep.verdict("c2.host", "非法 Host（DNS 重绑定）403，回环 Host 放行", f.String())

	// Cookie 名：有效的会话值只在 __Host- 名下有效；改挂到明文名 duohelm_session（回环明文才用）下，HTTPS 端口必须不认。
	f = nil
	if _, val, ok := strings.Cut(p.c.cookie, "="); !ok || val == "" {
		f.addf("对照失败：探针没有取到已配对设备的会话值")
	} else {
		rp, err := p.c.call(getStatus, "", opts{NoCookie: true, Hdr: map[string]string{"Cookie": "duohelm_session=" + val}})
		f.status("有效会话值挂在明文 Cookie 名 duohelm_session 下", rp, err, http.StatusUnauthorized)
	}
	e.rep.verdict("c2.cookie-name", "HTTPS 端口只认 __Host- 前缀的会话 Cookie 名（有效值挂在明文名下 401）", f.String())

	// 其余防线共用一个驱动：每个请求都带有效 Cookie；Hdr 里空串表示删掉该默认头。
	type attack struct {
		what string
		hdr  map[string]string
	}
	run := func(id, title string, attacks []attack) {
		var f failures
		for _, a := range attacks {
			rp, err := p.c.call(getStatus, "", opts{Hdr: a.hdr})
			f.status(a.what, rp, err, http.StatusForbidden)
			f.noCORS(a.what, rp)
		}
		e.rep.verdict(id, title, f.String())
	}
	run("c2.origin-null", "Origin: null（沙箱 iframe）403", []attack{
		{"Origin: null", map[string]string{"Origin": "null"}},
		{"Origin: Null", map[string]string{"Origin": "Null"}},
		{"Origin: null 且 Sec-Fetch-Site: same-origin", map[string]string{"Origin": "null", "Sec-Fetch-Site": "same-origin"}},
	})
	run("c2.fetch-dest", "Sec-Fetch-Dest 为 iframe / frame / embed / object 403", []attack{
		{"Sec-Fetch-Dest: iframe", map[string]string{"Sec-Fetch-Dest": "iframe"}},
		{"Sec-Fetch-Dest: frame", map[string]string{"Sec-Fetch-Dest": "frame"}},
		{"Sec-Fetch-Dest: embed", map[string]string{"Sec-Fetch-Dest": "embed"}},
		{"Sec-Fetch-Dest: object", map[string]string{"Sec-Fetch-Dest": "object"}},
	})
	run("c2.cross-site", "Sec-Fetch-Site: cross-site 403", []attack{
		{"cross-site（Origin 与服务源相同）", map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"cross-site 且没有 Origin", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": ""}},
	})
	run("c2.origin", "跨站 Origin、降级为 http 的 Origin、缺失 Origin 的写请求 403", []attack{
		{"Origin: https://evil.example", map[string]string{"Origin": "https://evil.example"}},
		{"Origin: http://" + p.c.addr + "（scheme 不符）", map[string]string{"Origin": "http://" + p.c.addr}},
		{"Origin: https://" + p.c.addr + ".evil.example", map[string]string{"Origin": "https://" + p.c.addr + ".evil.example"}},
		{"没有 Origin 也没有 Sec-Fetch-Site", map[string]string{"Origin": "", "Sec-Fetch-Site": ""}},
		{"没有 Origin 且 Sec-Fetch-Site: same-site", map[string]string{"Origin": "", "Sec-Fetch-Site": "same-site"}},
	})

	f = nil
	for _, m := range []string{http.MethodOptions, http.MethodGet, http.MethodPut, http.MethodDelete} {
		rp, err := p.c.do(apiPrefix+getStatus, opts{Method: m, Hdr: map[string]string{
			"Origin": "https://evil.example", "Access-Control-Request-Method": "POST",
		}})
		f.status(m+" /api（含 CORS 预检）", rp, err, http.StatusForbidden)
		f.noCORS(m+" /api", rp)
	}
	e.rep.verdict("c2.preflight", "/api 只收 POST：OPTIONS 预检与 GET / PUT / DELETE 一律 403 且不带 CORS 头", f.String())
}

// flagDeny 匹配“放宽传输安全”意味的参数名：CLI 的 remote enable 不得有任何这类开关。
var flagDeny = regexp.MustCompile(`(?i)plain|insecure|no-?tls|disable-?tls|skip-?tls|http|clear|cleartext|unencrypted`)

var flagLine = regexp.MustCompile(`(?m)^\s+(?:-\w, )?--([a-z0-9][a-z0-9-]*)`)

// checkNoPlainSwitch 核对 CLI 没有“允许明文 HTTP”的开关：帮助里没有可疑参数名，实际传入这类参数被拒（退出码非 0）且状态不变。
func checkNoPlainSwitch(e *env) {
	var f failures
	help, err := e.ctl.EnableHelp()
	if err != nil {
		e.rep.add("c2.no-plain-switch", "CLI 没有“允许明文 HTTP”的开关", fail, "读取 remote enable --help 失败："+err.Error())
		return
	}
	flags := flagLine.FindAllStringSubmatch(help, -1)
	if len(flags) == 0 {
		f.addf("帮助里解析不到任何参数（--addr 都没有），无法核对")
	}
	for _, m := range flags {
		if flagDeny.MatchString(m[1]) {
			f.addf("remote enable 有可疑参数 --%s", m[1])
		}
	}
	before, err := e.ctl.RemoteStatus()
	if err != nil {
		f.addf("读取状态失败：%v", err)
	}
	for _, fl := range []string{"--no-tls", "--insecure", "--plain-http", "--allow-http", "--disable-tls"} {
		code, out, err := e.ctl.EnableRaw("--addr", e.addr, fl)
		switch {
		case err != nil:
			f.addf("执行 remote enable %s 失败：%v", fl, err)
		case code == 0:
			f.addf("remote enable %s 被接受（退出码 0），输出：%s", fl, tail(out, 120))
		}
	}
	if after, err := e.ctl.RemoteStatus(); err != nil || after.TLSMode != before.TLSMode || after.ActualAddr != before.ActualAddr || !after.Running {
		f.addf("被拒的明文参数不应改变远程状态：之前 %+v，之后 %+v（%v）", before.ActualAddr, after.ActualAddr, err)
	}
	e.rep.verdict("c2.no-plain-switch", "CLI 的 remote enable 没有“允许明文 HTTP”的参数（帮助里没有，传入被拒）", f.String())
}

// ---- 检查 3：一次性配对链接 ----

func checkPairing(e *env) {
	url, err := e.ctl.Pair("readonly", "p10-once")
	if err != nil {
		e.rep.add("c3.preview-no-consume", "配对链接 GET 只渲染确认页、不消费令牌", fail, "生成配对链接失败："+err.Error())
		e.rep.add("c3.redeem-cookie", "POST 兑换签发 Cookie（HttpOnly、Secure、SameSite=Strict、__Host- 前缀）", skip, "没有配对链接")
		e.rep.add("c3.reuse-rejected", "兑换后链接立即作废（重用 404），原 Cookie 不受影响", skip, "没有配对链接")
		return
	}
	hostPort, token, err := tokenFromPairURL(url)
	if err != nil {
		e.rep.add("c3.preview-no-consume", "配对链接 GET 只渲染确认页、不消费令牌", fail, err.Error())
		return
	}
	c := newWebClient(hostPort, e.pool)
	path := pairPrefix + token

	// 链接预览（聊天软件会自动 GET）与被防线拦下的 POST 都不得消费令牌。
	var f failures
	for i := 1; i <= 3; i++ {
		rp, err := c.get(path, opts{})
		if f.status(fmt.Sprintf("第 %d 次 GET 确认页", i), rp, err, http.StatusOK) {
			if strings.Contains(string(rp.Body), token) {
				f.addf("确认页正文含有配对令牌")
			}
			if len(rp.setCookies()) > 0 {
				f.addf("GET 确认页不应签发 Cookie")
			}
		}
	}
	rp, err := c.do(path, opts{Hdr: map[string]string{"Origin": "", "Sec-Fetch-Site": ""}})
	f.status("没有 Origin 的 POST 兑换（CSRF）", rp, err, http.StatusForbidden)
	rp, err = c.do(path, opts{Hdr: map[string]string{"Origin": "https://evil.example"}})
	f.status("跨站 Origin 的 POST 兑换（CSRF）", rp, err, http.StatusForbidden)
	e.rep.verdict("c3.preview-no-consume", "配对链接 GET 任意次、被防线拦下的 POST 都不消费令牌（防链接预览误消费与 CSRF）", f.String())

	// 兑换：303 到 /，签发会话 Cookie，属性齐全。
	f = nil
	val, rp, err := redeem(c, token)
	var dev *webClient
	if f.status("POST 兑换", rp, err, http.StatusSeeOther) {
		if loc := rp.Header.Get("Location"); loc != "/" {
			f.addf("兑换后 Location = %q，期望 /", loc)
		}
		var ck *http.Cookie
		for _, x := range rp.setCookies() {
			if x.Name == cookieSecure {
				ck = x
			}
		}
		if ck == nil {
			f.addf("没有签发 %s", cookieSecure)
		} else {
			f.cookieAttrs(ck)
		}
		dev = c.withCookie(val)
		if r2, err := dev.call(kernelSvc+"GetStatus", "", opts{}); err != nil || r2.Status != http.StatusOK {
			f.addf("新 Cookie 访问 GetStatus 得到 HTTP %d（%v），期望 200", r2.Status, err)
		}
	}
	e.rep.verdict("c3.redeem-cookie", "POST 兑换签发 Cookie（HttpOnly、Secure、SameSite=Strict、Path=/、无 Domain、__Host- 前缀）", f.String())

	// 重用：POST 与 GET 都 404 且不再签发 Cookie；随机令牌同样 404；原 Cookie 仍然有效。
	if dev == nil {
		e.rep.add("c3.reuse-rejected", "兑换后链接立即作废（重用 404），原 Cookie 不受影响", skip, "兑换没有成功")
		return
	}
	f = nil
	rp, err = c.do(path, opts{})
	f.status("重用链接 POST", rp, err, http.StatusNotFound)
	if len(rp.setCookies()) > 0 {
		f.addf("重用链接不应再签发 Cookie")
	}
	rp, err = c.get(path, opts{})
	f.status("重用链接 GET", rp, err, http.StatusNotFound)
	rp, err = c.get(pairPrefix+randToken(32), opts{})
	f.status("随机令牌 GET", rp, err, http.StatusNotFound)
	if r2, err := dev.call(kernelSvc+"GetStatus", "", opts{}); err != nil || r2.Status != http.StatusOK {
		f.addf("链接被重用后，原 Cookie 访问得到 HTTP %d（%v），期望仍为 200", r2.Status, err)
	}
	e.rep.verdict("c3.reuse-rejected", "兑换后链接立即作废（重用 404、不再签发 Cookie），原 Cookie 不受影响", f.String())
}

// cookieAttrs 核对会话 Cookie 的安全属性。
func (f *failures) cookieAttrs(ck *http.Cookie) {
	if !ck.HttpOnly {
		f.addf("Cookie 缺少 HttpOnly")
	}
	if !ck.Secure {
		f.addf("Cookie 缺少 Secure")
	}
	if ck.SameSite != http.SameSiteStrictMode {
		f.addf("Cookie 的 SameSite = %v，期望 Strict", ck.SameSite)
	}
	if ck.Path != "/" {
		f.addf("Cookie 的 Path = %q，期望 /", ck.Path)
	}
	if ck.Domain != "" {
		f.addf("Cookie 带有 Domain=%q（__Host- 前缀要求不带 Domain）", ck.Domain)
	}
	if len(ck.Value) < 43 { // 32 字节随机数的 base64url
		f.addf("Cookie 值只有 %d 个字符，少于 32 字节随机数的编码长度", len(ck.Value))
	}
}

// ---- 检查 4：readonly 的可见与可做 ----

func checkReadonly(e *env, p *paired) {
	// 只读查询与卡片。
	var f failures
	var plugins reply
	pluginsOK := false
	for _, m := range []string{"GetStatus", "ListPlugins", "ListTasks", "ListAudit", "VerifyAudit", "GetHalt"} {
		rp, err := p.c.call(kernelSvc+m, "", opts{})
		ok := f.status("readonly "+m, rp, err, http.StatusOK)
		if m == "ListPlugins" {
			plugins, pluginsOK = rp, ok // 复用这次已经校验过状态码的响应；失败时上面已记入不符
		}
	}
	if rp := plugins; pluginsOK {
		var lp struct {
			Plugins []struct {
				Name string `json:"name"`
			} `json:"plugins"`
		}
		found := false
		if err := rp.decode(&lp); err != nil {
			f.addf("ListPlugins 响应不是合法 JSON：%v", err)
		}
		for _, pl := range lp.Plugins {
			found = found || pl.Name == stubPlugin
		}
		if !found {
			f.addf("ListPlugins 里没有占位插件 %s（卡片墙数据缺失）", stubPlugin)
		}
	}
	e.rep.verdict("c4.read", "readonly 可查状态、插件卡片、任务、审计与校验、急停状态", f.String())

	// 急停：对所有角色开放，且在内核里真实生效（经本机控制 API 独立核对）。
	f = nil
	rp, err := p.c.call(kernelSvc+"Halt", `{"reason":"p10 readonly halt"}`, opts{})
	if f.status("readonly Halt", rp, err, http.StatusOK) {
		var h struct {
			Halt struct {
				Halted bool `json:"halted"`
			} `json:"halt"`
		}
		if err := rp.decode(&h); err != nil || !h.Halt.Halted {
			f.addf("Halt 响应里 halted != true（%v）", err)
		}
	}
	if halted, err := e.ctl.Halted(); err != nil || !halted {
		f.addf("本机核对：内核没有进入急停（halted=%v，%v）", halted, err)
	}
	rp, err = p.c.call(kernelSvc+"GetHalt", "", opts{})
	if f.status("急停后 readonly GetHalt", rp, err, http.StatusOK) && !strings.Contains(string(rp.Body), `"halted":true`) {
		f.addf("急停后 GetHalt 没有报告 halted=true")
	}
	e.rep.verdict("c4.halt", "readonly 可一键急停，内核真实进入急停（本机控制 API 独立核对）", f.String())

	// 写操作全部被拒（403 + permission_denied），且内核状态没有被改动。
	f = nil
	before, perr := e.ctl.Plugins()
	if perr != nil {
		f.addf("读取插件状态失败：%v", perr)
	}
	body := `{"name":"` + stubPlugin + `"}`
	type denied struct{ what, method, body, ct string }
	for _, d := range []denied{
		{"StartPlugin", kernelSvc + "StartPlugin", body, ""},
		{"StopPlugin", kernelSvc + "StopPlugin", body, ""},
		{"PausePlugin", kernelSvc + "PausePlugin", body, ""},
		{"Resume（解除急停）", kernelSvc + "Resume", `{"reason":"p10 readonly resume"}`, ""},
		{"UnlockSecrets（解锁密钥库）", ownSvc + "UnlockSecrets", "x", octetType},
	} {
		rp, err := p.c.call(d.method, d.body, opts{CT: d.ct})
		if f.status("readonly "+d.what, rp, err, http.StatusForbidden) && !strings.HasPrefix(d.method, ownSvc) {
			if code := rp.connectCode(); code != "permission_denied" {
				f.addf("readonly %s 的错误码 = %q，期望 permission_denied", d.what, code)
			}
		}
	}
	if halted, err := e.ctl.Halted(); err != nil || !halted {
		f.addf("被拒的 Resume 之后内核不应解除急停（halted=%v，%v）", halted, err)
	}
	after, aerr := e.ctl.Plugins()
	switch {
	case aerr != nil:
		f.addf("读取插件状态失败：%v", aerr)
	case perr == nil && fmt.Sprint(before) != fmt.Sprint(after):
		f.addf("被拒的启停之后插件状态变了：之前 %v，之后 %v", before, after)
	}
	e.rep.verdict("c4.denied", "readonly 的 StartPlugin / StopPlugin / PausePlugin / Resume / 解锁密钥库全部 403（permission_denied），内核状态不变", f.String())

	if err := e.ctl.Resume(); err != nil {
		e.rep.add("c4.cleanup", "本机解除急停（清理）", info, "解除失败："+err.Error())
	}
}

// ---- 检查 5：设备吊销（Cookie 部分） ----

func checkRevoke(e *env) {
	const title = "吊销设备后它的 Cookie 立即失效（401），其他设备不受影响，设备列表如实反映"
	a, errA := e.pair("readonly", "p10-revoke")
	b, errB := e.pair("readonly", "p10-keep")
	if errA != nil || errB != nil {
		e.rep.add("c5.revoke-cookie", title, fail, fmt.Sprintf("配对两台设备失败：%v / %v", errA, errB))
		return
	}
	var f failures
	for _, p := range []*paired{a, b} {
		rp, err := p.c.call(kernelSvc+"GetStatus", "", opts{})
		f.status("吊销前 GetStatus", rp, err, http.StatusOK)
	}
	devs, err := e.ctl.Devices(false)
	if err != nil {
		f.addf("列出设备失败：%v", err)
	}
	if !hasDevice(devs, a.id, false) || !hasDevice(devs, b.id, false) {
		f.addf("吊销前设备列表里缺少刚配对的设备")
	}
	if err := e.ctl.Revoke(a.id); err != nil {
		e.rep.add("c5.revoke-cookie", title, fail, "吊销失败："+err.Error())
		return
	}
	for _, c := range []struct{ what, method string }{
		{"GetStatus", kernelSvc + "GetStatus"}, {"GetSession", ownSvc + "GetSession"}, {"Halt", kernelSvc + "Halt"},
	} {
		rp, err := a.c.call(c.method, "", opts{})
		f.status("吊销后原 Cookie "+c.what, rp, err, http.StatusUnauthorized)
	}
	rp, err := b.c.call(kernelSvc+"GetStatus", "", opts{})
	f.status("吊销 A 后设备 B", rp, err, http.StatusOK)
	if devs, err = e.ctl.Devices(false); err != nil || hasDevice(devs, a.id, false) || !hasDevice(devs, b.id, false) {
		f.addf("吊销后默认设备列表应不含 A、仍含 B（%v）", err)
	}
	if devs, err = e.ctl.Devices(true); err != nil || !hasDevice(devs, a.id, true) {
		f.addf("--all 设备列表应含已吊销的 A 并带吊销时刻（%v）", err)
	}
	e.rep.verdict("c5.revoke-cookie", title, f.String())
	e.rep.add("c5.passkey", "设备吊销后已绑定的 Passkey 立即失效", skip, "Passkey 部分需要探针内的软件 WebAuthn 认证器，属于后续子任务 R4a-2")
}

// hasDevice 报告列表里是否有指定设备，且其吊销状态符合 revoked。
func hasDevice(devs []device, id string, revoked bool) bool {
	for _, d := range devs {
		if d.DeviceID == id {
			return d.revoked() == revoked
		}
	}
	return false
}

// ---- 检查 6：远程端口没有任何改配置接口 ----

func checkNoConfigAPI(e *env) {
	adm, err := e.pair("admin", "p10-admin")
	if err != nil {
		e.rep.add("c6.remote-admin-absent", "远程端口调不了 RemoteAdminService 与任何开关 / 改地址 / 改角色接口", fail, "配对 admin 设备失败："+err.Error())
		e.rep.add("c6.config-unchanged", "尝试之后远程配置与设备角色不变", skip, "没有 admin 设备")
		return
	}
	snap := func() (remoteStatus, []device, error) {
		st, err := e.ctl.RemoteStatus()
		if err != nil {
			return st, nil, err
		}
		d, err := e.ctl.Devices(true)
		return st, d, err
	}
	stBefore, devBefore, err := snap()
	if err != nil {
		e.rep.add("c6.remote-admin-absent", "远程端口调不了 RemoteAdminService 与任何开关 / 改地址 / 改角色接口", fail, "读取本机状态失败："+err.Error())
		return
	}

	var f failures
	rp, err := adm.c.call(kernelSvc+"GetStatus", "", opts{})
	f.status("对照：admin 访问 KernelService.GetStatus", rp, err, http.StatusOK)

	bodies := map[string]string{
		"Enable":            `{"listenAddr":"0.0.0.0:9","allowedHosts":["evil.example"]}`,
		"Disable":           `{}`,
		"GetRemoteStatus":   `{}`,
		"CreatePairing":     `{"name":"evil","role":"REMOTE_ROLE_ADMIN"}`,
		"ListDevices":       `{"includeRevoked":true}`,
		"RevokeDevice":      `{"deviceId":"` + adm.id + `"}`,
		"CreateConfirmCode": `{}`,
	}
	for m, b := range bodies {
		// 在 /api 下（远程端口唯一的 API 入口）：不属于 KernelService，也不是远程专用接口，必须 404（或 403），绝不能执行。
		rp, err := adm.c.call(remoteAdmin+m, b, opts{})
		f.status("admin POST /api"+remoteAdmin+m, rp, err, http.StatusNotFound, http.StatusForbidden)
		// 不带 /api 前缀：落到静态文件处理器，只收 GET / HEAD。
		rp, err = adm.c.do(remoteAdmin+m, opts{Body: []byte(b)})
		f.status("admin POST "+remoteAdmin+m, rp, err, http.StatusNotFound, http.StatusForbidden, http.StatusMethodNotAllowed)
	}
	for _, m := range []string{"Enable", "Disable", "SetRole", "SetListenAddr", "CreatePairing", "ListDevices", "RevokeDevice", "SetDeviceRole", "SetSettings"} {
		rp, err := adm.c.call(ownSvc+m, `{"listenAddr":"0.0.0.0:9","role":"admin"}`, opts{})
		f.status("admin POST /api"+ownSvc+m, rp, err, http.StatusNotFound, http.StatusForbidden)
		rp, err = adm.c.do("/remote/"+strings.ToLower(m), opts{Body: []byte(`{}`)})
		f.status("admin POST /remote/"+strings.ToLower(m), rp, err, http.StatusNotFound, http.StatusForbidden, http.StatusMethodNotAllowed)
	}
	e.rep.verdict("c6.remote-admin-absent", "远程端口（即使是 admin）调不了 RemoteAdminService 与任何开关 / 改地址 / 改角色接口（404 / 403）", f.String())

	f = nil
	stAfter, devAfter, err := snap()
	if err != nil {
		f.addf("读取本机状态失败：%v", err)
	} else {
		if fmt.Sprint(stBefore.Enabled, stBefore.Running, stBefore.ListenAddr, stBefore.ActualAddr, stBefore.TLSMode, stBefore.AllowedHosts, stBefore.DeviceCount) !=
			fmt.Sprint(stAfter.Enabled, stAfter.Running, stAfter.ListenAddr, stAfter.ActualAddr, stAfter.TLSMode, stAfter.AllowedHosts, stAfter.DeviceCount) {
			f.addf("远程配置变了：之前 %+v，之后 %+v", stBefore, stAfter)
		}
		if fmt.Sprint(devBefore) != fmt.Sprint(devAfter) {
			f.addf("设备记录（含角色与吊销状态）变了：之前 %v，之后 %v", devBefore, devAfter)
		}
	}
	e.rep.verdict("c6.config-unchanged", "尝试之后远程配置、设备角色与吊销状态保持不变（本机核对）", f.String())
}

// ---- 非回环监听：明文被拒、HTTPS 可用、风险提示 ----

// plainRejected 判定对 TLS 端口发明文 HTTP 的结果：连接被拒 / 被关闭，或收到非 2xx / 3xx 的错误响应都算被拒；
// 响应不得带 Set-Cookie，也不得返回前端页面。返回不符之处与可读的观察结果。
func plainRejected(rp reply, err error) (problem, observed string) {
	if err != nil {
		return "", "连接被拒绝或关闭"
	}
	observed = fmt.Sprintf("HTTP %d", rp.Status)
	switch {
	case rp.Status >= 200 && rp.Status < 400:
		return fmt.Sprintf("明文请求得到 HTTP %d", rp.Status), observed
	case len(rp.setCookies()) > 0:
		return "明文响应带有 Set-Cookie", observed
	case strings.Contains(strings.ToLower(string(rp.Body)), "<html"):
		return "明文响应返回了页面内容", observed
	}
	return "", observed
}

// checkNonLoopback 在非回环监听地址 addr（已由 control.Enable 启用，pool 已含其 CA）上核对：明文 HTTP 被拒且不消费配对令牌、
// HTTPS 配对与访问可用、非法 Host 403、会话信息带风险提示。
func checkNonLoopback(e *env, addr string) {
	url, err := e.ctl.Pair("readonly", "p10-nonloop")
	if err != nil {
		e.rep.add("c2.plaintext", "非回环监听拒绝明文 HTTP（含明文兑换配对令牌），且不留 Cookie", fail, "生成配对链接失败："+err.Error())
		return
	}
	hostPort, token, err := tokenFromPairURL(url)
	if err != nil || hostPort != addr {
		e.rep.add("c2.plaintext", "非回环监听拒绝明文 HTTP（含明文兑换配对令牌），且不留 Cookie", fail, fmt.Sprintf("配对链接的地址 %q 不是监听地址 %q（%v）", hostPort, addr, err))
		return
	}

	var f failures
	var seen []string
	origin := map[string]string{"Origin": "http://" + addr, "Content-Type": jsonType}
	for _, c := range []struct{ what, method, path string }{
		{"GET /", http.MethodGet, "/"},
		{"POST /pair/<令牌>", http.MethodPost, pairPrefix + token},
		{"POST /api GetStatus", http.MethodPost, apiPrefix + kernelSvc + "GetStatus"},
	} {
		rp, err := plainHTTP(addr, c.method, c.path, origin, []byte("{}"))
		problem, observed := plainRejected(rp, err)
		if problem != "" {
			f.addf("明文 %s：%s", c.what, problem)
		}
		seen = append(seen, c.what+" → "+observed)
	}
	if len(f) == 0 {
		e.rep.add("c2.plaintext", "非回环监听拒绝明文 HTTP（含明文兑换配对令牌），且不留 Cookie", pass, strings.Join(seen, "；"))
	} else {
		e.rep.add("c2.plaintext", "非回环监听拒绝明文 HTTP（含明文兑换配对令牌），且不留 Cookie", fail, f.String())
	}

	// 明文兑换被拒，所以令牌必须还没被消费：HTTPS 上它仍能兑换（同时证明自签服务端证书对该 IP 有效）。
	c := newWebClient(addr, e.pool)
	f = nil
	rp, err := c.get(pairPrefix+token, opts{})
	f.status("明文尝试之后 HTTPS GET 确认页", rp, err, http.StatusOK)
	val, rp, err := redeem(c, token)
	f.status("明文尝试之后 HTTPS 兑换", rp, err, http.StatusSeeOther)
	if val == "" {
		f.addf("HTTPS 兑换没有签发 %s（303 也不算兑换成功）", cookieSecure)
	}
	e.rep.verdict("c2.plaintext-no-consume", "明文兑换被拒后令牌未被消费，HTTPS 兑换成功（自签证书对监听 IP 有效）", f.String())
	if val == "" {
		// 没有会话就无法继续：后两项必须显式登记为 SKIP，不得因提前返回而无声缺席。
		const why = "HTTPS 兑换没有签发会话 Cookie，无法继续（见 c2.plaintext-no-consume）"
		e.rep.add("c2.nonloop-guards", "非回环监听上 HTTPS 访问可用，非法 Host 与 Origin: null 仍 403，带 HSTS", skip, why)
		e.rep.add("c2.nonloop-risk", "非回环监听时会话信息带 listenNonLoopback 与风险提示（前端据此显示常驻横幅）", skip, why)
		return
	}
	dev := c.withCookie(val)

	f = nil
	rp, err = dev.call(kernelSvc+"GetStatus", "", opts{})
	f.status("HTTPS GetStatus", rp, err, http.StatusOK)
	rp, err = dev.call(kernelSvc+"GetStatus", "", opts{Host: "evil.example"})
	f.status("非回环监听上的非法 Host", rp, err, http.StatusForbidden)
	rp, err = dev.call(kernelSvc+"GetStatus", "", opts{Hdr: map[string]string{"Origin": "null"}})
	f.status("非回环监听上的 Origin: null", rp, err, http.StatusForbidden)
	rp, err = dev.get("/", opts{})
	if f.status("非回环监听上 HTTPS GET /", rp, err, http.StatusOK) {
		if rp.Header.Get("Strict-Transport-Security") == "" {
			f.addf("非回环主机经 HTTPS 访问时缺少 Strict-Transport-Security")
		}
	}
	e.rep.verdict("c2.nonloop-guards", "非回环监听上 HTTPS 访问可用，非法 Host 与 Origin: null 仍 403，带 HSTS", f.String())

	f = nil
	s, err := e.session(&paired{c: dev})
	switch {
	case err != nil:
		f.addf("读取会话信息失败：%v", err)
	case !s.ListenNonLoopback || strings.TrimSpace(s.RiskNotice) == "":
		f.addf("非回环监听的会话信息应带风险提示（listenNonLoopback=%v，riskNotice 为空=%v）", s.ListenNonLoopback, strings.TrimSpace(s.RiskNotice) == "")
	}
	e.rep.verdict("c2.nonloop-risk", "非回环监听时会话信息带 listenNonLoopback 与风险提示（前端据此显示常驻横幅）", f.String())
}
