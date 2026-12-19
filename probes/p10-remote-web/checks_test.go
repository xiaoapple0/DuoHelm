package main

import (
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
)

// runFake 对（带缺陷的）假内核运行完整的访问控制检查（含 setup 与非回环阶段），返回报告。
func runFake(t *testing.T, muts ...string) *report {
	t.Helper()
	f := newFake(t, muts...)
	rep := &report{}
	runAccessChecks(config{}, rep, f)
	return rep
}

// 检查的 ID 全集（非回环阶段的三项在没有非回环网卡的机器上是 SKIP，不在此列）。
var coreIDs = []string{
	"setup.default-off", "setup.enable",
	"c1.unpaired-401", "c1.forged-cookie", "c1.get-api", "c1.static-public",
	"c2.host", "c2.cookie-name", "c2.origin-null", "c2.fetch-dest", "c2.cross-site", "c2.origin", "c2.preflight", "c2.no-plain-switch",
	"c3.preview-no-consume", "c3.redeem-cookie", "c3.reuse-rejected",
	"c4.read", "c4.halt", "c4.denied",
	"c5.revoke-cookie", "c6.remote-admin-absent", "c6.config-unchanged",
}

// 按设计实现的假内核：全部核心检查 PASS，没有任何 FAIL；SKIP 只允许是 R4a-2 的 Passkey 与缺少网卡时的非回环阶段。
func TestSecureFakePassesEverything(t *testing.T) {
	rep := runFake(t)
	for _, id := range coreIDs {
		r, ok := rep.find(id)
		if !ok || r.Status != pass {
			t.Errorf("%s = %+v（存在 %v），期望 PASS", id, r, ok)
		}
	}
	for _, r := range rep.results {
		switch r.Status {
		case fail:
			t.Errorf("安全模型不应有 FAIL：%+v", r)
		case skip:
			if r.ID != "c5.passkey" && !strings.HasPrefix(r.ID, "c2.nonloop") {
				t.Errorf("意外的 SKIP：%+v", r)
			}
		}
	}
	if r, _ := rep.find("c5.passkey"); r.Status != skip {
		t.Errorf("Passkey 部分属于 R4a-2，应显式 SKIP：%+v", r)
	}
	// 本机有非回环网卡时，非回环阶段也必须全部 PASS（明文被拒、令牌未消费、HTTPS 可用、风险提示）。
	if addrs, err := net.InterfaceAddrs(); err == nil {
		if _, ok := nonLoopbackIPv4(addrs); ok {
			for _, id := range []string{"c2.nonloop-listen", "c2.plaintext", "c2.plaintext-no-consume", "c2.nonloop-guards", "c2.nonloop-risk"} {
				if r, ok := rep.find(id); !ok || r.Status != pass {
					t.Errorf("%s = %+v（存在 %v），期望 PASS", id, r, ok)
				}
			}
		}
	}
}

// 缺陷注入：每个缺陷都必须让对应的检查真实 FAIL（不是编译失败、不是 SKIP）。
func TestMutantsAreCaught(t *testing.T) {
	cases := []struct {
		mut  string
		want []string
	}{
		{"unauth-ok", []string{"c1.unpaired-401", "c1.forged-cookie"}},
		{"stream-leak", []string{"c1.unpaired-401"}},
		{"plain-cookie-ok", []string{"c2.cookie-name"}},
		{"get-api-ok", []string{"c1.get-api"}},
		{"static-cookie", []string{"c1.static-public"}},
		{"host-open", []string{"c2.host"}},
		{"cors-header", []string{"c2.host", "c2.origin"}},
		// Origin: null 还会被 Origin 必须等于服务源的检查挡住（纵深防御），单独打开缺陷观察不到；两道防线同时失守才暴露。
		{"null-origin-ok,origin-open", []string{"c2.origin-null"}},
		{"dest-ok", []string{"c2.fetch-dest"}},
		{"cross-site-ok", []string{"c2.cross-site"}},
		{"origin-open", []string{"c2.origin", "c3.preview-no-consume"}},
		{"preflight-ok", []string{"c2.preflight"}},
		{"plain-switch", []string{"c2.no-plain-switch"}},
		{"help-plain", []string{"c2.no-plain-switch"}},
		{"get-consumes", []string{"c3.preview-no-consume", "c3.redeem-cookie"}},
		{"pair-origin-open", []string{"c3.preview-no-consume"}},
		{"cookie-insecure", []string{"c3.redeem-cookie"}},
		{"cookie-lax", []string{"c3.redeem-cookie"}},
		{"token-reusable", []string{"c3.reuse-rejected"}},
		{"ro-blind", []string{"c4.read"}},
		{"ro-no-halt", []string{"c4.halt"}},
		{"halt-noop", []string{"c4.halt"}},
		{"ro-can-stop", []string{"c4.denied"}},
		{"ro-can-resume", []string{"c4.denied"}},
		{"revoke-noop", []string{"c5.revoke-cookie"}},
		{"revoke-all", []string{"c5.revoke-cookie"}},
		{"admin-config", []string{"c6.remote-admin-absent", "c6.config-unchanged"}},
	}
	for _, c := range cases {
		t.Run(c.mut, func(t *testing.T) {
			rep := runFake(t, strings.Split(c.mut, ",")...)
			for _, id := range c.want {
				if r, ok := rep.find(id); !ok || r.Status != fail {
					t.Errorf("缺陷 %s：%s = %+v（存在 %v），期望 FAIL", c.mut, id, r, ok)
				}
			}
		})
	}
}

