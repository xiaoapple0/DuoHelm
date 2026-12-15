//go:build windows

package pluginipc

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/xiaoapple0/duohelm/internal/winacl"
)

// Windows 上 os.Chmod 与 umask 都不设置 NTFS DACL，POSIX 权限位与属主没有意义；改用 NTFS DACL 表达“仅本人可访问”
// （判定口径与错误信息见 internal/winacl 的包注释）。currentUID 仅为满足跨平台签名，返回 -1，不参与校验。
func currentUID() int { return -1 }

// mkdirTemp 是私有目录的默认创建函数：与 os.MkdirTemp 同样把 pattern 里最后一个 "*" 换成随机十进制数
// （最多 10 位，与 dir.go 的 maxMkdirTempSuffix 一致）并在重名时重试，但每次尝试都经 winacl.SetPrivateDir
// 创建，目录从诞生起就带受保护（不继承父目录）的私有 DACL：当前用户与 SYSTEM 完全控制、对子对象可继承。
// 创建与设权是一步完成的，没有“先建后改权限”的窗口，也不会顺着链接改到别处。
func mkdirTemp(parent, pattern string) (string, error) {
	if strings.ContainsAny(pattern, `/\`) {
		return "", &os.PathError{Op: "mkdirtemp", Path: pattern, Err: errors.New("pattern 含路径分隔符")}
	}
	prefix, suffix := pattern, ""
	if i := strings.LastIndex(pattern, "*"); i >= 0 {
		prefix, suffix = pattern[:i], pattern[i+1:]
	}
	const maxTries = 10000
	for range maxTries {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("pluginipc: 生成目录随机名失败: %w", err)
		}
		path := filepath.Join(parent, prefix+strconv.FormatUint(uint64(binary.LittleEndian.Uint32(b[:])), 10)+suffix)
		err := winacl.SetPrivateDir(path)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return path, nil
	}
	return "", &os.PathError{Op: "mkdirtemp", Path: filepath.Join(parent, pattern), Err: os.ErrExist}
}

// chmodPrivate 在 Windows 上无事可做：mkdirTemp 创建时已经设好 DACL，且不得按路径再改它（路径可能被换成链接）。
func chmodPrivate(string) error { return nil }

// chmodSocket 在 Windows 上是空操作：UDS 文件与就绪文件都位于 mkdirTemp 创建的私有目录里，该目录的 DACL 是受保护的
// （不继承父目录）且对子对象可继承，目录里随后创建的 socket 与就绪文件靠继承获得同样的“仅当前用户与 SYSTEM 可访问”隔离，
// 不需要（也无法用 os.Chmod）逐个文件设权。
func chmodSocket(string) error { return nil }

// checkPerm 校验私有目录实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators，且不是重解析点；
// 不自动修改，任何失败（含读取不到安全描述符）都按拒绝处理，返回的错误满足 errors.Is(err, ErrUnsafeDir)。
func checkPerm(path string, _ os.FileInfo, _ int) error {
	if err := winacl.CheckPrivateDir(path); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafeDir, err)
	}
	return nil
}

// Windows 没有 /tmp 回退；空串表示无此候选。
const posixFallbackDir = ""
