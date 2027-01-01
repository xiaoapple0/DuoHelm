package manifest

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	historyv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/history/v1"
	realtimev1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/marketdata/realtime/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func withContracts(t *testing.T, items string) string {
	t.Helper()
	return mutate(t, contractsBlock, "contracts = "+items+"\n")
}

func TestContractsValid(t *testing.T) {
	for name, items := range map[string]string{
		"仅生命周期契约，省略版本范围": `["duohelm.plugin.v1"]`,
		"带版本范围":          `["duohelm.plugin.v1 ^1.0"]`,
		"次版本大于 0":        `["duohelm.plugin.v1 ^1.3", "duohelm.echo.v1"]`,
		"多个契约混合写法":       `["duohelm.echo.v1 ^1.0", "duohelm.plugin.v1", "duohelm.market.v2 ^2.1"]`,
		"同一领域不同大版本是不同契约": `["duohelm.plugin.v1", "duohelm.echo.v1", "duohelm.echo.v2"]`,
		"多位主号":           `["duohelm.plugin.v1", "duohelm.big.v10 ^10.0"]`,
	} {
		t.Run(name, func(t *testing.T) { mustParse(t, withContracts(t, items)) })
	}
}

func TestContractsInvalid(t *testing.T) {
	cases := []struct{ name, items, want string }{
		{"缺必含的生命周期契约", `["duohelm.echo.v1 ^1.0"]`, "必须包含 duohelm.plugin.v1"},
		{"仅有 v2 生命周期契约不算", `["duohelm.plugin.v2"]`, "必须包含 duohelm.plugin.v1"},
		{"空数组", `[]`, "必填"},
		{"名称重复", `["duohelm.plugin.v1", "duohelm.plugin.v1"]`, "重复"},
		{"名称重复但版本范围写法不同", `["duohelm.plugin.v1 ^1.0", "duohelm.plugin.v1"]`, "重复"},
		{"名称重复但次版本不同", `["duohelm.plugin.v1 ^1.0", "duohelm.plugin.v1 ^1.2"]`, "重复"},
		{"主号与包名后缀不一致", `["duohelm.plugin.v1 ^2.0"]`, "不一致"},
		{"主号与后缀不一致（非生命周期契约）", `["duohelm.plugin.v1", "duohelm.echo.v1 ^2.0"]`, "不一致"},
		{"主号 0", `["duohelm.plugin.v1 ^0.1"]`, "不一致"},
		{"包名没有版本后缀", `["duohelm.plugin"]`, ".v<N>"},
		{"后缀是 v0", `["duohelm.plugin.v1", "duohelm.echo.v0"]`, ".v<N>"},
		{"后缀带前导零", `["duohelm.plugin.v1", "duohelm.echo.v01"]`, ".v<N>"},
		{"后缀不是数字", `["duohelm.plugin.v1", "duohelm.echo.vx"]`, ".v<N>"},
		{"包名含大写", `["duohelm.plugin.v1", "Duohelm.echo.v1"]`, ".v<N>"},
		{"空串项", `["duohelm.plugin.v1", ""]`, "契约"},
		{"只有版本范围", `["^1.0"]`, "契约"},
		{"范围缺 ^", `["duohelm.plugin.v1 1.0"]`, "契约"},
		{"范围写成 ~", `["duohelm.plugin.v1 ~1.0"]`, "契约"},
		{"范围写成 >=", `["duohelm.plugin.v1 >=1.0"]`, "契约"},
		{"范围只有主号", `["duohelm.plugin.v1 ^1"]`, "契约"},
		{"范围带补丁号", `["duohelm.plugin.v1 ^1.0.0"]`, "契约"},
		{"范围次版本带前导零", `["duohelm.plugin.v1 ^1.00"]`, "契约"},
		{"范围次版本为负", `["duohelm.plugin.v1 ^1.-1"]`, "契约"},
		{"范围次版本为通配", `["duohelm.plugin.v1 ^1.*"]`, "契约"},
		{"范围次版本溢出", `["duohelm.plugin.v1 ^1.99999999999999999999"]`, "超出范围"},
		{"两个空格", `["duohelm.plugin.v1  ^1.0"]`, "契约"},
		{"制表符分隔", `["duohelm.plugin.v1\t^1.0"]`, "契约"},
		{"尾随空格", `["duohelm.plugin.v1 "]`, "契约"},
		{"前导空格", `[" duohelm.plugin.v1"]`, "契约"},
		{"尾随换行", `["duohelm.plugin.v1\n"]`, "契约"},
		{"多余的范围", `["duohelm.plugin.v1 ^1.0 ^1.1"]`, "契约"},
		{"后缀溢出 uint32", `["duohelm.plugin.v1", "duohelm.echo.v99999999999"]`, "超出范围"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { mustReject(t, withContracts(t, c.items), c.want) })
	}
}

