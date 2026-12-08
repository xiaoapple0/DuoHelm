//go:build !windows && !linux

package main

import (
	"context"
	"runtime"
)

// 自研薄封装在 macOS 等平台只做路径评估、不实现（Issue 明确不要求实现到底）：
// 可行路径与代价见 README“自研薄封装的 macOS 评估”。
func openNativeStore(_ context.Context) (Store, string, error) {
	return nil, "", &UnsupportedError{Reason: "自研封装在 " + runtime.GOOS + " 上只做路径评估、未实现（见 README）"}
}
