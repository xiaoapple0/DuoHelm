package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// TestMain 让测试二进制自己扮演被调用的外部命令（P9_TEST_HELPER），不依赖宿主上的 sh / sleep。
func helperMain(mode string) {
	switch mode {
	case "exit7":
		_, _ = fmt.Fprint(os.Stdout, "标准输出")
		_, _ = fmt.Fprint(os.Stderr, "标准错误")
		os.Exit(7)
	case "sleep":
		time.Sleep(time.Minute) // 被超时终止；绝不会走到结束
		os.Exit(0)
	case "args":
		_, _ = fmt.Fprint(os.Stdout, strings.Join(os.Args[1:], " "))
		os.Exit(0)
	case "stdin":
		var b [64]byte
		n, _ := os.Stdin.Read(b[:])
		_, _ = fmt.Fprintf(os.Stdout, "读到 %d 字节", n)
		os.Exit(0)
	}
	os.Exit(99)
}
