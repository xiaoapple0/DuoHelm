package main

import (
	"testing"
	"time"
)

const testMarker = "P3LKdeadbeef"

func runWith(t *testing.T, st Store, opTimeout time.Duration) []Result {
	t.Helper()
	var rs []Result
	s := &suite{cand: Candidate{ID: "fake"}, mode: "normal", marker: testMarker, opTimeout: opTimeout, emit: func(r Result) { rs = append(rs, r) }}
	s.runNormal(st)
	return rs
}

func get(t *testing.T, rs []Result, check string) Result {
	t.Helper()
	for _, r := range rs {
		if r.Check == check {
			return r
		}
	}
	t.Fatalf("没有检查项 %q；全部：%+v", check, rs)
	return Result{}
}

func want(t *testing.T, rs []Result, check string, st Status) Result {
	t.Helper()
	r := get(t, rs, check)
	if r.Status != st {
		t.Errorf("检查项 %s：期望 %s，实际 %s（%s）", check, st, r.Status, r.Detail)
	}
	return r
}

func TestGoodStorePassesEverything(t *testing.T) {
	f := newFakeStore()
	rs := runWith(t, f, 2*time.Second)
	for _, c := range []string{"get-missing", "crud", "size-2KiB", "size-4KiB", "value-utf8", "load", "leak-errors", "cleanup"} {
		want(t, rs, c, StatusPass)
	}
	for _, c := range nameCases {
		want(t, rs, "name-"+c.ID, StatusPass)
	}
	if n := f.count(); n != 0 {
		t.Errorf("清理后假存储里还剩 %d 个条目", n)
	}
	for _, r := range rs {
		if r.Status == StatusFail {
			t.Errorf("正常实现不应有 FAIL：%+v", r)
		}
	}
}

func TestSizeLimitIsRecordedNotHidden(t *testing.T) {
	f := newFakeStore()
	f.maxLen = 2560
	rs := runWith(t, f, 2*time.Second)
	want(t, rs, "size-2KiB", StatusPass)
	want(t, rs, "size-4KiB", StatusFail)
	r := want(t, rs, "size-limit", StatusInfo)
	if !contains(r.Detail, "精确上限 2560 字节") {
		t.Errorf("上限没有被如实记录：%s", r.Detail)
	}
}

func TestSilentTruncationIsCaught(t *testing.T) {
	f := newFakeStore()
	f.truncate = 3000
	rs := runWith(t, f, 2*time.Second)
	want(t, rs, "size-2KiB", StatusPass)
	r := want(t, rs, "size-4KiB", StatusFail)
	if !contains(r.Detail, "不一致") {
		t.Errorf("静默截断应报“不一致”：%s", r.Detail)
	}
}

func TestMissingNilErrorIsNotDistinguishable(t *testing.T) {
	f := newFakeStore()
	f.missingNil = true
	rs := runWith(t, f, 2*time.Second)
	want(t, rs, "get-missing", StatusFail)
	want(t, rs, "crud", StatusFail)
}

func TestMissingUnmappedErrorIsNotDistinguishable(t *testing.T) {
	f := newFakeStore()
	f.missingOther = true
	rs := runWith(t, f, 2*time.Second)
	want(t, rs, "get-missing", StatusFail)
}

func TestErrorTextLeakingValueIsCaught(t *testing.T) {
	f := newFakeStore()
	f.maxLen = 2560
	f.errEchoesValue = true
	rs := runWith(t, f, 2*time.Second)
	r := want(t, rs, "leak-errors", StatusFail)
	if !contains(r.Detail, "含有密钥值") {
		t.Errorf("泄漏说明不对：%s", r.Detail)
	}
}

func TestLeakedValueInBase64OrHexIsStillALeak(t *testing.T) {
	for name, text := range map[string]string{
		"原文":     "boom " + testMarker + "-x",
		"base64": "go-keyring-base64:UDNMS2RlYWRiZWVm",
		"hex":    "go-keyring-encoded:" + "50334c4b64656164626565" + "66",
	} {
		if _, ok := containsLeak(text, testMarker); !ok {
			t.Errorf("%s 形式没有被识别为泄漏：%s", name, text)
		}
	}
	if _, ok := containsLeak("security add-generic-password -U -s svc -a acct", testMarker); ok {
		t.Error("不含值的命令行不应被判为泄漏")
	}
}

