package archtest

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func TestParseGoWork(t *testing.T) {
	t.Run("括号块、注释、引号与单行写法", func(t *testing.T) {
		uses, reps, err := parseGoWork("// 注释\r\ngo 1.26\r\n\r\nuse (\r\n\t. // 根\r\n\t\"./a\"\r\n)\r\nuse ./b\r\n" +
			"replace (\r\n\texample.com/x => ./x\r\n\texample.com/y v1.0.0 => example.com/z v1.1.0\r\n)\r\n" +
			"replace example.com/w => ../w\r\ngodebug (\r\n\tdefault=go1.26\r\n)\r\n")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(uses, ","); got != ".,./a,./b" {
			t.Errorf("use = %s", got)
		}
		if len(reps) != 3 {
			t.Fatalf("replace 数量 = %d，期望 3", len(reps))
		}
		if r := reps[1]; r.old != "example.com/y" || r.new != "example.com/z" || r.newVersion != "v1.1.0" {
			t.Errorf("replace[1] = %+v", r)
		}
		if r := reps[2]; r.new != "../w" || r.newVersion != "" {
			t.Errorf("replace[2] = %+v", r)
		}
	})
	for _, tc := range []struct{ name, src string }{
		{"未知指令", "go 1.26\n这不是 go.work\n"},
		{"块没有结束", "use (\n\t.\n"},
		{"use 多余参数", "use . ./a\n"},
		{"use 没有路径", "use\n"},
		{"replace 缺箭头", "replace example.com/a ./a\n"},
		{"replace 箭头右侧为空", "replace example.com/a =>\n"},
		{"引号没有结束", "use \"./a\n"},
		{"go 不能用括号块", "go (\n\t1.26\n)\n"},
	} {
		t.Run("拒绝："+tc.name, func(t *testing.T) {
			if uses, reps, err := parseGoWork(tc.src); err == nil {
				t.Fatalf("应当报错，实际解析出 use=%v replace=%v", uses, reps)
			}
		})
	}
}

func TestReadmeSections(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want map[string]int
	}{
		{"基本", "# t\n\n## A\n\n一行\n另一行\n\n## B\n", map[string]int{"A": 2, "B": 0}},
		{"CRLF", "## A\r\n\r\n内容\r\n", map[string]int{"A": 1}},
		{"围栏内的标题不算", "## A\n\n```\n## B\n```\n", map[string]int{"A": 1}},
		{"四个反引号的围栏里嵌三个反引号", "## A\n\n````md\n```\n## B\n```\n## C\n````\n\n## D\n正文\n", map[string]int{"A": 4, "D": 1}},
		{"波浪线围栏", "## A\n~~~\n## B\n~~~\n", map[string]int{"A": 1}},
		{"围栏内较短的反引号不关闭围栏", "## A\n````\n```\n## B\n````\n## C\n", map[string]int{"A": 2, "C": 0}},
		{"只有空代码块的小节仍是空的", "## A\n```\n```\n", map[string]int{"A": 0}},
		{"三级标题算小节内容", "## A\n### 子\n文字\n", map[string]int{"A": 2}},
		{"一级标题结束小节", "## A\n文字\n# 新\n不属于 A\n", map[string]int{"A": 1}},
		{"没有空格的标题不算", "##A\n", map[string]int{}},
		{"行首的行内三反引号不是围栏", "## A\n```go run .``` 说明\n## B\n正文\n", map[string]int{"A": 1, "B": 1}},
		{"波浪线围栏的 info 里可以有反引号", "## A\n~~~ a`b\n## B\n~~~\n", map[string]int{"A": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := readmeSections(tc.src)
			if len(got) != len(tc.want) {
				t.Fatalf("得到 %v，期望 %v", got, tc.want)
			}
			for k, v := range tc.want {
				if g, ok := got[k]; !ok || g != v {
					t.Errorf("小节 %q 内容行数 = %d（存在=%v），期望 %d；全部结果 %v", k, g, ok, v, got)
				}
			}
		})
	}
}

