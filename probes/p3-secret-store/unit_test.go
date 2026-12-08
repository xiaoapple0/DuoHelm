package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestAccountNamesFollowProbeConvention(t *testing.T) {
	seen := map[string]bool{}
	for _, a := range allAccounts() {
		if !strings.HasPrefix(a, AccountPrefix) {
			t.Errorf("条目名 %q 必须以 %q 开头（probes/README.md 的钥匙串条目约定）", a, AccountPrefix)
		}
		if seen[a] {
			t.Errorf("条目名重复：%q", a)
		}
		seen[a] = true
	}
	if Service != "DuoHelm Probe P3" {
		t.Errorf("服务名必须是 %q，得到 %q", "DuoHelm Probe P3", Service)
	}
}

func TestMakeValue(t *testing.T) {
	for _, n := range []int{12, 64, 2048, 4096, 65536} {
		v := makeValue(testMarker, n)
		if len(v) != n || !bytes.HasPrefix(v, []byte(testMarker)) {
			t.Errorf("makeValue(%d)：长度 %d，前缀 %q", n, len(v), v[:min(len(v), 12)])
		}
	}
	if got := makeValue(testMarker, 5); len(got) != 5 {
		t.Errorf("n 小于标记长度时应截断，得到 %d 字节", len(got))
	}
}

func TestNewMarkerShape(t *testing.T) {
	m, err := newMarker()
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 12 || len(m)%3 != 0 {
		t.Errorf("标记长度必须是 3 的倍数（base64 前缀稳定）：%q", m)
	}
	if m2, _ := newMarker(); m2 == m {
		t.Error("两次生成的标记相同")
	}
}

func TestParseCandidates(t *testing.T) {
	if ids, err := parseCandidates("keyring99,native"); err != nil || len(ids) != 2 {
		t.Errorf("合法列表被拒：%v %v", ids, err)
	}
	for _, bad := range []string{"", "keyring99,,native", "nope", "native,native"} {
		if _, err := parseCandidates(bad); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
}

func TestRunRejectsBadFlags(t *testing.T) {
	for _, args := range [][]string{{"-mode", "bogus"}, {"-candidates", "x"}, {"-require", "x"}, {"-nope"}} {
		if code := run(args, io.Discard, io.Discard); code != 2 {
			t.Errorf("run(%v) = %d，期望 2", args, code)
		}
	}
}

func TestExitCode(t *testing.T) {
	fail := Result{Candidate: "a", Status: StatusFail}
	if exitCode([]Result{fail}, nil) != 0 {
		t.Error("未被 -require 的候选的 FAIL 是被记录的发现，不应使探针失败")
	}
	if exitCode([]Result{fail}, map[string]bool{"a": true}) != 1 {
		t.Error("被 -require 的候选出现 FAIL 必须非 0 退出")
	}
	if exitCode([]Result{{Candidate: "b", Status: StatusFail, Harness: true}}, nil) != 1 {
		t.Error("Harness 失败必须非 0 退出")
	}
	if exitCode([]Result{{Candidate: "a", Status: StatusPass}, {Candidate: "a", Status: StatusInfo}}, map[string]bool{"a": true}) != 0 {
		t.Error("全 PASS / INFO 应为 0")
	}
}

func TestRenderTableEscapesPipes(t *testing.T) {
	out := renderTable([]Result{{Candidate: "c", Mode: "m", Check: "k", Status: StatusInfo, Detail: "a|b"}})
	if !strings.Contains(out, `a\|b`) || !strings.Contains(out, "合计：PASS 0，FAIL 0，INFO 1，SKIP 0") {
		t.Errorf("表格渲染不对：%s", out)
	}
}

func TestChildEnvStripsAndForcesNoBus(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/x")
	t.Setenv("DISPLAY", ":0")
	t.Setenv("P3_MARKER", "stale")
	env := childEnv("native", "nobus", "P3LKaaaaaaaa", 0)
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, bad := range []string{"\nDBUS_SESSION_BUS_ADDRESS=", "\nDISPLAY=", "\nP3_MARKER=stale"} {
		if strings.Contains(joined, bad) {
			t.Errorf("子进程环境不应含 %q", strings.TrimSpace(bad))
		}
	}
	if !strings.Contains(joined, "\nP3_MARKER=P3LKaaaaaaaa\n") || !strings.Contains(joined, "\nP3_ROLE=child\n") {
		t.Errorf("缺少本次的探针变量：%s", joined)
	}
	// normal 模式不得去掉会话总线变量（要测的是正常环境）。
	env = childEnv("native", "normal", "P3LKaaaaaaaa", 0)
	if !strings.Contains("\n"+strings.Join(env, "\n"), "\nDBUS_SESSION_BUS_ADDRESS=unix:path=/x") {
		t.Error("normal 模式应保留 DBUS_SESSION_BUS_ADDRESS")
	}
}
