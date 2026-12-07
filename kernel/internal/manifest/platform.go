package manifest

// SupportsPlatform 判断插件是否原生支持给定的 Go 操作系统名（runtime.GOOS）。
// Go 的 darwin 对应清单里的 macos；清单不识别的系统（如 freebsd）一律视为不支持，
// 清单为空也视为不支持（fail-closed）。
func SupportsPlatform(m *Manifest, goos string) bool {
	if m == nil {
		return false
	}
	var want string
	switch goos {
	case "windows":
		want = PlatformWindows
	case "darwin":
		want = PlatformMacOS
	case "linux":
		want = PlatformLinux
	default:
		return false
	}
	for _, p := range m.Platform.Native {
		if p == want {
			return true
		}
	}
	return false
}
