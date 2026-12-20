package main

import (
	"strings"
	"testing"
)

// venv.bytecode 是必需项（Issue #151 U0）：supervisor 与网关 host 已统一设置 PYTHONDONTWRITEBYTECODE=1，
// 插件运行后安装目录里出现任何新增或变化的 __pycache__ 都是 FAIL，不能再降级成 WARN。
func TestCheckBytecodeIsRequired(t *testing.T) {
	t.Run("写了字节码缓存是 FAIL 而不是 WARN", func(t *testing.T) {
		rep := &report{}
		p := &probe{rep: rep}
		p.checkBytecode([]snapDiff{{Kind: "新增", Path: "plugins/sim-echo/duohelm_sim_echo/__pycache__/x.cpython-312.pyc"}}, "目录已设为只读，")
		if got := rep.status("venv.bytecode"); got != fail {
			t.Fatalf("venv.bytecode = %q，期望 FAIL", got)
		}
		if f := rep.failed(); len(f) != 1 || !strings.Contains(f[0].Detail, "PYTHONDONTWRITEBYTECODE") || !strings.Contains(f[0].Detail, "__pycache__") {
			t.Errorf("FAIL 详情应点名 PYTHONDONTWRITEBYTECODE 与写入的路径：%+v", f)
		}
	})
	t.Run("没有字节码缓存是 PASS", func(t *testing.T) {
		rep := &report{}
		p := &probe{rep: rep}
		p.checkBytecode(nil, "目录已设为只读，")
		if got := rep.status("venv.bytecode"); got != pass {
			t.Fatalf("venv.bytecode = %q，期望 PASS", got)
		}
		if len(rep.failed()) != 0 {
			t.Errorf("不应有 FAIL：%+v", rep.failed())
		}
	})
}
