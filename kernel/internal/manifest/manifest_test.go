package manifest

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestParseValid(t *testing.T) {
	m := mustParse(t, validTOML)
	if m.Plugin.ID != "cn.duohelm.sim.echo" || m.Plugin.Name != "模拟回声插件" || m.Plugin.Version != "0.1.0" {
		t.Errorf("[plugin] 基本字段解析错误：%+v", m.Plugin)
	}
	if m.Plugin.Kind != KindInfrastructure || m.Plugin.Tier != 2 || m.Plugin.Runtime != RuntimePython || m.Plugin.Entrypoint != "duohelm_sim_echo" {
		t.Errorf("[plugin] 类型字段解析错误：%+v", m.Plugin)
	}
	if m.Plugin.RequiresPython == nil || *m.Plugin.RequiresPython != ">=3.11" {
		t.Errorf("requires-python 解析错误：%v", m.Plugin.RequiresPython)
	}
	if len(m.Plugin.Contracts) != 2 {
		t.Errorf("contracts = %v", m.Plugin.Contracts)
	}
	if got := strings.Join(m.Platform.Native, ","); got != "windows,macos,linux" || m.Platform.Gateway {
		t.Errorf("[platform] 解析错误：%+v", m.Platform)
	}
	if m.Timeouts.HandshakeMS == nil || *m.Timeouts.HandshakeMS != 5000 || *m.Timeouts.HealthMS != 2000 || *m.Timeouts.ShutdownMS != 5000 {
		t.Errorf("[timeouts] 解析错误：%+v", m.Timeouts)
	}
}

func TestParseMinimalOmitsOptionalParts(t *testing.T) {
	const src = `
[plugin]
id = "cn.duohelm.min"
name = "最小"
version = "1.2.3-rc.1"
kind = "feature"
tier = 3
contracts = ["duohelm.plugin.v1"]
runtime = "python"
entrypoint = "pkg.mod"

[platform]
native = ["linux"]
`
	m := mustParse(t, src)
	if m.Plugin.RequiresPython != nil {
		t.Errorf("省略 requires-python 应为 nil，实际 %q", *m.Plugin.RequiresPython)
	}
	if m.Platform.Gateway || len(m.Permissions.Network)+len(m.Permissions.Secrets)+len(m.Permissions.Config) != 0 {
		t.Errorf("省略的可选项应取默认空值：%+v %+v", m.Platform, m.Permissions)
	}
	if m.Timeouts.HandshakeMS != nil || m.Timeouts.HealthMS != nil || m.Timeouts.ShutdownMS != nil {
		t.Errorf("省略的 [timeouts] 应保持 nil：%+v", m.Timeouts)
	}
	want := EffectiveTimeouts{Handshake: 5 * time.Second, Health: 2 * time.Second, Shutdown: 5 * time.Second}
	if got := m.EffectiveTimeouts(); got != want {
		t.Errorf("省略 timeouts 应取内核默认 %+v，实际 %+v", want, got)
	}
}

func TestUnknownKeysRejected(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"plugin 未知键", mutate(t, `runtime = "python"`, "runtime = \"python\"\nextra = 1"), "extra"},
		{"platform 未知键", mutate(t, "gateway = false", "gateway = false\nfoo = true"), "foo"},
		{"permissions 未知键", mutate(t, "config = []", "config = []\nfiles = []"), "files"},
		{"timeouts 未知键", mutate(t, "shutdown_ms = 5000", "shutdown_ms = 5000\nstart_ms = 1"), "start_ms"},
		{"顶层未知表", validTOML + "\n[ui]\ntitle = \"x\"\n", "ui"},
		{"后续里程碑的 [gateway.guard]", validTOML + "\n[gateway.guard]\nrate = 1\n", "gateway"},
		{"后续里程碑的 [requires]", validTOML + "\n[requires]\nplugins = []\n", "requires"},
		{"顶层未知标量", "stray = 1\n" + validTOML, "stray"},
		// go-toml 把键映射到字段时不区分大小写，必须由 checkKeys 兜住。
		{"键名大小写写错", mutate(t, `kind = "infrastructure"`, `Kind = "infrastructure"`), "区分大小写"},
		{"表名大小写写错", mutate(t, "[platform]", "[PLATFORM]"), "区分大小写"},
		{"连字符键写成下划线", mutate(t, "requires-python", "requires_python"), "requires_python"},
		{"仅大小写不同的重复键", mutate(t, `tier = 2`, "tier = 2\nTIER = 1"), "TIER"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { mustReject(t, c.src, c.want) })
	}
}

