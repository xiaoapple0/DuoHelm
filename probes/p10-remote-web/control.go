package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// remoteStatus 是 `duohelm remote status --json` 里的 status（只取探针用到的字段）。
type remoteStatus struct {
	Enabled      bool     `json:"enabled"`
	Running      bool     `json:"running"`
	ListenAddr   string   `json:"listen_addr"`
	ActualAddr   string   `json:"actual_addr"`
	TLSMode      string   `json:"tls_mode"`
	AllowedHosts []string `json:"allowed_hosts"`
	NonLoopback  bool     `json:"non_loopback"`
	LastError    string   `json:"last_error"`
	DeviceCount  int      `json:"device_count"`
	Warnings     []string `json:"warnings"`
	CACertPEM    string   `json:"ca_cert_pem"`
}

// device 是 `duohelm remote devices list --json` 里的一台设备。protojson 把 int64 写成字符串。
type device struct {
	DeviceID    string `json:"device_id"`
	Name        string `json:"name"`
	Role        string `json:"role"`
	RevokedAtNs string `json:"revoked_at_ns"`
}

func (d device) revoked() bool { return d.RevokedAtNs != "" && d.RevokedAtNs != "0" }

// pluginInfo 是 `duohelm plugin list --json` 里的一个插件。
type pluginInfo struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Disabled bool   `json:"disabled"`
}

// control 是探针对“本机”一侧的全部操作：真实实现经本机 CLI（持有数据目录里的 Token，所以只有它能做这些事）；
// 单测用假实现。配对链接是凭证：Pair 返回的链接只在探针内存里使用，不写进报告、日志或错误信息。
type control interface {
	RemoteStatus() (remoteStatus, error)
	// Enable 启用（或改地址）并让监听器立即生效，返回启用后的状态。
	Enable(addr string) (remoteStatus, error)
	// Pair 生成一次性配对链接。
	Pair(role, name string) (url string, err error)
	// Devices 列出设备；all 为真时含已吊销的。
	Devices(all bool) ([]device, error)
	Revoke(id string) error
	// Halted 报告内核当前是否处于急停（经本机控制 API，独立于被测的远程端口）。
	Halted() (bool, error)
	Plugins() ([]pluginInfo, error)
	Resume() error
	// ConfirmCode 生成一个本机一次性确认码（路径 B 的二次验证凭证）。确认码是凭证：只在探针内存里使用。
	ConfirmCode() (string, error)
	// GatewayPairProbe 用一个必然无效的配对码调用本机 `duohelm gateway pair`，据错误区分“密钥库不可用”与“已越过密钥库检查”。
	// 内核对 PairGateway 的第一道检查就是密钥库是否可用，所以它是不依赖任何网关就能观察到“密钥库已能读写”的真实入口。
	GatewayPairProbe() (secretsUnavailable bool, detail string, err error)
	// EnableRaw 原样执行 `remote enable <args...>`，返回退出码与合并输出（用来确认 CLI 没有“允许明文 HTTP”之类的开关）。
	EnableRaw(args ...string) (code int, out string, err error)
	// EnableHelp 返回 `remote enable --help` 的输出。
	EnableHelp() (string, error)
	Disable() error
}

// cliControl 是 control 的真实实现。
type cliControl struct{ run cliFn }

// call 运行命令并把 stdout 解析成 v；失败信息只含退出码与 stderr（CLI 保证错误文本不含一次性凭证），绝不回显 stdout。
func (c cliControl) call(v any, args ...string) error {
	r := c.run(args...)
	if r.Err != nil {
		return r.Err
	}
	if r.Code != 0 {
		return fmt.Errorf("duohelm %s 退出码 %d：%s", strings.Join(args[:min(2, len(args))], " "), r.Code, tail(r.Stderr, 300))
	}
	if v == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(r.Stdout), v); err != nil {
		return fmt.Errorf("duohelm %s 的 --json 输出不是合法 JSON：%w", strings.Join(args[:min(2, len(args))], " "), err)
	}
	return nil
}

