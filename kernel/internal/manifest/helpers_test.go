package manifest

import (
	"strings"
	"testing"
)

// validTOML 是 Issue 中 sim-echo 的完整合法清单，所有用例都在它的基础上做单点改动，
// 这样每个失败用例只违反一条规则，失败原因可归因。
const validTOML = `
[plugin]
id = "cn.duohelm.sim.echo"
name = "模拟回声插件"
version = "0.1.0"
kind = "infrastructure"
tier = 2
contracts = [
  "duohelm.plugin.v1 ^1.0",
  "duohelm.echo.v1 ^1.0",
]
runtime = "python"
entrypoint = "duohelm_sim_echo"
requires-python = ">=3.11"

[platform]
native = ["windows", "macos", "linux"]
gateway = false

[permissions]
network = []
secrets = []
config = []

[timeouts]
handshake_ms = 5000
health_ms = 2000
shutdown_ms = 5000
`

// contractsBlock 是 validTOML 中 contracts 数组的原文，供用例整体替换。
const contractsBlock = "contracts = [\n  \"duohelm.plugin.v1 ^1.0\",\n  \"duohelm.echo.v1 ^1.0\",\n]\n"

// mutate 把 validTOML 中的 old 替换为 new；old 不存在说明用例与基线脱节，直接让测试失败，避免空改动的假通过。
func mutate(t *testing.T, old, new string) string {
	t.Helper()
	if !strings.Contains(validTOML, old) {
		t.Fatalf("基线清单中找不到 %q", old)
	}
	return strings.Replace(validTOML, old, new, 1)
}

// mustParse 解析必须成功的清单。
func mustParse(t *testing.T, src string) *Manifest {
	t.Helper()
	m, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("期望解析成功，实际错误：%v\n清单：\n%s", err, src)
	}
	if m == nil {
		t.Fatal("解析成功但返回了 nil 清单")
	}
	return m
}

// mustReject 要求解析失败、返回 nil 清单，且错误文案包含 want（want 为空时只要求失败）。
func mustReject(t *testing.T, src, want string) {
	t.Helper()
	m, err := Parse([]byte(src))
	if err == nil {
		t.Fatalf("期望解析失败（%q），却成功了；清单（截断）：\n%.2000s", want, src)
	}
	if m != nil {
		t.Errorf("解析失败时必须返回 nil 清单（fail-closed），实际 %+v", m)
	}
	if want != "" && !strings.Contains(err.Error(), want) {
		t.Errorf("错误文案应包含 %q，实际：%v", want, err)
	}
}
