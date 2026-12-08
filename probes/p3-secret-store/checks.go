package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"
)

// suite 在一个候选的 Store 上运行检查项，每个结果经 emit 输出。
type suite struct {
	cand      Candidate
	mode      string
	marker    string
	opTimeout time.Duration
	emit      func(Result)
}

func (s *suite) res(check string, st Status, format string, a ...any) {
	s.emit(Result{Candidate: s.cand.ID, Mode: s.mode, Check: check, Status: st, Detail: fmt.Sprintf(format, a...)})
}

func (s *suite) harness(check string, format string, a ...any) {
	s.emit(Result{Candidate: s.cand.ID, Mode: s.mode, Check: check, Status: StatusFail, Detail: fmt.Sprintf(format, a...), Harness: true})
}

// buildCGO 返回本二进制构建时的 CGO_ENABLED 设置（来自 debug.ReadBuildInfo）。
func buildCGO() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, kv := range bi.Settings {
			if kv.Key == "CGO_ENABLED" {
				return kv.Value
			}
		}
	}
	return "?"
}

func (s *suite) checkCGO() {
	if v := buildCGO(); v == "0" {
		s.res("cgo-off", StatusPass, "本二进制以 CGO_ENABLED=0 构建并运行")
	} else {
		s.res("cgo-off", StatusFail, "CGO_ENABLED=%s：本次实测不满足“纯 Go、无 CGO”前提，结果无效", v)
	}
}

// open 在超时内打开候选。ok=false 时已经输出了结果。
func (s *suite) open() (Store, string, bool) {
	type opened struct {
		st   Store
		info string
	}
	o, el, err := callTimeout(s.opTimeout, func() (opened, error) {
		st, info, err := s.cand.Open(context.Background())
		return opened{st, info}, err
	})
	var un *UnsupportedError
	switch {
	case err == nil:
		s.res("avail", StatusPass, "已打开（%s，%s）", shorten(o.info, 200), el.Round(time.Millisecond))
		return o.st, o.info, true
	case errors.As(err, &un):
		s.res("avail", StatusFail, "不满足约束：%s", shorten(un.Reason, 300))
	case isTimeout(err):
		s.res("avail", StatusFail, "打开时挂起：%v", err)
	default:
		s.res("avail", StatusFail, "打开失败（%s）：%s", el.Round(time.Millisecond), shorten(err.Error(), 300))
	}
	return nil, "", false
}

// ---- normal 模式 ----

func (s *suite) runNormal(st Store) {
	ts := newTrackedStore(st, s.opTimeout)
	defer s.cleanup(ts)

	s.checkMissing(ts)
	if ts.hung {
		return
	}
	s.checkCRUD(ts)
	if ts.hung {
		return
	}
	s.checkSizes(ts)
	if ts.hung {
		return
	}
	s.checkNames(ts)
	s.checkValues(ts)
	s.checkLoad(ts)
	s.checkErrorLeak(ts)
}

// get 返回值与是否“存在”的三态结果，便于断言。
// hasSentinel 报告 locked 准备阶段是否已经经候选 id 自己的接口写入了哨兵条目（P3_SENTINEL 是逗号分隔的候选 ID）。
func hasSentinel(id string) bool {
	for _, p := range strings.Split(os.Getenv(envSentinel), ",") {
		if p != "" && p == id {
			return true
		}
	}
	return false
}

func notFound(err error) bool { return errors.Is(err, ErrNotFound) }

func (s *suite) checkMissing(ts *trackedStore) {
	const missing = AccountPrefix + "never-written"
	v, err := ts.Get(missing)
	switch {
	case notFound(err):
		s.res("get-missing", StatusPass, "读不存在的条目得到可区分的“不存在”错误：%s", shorten(err.Error(), 200))
	case err == nil:
		s.res("get-missing", StatusFail, "读不存在的条目没有报错（返回 %d 字节），无法与“存在”区分", len(v))
	case isTimeout(err):
		s.res("get-missing", StatusFail, "读不存在的条目挂起：%v", err)
	default:
		s.res("get-missing", StatusFail, "读不存在的条目返回的错误与“不存在”无法区分：%s", shorten(err.Error(), 300))
	}
}

