package supervisor

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

func TestNewConfigDefaultsAndValidation(t *testing.T) {
	c, err := newConfig(Options{PluginDir: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if c.HealthInterval != 5*time.Second || c.HealthFailureThreshold != 3 {
		t.Errorf("Health 默认值 = %v / %d，期望 5s / 3", c.HealthInterval, c.HealthFailureThreshold)
	}
	if c.BackoffInitial != time.Second || c.BackoffMax != 30*time.Second {
		t.Errorf("退避默认值 = %v / %v，期望 1s / 30s", c.BackoffInitial, c.BackoffMax)
	}
	if c.StableWindow != 60*time.Second || c.MaxConsecutiveFailures != 5 {
		t.Errorf("稳定窗口/上限默认值 = %v / %d，期望 60s / 5", c.StableWindow, c.MaxConsecutiveFailures)
	}
	if c.LogLineMax != 64<<10 {
		t.Errorf("LogLineMax 默认值 = %d，期望 64KB", c.LogLineMax)
	}
	if c.Transport != pluginipc.TransportTCP {
		t.Errorf("Transport 默认值 = %q，期望 tcp", c.Transport)
	}
	if c.builder == nil || c.logger == nil || c.KernelContracts == nil || c.GOOS != runtime.GOOS {
		t.Errorf("默认的 builder / logger / 契约表 / GOOS 没有填充：%+v", c)
	}

	bad := map[string]Options{
		"空 PluginDir":   {},
		"纯空白 PluginDir": {PluginDir: "  "},
		"负的退避":          {PluginDir: "x", BackoffInitial: -1},
		"负的稳定窗口":        {PluginDir: "x", StableWindow: -1},
		"负的阈值":          {PluginDir: "x", HealthFailureThreshold: -1},
		"负的上限":          {PluginDir: "x", MaxConsecutiveFailures: -1},
		"负的行长度":         {PluginDir: "x", LogLineMax: -1},
		"未知传输":          {PluginDir: "x", Transport: "pigeon"},
	}
	for name, o := range bad {
		if _, err := newConfig(o); err == nil {
			t.Errorf("%s：期望 fail closed 返回错误", name)
		}
	}
}

func TestBackoffDelaySequence(t *testing.T) {
	c, err := newConfig(Options{PluginDir: "x"})
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i, w := range want {
		if got := c.backoffDelay(i + 1); got != w*time.Second {
			t.Errorf("第 %d 次失败后的退避 = %v，期望 %v", i+1, got, w*time.Second)
		}
	}
	// 极大的失败次数与极大的起点都不得溢出成负数或 0。
	if got := c.backoffDelay(100000); got != 30*time.Second {
		t.Errorf("backoffDelay(100000) = %v，期望封顶 30s", got)
	}
	big, _ := newConfig(Options{PluginDir: "x", BackoffInitial: time.Duration(1 << 62), BackoffMax: time.Duration(1<<63 - 1)})
	for n := 1; n < 10; n++ {
		if got := big.backoffDelay(n); got <= 0 {
			t.Fatalf("起点很大时 backoffDelay(%d) 溢出为 %v", n, got)
		}
	}
	// 上限小于起点时取起点，不能比起点还短。
	odd, _ := newConfig(Options{PluginDir: "x", BackoffInitial: 5 * time.Second, BackoffMax: time.Second})
	if got := odd.backoffDelay(3); got != 5*time.Second {
		t.Errorf("BackoffMax < BackoffInitial 时退避 = %v，期望 5s", got)
	}
}

func mustManifest(t *testing.T, toml string) *manifest.Manifest {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, manifest.FileName), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTimeoutsFromManifestAndOverrides(t *testing.T) {
	m := mustManifest(t, fixtureManifest)
	c, _ := newConfig(Options{PluginDir: "x"})
	got := c.timeouts(m)
	if got.handshake != 5*time.Second || got.health != 2*time.Second || got.shutdown != 5*time.Second {
		t.Errorf("清单省略 [timeouts] 时应取内核默认 5s/2s/5s，实际 %+v", got)
	}
	// Options 覆盖值优先，但不能超过内核上限。
	c, _ = newConfig(Options{PluginDir: "x", HandshakeTimeout: 40 * time.Millisecond, HealthTimeout: time.Hour, ShutdownTimeout: time.Hour})
	got = c.timeouts(m)
	if got.handshake != 40*time.Millisecond {
		t.Errorf("handshake 覆盖值 = %v，期望 40ms", got.handshake)
	}
	if got.health != time.Duration(manifest.MaxHealthMS)*time.Millisecond || got.shutdown != time.Duration(manifest.MaxShutdownMS)*time.Millisecond {
		t.Errorf("超过上限的覆盖值应被截到内核上限，实际 %+v", got)
	}
	// 清单声明的值同样不超过上限，且被采用。
	m2 := mustManifest(t, fixtureManifest+"\n[timeouts]\nhandshake_ms = 1234\n")
	c, _ = newConfig(Options{PluginDir: "x"})
	if got := c.timeouts(m2).handshake; got != 1234*time.Millisecond {
		t.Errorf("清单声明的 handshake_ms = 1234 应被采用，实际 %v", got)
	}
}

// ---------------------------------------------------------------------------
// 日志管道

func collect(t *testing.T, input string, max int, secret string) (lines []string, truncs []bool) {
	t.Helper()
	pump(strings.NewReader(input), max, secret, func(l string, tr bool) {
		lines = append(lines, l)
		truncs = append(truncs, tr)
	})
	return lines, truncs
}

func TestPumpSplitsLinesAndKeepsTail(t *testing.T) {
	lines, _ := collect(t, "a\r\nb\n\nc", 100, "")
	if got := strings.Join(lines, "|"); got != "a|b||c" {
		t.Errorf("行切分 = %q，期望 a|b||c（含空行与无换行的尾行）", got)
	}
}

func TestPumpTruncatesLongLineAndKeepsReading(t *testing.T) {
	long := strings.Repeat("A", 1<<20) // 远超 max，且跨多个读缓冲
	lines, truncs := collect(t, long+"\nnext\n", 64, "")
	if len(lines) != 2 {
		t.Fatalf("超长行之后必须继续读到后续行，实际 %d 行：%q", len(lines), lines)
	}
	if len(lines[0]) != 64 || !truncs[0] {
		t.Errorf("超长行应被截到 64 字节并标记 truncated，实际 len=%d truncated=%v", len(lines[0]), truncs[0])
	}
	if lines[1] != "next" || truncs[1] {
		t.Errorf("后续行 = %q (truncated=%v)，期望 next", lines[1], truncs[1])
	}
}

func TestPumpTruncatesOnRuneBoundary(t *testing.T) {
	lines, _ := collect(t, strings.Repeat("汉", 100)+"\n", 10, "") // 每个汉字 3 字节
	if !utf8.ValidString(lines[0]) {
		t.Errorf("截断点切在 UTF-8 字符中间：%q", lines[0])
	}
	if len(lines[0]) > 10 {
		t.Errorf("截断后长度 %d 超过上限 10", len(lines[0]))
	}
}

func TestPumpRedactsSecret(t *testing.T) {
	const secret = "s3cr3t-token-value-0123456789abcdefghijklm"
	lines, _ := collect(t, "before "+secret+" after "+secret+"\n", 1000, secret)
	if got := lines[0]; got != "before [REDACTED] after [REDACTED]" {
		t.Errorf("脱敏结果 = %q", got)
	}
}

// 回归：Token 恰好跨过截断边界时，不能留下半截明文（脱敏要在截断之前做，且丢弃的字节里可能含有 Token 的后半截）。
func TestPumpRedactsSecretAcrossTruncationBoundary(t *testing.T) {
	const secret = "s3cr3t-token-value-0123456789abcdefghijklm"
	const max = 64
	for offset := 0; offset <= max+len(secret); offset++ {
		input := strings.Repeat("A", offset) + secret + strings.Repeat("B", 50) + "\n"
		lines, _ := collect(t, input, max, secret)
		if len(lines) != 1 {
			t.Fatalf("offset=%d：期望 1 行，实际 %d", offset, len(lines))
		}
		got := lines[0]
		if len(got) > max {
			t.Fatalf("offset=%d：长度 %d 超过 %d", offset, len(got), max)
		}
		// 任何长度 >= 4 的 Token 前缀都不得出现在输出末尾（半截明文）。
		for n := 4; n < len(secret); n++ {
			if strings.HasSuffix(got, secret[:n]) {
				t.Fatalf("offset=%d：输出末尾泄露了 Token 前 %d 字节：%q", offset, n, got)
			}
		}
		if strings.Contains(got, secret) {
			t.Fatalf("offset=%d：输出含完整 Token：%q", offset, got)
		}
	}
}

func TestPumpDrainsEverythingEvenIfEmitIsSlow(t *testing.T) {
	// 读取方必须读到 EOF，哪怕单行超长且没有换行：否则子进程会卡在写管道上。
	r := io.MultiReader(strings.NewReader(strings.Repeat("x", 300000)), strings.NewReader(strings.Repeat("y", 300000)))
	var n int
	pump(r, 16, "", func(string, bool) { n++ })
	if n != 1 {
		t.Errorf("无换行的超长输入应只产生 1 条（截断）记录，实际 %d", n)
	}
}

func TestRedactEmptySecretIsNoop(t *testing.T) {
	if got := redact("abc", ""); got != "abc" {
		t.Errorf("空 secret 不应改变文本（空串匹配每个位置），实际 %q", got)
	}
	if got := trimPartialSecret("abc", ""); got != "abc" {
		t.Errorf("空 secret 的 trimPartialSecret = %q", got)
	}
}

// ---------------------------------------------------------------------------
// 握手校验

func okResponse() *pluginv1.HandshakeResponse {
	return &pluginv1.HandshakeResponse{
		PluginId: testPluginID, PluginVersion: testPluginVersion, ContractVersion: manifest.LifecycleContract,
		ContractVersions: map[string]string{"duohelm.plugin.v1": "1.0.0", "duohelm.echo.v1": "1.2.3"},
	}
}

func TestValidateHandshake(t *testing.T) {
	m := mustManifest(t, fixtureManifest)
	kernel := manifest.KernelContracts()
	cases := []struct {
		name    string
		mutate  func(*pluginv1.HandshakeResponse)
		wantErr string // 空表示应通过
	}{
		{"全部相符", func(*pluginv1.HandshakeResponse) {}, ""},
		{"插件多报契约被忽略", func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.extra.v1"] = "7.7.7" }, ""},
		{"plugin_id 不符", func(r *pluginv1.HandshakeResponse) { r.PluginId = "cn.evil" }, "plugin_id"},
		{"plugin_id 为空", func(r *pluginv1.HandshakeResponse) { r.PluginId = "" }, "plugin_id"},
		{"plugin_version 不符", func(r *pluginv1.HandshakeResponse) { r.PluginVersion = "0.1.1" }, "plugin_version"},
		{"contract_version 不符", func(r *pluginv1.HandshakeResponse) { r.ContractVersion = "duohelm.plugin.v2" }, "contract_version"},
		{"漏报清单声明的契约", func(r *pluginv1.HandshakeResponse) { delete(r.ContractVersions, "duohelm.echo.v1") }, "没有报告"},
		{"契约表为空", func(r *pluginv1.HandshakeResponse) { r.ContractVersions = nil }, "没有报告"},
		{"契约版本不是 SemVer", func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "latest" }, "不合法"},
		{"契约版本为空串", func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "" }, "不合法"},
		{"契约大版本不符", func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "2.0.0" }, "大版本"},
		{"契约大版本低于清单要求（0.9.0）", func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "0.9.0" }, "大版本"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := okResponse()
			tc.mutate(r)
			err := validateHandshake(m, kernel, r)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("期望通过，实际错误：%v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("期望校验失败（含 %q），实际通过", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("错误 %q 不含 %q", err, tc.wantErr)
			}
		})
	}
	if err := validateHandshake(m, kernel, nil); err == nil {
		t.Error("nil 响应必须失败（fail closed）")
	}
	// 清单要求 ^1.2、插件只实现 1.1：次版本不足。
	m12 := mustManifest(t, strings.Replace(fixtureManifest, `"duohelm.echo.v1 ^1.0"`, `"duohelm.echo.v1 ^1.2"`, 1))
	k := map[string]manifest.SemVer{"duohelm.plugin.v1": {Major: 1}, "duohelm.echo.v1": {Major: 1, Minor: 5}}
	r := okResponse()
	r.ContractVersions["duohelm.echo.v1"] = "1.1.0"
	if err := validateHandshake(m12, k, r); err == nil || !strings.Contains(err.Error(), "低于清单要求") {
		t.Errorf("次版本不足应失败，实际 %v", err)
	}
	// 内核没有登记的契约：即使插件声称实现也不通过。
	if err := validateHandshake(m, map[string]manifest.SemVer{"duohelm.plugin.v1": {Major: 1}}, okResponse()); err == nil {
		t.Error("内核未登记的契约必须失败")
	}
}