func TestMalformedTOMLRejected(t *testing.T) {
	cases := []struct{ name, src string }{
		{"空输入", ""},
		{"只有空白", "  \n\n"},
		{"重复键", mutate(t, `tier = 2`, "tier = 2\ntier = 1")},
		{"重复表", validTOML + "\n[timeouts]\nhealth_ms = 1\n"},
		{"点号键重定义已声明的表", validTOML + "\nplugin.extra = 1\n"},
		{"点号键与表头重复定义同一键", "plugin.id = \"cn.a.b\"\n" + validTOML},
		{"重复的 plugin 表头（相隔其他表）", validTOML + "\n[plugin]\nid = \"cn.duohelm.other\"\n"},
		{"语法错误", "[plugin\nid = 1"},
		{"NUL 字符", validTOML + "\x00"},
		{"表被写成数组表", mutate(t, "[platform]", "[[platform]]")},
		{"plugin 是标量", "plugin = 1\n"},
		{"字符串写成整数", mutate(t, `id = "cn.duohelm.sim.echo"`, "id = 7")},
		{"tier 写成字符串", mutate(t, "tier = 2", `tier = "2"`)},
		{"tier 写成浮点", mutate(t, "tier = 2", "tier = 2.0")},
		{"native 写成字符串", mutate(t, `native = ["windows", "macos", "linux"]`, `native = "linux"`)},
		{"gateway 写成字符串", mutate(t, "gateway = false", `gateway = "false"`)},
		{"timeout 写成字符串", mutate(t, "health_ms = 2000", `health_ms = "2000"`)},
		{"timeout 超 int64", mutate(t, "health_ms = 2000", "health_ms = 99999999999999999999")},
		{"contracts 含非字符串", mutate(t, `"duohelm.echo.v1 ^1.0",`, "1,")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { mustReject(t, c.src, "") })
	}
}

func TestParseToleratesBOMAndCRLF(t *testing.T) {
	mustParse(t, "\xef\xbb\xbf"+validTOML)
	mustParse(t, strings.ReplaceAll(validTOML, "\n", "\r\n"))
}

func TestParseRejectsOversize(t *testing.T) {
	mustReject(t, validTOML+"\n# "+strings.Repeat("x", MaxFileSize)+"\n", "上限")
}

func TestRequiredFieldsMissingOrEmpty(t *testing.T) {
	// 字符串型必填字段：缺失与显式空串都必须被拒绝。
	strCases := []struct{ key, line string }{
		{"id", `id = "cn.duohelm.sim.echo"`},
		{"name", `name = "模拟回声插件"`},
		{"version", `version = "0.1.0"`},
		{"kind", `kind = "infrastructure"`},
		{"runtime", `runtime = "python"`},
		{"entrypoint", `entrypoint = "duohelm_sim_echo"`},
	}
	for _, c := range strCases {
		t.Run(c.key+" 缺失", func(t *testing.T) { mustReject(t, mutate(t, c.line, ""), "plugin."+c.key) })
		t.Run(c.key+" 空串", func(t *testing.T) { mustReject(t, mutate(t, c.line, c.key+` = ""`), "plugin."+c.key) })
	}
	t.Run("tier 缺失", func(t *testing.T) { mustReject(t, mutate(t, "tier = 2", ""), "plugin.tier") })
	t.Run("name 仅半角空格", func(t *testing.T) {
		mustReject(t, mutate(t, `name = "模拟回声插件"`, `name = "   "`), "plugin.name")
	})
	t.Run("name 仅全角空格", func(t *testing.T) {
		mustReject(t, mutate(t, `name = "模拟回声插件"`, `name = "　"`), "plugin.name")
	})
	t.Run("name 空格加制表符", func(t *testing.T) {
		mustReject(t, mutate(t, `name = "模拟回声插件"`, `name = "  \t "`), "plugin.name")
	})
	t.Run("name 含控制字符", func(t *testing.T) {
		mustReject(t, mutate(t, `name = "模拟回声插件"`, `name = "a\u0007b"`), "plugin.name")
	})
	t.Run("contracts 缺失", func(t *testing.T) { mustReject(t, mutate(t, contractsBlock, ""), "plugin.contracts") })
	t.Run("contracts 为空数组", func(t *testing.T) { mustReject(t, mutate(t, contractsBlock, "contracts = []\n"), "plugin.contracts") })
	t.Run("[platform] 缺失", func(t *testing.T) {
		mustReject(t, mutate(t, "[platform]\nnative = [\"windows\", \"macos\", \"linux\"]\ngateway = false\n", ""), "platform.native")
	})
	t.Run("[plugin] 缺失", func(t *testing.T) {
		mustReject(t, "[platform]\nnative = [\"linux\"]\n", "plugin.id")
	})
}

