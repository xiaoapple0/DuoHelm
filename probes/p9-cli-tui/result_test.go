package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestReportNeedStrict(t *testing.T) {
	r := &report{}
	if !r.need("a", "t", true, "x", true) || len(r.results) != 0 {
		t.Fatal("工具可用时不登记任何结果")
	}
	if r.need("b", "t", false, "没有 jq", false) {
		t.Fatal("工具缺失必须返回 false")
	}
	if r.results[0].Status != skip {
		t.Errorf("非 strict 缺工具应 SKIP：%v", r.results[0].Status)
	}
	r.need("c", "t", false, "没有 jq", true)
	if r.results[1].Status != fail {
		t.Errorf("strict 缺工具必须 FAIL（要求的环境没准备好）：%v", r.results[1].Status)
	}
	if got := r.failed(); len(got) != 1 || got[0].ID != "c" {
		t.Errorf("failed() = %v", got)
	}
}

func TestReportVerdictAndCounts(t *testing.T) {
	r := &report{}
	r.verdict("ok", "t", "")
	r.verdict("bad", "t", "原因")
	r.add("i", "t", info, "")
	r.add("w", "t", warn, "")
	r.add("s", "t", skip, "")
	if r.count(pass) != 1 || r.count(fail) != 1 || r.count(info) != 1 || r.count(warn) != 1 || r.count(skip) != 1 {
		t.Fatalf("%+v", r.results)
	}
	// WARN 与 SKIP 不影响 failed()。
	if len(r.failed()) != 1 {
		t.Fatal("只有 FAIL 才让探针失败")
	}
}

func TestGateDowngradesOnlyNonRequired(t *testing.T) {
	if gate(fail, true) != fail || gate(fail, false) != warn {
		t.Error("必需 TERM 的 FAIL 保持，非必需降为 WARN")
	}
	for _, st := range []status{pass, info, skip, warn} {
		if gate(st, false) != st || gate(st, true) != st {
			t.Errorf("%s 不应被改变", st)
		}
	}
}

func TestReportRendering(t *testing.T) {
	r := &report{}
	r.addEnv("系统", "Debian | 12")
	r.add("x.y", "标题", fail, "第一行\n第二行 | 竖线")
	r.addMetric("RSS", "10 MiB", "")
	var b bytes.Buffer
	r.writeMarkdown(&b, "标题")
	md := b.String()
	if strings.Count(md, "\n| FAIL |") != 1 || !strings.Contains(md, `第二行 \| 竖线`) || !strings.Contains(md, `Debian \| 12`) {
		t.Errorf("Markdown 单元里的竖线与换行必须转义：\n%s", md)
	}
	b.Reset()
	r.writeTable(&b)
	if !strings.Contains(b.String(), "FAIL 1") || !strings.Contains(b.String(), "RSS") {
		t.Errorf("%s", b.String())
	}
	var p bytes.Buffer
	r2 := &report{progress: &p}
	r2.add("a", "t", pass, "")
	r2.addMetric("m", "v", "n")
	if !strings.Contains(p.String(), "[PASS] a t") || !strings.Contains(p.String(), "[METRIC] m = v") {
		t.Errorf("progress = %q", p.String())
	}
}
