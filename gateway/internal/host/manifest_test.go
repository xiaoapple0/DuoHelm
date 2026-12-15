package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 仓库里真实的 sim-echo 清单必须能被宿主加载：这一项不需要 .venv。
func TestLoadManifestRealSimEcho(t *testing.T) {
	m, err := LoadManifest(simEchoDir(t))
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.PluginID != simEchoID || m.Version != "0.1.0" || m.Entrypoint != "duohelm_sim_echo" {
		t.Errorf("清单 = %+v", m)
	}
	want := map[string]ContractReq{
		lifecycleContract: {Name: lifecycleContract, Major: 1, Minor: 0},
		"duohelm.echo.v1": {Name: "duohelm.echo.v1", Major: 1, Minor: 0},
	}
	if len(m.Contracts) != len(want) {
		t.Fatalf("契约 = %+v", m.Contracts)
	}
	for _, c := range m.Contracts {
		if want[c.Name] != c {
			t.Errorf("契约 %+v 不符，期望 %+v", c, want[c.Name])
		}
	}
}

func writeManifest(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ManifestFileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// replaceLine 把 fakeManifest 里以 prefix 开头的那一行整行替换。
func replaceLine(t *testing.T, prefix, line string) string {
	t.Helper()
	var out []string
	hit := false
	for _, l := range strings.Split(fakeManifest, "\n") {
		if strings.HasPrefix(l, prefix) {
			hit = true
			l = line
		}
		out = append(out, l)
	}
	if !hit {
		t.Fatalf("fakeManifest 里没有以 %q 开头的行", prefix)
	}
	return strings.Join(out, "\n")
}

func TestLoadManifestRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"缺 id", replaceLine(t, "id =", ""), "plugin.id 必填"},
		{"非法 id", replaceLine(t, "id =", `id = "Not_Reverse"`), "反向域名"},
		{"缺 version", replaceLine(t, "version =", ""), "plugin.version 必填"},
		{"runtime 不是 python", replaceLine(t, "runtime =", `runtime = "node"`), "plugin.runtime 必须是"},
		{"缺 entrypoint", replaceLine(t, "entrypoint =", ""), "plugin.entrypoint 必填"},
		{"entrypoint 是命令行参数", replaceLine(t, "entrypoint =", `entrypoint = "-c"`), "Python 模块名"},
		{"entrypoint 带空格", replaceLine(t, "entrypoint =", `entrypoint = "a b"`), "Python 模块名"},
		{"entrypoint 带路径", replaceLine(t, "entrypoint =", `entrypoint = "a/b"`), "Python 模块名"},
		{"entrypoint 以点结尾", replaceLine(t, "entrypoint =", `entrypoint = "a."`), "Python 模块名"},
		{"缺 [plugin]", "", "plugin.id 必填"},
		{"TOML 语法错误", "[plugin\n", "解析插件清单"},
		{"重复键", fakeManifest + "\n[plugin]\nid = \"x\"\n", "解析插件清单"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadManifest(writeManifest(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v，应含 %q", err, tc.want)
			}
		})
	}
}

func TestParseContracts(t *testing.T) {
	ok := func(specs ...string) []ContractReq {
		t.Helper()
		reqs, err := parseContracts(specs)
		if err != nil {
			t.Fatalf("parseContracts(%q): %v", specs, err)
		}
		return reqs
	}
	if r := ok("duohelm.plugin.v1"); len(r) != 1 || r[0].Major != 1 || r[0].Minor != 0 {
		t.Errorf("省略范围应等价于 ^1.0：%+v", r)
	}
	if r := ok("duohelm.plugin.v1 ^1.3", "duohelm.echo.v2 ^2.1"); r[0].Minor != 3 || r[1].Major != 2 || r[1].Minor != 1 {
		t.Errorf("解析结果 = %+v", r)
	}
	for _, specs := range [][]string{
		nil,
		{"duohelm.echo.v1 ^1.0"}, // 缺主生命周期契约
		{"duohelm.plugin.v1 ^1.0", "duohelm.plugin.v1 ^1.0"}, // 重复
		{"duohelm.plugin.v1 ~1.0"},                           // 不支持的范围
		{"duohelm.plugin.v1 >=1.0"},
		{"duohelm.plugin.v1 ^1"},
		{"duohelm.plugin.v1 ^1.0.0"},
		{"duohelm.plugin.v1 ^2.0"},   // 与契约名的主版本不一致
		{"duohelm.plugin.v1 ^1.01"},  // 前导零
		{"duohelm.plugin.v1 ^1.-1"},  // 负号
		{"duohelm.plugin.v1 ^1.0 x"}, // 多余字段
		{" duohelm.plugin.v1"},
		{"plugin"},
		{""},
	} {
		if _, err := parseContracts(specs); err == nil {
			t.Errorf("parseContracts(%q) 应失败", specs)
		}
	}
}

