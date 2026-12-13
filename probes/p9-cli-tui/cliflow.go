package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// jsonDoc 是 --json 输出解析后的文档；用 any 而不是结构体，避免探针与契约字段耦合，只按路径取值。
type jsonDoc map[string]any

// parseJSONDoc 严格解析一个 JSON 对象文档：不是对象、有尾随内容都算失败。
func parseJSONDoc(s string) (jsonDoc, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	var d jsonDoc
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("不是 JSON 对象: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("JSON 文档后有多余内容")
	}
	if d == nil {
		return nil, fmt.Errorf("JSON 不是对象")
	}
	return d, nil
}

// path 沿着对象键取值；中途缺失或类型不符返回 nil, false。
func (d jsonDoc) path(keys ...string) (any, bool) {
	var cur any = map[string]any(d)
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func (d jsonDoc) boolAt(keys ...string) (bool, error) {
	v, ok := d.path(keys...)
	if !ok {
		return false, fmt.Errorf("缺少字段 %s", strings.Join(keys, "."))
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("字段 %s 不是布尔值: %v", strings.Join(keys, "."), v)
	}
	return b, nil
}

func (d jsonDoc) stringAt(keys ...string) (string, error) {
	v, ok := d.path(keys...)
	if !ok {
		return "", fmt.Errorf("缺少字段 %s", strings.Join(keys, "."))
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("字段 %s 不是字符串: %v", strings.Join(keys, "."), v)
	}
	return s, nil
}

// actions 取 audit tail --json 里全部记录的 action。
func (d jsonDoc) actions() ([]string, error) {
	v, ok := d.path("records")
	if !ok {
		return nil, fmt.Errorf("缺少字段 records")
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("records 不是数组")
	}
	var out []string
	for _, e := range arr {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("records 里有非对象元素")
		}
		a, ok := m["action"].(string)
		if !ok {
			return nil, fmt.Errorf("records 元素缺少字符串字段 action")
		}
		out = append(out, a)
	}
	return out, nil
}

// 保存下来交给 jq 校验的 --json 输出的名字。
const (
	jsonStatusIdle   = "status-idle"
	jsonStatusHalted = "status-halted"
	jsonPlugins      = "plugin-list"
	jsonAuditVerify  = "audit-verify"
	jsonAuditTail    = "audit-tail"
)

// jqFilters 是每份 --json 输出必须满足的 jq 过滤式（`jq -e` 在结果为 false / null 时退出码非 0）。
var jqFilters = map[string]string{
	jsonStatusIdle:   `.halt.halted == false and (.kernel_version | length > 0) and (.plugins.active == 0)`,
	jsonStatusHalted: `.halt.halted == true and .halt.by_client == "cli" and .halt.reason == "p9-probe"`,
	jsonPlugins:      `.plugins == []`,
	jsonAuditVerify:  `.valid == true and (.record_count | tonumber) > 0`,
	jsonAuditTail:    `[.records[].action] | any(. == "kernel.halt") and any(. == "kernel.resume")`,
}

// cliOutcome 是 CLI 全流程的附带产物。
type cliOutcome struct {
	jsonOut  map[string]string // 名字 → 原始 --json 输出（交给 jq）
	statusMs []time.Duration   // 重复调用 status 的耗时
}

// statusRepeats 是测量 CLI 单次命令耗时时重复 status 的次数。
const statusRepeats = 5

