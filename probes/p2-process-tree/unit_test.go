package main

import (
	"bytes"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDiffSets(t *testing.T) {
	missing, unexpected := diffSets([]string{"a", "b"}, []string{"b", "c", "d"})
	if !reflect.DeepEqual(missing, []string{"a"}) || !reflect.DeepEqual(unexpected, []string{"c", "d"}) {
		t.Fatalf("missing=%v unexpected=%v", missing, unexpected)
	}
	if m, u := diffSets(nil, nil); len(m)+len(u) != 0 {
		t.Fatalf("空集合应无差异：%v %v", m, u)
	}
}

func TestEvalChecks(t *testing.T) {
	dir := t.TempDir()
	appendLine(dir, "f.log", "disarmed")
	cases := []struct {
		name    string
		checks  []check
		wantBad int
	}{
		{"包含-满足", []check{{file: "f.log", contains: "disarmed"}}, 0},
		{"包含-不满足", []check{{file: "f.log", contains: "fire"}}, 1},
		{"不得包含-满足", []check{{file: "f.log", contains: "fire", absent: true}}, 0},
		{"不得包含-违反", []check{{file: "f.log", contains: "disarmed", absent: true}}, 1},
		// 读不到文件是“未知”：要求包含的断言必须失败，不能当成通过。
		{"文件缺失-要求包含", []check{{file: "nope.log", contains: "x"}}, 1},
	}
	for _, c := range cases {
		if got := evalChecks(dir, c.checks); len(got) != c.wantBad {
			t.Errorf("%s：未满足 %d 条，期望 %d：%v", c.name, len(got), c.wantBad, got)
		}
	}
}

func TestParseScenarioList(t *testing.T) {
	got, err := parseScenarioList("1, 3,6")
	if err != nil || !got[1] || !got[3] || !got[6] || len(got) != 3 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	for _, bad := range []string{"", "0", "7", "1,1", "a", "1,,2", "-1"} {
		if _, err := parseScenarioList(bad); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
}

func TestExitCode(t *testing.T) {
	r := func(sc int, v string) caseResult { return caseResult{tc: testCase{scenario: sc}, verdict: v} }
	cases := []struct {
		name    string
		results []caseResult
		require map[int]bool
		want    int
	}{
		{"全部通过", []caseResult{r(1, "PASS"), r(2, "INFO")}, nil, 0},
		{"有失败", []caseResult{r(1, "PASS"), r(2, "FAIL")}, nil, 1},
		{"必需场景有通过", []caseResult{r(1, "PASS")}, map[int]bool{1: true}, 0},
		// 必需场景只有 INFO（没有真正通过的判定）或根本没跑，都不能算成功。
		{"必需场景只有INFO", []caseResult{r(5, "INFO")}, map[int]bool{5: true}, 1},
		{"必需场景没跑", []caseResult{r(1, "PASS")}, map[int]bool{5: true}, 1},
	}
	for _, c := range cases {
		if got := exitCode(c.results, c.require); got != c.want {
			t.Errorf("%s：exitCode=%d，期望 %d", c.name, got, c.want)
		}
	}
}

func TestRunRejectsBadArgs(t *testing.T) {
	for _, args := range [][]string{
		{"-scenarios", "9"},
		{"-scenarios", "1,2", "-require", "3"}, // 必需场景不在运行列表里
		{"-require", "x"},
		{"-nosuchflag"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 {
			t.Errorf("run(%v) = %d，期望 2；stderr=%q", args, code, errb.String())
		}
	}
}

func TestMarkdownReport(t *testing.T) {
	res := []caseResult{{
		tc:       testCase{id: "S1-x/job", scenario: 1, mech: "job", title: "标题"},
		verdict:  "FAIL",
		alive:    []string{"plugin"},
		failures: []string{"2 秒后仍有预期之外的残留进程：plugin"},
	}}
	md := markdown("env", res, []string{"场景 6：不可用"})
	for _, want := range []string{"S1-x/job", "| FAIL |", "❌ 2 秒后仍有预期之外的残留进程：plugin", "未运行：场景 6：不可用"} {
		if !strings.Contains(md, want) {
			t.Errorf("报告缺少 %q：\n%s", want, md)
		}
	}
}

func TestHasExtra(t *testing.T) {
	if !hasExtra("a,b", "b") || hasExtra("ab", "b") || hasExtra("", "b") {
		t.Fatal("hasExtra 必须按完整逗号分隔项匹配")
	}
}

// 用例矩阵本身的结构守卫：防止以后改动悄悄删掉场景或“对照”用例，让探针退化成只会报绿的空壳。
func TestCaseMatrixShape(t *testing.T) {
	for _, goos := range []string{"windows", "linux", "darwin"} {
		cs := buildCases(goos)
		ids := map[string]bool{}
		scenarios := map[int]bool{}
		controlResidue := map[int]bool{} // 场景 → 是否存在“无机制必须看到残留”的对照用例
		for _, c := range cs {
			if ids[c.id] {
				t.Errorf("%s：用例 ID 重复 %q", goos, c.id)
			}
			ids[c.id] = true
			scenarios[c.scenario] = true
			if c.mech == mechNone && len(c.wantAlive) > 0 && !c.info {
				controlResidue[c.scenario] = true
			}
			if !c.info && len(c.wantAlive) == 0 && len(c.checks) == 0 && c.mech == mechNone {
				t.Errorf("%s：%s 无机制却期望零残留且无断言，必然是误配", goos, c.id)
			}
		}
		want := []int{1, 2, 3, 4}
		if goos == "windows" {
			want = []int{1, 2, 3, 4, 6}
		}
		for _, n := range want {
			if !scenarios[n] {
				t.Errorf("%s：缺少场景 %d 的用例", goos, n)
			}
		}
		for _, n := range []int{2, 3} {
			if !controlResidue[n] {
				t.Errorf("%s：场景 %d 缺少“无机制必须看到残留”的对照用例", goos, n)
			}
		}
		// 选型机制在场景 1–3 里都必须有“零残留”的正向用例。
		rec := recommended(goos)
		for _, n := range []int{1, 2, 3} {
			found := false
			for _, c := range cs {
				if c.scenario == n && c.mech == rec && !c.info && len(c.wantAlive) == 0 {
					found = true
				}
			}
			if !found {
				t.Errorf("%s：场景 %d 缺少选型机制 %s 的零残留用例", goos, n, rec)
			}
		}
	}
}

// 验收要求：方案 A 必须有“正常停用后 watchdog 静默退出、不向原 pgid 发信号”的用例。
func TestWatchdogDisarmCaseDeclared(t *testing.T) {
	for _, c := range buildCases("linux") {
		if c.id != "S1-graceful/watchdog" {
			continue
		}
		var quiet, disarmed bool
		for _, ck := range c.checks {
			if ck.file == "watchdog.log" && ck.contains == "fire" && ck.absent {
				quiet = true
			}
			if ck.file == "watchdog.log" && ck.contains == "disarmed" && !ck.absent {
				disarmed = true
			}
		}
		if !quiet || !disarmed {
			t.Fatalf("S1-graceful/watchdog 必须断言 watchdog.log 含 disarmed 且不含 fire：%+v", c.checks)
		}
		return
	}
	t.Fatal("缺少 S1-graceful/watchdog 用例")
}

func TestValidPID(t *testing.T) {
	for _, bad := range []int{0, 1, -1, -2, -4242} {
		if validPID(bad) {
			t.Errorf("pid=%d 不应被视为有效", bad)
		}
	}
	for _, ok := range []int{2, 4242} {
		if !validPID(ok) {
			t.Errorf("pid=%d 应当有效", ok)
		}
	}
}

func TestPluginRefRequiresRegistration(t *testing.T) {
	if _, err := pluginRef(map[string]procRef{}); err == nil {
		t.Fatal("plugin 未登记时必须报错，而不是返回零值引用")
	}
	if _, err := pluginRef(map[string]procRef{"plugin": {pid: 0}}); err == nil {
		t.Fatal("plugin 的 pid 无效时必须报错")
	}
	if _, err := pluginRef(map[string]procRef{"plugin": {pid: 4242}}); err != nil {
		t.Fatalf("有效登记不应报错：%v", err)
	}
}

// reapRegistered 必须在 refs 为空（kernel 没能就绪、harness 提前返回）时，仍按目录里已写出的 .pid 文件清理进程。
func TestReapRegisteredFindsUnregisteredProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("会拉起真实进程")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c := exec.Command(self)
	c.Env = roleEnv("sleeper", dir, envName+"=orphan")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = c.Wait(); close(exited) }()
	defer func() { _ = c.Process.Kill(); <-exited }()
	if err := waitPIDs(dir, []string{"orphan"}, 10*time.Second); err != nil {
		t.Fatal(err)
	}

	left := reapRegistered(dir, map[string]procRef{})
	if len(left) != 0 {
		t.Fatalf("清理后仍存活：%v", left)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("已写出 .pid 的进程没有被清理")
	}
}

// Windows 的环境变量名大小写不敏感：宿主里残留的小写 p2_* 也必须被滤掉，否则会与探针自己的 P2_* 冲突。
func TestRoleEnvDropsP2VarsCaseInsensitively(t *testing.T) {
	t.Setenv("p2_stale", "1")
	t.Setenv("P2_STALE_UPPER", "1")
	for _, e := range roleEnv("kernel", t.TempDir()) {
		if strings.HasPrefix(strings.ToUpper(e), "P2_STALE") {
			t.Errorf("宿主残留的 P2_* 变量不应传给子进程：%q", e)
		}
	}
}