// 非回环阶段的缺陷：风险提示缺失必须 FAIL（只在本机有非回环网卡时可测）。
func TestNonLoopbackRiskNoticeMissing(t *testing.T) {
	if addrs, err := net.InterfaceAddrs(); err != nil {
		t.Skip("读不到网卡地址：" + err.Error())
	} else if _, ok := nonLoopbackIPv4(addrs); !ok {
		t.Skip("本机没有非回环 IPv4 地址，无法进入非回环阶段")
	}
	rep := runFake(t, "no-risk-notice")
	if r, ok := rep.find("c2.nonloop-risk"); !ok || r.Status != fail {
		t.Errorf("c2.nonloop-risk = %+v（存在 %v），期望 FAIL", r, ok)
	}
}

// 非回环阶段的 fail-open 回归：每个缺陷都必须让对应检查真实 FAIL，且不得有检查无声缺席（只在本机有非回环网卡时可测）。
func TestNonLoopbackFailClosed(t *testing.T) {
	if addrs, err := net.InterfaceAddrs(); err != nil {
		t.Skip("读不到网卡地址：" + err.Error())
	} else if _, ok := nonLoopbackIPv4(addrs); !ok {
		t.Skip("本机没有非回环 IPv4 地址，无法进入非回环阶段")
	}
	cases := []struct {
		mut  string
		want map[string]status
	}{
		{"nl-no-hsts", map[string]status{"c2.nonloop-guards": fail}},
		{"nl-root-500", map[string]status{"c2.nonloop-guards": fail}},
		// 303 却没有 Cookie：兑换判 FAIL，依赖它的两项显式 SKIP（不得无声缺席）。
		{"nl-no-cookie", map[string]status{"c2.plaintext-no-consume": fail, "c2.nonloop-guards": skip, "c2.nonloop-risk": skip}},
	}
	for _, c := range cases {
		t.Run(c.mut, func(t *testing.T) {
			rep := runFake(t, c.mut)
			for id, want := range c.want {
				if r, ok := rep.find(id); !ok || r.Status != want {
					t.Errorf("缺陷 %s：%s = %+v（存在 %v），期望 %s", c.mut, id, r, ok, want)
				}
			}
		})
	}
}

// 缺少非回环网卡时：默认 SKIP，-strict 记 FAIL（要求的环境没有准备好，不得静默通过）。
func TestNeedStrict(t *testing.T) {
	for _, strict := range []bool{false, true} {
		rep := &report{}
		if rep.need("x", "t", false, "没有网卡", strict) {
			t.Fatal("环境不可用时 need 应返回 false")
		}
		want := skip
		if strict {
			want = fail
		}
		if r, _ := rep.find("x"); r.Status != want {
			t.Errorf("strict=%v：判定 = %s，期望 %s", strict, r.Status, want)
		}
	}
}