func (c cliControl) RemoteStatus() (remoteStatus, error) {
	var out struct {
		Status remoteStatus `json:"status"`
	}
	err := c.call(&out, "remote", "status", "--json")
	return out.Status, err
}

func (c cliControl) Enable(addr string) (remoteStatus, error) {
	var out struct {
		Status remoteStatus `json:"status"`
	}
	err := c.call(&out, "remote", "enable", "--addr", addr, "--json")
	return out.Status, err
}

func (c cliControl) Pair(role, name string) (string, error) {
	var out struct {
		PairURL string `json:"pair_url"`
	}
	if err := c.call(&out, "remote", "pair", "--role", role, "--name", name, "--json"); err != nil {
		return "", err
	}
	if out.PairURL == "" {
		return "", errors.New("remote pair --json 没有返回 pair_url")
	}
	return out.PairURL, nil
}

func (c cliControl) Devices(all bool) ([]device, error) {
	var out struct {
		Devices []device `json:"devices"`
	}
	args := []string{"remote", "devices", "list", "--json"}
	if all {
		args = append(args, "--all")
	}
	err := c.call(&out, args...)
	return out.Devices, err
}

func (c cliControl) Revoke(id string) error {
	return c.call(nil, "remote", "devices", "revoke", id)
}

func (c cliControl) Halted() (bool, error) {
	var out struct {
		Halt struct {
			Halted bool `json:"halted"`
		} `json:"halt"`
	}
	err := c.call(&out, "status", "--json")
	return out.Halt.Halted, err
}

func (c cliControl) Plugins() ([]pluginInfo, error) {
	var out struct {
		Plugins []pluginInfo `json:"plugins"`
	}
	err := c.call(&out, "plugin", "list", "--json")
	return out.Plugins, err
}

func (c cliControl) Resume() error { return c.call(nil, "resume", "--yes") }

func (c cliControl) ConfirmCode() (string, error) {
	var out struct {
		Code string `json:"code"`
	}
	if err := c.call(&out, "remote", "confirm-code", "--json"); err != nil {
		return "", err
	}
	if out.Code == "" {
		return "", errors.New("remote confirm-code --json 没有返回 code")
	}
	return out.Code, nil
}

// secretsUnavailableText 是内核对“密钥库不可用”的固定文案（api.ErrGatewaySecretsUnavailable）里的特征片段。
const secretsUnavailableText = "密钥库不可用"

func (c cliControl) GatewayPairProbe() (bool, string, error) {
	// 配对码故意写成不合法：密钥库可用时，内核在参数校验处拒绝（不会去连接任何地址）；锁定时它在校验之前就以“密钥库不可用”拒绝。
	r := c.run("gateway", "pair", "--name", "p10-probe", "--addr", "127.0.0.1:9", "--code", "p10-not-a-pairing-code")
	if r.Err != nil {
		return false, "", r.Err
	}
	if r.Code == 0 {
		return false, "", errors.New("用无效配对码配对网关竟然成功（退出码 0）")
	}
	text := r.Stderr + r.Stdout
	return strings.Contains(text, secretsUnavailableText), tail(text, 160), nil
}

func (c cliControl) Disable() error { return c.call(nil, "remote", "disable") }

func (c cliControl) EnableRaw(args ...string) (int, string, error) {
	r := c.run(append([]string{"remote", "enable"}, args...)...)
	if r.Err != nil {
		return -1, "", r.Err
	}
	return r.Code, r.Stdout + r.Stderr, nil
}

func (c cliControl) EnableHelp() (string, error) {
	r := c.run("remote", "enable", "--help")
	if r.Err != nil {
		return "", r.Err
	}
	if r.Code != 0 {
		return "", fmt.Errorf("remote enable --help 退出码 %d", r.Code)
	}
	return r.Stdout, nil
}
