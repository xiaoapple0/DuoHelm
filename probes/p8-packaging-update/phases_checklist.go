package main

import (
	"context"
	"os/exec"
	"runtime"
)

// runChecklist 是阶段四：代码签名、公证与 GPG 仓库的前置凭证与流程核对清单。
// 探针按约定不使用任何真实凭证，所以这些项一律记为 NOT RUN（既不是通过也不是失败），并记录本机上相关工具是否存在。
func (p *probe) runChecklist(ctx context.Context) {
	_ = ctx
	tool := func(names ...string) string {
		for _, n := range names {
			if path, err := exec.LookPath(n); err == nil {
				return n + " 可用（" + path + "）"
			}
		}
		return "本机没有 " + names[0]
	}
	type item struct{ id, title, detail string }
	items := []item{
		{"sign.windows", "Windows：Authenticode 代码签名（NSIS 安装包与 duohelm*.exe）",
			"前置：代码签名证书（OV / EV，或云端 HSM 服务）与时间戳服务；流程：设置 DUOHELM_SIGN_HOOK 指向发布方的签名钩子，build.mjs 在打包前签 exe、生成后签安装包；核对：signtool verify /pa /v 通过、证书链到受信根、有时间戳。已知边界：NSIS 内嵌 uninstall.exe 需要 !uninstfinalize 两遍构建。本机：" + tool("signtool", "signtool.exe")},
		{"sign.macos", "macOS：Developer ID 签名、公证与 staple（.app 内全部 Mach-O、.app 与 DMG）",
			"前置：Apple Developer ID Application 证书、notarytool 钥匙串配置（DUOHELM_MACOS_SIGN_IDENTITY / DUOHELM_MACOS_NOTARY_PROFILE）；流程：由内向外逐个签名 → hardened runtime + entitlements → notarytool 提交并等待 Accepted → stapler staple；核对：codesign --verify --deep --strict、spctl --assess、stapler validate。本机：" + tool("codesign") + "；" + tool("notarytool", "xcrun")},
		{"sign.linux-gpg", "Linux：GPG 签名的 apt 仓库（deb 包与 Release / InRelease）",
			"前置：专用的发布 GPG 密钥（主密钥离线，子密钥签名）、仓库托管位置与公钥分发渠道；流程：对 Release 文件签名生成 InRelease 与 Release.gpg，用户以 signed-by 指向公钥；核对：apt-get update 无签名告警、gpg --verify 通过。deb 渠道的更新器只提示不替换，所以自动更新不依赖它，但人工升级的信任依赖它。本机：" + tool("gpg", "gpg2")},
	}
	for _, it := range items {
		p.rep.add(it.id, it.title, notrun, it.detail)
	}
	p.rep.add("sign.current-platform", "本次运行平台上被测二进制的签名状态", info, runtime.GOOS+"/"+runtime.GOARCH+"：探针不使用凭证，被测产物由 build.mjs 在未设置签名环境变量时产出，按设计是未签名的")
}
