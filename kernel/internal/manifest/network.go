package manifest

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// allowedSchemes 是 permissions.network 允许的 scheme 白名单（精确小写匹配）。
var allowedSchemes = map[string]bool{"tcp": true, "http": true, "https": true, "ws": true, "wss": true}

// hostLabelRe 是主机名的单个 DNS 标签：字母数字开头结尾，中间可含连字符，不含下划线与通配符。
var hostLabelRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

// ParseNetworkEndpoint 严格解析 `<scheme>://<host>:<port>`，返回规范化后的 scheme、host（IPv6 不带方括号、
// 主机名小写）与端口。它不依赖 net/url：标准库对 userinfo、path、方括号与通配符的宽容语义不适合白名单。
//
// 拒绝：不在白名单的 scheme、userinfo、path/query/fragment、通配符、CIDR、空主机、未指定地址
// （0.0.0.0 与 ::，含 IPv4 映射写法）、带 zone 的 IPv6、未加方括号的 IPv6、端口越界或非规范数字。
func ParseNetworkEndpoint(s string) (scheme, host string, port uint16, err error) {
	if s == "" {
		return "", "", 0, errors.New("不得为空串")
	}
	for _, r := range s {
		if r <= 0x20 || r > 0x7e {
			return "", "", 0, fmt.Errorf("%q 含空白、控制字符或非 ASCII 字符", s)
		}
	}
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok {
		return "", "", 0, fmt.Errorf("%q 必须是 <scheme>://<host>:<port>", s)
	}
	if !allowedSchemes[scheme] {
		return "", "", 0, fmt.Errorf("%q 的 scheme %q 不在白名单 tcp/http/https/ws/wss 内", s, scheme)
	}
	if i := strings.IndexAny(rest, "@/?#*\\%"); i >= 0 {
		return "", "", 0, fmt.Errorf("%q 含不允许的字符 %q（userinfo、path、query、fragment、通配符、CIDR、zone 均被拒绝）", s, rest[i])
	}

	var hostPart, portPart string
	if strings.HasPrefix(rest, "[") {
		end := strings.Index(rest, "]")
		if end < 0 {
			return "", "", 0, fmt.Errorf("%q 的 IPv6 缺少右方括号", s)
		}
		hostPart = rest[1:end]
		tail := rest[end+1:]
		if !strings.HasPrefix(tail, ":") {
			return "", "", 0, fmt.Errorf("%q 的 IPv6 必须写成 [addr]:port", s)
		}
		portPart = tail[1:]
		addr, perr := netip.ParseAddr(hostPart)
		if perr != nil || !addr.Is6() {
			return "", "", 0, fmt.Errorf("%q 的 IPv6 地址非法", s)
		}
		if addr.Unmap().IsUnspecified() {
			return "", "", 0, fmt.Errorf("%q 是未指定地址，不允许作为目标", s)
		}
		host = addr.String()
	} else {
		var found bool
		hostPart, portPart, found = strings.Cut(rest, ":")
		if !found {
			return "", "", 0, fmt.Errorf("%q 缺少端口", s)
		}
		if strings.ContainsAny(portPart, ":[]") || strings.ContainsAny(hostPart, "[]") {
			return "", "", 0, fmt.Errorf("%q 的 IPv6 必须写成 [addr]:port，且只能有一个端口", s)
		}
		if hostPart == "" {
			return "", "", 0, fmt.Errorf("%q 的主机为空", s)
		}
		h, herr := checkHostname(hostPart)
		if herr != nil {
			return "", "", 0, fmt.Errorf("%q 的主机非法：%w", s, herr)
		}
		host = h
	}

	p, perr := parsePort(portPart)
	if perr != nil {
		return "", "", 0, fmt.Errorf("%q 的端口非法：%w", s, perr)
	}
	return scheme, host, p, nil
}

// checkHostname 校验非 IPv6 主机：IPv4 字面量或 DNS 主机名，返回规范化（小写）结果。
func checkHostname(h string) (string, error) {
	// 只含数字与点的写法必须是严格的点分 IPv4：否则 "1.2.3"、"0x7f.1" 这类会被某些解析器当成 IP 的写法就此放行。
	if strings.Trim(h, "0123456789.") == "" {
		addr, err := netip.ParseAddr(h)
		if err != nil || !addr.Is4() {
			return "", fmt.Errorf("%q 不是合法的点分 IPv4", h)
		}
		if addr.IsUnspecified() {
			return "", fmt.Errorf("%q 是未指定地址", h)
		}
		return addr.String(), nil
	}
	if len(h) > 253 {
		return "", errors.New("主机名超过 253 字节")
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if len(label) > 63 || !hostLabelRe.MatchString(label) {
			return "", fmt.Errorf("标签 %q 不是合法的 DNS 标签", label)
		}
	}
	// 真实顶级域不以数字开头；这条同时挡住 0x7f.0.0.1、1.2.3.4e1 这类会被 inet_aton 风格解析器当作 IP 的写法。
	if last := labels[len(labels)-1]; last[0] >= '0' && last[0] <= '9' {
		return "", fmt.Errorf("最后一个标签 %q 不得以数字开头（避免被当作非常规 IP 写法）", last)
	}
	return strings.ToLower(h), nil
}

// parsePort 只接受规范十进制（无符号、无前导零）且位于 1..65535 的端口。
func parsePort(s string) (uint16, error) {
	if s == "" {
		return 0, errors.New("端口为空")
	}
	if strings.Trim(s, "0123456789") != "" {
		return 0, fmt.Errorf("%q 不是十进制数字", s)
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, fmt.Errorf("%q 含前导零", s)
	}
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%q 不在 1..65535 内", s)
	}
	return uint16(n), nil
}

// checkNetwork 逐条校验 permissions.network，并按规范化后的 scheme/host/port 查重。
func checkNetwork(items []string) []error {
	var errs []error
	type endpoint struct {
		scheme, host string
		port         uint16
	}
	seen := map[endpoint]bool{}
	for _, it := range items {
		scheme, host, port, err := ParseNetworkEndpoint(it)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		key := endpoint{scheme, host, port}
		if seen[key] {
			errs = append(errs, fmt.Errorf("含重复项 %q", it))
		}
		seen[key] = true
	}
	return errs
}
