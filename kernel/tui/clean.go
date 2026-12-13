package tui

import (
	"fmt"
	"strings"
	"unicode"
)

// clean 把内核或插件给出的文本变成可安全显示的一行：不可打印字符（换行、制表符、终端转义序列、行 / 段分隔符、
// 双向文本覆盖符等；普通空格与 CJK 文本保留）转成可见的 \xNN / \uNNNN 转义，既不会打乱布局，
// 也不能让不可信文本（例如插件给出的原因）控制用户的终端。与 kernel/cli 的 cell 同一口径（tui 不能依赖带 cobra 的 cli 包，故各留一份）。
func clean(s string) string {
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

// orDash 空串显示为 "-"（与 CLI 表格一致）。
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
