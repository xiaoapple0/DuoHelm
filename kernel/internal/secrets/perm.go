package secrets

import (
	"fmt"
	"io/fs"
)

// checkPrivateMode 是“只有属主可访问”的唯一判定：权限位里不得有任何组 / 其他用户位（即不宽于 0600）。
// 0400、0200 等更窄的权限通过；0640、0604、0644 一律拒绝。它是平台无关的纯函数，
// 只有 POSIX 的 checkPrivateFile 会调用它（Windows 改看 NTFS DACL，见 perm_windows.go），方便在任何平台单测。
func checkPrivateMode(name string, mode fs.FileMode) error {
	if perm := mode.Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%w: %s 权限为 %#o，不得宽于 0600（不会自动修改，请手动 chmod 600）", ErrInsecurePermissions, name, perm)
	}
	return nil
}
