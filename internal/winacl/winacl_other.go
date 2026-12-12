//go:build !windows

package winacl

// SetPrivateDir 在非 Windows 平台是空桩：POSIX 的 0700 由调用方自己设置与校验。
func SetPrivateDir(string) error { return nil }

// CheckPrivateDir 在非 Windows 平台是空桩，见 [SetPrivateDir]。
func CheckPrivateDir(string) error { return nil }