// exportIgnoreCases 同时供解析器单元测试与 git 交叉验证使用：每条都是 .gitattributes 全文与 probes/ 是否被整体排除。
var exportIgnoreCases = []struct {
	name string
	src  string
	want bool
}{
	{"目录写法", "probes/ export-ignore\n", true},
	{"不带斜杠", "probes export-ignore\n", true},
	{"带前导斜杠", "/probes/ export-ignore\n", true},
	{"通配符", "pro* export-ignore\n", true},
	{"问号与字符类", "pr?[a-z]es/ export-ignore\n", true},
	{"星号匹配一切", "* export-ignore\n", true},
	{"夹在其他属性之间", "probes/ text=auto export-ignore eol=lf\n", true},
	{"后面的行再次设置", "probes/ -export-ignore\nprobes/ export-ignore\n", true},
	{"没有任何规则", "* text=auto\n", false},
	{"空文件", "", false},
	{"被后面的行取消", "probes/ export-ignore\nprobes/ -export-ignore\n", false},
	{"被后面的行置为未指定", "probes/ export-ignore\nprobes/ !export-ignore\n", false},
	{"被后面的行置为字符串值", "probes/ export-ignore\nprobes/ export-ignore=false\n", false},
	{"值不是布尔真", "probes/ export-ignore=yes\n", false},
	{"只排除子目录", "probes/p1 export-ignore\n", false},
	{"只排除 probes 下的文件", "probes/*.md export-ignore\n", false},
	{"不相关的后缀", "*.go export-ignore\n", false},
	{"其他目录下的 probes", "foo/probes/ export-ignore\n", false},
	{"以 ! 开头的模式被忽略", "!probes/ export-ignore\n", false},
	{"注释", "# probes/ export-ignore\n", false},
	{"CRLF 换行", "probes/ export-ignore\r\n", true},
	{"CRLF 换行且被取消", "probes/ export-ignore\r\nprobes/ -export-ignore\r\n", false},
	{"字符类取反写成 [^...]（首字符不是 x，匹配）", "[^x]robes/ export-ignore\n", true},
	{"字符类取反写成 [^...]（排除了 p，不匹配）", "[^p]robes/ export-ignore\n", false},
}

func TestExportIgnored(t *testing.T) {
	for _, tc := range exportIgnoreCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := exportIgnored(tc.src, "probes")
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("exportIgnored(%q) = %v，期望 %v", tc.src, got, tc.want)
			}
		})
	}
	// 看不懂的写法是“未知”，必须报错，不能当作“没有”或“有”。
	for _, tc := range []struct{ name, src string }{
		{"含 ** 的模式", "probes/** export-ignore\n"},
		{"带引号的模式", "\"probes/\" export-ignore\n"},
		{"非法 glob", "pro[ export-ignore\n"},
		{"宏定义里出现 export-ignore", "[attr]hide export-ignore\nprobes/ hide\n"},
		{"行尾注释（git 会丢弃整行）", "probes/ export-ignore # 发布时排除\n"},
		{"字符类取反写成 [!...]（wildmatch 与 path.Match 语义相反）", "[!p]robes/ export-ignore\n"},
		{"取消行里的 [!...]", "probes/ export-ignore\n[!x]robes/ -export-ignore\n"},
		{"POSIX 字符类", "[[:alpha:]]robes/ export-ignore\n"},
		{"属性名含非法字符", "probes/ export-ignore@\n"},
	} {
		t.Run("未知："+tc.name, func(t *testing.T) {
			if got, err := exportIgnored(tc.src, "probes"); err == nil {
				t.Fatalf("应当报错，实际返回 %v", got)
			}
		})
	}
}

// TestExportIgnoredMatchesGitArchive 用真实的 git archive 校验解析器：同一份 .gitattributes，
// 解析器说“probes/ 被整体排除”，git 生成的压缩包里就必须没有 probes/ 下的任何条目，反之亦然。
// 解析器与 git 的口径一旦分叉（git 升级、写法差异），这条测试先于发布物出问题。
func TestExportIgnoredMatchesGitArchive(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("没有 git：%v", err) // CI 与本地都要求 Git ≥ 2.31，缺失在 Not run 中披露
	}
	sb := testsandbox.New(t)
	for _, tc := range exportIgnoreCases {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(sb.Root, "repo-"+strings.NewReplacer(" ", "_", "/", "_").Replace(tc.name))
			files := map[string]string{
				".gitattributes":      tc.src,
				"keep.txt":            "保留\n",
				"probes/README.md":    "说明\n",
				"probes/p1/go.mod":    "module example.com/p1\n",
				"probes/p1/README.md": "说明\n",
			}
			for rel, content := range files {
				p := filepath.Join(repo, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			git := func(args ...string) []byte {
				t.Helper()
				var out, errBuf bytes.Buffer
				cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
				cmd.Stdout, cmd.Stderr = &out, &errBuf
				p, err := sb.Start(cmd)
				if err != nil {
					t.Fatal(err)
				}
				if err := p.Wait(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, errBuf.String())
				}
				return out.Bytes()
			}
			git("init", "-q")
			git("-c", "core.autocrlf=false", "add", "-A")
			tree := strings.TrimSpace(string(git("write-tree")))

			inArchive := false
			tr := tar.NewReader(bytes.NewReader(git("archive", "--format=tar", tree)))
			for {
				h, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(h.Name, "probes/") {
					inArchive = true
				}
			}
			got, err := exportIgnored(tc.src, "probes")
			if err != nil {
				t.Fatal(err)
			}
			if got != !inArchive {
				t.Fatalf("解析器认为 probes/ 被整体排除=%v，git archive 实际 probes/ 是否仍在压缩包里=%v\n.gitattributes:\n%s", got, inArchive, tc.src)
			}
		})
	}
}

