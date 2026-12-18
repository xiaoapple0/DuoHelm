package main

import (
	"strings"
	"testing"
)

var allScenarios = []int{1, 2, 3, 4, 5, 6, 7}

func TestVerdictAllPass(t *testing.T) {
	var r report
	for _, sc := range allScenarios {
		r.pass(sc, "x", "n", "d")
	}
	if ok, p := r.verdict(allScenarios); !ok {
		t.Fatalf("应通过: %v", p)
	}
}

func TestVerdictMissingScenarioFailsClosed(t *testing.T) {
	var r report
	for _, sc := range allScenarios[:6] {
		r.pass(sc, "x", "n", "d")
	}
	ok, p := r.verdict(allScenarios)
	if ok || len(p) != 1 || !strings.Contains(p[0], "场景 7") {
		t.Fatalf("没有场景 7 的判定必须失败: ok=%v %v", ok, p)
	}
}

func TestVerdictInfoOnlyIsNotPass(t *testing.T) {
	var r report
	for _, sc := range allScenarios {
		r.info(sc, "x", "n", "d")
	}
	if ok, _ := r.verdict(allScenarios); ok {
		t.Fatal("只有 INFO 不能算通过")
	}
}

func TestVerdictAnyFailFails(t *testing.T) {
	var r report
	for _, sc := range allScenarios {
		r.pass(sc, "x", "n", "d")
	}
	r.fail(4, "y", "n", "d")
	if ok, p := r.verdict(allScenarios); ok || len(p) != 1 {
		t.Fatalf("有 FAIL 必须失败: ok=%v %v", ok, p)
	}
}

func TestVerdictFailOutsideRequiredStillFails(t *testing.T) {
	var r report
	r.pass(1, "x", "n", "d")
	r.fail(9, "y", "n", "d")
	if ok, _ := r.verdict([]int{1}); ok {
		t.Fatal("必需场景之外的 FAIL 也必须使整体失败")
	}
}

func TestMarkdownTableAndEscaping(t *testing.T) {
	var r report
	r.pass(2, "2.1", "名|称", "说明\n换行|竖线")
	r.fail(1, "1.1", "a", "b")
	md := r.markdown([]int{1, 2})
	if strings.Index(md, "| 1 | 1.1") > strings.Index(md, "| 2 | 2.1") {
		t.Errorf("应按场景排序:\n%s", md)
	}
	if !strings.Contains(md, `名\|称`) || strings.Contains(md, "换行|竖线") || !strings.Contains(md, "总判定：FAIL") {
		t.Errorf("转义或总判定不对:\n%s", md)
	}
}

func TestCheckRecordsStatus(t *testing.T) {
	var r report
	if !r.check(1, "a", "n", true, "d") || r.check(1, "b", "n", false, "d") {
		t.Fatal("check 返回值应等于 ok")
	}
	got := r.snapshot()
	if got[0].Status != statusPass || got[1].Status != statusFail {
		t.Fatalf("%+v", got)
	}
}
