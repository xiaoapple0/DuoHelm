package archtest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// 本文件是 probes/ 约定（Issue #7 M0.6）的守卫，与规则 R4 配套，目标是：探针永远不会被生产构建或发布物带上。
//
// R4（续）——探针必须与根模块隔离：
//   - probes/<名称>/ 必须自带 go.mod，模块路径必须是 <根模块>/probes/<名称>。没有 go.mod 的探针目录会悄悄并入根模块，
//     被三平台的 ./... 构建、测试与 lint 扫到；模块路径固定在 probes/ 下，是为了让上面 checkGoMod 对
//     require / replace 的识别（按路径前缀）真正生效；
//   - probes/ 根目录下不得直接放 .go 文件或 go.mod（没有 go.mod 的 .go 文件属于根模块的包 <根模块>/probes）；
//   - 任何 go.work 的 use / replace 不得指向 probes（“不加入 go.work”）；相对路径按 go.work 所在目录解析；
//   - 根 .gitattributes 必须让 probes/ 目录整体 export-ignore：这是目前唯一真实存在的“发布选取”机制
//     （git archive 与 GitHub 源码包据此排除），最终发布产物的清单留到 M4 对真实产物验收。
//
// R5——探针自带说明：probes/<名称>/README.md 必须有「## 运行方法」「## 通过标准」「## 实测结论」三个非空小节
// （围栏代码块里的标题不算）。
//
// 不覆盖：符号链接指向的探针目录；$GIT_DIR/info/attributes 与子目录里的 .gitattributes；
// 大小写不敏感文件系统（Windows 默认）上 core.ignorecase 对 .gitattributes 模式的影响（这里按大小写敏感匹配，
// 在 Linux 上成立的写法在 Windows 上也成立，反之则不一定）；经环境变量 GOWORK 指定的工作区文件。

const ruleProbeReadme = "R5"

// extraRuleIDs 是不在 importRules 表里、由本文件直接检查的规则；它们同样必须有反例。
var extraRuleIDs = []string{ruleProbeReadme, ruleDesktopScope}

// probeReadmeSections 是探针 README 必须有的二级标题。
var probeReadmeSections = []string{"运行方法", "通过标准", "实测结论"}

// checkProbes 检查 root 下的 probes 约定。读取、解析失败返回错误（未知），不当作“没有违规”。
func checkProbes(root, module string) ([]violation, error) {
	var out []violation
	for _, check := range []func(root, module string) ([]violation, error){checkProbeDirs, checkGoWork, checkExportIgnore} {
		vs, err := check(root, module)
		if err != nil {
			return nil, err
		}
		out = append(out, vs...)
	}
	return out, nil
}

// checkProbeDirs 检查 probes/ 下每个子目录：独立模块（R4）与自带 README（R5）。
// probes/ 不存在表示还没有探针；其他读取错误是“未知”。
func checkProbeDirs(root, module string) ([]violation, error) {
	entries, err := os.ReadDir(filepath.Join(root, "probes"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 probes 目录: %w", err)
	}
	var out []violation
	for _, e := range entries {
		if !e.IsDir() {
			// probes/ 根目录本身没有 go.mod：直接放在这里的 .go 文件属于根模块的包 <根模块>/probes，会被 ./... 扫到；
			// 放 go.mod 则让 probes/ 自己成为一个模块，探针不再各自独立。其余是 README.md 等约定文件。
			// 以 . 或 _ 开头的文件 go 命令会忽略。
			if n := e.Name(); !strings.HasPrefix(n, ".") && !strings.HasPrefix(n, "_") && (strings.HasSuffix(n, ".go") || n == "go.mod") {
				out = append(out, violation{ruleNoProbes, fmt.Sprintf("probes/%s 不得直接放在 probes/ 根目录：探针必须各自放在 probes/<名称>/ 下的独立模块里，否则会并入根模块被 ./... 扫描", n)})
			}
			continue
		}
		if n := e.Name(); strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") || n == "testdata" {
			continue // go 命令与 loadGraph 同样忽略这些目录，它们不可能成为包
		}
		rel := "probes/" + e.Name()
		dir := filepath.Join(root, "probes", e.Name())

		info, err := statFile(filepath.Join(dir, "go.mod"))
		switch {
		case errors.Is(err, fs.ErrNotExist) || (err == nil && info.IsDir()):
			out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 没有自己的 go.mod，会并入根模块被 ./... 扫描；探针必须是独立 Go 模块", rel)})
		case err != nil:
			return nil, fmt.Errorf("读取 %s/go.mod 的状态: %w", rel, err) // 未知不等于不存在
		default:
			mf, err := readModFile(filepath.Join(dir, "go.mod"))
			if err != nil {
				return nil, err
			}
			if want := module + "/" + rel; mf.Module.Path != want {
				out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s/go.mod 的模块路径是 %q，约定必须是 %q（根 go.mod 的 require / replace 检查按此前缀识别探针）", rel, mf.Module.Path, want)})
			}
		}

		vs, err := checkProbeReadme(rel, dir)
		if err != nil {
			return nil, err
		}
		out = append(out, vs...)
	}
	return out, nil
}

