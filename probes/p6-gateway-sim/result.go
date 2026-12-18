package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// 判定状态。INFO 只记录实测数值，不参与通过与否。
const (
	statusPass = "PASS"
	statusFail = "FAIL"
	statusInfo = "INFO"
)

// 七个场景的编号与标题（与 Issue #85 的 G4a 规格一一对应）。
var scenarioTitles = map[int]string{
	1: "一次性配对成功，重用同一配对码被拒",
	2: "篡改证书 / 错误指纹的客户端与服务端被 mTLS 拒绝",
	3: "经网关调用 sim-echo（一元 + 双向流）并记录往返时延（含模拟延迟）",
	4: "模拟网络彻底断开：双端 Fail-Closed / 失联保护，积压请求被拒",
	5: "恢复网络：自动 mTLS 重连、状态同步与急停下发后恢复转发",
	6: "网关本地 disable-execution / 频次限额与内核 halt 阻断转发",
	7: "结束时无残留进程（duohelm、duohelm-gateway、sim-echo）",
}

// result 是一条判定。ID 形如 "4.2"，同一场景下按 ID 排序展示。
type result struct {
	Scenario int
	ID       string
	Name     string
	Status   string
	Detail   string
}

// report 收集全部判定，并发安全。
type report struct {
	mu      sync.Mutex
	results []result
}

func (r *report) add(sc int, id, name, status, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = append(r.results, result{Scenario: sc, ID: id, Name: name, Status: status, Detail: detail})
}

func (r *report) pass(sc int, id, name, detail string) { r.add(sc, id, name, statusPass, detail) }
func (r *report) fail(sc int, id, name, detail string) { r.add(sc, id, name, statusFail, detail) }
func (r *report) info(sc int, id, name, detail string) { r.add(sc, id, name, statusInfo, detail) }

// check 按 ok 记录 PASS 或 FAIL；ok 为 false 时 detail 说明实际观察到了什么。
func (r *report) check(sc int, id, name string, ok bool, detail string) bool {
	if ok {
		r.pass(sc, id, name, detail)
	} else {
		r.fail(sc, id, name, detail)
	}
	return ok
}

func (r *report) snapshot() []result {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]result(nil), r.results...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Scenario != out[j].Scenario {
			return out[i].Scenario < out[j].Scenario
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// verdict 判定整体是否通过：每个必需场景都至少有一条 PASS 且没有任何 FAIL。
// 没有任何判定的场景（被提前中止、从未执行）不是“通过”，而是失败——“什么都没测到”一律 fail-closed。
func (r *report) verdict(required []int) (bool, []string) {
	pass := map[int]int{}
	fail := map[int]int{}
	for _, res := range r.snapshot() {
		switch res.Status {
		case statusPass:
			pass[res.Scenario]++
		case statusFail:
			fail[res.Scenario]++
		}
	}
	var problems []string
	for _, sc := range required {
		switch {
		case fail[sc] > 0:
			problems = append(problems, fmt.Sprintf("场景 %d 有 %d 项 FAIL", sc, fail[sc]))
		case pass[sc] == 0:
			problems = append(problems, fmt.Sprintf("场景 %d 没有任何 PASS 判定（未执行或没有测到）", sc))
		}
	}
	// 必需场景之外的 FAIL 同样使整体失败。
	req := map[int]bool{}
	for _, sc := range required {
		req[sc] = true
	}
	for sc, n := range fail {
		if !req[sc] && n > 0 {
			problems = append(problems, fmt.Sprintf("场景 %d 有 %d 项 FAIL", sc, n))
		}
	}
	sort.Strings(problems)
	return len(problems) == 0, problems
}

// markdown 返回按场景分组的 PASS/FAIL 表格（Markdown，也适合直接打印在终端）。
func (r *report) markdown(required []int) string {
	var b strings.Builder
	b.WriteString("| 场景 | 判定 | 结果 | 说明 |\n|---|---|---|---|\n")
	for _, res := range r.snapshot() {
		fmt.Fprintf(&b, "| %d | %s %s | %s | %s |\n", res.Scenario, res.ID, cell(res.Name), res.Status, cell(res.Detail))
	}
	ok, problems := r.verdict(required)
	b.WriteString("\n")
	for _, sc := range required {
		fmt.Fprintf(&b, "- 场景 %d：%s\n", sc, scenarioTitles[sc])
	}
	if ok {
		b.WriteString("\n**总判定：PASS**\n")
	} else {
		fmt.Fprintf(&b, "\n**总判定：FAIL**（%s）\n", strings.Join(problems, "；"))
	}
	return b.String()
}

// cell 让文本能安全放进 Markdown 表格单元格。
func cell(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "|", `\|`)
}