func TestContractRequirements(t *testing.T) {
	m := mustParse(t, withContracts(t, `["duohelm.plugin.v1", "duohelm.echo.v1 ^1.3", "duohelm.big.v10"]`))
	reqs, err := m.ContractRequirements()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range reqs {
		got = append(got, r.String())
	}
	// 省略版本范围等价于 ^<N>.0。
	want := "duohelm.plugin.v1 ^1.0|duohelm.echo.v1 ^1.3|duohelm.big.v10 ^10.0"
	if strings.Join(got, "|") != want {
		t.Errorf("得到 %v，期望 %s", got, want)
	}
	var nilM *Manifest
	if _, err := nilM.ContractRequirements(); err == nil {
		t.Error("nil 清单必须报错")
	}
}

func TestCheckCompatibility(t *testing.T) {
	m := mustParse(t, withContracts(t, `["duohelm.plugin.v1 ^1.2", "duohelm.echo.v1"]`))
	kernel := func(plugin, echo SemVer) map[string]SemVer {
		return map[string]SemVer{"duohelm.plugin.v1": plugin, "duohelm.echo.v1": echo}
	}
	ok := SemVer{Major: 1, Minor: 2}
	t.Run("次版本相等与更高都兼容", func(t *testing.T) {
		if err := CheckCompatibility(m, kernel(ok, SemVer{Major: 1})); err != nil {
			t.Errorf("期望兼容：%v", err)
		}
		if err := CheckCompatibility(m, kernel(SemVer{Major: 1, Minor: 9, Patch: 4, Pre: "rc.1"}, SemVer{Major: 1, Minor: 7})); err != nil {
			t.Errorf("期望兼容：%v", err)
		}
	})
	t.Run("内核次版本低于需求", func(t *testing.T) {
		err := CheckCompatibility(m, kernel(SemVer{Major: 1, Minor: 1}, SemVer{Major: 1}))
		if err == nil || !strings.Contains(err.Error(), "^1.2") {
			t.Errorf("期望次版本不兼容：%v", err)
		}
	})
	t.Run("内核大版本更高", func(t *testing.T) {
		if err := CheckCompatibility(m, kernel(SemVer{Major: 2, Minor: 5}, SemVer{Major: 1})); err == nil {
			t.Error("内核大版本不同必须不兼容")
		}
	})
	t.Run("内核大版本更低", func(t *testing.T) {
		if err := CheckCompatibility(m, kernel(SemVer{Major: 0, Minor: 9}, SemVer{Major: 1})); err == nil {
			t.Error("内核大版本不同必须不兼容")
		}
	})
	t.Run("内核未登记某契约", func(t *testing.T) {
		err := CheckCompatibility(m, map[string]SemVer{"duohelm.plugin.v1": ok})
		if err == nil || !strings.Contains(err.Error(), "duohelm.echo.v1") {
			t.Errorf("期望指出内核不支持 echo：%v", err)
		}
	})
	t.Run("内核表为 nil 或空", func(t *testing.T) {
		if err := CheckCompatibility(m, nil); err == nil {
			t.Error("nil 内核表必须不兼容")
		}
		if err := CheckCompatibility(m, map[string]SemVer{}); err == nil {
			t.Error("空内核表必须不兼容")
		}
	})
	t.Run("多处不兼容一次报全", func(t *testing.T) {
		err := CheckCompatibility(m, kernel(SemVer{Major: 1}, SemVer{Major: 2}))
		if err == nil || !strings.Contains(err.Error(), "duohelm.plugin.v1") || !strings.Contains(err.Error(), "duohelm.echo.v1") {
			t.Errorf("期望同时指出两份契约：%v", err)
		}
	})
	t.Run("手工构造且 ID 为空的清单，文案不出现连续空格", func(t *testing.T) {
		hand := &Manifest{Plugin: Plugin{Contracts: []string{"duohelm.plugin.v1 ^1.2"}}}
		err := CheckCompatibility(hand, kernel(SemVer{Major: 1, Minor: 1}, SemVer{Major: 1}))
		if err == nil {
			t.Fatal("期望不兼容")
		}
		if strings.Contains(err.Error(), "  ") {
			t.Errorf("文案出现连续空格：%q", err.Error())
		}
	})
	t.Run("nil 清单", func(t *testing.T) {
		if err := CheckCompatibility(nil, KernelContracts()); err == nil {
			t.Error("nil 清单必须报错")
		}
	})
	t.Run("手工构造的非法契约声明不会被放过", func(t *testing.T) {
		bad := &Manifest{Plugin: Plugin{ID: "a.b", Contracts: []string{"duohelm.plugin.v1 ^2.0"}}}
		if err := CheckCompatibility(bad, map[string]SemVer{"duohelm.plugin.v1": {Major: 2}}); err == nil {
			t.Error("主号与包名后缀不一致的声明必须报错，即使内核恰好提供 v2")
		}
		noLifecycle := &Manifest{Plugin: Plugin{ID: "a.b", Contracts: []string{"duohelm.echo.v1"}}}
		if err := CheckCompatibility(noLifecycle, KernelContracts()); err == nil {
			t.Error("缺生命周期契约的声明必须报错")
		}
	})
	t.Run("内核内建表接受 sim-echo 清单", func(t *testing.T) {
		if err := CheckCompatibility(mustParse(t, validTOML), KernelContracts()); err != nil {
			t.Errorf("内建表应接受 Issue 示例清单：%v", err)
		}
	})
	t.Run("内建表是副本", func(t *testing.T) {
		a := KernelContracts()
		a[LifecycleContract] = SemVer{Major: 9}
		if KernelContracts()[LifecycleContract].Major != 1 {
			t.Error("修改返回的表不应影响内建表")
		}
	})
}

