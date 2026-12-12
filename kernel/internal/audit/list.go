package audit

import (
	"context"
	"errors"
	"fmt"
)

var (
	// ErrInvalidQuery 表示 [Log.List] 的参数不合法（afterSeq 为负、limit 小于 1）；没有发生任何读取。
	ErrInvalidQuery = errors.New("audit: 非法的查询参数")
	// ErrCorruptRow 表示 [Log.List] 读到的行本身不可信（列类型不符、prev_hash 或 hash 长度不是 32 字节）：
	// 读取失败是“未知”，不跳过该行、也不当作“没有记录”。需要定位具体问题时用 [Log.Verify]。
	ErrCorruptRow = errors.New("audit: 记录损坏")
)

// List 只读地分页读取审计记录，不写库、不校验链（校验用 [Log.Verify]）。
//
//   - descending = false：返回 seq 大于 afterSeq 的最早 limit 条，按 seq 升序；afterSeq 为 0 表示从链头开始。
//   - descending = true：忽略 afterSeq 的取值，返回链尾最新的 limit 条，按 seq 降序（最新在前）。
//
// afterSeq 为负或 limit 小于 1 返回满足 errors.Is(err, [ErrInvalidQuery]) 的错误（两种方向口径相同，不截断 limit，
// 上限由调用方决定）。没有符合条件的记录时返回空切片。读到列类型不符或哈希长度不对的行返回 [ErrCorruptRow]，不跳过。
// 读取在读池的一个快照里完成，并发追加不会让它看到半个结果。
func (l *Log) List(ctx context.Context, afterSeq int64, limit int, descending bool) ([]Record, error) {
	if afterSeq < 0 {
		return nil, fmt.Errorf("%w: afterSeq %d 不能为负", ErrInvalidQuery, afterSeq)
	}
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit %d 必须至少为 1", ErrInvalidQuery, limit)
	}
	const cols = `SELECT seq, ts_ns, actor, action, payload, prev_hash, hash FROM audit_log`
	query, args := cols+` WHERE seq > ? ORDER BY seq ASC LIMIT ?`, []any{afterSeq, limit}
	if descending {
		query, args = cols+` ORDER BY seq DESC LIMIT ?`, []any{limit}
	}
	rows, err := l.st.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("audit: 读取 audit_log: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Record{}
	for rows.Next() {
		var r Record
		if err := rows.Scan(&r.Seq, &r.TsNs, &r.Actor, &r.Action, &r.Payload, &r.PrevHash, &r.Hash); err != nil {
			return nil, fmt.Errorf("%w: 读取 audit_log 记录: %w", ErrCorruptRow, err)
		}
		if len(r.PrevHash) != HashSize || len(r.Hash) != HashSize {
			return nil, fmt.Errorf("%w: seq=%d 的 prev_hash 长度 %d、hash 长度 %d", ErrCorruptRow, r.Seq, len(r.PrevHash), len(r.Hash))
		}
		out = append(out, r)
	}
	// ctx 取消时 Next 同样返回 false：统一报告 ctx 错误，不能拿着部分结果当作完整页返回。
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("audit: 读取被中断: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: 读取 audit_log: %w", err)
	}
	return out, nil
}