// 未知不等于没有违规：go.work 无法解析、.gitattributes 写法无法判定、读取失败时 checkRepo 必须报错。
func TestProbesFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
	}{
		{"go.work 无法解析", goWorkCase("这不是 go.work\n")},
		{"子目录里的 go.work 无法解析", map[string]string{"tools/go.work": "use (\n"}},
		{".gitattributes 含无法判定的 ** 模式", gitattributesCase("probes/** export-ignore\n")},
		{"探针的 go.mod 无法解析", map[string]string{"probes/p1/go.mod": "这不是 go.mod\n"}},
		{".gitattributes 的 export-ignore 后带行尾注释", gitattributesCase("* text=auto\nprobes/ export-ignore # 发布时排除\n")},
		{".gitattributes 的字符类取反写成 [!...]", gitattributesCase("* text=auto\n[!p]robes/ export-ignore\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := cleanFiles()
			for k, v := range tc.files {
				files[k] = v
			}
			if vs, err := checkRepo(writeModule(t, files)); err == nil {
				t.Fatalf("应当返回错误，实际违规列表 %v", vs)
			}
		})
	}
	t.Run("探针 go.mod 状态读取失败", func(t *testing.T) {
		old := statFile
		t.Cleanup(func() { statFile = old })
		statFile = func(name string) (os.FileInfo, error) {
			if filepath.Base(filepath.Dir(name)) == "p1" && filepath.Base(name) == "go.mod" {
				return nil, fs.ErrPermission
			}
			return os.Stat(name)
		}
		if _, err := checkRepo(writeModule(t, cleanFiles())); err == nil {
			t.Fatal("探针 go.mod 状态读取失败（非“不存在”）必须返回错误，而不是当作没有 go.mod")
		}
	})
	t.Run("没有 probes 目录与 .gitattributes 时仍按缺少规则报告", func(t *testing.T) {
		files := cleanFiles()
		delete(files, "probes/p1/go.mod")
		delete(files, "probes/p1/p.go")
		delete(files, "probes/p1/README.md")
		delete(files, ".gitattributes")
		vs, err := checkRepo(writeModule(t, files))
		if err != nil {
			t.Fatal(err)
		}
		if got := ruleIDs(vs); len(got) != 1 || got[0] != "R4" || !strings.Contains(vs[0].Msg, ".gitattributes 不存在") {
			t.Fatalf("没有 .gitattributes 应由 R4 报告，实际 %v", vs)
		}
	})
	t.Run("探针目录下以点或下划线开头的目录不被当作探针", func(t *testing.T) {
		files := cleanFiles()
		files["probes/_scratch/notes.txt"] = "草稿\n"
		files["probes/.cache/x"] = "缓存\n"
		vs, err := checkRepo(writeModule(t, files))
		if err != nil {
			t.Fatal(err)
		}
		if len(vs) != 0 {
			t.Fatalf("不应有违规: %v", vs)
		}
	})
}

// TestProbeReadmeTemplate 保证 probes/README.md 里给出的 README 模板自己满足 R5：模板与守卫不会各说各话。
func TestProbeReadmeTemplate(t *testing.T) {
	root := repoRoot(t)
	b, err := os.ReadFile(filepath.Join(root, "probes", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	const open, closing = "````markdown\n", "\n````"
	src := strings.ReplaceAll(string(b), "\r\n", "\n")
	_, rest, ok := strings.Cut(src, open)
	if !ok {
		t.Fatal("probes/README.md 里没有找到用四个反引号包起来的 README 模板")
	}
	tmpl, _, ok := strings.Cut(rest, closing)
	if !ok {
		t.Fatal("probes/README.md 里的 README 模板没有结束")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(tmpl+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vs, err := checkProbeReadme("probes/example", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 0 {
		t.Fatalf("README 模板自身不满足 R5: %v", vs)
	}
}