func (s *suite) checkCRUD(ts *trackedStore) {
	v1 := makeValue(s.marker, 64)
	v2 := append(makeValue(s.marker, 48), "-overwritten"...)
	step := func(name string, err error) bool {
		if err != nil {
			s.res("crud", StatusFail, "%s 失败：%s", name, shorten(err.Error(), 300))
			return false
		}
		return true
	}
	if !step("写入", ts.Set(accCRUD, v1)) {
		return
	}
	got, err := ts.Get(accCRUD)
	if !step("读取", err) {
		return
	}
	if !bytes.Equal(got, v1) {
		s.res("crud", StatusFail, "读取结果与写入不一致（写 %d 字节，读 %d 字节）", len(v1), len(got))
		return
	}
	if !step("覆盖写入", ts.Set(accCRUD, v2)) {
		return
	}
	got, err = ts.Get(accCRUD)
	if !step("覆盖后读取", err) {
		return
	}
	if !bytes.Equal(got, v2) {
		s.res("crud", StatusFail, "覆盖后读到的不是新值（读 %d 字节，期望 %d 字节）", len(got), len(v2))
		return
	}
	if !step("删除", ts.Delete(accCRUD)) {
		return
	}
	if _, err = ts.Get(accCRUD); !notFound(err) {
		s.res("crud", StatusFail, "删除后读取没有得到“不存在”错误：%v", errOrNil(err))
		return
	}
	s.res("crud", StatusPass, "写入、读取、覆盖、删除、删除后读取不存在均正确")

	// 删除不存在的条目：不同库行为不同，只记录。
	switch err := ts.Delete(accCRUD); {
	case err == nil:
		s.res("delete-missing", StatusInfo, "删除不存在的条目返回 nil（静默成功）")
	case notFound(err):
		s.res("delete-missing", StatusInfo, "删除不存在的条目返回“不存在”错误")
	default:
		s.res("delete-missing", StatusInfo, "删除不存在的条目返回其他错误：%s", shorten(err.Error(), 200))
	}
}

func which(got, a, b []byte) string {
	switch {
	case bytes.Equal(got, a):
		return "A 的值"
	case bytes.Equal(got, b):
		return "B 的值"
	}
	return "其他值"
}

func errOrNil(err error) string {
	if err == nil {
		return "nil（无错误）"
	}
	return shorten(err.Error(), 200)
}

// sizeLadder 是值大小阶梯（字节）：2048 与 4096 是必测项，其余用来摸出上限（Windows 凭据 blob 上限是 2560 字节）。
var sizeLadder = []int{1024, 2048, 2559, 2560, 2561, 3072, 4096, 8192, 16384, 65536}

// trySize 写入 n 字节再读回比对；ok=false 时 msg 说明原因。
func (s *suite) trySize(ts *trackedStore, n int) (ok bool, msg string) {
	want := makeValue(s.marker, n)
	if err := ts.Set(accSize, want); err != nil {
		return false, "写入失败：" + shorten(err.Error(), 160)
	}
	got, err := ts.Get(accSize)
	if err != nil {
		return false, "读取失败：" + shorten(err.Error(), 160)
	}
	if !bytes.Equal(got, want) {
		return false, fmt.Sprintf("读回 %d 字节与写入不一致", len(got))
	}
	return true, ""
}