// runCLIFlow 对一个已经在运行的内核依次执行 Issue 规定的 CLI 全流程，并逐条判定：
// status → plugin list → halt → status（确认急停）→ resume 无 --yes（必须拒绝）→ resume --yes → audit verify → --json 可解析 → 退出码约定。
// raw 不带 --data-dir（用于 --version 与用法错误）；c 带真实数据目录；cNone 指向一个没有内核在运行的空数据目录。
func runCLIFlow(raw, c, cNone cliFn, rep *report) *cliOutcome {
	out := &cliOutcome{jsonOut: map[string]string{}}
	const p = "cli."

	// v：--version 与用法错误不需要内核。
	rep.verdict(p+"version", "duohelm --version", judge(raw("--version"), 0, func(r cmdResult) error {
		if !strings.HasPrefix(r.Stdout, "duohelm ") {
			return fmt.Errorf("输出应以 \"duohelm \" 开头")
		}
		return nil
	}))

	// status（人类输出）
	rep.verdict(p+"status", "status：版本 / 未急停 / 插件 0 / 任务", judge(c("status"), 0, func(r cmdResult) error {
		return mustContain(r.Stdout, "内核版本：", "急停：未急停", "插件：共 0", "任务：")
	}))

	// plugin list（空插件目录）
	rep.verdict(p+"plugin-list", "plugin list：空插件目录输出“没有插件”", judge(c("plugin", "list"), 0, func(r cmdResult) error {
		return mustContain(r.Stdout, "没有插件")
	}))

	// status --json（急停前）
	statusIdle := c("status", "--json")
	out.jsonOut[jsonStatusIdle] = statusIdle.Stdout
	rep.verdict(p+"status-json", "status --json：可解析，halt.halted=false", jsonJudge(statusIdle, func(d jsonDoc) error {
		if h, err := d.boolAt("halt", "halted"); err != nil || h {
			return fmt.Errorf("halt.halted 应为 false: %v %v", h, err)
		}
		if v, err := d.stringAt("kernel_version"); err != nil || v == "" {
			return fmt.Errorf("kernel_version 应为非空字符串: %q %v", v, err)
		}
		return nil
	}))
	pl := c("plugin", "list", "--json")
	out.jsonOut[jsonPlugins] = pl.Stdout
	rep.verdict(p+"plugin-list-json", "plugin list --json：可解析，plugins 为空数组", jsonJudge(pl, func(d jsonDoc) error {
		v, ok := d.path("plugins")
		if arr, isArr := v.([]any); !ok || !isArr || len(arr) != 0 {
			return fmt.Errorf("plugins 应为空数组: %v", v)
		}
		return nil
	}))

	// halt
	rep.verdict(p+"halt", "halt --reason：退出码 0 且输出“已急停”", judge(c("halt", "--reason", "p9-probe"), 0, func(r cmdResult) error {
		return mustContain(r.Stdout, "已急停")
	}))
	// status：确认急停（人类输出与 --json 两路）
	rep.verdict(p+"status-halted", "halt 后 status：显示已急停", judge(c("status"), 0, func(r cmdResult) error {
		return mustContain(r.Stdout, "!!! 已急停 !!!", "原因：p9-probe", "发起方：cli")
	}))
	statusHalted := c("status", "--json")
	out.jsonOut[jsonStatusHalted] = statusHalted.Stdout
	rep.verdict(p+"status-halted-json", "halt 后 status --json：halt.halted=true、by_client=cli、reason 正确", jsonJudge(statusHalted, func(d jsonDoc) error {
		if h, err := d.boolAt("halt", "halted"); err != nil || !h {
			return fmt.Errorf("halt.halted 应为 true: %v %v", h, err)
		}
		if s, err := d.stringAt("halt", "by_client"); err != nil || s != "cli" {
			return fmt.Errorf("halt.by_client 应为 cli: %q %v", s, err)
		}
		if s, err := d.stringAt("halt", "reason"); err != nil || s != "p9-probe" {
			return fmt.Errorf("halt.reason 应为 p9-probe: %q %v", s, err)
		}
		return nil
	}))

	// resume 没有 --yes：标准输入不是终端，必须以用法错误（退出码 2）拒绝，且不能解除急停。
	rr := c("resume")
	rep.verdict(p+"resume-refused", "resume 无 --yes（标准输入非终端）：退出码 2 且仍处于急停", func() string {
		if s := judge(rr, 2, func(r cmdResult) error { return mustContain(r.Stderr+r.Stdout, "--yes") }); s != "" {
			return s
		}
		if why := jsonJudge(c("status", "--json"), func(d jsonDoc) error {
			if h, err := d.boolAt("halt", "halted"); err != nil || !h {
				return fmt.Errorf("halt.halted 应仍为 true: %v %v", h, err)
			}
			return nil
		}); why != "" {
			return "被拒绝后急停状态变了或无法确认: " + why
		}
		return ""
	}())

	// resume --yes
	rep.verdict(p+"resume", "resume --yes：退出码 0 且输出“已解除”", judge(c("resume", "--yes"), 0, func(r cmdResult) error {
		return mustContain(r.Stdout, "已解除")
	}))
	rep.verdict(p+"status-resumed", "resume 后 status：未急停", judge(c("status"), 0, func(r cmdResult) error {
		return mustContain(r.Stdout, "急停：未急停")
	}))

	// audit verify 与 audit tail（halt / resume 都应已写入审计链）
	rep.verdict(p+"audit-verify", "audit verify：退出码 0 且“审计链校验：通过”", judge(c("audit", "verify"), 0, func(r cmdResult) error {
		return mustContain(r.Stdout, "审计链校验：通过")
	}))
	av := c("audit", "verify", "--json")
	out.jsonOut[jsonAuditVerify] = av.Stdout
	rep.verdict(p+"audit-verify-json", "audit verify --json：valid=true 且 record_count>0", jsonJudge(av, func(d jsonDoc) error {
		if v, err := d.boolAt("valid"); err != nil || !v {
			return fmt.Errorf("valid 应为 true: %v %v", v, err)
		}
		if s, err := d.stringAt("record_count"); err != nil || s == "" || s == "0" {
			return fmt.Errorf("record_count 应大于 0: %q %v", s, err)
		}
		return nil
	}))
	at := c("audit", "tail", "--json")
	out.jsonOut[jsonAuditTail] = at.Stdout
	rep.verdict(p+"audit-tail-json", "audit tail --json：含 kernel.halt 与 kernel.resume", jsonJudge(at, func(d jsonDoc) error {
		acts, err := d.actions()
		if err != nil {
			return err
		}
		for _, want := range []string{"kernel.halt", "kernel.resume"} {
			found := false
			for _, a := range acts {
				found = found || a == want
			}
			if !found {
				return fmt.Errorf("审计记录里没有 %s（实际 %v）", want, acts)
			}
		}
		return nil
	}))

	// 退出码约定：3 = 无法连接内核，2 = 用法错误。
	rep.verdict(p+"exit-3", "没有内核在运行的数据目录：status 退出码 3", judge(cNone("status"), 3, nil))
	rep.verdict(p+"exit-2", "未知标志：status --bogus 退出码 2", judge(raw("status", "--bogus"), 2, nil))

	// CLI 单次命令耗时（含拨号 + 一次 RPC）。
	for i := 0; i < statusRepeats; i++ {
		r := c("status")
		if r.Err != nil || r.Code != 0 {
			rep.add(p+"timing", "重复 status 测耗时", fail, describe(r))
			out.statusMs = nil
			break
		}
		out.statusMs = append(out.statusMs, r.Dur)
	}
	return out
}