func TestPluginIDFormat(t *testing.T) {
	for _, ok := range []string{"cn.duohelm.sim.echo", "a.b", "a1.b-c", "x.y-z.w9"} {
		mustParse(t, mutate(t, `"cn.duohelm.sim.echo"`, `"`+ok+`"`))
	}
	for _, bad := range []string{"singlelabel", "Cn.duohelm", ".a.b", "a..b", "a.b.", "a-b.c", "a b.c", "a_b.c", "中文.域名", "a.B"} {
		t.Run(bad, func(t *testing.T) { mustReject(t, mutate(t, `"cn.duohelm.sim.echo"`, `"`+bad+`"`), "plugin.id") })
	}
	// 末尾换行：Go 的 `$` 不像 Python 会放过它。
	mustReject(t, mutate(t, `id = "cn.duohelm.sim.echo"`, `id = "cn.duohelm.sim.echo\n"`), "plugin.id")
}

func TestVersionSemVer(t *testing.T) {
	for _, ok := range []string{"0.0.0", "1.2.3", "10.20.30", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-0.3.7", "1.0.0-x-y-z", "4294967295.0.0"} {
		mustParse(t, mutate(t, `"0.1.0"`, `"`+ok+`"`))
	}
	for _, bad := range []string{"1", "1.2", "v1.2.3", "01.2.3", "1.02.3", "1.2.03", "1.2.3.4", "1.2.3-", "1.2.3-a..b", "1.2.3-01", "1.2.3+build", "1.2.3-rc.1+b", "-1.2.3", "1.2.x", " 1.2.3", "1.2.3 ", "4294967296.0.0", "99999999999999999999.0.0"} {
		t.Run(bad, func(t *testing.T) { mustReject(t, mutate(t, `"0.1.0"`, `"`+bad+`"`), "plugin.version") })
	}
}

func TestKindTierMatrix(t *testing.T) {
	with := func(kind, tier string) string {
		return strings.Replace(mutate(t, "tier = 2", "tier = "+tier), `kind = "infrastructure"`, `kind = "`+kind+`"`, 1)
	}
	infra := map[string]bool{"0": false, "1": true, "2": true, "3": false, "4": false, "-1": false}
	feature := map[string]bool{"0": false, "1": false, "2": true, "3": true, "4": false, "-1": false}
	for kind, matrix := range map[string]map[string]bool{KindInfrastructure: infra, KindFeature: feature} {
		for tier, ok := range matrix {
			t.Run(kind+" tier="+tier, func(t *testing.T) {
				if ok {
					mustParse(t, with(kind, tier))
				} else {
					mustReject(t, with(kind, tier), "plugin.tier")
				}
			})
		}
	}
	t.Run("未知 kind", func(t *testing.T) { mustReject(t, mutate(t, `"infrastructure"`, `"sandbox"`), "plugin.kind") })
	t.Run("kind 大小写", func(t *testing.T) { mustReject(t, mutate(t, `"infrastructure"`, `"Infrastructure"`), "plugin.kind") })
}

func TestFeatureRestrictions(t *testing.T) {
	feature := strings.Replace(validTOML, `kind = "infrastructure"`, `kind = "feature"`, 1)
	mustParse(t, feature) // 基线：feature + tier 2 + 空 secrets/network + gateway=false 合法
	t.Run("非空 secrets", func(t *testing.T) {
		mustReject(t, strings.Replace(feature, "secrets = []", `secrets = ["TOKEN"]`, 1), "permissions.secrets 必须为空")
	})
	t.Run("非空 network", func(t *testing.T) {
		mustReject(t, strings.Replace(feature, "network = []", `network = ["https://example.com:443"]`, 1), "permissions.network 必须为空")
	})
	t.Run("gateway=true", func(t *testing.T) {
		mustReject(t, strings.Replace(feature, "gateway = false", "gateway = true", 1), "platform.gateway 必须为 false")
	})
	t.Run("config 非空仍然允许", func(t *testing.T) {
		mustParse(t, strings.Replace(feature, "config = []", `config = ["theme"]`, 1))
	})
	t.Run("infrastructure 不受这三条限制", func(t *testing.T) {
		src := strings.NewReplacer("secrets = []", `secrets = ["TOKEN"]`, "network = []", `network = ["https://example.com:443"]`, "gateway = false", "gateway = true").Replace(validTOML)
		mustParse(t, src)
	})
}

