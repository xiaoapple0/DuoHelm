package manifest

import (
	"strings"
	"testing"
)

// pluginIDCases 是 ValidatePluginID 的正反例；同一份用例也用来核对 Manifest.Validate 与它的口径一致。
var pluginIDCases = []struct {
	name string
	id   string
	ok   bool
}{
	{"典型反向域名", "cn.duohelm.sim.echo", true},
	{"两段", "a.b", true},
	{"数字与连字符", "a1.b-c", true},
	{"首段含数字开头", "1a.b", true},
	{"后续段以连字符开头", "a.-b", true},
	{"不设长度上限", "a." + strings.Repeat("b", 1000), true},

	{"空串", "", false},
	{"单段", "singlelabel", false},
	{"大写首段", "Cn.duohelm", false},
	{"大写后续段", "a.B", false},
	{"全大写", "CN.DUOHELM.SIM.ECHO", false},
	{"以点开头", ".a.b", false},
	{"以点结尾", "a.b.", false},
	{"连续点", "a..b", false},
	{"首段含连字符", "a-b.c", false},
	{"含下划线", "a_b.c", false},
	{"含空格", "a b.c", false},
	{"含空白前缀", " a.b", false},
	{"含空白后缀", "a.b ", false},
	{"末尾换行", "cn.duohelm.sim.echo\n", false},
	{"开头换行", "\ncn.duohelm", false},
	{"中间换行", "a.b\nc.d", false},
	{"末尾回车", "a.b\r", false},
	{"NUL 字节", "a.b\x00", false},
	{"非 ASCII", "中文.域名", false},
	{"全角点", "a。b", false},
}

func TestValidatePluginID(t *testing.T) {
	for _, c := range pluginIDCases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidatePluginID(c.id)
			if c.ok && err != nil {
				t.Errorf("ValidatePluginID(%q) 期望通过，实际：%v", c.id, err)
			}
			if !c.ok && err == nil {
				t.Errorf("ValidatePluginID(%q) 期望拒绝，却通过了", c.id)
			}
		})
	}
}

// identifierCases 是 ValidateIdentifier 的正反例。
var identifierCases = []struct {
	name string
	s    string
	ok   bool
}{
	{"大写", "TOKEN", true},
	{"含点连字符下划线", "a.b-c_d", true},
	{"下划线开头", "_x", true},
	{"数字开头", "9a", true},
	{"单字符", "a", true},
	{"恰好 128 字节", strings.Repeat("a", 128), true},

	{"空串", "", false},
	{"129 字节超长", strings.Repeat("a", 129), false},
	{"远超长度上限", strings.Repeat("a", 100000), false},
	{"含空格", "a b", false},
	{"含换行", "a\nb", false},
	{"末尾换行", "TOKEN\n", false},
	{"末尾回车", "TOKEN\r", false},
	{"以点开头", ".a", false},
	{"以连字符开头", "-a", false},
	{"斜杠", "a/b", false},
	{"反斜杠", `a\b`, false},
	{"通配", "*", false},
	{"NUL 字节", "a\x00", false},
	{"非 ASCII", "密钥", false},
}

func TestValidateIdentifier(t *testing.T) {
	for _, c := range identifierCases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateIdentifier(c.s)
			if c.ok && err != nil {
				t.Errorf("ValidateIdentifier(%.40q) 期望通过，实际：%v", c.s, err)
			}
			if !c.ok && err == nil {
				t.Errorf("ValidateIdentifier(%.40q) 期望拒绝，却通过了", c.s)
			}
		})
	}
}

// 清单校验必须与导出函数口径完全一致：正则只有一份，Validate / checkIdentifiers 不得保留自己的判定。
func TestManifestValidateAgreesWithExportedValidators(t *testing.T) {
	base := mustParse(t, validTOML)

	t.Run("plugin.id", func(t *testing.T) {
		for _, c := range pluginIDCases {
			m := *base
			m.Plugin.ID = c.id
			err := m.Validate()
			if got := err == nil; got != c.ok {
				t.Errorf("plugin.id=%.40q：Manifest.Validate 通过=%v，与 ValidatePluginID 的期望 %v 不一致（%v）", c.id, got, c.ok, err)
			}
			if err != nil && !strings.Contains(err.Error(), "plugin.id") {
				t.Errorf("plugin.id=%.40q：错误文案应指明字段 plugin.id：%v", c.id, err)
			}
		}
	})

	for _, field := range []string{"secrets", "config"} {
		t.Run("permissions."+field, func(t *testing.T) {
			for _, c := range identifierCases {
				m := *base
				switch field {
				case "secrets":
					m.Permissions.Secrets = []string{c.s}
				case "config":
					m.Permissions.Config = []string{c.s}
				}
				err := m.Validate()
				if got := err == nil; got != c.ok {
					t.Errorf("permissions.%s=%.40q：Manifest.Validate 通过=%v，与 ValidateIdentifier 的期望 %v 不一致（%v）", field, c.s, got, c.ok, err)
				}
				if err != nil && !strings.Contains(err.Error(), "permissions."+field) {
					t.Errorf("permissions.%s=%.40q：错误文案应指明字段：%v", field, c.s, err)
				}
			}
		})
	}
}

// 重复项检测留在 checkIdentifiers（单项函数不知道上下文），复用函数后不能丢。
func TestCheckIdentifiersKeepsDuplicateDetection(t *testing.T) {
	if errs := checkIdentifiers([]string{"A", "B"}); len(errs) != 0 {
		t.Errorf("不重复的合法标识符不应报错：%v", errs)
	}
	errs := checkIdentifiers([]string{"A", "A", ""})
	if len(errs) != 2 {
		t.Fatalf("期望 2 条错误（重复项与空串），实际 %d：%v", len(errs), errs)
	}
	if !strings.Contains(errs[0].Error(), "重复项") {
		t.Errorf("第一条应是重复项：%v", errs[0])
	}
}
