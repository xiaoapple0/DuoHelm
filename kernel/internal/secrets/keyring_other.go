//go:build !windows && !linux && !darwin

package secrets

import (
	"fmt"
	"runtime"
)

// 其他平台没有系统密钥库后端：显式选择 keyring 返回 ErrUnavailable，请改用 file 后端。
func newPlatformKeyring() (keyringBackend, error) {
	return nil, fmt.Errorf("%w: %s 上没有系统密钥库后端，请显式选择 %q 后端", ErrUnavailable, runtime.GOOS, BackendFile)
}