func TestRuntimeAndEntrypoint(t *testing.T) {
	for _, bad := range []string{"node", "Python", "python3", "go", " python"} {
		t.Run("runtime "+bad, func(t *testing.T) {
			mustReject(t, mutate(t, `runtime = "python"`, `runtime = "`+bad+`"`), "plugin.runtime")
		})
	}
	for _, ok := range []string{"m", "_m", "duohelm_sim_echo", "pkg.sub.mod", "A.b_C.d9", "__main__"} {
		t.Run("entrypoint 合法 "+ok, func(t *testing.T) { mustParse(t, mutate(t, `"duohelm_sim_echo"`, `"`+ok+`"`)) })
	}
	for _, bad := range []string{
		"python -m mod", "mod --flag", "mod arg", "mod;rm -rf /", "mod && x", "$(id)", "`id`", "mod|cat",
		"./mod", "pkg/mod", `pkg\\mod`, "1mod", "pkg.1mod", "pkg..mod", ".mod", "mod.", "mod-name",
		`mod\n`, `mod\t`, "模块", "mod:main", `mod\nx`,
	} {
		t.Run("entrypoint 非法 "+bad, func(t *testing.T) {
			mustReject(t, mutate(t, `"duohelm_sim_echo"`, `"`+bad+`"`), "plugin.entrypoint")
		})
	}
}

func TestRequiresPython(t *testing.T) {
	for _, ok := range []string{">=3.11", ">= 3.11", ">=3.11,<4", ">=3.11, <3.14", "==3.12.*", "~=3.11", "~=3.11.2", "!=3.12.*", "!=3.12.1", ">3", "<=3.13.1"} {
		t.Run("合法 "+ok, func(t *testing.T) { mustParse(t, mutate(t, `">=3.11"`, `"`+ok+`"`)) })
	}
	for _, bad := range []string{"", "  ", "3.11", "python3.11", ">=", ">=3.x", ">=3.11,", ",>=3", ">=3.11;rm", ">=3.11 && x", "latest", `>=3.11\n`,
		// .* 只允许用于 == 与 !=；~= 至少两段版本号（PEP 440）。
		">=3.11.*", ">3.*", "<=3.*", "<3.11.*", "~=3.11.*", "~=3", "~=3.*"} {
		t.Run("非法 "+bad, func(t *testing.T) { mustReject(t, mutate(t, `">=3.11"`, `"`+bad+`"`), "plugin.requires-python") })
	}
}

