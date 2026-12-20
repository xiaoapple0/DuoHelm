package builtin

import (
	"crypto/ed25519"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/update"
)

// 门禁 RELEASE_KEYS 与 UPDATE_HOSTS 的人工决议值；测试里逐字写死，常量被改动（包括误改）时立即失败。
const (
	wantStablePub     = "aW78fAgsnMW+U9qJ98c0IYIaQcaDlcrOZz/4JiU1vT0="
	wantPrereleasePub = "1HPPaKJkF+XbC54XL2C3XseBpne9Pl2X5u8mPNgKsN4="
)

var wantSources = []string{"github.com:443", "release-assets.githubusercontent.com:443"}

// setChannel 模拟 -ldflags -X 的注入并在测试结束时恢复。
func setChannel(t *testing.T, ch string) {
	t.Helper()
	old := channel
	channel = ch
	t.Cleanup(func() { channel = old })
}

func keyIDs(m map[string]ed25519.PublicKey) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func TestStableChannel(t *testing.T) {
	setChannel(t, ChannelStable)
	env := For("1.0.0")
	if !slices.Equal(env.Sources, wantSources) {
		t.Fatalf("Sources = %v，期望 %v", env.Sources, wantSources)
	}
	if want := "https://github.com/xiaoapple0/DuoHelm/releases/latest/download/manifest.json"; env.DefaultManifestURL != want {
		t.Fatalf("DefaultManifestURL = %q，期望 %q", env.DefaultManifestURL, want)
	}
	// 正式版二进制只信任正式公钥。
	if got := keyIDs(env.TrustKeys); !slices.Equal(got, []string{"stable-2026"}) {
		t.Fatalf("正式渠道的信任集 = %v，只应有 stable-2026", got)
	}
	want, err := update.ParsePublicKey(wantStablePub)
	if err != nil {
		t.Fatal(err)
	}
	if !env.TrustKeys["stable-2026"].Equal(want) {
		t.Fatal("stable-2026 的公钥与决议值不一致")
	}
}

func TestPrereleaseChannel(t *testing.T) {
	setChannel(t, ChannelPrerelease)
	env := For("0.1.0-alpha.1")
	if !slices.Equal(env.Sources, wantSources) {
		t.Fatalf("Sources = %v，期望 %v", env.Sources, wantSources)
	}
	if want := "https://github.com/xiaoapple0/DuoHelm/releases/download/channel-prerelease/manifest.json"; env.DefaultManifestURL != want {
		t.Fatalf("DefaultManifestURL = %q，期望 %q", env.DefaultManifestURL, want)
	}
	// 预发布版同时信任测试与正式两把公钥（让预发布用户能升级到正式版）。
	if got := keyIDs(env.TrustKeys); !slices.Equal(got, []string{"prerelease-2026", "stable-2026"}) {
		t.Fatalf("预发布渠道的信任集 = %v，应为 prerelease-2026 与 stable-2026", got)
	}
	for id, b64 := range map[string]string{"prerelease-2026": wantPrereleasePub, "stable-2026": wantStablePub} {
		want, err := update.ParsePublicKey(b64)
		if err != nil {
			t.Fatal(err)
		}
		if !env.TrustKeys[id].Equal(want) {
			t.Fatalf("%s 的公钥与决议值不一致", id)
		}
	}
}

// 空配置的判定：dev 构建、未注入、未知渠道名、渠道与版本号不一致，一律没有更新源、公钥与默认地址。
func TestEmptyConfigFailClosed(t *testing.T) {
	cases := []struct{ name, channel, version string }{
		{"dev 构建（即使注入了正式渠道）", ChannelStable, "dev"},
		{"dev 构建（即使注入了预发布渠道）", ChannelPrerelease, "dev"},
		{"空版本号", ChannelStable, ""},
		{"版本号不是严格 SemVer（v 前缀）", ChannelStable, "v1.0.0"},
		{"版本号带构建元数据", ChannelStable, "1.0.0+build-1"},
		{"版本号带构建元数据与预发布", ChannelPrerelease, "1.0.0+rc-1"},
		{"版本号带前导零", ChannelStable, "01.0.0"},
		{"未注入渠道（直接 go build）", "", "1.0.0"},
		{"未注入渠道且版本带预发布标识", "", "0.1.0-alpha.1"},
		{"未知渠道名", "nightly", "1.0.0"},
		{"渠道名大小写不同", "Stable", "1.0.0"},
		{"渠道名带空白", "stable ", "1.0.0"},
		{"正式渠道配预发布版本（会信任错误的公钥集合）", ChannelStable, "1.0.0-rc.1"},
		{"预发布渠道配正式版本", ChannelPrerelease, "1.0.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setChannel(t, tc.channel)
			env := For(tc.version)
			if len(env.Sources) != 0 || len(env.TrustKeys) != 0 || env.DefaultManifestURL != "" {
				t.Fatalf("channel=%q version=%q 应得到空配置，实际 %+v", tc.channel, tc.version, env)
			}
		})
	}
}