func TestHandshakeRequestCarriesKernelContracts(t *testing.T) {
	req := handshakeRequest("1.2.3", manifest.KernelContracts())
	if req.GetContractVersion() != manifest.LifecycleContract || req.GetKernelVersion() != "1.2.3" {
		t.Errorf("请求头字段不对：%+v", req)
	}
	if got := req.GetKernelContracts()["duohelm.echo.v1"]; got != "1.0.0" {
		t.Errorf("kernel_contracts[echo] = %q，期望 1.0.0", got)
	}
	for _, name := range []string{"duohelm.marketdata.realtime.v1", "duohelm.marketdata.history.v1"} {
		if got := req.GetKernelContracts()[name]; got != "1.0.0" {
			t.Errorf("kernel_contracts[%s] = %q，期望 1.0.0", name, got)
		}
	}
}

// ---------------------------------------------------------------------------
// 默认命令构造器

func TestDefaultCommandBuilder(t *testing.T) {
	m := mustManifest(t, fixtureManifest)

	t.Run("解释器不存在是永久错误并提示 uv sync", func(t *testing.T) {
		_, err := DefaultCommandBuilder(LaunchSpec{PluginDir: t.TempDir(), Manifest: m})
		if err == nil || !isPermanent(err) {
			t.Fatalf("期望永久错误，实际 %v", err)
		}
		if !strings.Contains(err.Error(), "uv sync") {
			t.Errorf("错误应提示先执行 uv sync：%v", err)
		}
	})
	t.Run("清单为空是永久错误", func(t *testing.T) {
		if _, err := DefaultCommandBuilder(LaunchSpec{PluginDir: t.TempDir()}); !isPermanent(err) {
			t.Fatalf("期望永久错误，实际 %v", err)
		}
	})
	t.Run("解释器路径是目录是永久错误", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(venvPython(dir, runtime.GOOS), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := DefaultCommandBuilder(LaunchSpec{PluginDir: dir, Manifest: m}); !isPermanent(err) {
			t.Fatalf("期望永久错误，实际 %v", err)
		}
	})
	t.Run("构造 .venv 内的 python -m entrypoint 且 Dir 为插件目录", func(t *testing.T) {
		dir := t.TempDir()
		py := venvPython(dir, runtime.GOOS)
		if err := os.MkdirAll(filepath.Dir(py), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(py, []byte("stub"), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd, err := DefaultCommandBuilder(LaunchSpec{PluginDir: dir, Manifest: m})
		if err != nil {
			t.Fatal(err)
		}
		wantPy, _ := filepath.Abs(py)
		if cmd.Path != wantPy && cmd.Args[0] != wantPy {
			t.Errorf("命令 = %v，期望解释器 %s", cmd.Args, wantPy)
		}
		if got := strings.Join(cmd.Args[1:], " "); got != "-m duohelm_sim_echo" {
			t.Errorf("参数 = %q，期望 -m duohelm_sim_echo（不经 uv run）", got)
		}
		if cmd.Dir != dir {
			t.Errorf("cmd.Dir = %q，期望插件目录 %q", cmd.Dir, dir)
		}
		if cmd.Stdout != nil || cmd.Stderr != nil || cmd.Stdin != nil || cmd.SysProcAttr != nil {
			t.Error("构造器不得设置 Stdin / Stdout / Stderr / SysProcAttr")
		}
	})
	t.Run("venvPython 路径随平台", func(t *testing.T) {
		if got := venvPython("p", "windows"); got != filepath.Join("p", ".venv", "Scripts", "python.exe") {
			t.Errorf("windows 路径 = %q", got)
		}
		if got := venvPython("p", "linux"); got != filepath.Join("p", ".venv", "bin", "python") {
			t.Errorf("linux 路径 = %q", got)
		}
	})
}

func TestPermanentClassification(t *testing.T) {
	base := errors.New("x")
	if isPermanent(base) || !isPermanent(permanent(base)) || !isPermanent(errors.Join(base, permanent(base))) {
		t.Error("isPermanent 判定不符")
	}
	if permanent(nil) != nil {
		t.Error("permanent(nil) 应为 nil")
	}
	if !errors.Is(permanent(base), base) {
		t.Error("permanent 必须保留原错误链")
	}
}