// judge 校验一次调用的退出码与输出：返回空串表示通过，否则是失败原因。
func judge(r cmdResult, wantCode int, extra func(cmdResult) error) string {
	if r.Err != nil {
		return "调用失败: " + r.Err.Error()
	}
	if r.Code != wantCode {
		return fmt.Sprintf("退出码 %d，期望 %d；%s", r.Code, wantCode, describe(r))
	}
	if extra != nil {
		if err := extra(r); err != nil {
			return err.Error() + "；" + describe(r)
		}
	}
	return ""
}

func jsonJudge(r cmdResult, check func(jsonDoc) error) string {
	if r.Err != nil {
		return "调用失败: " + r.Err.Error()
	}
	if r.Code != 0 {
		return fmt.Sprintf("退出码 %d，期望 0；%s", r.Code, describe(r))
	}
	d, err := parseJSONDoc(r.Stdout)
	if err != nil {
		return err.Error() + "；" + describe(r)
	}
	if err := check(d); err != nil {
		return err.Error()
	}
	return ""
}

// describe 把一次调用的退出码与输出摘要成一行，写进失败说明。
func describe(r cmdResult) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "退出码 %d", r.Code)
	if s := tail(r.Stdout, 300); s != "" {
		fmt.Fprintf(&b, "，stdout=%q", s)
	}
	if s := tail(r.Stderr, 300); s != "" {
		fmt.Fprintf(&b, "，stderr=%q", s)
	}
	if r.Err != nil {
		fmt.Fprintf(&b, "，错误=%v", r.Err)
	}
	return b.String()
}

// mustContain 要求 s 包含全部 wants。
func mustContain(s string, wants ...string) error {
	for _, w := range wants {
		if !strings.Contains(s, w) {
			return fmt.Errorf("输出缺少 %q", w)
		}
	}
	return nil
}