func TestPlatformNative(t *testing.T) {
	native := func(items string) string {
		return mutate(t, `native = ["windows", "macos", "linux"]`, "native = "+items)
	}
	mustParse(t, native(`["linux"]`))
	mustParse(t, native(`["macos", "windows"]`))
	cases := []struct{ name, items, want string }{
		{"空数组", `[]`, "platform.native 必填"},
		{"重复项", `["linux", "linux"]`, "重复项"},
		{"三项中有重复", `["windows", "macos", "windows"]`, "重复项"},
		{"darwin 不是清单取值", `["darwin"]`, "不合法"},
		{"未知平台", `["freebsd"]`, "不合法"},
		{"大小写", `["Linux"]`, "不合法"},
		{"空串", `[""]`, "不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { mustReject(t, native(c.items), c.want) })
	}
}

func TestIdentifierPermissions(t *testing.T) {
	for _, field := range []string{"secrets", "config"} {
		set := func(items string) string { return mutate(t, field+" = []", field+" = "+items) }
		mustParse(t, set(`["TOKEN", "a.b-c_d", "_x"]`))
		for name, items := range map[string]string{
			"空串": `[""]`, "含空格": `["a b"]`, "含换行": `["a\nb"]`, "以点开头": `[".a"]`, "斜杠": `["a/b"]`,
			"通配": `["*"]`, "重复": `["A", "A"]`, "超长": `["` + strings.Repeat("a", 129) + `"]`,
		} {
			t.Run(field+" "+name, func(t *testing.T) { mustReject(t, set(items), "permissions."+field) })
		}
	}
}

func TestEffectiveTimeoutsNilManifest(t *testing.T) {
	want := EffectiveTimeouts{Handshake: 5 * time.Second, Health: 2 * time.Second, Shutdown: 5 * time.Second}
	var m *Manifest
	if got := m.EffectiveTimeouts(); got != want {
		t.Errorf("nil 清单应回退内核默认值：得到 %+v，期望 %+v", got, want)
	}
}

func TestTimeouts(t *testing.T) {
	keys := []struct {
		key, line  string
		limit      int64
		defaultVal time.Duration
		pick       func(EffectiveTimeouts) time.Duration
	}{
		{"handshake_ms", "handshake_ms = 5000", MaxHandshakeMS, 5 * time.Second, func(e EffectiveTimeouts) time.Duration { return e.Handshake }},
		{"health_ms", "health_ms = 2000", MaxHealthMS, 2 * time.Second, func(e EffectiveTimeouts) time.Duration { return e.Health }},
		{"shutdown_ms", "shutdown_ms = 5000", MaxShutdownMS, 5 * time.Second, func(e EffectiveTimeouts) time.Duration { return e.Shutdown }},
	}
	for _, k := range keys {
		set := func(v int64) string { return mutate(t, k.line, k.key+" = "+strconv.FormatInt(v, 10)) }
		t.Run(k.key+" 上限内合法", func(t *testing.T) {
			mustParse(t, set(1))
			mustParse(t, set(k.limit))
		})
		for name, v := range map[string]int64{"零": 0, "负数": -1, "超上限一毫秒": k.limit + 1, "int64 最大值": math.MaxInt64, "int64 最小值": math.MinInt64} {
			t.Run(k.key+" "+name, func(t *testing.T) { mustReject(t, set(v), "timeouts."+k.key) })
		}
		t.Run(k.key+" 省略取内核默认", func(t *testing.T) {
			m := mustParse(t, mutate(t, k.line+"\n", ""))
			if got := k.pick(m.EffectiveTimeouts()); got != k.defaultVal {
				t.Errorf("%s 省略时应取 %v，实际 %v", k.key, k.defaultVal, got)
			}
		})
	}
	t.Run("显式值被采用", func(t *testing.T) {
		m := mustParse(t, mutate(t, "health_ms = 2000", "health_ms = 750"))
		if got := m.EffectiveTimeouts().Health; got != 750*time.Millisecond {
			t.Errorf("Health = %v", got)
		}
	})
	t.Run("未经 Validate 的非法值不会产生 0 或无限超时", func(t *testing.T) {
		zero, huge := int64(0), int64(1)<<62
		m := &Manifest{Timeouts: Timeouts{HandshakeMS: &zero, HealthMS: &huge}}
		eff := m.EffectiveTimeouts()
		if eff.Handshake != 5*time.Second || eff.Health != 2*time.Second {
			t.Errorf("非法值应回退内核默认：%+v", eff)
		}
	})
}

func TestValidateNilAndHandBuilt(t *testing.T) {
	var nilM *Manifest
	if err := nilM.Validate(); err == nil {
		t.Error("nil 清单必须校验失败")
	}
	err := (&Manifest{}).Validate()
	if err == nil {
		t.Fatal("零值清单必须校验失败")
	}
	// 多处违规应一次全部报告，而不是只报第一条。
	for _, want := range []string{"plugin.id", "plugin.kind", "plugin.runtime", "plugin.entrypoint", "platform.native", "plugin.contracts"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("零值清单的错误应包含 %q：%v", want, err)
		}
	}
}

