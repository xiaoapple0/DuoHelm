package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// lockedFake 模拟被锁定的密钥库：写入报错；读取按 getErr 返回（nil 表示读到哨兵值）。
type lockedFake struct{ getErr error }

func (l lockedFake) Set(string, []byte) error { return errors.New("collection is locked") }
func (l lockedFake) Get(string) ([]byte, error) {
	if l.getErr != nil {
		return nil, l.getErr
	}
	return []byte(sentinelValue), nil
}
func (l lockedFake) Delete(string) error { return nil }
func (l lockedFake) Close() error        { return nil }

func runUnavailableWith(t *testing.T, st Store, mode string, sentinel bool) []Result {
	t.Helper()
	if sentinel {
		t.Setenv(envSentinel, "other,fake-locked")
	} else {
		t.Setenv(envSentinel, "")
	}
	var rs []Result
	s := &suite{
		cand:      Candidate{ID: "fake-locked", Open: func(_ context.Context) (Store, string, error) { return st, "fake", nil }},
		mode:      mode,
		marker:    testMarker,
		opTimeout: 2 * time.Second,
		emit:      func(r Result) { rs = append(rs, r) },
	}
	s.runUnavailable(2 * time.Second)
	return rs
}

func TestSentinelNotFoundIsFail(t *testing.T) {
	rs := runUnavailableWith(t, lockedFake{getErr: ErrNotFound}, "locked", true)
	r := want(t, rs, "unavailable-get", StatusFail)
	if !strings.Contains(r.Detail, "哨兵") {
		t.Errorf("FAIL 详情应说明哨兵条目存在却报不存在：%s", r.Detail)
	}
}

func TestSentinelNotFoundWithoutSentinelIsPass(t *testing.T) {
	rs := runUnavailableWith(t, lockedFake{getErr: ErrNotFound}, "locked", false)
	want(t, rs, "unavailable-get", StatusPass)
}

func TestSentinelOtherErrorIsPass(t *testing.T) {
	rs := runUnavailableWith(t, lockedFake{getErr: errors.New("collection is locked")}, "locked", true)
	want(t, rs, "unavailable-get", StatusPass)
}

func TestSentinelReadableIsInfo(t *testing.T) {
	rs := runUnavailableWith(t, lockedFake{}, "locked", true)
	want(t, rs, "unavailable-get", StatusInfo)
}

func TestSentinelOnlyAppliesToLockedMode(t *testing.T) {
	rs := runUnavailableWith(t, lockedFake{getErr: ErrNotFound}, "nobus", true)
	want(t, rs, "unavailable-get", StatusPass)
}

// 哨兵只对“经自己接口写过哨兵”的候选生效：别的候选写的条目，它用自己的 schema 本来就看不到，读不到不是误报。
func TestSentinelOnlyAppliesToListedCandidates(t *testing.T) {
	t.Setenv(envSentinel, "fake,other")
	for _, id := range []string{"fake", "other"} {
		if !hasSentinel(id) {
			t.Errorf("%s 在清单里，应有哨兵", id)
		}
	}
	for _, id := range []string{"fake-locked", "fak", "", "native"} {
		if hasSentinel(id) {
			t.Errorf("%q 不在清单里，不应有哨兵", id)
		}
	}
	t.Setenv(envSentinel, "")
	if hasSentinel("") {
		t.Error("没有设置哨兵清单时，空 ID 也不应有哨兵")
	}
}

func TestSentinelNotWrittenForThisCandidateIsPass(t *testing.T) {
	t.Setenv(envSentinel, "other")
	var rs []Result
	s := &suite{
		cand:      Candidate{ID: "fake-locked", Open: func(_ context.Context) (Store, string, error) { return lockedFake{getErr: ErrNotFound}, "fake", nil }},
		mode:      "locked",
		marker:    testMarker,
		opTimeout: 2 * time.Second,
		emit:      func(r Result) { rs = append(rs, r) },
	}
	s.runUnavailable(2 * time.Second)
	want(t, rs, "unavailable-get", StatusPass)
}
