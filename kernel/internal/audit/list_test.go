package audit

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

func seqsOf(recs []Record) []int64 {
	out := []int64{}
	for _, r := range recs {
		out = append(out, r.Seq)
	}
	return out
}

func TestListEmptyChain(t *testing.T) {
	l, _, _ := newLog(t, 100)
	for _, desc := range []bool{false, true} {
		got, err := l.List(context.Background(), 0, 10, desc)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("空链 List(desc=%v) = %v, %v，期望非 nil 的空切片", desc, got, err)
		}
	}
}

func TestListOrderingAndPaging(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 1_000)
	recs := appendN(t, l, clk, 7)

	cases := []struct {
		name  string
		after int64
		limit int
		desc  bool
		want  []int64
	}{
		{"升序从链头", 0, 3, false, []int64{1, 2, 3}},
		{"升序游标", 3, 3, false, []int64{4, 5, 6}},
		{"升序到链尾不足一页", 5, 10, false, []int64{6, 7}},
		{"升序游标等于链尾", 7, 10, false, []int64{}},
		{"升序游标超过链尾", 99, 10, false, []int64{}},
		{"升序 limit=1", 0, 1, false, []int64{1}},
		{"升序 limit 大于总数", 0, 100, false, []int64{1, 2, 3, 4, 5, 6, 7}},
		{"降序取最新", 0, 3, true, []int64{7, 6, 5}},
		{"降序忽略 afterSeq", 5, 3, true, []int64{7, 6, 5}},
		{"降序 afterSeq 超过链尾也忽略", 99, 2, true, []int64{7, 6}},
		{"降序 limit 大于总数", 0, 100, true, []int64{7, 6, 5, 4, 3, 2, 1}},
	}
	for _, c := range cases {
		got, err := l.List(ctx, c.after, c.limit, c.desc)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !reflect.DeepEqual(seqsOf(got), c.want) {
			t.Errorf("%s: seq = %v，期望 %v", c.name, seqsOf(got), c.want)
		}
	}

	// 字段与写入时返回的记录逐字节一致，且与直接读库的结果一致。
	got, err := l.List(ctx, 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range got {
		w := recs[i]
		if r.Seq != w.Seq || r.TsNs != w.TsNs || r.Actor != w.Actor || r.Action != w.Action ||
			!bytes.Equal(r.Payload, w.Payload) || !bytes.Equal(r.PrevHash, w.PrevHash) || !bytes.Equal(r.Hash, w.Hash) {
			t.Fatalf("seq=%d 的记录与写入时不一致: %+v vs %+v", r.Seq, r, w)
		}
	}
	if !reflect.DeepEqual(got, loadRows(t, st.DB())) {
		t.Fatalf("List 结果与直接读库不一致")
	}
	// 翻页拼起来等于整条链。
	var paged []Record
	var after int64
	for {
		page, err := l.List(ctx, after, 3, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		paged = append(paged, page...)
		after = page[len(page)-1].Seq
	}
	if !reflect.DeepEqual(paged, got) {
		t.Fatalf("分页拼接 %v 与整体读取 %v 不一致", seqsOf(paged), seqsOf(got))
	}
}

// List 只读：不追加、不改变链尾，读完整条链仍然校验通过。
func TestListIsReadOnly(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 1_000)
	appendN(t, l, clk, 3)
	before := rowCount(t, st.DB())
	if _, err := l.List(ctx, 0, 10, true); err != nil {
		t.Fatal(err)
	}
	if after := rowCount(t, st.DB()); after != before {
		t.Fatalf("List 改变了行数: %d → %d", before, after)
	}
	if res, err := l.Verify(ctx); err != nil || res.Records != 3 {
		t.Fatalf("List 之后 Verify = %+v, %v", res, err)
	}
}

func TestListInvalidArguments(t *testing.T) {
	l, _, clk := newLog(t, 1_000)
	appendN(t, l, clk, 2)
	for _, c := range []struct {
		name  string
		after int64
		limit int
		desc  bool
	}{
		{"afterSeq 为负", -1, 5, false},
		{"降序时 afterSeq 为负同样拒绝", -1, 5, true},
		{"limit 为 0", 0, 0, false},
		{"limit 为负", 0, -1, false},
		{"降序 limit 为 0", 0, 0, true},
	} {
		got, err := l.List(context.Background(), c.after, c.limit, c.desc)
		if !errors.Is(err, ErrInvalidQuery) || got != nil {
			t.Errorf("%s: List = %v, %v，期望 ErrInvalidQuery 且无结果", c.name, got, err)
		}
	}
}

func TestListContextCanceled(t *testing.T) {
	l, _, clk := newLog(t, 1_000)
	appendN(t, l, clk, 3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := l.List(ctx, 0, 10, false)
	if !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("已取消的 ctx: List = %v, %v，期望 context.Canceled 且无结果", got, err)
	}
}

// 读到不可信的行是“未知”，必须报错，不能跳过它或返回部分页。
func TestListCorruptRowFailsClosed(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		sql  string
	}{
		{"hash 长度不对", `UPDATE audit_log SET hash = x'0102' WHERE seq = 2`},
		{"prev_hash 长度不对", `UPDATE audit_log SET prev_hash = x'' WHERE seq = 2`},
		{"ts_ns 不是整数", `UPDATE audit_log SET ts_ns = 'abc' WHERE seq = 2`},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, st, clk := newLog(t, 1_000)
			appendN(t, l, clk, 3)
			dropTriggers(t, st)
			if err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
				_, err := tx.ExecContext(ctx, c.sql)
				return err
			}); err != nil {
				t.Fatalf("构造损坏行: %v", err)
			}
			for _, desc := range []bool{false, true} {
				got, err := l.List(ctx, 0, 10, desc)
				if !errors.Is(err, ErrCorruptRow) || got != nil {
					t.Fatalf("desc=%v: List = %v, %v，期望 ErrCorruptRow 且无结果", desc, got, err)
				}
			}
			// 页内不含损坏行时仍可读（损坏只影响读到它的页）。
			if got, err := l.List(ctx, 2, 10, false); err != nil || !reflect.DeepEqual(seqsOf(got), []int64{3}) {
				t.Fatalf("不含损坏行的页: %v, %v", got, err)
			}
		})
	}
}
