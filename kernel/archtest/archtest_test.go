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
	out := append(checkImports(g, importRules), checkGoMod(mf)...)
	return append(out, probeVs...), nil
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

// cleanFiles 是一个满足全部规则的最小模块，每条规则的来源范围都至少有一个包。
func cleanFiles() map[string]string {
	return map[string]string{
		"go.mod":                    "module " + realModule + "\n\ngo 1.26\n",
		"gen/go/duohelm/v1/gen.go":  "package v1\n",
		"internal/lib/lib.go":       "package lib\n",
		"kernel/cli/cli.go":         "package cli\n\nimport _ \"" + realModule + "/gen/go/duohelm/v1\"\n",
		"kernel/tui/tui.go":         "package tui\n\nimport _ \"" + realModule + "/gen/go/duohelm/v1\"\n",
		"kernel/internal/core/c.go": "package core\n",
		// M1 的运行时层包（R6–R8）：supervisor 汇合 manifest、proctree、pluginipc；consumer 只依赖 supervisor
		// （它经 supervisor 间接依赖 proctree，必须不被 R8 误报）。
		"kernel/internal/manifest/m.go":   "package manifest\n",
		"kernel/internal/proctree/p.go":   "package proctree\n",
		"kernel/internal/pluginipc/i.go":  "package pluginipc\n",
		"kernel/internal/supervisor/s.go": "package supervisor\n\nimport (\n\t_ \"" + realModule + "/kernel/internal/manifest\"\n\t_ \"" + realModule + "/kernel/internal/pluginipc\"\n\t_ \"" + realModule + "/kernel/internal/proctree\"\n)\n",
		"kernel/internal/consumer/c.go":   imp("kernel/internal/supervisor"),
		"kernel/cmd/app/main.go":          "package main\n\nimport _ \"" + realModule + "/kernel/internal/core\"\n\nfunc main() {}\n",
		"gateway/cmd/gw/main.go":          "package main\n\nimport _ \"" + realModule + "/internal/lib\"\n\nfunc main() {}\n",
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
	{"R6 manifest 依赖 pluginipc", "R6", map[string]string{"kernel/internal/manifest/bad/bad.go": imp("kernel/internal/pluginipc")}, "kernel/internal/manifest/bad → kernel/internal/pluginipc"},
	{"R6 manifest 依赖 proctree（同时违反 R8）", "R6+R8", map[string]string{"kernel/internal/manifest/m.go": imp("kernel/internal/proctree")}, "kernel/internal/manifest → kernel/internal/proctree"},
	{"R6 manifest 的测试文件依赖 supervisor", "R6", map[string]string{"kernel/internal/manifest/m_test.go": impAs("manifest", "kernel/internal/supervisor")}, "kernel/internal/manifest → kernel/internal/supervisor"},
	{"R6 manifest 的外部测试包依赖 pluginipc", "R6", map[string]string{"kernel/internal/manifest/m_x_test.go": "package manifest_test\n\nimport _ \"" + realModule + "/kernel/internal/pluginipc\"\n"}, "kernel/internal/manifest → kernel/internal/pluginipc"},
	{"R6 manifest 经中间包间接依赖 pluginipc", "R6", map[string]string{
		"kernel/internal/manifest/m.go": imp("kernel/internal/mid"),
		"kernel/internal/mid/mid.go":    imp("kernel/internal/pluginipc"),
	}, "kernel/internal/manifest → kernel/internal/mid → kernel/internal/pluginipc"},

	// R7：proctree 与 pluginipc 互不依赖，且都不依赖 supervisor
	{"R7 proctree 依赖 pluginipc", "R7", map[string]string{"kernel/internal/proctree/p.go": imp("kernel/internal/pluginipc")}, "kernel/internal/proctree → kernel/internal/pluginipc"},
	{"R7 pluginipc 依赖 proctree（同时违反 R8）", "R7+R8", map[string]string{"kernel/internal/pluginipc/i.go": imp("kernel/internal/proctree")}, "kernel/internal/pluginipc → kernel/internal/proctree"},
	{"R7 proctree 依赖 supervisor", "R7", map[string]string{"kernel/internal/proctree/p.go": imp("kernel/internal/supervisor")}, "kernel/internal/proctree → kernel/internal/supervisor"},
	{"R7 pluginipc 依赖 supervisor", "R7", map[string]string{"kernel/internal/pluginipc/i.go": imp("kernel/internal/supervisor")}, "kernel/internal/pluginipc → kernel/internal/supervisor"},
	{"R7 pluginipc 的子包依赖 supervisor", "R7", map[string]string{"kernel/internal/pluginipc/sub/s.go": imp("kernel/internal/supervisor")}, "kernel/internal/pluginipc/sub → kernel/internal/supervisor"},
	{"R7 proctree 的测试文件依赖 pluginipc", "R7", map[string]string{"kernel/internal/proctree/p_test.go": impAs("proctree", "kernel/internal/pluginipc")}, "kernel/internal/proctree → kernel/internal/pluginipc"},
	{"R7 proctree 经中间包间接依赖 supervisor", "R7", map[string]string{
		"kernel/internal/proctree/p.go": imp("kernel/internal/mid"),
		"kernel/internal/mid/mid.go":    imp("kernel/internal/supervisor"),
	}, "kernel/internal/proctree → kernel/internal/mid → kernel/internal/supervisor"},

	// R8：除 supervisor 外不得直接依赖 proctree
	{"R8 其他内部包依赖 proctree", "R8", map[string]string{"kernel/internal/core/c.go": imp("kernel/internal/proctree")}, "kernel/internal/core → kernel/internal/proctree"},
	{"R8 其他内部包的子包依赖 proctree", "R8", map[string]string{"kernel/internal/core/sub/s.go": imp("kernel/internal/proctree")}, "kernel/internal/core/sub → kernel/internal/proctree"},
	{"R8 其他内部包的测试文件依赖 proctree", "R8", map[string]string{"kernel/internal/core/c_test.go": impAs("core", "kernel/internal/proctree")}, "kernel/internal/core → kernel/internal/proctree"},
	{"R8 经 supervisor 的消费者另外直接依赖 proctree", "R8", map[string]string{"kernel/internal/consumer/c2.go": imp("kernel/internal/proctree")}, "kernel/internal/consumer → kernel/internal/proctree"},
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
		{"supervisor 的子包直接依赖 proctree", map[string]string{"kernel/internal/supervisor/sub/s.go": impAs("sub", "kernel/internal/proctree")}},
		{"supervisor 的测试文件直接依赖 proctree", map[string]string{"kernel/internal/supervisor/s_test.go": impAs("supervisor", "kernel/internal/proctree")}},
		{"proctree 子包依赖 proctree 本身", map[string]string{"kernel/internal/proctree/sub/p.go": impAs("sub", "kernel/internal/proctree")}},
		{"消费者只经 supervisor 间接依赖 proctree", map[string]string{"kernel/internal/consumer/c3.go": imp("kernel/internal/supervisor")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
