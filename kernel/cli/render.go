package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
)

// timeLayout 是人类输出里时间戳的格式（本机时区），与 status 一致。
const timeLayout = "2006-01-02 15:04:05 -07:00"

// formatTimeNs 把 Unix 纳秒格式化为本机时区的时间戳。
func formatTimeNs(ns int64) string { return time.Unix(0, ns).Format(timeLayout) }

// formatOptTimeNs 格式化“可选时刻”：未设置（nil）输出 "-"，绝不把缺失当作 0 或 1970 年。
func formatOptTimeNs(ns *int64) string {
	if ns == nil {
		return "-"
	}
	return formatTimeNs(*ns)
}

// cell 把服务端给出的文本变成可安全放进一个表格单元格的一行文本：空串输出 "-"，
// 不可打印字符（换行、制表符、终端转义序列、行分隔符、双向文本覆盖符等；普通空白类字符保留）转成可见的 \xNN / \uNNNN 转义，
// 既不会打乱列与行，也不会让不可信文本（例如插件给出的原因）控制用户的终端。
func cell(s string) string {
	if s == "" {
		return "-"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsPrint(r) || unicode.Is(unicode.Zs, r):
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

// writeTable 以制表对齐输出表头与各行；最后一列不补齐空白。
func writeTable(w io.Writer, header []string, rows [][]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, strings.Join(header, "\t")); err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := fmt.Fprintln(tw, strings.Join(r, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// requireName 拒绝空串或纯空白的位置参数（笔误，例如脚本里的空变量），不发请求。
func requireName(what, v string) error {
	if strings.TrimSpace(v) == "" {
		return Usagef("%s不能为空白", what)
	}
	return nil
}