func (s *suite) checkSizes(ts *trackedStore) {
	type outcome struct {
		size int
		ok   bool
		msg  string
	}
	var outs []outcome
	for _, n := range sizeLadder {
		ok, msg := s.trySize(ts, n)
		outs = append(outs, outcome{n, ok, msg})
		if ts.hung {
			s.res("size-limit", StatusFail, "%d 字节时挂起，后续大小未测", n)
			return
		}
	}
	for _, o := range outs {
		if o.size == 2048 || o.size == 4096 {
			name := map[int]string{2048: "size-2KiB", 4096: "size-4KiB"}[o.size]
			if o.ok {
				s.res(name, StatusPass, "%d 字节写入、读回一致", o.size)
			} else {
				s.res(name, StatusFail, "%d 字节：%s", o.size, o.msg)
			}
		}
	}
	var parts []string
	lo, hi := 0, 0 // lo：第一个失败之前最大的成功值；hi：第一个失败值
	for _, o := range outs {
		if o.ok {
			parts = append(parts, fmt.Sprintf("%d✓", o.size))
			if hi == 0 {
				lo = o.size
			}
		} else {
			parts = append(parts, fmt.Sprintf("%d✗（%s）", o.size, o.msg))
			if hi == 0 {
				hi = o.size
			}
		}
	}
	exact := ""
	if lo > 0 && hi > lo {
		// 在 (lo, hi) 之间二分，摸出精确上限（假定上限单调：小于它都成功，大于它都失败）。
		a, b := lo, hi
		for b-a > 1 && !ts.hung {
			mid := (a + b) / 2
			if ok, _ := s.trySize(ts, mid); ok {
				a = mid
			} else {
				b = mid
			}
		}
		exact = fmt.Sprintf("；二分得到精确上限 %d 字节（%d 成功，%d 失败）", a, a, a+1)
	}
	s.res("size-limit", StatusInfo, "阶梯实测（字节）：%s%s", strings.Join(parts, "，"), exact)
}

func (s *suite) checkNames(ts *trackedStore) {
	for _, c := range nameCases {
		check := "name-" + c.ID
		want := makeValue(s.marker, 40)
		if err := ts.Set(c.Account, want); err != nil {
			s.res(check, StatusFail, "写入失败：%s", shorten(err.Error(), 240))
			continue
		}
		got, err := ts.Get(c.Account)
		switch {
		case err != nil:
			s.res(check, StatusFail, "读取失败：%s", shorten(err.Error(), 240))
		case !bytes.Equal(got, want):
			s.res(check, StatusFail, "读回的值与写入不一致")
		default:
			if err := ts.Delete(c.Account); err != nil {
				s.res(check, StatusFail, "删除失败：%s", shorten(err.Error(), 240))
			} else if _, err := ts.Get(c.Account); !notFound(err) {
				s.res(check, StatusFail, "删除后仍读到条目或错误不可区分：%s", errOrNil(err))
			} else {
				s.res(check, StatusPass, "条目名 %q 往返、删除均正确", shorten(c.Account, 60))
			}
		}
		if ts.hung {
			return
		}
	}
}

func (s *suite) checkValues(ts *trackedStore) {
	// 条目名大小写：Windows 凭据名不区分大小写，其他平台通常区分；只记录。
	a, b := makeValue(s.marker, 30), append(makeValue(s.marker, 30), 'B')
	if ts.Set(accCaseA, a) == nil && ts.Set(accCaseB, b) == nil {
		ga, ea := ts.Get(accCaseA)
		gb, eb := ts.Get(accCaseB)
		switch {
		case ea != nil || eb != nil:
			s.res("name-case", StatusInfo, "大小写不同的两个条目读取出错：%v / %v", errOrNil(ea), errOrNil(eb))
		case bytes.Equal(ga, a) && bytes.Equal(gb, b):
			s.res("name-case", StatusInfo, "条目名区分大小写（两个条目互不覆盖）")
		default:
			s.res("name-case", StatusInfo, "条目名不区分大小写：只差大小写的两个名字不是各读各的（读 %s 得到 %s，读 %s 得到 %s）", shorten(accCaseA, 40), which(ga, a, b), shorten(accCaseB, 40), which(gb, a, b))
		}
	} else {
		s.res("name-case", StatusInfo, "写入大小写对照条目失败")
	}

	utf8v := append(makeValue(s.marker, 20), []byte("-密钥-中文-値-🔑")...)
	if err := ts.Set(accUTF8, utf8v); err != nil {
		s.res("value-utf8", StatusFail, "写入含中文 / 表情的值失败：%s", shorten(err.Error(), 240))
	} else if got, err := ts.Get(accUTF8); err != nil || !bytes.Equal(got, utf8v) {
		s.res("value-utf8", StatusFail, "含中文 / 表情的值读回不一致：%v", errOrNil(err))
	} else {
		s.res("value-utf8", StatusPass, "含中文与表情的值往返一致")
	}

	bin := makeValue(s.marker, 12)
	for i := 0; i < 256; i++ {
		bin = append(bin, byte(i))
	}
	if err := ts.Set(accBinary, bin); err != nil {
		s.res("value-binary", StatusInfo, "含全部 256 种字节的值写入失败：%s", shorten(err.Error(), 200))
	} else if got, err := ts.Get(accBinary); err != nil {
		s.res("value-binary", StatusInfo, "含全部 256 种字节的值读取失败：%s", shorten(err.Error(), 200))
	} else if bytes.Equal(got, bin) {
		s.res("value-binary", StatusInfo, "含全部 256 种字节的二进制值往返一致")
	} else {
		s.res("value-binary", StatusInfo, "二进制值读回不一致（写 %d 字节，读 %d 字节）：值须先编码成文本再存", len(bin), len(got))
	}
}