func TestHangIsReportedAndSuiteReturns(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f := newFakeStore()
	f.hangGet = release
	start := time.Now()
	rs := runWith(t, f, 100*time.Millisecond)
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("挂起的存储应在超时后快速放弃，实际 %s", el)
	}
	r := want(t, rs, "get-missing", StatusFail)
	if !contains(r.Detail, "挂起") {
		t.Errorf("应报告挂起：%s", r.Detail)
	}
	want(t, rs, "cleanup", StatusSkip)
}

func TestCleanupFailureIsAHarnessFailure(t *testing.T) {
	f := newFakeStore()
	f.noDelete = true
	rs := runWith(t, f, 2*time.Second)
	r := get(t, rs, "cleanup")
	if r.Status != StatusFail || !r.Harness {
		t.Fatalf("清理失败必须是 Harness 失败：%+v", r)
	}
	if code := exitCode(rs, nil); code != 1 {
		t.Errorf("清理失败应使探针非 0 退出，得到 %d", code)
	}
}

func TestCaseInsensitiveNamesAreRecordedAndCleanedUp(t *testing.T) {
	f := newFakeStore()
	f.caseInsensitiv = true
	rs := runWith(t, f, 2*time.Second)
	r := want(t, rs, "name-case", StatusInfo)
	if !contains(r.Detail, "不区分大小写") {
		t.Errorf("应记录大小写不敏感：%s", r.Detail)
	}
	want(t, rs, "cleanup", StatusPass)
}

func TestSweepRemovesLeftoversAndVerifies(t *testing.T) {
	f := newFakeStore()
	for _, a := range allAccounts()[:5] {
		_ = f.Set(a, []byte("leftover"))
	}
	var rs []Result
	s := &suite{cand: Candidate{ID: "fake"}, mode: "sweep", marker: testMarker, opTimeout: time.Second, emit: func(r Result) { rs = append(rs, r) }}
	s.runSweep(f)
	want(t, rs, "sweep", StatusPass)
	if n := f.count(); n != 0 {
		t.Errorf("sweep 后还剩 %d 个条目", n)
	}
	// 清不掉的残留必须是 Harness 失败。
	f2 := newFakeStore()
	f2.noDelete = true
	_ = f2.Set(allAccounts()[0], []byte("x"))
	rs = nil
	s.runSweep(f2)
	if r := get(t, rs, "sweep"); r.Status != StatusFail || !r.Harness {
		t.Errorf("清不掉的残留应是 Harness 失败：%+v", r)
	}
}

func TestUnavailableClassification(t *testing.T) {
	s := &suite{cand: Candidate{ID: "fake"}, mode: "nobus", marker: testMarker}
	var rs []Result
	s.emit = func(r Result) { rs = append(rs, r) }
	s.classify("a", errString("no bus"), 20*time.Millisecond, 10*time.Second)
	s.classify("b", errString("slow"), 6*time.Second, 10*time.Second)
	s.classify("c", timeoutErr{d: 10 * time.Second}, 10*time.Second, 10*time.Second)
	want(t, rs, "a", StatusPass)
	want(t, rs, "b", StatusFail)
	want(t, rs, "c", StatusFail)
}

type errString string

func (e errString) Error() string { return string(e) }

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestCleanupHandlesCaseAliasedDuplicates(t *testing.T) {
	f := &fakeDupStore{}
	rs := runWith(t, f, 2*time.Second)
	want(t, rs, "cleanup", StatusPass)
	if len(f.entries) != 0 {
		t.Errorf("清理后还剩 %d 条：%v", len(f.entries), f.entries)
	}
	// 即使探针崩溃留下了两条只差大小写的残留，sweep 也要清干净。
	f = &fakeDupStore{}
	_ = f.Set(accCaseA, []byte("a"))
	_ = f.Set(accCaseB, []byte("b"))
	var out []Result
	s := &suite{cand: Candidate{ID: "fake"}, mode: "sweep", marker: testMarker, opTimeout: time.Second, emit: func(r Result) { out = append(out, r) }}
	s.runSweep(f)
	want(t, out, "sweep", StatusPass)
	if len(f.entries) != 0 {
		t.Errorf("sweep 后还剩 %d 条", len(f.entries))
	}
}