func TestLoad(t *testing.T) {
	testsandbox.New(t)
	write := func(t *testing.T, dir, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, FileName), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("合法清单", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, validTOML)
		m, err := Load(dir)
		if err != nil || m == nil || m.Plugin.ID != "cn.duohelm.sim.echo" {
			t.Fatalf("Load = %+v, %v", m, err)
		}
	})
	t.Run("目录不存在", func(t *testing.T) {
		if m, err := Load(filepath.Join(t.TempDir(), "nope")); err == nil || m != nil {
			t.Errorf("期望失败，实际 %+v, %v", m, err)
		}
	})
	t.Run("目录里没有清单", func(t *testing.T) {
		if m, err := Load(t.TempDir()); err == nil || m != nil {
			t.Errorf("期望失败，实际 %+v, %v", m, err)
		}
	})
	t.Run("清单路径是目录", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, FileName), 0o700); err != nil {
			t.Fatal(err)
		}
		if m, err := Load(dir); err == nil || m != nil {
			t.Errorf("期望失败，实际 %+v, %v", m, err)
		}
	})
	t.Run("清单内容非法，错误带文件路径", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, mutate(t, `runtime = "python"`, `runtime = "node"`))
		m, err := Load(dir)
		if err == nil || m != nil {
			t.Fatalf("期望失败，实际 %+v, %v", m, err)
		}
		if !strings.Contains(err.Error(), FileName) {
			t.Errorf("错误应带清单路径：%v", err)
		}
	})
	t.Run("空目录参数不得退回当前工作目录", func(t *testing.T) {
		// 当前工作目录放一份合法清单；若 Load("") 退回 CWD 就会读到它。
		cwd := t.TempDir()
		write(t, cwd, validTOML)
		t.Chdir(cwd)
		for _, dir := range []string{"", " ", "\t\n"} {
			if m, err := Load(dir); err == nil || m != nil {
				t.Errorf("Load(%q) 期望失败，实际 %+v, %v", dir, m, err)
			}
		}
	})
	t.Run("清单是指向目录外的符号链接则拒绝且不泄露目标内容", func(t *testing.T) {
		outside := t.TempDir()
		secret := "SECRET-TOKEN-DO-NOT-LEAK"
		write(t, outside, "not toml "+secret+"\n")
		dir := t.TempDir()
		symlinkOrSkip(t, filepath.Join(outside, FileName), filepath.Join(dir, FileName))
		m, err := Load(dir)
		if err == nil || m != nil {
			t.Fatalf("期望失败，实际 %+v, %v", m, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("错误文案泄露了链接目标的内容：%v", err)
		}
	})
	t.Run("清单是指向目录内合法文件的符号链接也拒绝", func(t *testing.T) {
		// 链接目标仍在插件目录内，os.Root 不会拦它，只有打开前的 Lstat 校验能拒绝。
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "real.toml"), []byte(validTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		symlinkOrSkip(t, "real.toml", filepath.Join(dir, FileName))
		if m, err := Load(dir); err == nil || m != nil {
			t.Errorf("期望失败，实际 %+v, %v", m, err)
		}
	})
	t.Run("超大清单", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, validTOML+"\n# "+strings.Repeat("x", MaxFileSize)+"\n")
		if m, err := Load(dir); err == nil || m != nil {
			t.Errorf("期望失败，实际 %+v, %v", m, err)
		}
	})
}

// requireRegular 是 Load 在 Open 之前拒绝非普通文件的唯一判据。符号链接、FIFO 在 Windows 本机往往无法创建，
// 所以用文件模式位直接验证；真实符号链接的端到端用例见 TestLoad（Linux/macOS CI 上必跑）。
func TestRequireRegular(t *testing.T) {
	if err := requireRegular("x", 0o600); err != nil {
		t.Errorf("普通文件应放行：%v", err)
	}
	for name, mode := range map[string]fs.FileMode{
		"符号链接": fs.ModeSymlink | 0o777,
		"目录":   fs.ModeDir | 0o700,
		"FIFO": fs.ModeNamedPipe | 0o600,
		"套接字":  fs.ModeSocket | 0o600,
		"设备":   fs.ModeDevice | 0o600,
		"字符设备": fs.ModeDevice | fs.ModeCharDevice | 0o600,
		"不规则":  fs.ModeIrregular,
	} {
		t.Run(name, func(t *testing.T) {
			if err := requireRegular("x", mode); err == nil {
				t.Errorf("%s 必须被拒绝", name)
			}
		})
	}
}

// symlinkOrSkip 创建符号链接。只有 Windows（普通账户常无创建权限）允许跳过；
// 其他平台创建失败必须让测试失败，避免 CI 在静默跳过时误报通过。
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows 当前环境不能创建符号链接（需要开发者模式或管理员权限）：%v", err)
		}
		t.Fatalf("创建符号链接失败：%v", err)
	}
}
