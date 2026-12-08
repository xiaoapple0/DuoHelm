package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// 端到端：测试二进制自己重入扮演子进程（TestMain），父进程逻辑（runChildProc / summarizeChild）经真实的进程、管道与 JSON 行协议运行。
// 候选全是内存假实现，不触碰任何真实密钥库。

func selfExe(t *testing.T) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestChildNormalEndToEnd(t *testing.T) {
	cr := runChildProc(selfExe(t), "fake-good", "normal", testMarker, 5*time.Second)
	if cr.timedOut || cr.exitErr != nil {
		t.Fatalf("子进程异常：timedOut=%v err=%v stderr=%s", cr.timedOut, cr.exitErr, cr.stderr)
	}
	rs := summarizeChild("fake-good", "normal", testMarker, cr)
	for _, c := range []string{"cgo-off", "avail", "get-missing", "crud", "size-2KiB", "cleanup", "leak-log", "leak-stderr"} {
		want(t, rs, c, StatusPass)
	}
	want(t, rs, "startup", StatusInfo)
	// 采样轮数取决于子进程跑多久：足够多是 PASS，不足是 INFO，绝不能是 FAIL。
	if r := get(t, rs, "leak-argv"); r.Status == StatusFail {
		t.Errorf("没有泄漏时 leak-argv 不应 FAIL：%+v", r)
	}
	if code := exitCode(rs, map[string]bool{"fake-good": true}); code != 0 {
		t.Errorf("正常候选 -require 后应退出 0，得到 %d；结果：%s", code, renderTable(rs))
	}
}

func TestChildSweepEndToEnd(t *testing.T) {
	cr := runChildProc(selfExe(t), "fake-good", "sweep", testMarker, 5*time.Second)
	rs := summarizeChild("fake-good", "sweep", testMarker, cr)
	want(t, rs, "sweep", StatusPass)
}

func TestChildLimitCandidateRecordsFailure(t *testing.T) {
	cr := runChildProc(selfExe(t), "fake-limit", "normal", testMarker, 5*time.Second)
	rs := summarizeChild("fake-limit", "normal", testMarker, cr)
	want(t, rs, "size-4KiB", StatusFail)
	if code := exitCode(rs, nil); code != 0 {
		t.Errorf("候选的 FAIL 只是被记录的发现，不要求时应退出 0，得到 %d", code)
	}
	if code := exitCode(rs, map[string]bool{"fake-limit": true}); code != 1 {
		t.Errorf("-require 该候选时应退出 1，得到 %d", code)
	}
}

func TestChildUnsupportedCandidate(t *testing.T) {
	cr := runChildProc(selfExe(t), "fake-unsupported", "normal", testMarker, 5*time.Second)
	rs := summarizeChild("fake-unsupported", "normal", testMarker, cr)
	r := want(t, rs, "avail", StatusFail)
	if !strings.Contains(r.Detail, "不满足约束") {
		t.Errorf("应说明不满足约束：%s", r.Detail)
	}
	cr = runChildProc(selfExe(t), "fake-unsupported", "nobus", testMarker, 5*time.Second)
	rs = summarizeChild("fake-unsupported", "nobus", testMarker, cr)
	want(t, rs, "unavailable", StatusSkip)
	cr = runChildProc(selfExe(t), "fake-unsupported", "sweep", testMarker, 5*time.Second)
	rs = summarizeChild("fake-unsupported", "sweep", testMarker, cr)
	want(t, rs, "sweep", StatusSkip)
}

func TestChildUnavailableModeUnexpectedSuccessIsInfo(t *testing.T) {
	cr := runChildProc(selfExe(t), "fake-good", "locked", testMarker, 5*time.Second)
	rs := summarizeChild("fake-good", "locked", testMarker, cr)
	want(t, rs, "unavailable-set", StatusInfo)
}

func TestSummarizeChildFlagsLeaks(t *testing.T) {
	cr := &childRun{
		results: []Result{{Candidate: "c", Mode: "normal", Check: "crud", Status: StatusPass}},
		stderr:  "oops " + testMarker + " oops",
		hits:    []string{"/usr/bin/security add-generic-password -w " + testMarker},
		rounds:  10,
	}
	rs := summarizeChild("c", "normal", testMarker, cr)
	want(t, rs, "leak-stderr", StatusFail)
	want(t, rs, "leak-argv", StatusFail)
}

func TestSummarizeChildReportsAbnormalExit(t *testing.T) {
	rs := summarizeChild("c", "normal", testMarker, &childRun{timedOut: true})
	if r := get(t, rs, "child"); r.Status != StatusFail || !r.Harness {
		t.Errorf("子进程超时必须是 Harness 失败：%+v", r)
	}
	rs = summarizeChild("c", "normal", testMarker, &childRun{})
	if r := get(t, rs, "child"); r.Status != StatusFail || !r.Harness {
		t.Errorf("子进程没有任何输出必须是 Harness 失败：%+v", r)
	}
}

func TestSummarizeChildInsufficientSamplingIsNotAPass(t *testing.T) {
	cr := &childRun{results: []Result{{Candidate: "c", Mode: "normal", Check: "crud", Status: StatusPass}}, rounds: minSampleRounds - 1}
	rs := summarizeChild("c", "normal", testMarker, cr)
	if r := get(t, rs, "leak-argv"); r.Status != StatusInfo {
		t.Errorf("采样轮数不足时必须是 INFO 而不是 PASS：%+v", r)
	}
	cr.rounds = minSampleRounds + 20
	rs = summarizeChild("c", "normal", testMarker, cr)
	if r := get(t, rs, "leak-argv"); r.Status != StatusPass {
		t.Errorf("采样充足且无命中应为 PASS：%+v", r)
	}
}
