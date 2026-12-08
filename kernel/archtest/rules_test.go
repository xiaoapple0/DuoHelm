package archtest

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// importClause 是“来源包不得依赖目标包”的一组来源与目标。
// 模式相对根模块，写法与 go 命令一致：`kernel/cli/...` 匹配 kernel/cli 及其全部子包，不带 `...` 的是精确匹配。
type importClause struct {
	From []string
	// Except 把匹配到的包从来源里排除（来源范围按 From 取，再去掉 Except）。Except 不要求匹配到包：
	// 被排除的目录不存在时规则照常生效，所以它不参与“来源模式没有匹配到任何包”的未知判定。
	Except    []string
	Forbidden []string
	// Direct 为 true 时只检查来源包自己（含它的测试文件）的 import，不沿传递依赖展开。
	// 用于“只有某个包可以直接依赖目标”的收口规则：其他包经被允许的包间接依赖目标是合法的，
	// 展开传递依赖会把这类合法依赖误报成违规；而经任何其他中间包依赖目标，那个中间包自己会被直接检查抓到。
	Direct bool
}

// importRule 是一条依赖方向规则：来源包不得（默认是直接或间接）依赖目标包。
// 追加规则只需在 importRules 里加一行，并在 archtest_test.go 的 violationCases 里为它补一个反例。
// 规则要覆盖多组来源与目标时（例如 R7 的两个方向）用 Also 追加，它们共用同一个规则 ID，规则 ID 仍然唯一。
type importRule struct {
	ID   string
	Desc string
	importClause
	Also []importClause
}

func (r importRule) clauses() []importClause {
	return append([]importClause{r.importClause}, r.Also...)
}

const ruleNoProbes = "R4"

var importRules = []importRule{
	{
		ID:   "R1",
		Desc: "kernel/cli、kernel/tui 不得依赖 kernel/internal（与内核交互走生成的契约 gen/go，本规则不限制其他包）",
		importClause: importClause{
			From:      []string{"kernel/cli/...", "kernel/tui/..."},
			Forbidden: []string{"kernel/internal/..."},
		},
	},
	{
		ID:   "R2",
		Desc: "gateway 不得依赖 kernel/internal",
		importClause: importClause{
			From:      []string{"gateway/..."},
			Forbidden: []string{"kernel/internal/..."},
		},
	},
	{
		ID:   "R3",
		Desc: "根 internal 不得依赖 kernel、gateway（底层不得反向依赖上层）",
		importClause: importClause{
			From:      []string{"internal/..."},
			Forbidden: []string{"kernel/...", "gateway/..."},
		},
	},
	{
		ID:   ruleNoProbes,
		Desc: "生产代码（kernel、gateway、gen、根 internal）不得依赖 probes",
		importClause: importClause{
			From:      []string{"kernel/...", "gateway/...", "gen/...", "internal/..."},
			Forbidden: []string{"probes/..."},
		},
	},
	{
		ID:   "R6",
		Desc: "清单解析层 manifest 不得依赖运行时层 supervisor、proctree、pluginipc",
		importClause: importClause{
			From:      []string{"kernel/internal/manifest/..."},
			Forbidden: []string{"kernel/internal/supervisor/...", "kernel/internal/proctree/...", "kernel/internal/pluginipc/..."},
		},
	},
	{
		// 两个方向分别列出：把两者放进同一组来源与目标，会让每个包被禁止依赖自己的子包。
		ID:   "R7",
		Desc: "proctree 与 pluginipc 互不依赖，且都不得依赖 supervisor（两个底层原语只在 supervisor 汇合）",
		importClause: importClause{
			From:      []string{"kernel/internal/proctree/..."},
			Forbidden: []string{"kernel/internal/pluginipc/...", "kernel/internal/supervisor/..."},
		},
		Also: []importClause{{
			From:      []string{"kernel/internal/pluginipc/..."},
			Forbidden: []string{"kernel/internal/proctree/...", "kernel/internal/supervisor/..."},
		}},
	},
	{
		ID:   "R8",
		Desc: "除 supervisor 外，kernel/internal 下的包不得直接依赖 proctree（进程树管理统一收口在 supervisor）",
		importClause: importClause{
			From:      []string{"kernel/internal/..."},
			Except:    []string{"kernel/internal/supervisor/...", "kernel/internal/proctree/..."},
			Forbidden: []string{"kernel/internal/proctree/..."},
			Direct:    true,
		},
	},
}

// violation 是一条违规。Rule 为规则 ID。
type violation struct {
	Rule string
	Msg  string
}

func (v violation) String() string { return v.Rule + ": " + v.Msg }

// matchPattern 判断 importPath 是否匹配相对根模块的 pattern。
func matchPattern(module, pattern, importPath string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "/..."); ok {
		full := module + "/" + prefix
		return importPath == full || strings.HasPrefix(importPath, full+"/")
	}
	return importPath == module+"/"+pattern
}

func matchAny(module string, patterns []string, importPath string) bool {
	for _, p := range patterns {
		if matchPattern(module, p, importPath) {
			return true
		}
	}
	return false
}

