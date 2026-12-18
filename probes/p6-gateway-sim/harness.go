package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 等待上限。
const (
	cmdTimeout        = 30 * time.Second
	readyTimeout      = 90 * time.Second // 冷启动 Python 解释器并导入 grpc 在慢 CI 上要数秒
	failClosedLimit   = 15 * time.Second // 规格：断网后 15 秒内双端必须 Fail-Closed
	reconnectLimit    = 60 * time.Second // 内核重连有指数退避，断网越久下一次尝试越晚
	pollInterval      = 200 * time.Millisecond
	gracefulStopLimit = 15 * time.Second
)

// u64 兼容 protojson 把 uint64 编成字符串的写法。
type u64 uint64

func (u *u64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return fmt.Errorf("不是 uint64: %s", b)
	}
	*u = u64(n)
	return nil
}

// gwStatus 是 duohelm-gateway status --json 里探针关心的部分。
type gwStatus struct {
	GatewayID               string `json:"gateway_id"`
	ListenAddr              string `json:"listen_addr"`
	ServerCertFingerprint   string `json:"server_cert_fingerprint"`
	Paired                  bool   `json:"paired"`
	PairedKernelFingerprint string `json:"paired_kernel_fingerprint"`
	PairingCodePending      bool   `json:"pairing_code_pending"`
	State                   struct {
		Isolated          bool `json:"isolated"`
		ExecutionDisabled bool `json:"execution_disabled"`
		Halted            bool `json:"halted"`
	} `json:"state"`
	Rejections struct {
		Isolated          u64 `json:"isolated"`
		Halted            u64 `json:"halted"`
		ExecutionDisabled u64 `json:"execution_disabled"`
		NotAllowed        u64 `json:"not_allowed"`
		RateLimited       u64 `json:"rate_limited"`
	} `json:"rejections"`
	Plugins []struct {
		Name     string `json:"name"`
		PluginID string `json:"plugin_id"`
		State    string `json:"state"`
	} `json:"plugins"`
}

// gateway 是一个由探针拉起的真实 duohelm-gateway 进程。
type gateway struct {
	name    string
	dataDir string
	bin     string
	env     []string
	proc    *proc
	status0 gwStatus // 就绪时的状态：监听地址、指纹、标识
}

// cli 运行 duohelm-gateway --data-dir <dir> <args…>。
func (g *gateway) cli(args ...string) (stdout, stderr string, code int, err error) {
	return runCLI(g.env, cmdTimeout, g.bin, append([]string{"--data-dir", g.dataDir}, args...)...)
}

// status 读本机管理服务的 status --json。
func (g *gateway) status() (gwStatus, error) {
	var st gwStatus
	out, stderr, code, err := g.cli("status", "--json")
	if err != nil {
		return st, err
	}
	if code != 0 {
		return st, fmt.Errorf("status 退出码 %d: %s", code, strings.TrimSpace(stderr))
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return st, fmt.Errorf("status --json 不是 JSON: %w", err)
	}
	return st, nil
}

// simEchoPluginID 是真实 sim-echo 插件在握手里上报的插件 ID；进程内模拟后端上报的是 "cn.duohelm.sim.echo.inproc"，不算数。
const simEchoPluginID = "cn.duohelm.sim.echo"

// pluginActive 报告托管的插件是否都已 ACTIVE，且其中有真实的 sim-echo（而不是进程内模拟后端悄悄顶替）。
func (st gwStatus) pluginActive() bool {
	real := false
	for _, p := range st.Plugins {
		if p.State != "HOSTED_PLUGIN_STATE_ACTIVE" {
			return false
		}
		real = real || p.PluginID == simEchoPluginID
	}
	return real
}