func TestLoadManifestRejectsNonRegularFile(t *testing.T) {
	sb := testsandbox.New(t)
	asDir := filepath.Join(sb.Root, "dir-manifest")
	if err := os.MkdirAll(filepath.Join(asDir, ManifestFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(asDir); err == nil || !strings.Contains(err.Error(), "不是普通文件") {
		t.Errorf("目录形式的清单应被拒绝：%v", err)
	}
	if _, err := LoadManifest(filepath.Join(sb.Root, "absent")); err == nil {
		t.Error("清单不存在应报错")
	}
	big := writeManifest(t, fakeManifest+"\n# "+strings.Repeat("x", maxManifestSize))
	if _, err := LoadManifest(big); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Errorf("超限清单应被拒绝：%v", err)
	}
}

func TestLoadManifestRejectsSymlink(t *testing.T) {
	sb := testsandbox.New(t)
	real := writeManifest(t, fakeManifest)
	dir := filepath.Join(sb.Root, "link-plugin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, ManifestFileName), filepath.Join(dir, ManifestFileName)); err != nil {
		t.Skipf("本环境不能创建符号链接（Windows 需要开发者模式或管理员权限）: %v", err)
	}
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "不是普通文件") {
		t.Errorf("符号链接清单应被拒绝：%v", err)
	}
}

func TestParseSemVerMajorMinor(t *testing.T) {
	for s, want := range map[string][2]uint32{"1.0.0": {1, 0}, "1.12.3": {1, 12}, "2.0.0-rc.1": {2, 0}, "1.2.3+build.5": {1, 2}} {
		maj, min, err := parseSemVerMajorMinor(s)
		if err != nil || maj != want[0] || min != want[1] {
			t.Errorf("parseSemVerMajorMinor(%q) = %d.%d, %v", s, maj, min, err)
		}
	}
	for _, s := range []string{"", "1", "1.0", "1.0.0.0", "v1.0.0", "01.0.0", "1.00.0", "1.0.00", "1.0.0-", "1.0.0 ", "-1.0.0", "1.0.0\n", "99999999999.0.0"} {
		if _, _, err := parseSemVerMajorMinor(s); err == nil {
			t.Errorf("parseSemVerMajorMinor(%q) 应失败", s)
		}
	}
}

func TestValidateHandshake(t *testing.T) {
	m, err := LoadManifest(writeManifest(t, fakeManifest))
	if err != nil {
		t.Fatal(err)
	}
	good := func() *pluginv1.HandshakeResponse {
		return &pluginv1.HandshakeResponse{
			PluginId: testPluginID, PluginVersion: testPluginVersion, ContractVersion: lifecycleContract,
			ContractVersions: map[string]string{lifecycleContract: "1.0.0", "duohelm.echo.v1": "1.4.2", "duohelm.extra.v1": "9.9.9"},
		}
	}
	if err := validateHandshake(m, good()); err != nil {
		t.Fatalf("合法握手被拒：%v", err)
	}
	if err := validateHandshake(m, nil); err == nil {
		t.Error("空响应应被拒绝")
	}
	for name, mut := range map[string]func(*pluginv1.HandshakeResponse){
		"id 不符":         func(r *pluginv1.HandshakeResponse) { r.PluginId = "cn.other.x" },
		"id 为空":         func(r *pluginv1.HandshakeResponse) { r.PluginId = "" },
		"版本不符":          func(r *pluginv1.HandshakeResponse) { r.PluginVersion = "0.2.1" },
		"主契约名不符":        func(r *pluginv1.HandshakeResponse) { r.ContractVersion = "duohelm.plugin.v2" },
		"漏报契约":          func(r *pluginv1.HandshakeResponse) { delete(r.ContractVersions, "duohelm.echo.v1") },
		"契约版本非法":        func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "1.x" },
		"契约大版本不符":       func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "2.0.0" },
		"主契约大版本不符":      func(r *pluginv1.HandshakeResponse) { r.ContractVersions[lifecycleContract] = "0.9.0" },
		"契约 map 为空":     func(r *pluginv1.HandshakeResponse) { r.ContractVersions = nil },
		"契约版本带前导零":      func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "01.0.0" },
		"契约版本带换行":       func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "1.0.0\n" },
		"契约版本只有 v 前缀":   func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "v1.0.0" },
		"契约版本溢出 uint32": func(r *pluginv1.HandshakeResponse) { r.ContractVersions["duohelm.echo.v1"] = "1.99999999999.0" },
	} {
		t.Run(name, func(t *testing.T) {
			r := good()
			mut(r)
			if err := validateHandshake(m, r); err == nil {
				t.Error("应被拒绝")
			}
		})
	}
	// 次版本低于清单要求：把需求提高到 ^1.5 再校验 1.4.2。
	m2 := *m
	m2.Contracts = []ContractReq{{Name: lifecycleContract, Major: 1}, {Name: "duohelm.echo.v1", Major: 1, Minor: 5}}
	if err := validateHandshake(&m2, good()); err == nil || !strings.Contains(err.Error(), "低于清单要求") {
		t.Errorf("次版本不足应被拒绝：%v", err)
	}
	// 网关没有登记的契约：清单声明了它，也必须拒绝（网关只转发它登记的契约）。
	m3 := *m
	m3.Contracts = append([]ContractReq{{Name: "duohelm.extra.v1", Major: 1}}, m.Contracts...)
	if err := validateHandshake(&m3, good()); err == nil || !strings.Contains(err.Error(), "网关不支持契约") {
		t.Errorf("网关未登记的契约应被拒绝：%v", err)
	}
}
