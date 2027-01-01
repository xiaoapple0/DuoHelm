package archtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const realModule = "github.com/xiaoapple0/duohelm"

// checkRepo 解析 root 下的 go.mod 与全部包，返回违反规则表的结果。
func checkRepo(root string) ([]violation, error) {
	mf, err := readModFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, err
	}
	g, err := loadGraph(root, mf.Module.Path)
	if err != nil {
		return nil, err
	}
	probeVs, err := checkProbes(root, mf.Module.Path)
	if err != nil {
		return nil, err
	}
	desktopVs, err := checkDesktop(root, mf.Module.Path)
	if err != nil {
		return nil, err
	}
	out := append(checkImports(g, importRules), checkGoMod(mf)...)
	out = append(out, probeVs...)
	return append(out, desktopVs...), nil
}

// repoRoot 从当前测试目录向上找到声明 realModule 的 go.mod 所在目录。
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		// 用与规则检查同一个解析器：某层 go.mod 解析不了就当作不是目标，继续向上找；找不到会 Fatal，不会静默放行。
		if mf, err := readModFile(filepath.Join(dir, "go.mod")); err == nil && mf.Module.Path == realModule {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("向上没有找到 module %s 的 go.mod", realModule)
		}
		dir = parent
	}
}

// TestRepoFollowsDependencyRules 对真实仓库运行全部规则。
func TestRepoFollowsDependencyRules(t *testing.T) {
	vs, err := checkRepo(repoRoot(t))
	if err != nil {
		t.Fatalf("扫描仓库失败（未知状态，不能当作无违规）: %v", err)
	}
	for _, v := range vs {
		t.Errorf("违反架构约束 %s", v)
	}
}

// R24 的禁止目标 internal/egress 必须真实存在：目录被改名或搬走后，规则表里的 Forbidden 模式匹配不到任何包，
// 规则会静默失效（来源范围是整个模块，不会触发“来源没有匹配到包”）。这属于“未知”，必须失败。
func TestEgressRuleTargetExists(t *testing.T) {
	root := repoRoot(t)
	g, err := loadGraph(root, realModule)
	if err != nil {
		t.Fatalf("扫描仓库失败（未知状态）: %v", err)
	}
	if _, ok := g.Pkgs[realModule+"/internal/egress"]; !ok {
		t.Fatal("R24 的禁止目标 internal/egress 不存在，规则已形同虚设；包被改名或搬走时必须同步更新规则")
	}
}

// R27 的禁止目标 kernel/internal/gatewayclient 同理必须真实存在（R26 的来源模式在目录消失时会自行报“没有匹配到任何包”，R27 的目标不会）。
func TestGatewayclientRuleTargetExists(t *testing.T) {
	root := repoRoot(t)
	g, err := loadGraph(root, realModule)
	if err != nil {
		t.Fatalf("扫描仓库失败（未知状态）: %v", err)
	}
	if _, ok := g.Pkgs[realModule+"/kernel/internal/gatewayclient"]; !ok {
		t.Fatal("R27 的禁止目标 kernel/internal/gatewayclient 不存在，规则已形同虚设；包被改名或搬走时必须同步更新规则")
	}
}

// R31 的禁止目标 kernel/internal/remote 同理必须真实存在（R32 的来源模式在目录消失时会自行报“没有匹配到任何包”，R31 的目标不会）。
func TestRemoteRuleTargetExists(t *testing.T) {
	root := repoRoot(t)
	g, err := loadGraph(root, realModule)
	if err != nil {
		t.Fatalf("扫描仓库失败（未知状态）: %v", err)
	}
	if _, ok := g.Pkgs[realModule+"/kernel/internal/remote"]; !ok {
		t.Fatal("R31 的禁止目标 kernel/internal/remote 不存在，规则已形同虚设；包被改名或搬走时必须同步更新规则")
	}
}

