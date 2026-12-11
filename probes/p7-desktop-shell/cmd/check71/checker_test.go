package main

import (
	"regexp"
	"strings"
	"testing"
)

// Wails 在 Linux 上要求单实例标识是合法的 D-Bus 名字：至少两个元素，每个元素以字母或下划线开头、只含字母数字与下划线。
// 这条在 Windows / macOS 上不会暴露，只会在 Linux CI 上让外壳启动即退出，所以用测试锁住。
var dbusElement = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func TestInstanceIDIsValidDBusName(t *testing.T) {
	for _, pid := range []int{1, 16891, 4_000_000} {
		id := instanceID(pid, 3)
		els := strings.Split(id, ".")
		if len(els) < 2 || len(id) > 255 {
			t.Fatalf("%q 不是合法的 D-Bus 名字", id)
		}
		for _, el := range els {
			if !dbusElement.MatchString(el) {
				t.Fatalf("%q 的元素 %q 不合法（须以字母或下划线开头，只含字母数字与下划线）", id, el)
			}
		}
	}
}

// 失败日志常是多行文本；表格单元格里的换行与竖线都会撑破 Markdown 表格。
func TestDetailCellStaysOnOneLine(t *testing.T) {
	got := detailCell("a|b\nc\r\nd")
	if strings.ContainsAny(got, "\r\n") || got != `a\|b c d` {
		t.Fatalf("detailCell = %q", got)
	}
}
