package pluginipc

import (
	"slices"
	"strings"
	"testing"
)

func TestInterpreterEnvSetsFixedValues(t *testing.T) {
	got := InterpreterEnv([]string{"PATH=/bin", "FOO=bar"})
	for _, want := range []string{"PATH=/bin", "FOO=bar", "PYTHONUNBUFFERED=1", "PYTHONUTF8=1", "PYTHONDONTWRITEBYTECODE=1"} {
		if !slices.Contains(got, want) {
			t.Errorf("环境缺少 %q: %v", want, got)
		}
	}
}

// 宿主环境里已有的同名变量（含大小写不同的写法）必须被剔除而不是与固定值并存：
// 重复项取哪一个是歧义的，PYTHONDONTWRITEBYTECODE=0 绝不能让禁写字节码失效。
func TestInterpreterEnvOverridesInheritedValues(t *testing.T) {
	base := []string{"PYTHONDONTWRITEBYTECODE=0", "pythondontwritebytecode=", "PythonUnbuffered=0", "PYTHONUTF8=0", "KEEP=1"}
	got := InterpreterEnv(base)
	for _, name := range []string{EnvPythonUnbuffered, EnvPythonUTF8, EnvPythonDontWriteBytecode} {
		n := 0
		for _, kv := range got {
			if k, _, _ := strings.Cut(kv, "="); strings.EqualFold(k, name) {
				n++
				if kv != name+"=1" {
					t.Errorf("%s 应为固定值 1，实际 %q", name, kv)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s 应恰出现一次，实际 %d 次: %v", name, n, got)
		}
	}
	if !slices.Contains(got, "KEEP=1") {
		t.Errorf("无关变量应保留: %v", got)
	}
}

func TestInterpreterEnvDoesNotMutateBase(t *testing.T) {
	base := []string{"PYTHONDONTWRITEBYTECODE=0", "A=1"}
	_ = InterpreterEnv(base)
	if base[0] != "PYTHONDONTWRITEBYTECODE=0" || base[1] != "A=1" || len(base) != 2 {
		t.Errorf("base 被修改: %v", base)
	}
}
