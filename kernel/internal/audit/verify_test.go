package audit

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// appendN 追加 n 条记录（时钟每次推进 1ms）并返回它们。
func appendN(t *testing.T, l *Log, clk *fakeClock, n int) []Record {
	t.Helper()
	var out []Record
	for i := 1; i <= n; i++ {
		clk.Advance(time.Millisecond)
		rec, err := l.Append(context.Background(), Entry{
			Actor: "kernel", Action: "kernel.start", Payload: map[string]any{"i": i, "note": "orig"},
		})
		if err != nil {
			t.Fatalf("Append #%d: %v", i, err)
		}
		out = append(out, rec)
	}
	return out
}

// dropTriggers 删除 audit_log 上的全部触发器，模拟能直接改写数据库文件的攻击者。
func dropTriggers(t *testing.T, st *store.Store) {
	t.Helper()
	for _, name := range []string{"audit_log_no_update", "audit_log_no_delete", "audit_log_no_overwrite"} {
		execW(t, st, `DROP TRIGGER `+name)
	}
}

// wantVerifyErr 断言 err 是 *VerifyError 且满足 ErrChainInvalid，并核对第一个出错的 seq、期望 seq 与原因。
func wantVerifyErr(t *testing.T, err error, seq, expected int64, reason VerifyReason) {
	t.Helper()
	if !errors.Is(err, ErrChainInvalid) {
		t.Fatalf("err = %v，期望 errors.Is(err, ErrChainInvalid)", err)
	}
	var ve *VerifyError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v（%T），期望能 errors.As 成 *VerifyError", err, err)
	}
	if ve.Seq != seq || ve.ExpectedSeq != expected || ve.Reason != reason {
		t.Fatalf("VerifyError = {Seq:%d ExpectedSeq:%d Reason:%s}，期望 {Seq:%d ExpectedSeq:%d Reason:%s}",
			ve.Seq, ve.ExpectedSeq, ve.Reason, seq, expected, reason)
	}
}

func zeroHash() []byte { return make([]byte, HashSize) }

func TestVerifyEmptyChain(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newLog(t, 100)
	res, err := l.Verify(ctx)
	if err != nil {
		t.Fatalf("空链 Verify: %v", err)
	}
	if res.Records != 0 || res.HeadSeq != 0 || !bytes.Equal(res.HeadHash, zeroHash()) {
		t.Fatalf("空链结果 = %+v，期望 0 条、链尾 (0, 32 个零字节)", res)
	}
	seq, hash, err := l.Head(ctx)
	if err != nil || seq != 0 || !bytes.Equal(hash, zeroHash()) {
		t.Fatalf("空链 Head = (%d, %x, %v)，期望 (0, 32 个零字节, nil)", seq, hash, err)
	}
}

func TestVerifyValidChainAndHead(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 1_000)
	recs := appendN(t, l, clk, 5)
	last := recs[len(recs)-1]

	res, err := l.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Records != 5 || res.HeadSeq != last.Seq || !bytes.Equal(res.HeadHash, last.Hash) {
		t.Fatalf("结果 = %+v，期望 5 条、链尾 (%d, %x)", res, last.Seq, last.Hash)
	}
	seq, hash, err := l.Head(ctx)
	if err != nil || seq != res.HeadSeq || !bytes.Equal(hash, res.HeadHash) {
		t.Fatalf("Head = (%d, %x, %v)，期望与无并发写入时 Verify 的链尾一致 (%d, %x)", seq, hash, err, res.HeadSeq, res.HeadHash)
	}
	checkChain(t, loadRows(t, st.DB())) // 与实现无关的独立校验循环交叉确认

	// 追加后链尾前进，Verify 仍通过。
	more := appendN(t, l, clk, 2)
	res, err = l.Verify(ctx)
	if err != nil || res.Records != 7 || res.HeadSeq != 7 || !bytes.Equal(res.HeadHash, more[1].Hash) {
		t.Fatalf("追加后 Verify = (%+v, %v)", res, err)
	}
}

