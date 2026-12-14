//go:build windows

package daemonctl

// sessionID 在 Windows 上没有对应概念；脱离标志由 platform_windows_test.go 直接断言。
func sessionID() string { return "" }