func checkProbeReadme(rel, dir string) ([]violation, error) {
	b, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if errors.Is(err, fs.ErrNotExist) {
		return []violation{{ruleProbeReadme, fmt.Sprintf("%s 缺少 README.md（必须写明运行方法、通过标准、实测结论）", rel)}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s/README.md: %w", rel, err)
	}
	var out []violation
	secs := readmeSections(string(b))
	for _, name := range probeReadmeSections {
		n, ok := secs[name]
		switch {
		case !ok:
			out = append(out, violation{ruleProbeReadme, fmt.Sprintf("%s/README.md 缺少「## %s」小节", rel, name)})
		case n == 0:
			out = append(out, violation{ruleProbeReadme, fmt.Sprintf("%s/README.md 的「## %s」小节是空的", rel, name)})
		}
	}
	return out, nil
}

// readmeSections 返回 Markdown 里（围栏代码块之外的）每个二级标题及其下非空行数。
// 一级标题结束当前小节；三级及以下标题算作小节内容；围栏内的行算内容，但里面的标题不开启新小节。
func readmeSections(src string) map[string]int {
	secs := map[string]int{}
	cur := ""
	var fenceCh byte
	fenceLen := 0
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		ch, n, rest := fenceRun(strings.TrimLeft(line, " "))
		if fenceLen > 0 {
			if ch == fenceCh && n >= fenceLen && strings.TrimSpace(rest) == "" {
				fenceLen = 0
			} else if cur != "" && line != "" {
				secs[cur]++
			}
			continue
		}
		// 反引号围栏的 info string 不能含反引号（CommonMark）：行首的 ```go run .``` 是行内代码，不是围栏。
		if n >= 3 && (ch != '`' || !strings.Contains(rest, "`")) {
			fenceCh, fenceLen = ch, n // 围栏分隔行本身不算内容：只有一个空代码块的小节仍然是空的
			continue
		}
		if t, ok := strings.CutPrefix(line, "## "); ok {
			cur = strings.TrimSpace(t)
			secs[cur] += 0
			continue
		}
		if strings.HasPrefix(line, "# ") {
			cur = ""
			continue
		}
		if cur != "" && line != "" {
			secs[cur]++
		}
	}
	return secs
}

// fenceRun 返回行首连续的 ` 或 ~ 的字符、个数与其后内容；不以它们开头时个数为 0。
func fenceRun(line string) (ch byte, n int, rest string) {
	if line == "" || (line[0] != '`' && line[0] != '~') {
		return 0, 0, line
	}
	ch = line[0]
	for n < len(line) && line[n] == ch {
		n++
	}
	return ch, n, line[n:]
}

// checkGoWork 检查仓库里每个 go.work：use 与 replace 不得指向 probes（含大小写变体与 .. 绕路）。
func checkGoWork(root, module string) ([]violation, error) {
	var out []violation
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "go.work" {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		uses, replaces, err := parseGoWork(string(b))
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		// 相对路径相对于 go.work 所在目录：probes/go.work 里的 `use ./p1`、probes/p1/go.work 里的 `use .`
		// 字面上没有 probes 目录段，解析后才指向 probes。字面路径与解析后的路径都要查（前者拦住 ../ 走出仓库根再折返的写法）。
		resolve := func(p string) string {
			p = strings.ReplaceAll(p, "\\", "/")
			if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
				return p
			}
			return path.Join(path.Dir(rel), p)
		}
		for _, u := range uses {
			if hasDirSegment(u, "probes") || hasDirSegment(resolve(u), "probes") {
				out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 不得 use probes 目录：%s（探针不加入 go.work）", rel, u)})
			}
		}
		for _, r := range replaces {
			vs := replaceViolations(rel, module, r.old, r.new, r.newVersion)
			if len(vs) == 0 && r.newVersion == "" {
				vs = replaceViolations(rel, module, r.old, resolve(r.new), "")
			}
			out = append(out, vs...)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("扫描 go.work: %w", err)
	}
	return out, nil
}