// 逐一篡改某一列、破坏 seq 连续性：Verify 必须报出第一个出错的 seq 与最贴近根因的原因，并返回零值结果。
func TestVerifyDetectsTampering(t *testing.T) {
	ff := bytes.Repeat([]byte{0xff}, HashSize)
	cases := []struct {
		name    string
		sql     string
		args    []any
		wantSeq int64
		wantExp int64 // 0 表示与 wantSeq 相同
		wantWhy VerifyReason
	}{
		{name: "payload", sql: `UPDATE audit_log SET payload = ? WHERE seq = 3`, args: []any{[]byte(`{"evil":true}`)}, wantSeq: 3, wantWhy: ReasonHashMismatch},
		{name: "actor", sql: `UPDATE audit_log SET actor = 'user' WHERE seq = 3`, wantSeq: 3, wantWhy: ReasonHashMismatch},
		{name: "action", sql: `UPDATE audit_log SET action = 'kernel.stop' WHERE seq = 3`, wantSeq: 3, wantWhy: ReasonHashMismatch},
		{name: "ts_ns", sql: `UPDATE audit_log SET ts_ns = ts_ns + 1 WHERE seq = 3`, wantSeq: 3, wantWhy: ReasonHashMismatch},
		{name: "hash", sql: `UPDATE audit_log SET hash = ? WHERE seq = 3`, args: []any{ff}, wantSeq: 3, wantWhy: ReasonHashMismatch},
		{name: "hash长度不对", sql: `UPDATE audit_log SET hash = x'00' WHERE seq = 3`, wantSeq: 3, wantWhy: ReasonHashMismatch},
		{name: "prev_hash", sql: `UPDATE audit_log SET prev_hash = ? WHERE seq = 3`, args: []any{ff}, wantSeq: 3, wantWhy: ReasonPrevHashMismatch},
		{name: "prev_hash长度不对", sql: `UPDATE audit_log SET prev_hash = x'00' WHERE seq = 3`, wantSeq: 3, wantWhy: ReasonPrevHashMismatch},
		{name: "首条prev_hash不是全零", sql: `UPDATE audit_log SET prev_hash = ? WHERE seq = 1`, args: []any{ff}, wantSeq: 1, wantWhy: ReasonPrevHashMismatch},
		{name: "ts_ns被改成文本", sql: `UPDATE audit_log SET ts_ns = 'abc' WHERE seq = 3`, wantSeq: 3, wantWhy: ReasonMalformedRow},
		{name: "payload被改成整数", sql: `UPDATE audit_log SET payload = 7 WHERE seq = 3`, wantSeq: 3, wantWhy: ReasonMalformedRow},
		{name: "删除中间一行", sql: `DELETE FROM audit_log WHERE seq = 3`, wantSeq: 4, wantExp: 3, wantWhy: ReasonSeqGap},
		{name: "删除首行", sql: `DELETE FROM audit_log WHERE seq = 1`, wantSeq: 2, wantExp: 1, wantWhy: ReasonSeqGap},
		{name: "链尾seq跳号", sql: `UPDATE audit_log SET seq = 9 WHERE seq = 5`, wantSeq: 9, wantExp: 5, wantWhy: ReasonSeqGap},
		{name: "首行seq为负", sql: `UPDATE audit_log SET seq = -1 WHERE seq = 1`, wantSeq: -1, wantExp: 1, wantWhy: ReasonSeqGap},
		{name: "多处篡改报告最小的seq", sql: `UPDATE audit_log SET payload = x'7b7d' WHERE seq IN (2, 4)`, wantSeq: 2, wantWhy: ReasonHashMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, st, clk := newLog(t, 1_000)
			appendN(t, l, clk, 5)
			dropTriggers(t, st)
			execW(t, st, tc.sql, tc.args...)
			res, err := l.Verify(context.Background())
			exp := tc.wantExp
			if exp == 0 {
				exp = tc.wantSeq
			}
			wantVerifyErr(t, err, tc.wantSeq, exp, tc.wantWhy)
			if res.Records != 0 || res.HeadSeq != 0 || res.HeadHash != nil {
				t.Fatalf("出错时 VerifyResult = %+v，期望零值（不得当作锚点）", res)
			}
		})
	}
}

// 篡改后重算被改行自己的 hash：该行本身自洽，但下一行的 prev_hash 对不上，在下一行被发现。
func TestVerifyDetectsSingleRowRewriteWithRecomputedHash(t *testing.T) {
	l, st, clk := newLog(t, 1_000)
	appendN(t, l, clk, 5)
	dropTriggers(t, st)
	rewriteFrom(t, st, 3, false)
	_, err := l.Verify(context.Background())
	wantVerifyErr(t, err, 4, 4, ReasonPrevHashMismatch)
}

// 篡改错误信息不回显列的值（payload 可能含调用方数据）。
func TestVerifyErrorDoesNotEchoValues(t *testing.T) {
	l, st, clk := newLog(t, 1_000)
	appendN(t, l, clk, 3)
	dropTriggers(t, st)
	execW(t, st, `UPDATE audit_log SET payload = ?, actor = 'leak-actor-xyz' WHERE seq = 2`, []byte(`{"v":"leak-payload-xyz"}`))
	_, err := l.Verify(context.Background())
	wantVerifyErr(t, err, 2, 2, ReasonHashMismatch)
	for _, bad := range []string{"leak-payload-xyz", "leak-actor-xyz"} {
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("错误信息 %q 含列的值 %q", err.Error(), bad)
		}
	}
	if !strings.Contains(err.Error(), "seq=2") || !strings.Contains(err.Error(), string(ReasonHashMismatch)) {
		t.Fatalf("错误信息 %q 应含 seq 与原因", err.Error())
	}
}