// cleanFiles 是一个满足全部规则的最小模块，每条规则的来源范围都至少有一个包。
func cleanFiles() map[string]string {
	return map[string]string{
		"go.mod":                   "module " + realModule + "\n\ngo 1.26\n",
		"gen/go/duohelm/v1/gen.go": "package v1\n",
		"internal/lib/lib.go":      "package lib\n",
		// Issue #85 G0a（R24）：egress 只能被 gatewayclient 与 update 直接导入，干净模块里两条合法边同时是 R24 的正向对照。
		"internal/egress/e.go": "package egress\n",
		// Issue #87 P8.4b（R33–R36）：pyenv 只用 go-toml 与 testsandbox；update 只用 egress、winacl 与 x/sys（update 的测试文件可以用 testsandbox）；
		// updatecli 只依赖 update。导入它们的合法入口（kernel/cli、daemon、网关命令）放在 TestAllowedRuntimeEdgesAreNotFlagged 里。
		"internal/update/u.go":      importsExt("update", realModule+"/internal/egress", realModule+"/internal/winacl", "golang.org/x/sys/windows"),
		"internal/update/u_test.go": impAs("update", "internal/testsandbox"),
		"internal/updatecli/u.go":   impAs("updatecli", "internal/update"),
		// R38：builtin 只依赖 update 与 updatecli（内置更新配置，只被两个二进制入口导入）。
		"internal/updatecli/builtin/b.go":      importsOf("builtin", "internal/update", "internal/updatecli"),
		"internal/updatecli/builtin/b_test.go": importsOf("builtin", "internal/update", "internal/updatecli"),
		"internal/pyenv/p.go":                  impExt("pyenv", "github.com/pelletier/go-toml/v2"),
		"internal/pyenv/p_test.go":             impAs("pyenv", "internal/testsandbox"),
		// R37：runver 只依赖 store、audit（测试文件可以用 testsandbox），只被 daemon 导入（daemon 的合法导入在 TestAllowedRuntimeEdgesAreNotFlagged 与干净模块的 main.go 里）。
		"kernel/internal/runver/r.go":      importsOf("runver", "kernel/internal/store", "kernel/internal/audit"),
		"kernel/internal/runver/r_test.go": impAs("runver", "internal/testsandbox"),
		// R39：barstore 只依赖 store、marketdata、civil（测试文件可以用 testsandbox）。
		"kernel/internal/marketdata/m.go":               impAs("marketdata", "kernel/internal/scheduler/civil"),
		"kernel/internal/marketdata/barstore/b.go":      importsOf("barstore", "kernel/internal/store", "kernel/internal/marketdata", "kernel/internal/scheduler/civil"),
		"kernel/internal/marketdata/barstore/b_test.go": impAs("barstore", "internal/testsandbox"),
		// R40：历史行情入口不依赖 supervisor 与 scheduler。
		"kernel/internal/marketdata/history/h.go": importsOf("history", "kernel/internal/store", "gen/go/duohelm/v1"),
		// Issue #85 G4b（R25–R30）：gatewayclient 的依赖恰好是 R26 允许的范围（经 secrets 间接依赖 manifest 不被误报）；
		// gwcrypto 只用标准库，测试文件可以用根 internal 的辅助包；网关各包的依赖恰好是 R30 允许的分层（host 是叶子）。
		// host 依赖 proctree 与 pluginipc（R29 唯一允许的方向）与 cmd 依赖 host、kernel/apistate 的正向对照放在 TestAllowedRuntimeEdgesAreNotFlagged 里：
		// 放进干净模块会让那些“proctree / pluginipc / apistate 依赖了 kernel/internal”的反例同时被 R2 报告。
		"kernel/internal/gatewayclient/g.go": importsOf("gatewayclient", "internal/egress", "internal/gwcrypto", "gen/go/duohelm/v1",
			"kernel/internal/store", "kernel/internal/audit", "kernel/internal/secrets", "kernel/internal/eventbus"),
		"internal/gwcrypto/g.go":       "package gwcrypto\n\nimport (\n\t_ \"crypto/ecdsa\"\n\t_ \"crypto/tls\"\n)\n",
		"internal/gwcrypto/g_test.go":  impAs("gwcrypto", "internal/lib"),
		"gateway/internal/state/s.go":  importsOf("state", "internal/gwcrypto"),
		"gateway/internal/auth/a.go":   importsOf("auth", "gateway/internal/state", "internal/gwcrypto"),
		"gateway/internal/guard/g.go":  importsOf("guard", "gateway/internal/state"),
		"gateway/internal/server/s.go": importsOf("server", "gateway/internal/auth", "gateway/internal/guard", "gen/go/duohelm/v1"),
		"gateway/internal/admin/a.go":  importsOf("admin", "gateway/internal/auth", "gateway/internal/guard", "gateway/internal/server", "gateway/internal/state"),
		"gateway/internal/host/h.go":   importsOf("host", "gen/go/duohelm/v1"),
		// M3 的客户端：cli 导入 cobra、tui 导入 charmbracelet 是 R19、R20 允许的方向（干净模块同时是这两条规则的正向对照）。
		"kernel/cli/cli.go":         "package cli\n\nimport (\n\t_ \"" + realModule + "/gen/go/duohelm/v1\"\n\t_ \"github.com/spf13/cobra\"\n)\n",
		"kernel/tui/tui.go":         "package tui\n\nimport (\n\t_ \"" + realModule + "/gen/go/duohelm/v1\"\n\t_ \"github.com/charmbracelet/bubbletea\"\n\t_ \"github.com/charmbracelet/lipgloss\"\n)\n",
		"kernel/internal/core/c.go": "package core\n",
		// M1 的运行时层包（R6–R8）：supervisor 汇合 manifest、proctree、pluginipc；consumer 只依赖 supervisor
		// （它经 supervisor 间接依赖 proctree，必须不被 R8 误报）。
		"kernel/internal/manifest/m.go":   "package manifest\n",
		"internal/proctree/p.go":          "package proctree\n",
		"internal/pluginipc/i.go":         "package pluginipc\n",
		"kernel/internal/supervisor/s.go": "package supervisor\n\nimport (\n\t_ \"" + realModule + "/kernel/internal/manifest\"\n\t_ \"" + realModule + "/internal/pluginipc\"\n\t_ \"" + realModule + "/internal/proctree\"\n)\n",
		"kernel/internal/consumer/c.go":   imp("kernel/internal/supervisor"),
		// M2 的本地基础设施层（R9–R15），每个包的 import 恰好是允许的方向：store 是最底层并独占 SQLite 驱动，
		// audit 依赖 store，config 依赖 store、audit、manifest，secrets 只依赖 manifest，eventbus 是叶子，
		// scheduler（含子包 civil）依赖 store、audit、eventbus、manifest。
		"kernel/internal/store/s.go":           "package store\n\nimport _ \"modernc.org/sqlite\"\n",
		"kernel/internal/audit/a.go":           impAs("audit", "kernel/internal/store"),
		"kernel/internal/config/c.go":          importsOf("config", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/manifest"),
		"kernel/internal/secrets/s.go":         impAs("secrets", "kernel/internal/manifest"),
		"kernel/internal/eventbus/e.go":        "package eventbus\n",
		"kernel/internal/scheduler/s.go":       importsOf("scheduler", "kernel/internal/scheduler/civil", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/eventbus", "kernel/internal/manifest"),
		"kernel/internal/scheduler/civil/c.go": "package civil\n",
		// Issue #86 R4b（R31、R32）：remote 的依赖恰好是 R32 允许的范围（经 secrets 间接依赖 manifest 不被误报），只被 daemon 导入（R31 允许的方向）。
		// 它对 web 的依赖放在 TestAllowedRuntimeEdgesAreNotFlagged 里：放进干净模块会让 R21 里“web 依赖 probes / gateway”的反例经它同时触发 R4、R28。
		"kernel/internal/remote/r.go": importsOf("remote", "gen/go/duohelm/v1", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/secrets"),
		// M3 控制 API 服务端（R16）：只依赖生成契约与 kernel/apistate，不依赖任何其他 kernel/internal 包。
		"kernel/apistate/a.go":     "package apistate\n",
		"kernel/internal/api/a.go": importsOf("api", "gen/go/duohelm/v1", "kernel/apistate"),
		// M3 的客户端连接（R1 的来源）与全局急停（R17、R18）：client 只依赖生成契约与 apistate；halt 只依赖 store、audit、eventbus、scheduler。
		"kernel/client/c.go":        importsOf("client", "gen/go/duohelm/v1", "kernel/apistate"),
		"kernel/internal/halt/h.go": importsOf("halt", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/eventbus", "kernel/internal/scheduler"),
		// duohelm（daemon 与客户端同一个二进制）是 supervisor、基础设施层、api 与 halt 唯一的汇合点，不受 R9–R11、R17 约束。
		"kernel/cmd/duohelm/main.go": "package main\n\nimport (\n" + importLines("kernel/internal/supervisor", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/config",
			"kernel/internal/secrets", "kernel/internal/eventbus", "kernel/internal/scheduler", "kernel/internal/api", "kernel/internal/halt", "kernel/internal/gatewayclient", "kernel/internal/remote") + ")\n\nfunc main() {}\n",
		"kernel/cmd/app/main.go": "package main\n\nimport _ \"" + realModule + "/kernel/internal/core\"\n\nfunc main() {}\n",
		"gateway/cmd/gw/main.go": "package main\n\nimport _ \"" + realModule + "/internal/lib\"\n\nfunc main() {}\n",
		// Issue #84 D3：零构建前端嵌入包只依赖标准库（R21）；桌面外壳是独立模块 desktop/（R22），可以依赖根模块的 web、internal、
		// kernel/apistate、kernel/client、gen/go 与 Wails（Wails 只能出现在这里，R23），但不得依赖 kernel/internal 与 probes。
		"web/embed.go":      "package web\n\nimport (\n\t\"embed\"\n\t\"io/fs\"\n)\n\nvar (\n\t_ embed.FS\n\t_ fs.FS\n)\n",
		"web/embed_test.go": "package web\n\nimport \"testing\"\n\nfunc TestFiles(*testing.T) {}\n",
		"desktop/go.mod":    "module " + realModule + "/desktop\n\ngo 1.26\n\nrequire (\n\t" + realModule + " v0.0.0\n\tgithub.com/wailsapp/wails/v3 v3.1.0\n)\n\nreplace " + realModule + " => ..\n",
		"desktop/cmd/app/main.go": "package main\n\nimport (\n" + importLines("web", "internal/lib", "kernel/apistate", "kernel/client", "gen/go/duohelm/v1") +
			"\t_ \"github.com/wailsapp/wails/v3/pkg/application\"\n)\n\nfunc main() {}\n",
		// 独立模块的探针：不属于根模块，根模块的包扫描不会进入（模块路径固定在 probes/ 下，README 三个小节齐全）
		"probes/p1/go.mod":    "module " + realModule + "/probes/p1\n\ngo 1.26\n",
		"probes/p1/p.go":      "package p1\n\nimport _ \"" + realModule + "/gen/go/duohelm/v1\"\n",
		"probes/p1/README.md": goodProbeReadme,
		// 发布选取：git archive 与 GitHub 源码包据此排除 probes/
		".gitattributes": "* text=auto\nprobes/ export-ignore\n",
	}
}

// goodProbeReadme 是满足 R5 的最小探针 README。
const goodProbeReadme = "# p1\n\n## 运行方法\n\n手动运行 go run .\n\n## 通过标准\n\n退出码为 0\n\n## 实测结论\n\n尚未实测\n"

// gitattributesCase 构造只改 .gitattributes 的反例文件集。
func gitattributesCase(content string) map[string]string {
	return map[string]string{".gitattributes": content}
}

func goWorkCase(content string) map[string]string {
	return map[string]string{"go.work": content}
}

func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func ruleIDs(vs []violation) []string {
	set := map[string]bool{}
	for _, v := range vs {
		set[v.Rule] = true
	}
	return sortedKeys(set)
}

func imp(path string) string { return impAs("bad", path) }

// importsOf 生成属于指定包名的、依次 import 多个项目内包的源文件。
func importsOf(pkg string, paths ...string) string {
	return "package " + pkg + "\n\nimport (\n" + importLines(paths...) + ")\n"
}

func importLines(paths ...string) string {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString("\t_ \"" + realModule + "/" + p + "\"\n")
	}
	return b.String()
}

// impExt 生成 import 一个外部模块包的源文件（go/build 不解析依赖，外部路径不需要真实存在）。
func impExt(pkg, path string) string { return "package " + pkg + "\n\nimport _ \"" + path + "\"\n" }

// importsExt 生成 import 多个外部模块包的源文件。
func importsExt(pkg string, paths ...string) string {
	var b strings.Builder
	b.WriteString("package " + pkg + "\n\nimport (\n")
	for _, p := range paths {
		b.WriteString("\t_ \"" + p + "\"\n")
	}
	b.WriteString(")\n")
	return b.String()
}

// impAs 生成属于指定包名的、只 import 一个包的源文件（同目录的 _test.go 必须与被测包同名）。
func impAs(pkg, path string) string {
	return "package " + pkg + "\n\nimport _ \"" + realModule + "/" + path + "\"\n"
}

// violationCases 为每条规则（以及规则 4 的 go.mod 部分）构造独立的反例：
// 在干净模块上增改文件后，必须恰好只有该规则报错，并且报错信息里带上期望的依赖链或 go.mod 线索。
//
// rule 是期望报错的规则；一处违规同时违反多条规则时（例如 manifest 直接依赖 proctree 同时违反 R6 与 R8）
// 用 "+" 连接全部期望的规则并按字典序排列（"R6+R8"）。每条规则至少要有一个只触发它自己的反例才算被覆盖
// （见 TestEveryRuleHasViolationCase）。
var violationCases = []struct {
	name    string
	rule    string
	files   map[string]string // 覆盖或新增到干净模块上的文件
	mention string
}{
	{"R1 cli 直接依赖 kernel/internal", "R1", map[string]string{"kernel/cli/bad/bad.go": imp("kernel/internal/core")}, "kernel/cli/bad → kernel/internal/core"},
	{"R1 tui 直接依赖 kernel/internal", "R1", map[string]string{"kernel/tui/bad/bad.go": imp("kernel/internal/core")}, "kernel/tui/bad → kernel/internal/core"},
	{"R1 cli 经非 internal 的 kernel 包间接依赖", "R1", map[string]string{
		"kernel/cli/bad/bad.go": imp("kernel/shared"),
		"kernel/shared/s.go":    imp("kernel/internal/core"),
	}, "kernel/cli/bad → kernel/shared → kernel/internal/core"},
	{"R1 cli 的测试文件依赖 kernel/internal", "R1", map[string]string{"kernel/cli/bad/bad.go": "package bad\n", "kernel/cli/bad/bad_test.go": imp("kernel/internal/core")}, "kernel/cli/bad → kernel/internal/core"},
	{"R1 仅 windows 才编译的文件里的违规", "R1", map[string]string{"kernel/cli/bad/bad_windows.go": imp("kernel/internal/core")}, "kernel/cli/bad → kernel/internal/core"},
	{"R1 仅 arm64 才编译的文件里的违规", "R1", map[string]string{"kernel/cli/bad/bad_arm64.go": imp("kernel/internal/core")}, "kernel/cli/bad → kernel/internal/core"},
	{"R1 仅 CGO 关闭才编译的文件里的违规", "R1", map[string]string{"kernel/cli/bad/bad_nocgo.go": "//go:build !cgo\n\n" + imp("kernel/internal/core")}, "kernel/cli/bad → kernel/internal/core"},
	// R1 的来源在 M3.7 扩展到 kernel/apistate、kernel/client（客户端与内核共用的状态文件格式与连接层不得依赖内核内部实现）。
	// apistate 被 api 依赖，所以 apistate 里的违规 import 同时让 api 经它间接依赖 kernel/internal（R16）。
	{"R1 apistate 直接依赖 kernel/internal（api 经它间接依赖，同时违反 R16）", "R1+R16", map[string]string{"kernel/apistate/bad.go": impAs("apistate", "kernel/internal/core")}, "kernel/apistate → kernel/internal/core"},
	{"R1 client 直接依赖 kernel/internal", "R1", map[string]string{"kernel/client/bad.go": impAs("client", "kernel/internal/core")}, "kernel/client → kernel/internal/core"},
	{"R1 client 的子包依赖 kernel/internal", "R1", map[string]string{"kernel/client/sub/bad.go": imp("kernel/internal/core")}, "kernel/client/sub → kernel/internal/core"},
	{"R1 apistate 的测试文件依赖 kernel/internal", "R1", map[string]string{"kernel/apistate/bad_test.go": impAs("apistate", "kernel/internal/core")}, "kernel/apistate → kernel/internal/core"},
	{"R1 client 经非 internal 的 kernel 包间接依赖", "R1", map[string]string{
		"kernel/client/bad.go": impAs("client", "kernel/shared"),
		"kernel/shared/s.go":   imp("kernel/internal/core"),
	}, "kernel/client → kernel/shared → kernel/internal/core"},
	{"R1 apistate 依赖 halt（同时违反 R16、R17）", "R1+R16+R17", map[string]string{"kernel/apistate/bad.go": impAs("apistate", "kernel/internal/halt")}, "kernel/apistate → kernel/internal/halt"},
	{"R2 gateway 直接依赖 kernel/internal", "R2", map[string]string{"gateway/bad/bad.go": imp("kernel/internal/core")}, "gateway/bad → kernel/internal/core"},
	{"R2 gateway 经 kernel 包间接依赖", "R2", map[string]string{
		"gateway/bad/bad.go": imp("kernel/shared"),
		"kernel/shared/s.go": imp("kernel/internal/core"),
	}, "gateway/bad → kernel/shared → kernel/internal/core"},
	{"R3 internal 依赖 kernel", "R3", map[string]string{"internal/bad/bad.go": imp("kernel/shared"), "kernel/shared/s.go": "package shared\n"}, "internal/bad → kernel/shared"},
	{"R3 internal 依赖 gateway", "R3", map[string]string{"internal/bad/bad.go": imp("gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "internal/bad → gateway/shared"},
	{"R4 kernel 依赖 probes", "R4", map[string]string{"kernel/cmd/bad/bad.go": imp("probes/p1")}, "kernel/cmd/bad → probes/p1"},
	{"R4 gateway 依赖 probes", "R4", map[string]string{"gateway/cmd/bad/bad.go": imp("probes/p1")}, "gateway/cmd/bad → probes/p1"},
	{"R4 gen 依赖 probes", "R4", map[string]string{"gen/go/bad/bad.go": imp("probes/p1")}, "gen/go/bad → probes/p1"},
	{"R4 根 internal 依赖 probes", "R4", map[string]string{"internal/bad/bad.go": imp("probes/p1")}, "internal/bad → probes/p1"},
	{"R4 经中间包间接依赖 probes", "R4", map[string]string{
		"kernel/cmd/bad/bad.go": imp("internal/mid"),
		"internal/mid/m.go":     imp("probes/p1"),
	}, "kernel/cmd/bad → internal/mid → probes/p1"},
	{"R4 go.mod require probes 模块", "R4", map[string]string{
		"go.mod": "module " + realModule + "\n\ngo 1.26\n\nrequire " + realModule + "/probes/p1 v0.0.0\n",
	}, "go.mod 不得 require probes 模块"},
	{"R4 go.mod replace probes 模块", "R4", map[string]string{
		"go.mod": "module " + realModule + "\n\ngo 1.26\n\nreplace " + realModule + "/probes/p1 => example.com/other v1.0.0\n",
	}, "go.mod 不得 replace probes 模块"},
	{"R4 go.mod replace 到 probes 目录", "R4", map[string]string{
		"go.mod": "module " + realModule + "\n\ngo 1.26\n\nreplace example.com/dep => ./probes/p1\n",
	}, "go.mod 不得 replace 到 probes 目录"},
	{"R4 go.mod replace 到带版本的 probes 模块", "R4", map[string]string{
		"go.mod": "module " + realModule + "\n\ngo 1.26\n\nreplace example.com/dep => " + realModule + "/probes/p1 v0.0.0\n",
	}, "go.mod 不得 replace 到 probes 模块"},
	{"R4 go.mod replace 到大小写不同的 probes 目录", "R4", map[string]string{
		"go.mod": "module " + realModule + "\n\ngo 1.26\n\nreplace example.com/dep => ./Probes/p1\n",
	}, "go.mod 不得 replace 到 probes 目录"},
	{"R1 cli 的外部测试包依赖 kernel/internal", "R1", map[string]string{
		"kernel/cli/bad/bad.go":        "package bad\n",
		"kernel/cli/bad/bad_x_test.go": "package bad_test\n\nimport _ \"" + realModule + "/kernel/internal/core\"\n",
	}, "kernel/cli/bad → kernel/internal/core"},
	{"R1 cli 下名为 go.mod 的目录不是独立模块", "R1", map[string]string{
		"kernel/cli/bad/bad.go":          imp("kernel/internal/core"),
		"kernel/cli/bad/go.mod/keep.txt": "这是目录，不是模块文件\n",
	}, "kernel/cli/bad → kernel/internal/core"},

	// R4：探针必须与根模块隔离
	{"R4 探针目录没有 go.mod", "R4", map[string]string{"probes/p2/p.go": "package p2\n", "probes/p2/README.md": goodProbeReadme}, "probes/p2 没有自己的 go.mod"},
	{"R4 探针的 go.mod 是目录而不是文件", "R4", map[string]string{"probes/p2/go.mod/keep.txt": "目录\n", "probes/p2/README.md": goodProbeReadme}, "probes/p2 没有自己的 go.mod"},
	{"R4 探针模块路径不在 probes/ 下", "R4", map[string]string{"probes/p1/go.mod": "module example.com/p1\n\ngo 1.26\n"}, "模块路径是 \"example.com/p1\""},
	{"R4 探针模块路径与目录名不一致", "R4", map[string]string{"probes/p1/go.mod": "module " + realModule + "/probes/other\n\ngo 1.26\n"}, "约定必须是 \"" + realModule + "/probes/p1\""},
	{"R4 go.work use 探针", "R4", goWorkCase("go 1.26\n\nuse (\n\t.\n\t./probes/p1\n)\n"), "go.work 不得 use probes 目录：./probes/p1"},
	{"R4 go.work 单行 use 探针", "R4", goWorkCase("go 1.26\n\nuse .\nuse ./probes/p1\n"), "go.work 不得 use probes 目录：./probes/p1"},
	{"R4 go.work 以 .. 绕路 use 探针", "R4", goWorkCase("go 1.26\n\nuse ./kernel/../probes/p1\n"), "go.work 不得 use probes 目录"},
	{"R4 go.work use 大小写不同的探针目录", "R4", goWorkCase("go 1.26\n\nuse ./Probes/p1\n"), "go.work 不得 use probes 目录"},
	{"R4 go.work replace 到探针目录", "R4", goWorkCase("go 1.26\n\nuse .\nreplace example.com/dep => ./probes/p1\n"), "go.work 不得 replace 到 probes 目录"},
	{"R4 子目录里的 go.work use 探针", "R4", map[string]string{"tools/go.work": "go 1.26\n\nuse ../probes/p1\n"}, "tools/go.work 不得 use probes 目录"},
	// 审核发现的漏报（PR 审核第 1、3 项）：probes/ 根目录本身没有 go.mod，直接放 .go 文件会并入根模块；
	// go.work 在 probes/ 内时，use / replace 的相对路径要按 go.work 所在目录解析。
	{"R4 probes 根目录下直接放 .go 文件", "R4", map[string]string{"probes/stray.go": "package probes\n"}, "probes/stray.go 不得直接放在 probes/ 根目录"},
	{"R4 probes 根目录下直接放 _test.go 文件", "R4", map[string]string{"probes/stray_test.go": "package probes\n"}, "probes/stray_test.go 不得直接放在 probes/ 根目录"},
	{"R4 probes 根目录下直接放 go.mod", "R4", map[string]string{"probes/go.mod": "module " + realModule + "/probes\n\ngo 1.26\n"}, "probes/go.mod 不得直接放在 probes/ 根目录"},
	{"R4 probes 里的 go.work use 相对路径", "R4", map[string]string{"probes/go.work": "go 1.26\n\nuse ./p1\n"}, "probes/go.work 不得 use probes 目录：./p1"},
	{"R4 探针里的 go.work use 当前目录", "R4", map[string]string{"probes/p1/go.work": "go 1.26\n\nuse .\n"}, "probes/p1/go.work 不得 use probes 目录：."},
	{"R4 probes 里的 go.work replace 到相对目录", "R4", map[string]string{"probes/go.work": "go 1.26\n\nreplace example.com/dep => ./p1\n"}, "probes/go.work 不得 replace 到 probes 目录"},
	{"R4 .gitattributes 没有 probes 规则", "R4", gitattributesCase("* text=auto\n"), ".gitattributes 必须让 probes/ 目录整体 export-ignore"},
	{"R4 .gitattributes 的 export-ignore 被后面的行取消", "R4", gitattributesCase("probes/ export-ignore\nprobes/ -export-ignore\n"), ".gitattributes 必须让 probes/ 目录整体 export-ignore"},
	{"R4 .gitattributes 只排除了 probes 的某个子目录", "R4", gitattributesCase("probes/p1 export-ignore\n"), ".gitattributes 必须让 probes/ 目录整体 export-ignore"},
	{"R4 .gitattributes 的规则写在注释里", "R4", gitattributesCase("# probes/ export-ignore\n"), ".gitattributes 必须让 probes/ 目录整体 export-ignore"},

	// R5：探针自带 README
	{"R5 探针没有 README", "R5", map[string]string{"probes/p2/go.mod": "module " + realModule + "/probes/p2\n\ngo 1.26\n"}, "probes/p2 缺少 README.md"},
	{"R5 README 缺通过标准", "R5", map[string]string{"probes/p1/README.md": "# p1\n\n## 运行方法\n\n手动运行\n\n## 实测结论\n\n尚未实测\n"}, "缺少「## 通过标准」"},
	{"R5 README 的小节是空的", "R5", map[string]string{"probes/p1/README.md": "# p1\n\n## 运行方法\n\n手动运行\n\n## 通过标准\n\n## 实测结论\n\n尚未实测\n"}, "「## 通过标准」小节是空的"},
	{"R5 README 的标题只出现在代码块里", "R5", map[string]string{"probes/p1/README.md": "# p1\n\n## 运行方法\n\n手动运行\n\n## 通过标准\n\n退出码为 0\n\n```markdown\n## 实测结论\n\n示例\n```\n"}, "缺少「## 实测结论」"},
	{"R5 README 的标题是三级标题", "R5", map[string]string{"probes/p1/README.md": "# p1\n\n## 运行方法\n\n手动运行\n\n## 通过标准\n\n退出码为 0\n\n### 实测结论\n\n尚未实测\n"}, "缺少「## 实测结论」"},

	// R6：清单解析层不依赖运行时层
	{"R6 manifest 依赖 supervisor", "R6", map[string]string{"kernel/internal/manifest/bad/bad.go": imp("kernel/internal/supervisor")}, "kernel/internal/manifest/bad → kernel/internal/supervisor"},
	{"R6 manifest 依赖 pluginipc", "R6", map[string]string{"kernel/internal/manifest/bad/bad.go": imp("internal/pluginipc")}, "kernel/internal/manifest/bad → internal/pluginipc"},
	// manifest 自己的包文件被 config、secrets、scheduler 依赖，所以它依赖运行时层时这些基础设施包也经它间接依赖运行时层（R9）；
	// 放进无人导入的子包（manifest/bad）的反例不受此影响，才是只触发 R6 的写法。
	{"R6 manifest 依赖 proctree（同时违反 R8，基础设施层经它间接依赖，同时违反 R9）", "R6+R8+R9", map[string]string{"kernel/internal/manifest/m.go": imp("internal/proctree")}, "kernel/internal/manifest → internal/proctree"},
	{"R6 manifest 的测试文件依赖 supervisor", "R6", map[string]string{"kernel/internal/manifest/m_test.go": impAs("manifest", "kernel/internal/supervisor")}, "kernel/internal/manifest → kernel/internal/supervisor"},
	{"R6 manifest 的外部测试包依赖 pluginipc", "R6", map[string]string{"kernel/internal/manifest/m_x_test.go": "package manifest_test\n\nimport _ \"" + realModule + "/internal/pluginipc\"\n"}, "kernel/internal/manifest → internal/pluginipc"},
	{"R6 manifest 的子包经中间包间接依赖 pluginipc", "R6", map[string]string{
		"kernel/internal/manifest/bad/bad.go": imp("kernel/internal/mid"),
		"kernel/internal/mid/mid.go":          imp("internal/pluginipc"),
	}, "kernel/internal/manifest/bad → kernel/internal/mid → internal/pluginipc"},

	// R7：proctree 与 pluginipc 互不依赖，且都不依赖 supervisor
	{"R7 proctree 依赖 pluginipc", "R7", map[string]string{"internal/proctree/p.go": imp("internal/pluginipc")}, "internal/proctree → internal/pluginipc"},
	{"R7 pluginipc 依赖 proctree（同时违反 R8）", "R7+R8", map[string]string{"internal/pluginipc/i.go": imp("internal/proctree")}, "internal/pluginipc → internal/proctree"},
	{"R7 proctree 依赖 supervisor（根 internal 同时违反 R3）", "R3+R7", map[string]string{"internal/proctree/p.go": imp("kernel/internal/supervisor")}, "internal/proctree → kernel/internal/supervisor"},
	{"R7 pluginipc 依赖 supervisor（根 internal 同时违反 R3）", "R3+R7", map[string]string{"internal/pluginipc/i.go": imp("kernel/internal/supervisor")}, "internal/pluginipc → kernel/internal/supervisor"},
	{"R7 pluginipc 的子包依赖 supervisor（根 internal 同时违反 R3）", "R3+R7", map[string]string{"internal/pluginipc/sub/s.go": imp("kernel/internal/supervisor")}, "internal/pluginipc/sub → kernel/internal/supervisor"},
	{"R7 proctree 的测试文件依赖 pluginipc", "R7", map[string]string{"internal/proctree/p_test.go": impAs("proctree", "internal/pluginipc")}, "internal/proctree → internal/pluginipc"},
	{"R7 proctree 经中间包间接依赖 supervisor（根 internal 同时违反 R3）", "R3+R7", map[string]string{
		"internal/proctree/p.go":     imp("kernel/internal/mid"),
		"kernel/internal/mid/mid.go": imp("kernel/internal/supervisor"),
	}, "internal/proctree → kernel/internal/mid → kernel/internal/supervisor"},

	// R8：除 supervisor 外不得直接依赖 proctree
	{"R8 其他内部包依赖 proctree", "R8", map[string]string{"kernel/internal/core/c.go": imp("internal/proctree")}, "kernel/internal/core → internal/proctree"},
	{"R8 其他内部包的子包依赖 proctree", "R8", map[string]string{"kernel/internal/core/sub/s.go": imp("internal/proctree")}, "kernel/internal/core/sub → internal/proctree"},
	{"R8 其他内部包的测试文件依赖 proctree", "R8", map[string]string{"kernel/internal/core/c_test.go": impAs("core", "internal/proctree")}, "kernel/internal/core → internal/proctree"},
	{"R8 根 internal 的其他包依赖 proctree", "R8", map[string]string{"internal/lib/x.go": impAs("lib", "internal/proctree")}, "internal/lib → internal/proctree"},
	{"R8 根 internal 的其他包的测试文件依赖 proctree", "R8", map[string]string{"internal/lib/x_test.go": impAs("lib", "internal/proctree")}, "internal/lib → internal/proctree"},
	{"R8 经 supervisor 的消费者另外直接依赖 proctree", "R8", map[string]string{"kernel/internal/consumer/c2.go": imp("internal/proctree")}, "kernel/internal/consumer → internal/proctree"},

	// R9：基础设施层不依赖插件运行时层。同一目录里新增文件时包名要与已有文件一致（impAs），
	// 放进无人导入的子包则不会经 store、eventbus 等被其他包间接依赖而同时触发别的规则。
	{"R9 store 依赖 supervisor（同时违反 R12）", "R12+R9", map[string]string{"kernel/internal/store/bad/bad.go": imp("kernel/internal/supervisor")}, "kernel/internal/store/bad → kernel/internal/supervisor"},
	{"R9 audit 依赖 pluginipc", "R9", map[string]string{"kernel/internal/audit/x.go": impAs("audit", "internal/pluginipc")}, "kernel/internal/audit → internal/pluginipc"},
	{"R9 config 依赖 supervisor", "R9", map[string]string{"kernel/internal/config/x.go": impAs("config", "kernel/internal/supervisor")}, "kernel/internal/config → kernel/internal/supervisor"},
	{"R9 secrets 依赖 pluginipc", "R9", map[string]string{"kernel/internal/secrets/x.go": impAs("secrets", "internal/pluginipc")}, "kernel/internal/secrets → internal/pluginipc"},
	{"R9 scheduler 依赖 supervisor", "R9", map[string]string{"kernel/internal/scheduler/x.go": impAs("scheduler", "kernel/internal/supervisor")}, "kernel/internal/scheduler → kernel/internal/supervisor"},
	{"R9 scheduler 的子包依赖 pluginipc", "R9", map[string]string{"kernel/internal/scheduler/civil/x.go": impAs("civil", "internal/pluginipc")}, "kernel/internal/scheduler/civil → internal/pluginipc"},
	{"R9 config 的测试文件依赖 supervisor", "R9", map[string]string{"kernel/internal/config/x_test.go": impAs("config", "kernel/internal/supervisor")}, "kernel/internal/config → kernel/internal/supervisor"},
	{"R9 store 经中间包间接依赖 pluginipc（直接导入中间包同时违反 R12）", "R12+R9", map[string]string{
		"kernel/internal/store/bad/bad.go": imp("kernel/internal/mid"),
		"kernel/internal/mid/mid.go":       imp("internal/pluginipc"),
	}, "kernel/internal/store/bad → kernel/internal/mid → internal/pluginipc"},
	// proctree 同时被 R8（只有 supervisor 可以直接依赖它）禁止，没有只触发 R9 的写法。
	{"R9 audit 依赖 proctree（同时违反 R8）", "R8+R9", map[string]string{"kernel/internal/audit/x.go": impAs("audit", "internal/proctree")}, "kernel/internal/audit → internal/proctree"},
	{"R9 eventbus 依赖 supervisor（同时违反 R10）", "R10+R9", map[string]string{"kernel/internal/eventbus/x.go": impAs("eventbus", "kernel/internal/supervisor")}, "kernel/internal/eventbus → kernel/internal/supervisor"},

	// R10：eventbus 是叶子包，不依赖任何 kernel/internal 包。
	{"R10 eventbus 依赖 store", "R10", map[string]string{"kernel/internal/eventbus/x.go": impAs("eventbus", "kernel/internal/store")}, "kernel/internal/eventbus → kernel/internal/store"},
	{"R10 eventbus 依赖 manifest", "R10", map[string]string{"kernel/internal/eventbus/x.go": impAs("eventbus", "kernel/internal/manifest")}, "kernel/internal/eventbus → kernel/internal/manifest"},
	{"R10 eventbus 依赖其他内部包", "R10", map[string]string{"kernel/internal/eventbus/x.go": impAs("eventbus", "kernel/internal/core")}, "kernel/internal/eventbus → kernel/internal/core"},
	{"R10 eventbus 的测试文件依赖内部包", "R10", map[string]string{"kernel/internal/eventbus/x_test.go": impAs("eventbus", "kernel/internal/core")}, "kernel/internal/eventbus → kernel/internal/core"},
	{"R10 eventbus 的外部测试包依赖内部包", "R10", map[string]string{"kernel/internal/eventbus/x_x_test.go": "package eventbus_test\n\nimport _ \"" + realModule + "/kernel/internal/core\"\n"}, "kernel/internal/eventbus → kernel/internal/core"},
	{"R10 eventbus 的子包依赖内部包", "R10", map[string]string{"kernel/internal/eventbus/sub/s.go": imp("kernel/internal/core")}, "kernel/internal/eventbus/sub → kernel/internal/core"},
	{"R10 eventbus 经中间包间接依赖内部包", "R10", map[string]string{
		"kernel/internal/eventbus/x.go": impAs("eventbus", "kernel/shared"),
		"kernel/shared/s.go":            imp("kernel/internal/core"),
	}, "kernel/internal/eventbus → kernel/shared → kernel/internal/core"},

	// R11：运行时层与清单层不反向依赖基础设施层。manifest 不能指向 audit：secrets 依赖 manifest，会经它间接依赖 audit 而同时违反 R14。
	{"R11 manifest 依赖 store", "R11", map[string]string{"kernel/internal/manifest/x.go": impAs("manifest", "kernel/internal/store")}, "kernel/internal/manifest → kernel/internal/store"},
	{"R11 manifest 依赖 eventbus", "R11", map[string]string{"kernel/internal/manifest/x.go": impAs("manifest", "kernel/internal/eventbus")}, "kernel/internal/manifest → kernel/internal/eventbus"},
	{"R11 supervisor 依赖 config", "R11", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "kernel/internal/config")}, "kernel/internal/supervisor → kernel/internal/config"},
	{"R11 supervisor 依赖 audit（daemon 才是汇合点）", "R11", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "kernel/internal/audit")}, "kernel/internal/supervisor → kernel/internal/audit"},
	{"R11 supervisor 依赖 secrets", "R11", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "kernel/internal/secrets")}, "kernel/internal/supervisor → kernel/internal/secrets"},
	{"R11 supervisor 依赖 scheduler", "R11", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "kernel/internal/scheduler")}, "kernel/internal/supervisor → kernel/internal/scheduler"},
	{"R11 proctree 依赖 audit（根 internal 同时违反 R3）", "R11+R3", map[string]string{"internal/proctree/x.go": impAs("proctree", "kernel/internal/audit")}, "internal/proctree → kernel/internal/audit"},
	{"R11 pluginipc 依赖 secrets（根 internal 同时违反 R3）", "R11+R3", map[string]string{"internal/pluginipc/x.go": impAs("pluginipc", "kernel/internal/secrets")}, "internal/pluginipc → kernel/internal/secrets"},
	{"R11 pluginipc 的子包依赖 scheduler（根 internal 同时违反 R3）", "R11+R3", map[string]string{"internal/pluginipc/sub/s.go": imp("kernel/internal/scheduler")}, "internal/pluginipc/sub → kernel/internal/scheduler"},
	{"R11 supervisor 的测试文件依赖 store", "R11", map[string]string{"kernel/internal/supervisor/x_test.go": impAs("supervisor", "kernel/internal/store")}, "kernel/internal/supervisor → kernel/internal/store"},
	{"R11 manifest 经中间包间接依赖 store", "R11", map[string]string{
		"kernel/internal/manifest/x.go": impAs("manifest", "kernel/internal/mid"),
		"kernel/internal/mid/mid.go":    imp("kernel/internal/store"),
	}, "kernel/internal/manifest → kernel/internal/mid → kernel/internal/store"},

	// R12：store 是最底层。root 包里的违规会被依赖 store 的 audit 间接继承（同时违反 R13），所以单独成立的反例放进子包。
	{"R12 store 的子包依赖 audit", "R12", map[string]string{"kernel/internal/store/bad/bad.go": imp("kernel/internal/audit")}, "kernel/internal/store/bad → kernel/internal/audit"},
	{"R12 store 的子包依赖 config", "R12", map[string]string{"kernel/internal/store/bad/bad.go": imp("kernel/internal/config")}, "kernel/internal/store/bad → kernel/internal/config"},
	{"R12 store 的子包依赖 secrets", "R12", map[string]string{"kernel/internal/store/bad/bad.go": imp("kernel/internal/secrets")}, "kernel/internal/store/bad → kernel/internal/secrets"},
	{"R12 store 的子包依赖 eventbus", "R12", map[string]string{"kernel/internal/store/bad/bad.go": imp("kernel/internal/eventbus")}, "kernel/internal/store/bad → kernel/internal/eventbus"},
	{"R12 store 的子包依赖 scheduler", "R12", map[string]string{"kernel/internal/store/bad/bad.go": imp("kernel/internal/scheduler")}, "kernel/internal/store/bad → kernel/internal/scheduler"},
	// R12 第二组：直接导入 kernel/ 下任何其他包都违规，包括黑名单里没有、将来才出现的包。
	{"R12 store 依赖行情包", "R12", map[string]string{"kernel/internal/store/x.go": impAs("store", "kernel/internal/marketdata"), "kernel/internal/marketdata/m.go": "package marketdata\n"}, "kernel/internal/store → kernel/internal/marketdata"},
	{"R12 store 的子包依赖行情包", "R12", map[string]string{"kernel/internal/store/bad/bad.go": imp("kernel/internal/marketdata"), "kernel/internal/marketdata/m.go": "package marketdata\n"}, "kernel/internal/store/bad → kernel/internal/marketdata"},
	{"R12 store 的测试文件依赖 core", "R12", map[string]string{"kernel/internal/store/x_test.go": impAs("store", "kernel/internal/core")}, "kernel/internal/store → kernel/internal/core"},
	{"R12 store 的外部测试包依赖 kernel/apistate", "R12", map[string]string{"kernel/internal/store/x_x_test.go": "package store_test\n\nimport _ \"" + realModule + "/kernel/apistate\"\n"}, "kernel/internal/store → kernel/apistate"},
	{"R12 store 依赖 audit", "R12", map[string]string{"kernel/internal/store/x.go": impAs("store", "kernel/internal/audit")}, "kernel/internal/store → kernel/internal/audit"},
	{"R12 store 的测试文件依赖 audit", "R12", map[string]string{"kernel/internal/store/x_test.go": impAs("store", "kernel/internal/audit")}, "kernel/internal/store → kernel/internal/audit"},
	{"R12 store 经中间包间接依赖 config", "R12", map[string]string{
		"kernel/internal/store/bad/bad.go": imp("kernel/internal/mid"),
		"kernel/internal/mid/mid.go":       imp("kernel/internal/config"),
	}, "kernel/internal/store/bad → kernel/internal/mid → kernel/internal/config"},
	{"R12 store 依赖 eventbus（audit 经 store 间接依赖，同时违反 R13）", "R12+R13", map[string]string{"kernel/internal/store/x.go": impAs("store", "kernel/internal/eventbus")}, "kernel/internal/store → kernel/internal/eventbus"},

	// R13：audit 只依赖 store。
	{"R13 audit 依赖 config", "R13", map[string]string{"kernel/internal/audit/x.go": impAs("audit", "kernel/internal/config")}, "kernel/internal/audit → kernel/internal/config"},
	{"R13 audit 依赖 secrets", "R13", map[string]string{"kernel/internal/audit/x.go": impAs("audit", "kernel/internal/secrets")}, "kernel/internal/audit → kernel/internal/secrets"},
	{"R13 audit 依赖 scheduler", "R13", map[string]string{"kernel/internal/audit/x.go": impAs("audit", "kernel/internal/scheduler")}, "kernel/internal/audit → kernel/internal/scheduler"},
	{"R13 audit 依赖 eventbus", "R13", map[string]string{"kernel/internal/audit/x.go": impAs("audit", "kernel/internal/eventbus")}, "kernel/internal/audit → kernel/internal/eventbus"},
	{"R13 audit 的测试文件依赖 config", "R13", map[string]string{"kernel/internal/audit/x_test.go": impAs("audit", "kernel/internal/config")}, "kernel/internal/audit → kernel/internal/config"},
	{"R13 audit 的子包依赖 scheduler", "R13", map[string]string{"kernel/internal/audit/sub/s.go": imp("kernel/internal/scheduler")}, "kernel/internal/audit/sub → kernel/internal/scheduler"},
	{"R13 audit 经中间包间接依赖 secrets", "R13", map[string]string{
		"kernel/internal/audit/x.go": impAs("audit", "kernel/internal/mid"),
		"kernel/internal/mid/mid.go": imp("kernel/internal/secrets"),
	}, "kernel/internal/audit → kernel/internal/mid → kernel/internal/secrets"},

	// R14：secrets 不依赖 audit、config、scheduler。
	{"R14 secrets 依赖 audit", "R14", map[string]string{"kernel/internal/secrets/x.go": impAs("secrets", "kernel/internal/audit")}, "kernel/internal/secrets → kernel/internal/audit"},
	{"R14 secrets 依赖 config", "R14", map[string]string{"kernel/internal/secrets/x.go": impAs("secrets", "kernel/internal/config")}, "kernel/internal/secrets → kernel/internal/config"},
	{"R14 secrets 依赖 scheduler", "R14", map[string]string{"kernel/internal/secrets/x.go": impAs("secrets", "kernel/internal/scheduler")}, "kernel/internal/secrets → kernel/internal/scheduler"},
	{"R14 secrets 的测试文件依赖 audit", "R14", map[string]string{"kernel/internal/secrets/x_test.go": impAs("secrets", "kernel/internal/audit")}, "kernel/internal/secrets → kernel/internal/audit"},
	{"R14 secrets 的子包依赖 config", "R14", map[string]string{"kernel/internal/secrets/sub/s.go": imp("kernel/internal/config")}, "kernel/internal/secrets/sub → kernel/internal/config"},
	{"R14 secrets 经中间包间接依赖 audit", "R14", map[string]string{
		"kernel/internal/secrets/x.go": impAs("secrets", "kernel/internal/mid"),
		"kernel/internal/mid/mid.go":   imp("kernel/internal/audit"),
	}, "kernel/internal/secrets → kernel/internal/mid → kernel/internal/audit"},

	// R15：只有 kernel/internal/store 可以直接导入 modernc.org/sqlite。
	{"R15 其他内部包导入 SQLite 驱动", "R15", map[string]string{"kernel/internal/core/db.go": impExt("core", "modernc.org/sqlite")}, "kernel/internal/core → modernc.org/sqlite"},
	{"R15 audit 的测试文件导入 SQLite 驱动", "R15", map[string]string{"kernel/internal/audit/x_test.go": impExt("audit", "modernc.org/sqlite")}, "kernel/internal/audit → modernc.org/sqlite"},
	{"R15 audit 的外部测试包导入 SQLite 驱动", "R15", map[string]string{"kernel/internal/audit/x_x_test.go": impExt("audit_test", "modernc.org/sqlite")}, "kernel/internal/audit → modernc.org/sqlite"},
	{"R15 导入驱动的子路径 lib", "R15", map[string]string{"kernel/internal/core/db.go": impExt("core", "modernc.org/sqlite/lib")}, "kernel/internal/core → modernc.org/sqlite/lib"},
	{"R15 kernel/cmd 导入 SQLite 驱动", "R15", map[string]string{"kernel/cmd/bad/main.go": impExt("main", "modernc.org/sqlite")}, "kernel/cmd/bad → modernc.org/sqlite"},
	{"R15 gateway 导入 SQLite 驱动", "R15", map[string]string{"gateway/bad/bad.go": impExt("bad", "modernc.org/sqlite")}, "gateway/bad → modernc.org/sqlite"},
	{"R15 根 internal 导入 SQLite 驱动", "R15", map[string]string{"internal/bad/bad.go": impExt("bad", "modernc.org/sqlite")}, "internal/bad → modernc.org/sqlite"},
	{"R15 gen 导入 SQLite 驱动", "R15", map[string]string{"gen/go/bad/bad.go": impExt("bad", "modernc.org/sqlite")}, "gen/go/bad → modernc.org/sqlite"},
	{"R15 store 的子包不在豁免范围", "R15", map[string]string{"kernel/internal/store/sub/s.go": impExt("sub", "modernc.org/sqlite")}, "kernel/internal/store/sub → modernc.org/sqlite"},
	{"R15 scheduler 导入 SQLite 驱动", "R15", map[string]string{"kernel/internal/scheduler/db.go": impExt("scheduler", "modernc.org/sqlite")}, "kernel/internal/scheduler → modernc.org/sqlite"},

	// R16：控制 API 服务端 api 不依赖任何其他 kernel/internal 包，且必须保持单包。
	{"R16 api 依赖 store", "R16", map[string]string{"kernel/internal/api/x.go": impAs("api", "kernel/internal/store")}, "kernel/internal/api → kernel/internal/store"},
	{"R16 api 依赖 core", "R16", map[string]string{"kernel/internal/api/x.go": impAs("api", "kernel/internal/core")}, "kernel/internal/api → kernel/internal/core"},
	{"R16 api 的测试文件依赖内部包", "R16", map[string]string{"kernel/internal/api/x_test.go": impAs("api", "kernel/internal/core")}, "kernel/internal/api → kernel/internal/core"},
	{"R16 api 的外部测试包依赖内部包", "R16", map[string]string{"kernel/internal/api/x_x_test.go": "package api_test\n\nimport _ \"" + realModule + "/kernel/internal/core\"\n"}, "kernel/internal/api → kernel/internal/core"},
	{"R16 api 的子包依赖内部包", "R16", map[string]string{"kernel/internal/api/sub/s.go": imp("kernel/internal/core")}, "kernel/internal/api/sub → kernel/internal/core"},
	{"R16 api 的子包依赖 api 本身（必须保持单包）", "R16", map[string]string{"kernel/internal/api/sub/s.go": imp("kernel/internal/api")}, "kernel/internal/api/sub → kernel/internal/api"},
	{"R16 api 经中间包间接依赖内部包", "R16", map[string]string{
		"kernel/internal/api/x.go": impAs("api", "kernel/shared"),
		"kernel/shared/s.go":       imp("kernel/internal/core"),
	}, "kernel/internal/api → kernel/shared → kernel/internal/core"},
	{"R16 api 依赖 halt 这类将来的适配对象", "R16", map[string]string{"kernel/internal/api/x.go": impAs("api", "kernel/internal/halt"), "kernel/internal/halt/h.go": "package halt\n"}, "kernel/internal/api → kernel/internal/halt"},

	// R17：除 kernel/cmd/duohelm 与包自身外，任何包（含测试文件）不得直接导入 api 与 halt。
	{"R17 其他 kernel 包导入 api", "R17", map[string]string{"kernel/shared/s.go": impAs("shared", "kernel/internal/api")}, "kernel/shared → kernel/internal/api"},
	{"R17 其他 kernel 包导入 halt", "R17", map[string]string{"kernel/shared/s.go": impAs("shared", "kernel/internal/halt")}, "kernel/shared → kernel/internal/halt"},
	{"R17 内部包导入 halt", "R17", map[string]string{"kernel/internal/core/x.go": impAs("core", "kernel/internal/halt")}, "kernel/internal/core → kernel/internal/halt"},
	{"R17 scheduler 的测试文件导入 halt（应使用假 Gate）", "R17", map[string]string{"kernel/internal/scheduler/x_test.go": impAs("scheduler", "kernel/internal/halt")}, "kernel/internal/scheduler → kernel/internal/halt"},
	{"R17 core 的外部测试包导入 halt", "R17", map[string]string{"kernel/internal/core/x_x_test.go": "package core_test\n\nimport _ \"" + realModule + "/kernel/internal/halt\"\n"}, "kernel/internal/core → kernel/internal/halt"},
	{"R17 kernel/cmd 下的其他命令导入 api", "R17", map[string]string{"kernel/cmd/bad/main.go": imp("kernel/internal/api")}, "kernel/cmd/bad → kernel/internal/api"},
	{"R17 kernel/cmd/duohelm 的子包不在豁免范围", "R17", map[string]string{"kernel/cmd/duohelm/sub/s.go": imp("kernel/internal/halt")}, "kernel/cmd/duohelm/sub → kernel/internal/halt"},
	{"R17 gen 导入 halt", "R17", map[string]string{"gen/go/bad/bad.go": imp("kernel/internal/halt")}, "gen/go/bad → kernel/internal/halt"},
	{"R17 根 internal 导入 api（同时违反 R3）", "R17+R3", map[string]string{"internal/bad/bad.go": imp("kernel/internal/api")}, "internal/bad → kernel/internal/api"},
	{"R17 导入 halt 的子包", "R17", map[string]string{"kernel/shared/s.go": impAs("shared", "kernel/internal/halt/sub"), "kernel/internal/halt/sub/h.go": "package sub\n"}, "kernel/shared → kernel/internal/halt/sub"},

	// R18：halt 只可依赖 store、audit、eventbus、scheduler，不得依赖 config、supervisor、proctree、pluginipc、secrets（也不得依赖 api）。
	{"R18 halt 依赖 config", "R18", map[string]string{"kernel/internal/halt/x.go": impAs("halt", "kernel/internal/config")}, "kernel/internal/halt → kernel/internal/config"},
	{"R18 halt 依赖 supervisor", "R18", map[string]string{"kernel/internal/halt/x.go": impAs("halt", "kernel/internal/supervisor")}, "kernel/internal/halt → kernel/internal/supervisor"},
	{"R18 halt 依赖 pluginipc", "R18", map[string]string{"kernel/internal/halt/x.go": impAs("halt", "internal/pluginipc")}, "kernel/internal/halt → internal/pluginipc"},
	{"R18 halt 依赖 secrets", "R18", map[string]string{"kernel/internal/halt/x.go": impAs("halt", "kernel/internal/secrets")}, "kernel/internal/halt → kernel/internal/secrets"},
	{"R18 halt 依赖 api", "R18", map[string]string{"kernel/internal/halt/x.go": impAs("halt", "kernel/internal/api")}, "kernel/internal/halt → kernel/internal/api"},
	{"R18 halt 依赖 proctree（同时违反 R8）", "R18+R8", map[string]string{"kernel/internal/halt/x.go": impAs("halt", "internal/proctree")}, "kernel/internal/halt → internal/proctree"},
	{"R18 halt 的测试文件依赖 config", "R18", map[string]string{"kernel/internal/halt/x_test.go": impAs("halt", "kernel/internal/config")}, "kernel/internal/halt → kernel/internal/config"},
	{"R18 halt 的子包依赖 secrets", "R18", map[string]string{"kernel/internal/halt/sub/s.go": imp("kernel/internal/secrets")}, "kernel/internal/halt/sub → kernel/internal/secrets"},

	// R19：只有 kernel/cli/...、kernel/cmd/duohelm 与 gateway/cmd/duohelm-gateway 可以直接导入 cobra。
	{"R19 内部包导入 cobra", "R19", map[string]string{"kernel/internal/core/x.go": impExt("core", "github.com/spf13/cobra")}, "kernel/internal/core → github.com/spf13/cobra"},
	{"R19 tui 导入 cobra", "R19", map[string]string{"kernel/tui/x.go": impExt("tui", "github.com/spf13/cobra")}, "kernel/tui → github.com/spf13/cobra"},
	{"R19 client 导入 cobra", "R19", map[string]string{"kernel/client/x.go": impExt("client", "github.com/spf13/cobra")}, "kernel/client → github.com/spf13/cobra"},
	{"R19 导入 cobra 的子路径", "R19", map[string]string{"kernel/internal/core/x.go": impExt("core", "github.com/spf13/cobra/doc")}, "kernel/internal/core → github.com/spf13/cobra/doc"},
	{"R19 测试文件导入 cobra", "R19", map[string]string{"kernel/internal/audit/x_test.go": impExt("audit", "github.com/spf13/cobra")}, "kernel/internal/audit → github.com/spf13/cobra"},
	{"R19 kernel/cmd/duohelm 的子包不在豁免范围", "R19", map[string]string{"kernel/cmd/duohelm/sub/s.go": impExt("sub", "github.com/spf13/cobra")}, "kernel/cmd/duohelm/sub → github.com/spf13/cobra"},
	{"R19 gateway/cmd/duohelm-gateway 的子包不在豁免范围", "R19", map[string]string{"gateway/cmd/duohelm-gateway/sub/s.go": impExt("sub", "github.com/spf13/cobra")}, "gateway/cmd/duohelm-gateway/sub → github.com/spf13/cobra"},
	{"R19 gateway/internal 导入 cobra", "R19", map[string]string{"gateway/internal/admin/x.go": impExt("admin", "github.com/spf13/cobra")}, "gateway/internal/admin → github.com/spf13/cobra"},
	{"R19 名字相近的 gateway/cmd/duohelm-gatewayx 不在豁免范围", "R19", map[string]string{"gateway/cmd/duohelm-gatewayx/x.go": impExt("main", "github.com/spf13/cobra")}, "gateway/cmd/duohelm-gatewayx → github.com/spf13/cobra"},
	{"R19 gateway 导入 cobra", "R19", map[string]string{"gateway/bad/bad.go": impExt("bad", "github.com/spf13/cobra")}, "gateway/bad → github.com/spf13/cobra"},
	{"R19 根 internal 导入 cobra", "R19", map[string]string{"internal/bad/bad.go": impExt("bad", "github.com/spf13/cobra")}, "internal/bad → github.com/spf13/cobra"},

	// R20：只有 kernel/tui/... 可以直接导入 charmbracelet 的库。
	{"R20 cli 导入 bubbletea", "R20", map[string]string{"kernel/cli/x.go": impExt("cli", "github.com/charmbracelet/bubbletea")}, "kernel/cli → github.com/charmbracelet/bubbletea"},
	{"R20 kernel/cmd/duohelm 导入 lipgloss", "R20", map[string]string{"kernel/cmd/duohelm/ui.go": impExt("main", "github.com/charmbracelet/lipgloss")}, "kernel/cmd/duohelm → github.com/charmbracelet/lipgloss"},
	{"R20 内部包导入 bubbles 子路径", "R20", map[string]string{"kernel/internal/core/x.go": impExt("core", "github.com/charmbracelet/bubbles/textinput")}, "kernel/internal/core → github.com/charmbracelet/bubbles/textinput"},
	{"R20 client 导入 charmbracelet", "R20", map[string]string{"kernel/client/x.go": impExt("client", "github.com/charmbracelet/x/ansi")}, "kernel/client → github.com/charmbracelet/x/ansi"},
	{"R20 测试文件导入 bubbletea", "R20", map[string]string{"kernel/internal/audit/x_test.go": impExt("audit", "github.com/charmbracelet/bubbletea")}, "kernel/internal/audit → github.com/charmbracelet/bubbletea"},
	{"R20 gateway 导入 lipgloss", "R20", map[string]string{"gateway/bad/bad.go": impExt("bad", "github.com/charmbracelet/lipgloss")}, "gateway/bad → github.com/charmbracelet/lipgloss"},
	{"R20 根 internal 导入 charmbracelet", "R20", map[string]string{"internal/bad/bad.go": impExt("bad", "github.com/charmbracelet/lipgloss")}, "internal/bad → github.com/charmbracelet/lipgloss"},

	// R21：web 只能依赖标准库。
	{"R21 web 依赖生成契约 gen", "R21", map[string]string{"web/x.go": impAs("web", "gen/go/duohelm/v1")}, "web → gen/go/duohelm/v1"},
	{"R21 web 依赖根 internal", "R21", map[string]string{"web/x.go": impAs("web", "internal/lib")}, "web → internal/lib"},
	{"R21 web 依赖 kernel/apistate", "R21", map[string]string{"web/x.go": impAs("web", "kernel/apistate")}, "web → kernel/apistate"},
	{"R21 web 依赖 gateway", "R21", map[string]string{"web/x.go": impAs("web", "gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "web → gateway/shared"},
	{"R21 web 依赖 probes", "R21", map[string]string{"web/x.go": impAs("web", "probes/p1")}, "web → probes/p1"},
	{"R21 web 依赖第三方库", "R21", map[string]string{"web/x.go": impExt("web", "github.com/example/lib")}, "web → github.com/example/lib"},
	{"R21 web 依赖 golang.org/x（准标准库也不行）", "R21", map[string]string{"web/x.go": impExt("web", "golang.org/x/sys/windows")}, "web → golang.org/x/sys/windows"},
	{"R21 web 的子包依赖第三方库", "R21", map[string]string{"web/lib/x.go": impExt("lib", "github.com/example/lib")}, "web/lib → github.com/example/lib"},
	{"R21 web 的测试文件依赖第三方库", "R21", map[string]string{"web/x_test.go": impExt("web", "github.com/example/lib")}, "web → github.com/example/lib"},
	{"R21 web 的外部测试包依赖项目内包", "R21", map[string]string{"web/x_x_test.go": "package web_test\n\nimport _ \"" + realModule + "/internal/lib\"\n"}, "web → internal/lib"},
	{"R21 web 仅 windows 才编译的文件里的违规", "R21", map[string]string{"web/x_windows.go": impAs("web", "internal/lib")}, "web → internal/lib"},
	{"R21 web 仅 CGO 开启才编译的文件 import \"C\"", "R21", map[string]string{"web/cgo.go": "package web\n\n// #include <stdio.h>\nimport \"C\"\n"}, "web → C"},
	{"R21 web 依赖 Wails（同时违反 R23）", "R21+R23", map[string]string{"web/x.go": impExt("web", "github.com/wailsapp/wails/v3/pkg/application")}, "web → github.com/wailsapp/wails/v3/pkg/application"},

	// R22：desktop 模块不得依赖 kernel/internal 与 probes，且 desktop/go.mod 必须按约定复用根模块。
	{"R22 desktop 依赖 kernel/internal", "R22", map[string]string{"desktop/cmd/bad/main.go": "package main\n\nimport _ \"" + realModule + "/kernel/internal/core\"\n\nfunc main() {}\n"}, "cmd/bad → " + realModule + "/kernel/internal/core"},
	{"R22 desktop 依赖 kernel/internal 的子包", "R22", map[string]string{"desktop/internal/x/x.go": impAs("x", "kernel/internal/scheduler/civil")}, "internal/x → " + realModule + "/kernel/internal/scheduler/civil"},
	{"R22 desktop 依赖 probes", "R22", map[string]string{"desktop/internal/x/x.go": impAs("x", "probes/p1")}, "internal/x → " + realModule + "/probes/p1"},
	{"R22 desktop 的测试文件依赖 kernel/internal", "R22", map[string]string{"desktop/cmd/app/main_test.go": impAs("main", "kernel/internal/api")}, "cmd/app → " + realModule + "/kernel/internal/api"},
	{"R22 desktop 的外部测试包依赖 probes", "R22", map[string]string{"desktop/cmd/app/main_x_test.go": "package main_test\n\nimport _ \"" + realModule + "/probes/p1\"\n"}, "cmd/app → " + realModule + "/probes/p1"},
	{"R22 desktop 仅 windows 才编译的文件里的违规", "R22", map[string]string{"desktop/internal/x/x_windows.go": impAs("x", "kernel/internal/core")}, "internal/x → " + realModule + "/kernel/internal/core"},
	{"R22 desktop 仅 gtk3 tag 才编译的文件里的违规", "R22", map[string]string{"desktop/internal/x/x_gtk3.go": "//go:build gtk3\n\n" + impAs("x", "kernel/internal/core")}, "internal/x → " + realModule + "/kernel/internal/core"},
	{"R22 desktop 经自己的中间包间接依赖 kernel/internal", "R22", map[string]string{
		"desktop/cmd/bad/main.go":   "package main\n\nimport _ \"" + realModule + "/desktop/internal/mid\"\n\nfunc main() {}\n",
		"desktop/internal/mid/m.go": impAs("mid", "kernel/internal/core"),
	}, "cmd/bad → internal/mid → " + realModule + "/kernel/internal/core"},
	{"R22 desktop 依赖 probes 的子包", "R22", map[string]string{"desktop/internal/x/x.go": impAs("x", "probes/p1/sub")}, "internal/x → " + realModule + "/probes/p1/sub"},
	{"R22 desktop/go.mod 模块路径不在根模块的 desktop 下", "R22", map[string]string{
		"desktop/go.mod": "module example.com/desktop\n\ngo 1.26\n\nreplace " + realModule + " => ..\n",
	}, "desktop/go.mod 的模块路径是 \"example.com/desktop\""},
	{"R22 desktop/go.mod require probes 模块", "R22", map[string]string{
		"desktop/go.mod": "module " + realModule + "/desktop\n\ngo 1.26\n\nrequire " + realModule + "/probes/p1 v0.0.0\n\nreplace " + realModule + " => ..\n",
	}, "desktop/go.mod 不得 require probes 模块"},
	{"R22 desktop/go.mod replace probes 模块", "R22", map[string]string{
		"desktop/go.mod": "module " + realModule + "/desktop\n\ngo 1.26\n\nreplace (\n\t" + realModule + " => ..\n\t" + realModule + "/probes/p1 => example.com/other v1.0.0\n)\n",
	}, "desktop/go.mod 不得 replace probes 模块"},
	{"R22 desktop/go.mod replace 到 probes 目录", "R22", map[string]string{
		"desktop/go.mod": "module " + realModule + "/desktop\n\ngo 1.26\n\nreplace (\n\t" + realModule + " => ..\n\texample.com/dep => ../probes/p1\n)\n",
	}, "desktop/go.mod 不得 replace 到 probes 目录"},
	{"R22 desktop/go.mod 缺少对根模块的 replace", "R22", map[string]string{
		"desktop/go.mod": "module " + realModule + "/desktop\n\ngo 1.26\n\nrequire " + realModule + " v0.0.0\n",
	}, "desktop/go.mod 缺少 `replace " + realModule + " => ..`"},
	{"R22 desktop/go.mod 把根模块 replace 到其他目录", "R22", map[string]string{
		"desktop/go.mod": "module " + realModule + "/desktop\n\ngo 1.26\n\nreplace " + realModule + " => ../other\n",
	}, "必须把根模块 replace 到 \"..\""},
	{"R22 desktop/go.mod 把根模块 replace 到带版本的模块", "R22", map[string]string{
		"desktop/go.mod": "module " + realModule + "/desktop\n\ngo 1.26\n\nreplace " + realModule + " => example.com/fork v1.0.0\n",
	}, "必须把根模块 replace 到 \"..\""},

	// R24：只有 gatewayclient 与 update（含各自测试文件）可以直接导入 internal/egress。
	{"R24 其他 kernel 内部包导入 egress", "R24", map[string]string{"kernel/internal/core/x.go": impAs("core", "internal/egress")}, "kernel/internal/core → internal/egress"},
	{"R24 supervisor 导入 egress", "R24", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "internal/egress")}, "kernel/internal/supervisor → internal/egress"},
	{"R24 gateway 导入 egress", "R24", map[string]string{"gateway/bad/bad.go": imp("internal/egress")}, "gateway/bad → internal/egress"},
	{"R24 gateway 命令导入 egress", "R24", map[string]string{"gateway/cmd/gw/egress.go": impExt("main", realModule+"/internal/egress")}, "gateway/cmd/gw → internal/egress"},
	{"R24 kernel/cmd/duohelm 直接导入 egress", "R24", map[string]string{"kernel/cmd/duohelm/egress.go": impExt("main", realModule+"/internal/egress")}, "kernel/cmd/duohelm → internal/egress"},
	{"R24 客户端 cli 导入 egress", "R24", map[string]string{"kernel/cli/egress.go": impAs("cli", "internal/egress")}, "kernel/cli → internal/egress"},
	{"R24 根 internal 的其他包导入 egress", "R24", map[string]string{"internal/bad/bad.go": imp("internal/egress")}, "internal/bad → internal/egress"},
	{"R24 netguard 导入 egress", "R24", map[string]string{"internal/netguard/n.go": impAs("netguard", "internal/egress")}, "internal/netguard → internal/egress"},
	{"R24 其他包的测试文件导入 egress", "R24", map[string]string{"kernel/internal/audit/x_test.go": impAs("audit", "internal/egress")}, "kernel/internal/audit → internal/egress"},
	{"R24 外部测试包导入 egress", "R24", map[string]string{"kernel/internal/core/x_x_test.go": "package core_test\n\nimport _ \"" + realModule + "/internal/egress\"\n"}, "kernel/internal/core → internal/egress"},
	{"R24 gatewayclient 的子包不在豁免范围", "R24", map[string]string{"kernel/internal/gatewayclient/sub/s.go": imp("internal/egress")}, "kernel/internal/gatewayclient/sub → internal/egress"},
	{"R24 update 的子包不在豁免范围", "R24", map[string]string{"internal/update/sub/s.go": imp("internal/egress")}, "internal/update/sub → internal/egress"},
	{"R24 名字相近的 gatewayclientx 不在豁免范围", "R24", map[string]string{"kernel/internal/gatewayclientx/g.go": impAs("gatewayclientx", "internal/egress")}, "kernel/internal/gatewayclientx → internal/egress"},
	{"R24 名字相近的 updater 不在豁免范围", "R24", map[string]string{"internal/updater/u.go": impAs("updater", "internal/egress")}, "internal/updater → internal/egress"},
	{"R24 名字相近的 egressx 不在豁免范围", "R24", map[string]string{"internal/egressx/x.go": impAs("egressx", "internal/egress")}, "internal/egressx → internal/egress"},
	{"R24 导入 egress 的子包", "R24", map[string]string{"kernel/internal/core/x.go": impAs("core", "internal/egress/sub"), "internal/egress/sub/s.go": "package sub\n"}, "kernel/internal/core → internal/egress/sub"},
	// R24 对独立模块 desktop/ 同样生效（根模块扫描跳过 desktop/，由 desktopRules 单独施加）。
	{"R24 desktop 导入 egress", "R24", map[string]string{"desktop/cmd/bad/main.go": "package main\n\nimport _ \"" + realModule + "/internal/egress\"\n\nfunc main() {}\n"}, "cmd/bad → " + realModule + "/internal/egress"},
	{"R24 desktop 的内部包导入 egress", "R24", map[string]string{"desktop/internal/x/x.go": impAs("x", "internal/egress")}, "internal/x → " + realModule + "/internal/egress"},
	{"R24 desktop 的测试文件导入 egress", "R24", map[string]string{"desktop/cmd/app/main_test.go": impAs("main", "internal/egress")}, "cmd/app → " + realModule + "/internal/egress"},
	{"R24 desktop 的外部测试包导入 egress", "R24", map[string]string{"desktop/cmd/app/main_x_test.go": "package main_test\n\nimport _ \"" + realModule + "/internal/egress\"\n"}, "cmd/app → " + realModule + "/internal/egress"},
	{"R24 desktop 仅 gtk3 tag 才编译的文件导入 egress", "R24", map[string]string{"desktop/internal/x/x_gtk3.go": "//go:build gtk3\n\n" + impAs("x", "internal/egress")}, "internal/x → " + realModule + "/internal/egress"},
	{"R24 desktop 仅 windows 才编译的文件导入 egress", "R24", map[string]string{"desktop/internal/x/x_windows.go": impAs("x", "internal/egress")}, "internal/x → " + realModule + "/internal/egress"},
	{"R24 desktop 导入 egress 的子包", "R24", map[string]string{"desktop/internal/x/x.go": impAs("x", "internal/egress/sub"), "internal/egress/sub/s.go": "package sub\n"}, "internal/x → " + realModule + "/internal/egress/sub"},

	// R23：Wails 只能出现在 desktop/ 独立模块里，根模块保持纯 Go 无 CGO。
	{"R23 根模块的内部包导入 Wails", "R23", map[string]string{"kernel/internal/core/x.go": impExt("core", "github.com/wailsapp/wails/v3/pkg/application")}, "kernel/internal/core → github.com/wailsapp/wails/v3/pkg/application"},
	{"R23 gateway 导入 Wails", "R23", map[string]string{"gateway/bad/bad.go": impExt("bad", "github.com/wailsapp/wails/v3")}, "gateway/bad → github.com/wailsapp/wails/v3"},
	{"R23 根 internal 的测试文件导入 Wails", "R23", map[string]string{"internal/bad/bad_test.go": impExt("bad", "github.com/wailsapp/wails/v3/pkg/events")}, "internal/bad → github.com/wailsapp/wails/v3/pkg/events"},
	{"R23 根模块仅 darwin 才编译的文件导入 Wails", "R23", map[string]string{"kernel/cmd/bad/main_darwin.go": impExt("main", "github.com/wailsapp/wails/v3")}, "kernel/cmd/bad → github.com/wailsapp/wails/v3"},
	{"R23 根 go.mod require Wails", "R23", map[string]string{
		"go.mod": "module " + realModule + "\n\ngo 1.26\n\nrequire github.com/wailsapp/wails/v3 v3.1.0\n",
	}, "go.mod 不得 require Wails 模块"},
	{"R23 根 go.mod 在 require 块里间接引入 Wails", "R23", map[string]string{
		"go.mod": "module " + realModule + "\n\ngo 1.26\n\nrequire (\n\tgithub.com/wailsapp/go-webview2 v1.0.0 // indirect\n)\n",
	}, "go.mod 不得 require Wails 模块"},

	// R25：gwcrypto 只依赖标准库与根 internal 的其他包（纯 Go 密码学原语，零第三方依赖、无 CGO）。
	{"R25 gwcrypto 依赖第三方密码库", "R25", map[string]string{"internal/gwcrypto/x.go": impExt("gwcrypto", "golang.org/x/crypto/argon2")}, "internal/gwcrypto → golang.org/x/crypto/argon2"},
	{"R25 gwcrypto 的子包依赖第三方库", "R25", map[string]string{"internal/gwcrypto/sub/x.go": impExt("sub", "github.com/example/lib")}, "internal/gwcrypto/sub → github.com/example/lib"},
	{"R25 gwcrypto 的测试文件依赖第三方库", "R25", map[string]string{"internal/gwcrypto/x_test.go": impExt("gwcrypto", "github.com/stretchr/testify/require")}, "internal/gwcrypto → github.com/stretchr/testify/require"},
	{"R25 gwcrypto 的外部测试包依赖第三方库", "R25", map[string]string{"internal/gwcrypto/x_x_test.go": impExt("gwcrypto_test", "github.com/example/lib")}, "internal/gwcrypto → github.com/example/lib"},
	{"R25 gwcrypto 仅 windows 才编译的文件依赖第三方库", "R25", map[string]string{"internal/gwcrypto/x_windows.go": impExt("gwcrypto", "golang.org/x/sys/windows")}, "internal/gwcrypto → golang.org/x/sys/windows"},
	{"R25 gwcrypto 仅 CGO 开启才编译的文件 import \"C\"", "R25", map[string]string{"internal/gwcrypto/cgo.go": "package gwcrypto\n\n// #include <stdio.h>\nimport \"C\"\n"}, "internal/gwcrypto → C"},
	{"R25 gwcrypto 依赖名字与根模块相近的第三方库", "R25", map[string]string{"internal/gwcrypto/x.go": impExt("gwcrypto", realModule+"x/lib")}, "internal/gwcrypto → " + realModule + "x/lib"},
	{"R25 gwcrypto 依赖生成契约 gen", "R25", map[string]string{"internal/gwcrypto/x.go": impAs("gwcrypto", "gen/go/duohelm/v1")}, "internal/gwcrypto → gen/go/duohelm/v1"},
	{"R25 gwcrypto 的测试文件依赖生成契约 gen", "R25", map[string]string{"internal/gwcrypto/x_test.go": impAs("gwcrypto", "gen/go/duohelm/v1")}, "internal/gwcrypto → gen/go/duohelm/v1"},
	// 白名单口径：internal 之外的项目内包（根模块的 web、独立模块 desktop、将来新增的顶层包与根模块自身）一律违规，不能因为“在根模块之内”而放行。
	{"R25 gwcrypto 依赖根模块的 web 包", "R25", map[string]string{"internal/gwcrypto/x.go": impAs("gwcrypto", "web")}, "internal/gwcrypto → web"},
	{"R25 gwcrypto 的测试文件依赖根模块的 web 子包", "R25", map[string]string{"internal/gwcrypto/x_test.go": impAs("gwcrypto", "web/assets")}, "internal/gwcrypto → web/assets"},
	{"R25 gwcrypto 依赖 desktop 模块的包", "R25", map[string]string{"internal/gwcrypto/x.go": impAs("gwcrypto", "desktop/shell")}, "internal/gwcrypto → desktop/shell"},
	{"R25 gwcrypto 依赖将来新增的非 internal 顶层包", "R25", map[string]string{"internal/gwcrypto/x.go": impAs("gwcrypto", "newtop/lib")}, "internal/gwcrypto → newtop/lib"},
	{"R25 gwcrypto 依赖根模块自身", "R25", map[string]string{"internal/gwcrypto/x.go": impExt("gwcrypto", realModule)}, "internal/gwcrypto → " + realModule},
	{"R25 gwcrypto 依赖名字与 internal 相近的顶层包 internalx", "R25", map[string]string{"internal/gwcrypto/x.go": impAs("gwcrypto", "internalx/lib")}, "internal/gwcrypto → internalx/lib"},
	{"R25 gwcrypto 依赖 kernel（同时违反 R3）", "R25+R3", map[string]string{"internal/gwcrypto/x.go": impAs("gwcrypto", "kernel/apistate")}, "internal/gwcrypto → kernel/apistate"},
	{"R25 gwcrypto 依赖 gateway（同时违反 R3；gatewayclient 经它间接依赖 gateway 故另触发 R28）", "R25+R28+R3", map[string]string{"internal/gwcrypto/x.go": impAs("gwcrypto", "gateway/internal/state")}, "internal/gwcrypto → gateway/internal/state"},

	// R26：gatewayclient 的依赖面固定（直接 import，含测试文件）。
	{"R26 gatewayclient 依赖 config", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/internal/config")}, "kernel/internal/gatewayclient → kernel/internal/config"},
	{"R26 gatewayclient 依赖 scheduler", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/internal/scheduler")}, "kernel/internal/gatewayclient → kernel/internal/scheduler"},
	{"R26 gatewayclient 依赖 manifest", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/internal/manifest")}, "kernel/internal/gatewayclient → kernel/internal/manifest"},
	{"R26 gatewayclient 依赖 supervisor", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/internal/supervisor")}, "kernel/internal/gatewayclient → kernel/internal/supervisor"},
	{"R26 gatewayclient 依赖 pluginipc", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "internal/pluginipc")}, "kernel/internal/gatewayclient → internal/pluginipc"},
	{"R26 gatewayclient 依赖 proctree（同时违反 R8）", "R26+R8", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "internal/proctree")}, "kernel/internal/gatewayclient → internal/proctree"},
	{"R26 gatewayclient 依赖 halt（同时违反 R17）", "R17+R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/internal/halt")}, "kernel/internal/gatewayclient → kernel/internal/halt"},
	{"R26 gatewayclient 依赖 api（同时违反 R17）", "R17+R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/internal/api")}, "kernel/internal/gatewayclient → kernel/internal/api"},
	{"R26 gatewayclient 依赖 kernel/client", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/client")}, "kernel/internal/gatewayclient → kernel/client"},
	{"R26 gatewayclient 依赖 kernel/cli", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/cli")}, "kernel/internal/gatewayclient → kernel/cli"},
	{"R26 gatewayclient 依赖 kernel/tui", "R26", map[string]string{"kernel/internal/gatewayclient/x.go": impAs("gatewayclient", "kernel/tui")}, "kernel/internal/gatewayclient → kernel/tui"},
	{"R26 gatewayclient 的测试文件依赖 config", "R26", map[string]string{"kernel/internal/gatewayclient/x_test.go": impAs("gatewayclient", "kernel/internal/config")}, "kernel/internal/gatewayclient → kernel/internal/config"},
	{"R26 gatewayclient 的外部测试包依赖 scheduler", "R26", map[string]string{"kernel/internal/gatewayclient/x_x_test.go": "package gatewayclient_test\n\nimport _ \"" + realModule + "/kernel/internal/scheduler\"\n"}, "kernel/internal/gatewayclient → kernel/internal/scheduler"},
	{"R26 gatewayclient 的子包依赖 config", "R26", map[string]string{"kernel/internal/gatewayclient/sub/x.go": impAs("sub", "kernel/internal/config")}, "kernel/internal/gatewayclient/sub → kernel/internal/config"},
	{"R26 gatewayclient 仅 windows 才编译的文件依赖 config", "R26", map[string]string{"kernel/internal/gatewayclient/x_windows.go": impAs("gatewayclient", "kernel/internal/config")}, "kernel/internal/gatewayclient → kernel/internal/config"},

	// R27：gatewayclient 只在 daemon 里汇合。
	{"R27 其他 kernel 内部包导入 gatewayclient", "R27", map[string]string{"kernel/internal/core/x.go": impAs("core", "kernel/internal/gatewayclient")}, "kernel/internal/core → kernel/internal/gatewayclient"},
	{"R27 daemon 的子包导入 gatewayclient", "R27", map[string]string{"kernel/cmd/duohelm/sub/s.go": impAs("sub", "kernel/internal/gatewayclient")}, "kernel/cmd/duohelm/sub → kernel/internal/gatewayclient"},
	{"R27 其他命令导入 gatewayclient", "R27", map[string]string{"kernel/cmd/app/gw.go": impExt("main", realModule+"/kernel/internal/gatewayclient")}, "kernel/cmd/app → kernel/internal/gatewayclient"},
	{"R27 其他 kernel 内部包的测试文件导入 gatewayclient", "R27", map[string]string{"kernel/internal/core/x_test.go": impAs("core", "kernel/internal/gatewayclient")}, "kernel/internal/core → kernel/internal/gatewayclient"},
	{"R27 外部测试包导入 gatewayclient", "R27", map[string]string{"kernel/internal/core/x_x_test.go": "package core_test\n\nimport _ \"" + realModule + "/kernel/internal/gatewayclient\"\n"}, "kernel/internal/core → kernel/internal/gatewayclient"},
	{"R27 名字相近的 gatewayclientx 不在豁免范围", "R27", map[string]string{"kernel/internal/gatewayclientx/g.go": impAs("gatewayclientx", "kernel/internal/gatewayclient")}, "kernel/internal/gatewayclientx → kernel/internal/gatewayclient"},
	{"R27 控制 API 导入 gatewayclient（同时违反 R16）", "R16+R27", map[string]string{"kernel/internal/api/x.go": impAs("api", "kernel/internal/gatewayclient")}, "kernel/internal/api → kernel/internal/gatewayclient"},
	{"R27 客户端 cli 导入 gatewayclient（同时违反 R1）", "R1+R27", map[string]string{"kernel/cli/gw.go": impAs("cli", "kernel/internal/gatewayclient")}, "kernel/cli → kernel/internal/gatewayclient"},
	{"R27 gateway 导入 gatewayclient（同时违反 R2）", "R2+R27", map[string]string{"gateway/bad/bad.go": imp("kernel/internal/gatewayclient")}, "gateway/bad → kernel/internal/gatewayclient"},
	{"R27 根 internal 导入 gatewayclient（同时违反 R3）", "R27+R3", map[string]string{"internal/bad/bad.go": imp("kernel/internal/gatewayclient")}, "internal/bad → kernel/internal/gatewayclient"},

	// R28：kernel 不得依赖 gateway（传递依赖也算）。
	{"R28 kernel 内部包依赖 gateway", "R28", map[string]string{"kernel/internal/core/x.go": impAs("core", "gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "kernel/internal/core → gateway/shared"},
	{"R28 daemon 依赖 gateway", "R28", map[string]string{"kernel/cmd/duohelm/gw.go": impExt("main", realModule+"/gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "kernel/cmd/duohelm → gateway/shared"},
	{"R28 客户端 cli 依赖 gateway", "R28", map[string]string{"kernel/cli/gw.go": impAs("cli", "gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "kernel/cli → gateway/shared"},
	{"R28 apistate 依赖 gateway", "R28", map[string]string{"kernel/apistate/gw.go": impAs("apistate", "gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "kernel/apistate → gateway/shared"},
	{"R28 kernel 的测试文件依赖 gateway", "R28", map[string]string{"kernel/internal/core/x_test.go": impAs("core", "gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "kernel/internal/core → gateway/shared"},
	{"R28 kernel 的外部测试包依赖 gateway", "R28", map[string]string{"kernel/internal/core/x_x_test.go": "package core_test\n\nimport _ \"" + realModule + "/gateway/shared\"\n", "gateway/shared/s.go": "package shared\n"}, "kernel/internal/core → gateway/shared"},
	{"R28 kernel 仅 windows 才编译的文件依赖 gateway", "R28", map[string]string{"kernel/internal/core/x_windows.go": impAs("core", "gateway/shared"), "gateway/shared/s.go": "package shared\n"}, "kernel/internal/core → gateway/shared"},
	{"R28 kernel 经非 internal 的 kernel 包间接依赖 gateway", "R28", map[string]string{
		"kernel/internal/core/x.go": impAs("core", "kernel/shared"),
		"kernel/shared/s.go":        impAs("shared", "gateway/shared"),
		"gateway/shared/g.go":       "package shared\n",
	}, "kernel/internal/core → kernel/shared → gateway/shared"},

	// R29：网关内只有 host 可以直接依赖 proctree 与 pluginipc。
	{"R29 网关服务端依赖 proctree", "R29", map[string]string{"gateway/internal/server/x.go": impAs("server", "internal/proctree")}, "gateway/internal/server → internal/proctree"},
	{"R29 网关命令依赖 pluginipc", "R29", map[string]string{"gateway/cmd/gw/ipc.go": impExt("main", realModule+"/internal/pluginipc")}, "gateway/cmd/gw → internal/pluginipc"},
	{"R29 网关管理服务的测试文件依赖 proctree", "R29", map[string]string{"gateway/internal/admin/x_test.go": impAs("admin", "internal/proctree")}, "gateway/internal/admin → internal/proctree"},
	{"R29 网关外部测试包依赖 pluginipc", "R29", map[string]string{"gateway/internal/guard/x_x_test.go": "package guard_test\n\nimport _ \"" + realModule + "/internal/pluginipc\"\n"}, "gateway/internal/guard → internal/pluginipc"},
	{"R29 名字相近的 hostx 不在豁免范围", "R29", map[string]string{"gateway/internal/hostx/h.go": impAs("hostx", "internal/proctree")}, "gateway/internal/hostx → internal/proctree"},
	{"R29 网关其他包仅 windows 才编译的文件依赖 proctree", "R29", map[string]string{"gateway/internal/state/x_windows.go": impAs("state", "internal/proctree")}, "gateway/internal/state → internal/proctree"},

	// R30：网关内部分层 state ← auth、guard ← server ← admin，host 是叶子。
	{"R30 state 依赖 auth", "R30", map[string]string{"gateway/internal/state/x.go": impAs("state", "gateway/internal/auth")}, "gateway/internal/state → gateway/internal/auth"},
	{"R30 state 依赖 guard", "R30", map[string]string{"gateway/internal/state/x.go": impAs("state", "gateway/internal/guard")}, "gateway/internal/state → gateway/internal/guard"},
	{"R30 state 依赖 server", "R30", map[string]string{"gateway/internal/state/x.go": impAs("state", "gateway/internal/server")}, "gateway/internal/state → gateway/internal/server"},
	{"R30 state 依赖 admin", "R30", map[string]string{"gateway/internal/state/x.go": impAs("state", "gateway/internal/admin")}, "gateway/internal/state → gateway/internal/admin"},
	{"R30 state 依赖 host", "R30", map[string]string{"gateway/internal/state/x.go": impAs("state", "gateway/internal/host")}, "gateway/internal/state → gateway/internal/host"},
	{"R30 auth 依赖 server", "R30", map[string]string{"gateway/internal/auth/x.go": impAs("auth", "gateway/internal/server")}, "gateway/internal/auth → gateway/internal/server"},
	{"R30 auth 依赖 admin", "R30", map[string]string{"gateway/internal/auth/x.go": impAs("auth", "gateway/internal/admin")}, "gateway/internal/auth → gateway/internal/admin"},
	{"R30 auth 依赖 host", "R30", map[string]string{"gateway/internal/auth/x.go": impAs("auth", "gateway/internal/host")}, "gateway/internal/auth → gateway/internal/host"},
	{"R30 guard 依赖 server", "R30", map[string]string{"gateway/internal/guard/x.go": impAs("guard", "gateway/internal/server")}, "gateway/internal/guard → gateway/internal/server"},
	{"R30 guard 依赖 admin", "R30", map[string]string{"gateway/internal/guard/x.go": impAs("guard", "gateway/internal/admin")}, "gateway/internal/guard → gateway/internal/admin"},
	{"R30 server 依赖 admin", "R30", map[string]string{"gateway/internal/server/x.go": impAs("server", "gateway/internal/admin")}, "gateway/internal/server → gateway/internal/admin"},
	{"R30 server 依赖 host", "R30", map[string]string{"gateway/internal/server/x.go": impAs("server", "gateway/internal/host")}, "gateway/internal/server → gateway/internal/host"},
	{"R30 admin 依赖 host", "R30", map[string]string{"gateway/internal/admin/x.go": impAs("admin", "gateway/internal/host")}, "gateway/internal/admin → gateway/internal/host"},
	{"R30 host 依赖 state", "R30", map[string]string{"gateway/internal/host/x.go": impAs("host", "gateway/internal/state")}, "gateway/internal/host → gateway/internal/state"},
	{"R30 host 依赖 auth", "R30", map[string]string{"gateway/internal/host/x.go": impAs("host", "gateway/internal/auth")}, "gateway/internal/host → gateway/internal/auth"},
	{"R30 host 依赖 guard", "R30", map[string]string{"gateway/internal/host/x.go": impAs("host", "gateway/internal/guard")}, "gateway/internal/host → gateway/internal/guard"},
	{"R30 host 依赖 server", "R30", map[string]string{"gateway/internal/host/x.go": impAs("host", "gateway/internal/server")}, "gateway/internal/host → gateway/internal/server"},
	{"R30 host 依赖 admin", "R30", map[string]string{"gateway/internal/host/x.go": impAs("host", "gateway/internal/admin")}, "gateway/internal/host → gateway/internal/admin"},
	{"R30 state 的测试文件依赖 server", "R30", map[string]string{"gateway/internal/state/x_test.go": impAs("state", "gateway/internal/server")}, "gateway/internal/state → gateway/internal/server"},
	{"R30 auth 的外部测试包依赖 server", "R30", map[string]string{"gateway/internal/auth/x_x_test.go": "package auth_test\n\nimport _ \"" + realModule + "/gateway/internal/server\"\n"}, "gateway/internal/auth → gateway/internal/server"},
	{"R30 state 的子包依赖 server", "R30", map[string]string{"gateway/internal/state/sub/x.go": impAs("sub", "gateway/internal/server")}, "gateway/internal/state/sub → gateway/internal/server"},
	{"R30 state 经中间包间接依赖 server", "R30", map[string]string{
		"gateway/internal/state/x.go": impAs("state", "gateway/internal/mid"),
		"gateway/internal/mid/m.go":   impAs("mid", "gateway/internal/server"),
	}, "gateway/internal/state → gateway/internal/mid → gateway/internal/server"},
	{"R30 server 仅 windows 才编译的文件依赖 host", "R30", map[string]string{"gateway/internal/server/x_windows.go": impAs("server", "gateway/internal/host")}, "gateway/internal/server → gateway/internal/host"},

	// R31：remote 只在 daemon 里汇合。
	{"R31 其他 kernel 内部包导入 remote", "R31", map[string]string{"kernel/internal/core/x.go": impAs("core", "kernel/internal/remote")}, "kernel/internal/core → kernel/internal/remote"},
	{"R31 daemon 的子包导入 remote", "R31", map[string]string{"kernel/cmd/duohelm/sub/s.go": impAs("sub", "kernel/internal/remote")}, "kernel/cmd/duohelm/sub → kernel/internal/remote"},
	{"R31 其他命令导入 remote", "R31", map[string]string{"kernel/cmd/app/r.go": impExt("main", realModule+"/kernel/internal/remote")}, "kernel/cmd/app → kernel/internal/remote"},
	{"R31 其他 kernel 内部包的测试文件导入 remote", "R31", map[string]string{"kernel/internal/core/x_test.go": impAs("core", "kernel/internal/remote")}, "kernel/internal/core → kernel/internal/remote"},
	{"R31 外部测试包导入 remote", "R31", map[string]string{"kernel/internal/core/x_x_test.go": "package core_test\n\nimport _ \"" + realModule + "/kernel/internal/remote\"\n"}, "kernel/internal/core → kernel/internal/remote"},
	{"R31 名字相近的 remotex 不在豁免范围", "R31", map[string]string{"kernel/internal/remotex/r.go": impAs("remotex", "kernel/internal/remote")}, "kernel/internal/remotex → kernel/internal/remote"},
	{"R31 控制 API 导入 remote（同时违反 R16）", "R16+R31", map[string]string{"kernel/internal/api/x.go": impAs("api", "kernel/internal/remote")}, "kernel/internal/api → kernel/internal/remote"},
	{"R31 客户端 cli 导入 remote（同时违反 R1）", "R1+R31", map[string]string{"kernel/cli/r.go": impAs("cli", "kernel/internal/remote")}, "kernel/cli → kernel/internal/remote"},
	{"R31 客户端 client 导入 remote（同时违反 R1）", "R1+R31", map[string]string{"kernel/client/r.go": impAs("client", "kernel/internal/remote")}, "kernel/client → kernel/internal/remote"},
	{"R31 客户端 tui 导入 remote（同时违反 R1）", "R1+R31", map[string]string{"kernel/tui/r.go": impAs("tui", "kernel/internal/remote")}, "kernel/tui → kernel/internal/remote"},
	{"R31 gateway 导入 remote（同时违反 R2）", "R2+R31", map[string]string{"gateway/bad/bad.go": imp("kernel/internal/remote")}, "gateway/bad → kernel/internal/remote"},
	{"R31 gatewayclient 导入 remote", "R31", map[string]string{"kernel/internal/gatewayclient/r.go": impAs("gatewayclient", "kernel/internal/remote")}, "kernel/internal/gatewayclient → kernel/internal/remote"},
	{"R31 根 internal 导入 remote（同时违反 R3）", "R3+R31", map[string]string{"internal/bad/bad.go": imp("kernel/internal/remote")}, "internal/bad → kernel/internal/remote"},
	{"R31 仅 windows 才编译的文件导入 remote", "R31", map[string]string{"kernel/internal/core/x_windows.go": impAs("core", "kernel/internal/remote")}, "kernel/internal/core → kernel/internal/remote"},

	// R32：remote 的依赖面固定（直接 import，含测试文件）。
	{"R32 remote 依赖 api（同时违反 R17）", "R17+R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/api")}, "kernel/internal/remote → kernel/internal/api"},
	{"R32 remote 依赖 halt（同时违反 R17）", "R17+R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/halt")}, "kernel/internal/remote → kernel/internal/halt"},
	{"R32 remote 依赖 gatewayclient（同时违反 R27）", "R27+R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/gatewayclient")}, "kernel/internal/remote → kernel/internal/gatewayclient"},
	{"R32 remote 依赖 config", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/config")}, "kernel/internal/remote → kernel/internal/config"},
	{"R32 remote 依赖 scheduler", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/scheduler")}, "kernel/internal/remote → kernel/internal/scheduler"},
	{"R32 remote 依赖 eventbus", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/eventbus")}, "kernel/internal/remote → kernel/internal/eventbus"},
	{"R32 remote 依赖 manifest", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/manifest")}, "kernel/internal/remote → kernel/internal/manifest"},
	{"R32 remote 依赖 supervisor", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/internal/supervisor")}, "kernel/internal/remote → kernel/internal/supervisor"},
	{"R32 remote 依赖 pluginipc", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "internal/pluginipc")}, "kernel/internal/remote → internal/pluginipc"},
	{"R32 remote 依赖 proctree（同时违反 R8）", "R32+R8", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "internal/proctree")}, "kernel/internal/remote → internal/proctree"},
	{"R32 remote 依赖 kernel/client", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/client")}, "kernel/internal/remote → kernel/client"},
	{"R32 remote 依赖 kernel/cli", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/cli")}, "kernel/internal/remote → kernel/cli"},
	{"R32 remote 依赖 kernel/tui", "R32", map[string]string{"kernel/internal/remote/x.go": impAs("remote", "kernel/tui")}, "kernel/internal/remote → kernel/tui"},
	{"R32 remote 的测试文件依赖 config", "R32", map[string]string{"kernel/internal/remote/x_test.go": impAs("remote", "kernel/internal/config")}, "kernel/internal/remote → kernel/internal/config"},
	{"R32 remote 的外部测试包依赖 scheduler", "R32", map[string]string{"kernel/internal/remote/x_x_test.go": "package remote_test\n\nimport _ \"" + realModule + "/kernel/internal/scheduler\"\n"}, "kernel/internal/remote → kernel/internal/scheduler"},
	{"R32 remote 的子包依赖 config", "R32", map[string]string{"kernel/internal/remote/sub/x.go": impAs("sub", "kernel/internal/config")}, "kernel/internal/remote/sub → kernel/internal/config"},
	{"R32 remote 仅 windows 才编译的文件依赖 config", "R32", map[string]string{"kernel/internal/remote/x_windows.go": impAs("remote", "kernel/internal/config")}, "kernel/internal/remote → kernel/internal/config"},

	// R33：pyenv 只依赖标准库、go-toml 与 testsandbox（白名单，直接 import，含测试文件与子包）。
	{"R33 pyenv 依赖 egress（同时违反 R24）", "R24+R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/egress")}, "internal/pyenv → internal/egress"},
	{"R33 pyenv 依赖 netguard（自己不联网）", "R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/netguard")}, "internal/pyenv → internal/netguard"},
	{"R33 pyenv 依赖 proctree（同时违反 R8）", "R33+R8", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/proctree")}, "internal/pyenv → internal/proctree"},
	{"R33 pyenv 依赖 pluginipc", "R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/pluginipc")}, "internal/pyenv → internal/pluginipc"},
	{"R33 pyenv 依赖 winacl", "R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/winacl")}, "internal/pyenv → internal/winacl"},
	{"R33 pyenv 依赖 update", "R33+R36", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/update")}, "internal/pyenv → internal/update"},
	{"R33 pyenv 依赖 kernel/internal（同时违反 R3）", "R3+R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "kernel/internal/core")}, "internal/pyenv → kernel/internal/core"},
	{"R33 pyenv 依赖 gateway（同时违反 R3）", "R3+R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "gateway/internal/state")}, "internal/pyenv → gateway/internal/state"},
	{"R33 pyenv 依赖生成契约", "R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "gen/go/duohelm/v1")}, "internal/pyenv → gen/go/duohelm/v1"},
	{"R33 pyenv 依赖 web", "R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "web")}, "internal/pyenv → web"},
	{"R33 pyenv 依赖其他第三方库", "R33", map[string]string{"internal/pyenv/x.go": impExt("pyenv", "golang.org/x/sys/windows")}, "internal/pyenv → golang.org/x/sys/windows"},
	{"R33 pyenv 导入 cgo 伪包 C", "R33", map[string]string{"internal/pyenv/x.go": "package pyenv\n\nimport \"C\"\n"}, "internal/pyenv → C"},
	{"R33 pyenv 依赖名字相近的 go-tomlx", "R33", map[string]string{"internal/pyenv/x.go": impExt("pyenv", "github.com/pelletier/go-tomlx/v2")}, "internal/pyenv → github.com/pelletier/go-tomlx/v2"},
	{"R33 pyenv 依赖 go-toml 的其他大版本", "R33", map[string]string{"internal/pyenv/x.go": impExt("pyenv", "github.com/pelletier/go-toml/v3")}, "internal/pyenv → github.com/pelletier/go-toml/v3"},
	{"R33 pyenv 依赖名字相近的 testsandboxx", "R33", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/testsandboxx")}, "internal/pyenv → internal/testsandboxx"},
	{"R33 pyenv 的测试文件依赖 netguard", "R33", map[string]string{"internal/pyenv/x_test.go": impAs("pyenv", "internal/netguard")}, "internal/pyenv → internal/netguard"},
	{"R33 pyenv 的外部测试包依赖 netguard", "R33", map[string]string{"internal/pyenv/x_x_test.go": "package pyenv_test\n\nimport _ \"" + realModule + "/internal/netguard\"\n"}, "internal/pyenv → internal/netguard"},
	{"R33 pyenv 的子包依赖 netguard", "R33", map[string]string{"internal/pyenv/sub/s.go": impAs("sub", "internal/netguard")}, "internal/pyenv/sub → internal/netguard"},
	{"R33 pyenv 仅 windows 才编译的文件依赖 netguard", "R33", map[string]string{"internal/pyenv/x_windows.go": impAs("pyenv", "internal/netguard")}, "internal/pyenv → internal/netguard"},

	// R34：只有 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway（精确匹配）与 pyenv 自身可以直接导入 pyenv。
	{"R34 supervisor 导入 pyenv（supervisor 永远不创建环境）", "R34", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "internal/pyenv")}, "kernel/internal/supervisor → internal/pyenv"},
	{"R34 其他 kernel 内部包导入 pyenv", "R34", map[string]string{"kernel/internal/core/x.go": impAs("core", "internal/pyenv")}, "kernel/internal/core → internal/pyenv"},
	{"R34 gateway 内部包导入 pyenv", "R34", map[string]string{"gateway/internal/state/x.go": impAs("state", "internal/pyenv")}, "gateway/internal/state → internal/pyenv"},
	{"R34 根 internal 的其他包导入 pyenv", "R34", map[string]string{"internal/lib/x.go": impAs("lib", "internal/pyenv")}, "internal/lib → internal/pyenv"},
	{"R34 kernel/tui 导入 pyenv", "R34", map[string]string{"kernel/tui/x.go": impAs("tui", "internal/pyenv")}, "kernel/tui → internal/pyenv"},
	{"R34 kernel/client 导入 pyenv", "R34", map[string]string{"kernel/client/x.go": impAs("client", "internal/pyenv")}, "kernel/client → internal/pyenv"},
	{"R34 kernel/cli 的子包不在豁免范围", "R34", map[string]string{"kernel/cli/sub/s.go": impAs("sub", "internal/pyenv")}, "kernel/cli/sub → internal/pyenv"},
	{"R34 kernel/cmd/duohelm 的子包不在豁免范围", "R34", map[string]string{"kernel/cmd/duohelm/sub/s.go": impAs("sub", "internal/pyenv")}, "kernel/cmd/duohelm/sub → internal/pyenv"},
	{"R34 网关命令入口的子包不在豁免范围", "R34", map[string]string{"gateway/cmd/duohelm-gateway/sub/s.go": impAs("sub", "internal/pyenv")}, "gateway/cmd/duohelm-gateway/sub → internal/pyenv"},
	{"R34 其他包的测试文件导入 pyenv", "R34", map[string]string{"kernel/internal/audit/x_test.go": impAs("audit", "internal/pyenv")}, "kernel/internal/audit → internal/pyenv"},
	{"R34 其他包的外部测试包导入 pyenv", "R34", map[string]string{"kernel/internal/core/x_x_test.go": "package core_test\n\nimport _ \"" + realModule + "/internal/pyenv\"\n"}, "kernel/internal/core → internal/pyenv"},
	{"R34 名字相近的 pyenvx 不在豁免范围", "R34", map[string]string{"internal/pyenvx/x.go": impAs("pyenvx", "internal/pyenv")}, "internal/pyenvx → internal/pyenv"},
	{"R34 导入 pyenv 的子包", "R34", map[string]string{"kernel/internal/core/x.go": impAs("core", "internal/pyenv/sub"), "internal/pyenv/sub/s.go": "package sub\n"}, "kernel/internal/core → internal/pyenv/sub"},
	// R34 对独立模块 desktop/ 同样生效（根模块扫描跳过 desktop/，由 desktopRules 单独施加）。
	{"R34 desktop 导入 pyenv", "R34", map[string]string{"desktop/cmd/bad/main.go": "package main\n\nimport _ \"" + realModule + "/internal/pyenv\"\n\nfunc main() {}\n"}, "cmd/bad → " + realModule + "/internal/pyenv"},
	{"R34 desktop 的内部包导入 pyenv", "R34", map[string]string{"desktop/internal/x/x.go": impAs("x", "internal/pyenv")}, "internal/x → " + realModule + "/internal/pyenv"},
	{"R34 desktop 的测试文件导入 pyenv", "R34", map[string]string{"desktop/cmd/app/main_test.go": impAs("main", "internal/pyenv")}, "cmd/app → " + realModule + "/internal/pyenv"},
	{"R34 desktop 的外部测试包导入 pyenv", "R34", map[string]string{"desktop/cmd/app/main_x_test.go": "package main_test\n\nimport _ \"" + realModule + "/internal/pyenv\"\n"}, "cmd/app → " + realModule + "/internal/pyenv"},
	{"R34 desktop 仅 gtk3 tag 才编译的文件导入 pyenv", "R34", map[string]string{"desktop/internal/x/x_gtk3.go": "//go:build gtk3\n\n" + impAs("x", "internal/pyenv")}, "internal/x → " + realModule + "/internal/pyenv"},
	{"R34 desktop 仅 windows 才编译的文件导入 pyenv", "R34", map[string]string{"desktop/internal/x/x_windows.go": impAs("x", "internal/pyenv")}, "internal/x → " + realModule + "/internal/pyenv"},
	{"R34 desktop 导入 pyenv 的子包", "R34", map[string]string{"desktop/internal/x/x.go": impAs("x", "internal/pyenv/sub"), "internal/pyenv/sub/s.go": "package sub\n"}, "internal/x → " + realModule + "/internal/pyenv/sub"},

	// R35：update 与 updatecli 的白名单依赖面（直接 import，含测试文件与子包）。
	{"R35 update 依赖 netguard（出站只经 egress）", "R35", map[string]string{"internal/update/x.go": impAs("update", "internal/netguard")}, "internal/update → internal/netguard"},
	{"R35 update 依赖 proctree（同时违反 R8）", "R35+R8", map[string]string{"internal/update/x.go": impAs("update", "internal/proctree")}, "internal/update → internal/proctree"},
	{"R35 update 依赖 pyenv", "R34+R35", map[string]string{"internal/update/x.go": impAs("update", "internal/pyenv")}, "internal/update → internal/pyenv"},
	{"R35 update 依赖 updatecli", "R35+R36", map[string]string{"internal/update/x.go": impAs("update", "internal/updatecli")}, "internal/update → internal/updatecli"},
	{"R35 update 依赖 kernel/internal（同时违反 R3）", "R3+R35", map[string]string{"internal/update/x.go": impAs("update", "kernel/internal/core")}, "internal/update → kernel/internal/core"},
	{"R35 update 依赖 gateway（同时违反 R3）", "R3+R35", map[string]string{"internal/update/x.go": impAs("update", "gateway/internal/state")}, "internal/update → gateway/internal/state"},
	{"R35 update 依赖生成契约", "R35", map[string]string{"internal/update/x.go": impAs("update", "gen/go/duohelm/v1")}, "internal/update → gen/go/duohelm/v1"},
	{"R35 update 依赖 web", "R35", map[string]string{"internal/update/x.go": impAs("update", "web")}, "internal/update → web"},
	{"R35 update 依赖 cobra（同时违反 R19）", "R19+R35", map[string]string{"internal/update/x.go": impExt("update", "github.com/spf13/cobra")}, "internal/update → github.com/spf13/cobra"},
	{"R35 update 依赖外壳框架 Wails（同时违反 R23）", "R23+R35", map[string]string{"internal/update/x.go": impExt("update", "github.com/wailsapp/wails/v3/pkg/application")}, "internal/update → github.com/wailsapp/wails/v3/pkg/application"},
	{"R35 update 导入 cgo 伪包 C", "R35", map[string]string{"internal/update/x.go": "package update\n\nimport \"C\"\n"}, "internal/update → C"},
	{"R35 update 依赖名字相近的 golang.org/x/sysx", "R35", map[string]string{"internal/update/x.go": impExt("update", "golang.org/x/sysx/windows")}, "internal/update → golang.org/x/sysx/windows"},
	{"R35 update 依赖名字相近的 egressx", "R35", map[string]string{"internal/update/x.go": impAs("update", "internal/egressx")}, "internal/update → internal/egressx"},
	{"R35 update 的测试文件依赖 netguard", "R35", map[string]string{"internal/update/x_test.go": impAs("update", "internal/netguard")}, "internal/update → internal/netguard"},
	{"R35 update 的外部测试包依赖 netguard", "R35", map[string]string{"internal/update/x_x_test.go": "package update_test\n\nimport _ \"" + realModule + "/internal/netguard\"\n"}, "internal/update → internal/netguard"},
	{"R35 update 的子包依赖 netguard", "R35", map[string]string{"internal/update/cmd/duohelm-sign/m.go": "package main\n\nimport _ \"" + realModule + "/internal/netguard\"\n\nfunc main() {}\n"}, "internal/update/cmd/duohelm-sign → internal/netguard"},
	{"R35 update 仅 darwin 才编译的文件依赖 netguard", "R35", map[string]string{"internal/update/x_darwin.go": impAs("update", "internal/netguard")}, "internal/update → internal/netguard"},
	{"R35 updatecli 依赖 egress（出站只在 update 里发生，同时违反 R24）", "R24+R35", map[string]string{"internal/updatecli/x.go": impAs("updatecli", "internal/egress")}, "internal/updatecli → internal/egress"},
	{"R35 updatecli 依赖 netguard", "R35", map[string]string{"internal/updatecli/x.go": impAs("updatecli", "internal/netguard")}, "internal/updatecli → internal/netguard"},
	{"R35 updatecli 依赖 winacl", "R35", map[string]string{"internal/updatecli/x.go": impAs("updatecli", "internal/winacl")}, "internal/updatecli → internal/winacl"},
	{"R35 updatecli 依赖 pyenv", "R34+R35", map[string]string{"internal/updatecli/x.go": impAs("updatecli", "internal/pyenv")}, "internal/updatecli → internal/pyenv"},
	{"R35 updatecli 依赖 kernel/cli（同时违反 R3）", "R3+R35", map[string]string{"internal/updatecli/x.go": impAs("updatecli", "kernel/cli")}, "internal/updatecli → kernel/cli"},
	{"R35 updatecli 依赖 cobra（同时违反 R19）", "R19+R35", map[string]string{"internal/updatecli/x.go": impExt("updatecli", "github.com/spf13/cobra")}, "internal/updatecli → github.com/spf13/cobra"},
	{"R35 updatecli 依赖第三方库 x/sys", "R35", map[string]string{"internal/updatecli/x.go": impExt("updatecli", "golang.org/x/sys/windows")}, "internal/updatecli → golang.org/x/sys/windows"},
	{"R35 updatecli 依赖 update 的子包", "R35", map[string]string{"internal/updatecli/x.go": impAs("updatecli", "internal/update/cmd/duohelm-sign")}, "internal/updatecli → internal/update/cmd/duohelm-sign"},
	{"R35 updatecli 导入 cgo 伪包 C", "R35", map[string]string{"internal/updatecli/x.go": "package updatecli\n\nimport \"C\"\n"}, "internal/updatecli → C"},
	{"R35 updatecli 的测试文件依赖 netguard", "R35", map[string]string{"internal/updatecli/x_test.go": impAs("updatecli", "internal/netguard")}, "internal/updatecli → internal/netguard"},

	// R36：update 只被 updatecli、kernel/cli、gateway/cmd/duohelm-gateway 导入，updatecli 只被 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway 导入。
	{"R36 supervisor 导入 update", "R36", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "internal/update")}, "kernel/internal/supervisor → internal/update"},
	{"R36 其他 kernel 内部包导入 update", "R36", map[string]string{"kernel/internal/core/x.go": impAs("core", "internal/update")}, "kernel/internal/core → internal/update"},
	{"R36 kernel/cmd/duohelm 直接导入 update（只能经 updatecli）", "R36", map[string]string{"kernel/cmd/duohelm/x.go": impExt("main", realModule+"/internal/update")}, "kernel/cmd/duohelm → internal/update"},
	{"R36 gateway 内部包导入 update", "R36", map[string]string{"gateway/internal/state/x.go": impAs("state", "internal/update")}, "gateway/internal/state → internal/update"},
	{"R36 根 internal 的其他包导入 update", "R36", map[string]string{"internal/lib/x.go": impAs("lib", "internal/update")}, "internal/lib → internal/update"},
	{"R36 kernel/tui 导入 update", "R36", map[string]string{"kernel/tui/x.go": impAs("tui", "internal/update")}, "kernel/tui → internal/update"},
	{"R36 kernel/cli 的子包导入 update 不在豁免范围", "R36", map[string]string{"kernel/cli/sub/s.go": impAs("sub", "internal/update")}, "kernel/cli/sub → internal/update"},
	{"R36 其他包的测试文件导入 update", "R36", map[string]string{"kernel/internal/audit/x_test.go": impAs("audit", "internal/update")}, "kernel/internal/audit → internal/update"},
	{"R36 名字相近的 updater 导入 update 不在豁免范围", "R36", map[string]string{"internal/updater/u.go": impAs("updater", "internal/update")}, "internal/updater → internal/update"},
	{"R36 supervisor 导入 updatecli", "R36", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "internal/updatecli")}, "kernel/internal/supervisor → internal/updatecli"},
	{"R36 其他 kernel 内部包导入 updatecli", "R36", map[string]string{"kernel/internal/core/x.go": impAs("core", "internal/updatecli")}, "kernel/internal/core → internal/updatecli"},
	{"R36 gateway 内部包导入 updatecli", "R36", map[string]string{"gateway/internal/state/x.go": impAs("state", "internal/updatecli")}, "gateway/internal/state → internal/updatecli"},
	{"R36 kernel/client 导入 updatecli", "R36", map[string]string{"kernel/client/x.go": impAs("client", "internal/updatecli")}, "kernel/client → internal/updatecli"},
	{"R36 根 internal 的其他包导入 updatecli", "R36", map[string]string{"internal/lib/x.go": impAs("lib", "internal/updatecli")}, "internal/lib → internal/updatecli"},
	{"R36 kernel/cmd/duohelm 的子包导入 updatecli 不在豁免范围", "R36", map[string]string{"kernel/cmd/duohelm/sub/s.go": impAs("sub", "internal/updatecli")}, "kernel/cmd/duohelm/sub → internal/updatecli"},
	{"R36 其他包的外部测试包导入 updatecli", "R36", map[string]string{"kernel/internal/core/x_x_test.go": "package core_test\n\nimport _ \"" + realModule + "/internal/updatecli\"\n"}, "kernel/internal/core → internal/updatecli"},
	{"R36 pyenv 导入 updatecli（同时违反 R33）", "R33+R36", map[string]string{"internal/pyenv/x.go": impAs("pyenv", "internal/updatecli")}, "internal/pyenv → internal/updatecli"},
	// R36 对独立模块 desktop/ 同样生效：update 经 Downloader 间接拥有 egress 的出站能力，直接导入它还会绕过 R24，所以 desktop 对 update 与 updatecli 都不得直接导入。
	{"R36 desktop 导入 update", "R36", map[string]string{"desktop/cmd/bad/main.go": "package main\n\nimport _ \"" + realModule + "/internal/update\"\n\nfunc main() {}\n"}, "cmd/bad → " + realModule + "/internal/update"},
	{"R36 desktop 的内部包导入 update", "R36", map[string]string{"desktop/internal/x/x.go": impAs("x", "internal/update")}, "internal/x → " + realModule + "/internal/update"},
	{"R36 desktop 的测试文件导入 update", "R36", map[string]string{"desktop/cmd/app/main_test.go": impAs("main", "internal/update")}, "cmd/app → " + realModule + "/internal/update"},
	{"R36 desktop 的外部测试包导入 update", "R36", map[string]string{"desktop/cmd/app/main_x_test.go": "package main_test\n\nimport _ \"" + realModule + "/internal/update\"\n"}, "cmd/app → " + realModule + "/internal/update"},
	{"R36 desktop 仅 gtk3 tag 才编译的文件导入 update", "R36", map[string]string{"desktop/internal/x/x_gtk3.go": "//go:build gtk3\n\n" + impAs("x", "internal/update")}, "internal/x → " + realModule + "/internal/update"},
	{"R36 desktop 导入 update 的子包", "R36", map[string]string{"desktop/internal/x/x.go": impAs("x", "internal/update/sub"), "internal/update/sub/s.go": "package sub\n"}, "internal/x → " + realModule + "/internal/update/sub"},
	{"R36 desktop 导入 updatecli", "R36", map[string]string{"desktop/cmd/bad/main.go": "package main\n\nimport _ \"" + realModule + "/internal/updatecli\"\n\nfunc main() {}\n"}, "cmd/bad → " + realModule + "/internal/updatecli"},
	{"R36 desktop 的内部包导入 updatecli", "R36", map[string]string{"desktop/internal/x/x.go": impAs("x", "internal/updatecli")}, "internal/x → " + realModule + "/internal/updatecli"},
	{"R36 desktop 的测试文件导入 updatecli", "R36", map[string]string{"desktop/cmd/app/main_test.go": impAs("main", "internal/updatecli")}, "cmd/app → " + realModule + "/internal/updatecli"},
	{"R36 desktop 仅 gtk3 tag 才编译的文件导入 updatecli", "R36", map[string]string{"desktop/internal/x/x_gtk3.go": "//go:build gtk3\n\n" + impAs("x", "internal/updatecli")}, "internal/x → " + realModule + "/internal/updatecli"},

	// R37：runver 只依赖标准库、store、audit 与 testsandbox（白名单），且只有 kernel/cmd/duohelm（精确匹配）与 runver 自身可以直接导入它。
	{"R37 runver 依赖 halt（同时违反 R17）", "R17+R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "kernel/internal/halt")}, "kernel/internal/runver → kernel/internal/halt"},
	{"R37 runver 依赖 api（同时违反 R17）", "R17+R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "kernel/internal/api")}, "kernel/internal/runver → kernel/internal/api"},
	{"R37 runver 依赖 config", "R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "kernel/internal/config")}, "kernel/internal/runver → kernel/internal/config"},
	{"R37 runver 依赖 supervisor", "R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "kernel/internal/supervisor")}, "kernel/internal/runver → kernel/internal/supervisor"},
	{"R37 runver 依赖 eventbus 的测试文件", "R37", map[string]string{"kernel/internal/runver/x_test.go": impAs("runver", "kernel/internal/eventbus")}, "kernel/internal/runver → kernel/internal/eventbus"},
	{"R37 runver 依赖 update（更新由 CLI 发起，同时违反 R36）", "R36+R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "internal/update")}, "kernel/internal/runver → internal/update"},
	{"R37 runver 依赖 netguard", "R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "internal/netguard")}, "kernel/internal/runver → internal/netguard"},
	{"R37 runver 依赖生成契约", "R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "gen/go/duohelm/v1")}, "kernel/internal/runver → gen/go/duohelm/v1"},
	{"R37 runver 依赖 kernel/cli", "R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "kernel/cli")}, "kernel/internal/runver → kernel/cli"},
	{"R37 runver 依赖 cobra（同时违反 R19）", "R19+R37", map[string]string{"kernel/internal/runver/x.go": impExt("runver", "github.com/spf13/cobra")}, "kernel/internal/runver → github.com/spf13/cobra"},
	{"R37 runver 导入 cgo 伪包 C", "R37", map[string]string{"kernel/internal/runver/x.go": "package runver\n\nimport \"C\"\n"}, "kernel/internal/runver → C"},
	{"R37 runver 依赖名字相近的 storex", "R37", map[string]string{"kernel/internal/runver/x.go": impAs("runver", "kernel/internal/storex")}, "kernel/internal/runver → kernel/internal/storex"},
	{"R37 runver 的子包依赖 config", "R37", map[string]string{"kernel/internal/runver/sub/s.go": impAs("sub", "kernel/internal/config")}, "kernel/internal/runver/sub → kernel/internal/config"},
	{"R37 runver 的外部测试包依赖 config", "R37", map[string]string{"kernel/internal/runver/x_x_test.go": "package runver_test\n\nimport _ \"" + realModule + "/kernel/internal/config\"\n"}, "kernel/internal/runver → kernel/internal/config"},
	{"R37 supervisor 导入 runver（经 runver 间接依赖 store、audit，同时违反 R11）", "R11+R37", map[string]string{"kernel/internal/supervisor/x.go": impAs("supervisor", "kernel/internal/runver")}, "kernel/internal/supervisor → kernel/internal/runver"},
	{"R37 其他 kernel 内部包导入 runver", "R37", map[string]string{"kernel/internal/core/x.go": impAs("core", "kernel/internal/runver")}, "kernel/internal/core → kernel/internal/runver"},
	{"R37 api 导入 runver（同时违反 R16）", "R16+R37", map[string]string{"kernel/internal/api/x.go": impAs("api", "kernel/internal/runver")}, "kernel/internal/api → kernel/internal/runver"},
	{"R37 客户端 kernel/cli 导入 runver（同时违反 R1）", "R1+R37", map[string]string{"kernel/cli/x.go": impAs("cli", "kernel/internal/runver")}, "kernel/cli → kernel/internal/runver"},
	{"R37 gateway 导入 runver（同时违反 R2）", "R2+R37", map[string]string{"gateway/internal/state/x.go": impAs("state", "kernel/internal/runver")}, "gateway/internal/state → kernel/internal/runver"},
	{"R37 kernel/cmd/duohelm 的子包不在豁免范围", "R37", map[string]string{"kernel/cmd/duohelm/sub/s.go": impAs("sub", "kernel/internal/runver")}, "kernel/cmd/duohelm/sub → kernel/internal/runver"},
	{"R37 其他包的测试文件导入 runver", "R37", map[string]string{"kernel/internal/core/x_test.go": impAs("core", "kernel/internal/runver")}, "kernel/internal/core → kernel/internal/runver"},
	// R38：internal/updatecli/builtin 只依赖标准库、update 与 updatecli，且只有 kernel/cmd/duohelm、gateway/cmd/duohelm-gateway（精确匹配）与自身可以直接导入它。
	{"R38 builtin 依赖 egress（同时违反 R24、R35）", "R24+R35+R38", map[string]string{"internal/updatecli/builtin/x.go": impAs("builtin", "internal/egress")}, "internal/updatecli/builtin → internal/egress"},
	{"R38 builtin 依赖 netguard（自己不联网，同时违反 R35）", "R35+R38", map[string]string{"internal/updatecli/builtin/x.go": impAs("builtin", "internal/netguard")}, "internal/updatecli/builtin → internal/netguard"},
	{"R38 builtin 依赖 testsandbox（R35 允许、本规则更严）", "R38", map[string]string{"internal/updatecli/builtin/x_test.go": impAs("builtin", "internal/testsandbox")}, "internal/updatecli/builtin → internal/testsandbox"},
	{"R38 builtin 依赖 pyenv", "R34+R35+R38", map[string]string{"internal/updatecli/builtin/x.go": impAs("builtin", "internal/pyenv")}, "internal/updatecli/builtin → internal/pyenv"},
	{"R38 builtin 依赖 kernel/cli（同时违反 R3、R35）", "R3+R35+R38", map[string]string{"internal/updatecli/builtin/x.go": impAs("builtin", "kernel/cli")}, "internal/updatecli/builtin → kernel/cli"},
	{"R38 builtin 依赖第三方库 x/sys", "R35+R38", map[string]string{"internal/updatecli/builtin/x.go": impExt("builtin", "golang.org/x/sys/windows")}, "internal/updatecli/builtin → golang.org/x/sys/windows"},
	{"R38 builtin 导入 cgo 伪包 C", "R35+R38", map[string]string{"internal/updatecli/builtin/x.go": "package builtin\n\nimport \"C\"\n"}, "internal/updatecli/builtin → C"},
	{"R38 builtin 的外部测试包依赖 netguard", "R35+R38", map[string]string{"internal/updatecli/builtin/x_x_test.go": "package builtin_test\n\nimport _ \"" + realModule + "/internal/netguard\"\n"}, "internal/updatecli/builtin → internal/netguard"},
	{"R38 kernel/cli 导入 builtin（只有二进制入口装配内置配置）", "R38", map[string]string{"kernel/cli/x.go": impAs("cli", "internal/updatecli/builtin")}, "kernel/cli → internal/updatecli/builtin"},
	{"R38 updatecli 导入 builtin（循环依赖）", "R38", map[string]string{"internal/updatecli/x.go": impAs("updatecli", "internal/updatecli/builtin")}, "internal/updatecli → internal/updatecli/builtin"},
	{"R38 gateway/internal 导入 builtin（同时违反 R36）", "R36+R38", map[string]string{"gateway/internal/state/x.go": impAs("state", "internal/updatecli/builtin")}, "gateway/internal/state → internal/updatecli/builtin"},
	{"R38 kernel/internal 导入 builtin（同时违反 R36）", "R36+R38", map[string]string{"kernel/internal/core/x.go": impAs("core", "internal/updatecli/builtin")}, "kernel/internal/core → internal/updatecli/builtin"},
	{"R38 kernel/cmd/duohelm 的子包不在豁免范围（同时违反 R36）", "R36+R38", map[string]string{"kernel/cmd/duohelm/sub/s.go": impAs("sub", "internal/updatecli/builtin")}, "kernel/cmd/duohelm/sub → internal/updatecli/builtin"},
	{"R38 gateway/cmd/duohelm-gateway 的子包不在豁免范围（同时违反 R36）", "R36+R38", map[string]string{"gateway/cmd/duohelm-gateway/sub/s.go": impAs("sub", "internal/updatecli/builtin")}, "gateway/cmd/duohelm-gateway/sub → internal/updatecli/builtin"},
	{"R38 其他包的测试文件导入 builtin（同时违反 R36）", "R36+R38", map[string]string{"internal/lib/x_test.go": impAs("lib", "internal/updatecli/builtin")}, "internal/lib → internal/updatecli/builtin"},
	{"R38 名字相近的 builtinx 不在豁免范围", "R38", map[string]string{"internal/updatecli/builtinx/x.go": impAs("builtinx", "internal/updatecli/builtin")}, "internal/updatecli/builtinx → internal/updatecli/builtin"},
	{"R37 名字相近的 runverx 不在豁免范围", "R37", map[string]string{"kernel/internal/runverx/x.go": impAs("runverx", "kernel/internal/runver")}, "kernel/internal/runverx → kernel/internal/runver"},
	// R39：barstore 只依赖标准库、store、marketdata、civil 与 testsandbox（白名单）。
	{"R39 barstore 依赖 audit", "R39", map[string]string{"kernel/internal/marketdata/barstore/x.go": impAs("barstore", "kernel/internal/audit")}, "kernel/internal/marketdata/barstore → kernel/internal/audit"},
	{"R39 barstore 依赖调度器本体（只允许子包 civil）", "R39", map[string]string{"kernel/internal/marketdata/barstore/x.go": impAs("barstore", "kernel/internal/scheduler")}, "kernel/internal/marketdata/barstore → kernel/internal/scheduler"},
	{"R39 barstore 依赖生成契约", "R39", map[string]string{"kernel/internal/marketdata/barstore/x.go": impAs("barstore", "gen/go/duohelm/v1")}, "kernel/internal/marketdata/barstore → gen/go/duohelm/v1"},
	{"R39 barstore 的测试文件依赖 eventbus", "R39", map[string]string{"kernel/internal/marketdata/barstore/x_test.go": impAs("barstore", "kernel/internal/eventbus")}, "kernel/internal/marketdata/barstore → kernel/internal/eventbus"},
	{"R39 barstore 直接导入 SQLite 驱动（同时违反 R15）", "R15+R39", map[string]string{"kernel/internal/marketdata/barstore/x.go": impExt("barstore", "modernc.org/sqlite")}, "kernel/internal/marketdata/barstore → modernc.org/sqlite"},
	// R40：历史行情入口的连接由 daemon 注入，也不能依赖调度器（调度器以后经它取数，会成环）。
	{"R40 history 依赖 supervisor", "R40", map[string]string{"kernel/internal/marketdata/history/x.go": impAs("history", "kernel/internal/supervisor")}, "kernel/internal/marketdata/history → kernel/internal/supervisor"},
	{"R40 history 依赖调度器", "R40", map[string]string{"kernel/internal/marketdata/history/x.go": impAs("history", "kernel/internal/scheduler")}, "kernel/internal/marketdata/history → kernel/internal/scheduler"},
}

// TestRulesRejectViolations 是每条规则的反例：违规必须被抓到，且只被对应的规则抓到。
func TestRulesRejectViolations(t *testing.T) {
	// 对照：干净模块不能有任何违规，否则下面的反例无法说明问题出在新增的违规上。
	t.Run("干净模块无违规", func(t *testing.T) {
		vs, err := checkRepo(writeModule(t, cleanFiles()))
		if err != nil {
			t.Fatal(err)
		}
		if len(vs) != 0 {
			t.Fatalf("干净模块不应有违规: %v", vs)
		}
	})
	for _, tc := range violationCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // 每个用例在自己的临时目录里构造模块，互不共享状态；整套反例有近两百个，串行会让 archtest 变成最慢的包
			files := cleanFiles()
			for k, v := range tc.files {
				files[k] = v
			}
			vs, err := checkRepo(writeModule(t, files))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(ruleIDs(vs), "+"); got != tc.rule {
				t.Fatalf("期望报错的规则恰好是 %s，实际 %s: %v", tc.rule, got, vs)
			}
			var joined []string
			for _, v := range vs {
				joined = append(joined, v.Msg)
			}
			if !strings.Contains(strings.Join(joined, "\n"), tc.mention) {
				t.Fatalf("报错应包含 %q，实际: %v", tc.mention, vs)
			}
		})
	}
}

// TestAllowedRuntimeEdgesAreNotFlagged 是 R6–R8 的正向对照：合法的依赖边不能被误报。
// 反例只证明“违规会被抓到”；这里证明规则没有宽到把 supervisor 汇合底层原语、
// 或 proctree 的子包依赖 proctree 本身也当成违规（那样规则会逼人删掉合法代码或在规则里开洞）。
func TestAllowedRuntimeEdgesAreNotFlagged(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{"supervisor 的子包直接依赖 proctree", map[string]string{"kernel/internal/supervisor/sub/s.go": impAs("sub", "internal/proctree")}},
		{"supervisor 的测试文件直接依赖 proctree", map[string]string{"kernel/internal/supervisor/s_test.go": impAs("supervisor", "internal/proctree")}},
		{"proctree 子包依赖 proctree 本身", map[string]string{"internal/proctree/sub/p.go": impAs("sub", "internal/proctree")}},
		{"消费者只经 supervisor 间接依赖 proctree", map[string]string{"kernel/internal/consumer/c3.go": imp("kernel/internal/supervisor")}},
		// R9–R15 的正向对照：允许的方向、测试文件、子包与名字相近的其他模块不能被误报。
		{"store 的测试文件导入 SQLite 驱动", map[string]string{"kernel/internal/store/x_test.go": impExt("store", "modernc.org/sqlite")}},
		{"store 的外部测试包导入 SQLite 驱动", map[string]string{"kernel/internal/store/x_x_test.go": impExt("store_test", "modernc.org/sqlite")}},
		{"名字相近的 modernc.org/sqlitex 不是 SQLite 驱动", map[string]string{"kernel/internal/core/db.go": impExt("core", "modernc.org/sqlitex")}},
		{"项目内名为 modernc.org/sqlite 的路径不是外部驱动", map[string]string{"kernel/internal/core/db.go": impAs("core", "modernc.org/sqlite")}},
		{"其他包经 store 间接使用 SQLite 驱动", map[string]string{"kernel/internal/core/db.go": impAs("core", "kernel/internal/store")}},
		{"config 的测试文件依赖 store 与 audit", map[string]string{"kernel/internal/config/x_test.go": importsOf("config", "kernel/internal/store", "kernel/internal/audit")}},
		{"scheduler 的子包依赖 store、audit、eventbus", map[string]string{"kernel/internal/scheduler/sub/s.go": importsOf("sub", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/eventbus")}},
		{"scheduler 依赖子包 civil 与 manifest", map[string]string{"kernel/internal/scheduler/x.go": importsOf("scheduler", "kernel/internal/scheduler/civil", "kernel/internal/manifest")}},
		{"secrets 的测试文件依赖 manifest", map[string]string{"kernel/internal/secrets/x_test.go": impAs("secrets", "kernel/internal/manifest")}},
		{"eventbus 的测试文件只依赖标准库", map[string]string{"kernel/internal/eventbus/x_test.go": "package eventbus\n\nimport _ \"testing\"\n"}},
		{"daemon 的测试文件同时依赖 supervisor 与基础设施层", map[string]string{"kernel/cmd/duohelm/main_test.go": importsOf("main", "kernel/internal/supervisor", "kernel/internal/store", "kernel/internal/eventbus")}},
		// R1、R17–R20 的正向对照：合法的依赖方向、测试文件、子包与名字相近的路径不能被误报。
		{"client 依赖生成契约与 apistate", map[string]string{"kernel/client/x.go": importsOf("client", "gen/go/duohelm/v1", "kernel/apistate")}},
		{"cli 的测试文件与子包导入 cobra", map[string]string{"kernel/cli/x_test.go": impExt("cli", "github.com/spf13/cobra"), "kernel/cli/sub/s.go": impExt("sub", "github.com/spf13/cobra/doc")}},
		{"gateway/cmd/duohelm-gateway 导入 cobra", map[string]string{"gateway/cmd/duohelm-gateway/cobra.go": impExt("main", "github.com/spf13/cobra")}},
		{"kernel/cmd/duohelm 导入 cobra", map[string]string{"kernel/cmd/duohelm/cobra.go": impExt("main", "github.com/spf13/cobra")}},
		{"tui 的测试文件与子包导入 charmbracelet", map[string]string{"kernel/tui/x_test.go": impExt("tui", "github.com/charmbracelet/lipgloss"), "kernel/tui/sub/s.go": impExt("sub", "github.com/charmbracelet/bubbles/textinput")}},
		{"名字相近的 cobrax 与 charmbraceletx 不是被限制的库", map[string]string{"kernel/internal/core/x.go": importsExt("core", "github.com/spf13/cobrax", "github.com/charmbraceletx/bubbletea")}},
		{"项目内名为 github.com/spf13/cobra 的路径不是外部库", map[string]string{"kernel/internal/core/x.go": impAs("core", "github.com/spf13/cobra")}},
		{"kernel/cmd/duohelm 的测试文件依赖 api 与 halt", map[string]string{"kernel/cmd/duohelm/x_test.go": importsOf("main", "kernel/internal/api", "kernel/internal/halt")}},
		{"halt 的子包依赖 halt 本身（包自身不受 R17 约束）", map[string]string{"kernel/internal/halt/sub/s.go": impAs("sub", "kernel/internal/halt")}},
		// R21–R23 的正向对照：标准库、桌面外壳允许的依赖方向与名字相近的路径不能被误报。
		{"web 的测试文件与子包只依赖标准库", map[string]string{
			"web/x_test.go": "package web\n\nimport (\n\t_ \"net/http/httptest\"\n\t_ \"testing/fstest\"\n)\n",
			"web/lib/x.go":  "package lib\n\nimport _ \"embed\"\n",
		}},
		{"desktop 的子包与测试文件依赖根模块的公开包、Wails 与自己的其他包", map[string]string{
			"desktop/internal/mid/m.go":    "package mid\n",
			"desktop/internal/x/x.go":      importsOf("x", "desktop/internal/mid", "web", "kernel/apistate", "kernel/client", "internal/lib"),
			"desktop/internal/x/x_test.go": impExt("x", "github.com/wailsapp/wails/v3/pkg/application"),
		}},
		{"名字相近的 kernel/internalx 与 probesx 不是 desktop 的禁止目标", map[string]string{
			"desktop/internal/x/x.go": importsOf("x", "kernel/internalx", "probesx"),
			"kernel/internalx/i.go":   "package internalx\n",
			"probesx/p.go":            "package probesx\n",
		}},
		{"名字相近的 wailsappx 不是 Wails", map[string]string{"kernel/internal/core/x.go": impExt("core", "github.com/wailsappx/wails/v3")}},
		// R24 的正向对照：gatewayclient 与 update 的测试文件、egress 自己的子包，以及只经 gatewayclient 间接依赖 egress 的包不能被误报。
		{"gatewayclient 与 update 的测试文件导入 egress", map[string]string{
			"kernel/internal/gatewayclient/g_test.go": impAs("gatewayclient", "internal/egress"),
			"internal/update/u_test.go":               impAs("update", "internal/egress"),
		}},
		{"egress 的子包导入 egress 本身", map[string]string{"internal/egress/sub/s.go": impAs("sub", "internal/egress")}},
		{"daemon 只经 gatewayclient 间接依赖 egress", map[string]string{"kernel/cmd/duohelm/gw.go": impExt("main", realModule+"/kernel/internal/gatewayclient")}},
		// R25–R30 的正向对照：允许的依赖方向、测试文件、子包与名字相近的路径不能被误报。
		{"gwcrypto 的子包与测试文件只依赖标准库与根 internal 的辅助包", map[string]string{
			"internal/gwcrypto/sub/s.go":      "package sub\n\nimport _ \"crypto/x509\"\n",
			"internal/gwcrypto/sub/s_test.go": importsOf("sub", "internal/lib"),
			"internal/gwcrypto/x_test.go":     "package gwcrypto\n\nimport _ \"testing\"\n",
		}},
		{"gatewayclient 的测试文件与子包依赖 store、audit、secrets、eventbus、egress、gwcrypto", map[string]string{
			"kernel/internal/gatewayclient/x_test.go": importsOf("gatewayclient", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/secrets", "kernel/internal/eventbus", "internal/egress", "internal/gwcrypto"),
			"kernel/internal/gatewayclient/sub/s.go":  importsOf("sub", "kernel/internal/gatewayclient", "kernel/internal/store"),
		}},
		{"daemon 及其测试文件直接依赖 gatewayclient", map[string]string{"kernel/cmd/duohelm/gw_test.go": impAs("main", "kernel/internal/gatewayclient")}},
		{"名字相近的 gatewayx 不是 gateway（kernel 可以依赖）", map[string]string{
			"kernel/internal/core/x.go": impAs("core", "gatewayx/shared"),
			"gatewayx/shared/s.go":      "package shared\n",
		}},
		{"gateway 依赖 kernel/apistate（状态文件格式是双端共用的）", map[string]string{"gateway/internal/state/x.go": impAs("state", "kernel/apistate")}},
		{"host 的子包与测试文件直接依赖 proctree 与 pluginipc", map[string]string{
			"gateway/internal/host/sub/s.go":  importsOf("sub", "internal/proctree", "internal/pluginipc"),
			"gateway/internal/host/h_test.go": importsOf("host", "internal/proctree", "internal/pluginipc"),
		}},
		{"网关命令只经 host 间接依赖 proctree 与 pluginipc", map[string]string{
			"gateway/internal/host/launch.go": importsOf("host", "internal/proctree", "internal/pluginipc"),
			"gateway/cmd/gw/host.go":          impExt("main", realModule+"/gateway/internal/host"),
		}},
		{"网关 admin 与 cmd 依赖 kernel/apistate（状态文件格式双端共用）", map[string]string{
			"gateway/internal/admin/f.go": impAs("admin", "kernel/apistate"),
			"gateway/cmd/gw/api.go":       impExt("main", realModule+"/kernel/apistate"),
		}},
		{"网关各包的测试文件依赖允许方向上的下层包", map[string]string{
			"gateway/internal/server/s_test.go": importsOf("server", "gateway/internal/auth", "gateway/internal/guard", "gateway/internal/state"),
			"gateway/internal/admin/a_test.go":  importsOf("admin", "gateway/internal/server", "gateway/internal/auth", "gateway/internal/guard", "gateway/internal/state"),
		}},
		{"名字相近的 statex 与 hostx 不在 R30 的分层范围内", map[string]string{
			"gateway/internal/statex/s.go": importsOf("statex", "gateway/internal/server", "gateway/internal/admin", "gateway/internal/host"),
			"gateway/internal/hostx/h.go":  importsOf("hostx", "gateway/internal/state", "gateway/internal/server"),
		}},
		// R31、R32 的正向对照：remote 的允许依赖、daemon 及其测试文件导入 remote、子包与名字相近的路径不能被误报。
		{"remote 的测试文件与子包依赖 store、audit、secrets、web、生成契约与根 internal 辅助包", map[string]string{
			"kernel/internal/remote/x_test.go": importsOf("remote", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/secrets", "web", "gen/go/duohelm/v1", "internal/lib"),
			"kernel/internal/remote/sub/s.go":  importsOf("sub", "kernel/internal/remote", "kernel/internal/store"),
		}},
		{"daemon 及其测试文件直接依赖 remote", map[string]string{"kernel/cmd/duohelm/remote_test.go": impAs("main", "kernel/internal/remote")}},
		{"名字相近的 remotex 不受 R32 约束", map[string]string{"kernel/internal/remotex/r.go": importsOf("remotex", "kernel/internal/config", "kernel/internal/scheduler")}},
		// R33–R38 的正向对照：白名单内的依赖、合法的命令入口、子包与名字相近的路径不能被误报。
		{"pyenv 的测试文件、外部测试包与子包依赖标准库、go-toml、testsandbox 与自己的子包", map[string]string{
			"internal/pyenv/x_test.go":   importsExt("pyenv", "os/exec", "github.com/pelletier/go-toml/v2/unstable", realModule+"/internal/testsandbox"),
			"internal/pyenv/x_x_test.go": impExt("pyenv_test", realModule+"/internal/testsandbox"),
			"internal/pyenv/sub/s.go":    importsExt("sub", realModule+"/internal/pyenv", "crypto/sha256"),
		}},
		{"update 的子包 duohelm-sign 依赖 update，测试文件依赖 egress、winacl、x/sys 的其他子路径与 testsandbox", map[string]string{
			"internal/update/cmd/duohelm-sign/m.go": "package main\n\nimport _ \"" + realModule + "/internal/update\"\n\nfunc main() {}\n",
			"internal/update/x_test.go":             importsExt("update", realModule+"/internal/egress", realModule+"/internal/winacl", "golang.org/x/sys/unix", realModule+"/internal/testsandbox"),
		}},
		{"updatecli 的测试文件依赖 update 与 testsandbox", map[string]string{"internal/updatecli/x_test.go": importsOf("updatecli", "internal/update", "internal/testsandbox")}},
		{"kernel/cli 及其测试文件依赖 pyenv、update、updatecli", map[string]string{
			"kernel/cli/setup.go":       impAs("cli", "internal/pyenv"),
			"kernel/cli/update.go":      importsOf("cli", "internal/update", "internal/updatecli"),
			"kernel/cli/update_test.go": importsOf("cli", "internal/pyenv", "internal/update", "internal/updatecli"),
		}},
		{"daemon 及其测试文件依赖 pyenv 与 updatecli（update 只经 updatecli）", map[string]string{
			"kernel/cmd/duohelm/venv.go":        impExt("main", realModule+"/internal/pyenv"),
			"kernel/cmd/duohelm/update.go":      impExt("main", realModule+"/internal/updatecli"),
			"kernel/cmd/duohelm/update_test.go": importsOf("main", "internal/pyenv", "internal/updatecli"),
		}},
		{"网关命令入口及其测试文件依赖 pyenv、update、updatecli", map[string]string{
			"gateway/cmd/duohelm-gateway/venv.go":        impExt("main", realModule+"/internal/pyenv"),
			"gateway/cmd/duohelm-gateway/update.go":      importsExt("main", realModule+"/internal/update", realModule+"/internal/updatecli"),
			"gateway/cmd/duohelm-gateway/update_test.go": importsExt("main", realModule+"/internal/update", realModule+"/internal/updatecli"),
		}},
		{"名字相近的 pyenvx、updatex、updateclix 不受 R33–R37 约束", map[string]string{
			"internal/pyenvx/p.go":      importsOf("pyenvx", "internal/netguard", "internal/lib"),
			"internal/updatex/u.go":     importsOf("updatex", "internal/netguard", "internal/lib"),
			"internal/updateclix/u.go":  importsOf("updateclix", "internal/netguard", "internal/lib"),
			"kernel/internal/core/x.go": importsOf("core", "internal/pyenvx", "internal/updatex", "internal/updateclix"),
		}},
		{"daemon 及其测试文件依赖 runver", map[string]string{"kernel/cmd/duohelm/runver.go": impExt("main", realModule+"/kernel/internal/runver"), "kernel/cmd/duohelm/runver_test.go": impAs("main", "kernel/internal/runver")}},
		{"runver 的子包与测试文件依赖 store、audit、testsandbox 与自己的子包", map[string]string{
			"kernel/internal/runver/sub/s.go":  importsOf("sub", "kernel/internal/runver", "kernel/internal/store", "kernel/internal/audit"),
			"kernel/internal/runver/x_test.go": importsExt("runver", realModule+"/kernel/internal/store", realModule+"/kernel/internal/audit", realModule+"/internal/testsandbox", "testing"),
		}},
		{"daemon、网关入口及其测试文件依赖 builtin（内置更新配置只在二进制入口装配）", map[string]string{
			"kernel/cmd/duohelm/main.go":                     importsOf("main", "internal/updatecli", "internal/updatecli/builtin"),
			"kernel/cmd/duohelm/update_env_test.go":          impAs("main", "internal/updatecli/builtin"),
			"gateway/cmd/duohelm-gateway/main.go":            importsOf("main", "internal/updatecli", "internal/updatecli/builtin"),
			"gateway/cmd/duohelm-gateway/update_env_test.go": impAs("main", "internal/updatecli/builtin"),
		}},
		{"名字相近的 runverx 不受 R37 约束", map[string]string{"kernel/internal/runverx/x.go": importsOf("runverx", "kernel/internal/config", "kernel/internal/scheduler")}},
		{"halt 的测试文件依赖 store、audit、eventbus、scheduler、manifest", map[string]string{"kernel/internal/halt/x_test.go": importsOf("halt", "kernel/internal/store", "kernel/internal/audit", "kernel/internal/eventbus", "kernel/internal/scheduler", "kernel/internal/manifest")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // 同 TestRulesRejectViolations：各用例的临时模块互不共享状态
			files := cleanFiles()
			for k, v := range tc.files {
				files[k] = v
			}
			vs, err := checkRepo(writeModule(t, files))
			if err != nil {
				t.Fatal(err)
			}
			if len(vs) != 0 {
				t.Fatalf("合法依赖不应报错: %v", vs)
			}
		})
	}
}

// TestEveryRuleHasViolationCase 防止新增规则却忘了写反例（规则表与反例表必须一一对应）。
func TestEveryRuleHasViolationCase(t *testing.T) {
	ids := map[string]bool{}
	for _, r := range importRules {
		if ids[r.ID] {
			t.Fatalf("规则 ID %s 重复", r.ID)
		}
		ids[r.ID] = true
	}
	covered := map[string]bool{}
	for _, tc := range violationCases {
		if !strings.Contains(tc.rule, "+") { // 同时触发多条规则的反例不能证明其中任何一条单独有效
			covered[tc.rule] = true
		}
	}
	var missing []string
	for _, r := range importRules {
		if !covered[r.ID] {
			missing = append(missing, r.ID)
		}
	}
	for _, id := range extraRuleIDs {
		if ids[id] {
			t.Fatalf("规则 ID %s 重复", id)
		}
		ids[id] = true
		if !covered[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("这些规则没有反例测试: %v", missing)
	}
}

// 未知不等于没有违规：规则来源范围匹配不到包、源码无法解析时必须失败。
func TestUnknownStateFailsClosed(t *testing.T) {
	t.Run("多个来源模式中只有一个匹配不到", func(t *testing.T) {
		files := cleanFiles()
		delete(files, "kernel/tui/tui.go") // kernel/cli 仍在，R1 整体范围非空，但 kernel/tui/... 已无包
		vs, err := checkRepo(writeModule(t, files))
		if err != nil {
			t.Fatal(err)
		}
		if got := ruleIDs(vs); len(got) != 1 || got[0] != "R1" || !strings.Contains(vs[0].Msg, "kernel/tui/...") ||
			!strings.Contains(vs[0].Msg, "没有匹配到任何包") {
			t.Fatalf("单个来源模式匹配不到包应由 R1 报告，实际 %v", vs)
		}
	})
	t.Run("基础设施包目录消失", func(t *testing.T) {
		// eventbus 目录改名或删除后，R10 的来源范围为空；R9 的来源模式之一同样落空。两者都必须报“没有匹配到任何包”，不能静默失效。
		files := cleanFiles()
		delete(files, "kernel/internal/eventbus/e.go")
		vs, err := checkRepo(writeModule(t, files))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(ruleIDs(vs), "+"); got != "R10+R9" {
			t.Fatalf("eventbus 消失应由 R10 与 R9 报告，实际 %s: %v", got, vs)
		}
		for _, v := range vs {
			if !strings.Contains(v.Msg, "kernel/internal/eventbus/...") || !strings.Contains(v.Msg, "没有匹配到任何包") {
				t.Fatalf("应报告来源模式没有匹配到任何包，实际 %v", v)
			}
		}
	})
	t.Run("目录状态读取失败", func(t *testing.T) {
		old := statFile
		t.Cleanup(func() { statFile = old })
		statFile = func(name string) (os.FileInfo, error) {
			if filepath.Base(filepath.Dir(name)) == "cli" && filepath.Base(name) == "go.mod" {
				return nil, fs.ErrPermission
			}
			return os.Stat(name)
		}
		if _, err := checkRepo(writeModule(t, cleanFiles())); err == nil {
			t.Fatal("go.mod 状态读取失败（非“不存在”）必须返回错误，而不是当作没有 go.mod")
		}
	})
	t.Run("来源范围为空", func(t *testing.T) {
		files := cleanFiles()
		delete(files, "kernel/cli/cli.go")
		delete(files, "kernel/tui/tui.go")
		vs, err := checkRepo(writeModule(t, files))
		if err != nil {
			t.Fatal(err)
		}
		if got := ruleIDs(vs); len(got) != 1 || got[0] != "R1" || !strings.Contains(vs[0].Msg, "没有匹配到任何包") {
			t.Fatalf("来源范围为空应由 R1 报告，实际 %v", vs)
		}
	})
	t.Run("源码无法解析", func(t *testing.T) {
		files := cleanFiles()
		files["kernel/cli/broken.go"] = "这不是 Go 源码\n"
		if _, err := checkRepo(writeModule(t, files)); err == nil {
			t.Fatal("无法解析的源码必须返回错误，而不是被跳过")
		}
	})
	t.Run("desktop 模块消失", func(t *testing.T) {
		files := cleanFiles()
		delete(files, "desktop/go.mod")
		delete(files, "desktop/cmd/app/main.go")
		if _, err := checkRepo(writeModule(t, files)); err == nil {
			t.Fatal("desktop/go.mod 读不到（未知）必须返回错误，而不是当作没有违规")
		}
	})
	t.Run("desktop 模块没有任何包", func(t *testing.T) {
		files := cleanFiles()
		delete(files, "desktop/cmd/app/main.go")
		vs, err := checkRepo(writeModule(t, files))
		if err != nil {
			t.Fatal(err)
		}
		// desktop 的四条规则（R22、R24、R34、R36）来源范围都是整个 desktop 模块，各自报告一次“没有匹配到任何包”。
		want := []string{"R22", "R24", "R34", "R36"}
		got := ruleIDs(vs)
		if len(vs) != len(want) || len(got) != len(want) {
			t.Fatalf("desktop 没有任何包应由 %v 各报告一次“没有匹配到任何包”，实际 %v", want, vs)
		}
		for i, v := range vs {
			if got[i] != want[i] || !strings.Contains(v.Msg, "没有匹配到任何包") {
				t.Fatalf("desktop 没有任何包应由 %v 各报告一次“没有匹配到任何包”，实际 %v", want, vs)
			}
		}
	})
	t.Run("desktop 源码无法解析", func(t *testing.T) {
		files := cleanFiles()
		files["desktop/cmd/app/broken.go"] = "这不是 Go 源码\n"
		if _, err := checkRepo(writeModule(t, files)); err == nil {
			t.Fatal("desktop 里无法解析的源码必须返回错误，而不是被跳过")
		}
	})
	t.Run("desktop/go.mod 无法解析", func(t *testing.T) {
		files := cleanFiles()
		files["desktop/go.mod"] = "这不是 go.mod\n"
		if _, err := checkRepo(writeModule(t, files)); err == nil {
			t.Fatal("desktop/go.mod 无法解析必须返回错误")
		}
	})
	t.Run("web 包消失", func(t *testing.T) {
		files := cleanFiles()
		delete(files, "web/embed.go")
		delete(files, "web/embed_test.go")
		vs, err := checkRepo(writeModule(t, files))
		if err != nil {
			t.Fatal(err)
		}
		if got := ruleIDs(vs); len(got) != 1 || got[0] != "R21" || !strings.Contains(vs[0].Msg, "web/...") ||
			!strings.Contains(vs[0].Msg, "没有匹配到任何包") {
			t.Fatalf("web 消失应由 R21 报告“没有匹配到任何包”，实际 %v", vs)
		}
	})
	t.Run("go.mod 无法解析", func(t *testing.T) {
		files := cleanFiles()
		files["go.mod"] = "这不是 go.mod\n"
		if _, err := checkRepo(writeModule(t, files)); err == nil {
			t.Fatal("无法解析的 go.mod 必须返回错误")
		}
	})
}

func TestMatchPattern(t *testing.T) {
	const m = "example.com/m"
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"kernel/...", m + "/kernel", true},
		{"kernel/...", m + "/kernel/cli/x", true},
		{"kernel/...", m + "/kernelx", false},
		{"kernel/...", "other.com/kernel", false},
		{"kernel/cli", m + "/kernel/cli", true},
		{"kernel/cli", m + "/kernel/cli/x", false},
		// "..." 单独出现是根模块的全部包。
		{"...", m, true},
		{"...", m + "/kernel/cli/x", true},
		{"...", m + "x", false},
		{"...", "other.com/kernel", false},
		// "ext:" 前缀是绝对 import 路径，不拼接根模块路径，并按路径段边界匹配。
		{"ext:modernc.org/sqlite/...", "modernc.org/sqlite", true},
		{"ext:modernc.org/sqlite/...", "modernc.org/sqlite/lib", true},
		{"ext:modernc.org/sqlite/...", "modernc.org/sqlitex", false},
		{"ext:modernc.org/sqlite/...", "modernc.org/sqlit", false},
		{"ext:modernc.org/sqlite/...", m + "/modernc.org/sqlite", false},
		{"ext:modernc.org/sqlite", "modernc.org/sqlite", true},
		{"ext:modernc.org/sqlite", "modernc.org/sqlite/lib", false},
		// nonStdlibPattern 匹配全部非标准库路径，与模块路径无关。
		{nonStdlibPattern, "embed", false},
		{nonStdlibPattern, "net/http/httptest", false},
		{nonStdlibPattern, "unsafe", false},
		{nonStdlibPattern, m + "/web", true},
		{nonStdlibPattern, "golang.org/x/sys/windows", true},
		{nonStdlibPattern, "C", true},
		{nonStdlibPattern, "./local", true},
		{nonStdlibPattern, "../up", true},
		{nonStdlibPattern, "", true},
		// nonInternalPattern 是“标准库 + 根模块 internal/...”之外的一切：只有标准库与根模块 internal 之内的包不算；
		// 根模块的其他项目内包（web、desktop、kernel、gateway、probes、gen 与将来新增的顶层包）、根模块自身、cgo 伪包 "C"、相对路径、空路径与名字和根模块或 internal 相近的路径都算（Fail-Closed）。
		{nonInternalPattern, "crypto/tls", false},
		{nonInternalPattern, "unsafe", false},
		{nonInternalPattern, m + "/internal", false},
		{nonInternalPattern, m + "/internal/lib", false},
		{nonInternalPattern, m + "/internal/lib/sub", false},
		{nonInternalPattern, m, true},
		{nonInternalPattern, m + "/web", true},
		{nonInternalPattern, m + "/web/assets", true},
		{nonInternalPattern, m + "/desktop/shell", true},
		{nonInternalPattern, m + "/kernel/apistate", true},
		{nonInternalPattern, m + "/gateway/internal/state", true},
		{nonInternalPattern, m + "/probes/p6", true},
		{nonInternalPattern, m + "/gen/go/duohelm/v1", true},
		{nonInternalPattern, m + "/newtop/lib", true},
		{nonInternalPattern, m + "/internalx/lib", true},
		{nonInternalPattern, m + "x/internal/lib", true},
		{nonInternalPattern, "golang.org/x/crypto/argon2", true},
		{nonInternalPattern, "other.com/m/internal/lib", true},
		{nonInternalPattern, "C", true},
		{nonInternalPattern, "./local", true},
		{nonInternalPattern, "", true},
	} {
		if got := matchPattern(m, tc.pattern, tc.path); got != tc.want {
			t.Errorf("matchPattern(%q, %q) = %v，期望 %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestParseGoMod(t *testing.T) {
	const m = "example.com/m"
	t.Run("括号块、注释与引号", func(t *testing.T) {
		mf, err := parseGoMod("// 注释\r\nmodule \"" + m + "\" // 行尾注释\r\n\r\ngo 1.26\r\n\r\n" +
			"require (\r\n\texample.com/a v1.0.0 // indirect\r\n\t\"example.com/b\" v1.1.0\r\n)\r\n\r\n" +
			"require example.com/c v0.1.0\r\n\r\n" +
			"replace (\r\n\texample.com/a => ./local/a\r\n\texample.com/b v1.1.0 => example.com/b2 v1.2.0\r\n)\r\n" +
			"replace example.com/c => ../probes/c\r\n" +
			"godebug (\r\n\tdefault=go1.26\r\n)\r\n")
		if err != nil {
			t.Fatal(err)
		}
		if mf.Module.Path != m {
			t.Errorf("module = %q", mf.Module.Path)
		}
		var req []string
		for _, r := range mf.Require {
			req = append(req, r.Path)
		}
		if got := strings.Join(req, ","); got != "example.com/a,example.com/b,example.com/c" {
			t.Errorf("require = %s", got)
		}
		if len(mf.Replace) != 3 {
			t.Fatalf("replace 数量 = %d，期望 3", len(mf.Replace))
		}
		if r := mf.Replace[0]; r.Old.Path != "example.com/a" || r.New.Path != "./local/a" || r.New.Version != "" {
			t.Errorf("replace[0] = %+v", r)
		}
		if r := mf.Replace[1]; r.Old.Path != "example.com/b" || r.New.Path != "example.com/b2" || r.New.Version != "v1.2.0" {
			t.Errorf("replace[1] = %+v", r)
		}
		if r := mf.Replace[2]; r.New.Path != "../probes/c" {
			t.Errorf("replace[2] = %+v", r)
		}
	})
	t.Run("注释紧贴词尾", func(t *testing.T) {
		// 词与 // 之间没有空格时，// 仍然开始行尾注释，不能并进词里。
		mf, err := parseGoMod("module " + m + "\nrequire example.com/a v1.0.0// indirect\nreplace example.com/a => ./a// 本地\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(mf.Require) != 1 || mf.Require[0].Path != "example.com/a" {
			t.Errorf("require = %+v，期望 example.com/a", mf.Require)
		}
		if len(mf.Replace) != 1 || mf.Replace[0].New.Path != "./a" {
			t.Errorf("replace = %+v，期望新路径 ./a", mf.Replace)
		}
	})
	for _, tc := range []struct{ name, src string }{
		{"没有 module", "go 1.26\n"},
		{"未知指令", "module " + m + "\n这不是 go.mod\n"},
		{"块没有结束", "module " + m + "\nrequire (\n\texample.com/a v1.0.0\n"},
		{"require 缺版本", "module " + m + "\nrequire example.com/a\n"},
		{"replace 缺箭头", "module " + m + "\nreplace example.com/a ./a\n"},
		{"replace 箭头右侧为空", "module " + m + "\nreplace example.com/a =>\n"},
		{"引号没有结束", "module \"" + m + "\n"},
		{"require 多余参数", "module " + m + "\nrequire example.com/a v1.0.0 extra\n"},
		{"重复 module", "module " + m + "\nmodule example.com/other\n"},
		{"module 不能用括号块", "module (\n\t" + m + "\n)\n"},
		{"go 不能用括号块", "module " + m + "\ngo (\n\t1.26\n)\n"},
	} {
		t.Run("拒绝："+tc.name, func(t *testing.T) {
			if mf, err := parseGoMod(tc.src); err == nil {
				t.Fatalf("应当报错，实际解析出 %+v", mf)
			}
		})
	}
}
