package main

import (
	"strings"
	"testing"
)

func TestParsePluginList(t *testing.T) {
	out := "NAME      PLUGIN ID   STATE    DISABLED  REASON\nsim-echo  sim-echo-1  active   no\nother     o-1         failed   no        boom\n"
	rows := parsePluginList(out)
	if len(rows) != 2 || rows[0] != (pluginRow{"sim-echo", "sim-echo-1", "active"}) || rows[1].State != "failed" {
		t.Fatalf("%+v", rows)
	}
	if rows := parsePluginList("没有插件\n"); len(rows) != 0 {
		t.Errorf("“没有插件”行不应被当成插件：%+v", rows)
	}
	if rows := parsePluginList(""); len(rows) != 0 {
		t.Errorf("空输出：%+v", rows)
	}
}

func TestI64(t *testing.T) {
	var d struct{ N i64 }
	for in, want := range map[string]int64{`{"N":"12"}`: 12, `{"N":12}`: 12, `{"N":"-3"}`: -3} {
		d.N = 0
		if err := jsonUnmarshal(in, &d); err != nil || int64(d.N) != want {
			t.Errorf("%s: %d %v", in, d.N, err)
		}
	}
	for _, in := range []string{`{"N":"x"}`, `{"N":1.5}`, `{"N":""}`} {
		if err := jsonUnmarshal(in, &d); err == nil {
			t.Errorf("%s 应报错", in)
		}
	}
}

func TestParseAuditTail(t *testing.T) {
	ok := `{"records":[{"seq":"1","actor":"kernel","action":"kernel.halt","payload_json":"{\"a\":\"b\"}"},{"seq":"2","actor":"cli","action":"kernel.shutdown","payload_json":""}]}`
	recs, err := parseAuditTail(ok)
	if err != nil || len(recs) != 2 || recs[0].Seq != 1 || recs[1].Action != "kernel.shutdown" {
		t.Fatalf("%+v %v", recs, err)
	}
	if v, ok := recs[0].str("a"); !ok || v != "b" {
		t.Errorf("str：%q %v", v, ok)
	}
	if _, ok := recs[1].str("a"); ok {
		t.Error("不存在的键应返回 false")
	}
	if r, found := findAfter(recs, 1, func(r auditRec) bool { return r.Actor == "cli" }); !found || r.Seq != 2 {
		t.Errorf("findAfter：%+v %v", r, found)
	}
	if _, found := findAfter(recs, 2, func(auditRec) bool { return true }); found {
		t.Error("after 之后没有记录时应找不到")
	}
	if countAction(recs, "kernel.shutdown") != 1 || countAction(recs, "x") != 0 {
		t.Error("countAction")
	}
	bad := map[string]string{
		"非 JSON":      `not json`,
		"payload 非对象": `{"records":[{"seq":"1","payload_json":"[1]"}]}`,
		"seq 乱序":      `{"records":[{"seq":"2"},{"seq":"1"}]}`,
		"seq 重复":      `{"records":[{"seq":"1"},{"seq":"1"}]}`,
		"seq 非整数":     `{"records":[{"seq":"a"}]}`,
	}
	for name, in := range bad {
		if _, err := parseAuditTail(in); err == nil {
			t.Errorf("%s 应报错", name)
		}
	}
	// 没有记录是合法的空列表，由调用方决定是否算失败。
	if recs, err := parseAuditTail(`{"records":[]}`); err != nil || len(recs) != 0 {
		t.Errorf("空记录：%+v %v", recs, err)
	}
}

func TestParseVer(t *testing.T) {
	if v, err := parseVer("1.10.3"); err != nil || v != [3]int{1, 10, 3} {
		t.Fatalf("%v %v", v, err)
	}
	for _, s := range []string{"", "1.0", "1.0.0.0", "v1.0.0", "1.0.x", "01.0.0", "1.0.0-rc1", "-1.0.0", "+1.0.0"} {
		if _, err := parseVer(s); err == nil {
			t.Errorf("%q 应被拒绝", s)
		}
	}
	a, _ := parseVer("1.9.0")
	b, _ := parseVer("1.10.0")
	if !verLess(a, b) || verLess(b, a) || verLess(a, a) {
		t.Error("verLess 应按数值比较")
	}
}

func TestDiffSnapshots(t *testing.T) {
	before := map[string]int64{"a": 1, "d": -1, "gone": 5, "same": 2}
	after := map[string]int64{"a": 2, "d": -1, "new": 3, "same": 2}
	ds := diffSnapshots(before, after)
	var kinds []string
	for _, d := range ds {
		kinds = append(kinds, d.Kind+":"+d.Path)
	}
	if strings.Join(kinds, ",") != "变化:a,删除:gone,新增:new" {
		t.Fatalf("%v", kinds)
	}
	if len(diffSnapshots(before, before)) != 0 {
		t.Error("相同快照不应有差异")
	}
	if !isBytecodeCache("x/__pycache__/m.pyc") || isBytecodeCache("x/pycache/m.pyc") || isBytecodeCache("x/m__pycache__") {
		t.Error("isBytecodeCache")
	}
	var many []snapDiff
	for i := 0; i < 9; i++ {
		many = append(many, snapDiff{"新增", "p", ""})
	}
	if s := joinDiffs(many); !strings.Contains(s, "共 9 处") {
		t.Errorf("过长时应汇总条数：%s", s)
	}
}

func TestTreeSnapshot(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root+"/a/b.txt", "hello")
	snap, err := treeSnapshot(root)
	if err != nil || snap["a/b.txt"] != 5 || snap["a"] != -1 || snap["."] != -1 {
		t.Fatalf("%v %v", snap, err)
	}
	if _, err := treeSnapshot(root + "/missing"); err == nil {
		t.Error("根目录不存在应报错而不是返回空快照")
	}
}
