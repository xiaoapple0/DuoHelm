package main

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// i64 解码 protojson 里的 int64：标准映射把它写成字符串，但也接受裸数字。
type i64 int64

func (n *i64) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(s) >= 2 && s[0] == '"' {
		s = s[1 : len(s)-1]
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("不是整数 %q", string(b))
	}
	*n = i64(v)
	return nil
}

// auditRec 是 `duohelm audit tail --json` 里的一条审计记录（payload 已解析）。
type auditRec struct {
	Seq     int64
	Actor   string
	Action  string
	Payload map[string]any
}

// parseAuditTail 解析 audit tail --json 的输出，按 seq 升序返回。payload_json 必须是 JSON 对象（空串视为空对象），否则报错。
func parseAuditTail(out string) ([]auditRec, error) {
	var doc struct {
		Records []struct {
			Seq         i64    `json:"seq"`
			Actor       string `json:"actor"`
			Action      string `json:"action"`
			PayloadJSON string `json:"payload_json"`
		} `json:"records"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("audit tail 的输出不是预期的 JSON：%w", err)
	}
	var recs []auditRec
	for _, r := range doc.Records {
		rec := auditRec{Seq: int64(r.Seq), Actor: r.Actor, Action: r.Action, Payload: map[string]any{}}
		if r.PayloadJSON != "" {
			if err := json.Unmarshal([]byte(r.PayloadJSON), &rec.Payload); err != nil {
				return nil, fmt.Errorf("seq %d 的 payload_json 不是 JSON 对象：%w", r.Seq, err)
			}
		}
		recs = append(recs, rec)
	}
	for i := 1; i < len(recs); i++ {
		if recs[i].Seq <= recs[i-1].Seq {
			return nil, fmt.Errorf("记录不是按 seq 严格升序：%d 之后是 %d", recs[i-1].Seq, recs[i].Seq)
		}
	}
	return recs, nil
}

// str 返回 payload 里键 k 的字符串值（不是字符串或不存在返回空串与 false）。
func (r auditRec) str(k string) (string, bool) {
	v, ok := r.Payload[k].(string)
	return v, ok
}

// findAfter 返回 seq 大于 after 的第一条满足条件的记录。
func findAfter(recs []auditRec, after int64, ok func(auditRec) bool) (auditRec, bool) {
	for _, r := range recs {
		if r.Seq > after && ok(r) {
			return r, true
		}
	}
	return auditRec{}, false
}

// countAction 统计 action 出现的次数。
func countAction(recs []auditRec, action string) int {
	n := 0
	for _, r := range recs {
		if r.Action == action {
			n++
		}
	}
	return n
}
