package gatewayclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// PairResult 是 [Manager.Pair] 的结果。
type PairResult struct {
	// Peer 是已持久化的配对记录（不含私钥）。
	Peer Peer
	// Warnings 是需要展示给用户的风险提示：目前只有“地址既非回环也非私网”（跨公网）一种。
	Warnings []string
}

// 配对流程的错误，用 errors.Is 判断。
var (
	// ErrPairingResponse 表示网关的 Pair 响应与握手里实际看到的服务端身份不一致（指纹或 gateway_id 不符）：配对被拒绝，
	// 没有任何持久化。
	ErrPairingResponse = errors.New("gatewayclient: 网关的配对响应与握手身份不一致")
	// ErrPairingPersist 表示网关已接受配对（配对码已作废），但内核没能持久化配对结果：须在网关本机 unpair 后重新配对。
	ErrPairingPersist = errors.New("gatewayclient: 网关已接受配对但内核持久化失败，请在网关本机 unpair 后重新配对")
)

// Pair 与网关完成一次性配对并持久化，步骤：
//
//  1. 本地校验（任一失败都不联网、不生成任何密钥）：密钥库可用（否则 [ErrSecretsUnavailable]）；name 与 addr 合法；
//     配对码可解析；若给了完整指纹 expectedServerFingerprint，它必须与配对码内嵌的指纹前缀一致；
//  2. 生成本内核的客户端 ECDSA P-256 证书与私钥；
//  3. 把 addr 临时加入出站白名单（仅本次 Pair 期间），经 egress 建立 mTLS 连接并在握手中出示客户端证书；
//     握手强制校验服务端叶证书指纹：必须匹配配对码内嵌的前缀，给了完整指纹则必须完全一致——没有任何跳过校验的选项；
//  4. 调用 GatewayControlService.Pair；核对响应的 server_cert_fingerprint 与握手里实际看到的服务端证书完全一致、
//     gateway_id 等于该指纹的前 16 字节十六进制；
//  5. 经 [PeerStore.SavePeer] 持久化（私钥进密钥库，表与 gateway.pair 审计同一事务）。
//
// 地址既非回环也非私网（也不是 100.64.0.0/10、fc00::/7 这类常见虚拟内网段）时，结果里带跨公网风险提示，建议使用 WireGuard / Tailscale。
// 配对码与私钥不会出现在日志、审计或任何错误信息里。步骤 5 失败时网关已消耗配对码，错误满足 errors.Is(err, [ErrPairingPersist])。
func (m *Manager) Pair(ctx context.Context, name, addr, pairingCode, expectedServerFingerprint string) (PairResult, error) {
	// closed、locked 与后面持久化用的 PeerStore 取自同一次快照：通过检查的 PeerStore 一定带密钥库，
	// 不会出现“网关已消耗配对码、内核却因拿着旧的无密钥库 PeerStore 而持久化失败”。
	ps, closed, locked := m.pairSnapshot()
	if h := m.hooks.pairSnapshot; h != nil {
		h()
	}
	if closed {
		return PairResult{}, ErrManagerClosed
	}
	if locked {
		return PairResult{}, ErrSecretsUnavailable
	}
	if err := validateName(name); err != nil {
		return PairResult{}, err
	}
	if err := validateAddr(addr); err != nil {
		return PairResult{}, err
	}
	code, err := gwcrypto.ParsePairingCode(pairingCode)
	if err != nil {
		return PairResult{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	var fullFP string
	if expectedServerFingerprint != "" {
		if fullFP, err = gwcrypto.ParseFingerprint(expectedServerFingerprint); err != nil {
			return PairResult{}, fmt.Errorf("%w: 服务端指纹: %w", ErrInvalid, err)
		}
		if !code.MatchesFingerprint(fullFP) {
			return PairResult{}, fmt.Errorf("%w: 配对码内嵌的服务端指纹前缀与给定的指纹不一致，拒绝配对（可能是配对码或指纹抄错，或遭中间人替换）", ErrInvalid)
		}
	}

	// 证书 CN 固定为 DefaultKernelID：身份由指纹而非 CN 认证，CN 只用于诊断；自定义 KernelID 不进证书，避免 CN 长度与字符约束影响配对。
	id, err := gwcrypto.GenerateIdentity(DefaultKernelID, 0, m.clock)
	if err != nil {
		return PairResult{}, fmt.Errorf("gatewayclient: 生成客户端身份: %w", err)
	}
	defer clear(id.Key.Bytes()) // 持久化已复制一份进密钥库；这里清零本函数持有的副本
	cert, err := id.TLSCertificate()
	if err != nil {
		return PairResult{}, fmt.Errorf("gatewayclient: 加载客户端身份: %w", err)
	}
	tlsCfg, err := gwcrypto.NewPairingClientTLSConfig(cert, code, fullFP, gwcrypto.WithClock(m.clock))
	if err != nil {
		return PairResult{}, fmt.Errorf("gatewayclient: 构造配对 TLS 配置: %w", err)
	}

	res := PairResult{}
	if w := publicAddrWarning(addr); w != "" {
		res.Warnings = append(res.Warnings, w)
		m.log.Warn("配对目标不是回环或私网地址", "addr", addr)
	}

	release := m.holdPairTarget(addr)
	defer release()
	conn, err := m.openConn(ctx, addr, tlsCfg)
	if err != nil {
		return PairResult{}, err
	}
	defer func() { _ = conn.Close() }()

	var pr peer.Peer
	resp, err := gatewayv1.NewGatewayControlServiceClient(conn).Pair(ctx,
		&gatewayv1.PairRequest{PairingCode: pairingCode, KernelId: m.cfg.KernelID}, grpc.Peer(&pr))
	if err != nil {
		return PairResult{}, fmt.Errorf("gatewayclient: 网关拒绝配对: %w", err)
	}
	observed, err := observedServerFingerprint(pr)
	if err != nil {
		return PairResult{}, err
	}
	gatewayID, err := checkPairResponse(resp, observed, code, fullFP)
	if err != nil {
		return PairResult{}, err
	}

	p, err := ps.SavePeer(ctx, PairActor, NewPeer{
		GatewayID: gatewayID, Name: name, Addr: addr, ServerFingerprint: observed,
		ClientCertPEM: id.CertPEM, ClientKey: id.Key,
	})
	if err != nil {
		return PairResult{}, fmt.Errorf("%w: %w", ErrPairingPersist, err)
	}
	res.Peer = p
	return res, nil
}

// holdPairTarget 把 addr 临时加入出站白名单，返回撤销函数（引用计数，并发 Pair 同一地址互不影响）。
func (m *Manager) holdPairTarget(addr string) (release func()) {
	m.mu.Lock()
	m.pairing[addr]++
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.pairing[addr]--; m.pairing[addr] <= 0 {
			delete(m.pairing, addr)
		}
	}
}

// observedServerFingerprint 取出承载这次 RPC 的连接上、服务端实际出示的叶证书指纹。
func observedServerFingerprint(pr peer.Peer) (string, error) {
	info, ok := pr.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 {
		return "", fmt.Errorf("%w: 取不到握手中的服务端证书", ErrPairingResponse)
	}
	fp := gwcrypto.CertFingerprintSHA256(info.State.PeerCertificates[0])
	if fp == "" {
		return "", fmt.Errorf("%w: 无法计算服务端证书指纹", ErrPairingResponse)
	}
	return fp, nil
}

// checkPairResponse 核对 Pair 响应并返回规范的 gateway_id：响应指纹必须等于握手所见指纹（再次按配对码前缀与完整指纹确认，
// 不依赖 TLS 回调是否生效），gateway_id 必须是该指纹前 16 字节的小写十六进制。
func checkPairResponse(resp *gatewayv1.PairResponse, observed string, code gwcrypto.PairingCode, fullFP string) (string, error) {
	if !code.MatchesFingerprint(observed) || (fullFP != "" && observed != fullFP) {
		return "", fmt.Errorf("%w: 握手中的服务端证书与配对码或给定指纹不符", gwcrypto.ErrFingerprintMismatch)
	}
	respFP, err := gwcrypto.ParseFingerprint(resp.GetServerCertFingerprint())
	if err != nil || respFP != observed {
		return "", fmt.Errorf("%w: 响应里的服务端指纹与握手中看到的不一致", ErrPairingResponse)
	}
	want := observed[:GatewayIDLen]
	if resp.GetGatewayId() != want {
		return "", fmt.Errorf("%w: gateway_id 不是服务端证书指纹的前 16 字节", ErrPairingResponse)
	}
	return want, nil
}

// publicAddrWarning 对既非回环也非私网的目标返回风险提示，否则返回空串。
// IP 字面量：回环、私网（RFC 1918 / fc00::/7）与常见虚拟内网段 100.64.0.0/10（Tailscale 等）不告警；
// 主机名无法静态判断指向哪里，除 localhost 外一律按“可能是公网”告警（宁可多提示）。
func publicAddrWarning(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return publicWarning
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLoopback() || ip.IsPrivate() || cgnat.Contains(ip) {
			return ""
		}
		return publicWarning
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return ""
	}
	return publicWarning
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

const publicWarning = "目标地址既不是回环也不是私网地址：连接会经过公网。DuoHelm 不提供中继，强烈建议先用 WireGuard 或 Tailscale 等虚拟内网把内核与网关连起来，再使用虚拟内网地址配对。"

// newPinnedConfig 构造已配对网关的 mTLS 配置：只信任配对时固定的服务端指纹，不使用系统根证书池。
func newPinnedConfig(cert tls.Certificate, serverFingerprint string, clock Clock) (*tls.Config, error) {
	cfg, err := gwcrypto.NewPinnedClientTLSConfig(cert, serverFingerprint, gwcrypto.WithClock(clock))
	if err != nil {
		return nil, fmt.Errorf("gatewayclient: 构造 mTLS 配置: %w", err)
	}
	return cfg, nil
}