// checkImports 按规则表检查依赖图。来源范围为空时报告违规：范围没匹配到任何包说明规则已经形同虚设
// （目录改名、模式写错），这属于“未知”，不能当作“没有违规”。
func checkImports(g *graph, rules []importRule) []violation {
	var out []violation
	for _, r := range rules {
		for _, c := range r.clauses() {
			out = append(out, checkClause(g, r, c)...)
		}
	}
	return out
}

func checkClause(g *graph, r importRule, c importClause) []violation {
	var out []violation
	// 每个来源模式都必须至少匹配到一个包：只检查合集会让其中一个目录改名后静默失效。
	for _, pattern := range c.From {
		matched := false
		for p := range g.Pkgs {
			if matchPattern(g.Module, pattern, p) {
				matched = true
			}
		}
		if !matched {
			out = append(out, violation{r.ID, fmt.Sprintf("来源模式 %s 没有匹配到任何包，规则无法生效（%s）", pattern, r.Desc)})
		}
	}
	var sources []string
	for p := range g.Pkgs {
		if matchAny(g.Module, c.From, p) && !matchAny(g.Module, c.Except, p) {
			sources = append(sources, p)
		}
	}
	sort.Strings(sources)
	for _, src := range sources {
		for _, chain := range forbiddenChains(g, src, c.Forbidden, c.Direct) {
			out = append(out, violation{r.ID, fmt.Sprintf("%s（%s）", g.trim(chain), r.Desc)})
		}
	}
	return out
}

// forbiddenChains 从 src 出发广度优先搜索，返回到达每个被禁目标的最短依赖链。
// 起点的边包含 src 自己的测试 import；之后只沿各包的生产代码 import 前进。命中目标后不再向下展开，避免噪音。
// direct 为 true 时只看起点自己的 import，不展开传递依赖。
func forbiddenChains(g *graph, src string, forbidden []string, direct bool) []string {
	s := g.Pkgs[src]
	parent := map[string]string{}
	var queue, hits []string
	visit := func(from string, imports []string) {
		for _, imp := range imports {
			if imp == src {
				continue
			}
			if _, seen := parent[imp]; seen {
				continue
			}
			parent[imp] = from
			if matchAny(g.Module, forbidden, imp) {
				hits = append(hits, imp)
				continue
			}
			queue = append(queue, imp)
		}
	}
	visit(src, append(append([]string{}, s.Imports...), s.TestImports...))
	if direct {
		queue = nil
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if p, ok := g.Pkgs[cur]; ok {
			visit(cur, p.Imports)
		}
	}
	sort.Strings(hits)
	var chains []string
	for _, h := range hits {
		var rev []string
		for n := h; n != src; n = parent[n] {
			rev = append(rev, n)
		}
		rev = append(rev, src)
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		chains = append(chains, strings.Join(rev, " → "))
	}
	return chains
}

// trim 去掉依赖链里的模块路径前缀，让输出更短。
func (g *graph) trim(s string) string { return strings.ReplaceAll(s, g.Module+"/", "") }

// checkGoMod 检查根 go.mod 不得 require / replace 任何 probes/ 模块。
// replace 的目标若是本地目录（没有版本号），路径里出现 probes 目录段也算（如 ./probes/x、../probes/x）。
func checkGoMod(mf *modFile) []violation {
	var out []violation
	isProbeModule := func(p string) bool { return matchPattern(mf.Module.Path, "probes/...", p) }
	for _, r := range mf.Require {
		if isProbeModule(r.Path) {
			out = append(out, violation{ruleNoProbes, fmt.Sprintf("go.mod 不得 require probes 模块：%s", r.Path)})
		}
	}
	for _, r := range mf.Replace {
		out = append(out, replaceViolations("go.mod", mf.Module.Path, r.Old.Path, r.New.Path, r.New.Version)...)
	}
	return out
}

// replaceViolations 检查一条 replace（go.mod 与 go.work 共用同一套判断，避免两处口径分叉）：
// 旧路径或新路径是 probes 模块，或本地目录目标的路径里出现 probes 目录段，都算违规。
// label 是出处（"go.mod" 或 "go.work"）。
func replaceViolations(label, module, oldPath, newPath, newVersion string) []violation {
	var out []violation
	isProbeModule := func(p string) bool { return matchPattern(module, "probes/...", p) }
	if isProbeModule(oldPath) {
		out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 不得 replace probes 模块：%s", label, oldPath)})
	}
	if isProbeModule(newPath) {
		out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 不得 replace 到 probes 模块：%s => %s", label, oldPath, newPath)})
	}
	if newVersion == "" && hasDirSegment(newPath, "probes") {
		out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 不得 replace 到 probes 目录：%s => %s", label, oldPath, newPath)})
	}
	return out
}

func hasDirSegment(p, seg string) bool {
	p = strings.ReplaceAll(p, "\\", "/")
	for _, s := range strings.Split(path.Clean(p), "/") {
		// Windows、macOS 默认的文件系统大小写不敏感，./Probes/x 与 ./probes/x 是同一个目录。
		if strings.EqualFold(s, seg) {
			return true
		}
	}
	return false
}