func TestParseSemVerRoundTrip(t *testing.T) {
	for _, s := range []string{"0.0.0", "1.2.3", "1.2.3-rc.1", "4294967295.4294967295.4294967295"} {
		v, err := ParseSemVer(s)
		if err != nil || v.String() != s {
			t.Errorf("ParseSemVer(%q) = %v, %v", s, v, err)
		}
	}
}

func TestSupportsPlatform(t *testing.T) {
	m := mustParse(t, mutate(t, `native = ["windows", "macos", "linux"]`, `native = ["macos", "linux"]`))
	for goos, want := range map[string]bool{
		"darwin": true, "linux": true, "windows": false,
		"macos":   false, // 清单取值不是 Go 的 GOOS，传入 "macos" 不应被当作 darwin
		"freebsd": false, "": false, "Linux": false, "DARWIN": false, "android": false, "ios": false,
	} {
		if got := SupportsPlatform(m, goos); got != want {
			t.Errorf("SupportsPlatform(native=macos,linux, %q) = %v，期望 %v", goos, got, want)
		}
	}
	win := mustParse(t, mutate(t, `native = ["windows", "macos", "linux"]`, `native = ["windows"]`))
	if !SupportsPlatform(win, "windows") || SupportsPlatform(win, "darwin") || SupportsPlatform(win, "linux") {
		t.Error("native=[windows] 只应支持 windows")
	}
	if SupportsPlatform(nil, "linux") {
		t.Error("nil 清单必须不支持任何平台")
	}
	if SupportsPlatform(&Manifest{}, "linux") {
		t.Error("没有 native 的清单必须不支持任何平台")
	}
}

// 登记的契约名必须与生成代码里的 proto 包名一致，否则插件按包名声明的契约永远对不上。
func TestMarketDataContractsRegistered(t *testing.T) {
	testsandbox.New(t)
	for name, file := range map[string]protoreflect.FileDescriptor{
		RealtimeMarketDataContract: realtimev1.File_duohelm_marketdata_realtime_v1_realtime_proto,
		HistoryMarketDataContract:  historyv1.File_duohelm_marketdata_history_v1_history_proto,
	} {
		if got := string(file.Package()); got != name {
			t.Errorf("契约常量 %q 与 proto 包名 %q 不一致", name, got)
		}
		if got, ok := KernelContracts()[string(file.Package())]; !ok || got != (SemVer{Major: 1}) {
			t.Errorf("内核契约表 %s = %v（存在 %v），期望 1.0.0", file.Package(), got, ok)
		}
	}
}

func TestMarketDataManifestCompatibility(t *testing.T) {
	testsandbox.New(t)
	for _, name := range []string{"duohelm.marketdata.realtime.v1", "duohelm.marketdata.history.v1"} {
		t.Run(name, func(t *testing.T) {
			ok := mustParse(t, withContracts(t, `["duohelm.plugin.v1", "`+name+`"]`))
			if err := CheckCompatibility(ok, KernelContracts()); err != nil {
				t.Errorf("声明行情契约的清单应兼容：%v", err)
			}
			newer := mustParse(t, withContracts(t, `["duohelm.plugin.v1", "`+name+` ^1.1"]`))
			err := CheckCompatibility(newer, KernelContracts())
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "^1.1") {
				t.Errorf("要求 ^1.1 应因次版本不足被拒绝：%v", err)
			}
			if err != nil && strings.Contains(err.Error(), "内核不支持") {
				t.Errorf("应按版本拒绝而不是当作未登记：%v", err)
			}
		})
	}
}