// 默认值（没有注入）下的构建必须是空配置：这是 dev 与 `go build` 的行为。
func TestDefaultChannelIsEmpty(t *testing.T) {
	if channel != "" {
		t.Fatalf("源码里 channel 的默认值必须是空串，实际 %q", channel)
	}
}

// 每次调用返回独立的切片与映射：调用方（例如测试或后续装配）改动不会污染后续调用。
func TestForReturnsFreshCopies(t *testing.T) {
	setChannel(t, ChannelPrerelease)
	a := For("1.0.0-rc.1")
	a.Sources[0] = "evil.example:443"
	delete(a.TrustKeys, "stable-2026")
	b := For("1.0.0-rc.1")
	if !slices.Equal(b.Sources, wantSources) || len(b.TrustKeys) != 2 {
		t.Fatalf("第二次调用受到了第一次的污染: %+v", b)
	}
}

// 更新源白名单：精确的 host:443、无通配、无重复，且默认清单地址的主机必须在白名单里（否则默认地址永远被拒）。
func TestSourcesAreExactAndCoverDefaultURL(t *testing.T) {
	for _, tc := range []struct{ ch, version string }{{ChannelStable, "1.0.0"}, {ChannelPrerelease, "1.0.0-rc.1"}} {
		setChannel(t, tc.ch)
		env := For(tc.version)
		seen := map[string]bool{}
		for _, s := range env.Sources {
			if strings.ContainsAny(s, "*?[] \t/") || !strings.HasSuffix(s, ":443") || strings.Count(s, ":") != 1 || strings.ToLower(s) != s {
				t.Errorf("%s: 更新源 %q 不是精确的小写 host:443", tc.ch, s)
			}
			if seen[s] {
				t.Errorf("%s: 更新源 %q 重复", tc.ch, s)
			}
			seen[s] = true
		}
		u, err := url.Parse(env.DefaultManifestURL)
		if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
			t.Fatalf("%s: 默认清单地址 %q 必须是不带端口、凭据、查询与片段的 https 地址（err=%v）", tc.ch, env.DefaultManifestURL, err)
		}
		if !seen[u.Hostname()+":443"] {
			t.Errorf("%s: 默认清单地址的主机 %s:443 不在更新源白名单 %v 里", tc.ch, u.Hostname(), env.Sources)
		}
		if !strings.HasSuffix(u.Path, "/manifest.json") {
			t.Errorf("%s: 默认清单地址 %q 必须指向 manifest.json", tc.ch, env.DefaultManifestURL)
		}
	}
}

// 公钥常量能被更新模块自己的解析器接受，key_id 合法，两把密钥互不相同。
func TestKeyConstantsParse(t *testing.T) {
	for _, k := range []struct{ id, pub string }{
		{keyIDStable, pubKeyStable}, {keyIDPrerelease, pubKeyPrerelease},
	} {
		if !update.ValidKeyID(k.id) {
			t.Errorf("key_id %q 不合法", k.id)
		}
		if _, err := update.ParsePublicKey(k.pub); err != nil {
			t.Errorf("%s 的公钥常量不合法: %v", k.id, err)
		}
	}
	if keyIDStable == keyIDPrerelease || pubKeyStable == pubKeyPrerelease {
		t.Fatal("测试密钥与正式密钥必须是两把不同的密钥")
	}
	// 与 duohelm-sign 公钥文件格式同口径：整份拼起来能被 ParsePublicKeys 接受（密钥轮换时 --pubkey-file 也是这个格式）。
	file := keyIDPrerelease + " " + pubKeyPrerelease + "\n" + keyIDStable + " " + pubKeyStable + "\n"
	if keys, err := update.ParsePublicKeys([]byte(file)); err != nil || len(keys) != 2 {
		t.Fatalf("ParsePublicKeys = %v, %v", keys, err)
	}
}

// withKeys 遇到坏常量（非规范 Base64、长度不对）必须 Fail-Closed 返回空配置而不是 panic 或半份信任集。
func TestWithKeysRejectsBadConstants(t *testing.T) {
	for _, bad := range []string{"", "not base64!", "AAAA", pubKeyStable + "=", strings.TrimSuffix(pubKeyStable, "=")} {
		if _, ok := withKeys("https://github.com/x/manifest.json", "k", bad); ok {
			t.Errorf("坏公钥 %q 被接受", bad)
		}
		if _, ok := withKeys("https://github.com/x/manifest.json", keyIDStable, pubKeyStable, "k", bad); ok {
			t.Errorf("好公钥后跟坏公钥 %q 时整体应被拒绝", bad)
		}
	}
}

// -ldflags -X 的目标是 <包路径>.channel：包路径由 packaging/lib/stage.mjs 写死，这里锁定它与真实包路径一致。
func TestInjectionTargetPath(t *testing.T) {
	type probe struct{}
	if got, want := reflect.TypeOf(probe{}).PkgPath()+".channel", "github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel"; got != want {
		t.Fatalf("注入目标 = %q，stage.mjs 里写的是 %q", got, want)
	}
}
