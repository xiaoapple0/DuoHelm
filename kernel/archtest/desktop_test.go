package archtest

import (
	"fmt"
	"go/build"
	"path/filepath"
)

// 本文件检查 R22：桌面外壳 desktop/ 是独立 Go 模块（desktop/go.mod），根模块的包扫描遇到它会整体跳过，
// 所以这里单独解析它的 go.mod 与全部包（设计见 docs/subsystems/desktop-shell.md）：
//   - desktop/go.mod 的模块路径必须是 <根模块>/desktop，必须经 `replace <根模块> => ..` 复用根模块，
//     不得 require / replace 任何 probes/ 模块，也不得 replace 到 probes 目录；
//   - desktop/... 的任何包（含测试文件）不得依赖 <根模块>/kernel/internal/... 与 <根模块>/probes/...：
//     外壳与内核只经生成契约 gen/go、kernel/apistate、kernel/client 与同源 HTTP 交互，不链接内核内部实现；
//     探针是独立的验证代码（与 R4 同理）。<根模块>/kernel/internal 在 Go 的 internal 规则下本来就不可导入，
//     这条规则让违规在 go build 之前就以明确的依赖链报错，并在 internal 目录被改名、搬走时仍然有效。
//
// 构建环境：除了 scanContexts 的 12 种环境，再解析 -tags gtk3 的 Linux 环境（桌面外壳在 Linux 上固定用 gtk3 构建），
// 否则只在该 tag 下才编译的文件里的违规 import 会漏掉。
// 读取、解析失败，或 desktop/ 下没有任何包，都按“未知”判失败，而不是当作“没有违规”。

// desktopScanContexts 返回解析 desktop 模块的构建环境：scanContexts 的全部环境，再加 Linux（amd64、arm64，cgo 开）下的 gtk3 tag。
func desktopScanContexts() []build.Context {
	ctxs := scanContexts()
	for _, goarch := range []string{"amd64", "arm64"} {
		c := build.Default
		c.GOROOT = ""
		c.GOPATH = ""
		c.GOOS = "linux"
		c.GOARCH = goarch
		c.CgoEnabled = true
		c.BuildTags = []string{"gtk3"}
		ctxs = append(ctxs, c)
	}
	return ctxs
}

// desktopRules 是 desktop 模块的依赖规则。来源范围 "..." 是 desktop 模块的全部包（图的根模块是 desktop 模块），
// 目标用 ext: 绝对路径写根模块下的 kernel/internal 与 probes。
//
// 第二条是 R24 在 desktop 模块上的同型约束：desktop 的模块路径是 <根模块>/desktop 且 replace 到根模块，
// Go 的 internal 可见性规则允许它导入根模块的 internal/egress（与它已经在用的 internal/netguard 同理），
// 而根模块的包扫描会整体跳过 desktop/，importRules 里的 R24 看不到它，所以这里单独禁止。
// desktop 不在 R24 的豁免名单（gatewayclient、update）里，因此整个 desktop 模块（含测试文件与 gtk3 构建环境）都不得直接导入 egress；
// 只检查直接 import，与 R24 同口径。
//
// 第三、四条是 R34、R36 在 desktop 模块上的同型约束（Issue #87 P8.4b）：根模块的 R34、R36 同样看不到 desktop/，
// 而 desktop 不在它们的入口白名单（kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway）里，所以整个 desktop 模块
// 不得直接导入 internal/pyenv、internal/update 与 internal/updatecli。直接导入 update 还会经 update.Downloader 间接获得 egress 的非回环出站能力，绕过上面的 R24。
// 将来外壳要接入更新入口时，须先同步改 R36、本规则与 docs/subsystems/packaging-update.md。
func desktopRules(rootModule string) []importRule {
	return []importRule{{
		ID:   ruleDesktopScope,
		Desc: "desktop 模块不得依赖 kernel/internal 与 probes（外壳与内核只经生成契约、kernel/apistate、kernel/client 与同源 HTTP 交互）",
		importClause: importClause{
			From:      []string{"..."},
			Forbidden: []string{extPrefix + rootModule + "/kernel/internal/...", extPrefix + rootModule + "/probes/..."},
		},
	}, {
		ID:   ruleEgressScope,
		Desc: "desktop 模块不得直接导入 internal/egress（只有 kernel/internal/gatewayclient 与 internal/update 可以；desktop 与其余包出站只能经只连回环的 internal/netguard）",
		importClause: importClause{
			From:      []string{"..."},
			Forbidden: []string{extPrefix + rootModule + "/internal/egress/..."},
			Direct:    true,
		},
	}, {
		ID:   rulePyenvOnly,
		Desc: "desktop 模块不得直接导入 internal/pyenv（只有 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway 可以；环境准备只在命令入口汇合）",
		importClause: importClause{
			From:      []string{"..."},
			Forbidden: []string{extPrefix + rootModule + "/internal/pyenv/..."},
			Direct:    true,
		},
	}, {
		ID:   ruleUpdateOnly,
		Desc: "desktop 模块不得直接导入 internal/update 与 internal/updatecli（更新能力只在命令入口汇合；update 经 Downloader 间接拥有 egress 的非回环出站能力，会同时绕过 R24）",
		importClause: importClause{
			From:      []string{"..."},
			Forbidden: []string{extPrefix + rootModule + "/internal/update/...", extPrefix + rootModule + "/internal/updatecli/..."},
			Direct:    true,
		},
	}}
}

// checkDesktop 检查 root/desktop 模块：go.mod 与包依赖。rootModule 是根模块路径。
func checkDesktop(root, rootModule string) ([]violation, error) {
	dir := filepath.Join(root, "desktop")
	mf, err := readModFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return nil, err
	}
	out := checkDesktopGoMod(mf, rootModule)
	g, err := loadGraphIn(dir, mf.Module.Path, desktopScanContexts())
	if err != nil {
		return nil, err
	}
	return append(out, checkImports(g, desktopRules(rootModule))...), nil
}

// checkDesktopGoMod 检查 desktop/go.mod。
func checkDesktopGoMod(mf *modFile, rootModule string) []violation {
	var out []violation
	add := func(format string, args ...any) {
		out = append(out, violation{ruleDesktopScope, fmt.Sprintf(format, args...)})
	}
	if want := rootModule + "/desktop"; mf.Module.Path != want {
		add("desktop/go.mod 的模块路径是 %q，约定必须是 %q", mf.Module.Path, want)
	}
	isProbeModule := func(p string) bool { return matchPattern(rootModule, "probes/...", p) }
	for _, r := range mf.Require {
		if isProbeModule(r.Path) {
			add("desktop/go.mod 不得 require probes 模块：%s", r.Path)
		}
	}
	rootReplaced := false
	for _, r := range mf.Replace {
		// replaceViolations 与根 go.mod 共用同一套 probes 判断，这里只改规则 ID 与出处，避免两处口径分叉。
		for _, v := range replaceViolations("desktop/go.mod", rootModule, r.Old.Path, r.New.Path, r.New.Version) {
			out = append(out, violation{ruleDesktopScope, v.Msg})
		}
		if r.Old.Path == rootModule {
			if r.New.Path != ".." || r.New.Version != "" {
				add("desktop/go.mod 必须把根模块 replace 到 \"..\"（本地目录），实际是 %s => %s %s", r.Old.Path, r.New.Path, r.New.Version)
			} else {
				rootReplaced = true
			}
		}
	}
	if !rootReplaced {
		add("desktop/go.mod 缺少 `replace %s => ..`：外壳必须复用同一份仓库里的根模块（web、kernel/apistate、gen/go 等）", rootModule)
	}
	return out
}
