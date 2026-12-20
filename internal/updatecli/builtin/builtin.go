// Package builtin 是 duohelm 与 duohelm-gateway 发布构建的内置更新配置（Issue #151 U1）：更新源白名单、默认清单地址与信任公钥，
// 全部是写死在源码里的常量，按发布渠道取值；它们只能经改源码与发版改变，绝不来自命令行、环境变量或清单。
//
// # 渠道
//
// 渠道由版本号决定：带预发布标识（`-alpha.1`、`-rc.1`）的是预发布渠道，否则是正式渠道（决策见 docs/subsystems/packaging-update.md）。
// 渠道不写进清单（清单的 channel 字段表示安装渠道），而是用不同的清单地址区分。
// 打包时 `packaging/build.mjs` 用 `-ldflags "-X …/builtin.channel=<stable|prerelease>"` 注入渠道名，这是本包唯一的编译期注入点；
// 注入的只是选择哪一组常量的名字，常量本身（域名、地址、公钥）不可注入。
//
// # 信任公钥
//
//   - 正式渠道的二进制只信任正式公钥 stable-2026；
//   - 预发布渠道的二进制同时信任测试公钥 prerelease-2026 与正式公钥 stable-2026（预发布用户才能升级到正式版）；
//   - 正式私钥离线保管、不进入任何 CI；预发布的测试私钥只在 CI 的 release-prerelease Environment 里。
//
// # Fail-Closed
//
// 以下情形一律返回空配置（没有更新源、没有信任公钥、没有默认清单地址，此时 --manifest-url 被拒绝，只剩 --offline-dir 加 --pubkey-file）：
// dev 构建（版本号 dev，开发构建本来就拒绝更新）、没有注入渠道（直接 go build / go run）、渠道名不认识、
// 渠道与版本号不一致（例如正式渠道配了带预发布标识的版本号：它会信任错误的公钥集合）。
package builtin

import (
	"crypto/ed25519"
	"encoding/base64"
	"github.com/xiaoapple0/duohelm/internal/update"
	"github.com/xiaoapple0/duohelm/internal/updatecli"
)

// 渠道名。它们也是 `-X` 注入值与 packaging/lib/validate.mjs 的 RELEASE_CHANNELS，两边必须一致（scripts/packaging-validate.test.mjs 锁定）。
const (
	ChannelStable     = "stable"
	ChannelPrerelease = "prerelease"
)

// channel 由 -ldflags "-X github.com/xiaoapple0/duohelm/internal/updatecli/builtin.channel=…" 注入；未注入为空。
// 包路径与变量名被 packaging/lib/stage.mjs 与 builtin_test.go 同时锁定，改名必须一起改。
var channel string

// 更新源白名单：github.com 与 GitHub Release 资产下载实测的跳转域名（release-assets.githubusercontent.com）。
// 写死、不用通配；跳转域名变化时发新版更新本清单，旧客户端只能手动更新（Fail-Closed）。
const (
	hostGitHub        = "github.com:443"
	hostReleaseAssets = "release-assets.githubusercontent.com:443"
)

// 默认清单地址（不给 --manifest-url 与 --offline-dir 时使用）。预发布清单在固定 Tag channel-prerelease 下的一个预发布 Release 里，每次发布覆盖。
const (
	manifestURLStable     = "https://github.com/xiaoapple0/DuoHelm/releases/latest/download/manifest.json"
	manifestURLPrerelease = "https://github.com/xiaoapple0/DuoHelm/releases/download/channel-prerelease/manifest.json"
)

// 信任公钥（Ed25519，标准 Base64 的 32 字节，格式同 duohelm-sign genkey 生成的 .pub 文件）。轮换时新增新 key_id，不修改既有项。
const (
	keyIDStable     = "stable-2026"
	pubKeyStable    = "aW78fAgsnMW+U9qJ98c0IYIaQcaDlcrOZz/4JiU1vT0="
	keyIDPrerelease = "prerelease-2026"
	// pubKeyPrerelease 是测试公钥：对应私钥在 CI 的 release-prerelease Environment Secret 里，只用于签预发布清单。
	pubKeyPrerelease = "1HPPaKJkF+XbC54XL2C3XseBpne9Pl2X5u8mPNgKsN4="
)

// For 返回本二进制内置的更新环境（只含 Sources、TrustKeys 与 DefaultManifestURL；Component、CurrentVersion 由命令入口补全）。
// version 是本二进制的版本号；任何不一致或缺失都得到零值 Env（见包注释“Fail-Closed”）。
func For(version string) updatecli.Env {
	env, ok := resolve(channel, version)
	if !ok {
		return updatecli.Env{}
	}
	return env
}

// resolve 是 [For] 的纯函数形式（渠道名作参数，便于测试）；ok 为 false 表示应使用空配置。
func resolve(ch, version string) (updatecli.Env, bool) {
	// 版本号必须是严格 SemVer（与更新器同一个解析器）：解析失败（dev、空串、v 前缀、构建元数据等）一律空配置。
	sv, err := update.ParseSemVer(version)
	if err != nil {
		return updatecli.Env{}, false
	}
	prerelease := sv.Pre != ""
	switch ch {
	case ChannelStable:
		if prerelease {
			return updatecli.Env{}, false
		}
		return withKeys(manifestURLStable, keyIDStable, pubKeyStable)
	case ChannelPrerelease:
		if !prerelease {
			return updatecli.Env{}, false
		}
		return withKeys(manifestURLPrerelease, keyIDPrerelease, pubKeyPrerelease, keyIDStable, pubKeyStable)
	default:
		return updatecli.Env{}, false
	}
}

// sources 每次返回新切片，调用方改动不会影响后续调用。
func sources() []string { return []string{hostGitHub, hostReleaseAssets} }

// withKeys 组装一个渠道的 Env：把 (key_id, Base64 公钥) 对解码成信任集。
// 公钥常量不是规范的 Base64 编码的 32 字节 Ed25519 公钥时返回空配置（Fail-Closed，不 panic：坏常量不能让 daemon 起不来）；
// builtin_test.go 会先行暴露这类错误，绝不让构建带着坏公钥发布。
func withKeys(manifestURL string, pairs ...string) (updatecli.Env, bool) {
	keys := make(map[string]ed25519.PublicKey, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		raw, err := base64.StdEncoding.Strict().DecodeString(pairs[i+1])
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return updatecli.Env{}, false
		}
		keys[pairs[i]] = ed25519.PublicKey(raw)
	}
	return updatecli.Env{Sources: sources(), DefaultManifestURL: manifestURL, TrustKeys: keys}, true
}