// checkLoad 连续写读删 loadCount 个条目，既测稳定性，也为父进程的命令行采样提供足够长的窗口。
func (s *suite) checkLoad(ts *trackedStore) {
	start := time.Now()
	bad := 0
	for i := 0; i < loadCount; i++ {
		acc := fmt.Sprintf("%s%d", accLoad, i)
		want := makeValue(s.marker, 1024)
		if ts.Set(acc, want) != nil {
			bad++
			continue
		}
		if got, err := ts.Get(acc); err != nil || !bytes.Equal(got, want) {
			bad++
		}
		if ts.Delete(acc) != nil {
			bad++
		}
		if ts.hung {
			break
		}
	}
	el := time.Since(start)
	st := StatusPass
	if bad > 0 {
		st = StatusFail
	}
	s.res("load", st, "%d 轮写读删（1 KiB 值），失败 %d 次，总耗时 %s（平均 %s/轮）", loadCount, bad, el.Round(time.Millisecond), (el / loadCount).Round(time.Millisecond))
}

func (s *suite) checkErrorLeak(ts *trackedStore) {
	for _, e := range ts.errs {
		if n, ok := containsLeak(e, s.marker); ok {
			s.res("leak-errors", StatusFail, "库返回的错误信息里含有密钥值（匹配 %q）：%s", shorten(n, 20), shorten(e, 120))
			return
		}
	}
	s.res("leak-errors", StatusPass, "本次全部 %d 个错误信息里都没有密钥值", len(ts.errs))
}

// purge 删除 account 下的条目并确认已不存在。条目名在某些平台不区分大小写（Windows 凭据管理器），
// 只差大小写的两个名字可能各占一条、而查找会命中其中任何一条，所以反复“删除直到读不到”，最多 maxPurgeRounds 轮。
const maxPurgeRounds = 4

func purge(ts *trackedStore, acc string) (rounds int, err error) {
	for rounds = 0; rounds < maxPurgeRounds; rounds++ {
		_, gerr := ts.Get(acc)
		if notFound(gerr) {
			return rounds, nil
		}
		if isTimeout(gerr) {
			return rounds, gerr
		}
		if derr := ts.Delete(acc); derr != nil && !notFound(derr) {
			return rounds, derr
		}
	}
	if _, gerr := ts.Get(acc); !notFound(gerr) {
		return rounds, fmt.Errorf("删除 %d 轮后仍存在或无法确认：%s", rounds, errOrNil(gerr))
	}
	return rounds, nil
}

// cleanup 删除本进程写入过的全部条目并确认已不存在；失败是探针自身的问题（Harness）。
func (s *suite) cleanup(ts *trackedStore) {
	if ts.hung {
		s.res("cleanup", StatusSkip, "密钥库已挂起，本进程内不再清理，交给最后的 sweep")
		return
	}
	left := 0
	for acc := range ts.written {
		if _, err := purge(ts, acc); err != nil {
			s.harness("cleanup", "清理 %q 失败：%s", shorten(acc, 60), shorten(err.Error(), 200))
			left++
		}
	}
	if left == 0 {
		s.res("cleanup", StatusPass, "本进程写入的 %d 个条目名已全部删除并确认不存在", len(ts.written))
	}
}