// rewriteFrom 把第 seq 行的 payload 改成别的内容并重算 hash；throughEnd 为 true 时同时把其后整段后缀的
// prev_hash 与 hash 一致地重算（模拟能改写库文件、知道哈希定义的攻击者）。
func rewriteFrom(t *testing.T, st *store.Store, seq int64, throughEnd bool) {
	t.Helper()
	rows := loadRows(t, st.DB())
	for i := range rows {
		r := &rows[i]
		if r.Seq < seq {
			continue
		}
		if r.Seq == seq {
			r.Payload = []byte(`{"evil":true}`)
		} else if !throughEnd {
			break
		}
		if i > 0 {
			r.PrevHash = rows[i-1].Hash
		}
		h := computeHash(r.Seq, r.TsNs, r.Actor, r.Action, r.Payload, r.PrevHash)
		r.Hash = h[:]
		execW(t, st, `UPDATE audit_log SET payload = ?, prev_hash = ?, hash = ? WHERE seq = ?`, r.Payload, r.PrevHash, r.Hash, r.Seq)
	}
}

// 已知边界：库内哈希链无法发现末尾整体截断，也无法发现从某行起一致重算的整段后缀；
// 外部保存的链尾锚点（Head）与当前链尾比对才能发现。该测试把边界固定下来，使文档声明有据可依。
func TestVerifyKnownBoundaryTruncationAndSuffixRewrite(t *testing.T) {
	ctx := context.Background()
	t.Run("末尾整体截断", func(t *testing.T) {
		l, st, clk := newLog(t, 1_000)
		appendN(t, l, clk, 5)
		anchorSeq, anchorHash, err := l.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dropTriggers(t, st)
		execW(t, st, `DELETE FROM audit_log WHERE seq > 3`)
		res, err := l.Verify(ctx)
		if err != nil {
			t.Fatalf("截断后的前缀仍是合法的链，Verify 应通过（这是文档声明的已知边界）：%v", err)
		}
		if res.Records != 3 || res.HeadSeq != 3 {
			t.Fatalf("结果 = %+v，期望 3 条", res)
		}
		headSeq, headHash, err := l.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if headSeq == anchorSeq || bytes.Equal(headHash, anchorHash) {
			t.Fatalf("Head = (%d, %x) 与截断前保存的锚点 (%d, %x) 相同，无法比对出截断", headSeq, headHash, anchorSeq, anchorHash)
		}
	})
	t.Run("整段后缀一致重算", func(t *testing.T) {
		l, st, clk := newLog(t, 1_000)
		appendN(t, l, clk, 5)
		anchorSeq, anchorHash, err := l.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dropTriggers(t, st)
		rewriteFrom(t, st, 3, true)
		res, err := l.Verify(ctx)
		if err != nil {
			t.Fatalf("一致重算后的链自洽，Verify 应通过（已知边界）：%v", err)
		}
		if res.HeadSeq != anchorSeq || bytes.Equal(res.HeadHash, anchorHash) {
			t.Fatalf("链尾 = (%d, %x)，期望 seq 不变 %d 但 hash 与锚点 %x 不同", res.HeadSeq, res.HeadHash, anchorSeq, anchorHash)
		}
	})
}

func TestHeadRefusesCorruptTail(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 1_000)
	appendN(t, l, clk, 2)
	dropTriggers(t, st)
	execW(t, st, `UPDATE audit_log SET hash = x'00' WHERE seq = 2`)
	if _, _, err := l.Head(ctx); !errors.Is(err, ErrCorruptTail) {
		t.Fatalf("Head err = %v，期望 ErrCorruptTail（未知不等于空链）", err)
	}
	_, err := l.Verify(ctx)
	wantVerifyErr(t, err, 2, 2, ReasonHashMismatch)
}

func TestVerifyAndHeadHonourContext(t *testing.T) {
	l, _, clk := newLog(t, 1_000)
	appendN(t, l, clk, 5)

	t.Run("调用前已取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := l.Verify(ctx); err == nil || errors.Is(err, ErrChainInvalid) {
			t.Fatalf("Verify err = %v，期望非链校验失败的普通错误", err)
		}
		if _, _, err := l.Head(ctx); err == nil {
			t.Fatal("Head 在已取消的 ctx 上应返回错误")
		}
	})

	// 流式读取中途取消：不得拿着部分结果报“通过”。
	t.Run("读取中途取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		l.verifyRowHook = func(seq int64) {
			if seq == 2 {
				cancel()
			}
		}
		defer func() { l.verifyRowHook = nil }()
		res, err := l.Verify(ctx)
		if err == nil {
			t.Fatalf("中途取消后 Verify 返回成功 %+v，期望错误", res)
		}
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrChainInvalid) {
			t.Fatalf("err = %v，期望包装 context.Canceled 且不是链校验失败", err)
		}
		if res.Records != 0 || res.HeadHash != nil {
			t.Fatalf("出错时 VerifyResult = %+v，期望零值", res)
		}
	})
}