type workReplace struct{ old, new, newVersion string }

// goWorkDirectives 是 go.work 允许的指令；遇到其他指令按“未知”报错。括号块写法只有 godebug、use、replace 支持。
var goWorkDirectives = map[string]bool{"go": true, "toolchain": true, "godebug": true, "use": true, "replace": true}

// parseGoWork 解析 go.work 的 use 路径与 replace（含括号块、行尾注释、引号）。
func parseGoWork(src string) (uses []string, replaces []workReplace, err error) {
	block := ""
	apply := func(directive string, args []string) error {
		switch directive {
		case "use":
			if len(args) != 1 {
				return fmt.Errorf("use 需要 1 个路径，实际 %v", args)
			}
			uses = append(uses, args[0])
		case "replace":
			arrow := -1
			for i, a := range args {
				if a == "=>" {
					arrow = i
					break
				}
			}
			if arrow < 1 || arrow > 2 || len(args)-arrow-1 < 1 || len(args)-arrow-1 > 2 {
				return fmt.Errorf("replace 需要“旧路径 [版本] => 新路径 [版本]”，实际 %v", args)
			}
			r := workReplace{old: args[0], new: args[arrow+1]}
			if len(args)-arrow-1 == 2 {
				r.newVersion = args[arrow+2]
			}
			replaces = append(replaces, r)
		}
		return nil
	}
	for n, raw := range strings.Split(src, "\n") {
		toks, err := goModTokens(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("第 %d 行: %w", n+1, err)
		}
		if len(toks) == 0 {
			continue
		}
		if block != "" {
			if len(toks) == 1 && toks[0] == ")" {
				block = ""
				continue
			}
			if err := apply(block, toks); err != nil {
				return nil, nil, fmt.Errorf("第 %d 行: %w", n+1, err)
			}
			continue
		}
		directive := toks[0]
		if !goWorkDirectives[directive] {
			return nil, nil, fmt.Errorf("第 %d 行: 未知的 go.work 指令 %q", n+1, directive)
		}
		if len(toks) == 2 && toks[1] == "(" {
			if directive == "go" || directive == "toolchain" {
				return nil, nil, fmt.Errorf("第 %d 行: %s 指令不能使用括号块", n+1, directive)
			}
			block = directive
			continue
		}
		if err := apply(directive, toks[1:]); err != nil {
			return nil, nil, fmt.Errorf("第 %d 行: %w", n+1, err)
		}
	}
	if block != "" {
		return nil, nil, fmt.Errorf("%s 块没有结束的右括号", block)
	}
	return uses, replaces, nil
}

