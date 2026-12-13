package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
)

// status 是一条检查的判定。
type status string

const (
	pass status = "PASS" // 通过
	fail status = "FAIL" // 不通过：整个探针以退出码 1 结束
	info status = "INFO" // 只记录数据，不判定
	warn status = "WARN" // 非必需条件下观察到的偏差（例如 -require-terms 之外的 TERM 失败）：如实记录，不影响退出码
	skip status = "SKIP" // 没有运行（缺少工具或前置步骤失败）；未运行不等于通过，-strict 下缺少工具会被记为 FAIL
)

// result 是一条检查的结果。ID 在一个报告里唯一，格式 <阶段>.<名称>。
type result struct {
	ID     string
	Title  string
	Status status
	Detail string
}

// metric 是一项实测数值（只记录，不判定）。
type metric struct{ Name, Value, Note string }

// report 收集一次运行的全部结果。progress 非 nil 时每条结果产生即输出一行，方便 CI 日志边跑边看。
type report struct {
	results  []result
	metrics  []metric
	env      [][2]string
	progress io.Writer
}

func (r *report) add(id, title string, st status, detail string) {
	r.results = append(r.results, result{ID: id, Title: title, Status: st, Detail: detail})
	if r.progress != nil {
		_, _ = fmt.Fprintf(r.progress, "[%s] %s %s%s\n", st, id, title, oneLine(detail, " —— "))
	}
}

// verdict 登记一条“失败原因为空即通过”的检查。
func (r *report) verdict(id, title, reason string) {
	if reason == "" {
		r.add(id, title, pass, "")
		return
	}
	r.add(id, title, fail, reason)
}

func (r *report) addMetric(name, value, note string) {
	r.metrics = append(r.metrics, metric{name, value, note})
	if r.progress != nil {
		_, _ = fmt.Fprintf(r.progress, "[METRIC] %s = %s%s\n", name, value, oneLine(note, "（")+closeParen(note))
	}
}

func (r *report) addEnv(k, v string) { r.env = append(r.env, [2]string{k, v}) }

// need 登记“需要外部工具”的检查：工具可用就返回 true；不可用时，-strict 记为 FAIL（要求的环境没有准备好），否则记为 SKIP。
func (r *report) need(id, title string, ok bool, detail string, strict bool) bool {
	if ok {
		return true
	}
	st := skip
	if strict {
		st = fail
	}
	r.add(id, title, st, detail)
	return false
}

// failed 返回全部 FAIL。
func (r *report) failed() []result {
	var out []result
	for _, x := range r.results {
		if x.Status == fail {
			out = append(out, x)
		}
	}
	return out
}

// count 统计各判定的数量。
func (r *report) count(st status) int {
	n := 0
	for _, x := range r.results {
		if x.Status == st {
			n++
		}
	}
	return n
}

func oneLine(s, prefix string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "\n", " ⏎ "))
	if s == "" {
		return ""
	}
	return prefix + s
}

func closeParen(note string) string {
	if strings.TrimSpace(note) == "" {
		return ""
	}
	return "）"
}

// writeTable 把结果与实测数值写成纯文本表。
func (r *report) writeTable(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "判定\tID\t检查\t说明")
	for _, x := range r.results {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", x.Status, x.ID, x.Title, strings.TrimSpace(oneLine(x.Detail, "")))
	}
	_ = tw.Flush()
	if len(r.metrics) > 0 {
		_, _ = fmt.Fprintln(w)
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "实测项\t数值\t说明")
		for _, m := range r.metrics {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", m.Name, m.Value, oneLine(m.Note, ""))
		}
		_ = tw.Flush()
	}
	_, _ = fmt.Fprintf(w, "\n合计：PASS %d，FAIL %d，WARN %d，INFO %d，SKIP %d\n",
		r.count(pass), r.count(fail), r.count(warn), r.count(info), r.count(skip))
}

// mdCell 转义 Markdown 表格单元里的竖线与换行。
func mdCell(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "\n", " ⏎ ")
	return strings.ReplaceAll(s, "|", `\|`)
}

// writeMarkdown 把报告写成 Markdown（Job Summary 用）。title 是三级标题。
func (r *report) writeMarkdown(w io.Writer, title string) {
	_, _ = fmt.Fprintf(w, "### %s\n\n", title)
	if len(r.env) > 0 {
		_, _ = fmt.Fprint(w, "| 环境 | 值 |\n|---|---|\n")
		for _, kv := range r.env {
			_, _ = fmt.Fprintf(w, "| %s | %s |\n", mdCell(kv[0]), mdCell(kv[1]))
		}
		_, _ = fmt.Fprintln(w)
	}
	_, _ = fmt.Fprint(w, "| 判定 | ID | 检查 | 说明 |\n|---|---|---|---|\n")
	for _, x := range r.results {
		_, _ = fmt.Fprintf(w, "| %s | %s | %s | %s |\n", x.Status, mdCell(x.ID), mdCell(x.Title), mdCell(x.Detail))
	}
	if len(r.metrics) > 0 {
		_, _ = fmt.Fprint(w, "\n| 实测项 | 数值 | 说明 |\n|---|---|---|\n")
		for _, m := range r.metrics {
			_, _ = fmt.Fprintf(w, "| %s | %s | %s |\n", mdCell(m.Name), mdCell(m.Value), mdCell(m.Note))
		}
	}
	_, _ = fmt.Fprintf(w, "\n合计：PASS %d，FAIL %d，WARN %d，INFO %d，SKIP %d\n\n",
		r.count(pass), r.count(fail), r.count(warn), r.count(info), r.count(skip))
}
