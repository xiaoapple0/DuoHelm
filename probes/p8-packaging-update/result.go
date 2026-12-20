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
	pass   status = "PASS"    // 通过
	fail   status = "FAIL"    // 不通过：整个探针以退出码 1 结束
	info   status = "INFO"    // 只记录实测数据，不判定
	warn   status = "WARN"    // 观察到的偏差：如实记录，不影响退出码
	skip   status = "SKIP"    // 前置步骤失败导致没有运行；未运行不等于通过，-strict 下缺少前置会被记为 FAIL
	notrun status = "NOT RUN" // 需要真实凭证、探针按约定不使用凭证：只记录核对清单，既不是通过也不是失败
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

// status 返回已登记的 id 的判定，没有登记返回空串。
func (r *report) status(id string) status {
	for _, x := range r.results {
		if x.ID == id {
			return x.Status
		}
	}
	return ""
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

func (r *report) totals() string {
	return fmt.Sprintf("合计：PASS %d，FAIL %d，WARN %d，INFO %d，SKIP %d，NOT RUN %d",
		r.count(pass), r.count(fail), r.count(warn), r.count(info), r.count(skip), r.count(notrun))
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
	_, _ = fmt.Fprintf(w, "\n%s\n", r.totals())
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
	_, _ = fmt.Fprintf(w, "\n%s\n\n", r.totals())
}