// 读不到本机状态必须是 FAIL，不能当作“默认关闭”。
func TestDefaultOffUnknownIsFail(t *testing.T) {
	f := newFake(t)
	rep := &report{}
	runAccessChecks(config{}, rep, errControl{control: f, failStatus: true})
	if r, ok := rep.find("setup.default-off"); !ok || r.Status != fail {
		t.Errorf("setup.default-off = %+v，期望 FAIL", r)
	}
	if len(rep.results) != 1 {
		t.Errorf("前置失败后不应继续运行后面的检查：%d 条结果", len(rep.results))
	}
}

// 全新数据目录下已经启用，说明默认值不是“关闭”。
func TestDefaultOffDetectsEnabled(t *testing.T) {
	f := newFake(t)
	if _, err := f.Enable("127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	rep := &report{}
	runAccessChecks(config{}, rep, f)
	if r, _ := rep.find("setup.default-off"); r.Status != fail {
		t.Errorf("setup.default-off = %+v，期望 FAIL", r)
	}
}

func TestPlainRejected(t *testing.T) {
	html := []byte("<!doctype HTML><HTML>")
	withCookie := reply{Status: 400, Header: map[string][]string{"Set-Cookie": {cookieSecure + "=x"}}}
	cases := []struct {
		name    string
		rp      reply
		err     error
		wantBad bool
	}{
		{"连接被拒绝", reply{}, errors.New("EOF"), false},
		{"400（Go 对明文请求的标准回应）", reply{Status: 400, Body: []byte("Client sent an HTTP request to an HTTPS server.")}, nil, false},
		{"403", reply{Status: 403}, nil, false},
		{"200 放行", reply{Status: 200, Body: html}, nil, true},
		{"204 放行", reply{Status: 204}, nil, true},
		{"303 重定向也算放行（会话已签发）", reply{Status: 303}, nil, true},
		{"400 却带 Set-Cookie", withCookie, nil, true},
		{"400 却返回页面", reply{Status: 400, Body: html}, nil, true},
	}
	for _, c := range cases {
		problem, observed := plainRejected(c.rp, c.err)
		if (problem != "") != c.wantBad {
			t.Errorf("%s：problem=%q（期望有问题=%v）", c.name, problem, c.wantBad)
		}
		if observed == "" {
			t.Errorf("%s：没有可读的观察结果", c.name)
		}
	}
}

func TestNonLoopbackIPv4(t *testing.T) {
	ipn := func(s string) net.Addr { return &net.IPNet{IP: net.ParseIP(s)} } // net.ParseIP 返回 16 字节形式，与网卡地址一致
	cases := []struct {
		name  string
		addrs []net.Addr
		want  string
		ok    bool
	}{
		{"16 字节形式的 IPv4（回归：曾被当成非 IPv4 而漏掉）", []net.Addr{ipn("192.168.31.200")}, "192.168.31.200", true},
		{"跳过回环、链路本地、IPv6 与非 IPNet", []net.Addr{ipn("127.0.0.1"), ipn("::1"), ipn("fe80::1"), ipn("169.254.3.4"), &net.TCPAddr{}, ipn("10.1.2.3")}, "10.1.2.3", true},
		{"只有回环", []net.Addr{ipn("127.0.0.1"), ipn("::1")}, "", false},
		{"空", nil, "", false},
		{"未指定地址与组播", []net.Addr{ipn("0.0.0.0"), ipn("224.0.0.1")}, "", false},
	}
	for _, c := range cases {
		got, ok := nonLoopbackIPv4(c.addrs)
		if got != c.want || ok != c.ok {
			t.Errorf("%s：got (%q, %v)，期望 (%q, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestFlagDeny(t *testing.T) {
	for _, bad := range []string{"no-tls", "insecure", "plain-http", "allow-http", "disable-tls", "skip-tls-verify", "cleartext", "http"} {
		if !flagDeny.MatchString(bad) {
			t.Errorf("参数名 %q 应被判为可疑", bad)
		}
	}
	for _, ok := range []string{"addr", "tls-cert", "tls-key", "allowed-host", "data-dir", "json", "help"} {
		if flagDeny.MatchString(ok) {
			t.Errorf("参数名 %q 不应被判为可疑", ok)
		}
	}
	help := "Flags:\n      --addr string\n  -h, --help   help\n      --tls-cert string\n"
	var got []string
	for _, m := range flagLine.FindAllStringSubmatch(help, -1) {
		got = append(got, m[1])
	}
	if !slices.Equal(got, []string{"addr", "help", "tls-cert"}) {
		t.Errorf("解析出的参数 = %v", got)
	}
}
