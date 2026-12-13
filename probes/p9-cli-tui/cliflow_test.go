package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// fakeKernel 是一个只模拟 CLI 对外可观察行为（输出文本、退出码、--json 文档）的假内核；
// 输出文案取自 kernel/cli 的真实输出。bugs 里的键打开对应的缺陷，用来证明探针的判定真的会失败。
type fakeKernel struct {
	halted  bool
	reason  string
	records []string
	bugs    map[string]bool
}

func newFakeKernel(bugs ...string) *fakeKernel {
	k := &fakeKernel{records: []string{"kernel.start"}, bugs: map[string]bool{}}
	for _, b := range bugs {
		k.bugs[b] = true
	}
	return k
}

func jsonText(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b) + "\n"
}

func (k *fakeKernel) statusDoc() map[string]any {
	h := map[string]any{"halted": k.halted, "since_ns": "0", "reason": "", "by_client": ""}
	if k.halted {
		h["since_ns"], h["reason"], h["by_client"] = "1", k.reason, "cli"
	}
	return map[string]any{"kernel_version": "dev", "api_version": 1, "started_at_ns": "1", "halt": h,
		"plugins": map[string]any{"off": 0, "starting": 0, "active": 0, "paused": 0, "failed": 0, "incompatible": 0}, "task_count": 0}
}

// cli 是 cliFn：解析 --data-dir（值为 "none" 表示没有内核在运行）与 --json。
func (k *fakeKernel) cli(args ...string) cmdResult {
	var rest []string
	dataDir, asJSON := "real", false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--data-dir":
			dataDir = args[i+1]
			i++
		case "--json":
			asJSON = true
		default:
			rest = append(rest, args[i])
		}
	}
	ok := func(s string) cmdResult { return cmdResult{Stdout: s} }
	exit := func(code int, msg string) cmdResult { return cmdResult{Code: code, Stderr: "duohelm: " + msg + "\n"} }
	if len(rest) == 0 {
		return exit(2, "缺少子命令")
	}
	if rest[0] == "--version" {
		return ok("duohelm dev\n")
	}
	for _, a := range rest {
		if strings.HasPrefix(a, "--") && a != "--yes" && a != "--reason" && a != "p9-probe" && a != "--version" {
			if k.bugs["usage-exit-1"] {
				return exit(1, "unknown flag")
			}
			return exit(2, "unknown flag: "+a)
		}
	}
	if dataDir == "none" {
		if k.bugs["not-running-exit-1"] {
			return exit(1, "无法连接内核")
		}
		return exit(3, "内核没有在运行")
	}
	switch strings.Join(rest, " ") {
	case "status":
		if asJSON {
			if k.bugs["bad-json"] {
				return ok("not json\n")
			}
			return ok(jsonText(k.statusDoc()))
		}
		out := "内核版本：dev\nAPI 版本：1\n已运行：1 秒\n"
		if k.halted {
			out += "急停：!!! 已急停 !!!（调度器不会触发任务，用 duohelm resume 解除）\n  原因：" + k.reason + "\n  发起方：cli\n"
		} else {
			out += "急停：未急停\n"
		}
		return ok(out + "插件：共 0\n任务：0\n")
	case "plugin list":
		if asJSON {
			return ok(jsonText(map[string]any{"plugins": []any{}}))
		}
		return ok("没有插件\n")
	case "halt --reason p9-probe":
		if !k.bugs["halt-noop"] {
			k.halted, k.reason = true, "p9-probe"
			k.records = append(k.records, "kernel.halt")
		}
		return ok("急停：!!! 已急停 !!!（调度器不会触发任务，用 duohelm resume 解除）\n")
	case "resume":
		if !k.bugs["resume-no-yes-succeeds"] {
			return exit(2, "解除急停需要确认：标准输入不是终端，请加 --yes 显式确认")
		}
		fallthrough
	case "resume --yes":
		k.halted = false
		if !k.bugs["no-resume-audit"] {
			k.records = append(k.records, "kernel.resume")
		}
		return ok("急停：已解除（调度器恢复触发任务）\n")
	case "audit verify":
		if asJSON {
			return ok(jsonText(map[string]any{"valid": !k.bugs["audit-invalid"], "record_count": fmt.Sprint(len(k.records)), "tail_seq": fmt.Sprint(len(k.records))}))
		}
		if k.bugs["audit-invalid"] {
			return cmdResult{Code: 1, Stdout: "审计链校验：失败\n"}
		}
		return ok("审计链校验：通过\n记录数：3\n")
	case "audit tail":
		var recs []any
		for i, a := range k.records {
			recs = append(recs, map[string]any{"seq": fmt.Sprint(i + 1), "action": a})
		}
		return ok(jsonText(map[string]any{"records": recs}))
	}
	return exit(2, "未知命令 "+strings.Join(rest, " "))
}