// checkExportIgnore 检查根 .gitattributes 让 probes/ 目录整体 export-ignore。文件不存在说明没有这条规则（违规）；
// 其他读取错误、无法判定的写法是“未知”，返回错误。
func checkExportIgnore(root, _ string) ([]violation, error) {
	b, err := os.ReadFile(filepath.Join(root, ".gitattributes"))
	if errors.Is(err, fs.ErrNotExist) {
		return []violation{{ruleNoProbes, ".gitattributes 不存在，probes/ 没有 export-ignore（git archive 与 GitHub 源码包会带上探针）"}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 .gitattributes: %w", err)
	}
	ignored, err := exportIgnored(string(b), "probes")
	if err != nil {
		return nil, fmt.Errorf(".gitattributes: %w", err)
	}
	if !ignored {
		return []violation{{ruleNoProbes, ".gitattributes 必须让 probes/ 目录整体 export-ignore（写 `probes/ export-ignore`），否则 git archive 与 GitHub 源码包会带上探针"}}, nil
	}
	return nil, nil
}

// exportIgnored 按 gitattributes 的“后面的行覆盖前面的行”规则，判断根目录下的 dir 目录是否被整体 export-ignore。
// 只认单独写的 export-ignore；-export-ignore、!export-ignore、export-ignore=值 都表示没有生效。
// 看不懂的写法（带引号的模式、** 模式、[!...] 与 POSIX 字符类、会定义 export-ignore 的 [attr] 宏，
// 以及 export-ignore 所在行里的非法属性写法，如 git 会丢弃整行的行尾 # 注释）按“未知”返回错误，不当作“没有”。
// 以 ! 开头的模式 git 会忽略，这里同样忽略。
func exportIgnored(src, dir string) (bool, error) {
	ignored := false
	for n, raw := range strings.Split(src, "\n") {
		fields := strings.Fields(raw)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		pattern, attrs := fields[0], fields[1:]
		mentions := false
		for _, a := range attrs {
			if strings.Contains(a, "export-ignore") {
				mentions = true
			}
		}
		if strings.HasPrefix(pattern, "[attr]") {
			if mentions {
				return false, fmt.Errorf("第 %d 行: 宏定义里出现 export-ignore，无法判定", n+1)
			}
			continue
		}
		if !mentions || strings.HasPrefix(pattern, "!") {
			continue
		}
		// git 遇到非法属性名（最常见的是行尾 # 注释，gitattributes 不支持行尾注释）会丢弃整行，
		// 这行的 export-ignore 实际不会生效；看不懂就按“未知”处理，而不是当作生效。
		for _, a := range attrs {
			if !validAttrToken(a) {
				return false, fmt.Errorf("第 %d 行: export-ignore 所在行里有非法的属性写法 %q，git 会丢弃整行（gitattributes 不支持行尾注释）", n+1, a)
			}
		}
		matched, err := attrPatternMatchesDir(pattern, dir)
		if err != nil {
			return false, fmt.Errorf("第 %d 行: %w", n+1, err)
		}
		if !matched {
			continue
		}
		for _, a := range attrs {
			switch {
			case a == "export-ignore":
				ignored = true
			case a == "-export-ignore", a == "!export-ignore", strings.HasPrefix(a, "export-ignore="):
				ignored = false
			}
		}
	}
	return ignored, nil
}

// validAttrToken 判断 gitattributes 的一个属性写法是否合法：name、-name、!name 或 name=值。
// 属性名只能由字母、数字、- _ . 组成且不能以 - 开头（与 git 的 attr_name_valid 一致）。
func validAttrToken(tok string) bool {
	name := tok
	if i := strings.IndexByte(name, '='); i >= 0 {
		name = name[:i]
	} else if strings.HasPrefix(name, "-") || strings.HasPrefix(name, "!") {
		name = name[1:]
	}
	if name == "" || name[0] == '-' {
		return false
	}
	for _, c := range []byte(name) {
		if c != '-' && c != '.' && c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// attrPatternMatchesDir 判断 .gitattributes 的模式是否匹配根目录下名为 dir 的目录。
// 不含 / 的模式（去掉首尾 / 后）按 glob 匹配目录名；中间含 / 的模式只可能匹配更深的路径，对根目录下的 dir 不匹配。
func attrPatternMatchesDir(pattern, dir string) (bool, error) {
	if strings.HasPrefix(pattern, `"`) {
		return false, fmt.Errorf("不支持带引号的模式 %s，无法判定", pattern)
	}
	p := strings.TrimPrefix(strings.TrimSuffix(pattern, "/"), "/")
	if strings.Contains(p, "**") {
		return false, fmt.Errorf("不支持含 ** 的模式 %s，无法判定（请写成 %s/）", pattern, dir)
	}
	// git 的 wildmatch 里 [!x] 表示取反（[^x] 也行），而 path.Match 只认 [^x]，会把 [!x] 当成字面的 ! 或 x，语义相反；
	// [[:alpha:]] 这类 POSIX 字符类 path.Match 也不支持。这些写法按“未知”处理。
	for _, bad := range []string{"[!", "[:", "[=", "[."} {
		if strings.Contains(p, bad) {
			return false, fmt.Errorf("不支持含 %s 的模式 %s，无法与 git 的通配符语义对齐，无法判定（请写成 %s/）", bad, pattern, dir)
		}
	}
	if strings.Contains(p, "/") {
		return false, nil
	}
	m, err := path.Match(p, dir)
	if err != nil {
		return false, fmt.Errorf("模式 %s 不是合法的 glob: %w", pattern, err)
	}
	return m, nil
}