// pairingCode 在网关上生成一次性配对码，返回配对码与服务端指纹。
func (g *gateway) pairingCode() (code, fp string, err error) {
	out, stderr, c, err := g.cli("pair", "--json")
	if err != nil {
		return "", "", err
	}
	if c != 0 {
		return "", "", fmt.Errorf("pair 退出码 %d: %s", c, redact(strings.TrimSpace(stderr), ""))
	}
	var doc struct {
		PairingCode string `json:"pairing_code"`
		Fingerprint string `json:"server_cert_fingerprint"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.PairingCode == "" || len(doc.Fingerprint) != 64 {
		return "", "", errors.New("pair --json 输出不合法")
	}
	return doc.PairingCode, doc.Fingerprint, nil
}

// redact 把 text 里的 secret 抹掉（secret 为空时原样返回）。判定与日志里的文本都经它，配对码不落进报告。
func redact(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "[配对码]")
}

// waitFor 轮询 cond 直到为 true 或超时；返回耗时与最后一次观察。cond 返回 error 视为暂时失败，继续轮询。
func waitFor(limit time.Duration, cond func() (bool, string, error)) (time.Duration, bool, string) {
	start := time.Now()
	last := ""
	for {
		ok, detail, err := cond()
		if err != nil {
			detail = "错误: " + err.Error()
		}
		last = detail
		if err == nil && ok {
			return time.Since(start), true, last
		}
		if time.Since(start) >= limit {
			return time.Since(start), false, last
		}
		time.Sleep(pollInterval)
	}
}

// median 返回 ds 的中位数（空返回 0）。
func median(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	c := append([]time.Duration(nil), ds...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[len(c)/2]
}

func ms(d time.Duration) string { return fmt.Sprintf("%.0fms", float64(d)/float64(time.Millisecond)) }

// flipHex 改动十六进制串的第一个字符（得到一个合法但错误的指纹 / 配对码前缀）。
func flipHex(s string) string {
	if s == "" {
		return s
	}
	c := byte('0')
	if s[0] == '0' {
		c = '1'
	}
	return string(c) + s[1:]
}

// kernel 是真实 duohelm daemon 与它的 CLI。
type kernelProc struct {
	bin     string
	dataDir string
	env     []string
	proc    *proc
}

// cli 运行 duohelm --data-dir <dir> --json <args…>。
func (k *kernelProc) cli(args ...string) (stdout, stderr string, code int, err error) {
	return runCLI(k.env, cmdTimeout, k.bin, append([]string{"--data-dir", k.dataDir, "--json"}, args...)...)
}

type listedGateway struct {
	GatewayID string `json:"gateway_id"`
	Name      string `json:"name"`
	Addr      string `json:"addr"`
	State     string `json:"state"`
	Enabled   bool   `json:"enabled"`
}

// listGateways 读 duohelm gateway list --json。
func (k *kernelProc) listGateways() ([]listedGateway, error) {
	out, stderr, code, err := k.cli("gateway", "list")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("gateway list 退出码 %d: %s", code, strings.TrimSpace(stderr))
	}
	var doc struct {
		Gateways []listedGateway `json:"gateways"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("gateway list --json 不是 JSON: %w", err)
	}
	return doc.Gateways, nil
}

// onlyGateway 返回唯一的网关；数量不是 1 是错误（探针只配对一个）。
func (k *kernelProc) onlyGateway() (listedGateway, error) {
	gws, err := k.listGateways()
	if err != nil {
		return listedGateway{}, err
	}
	if len(gws) != 1 {
		return listedGateway{}, fmt.Errorf("网关数 = %d，期望 1", len(gws))
	}
	return gws[0], nil
}

// ---- 拉起 ----

// 构建被测二进制：与发布路径一致，纯 Go（CGO_ENABLED=0）。
func buildBinaries(repo, outDir string) (duohelm, gateway string, err error) {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	duohelm = filepath.Join(outDir, "duohelm"+ext)
	gateway = filepath.Join(outDir, "duohelm-gateway"+ext)
	for out, pkg := range map[string]string{duohelm: "./kernel/cmd/duohelm", gateway: "./gateway/cmd/duohelm-gateway"} {
		stdout, stderr, code, err := runBuild(repo, out, pkg)
		if err != nil || code != 0 {
			return "", "", fmt.Errorf("构建 %s 失败（退出码 %d, %v）:\n%s%s", pkg, code, err, stdout, stderr)
		}
	}
	return duohelm, gateway, nil
}

func runBuild(repo, out, pkg string) (stdout, stderr string, code int, err error) {
	env := append(os.Environ(), "CGO_ENABLED=0")
	return runCLIDir(env, repo, 10*time.Minute, "go", "build", "-trimpath", "-o", out, pkg)
}

// moduleRoot 从 start 向上找根模块（module github.com/xiaoapple0/duohelm）的目录。
func moduleRoot(start string) (string, error) {
	dir := start
	for {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			for _, line := range bytes.Split(data, []byte("\n")) {
				if strings.TrimSpace(string(line)) == "module github.com/xiaoapple0/duohelm" {
					return dir, nil
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("找不到根模块 github.com/xiaoapple0/duohelm 的 go.mod（用 -repo 指定仓库根目录）")
		}
		dir = parent
	}
}