// runFlow 对一个假内核跑完 CLI 全流程。cNone 的数据目录固定为 "none"。
func runFlow(k *fakeKernel) (*report, *cliOutcome) {
	rep := &report{}
	withDir := func(dir string) cliFn {
		return func(args ...string) cmdResult { return k.cli(append(slices.Clone(args), "--data-dir", dir)...) }
	}
	out := runCLIFlow(k.cli, withDir("real"), withDir("none"), rep)
	return rep, out
}

func byID(rep *report, id string) (result, bool) {
	for _, r := range rep.results {
		if r.ID == id {
			return r, true
		}
	}
	return result{}, false
}

func TestCLIFlowAllPass(t *testing.T) {
	rep, out := runFlow(newFakeKernel())
	for _, r := range rep.results {
		if r.Status != pass {
			t.Errorf("%s %s：%s %s", r.Status, r.ID, r.Title, r.Detail)
		}
	}
	if len(rep.results) != 16 {
		t.Errorf("检查项数量变了：%d（新增或删除检查时同步更新本断言与 README）", len(rep.results))
	}
	if len(out.statusMs) != statusRepeats {
		t.Errorf("耗时样本 %d 个，期望 %d", len(out.statusMs), statusRepeats)
	}
	// 每个 jq 过滤式都有对应的输出，且输出是合法 JSON（jq 校验的输入）。
	for name := range jqFilters {
		if _, err := parseJSONDoc(out.jsonOut[name]); err != nil {
			t.Errorf("%s 的 --json 输出不是 JSON 对象：%v", name, err)
		}
	}
}

// TestCLIFlowDetectsDefects：每个缺陷都必须让对应的检查 FAIL（手破复现：探针的判定不是空壳）。
func TestCLIFlowDetectsDefects(t *testing.T) {
	cases := []struct{ bug, id string }{
		{"resume-no-yes-succeeds", "cli.resume-refused"},
		{"halt-noop", "cli.status-halted"},
		{"bad-json", "cli.status-json"},
		{"not-running-exit-1", "cli.exit-3"},
		{"usage-exit-1", "cli.exit-2"},
		{"audit-invalid", "cli.audit-verify"},
		{"no-resume-audit", "cli.audit-tail-json"},
	}
	for _, c := range cases {
		rep, _ := runFlow(newFakeKernel(c.bug))
		r, ok := byID(rep, c.id)
		if !ok || r.Status != fail {
			t.Errorf("缺陷 %s：%s 应为 FAIL，实际 %v", c.bug, c.id, r)
		}
	}
}

func TestCLIFlowCommandFailureIsFail(t *testing.T) {
	// 调用本身失败（Err 非 nil，例如超时）不得被当作输出为空的通过。
	broken := func(args ...string) cmdResult { return cmdResult{Code: -1, Err: fmt.Errorf("超时")} }
	rep := &report{}
	runCLIFlow(broken, broken, broken, rep)
	for _, r := range rep.results {
		if r.Status == pass {
			t.Errorf("%s 在全部调用失败时不应通过", r.ID)
		}
	}
}

func TestParseJSONDoc(t *testing.T) {
	if _, err := parseJSONDoc(`{"a":{"b":true}}`); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "null", "[]", `{"a":1} {"b":2}`, `{"a":1}x`, "not json"} {
		if _, err := parseJSONDoc(bad); err == nil {
			t.Errorf("parseJSONDoc(%q) 应当失败", bad)
		}
	}
	d, _ := parseJSONDoc(`{"halt":{"halted":"yes"}}`)
	if _, err := d.boolAt("halt", "halted"); err == nil {
		t.Error("字符串不是布尔值，必须报错")
	}
	if _, err := d.boolAt("halt", "missing"); err == nil {
		t.Error("缺字段必须报错，不能当作 false")
	}
}
