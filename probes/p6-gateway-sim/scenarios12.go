package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"

	echov1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/echo/v1"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
)

// errText 返回错误的单行摘要，截断过长的文本。
func errText(err error) string {
	if err == nil {
		return "<nil>"
	}
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// ---- 场景 1：一次性配对，重用被拒（并含场景 2 里与真实 duohelm 配对相关的两条判定）----

func (p *probe) scenario1() error {
	ctx := p.ctx()
	// ---- 真实 duohelm ↔ gwA（经带延迟的代理）----
	code, fp, err := p.gwA.pairingCode()
	if err != nil {
		return fmt.Errorf("gwA 生成配对码: %w", err)
	}

	// 2.1 真实 duohelm 给出被篡改的服务端指纹：配对前的本地校验就拒绝（不联网、不消耗配对码）。
	out21, stderr, c, err := p.kernel.cli("gateway", "pair", "--name", "tampered", "--addr", p.proxyA.Addr(), "--code", code, "--fingerprint", flipHex(fp))
	if err != nil {
		return err
	}
	st, serr := p.gwA.status()
	p.rep.check(2, "2.1", "真实 duohelm 拿被篡改的服务端指纹配对被拒，配对码未被消耗",
		c != 0 && !strings.Contains(stderr, code) && !strings.Contains(out21, code) && serr == nil && !st.Paired && st.PairingCodePending,
		fmt.Sprintf("exit=%d paired=%v pairing_code_pending=%v stderr=%s", c, st.Paired, st.PairingCodePending, errText(errors.New(redact(stderr, code)))))

	// 1.1 正确指纹与配对码：配对成功，响应里的网关标识与网关自己报告的一致。
	out, stderr, c, err := p.kernel.cli("gateway", "pair", "--name", "probe-gw", "--addr", p.proxyA.Addr(), "--code", code, "--fingerprint", fp)
	if err != nil {
		return err
	}
	var paired struct {
		Gateway listedGateway `json:"gateway"`
	}
	jerr := json.Unmarshal([]byte(out), &paired)
	p.rep.check(1, "1.1", "真实 duohelm 经 50ms 代理用一次性配对码配对成功",
		c == 0 && jerr == nil && paired.Gateway.GatewayID == p.gwA.status0.GatewayID,
		fmt.Sprintf("exit=%d gateway_id 相符=%v stderr=%s", c, paired.Gateway.GatewayID == p.gwA.status0.GatewayID, errText(errors.New(redact(stderr, code)))))
	if c != 0 {
		return fmt.Errorf("真实配对失败，后续判定无法继续: %s", redact(stderr, code))
	}

	// 1.2 内核报告 online、网关已配对且已解除失联保护。
	var kernelFP string
	el, ok, last := waitFor(reconnectLimit, func() (bool, string, error) {
		g, err := p.kernel.onlyGateway()
		if err != nil {
			return false, "", err
		}
		s, err := p.gwA.status()
		if err != nil {
			return false, "", err
		}
		kernelFP = s.PairedKernelFingerprint
		return g.State == "GATEWAY_STATE_ONLINE" && g.Enabled && g.Addr == p.proxyA.Addr() && s.Paired && !s.State.Isolated,
			fmt.Sprintf("kernel=%s gateway paired=%v isolated=%v", g.State, s.Paired, s.State.Isolated), nil
	})
	p.rep.check(1, "1.2", "配对后内核 online，网关已配对且已解除失联保护", ok, fmt.Sprintf("%s 内达成（%s）", ms(el), last))

	// 1.3 同一配对码再配对一次：被拒（退出码 1），错误里没有配对码，网关仍是原来的配对。
	out13, stderr, c, err := p.kernel.cli("gateway", "pair", "--name", "dup", "--addr", p.proxyA.Addr(), "--code", code)
	if err != nil {
		return err
	}
	st, serr = p.gwA.status()
	p.rep.check(1, "1.3", "重用同一配对码被拒（退出码 1，错误不含配对码），网关配对不变",
		c == 1 && !strings.Contains(stderr, code) && !strings.Contains(out13, code) && serr == nil && st.Paired && st.PairedKernelFingerprint == kernelFP && kernelFP != "",
		fmt.Sprintf("exit=%d 原配对保持=%v", c, serr == nil && st.PairedKernelFingerprint == kernelFP))

	// ---- 探针假内核 ↔ gwB：区分“配对码已被消耗”与“网关已配对”两种拒绝 ----
	codeB, fpB, err := p.gwB.pairingCode()
	if err != nil {
		return fmt.Errorf("gwB 生成配对码: %w", err)
	}
	_, cert1, err := newKernelCert()
	if err != nil {
		return err
	}
	_, perr := pairKernel(ctx, p.gwB.status0.ListenAddr, codeB, fpB, cert1)
	p.rep.check(1, "1.4", "假内核用一次性配对码配对 gwB 成功", perr == nil, "err="+errText(perr))
	if perr != nil {
		return fmt.Errorf("gwB 首次配对失败: %w", perr)
	}
	// 先在网关本机 unpair：之后“已配对”不再是拒绝理由，只剩“配对码已被消耗”。
	if out, stderr, c, err := p.gwB.cli("unpair", "--json"); err != nil || c != 0 {
		return fmt.Errorf("gwB unpair: exit=%d err=%v out=%s stderr=%s", c, err, out, stderr)
	}
	_, cert2, err := newKernelCert()
	if err != nil {
		return err
	}
	_, rerr := pairKernel(ctx, p.gwB.status0.ListenAddr, codeB, fpB, cert2)
	st, serr = p.gwB.status()
	// 网关没有待用配对码时在握手阶段就拒绝陌生客户端（Unavailable）；仍有配对会话时由 Pair 以 PermissionDenied 拒绝：两者都是“被拒”。
	denied := rerr != nil && (codeOf(rerr) == codes.PermissionDenied || codeOf(rerr) == codes.Unavailable)
	p.rep.check(1, "1.5", "网关解除配对后，重用已消耗的配对码仍被拒（握手拒绝或 PermissionDenied），且网关保持未配对",
		denied && !strings.Contains(errText(rerr), codeB) && serr == nil && !st.Paired,
		fmt.Sprintf("code=%v paired=%v err=%s", codeOf(rerr), st.Paired, errText(rerr)))

	// 正式配对：gwB 与 gwC 各配一个假内核，供后续场景使用。
	if p.kB, err = p.pairFresh(p.gwB); err != nil {
		return fmt.Errorf("gwB 正式配对: %w", err)
	}
	if p.kC, err = p.pairFresh(p.gwC); err != nil {
		return fmt.Errorf("gwC 正式配对: %w", err)
	}
	return nil
}

// pairFresh 在 g 上生成新配对码并用新的假内核身份直连配对。
func (p *probe) pairFresh(g *gateway) (*fakeKernel, error) {
	code, fp, err := g.pairingCode()
	if err != nil {
		return nil, err
	}
	_, cert, err := newKernelCert()
	if err != nil {
		return nil, err
	}
	k, err := pairKernel(p.ctx(), g.status0.ListenAddr, code, fp, cert)
	if err != nil {
		return nil, errors.New(redact(err.Error(), code))
	}
	return k, nil
}

// ---- 场景 2：篡改证书 / 错误指纹被 mTLS 拒绝 ----

// statusCall 用 cfg 连到 addr 调一次 GetGatewayStatus（任何已认证的方法都行），返回错误。
func statusCall(addr string, cfg *tls.Config) error {
	conn, err := dialTLS(addr, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = gatewayv1.NewGatewayControlServiceClient(conn).GetGatewayStatus(ctx, &gatewayv1.GetGatewayStatusRequest{})
	return err
}

func (p *probe) scenario2() error {
	addr := p.gwB.status0.ListenAddr
	k := p.kB

	// 2.2 客户端固定了错误的服务端指纹：握手阶段就拒绝，请求没有发出。
	cfg, err := pinnedConfig(k.cert, flipHex(k.serverFP))
	if err != nil {
		return err
	}
	err = statusCall(addr, cfg)
	p.rep.check(2, "2.2", "客户端固定了错误的服务端指纹：连接被拒，没有得到任何响应", err != nil, "err="+errText(err))

	// 2.3 陌生的客户端身份（未配对的新证书）：网关拒绝，Echo 也调不通。
	_, stranger, err := newKernelCert()
	if err != nil {
		return err
	}
	cfg, err = pinnedConfig(stranger, k.serverFP)
	if err != nil {
		return err
	}
	serr := statusCall(addr, cfg)
	conn, err := dialTLS(addr, cfg)
	if err != nil {
		return err
	}
	_, _, eerr := echoOnce(p.ctx(), echov1.NewEchoServiceClient(conn), "stranger")
	_ = conn.Close()
	p.rep.check(2, "2.3", "未配对的陌生客户端证书：GetGatewayStatus 与 Echo 都被拒绝", serr != nil && eerr != nil,
		fmt.Sprintf("status err=%s | echo err=%s", errText(serr), errText(eerr)))

	// 2.4 篡改已配对客户端证书（同一私钥，DER 末字节翻转，指纹随之改变）：网关拒绝。
	tampered := k.cert
	der := append([]byte(nil), tampered.Certificate[0]...)
	der[len(der)-1] ^= 0x01
	tampered.Certificate = append([][]byte{der}, tampered.Certificate[1:]...)
	tampered.Leaf = nil
	cfg, err = pinnedConfig(tampered, k.serverFP)
	if err != nil {
		p.rep.fail(2, "2.4", "篡改已配对的客户端证书：被网关拒绝", "探针无法构造篡改证书的 TLS 配置: "+errText(err))
	} else {
		err = statusCall(addr, cfg)
		p.rep.check(2, "2.4", "篡改已配对的客户端证书（指纹改变）：被网关拒绝", err != nil, "err="+errText(err))
	}

	// 2.5 冒名服务端：探针在回环上起一个出示另一张证书的 TLS 服务端，假内核按真实指纹固定，握手必须被客户端拒绝。
	p.rep.check(2, "2.5", "冒名服务端（出示另一张证书）：客户端按固定指纹拒绝握手", p.impostorRejected(k), p.impostorDetail)

	// 2.6 以上攻击都没有影响合法客户端，网关仍是原来的配对。
	cfg, err = pinnedConfig(k.cert, k.serverFP)
	if err != nil {
		return err
	}
	lerr := statusCall(addr, cfg)
	st, sterr := p.gwB.status()
	p.rep.check(2, "2.6", "攻击之后合法的已配对客户端仍可正常调用，网关配对不变", lerr == nil && sterr == nil && st.Paired,
		fmt.Sprintf("legit err=%s paired=%v", errText(lerr), st.Paired))
	return nil
}
