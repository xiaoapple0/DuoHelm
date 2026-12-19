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
	skip status = "SKIP" // 没有运行（前置步骤失败、缺少环境，或属于后续子任务）；未运行不等于通过，-strict 下缺少环境会被记为 FAIL
)

// result 是一条检查的结果。ID 在一个报告里唯一，格式 <分组>.<名称>。
type result struct {
	ID     string
	Title  string
	Status status
	Detail string
}

// report 收集一次运行的全部结果。progress 非 nil 时每条结果产生即输出一行，方便 CI 日志边跑边看。
// 说明（Detail）绝不写入配对链接、Cookie、授权令牌或确认码：调用方负责只传脱敏后的文字。
type report struct {
	results  []result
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

// need 登记“需要外部环境”的检查：环境可用就返回 true；不可用时，-strict 记为 FAIL（要求的环境没有准备好），否则记为 SKIP。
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

// find 返回指定 ID 的结果。
func (r *report) find(id string) (result, bool) {
	for _, x := range r.results {
		if x.ID == id {
			return x, true
		}
	}
	return result{}, false
}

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

// writeTable 把结果写成纯文本表。
func (r *report) writeTable(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "判定\tID\t检查\t说明")
	for _, x := range r.results {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", x.Status, x.ID, x.Title, oneLine(x.Detail, ""))
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(w, "\n合计：PASS %d，FAIL %d，INFO %d，SKIP %d\n", r.count(pass), r.count(fail), r.count(info), r.count(skip))
}

// mdCell 转义 Markdown 表格单元里的竖线与换行。
func mdCell(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "\n", " ⏎ ")
	return strings.ReplaceAll(s, "|", `\|`)
}

// writeMarkdown 把报告写成 Markdown（Job Summary 用）。title 是三级标题。
func (r *report) writeMarkdown(w io.Writer, title string) {
	_, _ = fmt.Fprintf(w, "### %s\n\n", title)
	_, _ = fmt.Fprint(w, "| 判定 | ID | 检查 | 说明 |\n|---|---|---|---|\n")
	for _, x := range r.results {
		_, _ = fmt.Fprintf(w, "| %s | %s | %s | %s |\n", x.Status, mdCell(x.ID), mdCell(x.Title), mdCell(x.Detail))
	}
	_, _ = fmt.Fprintf(w, "\n合计：PASS %d，FAIL %d，INFO %d，SKIP %d\n\n", r.count(pass), r.count(fail), r.count(info), r.count(skip))
}