// ---- sweep 模式：按固定清单清理任何可能的残留 ----

func (s *suite) runSweep(st Store) {
	ts := newTrackedStore(st, s.opTimeout)
	removed, bad := 0, 0
	for _, acc := range allAccounts() {
		rounds, err := purge(ts, acc)
		if err != nil {
			s.harness("sweep", "清理 %q 失败：%s", shorten(acc, 60), shorten(err.Error(), 200))
			bad++
			if isTimeout(err) {
				return
			}
			continue
		}
		if rounds > 0 {
			removed++
		}
	}
	if bad == 0 {
		s.res("sweep", StatusPass, "已按固定清单检查 %d 个条目名，清理残留 %d 个，现无任何残留", len(allAccounts()), removed)
	}
}

// ---- nobus / locked 模式：密钥库不可用时的行为 ----

// 快速失败的上限：超过它仍然只是“慢速失败”，超过单次超时则是挂起。
const fastFailLimit = 5 * time.Second

func (s *suite) runUnavailable(hangLimit time.Duration) {
	var st Store
	// 打开 + 写入 + 读取三步各自计时分类；打开失败本身就是“快速返回错误”的一种。
	_, el, err := callTimeout(hangLimit, func() (struct{}, error) {
		o, _, err := s.cand.Open(context.Background())
		if err == nil {
			st = o
		}
		return struct{}{}, err
	})
	var un *UnsupportedError
	switch {
	case errors.As(err, &un):
		s.res("unavailable", StatusSkip, "候选在本平台没有可用实现：%s", shorten(un.Reason, 200))
		return
	case err != nil:
		s.classify("unavailable-open", err, el, hangLimit)
		return
	}
	defer st.Close() //nolint:errcheck
	el, err = withTimeout(hangLimit, func() error { return st.Set(accUnavail, makeValue(s.marker, 64)) })
	if err == nil {
		s.res("unavailable-set", StatusInfo, "意外成功：不可用环境里写入成功（%s），说明库找到了某个可用存储", el.Round(time.Millisecond))
		_ = st.Delete(accUnavail)
		return
	}
	s.classify("unavailable-set", err, el, hangLimit)
	// 写入挂起时读取仍单独计时：每个调用的挂起 / 快速失败是独立的发现。
	v, el, err := callTimeout(hangLimit, func() ([]byte, error) { return st.Get(accUnavail) })
	sentinel := s.mode == "locked" && hasSentinel(s.cand.ID)
	switch {
	case err == nil && sentinel:
		s.res("unavailable-get", StatusInfo, "锁定的库里读到了哨兵条目（%d 字节，%s）：说明读取不需要解锁", len(v), el.Round(time.Millisecond))
	case err == nil:
		s.res("unavailable-get", StatusInfo, "意外成功：不可用环境里读取成功（%s）", el.Round(time.Millisecond))
	case sentinel && notFound(err):
		// 条目确实存在（准备阶段写过），却报告“不存在”：上层会把“被锁定”误判成“没有这个密钥”。
		s.res("unavailable-get", StatusFail, "哨兵条目确实存在，库却报告“不存在”（%s）：%s", el.Round(time.Millisecond), shorten(err.Error(), 200))
	default:
		s.classify("unavailable-get", err, el, hangLimit)
	}
}

// classify 把一次失败的调用归类：快速返回错误（PASS）/ 慢速失败（FAIL）/ 挂起（FAIL）。
func (s *suite) classify(check string, err error, el, hangLimit time.Duration) {
	switch {
	case isTimeout(err):
		s.res(check, StatusFail, "挂起：%s 内没有返回（已强制放弃）", hangLimit)
	case el <= fastFailLimit:
		s.res(check, StatusPass, "快速返回错误（%s）：%s", el.Round(time.Millisecond), shorten(err.Error(), 240))
	default:
		s.res(check, StatusFail, "慢速失败（%s，超过 %s）：%s", el.Round(time.Millisecond), fastFailLimit, shorten(err.Error(), 240))
	}
}
