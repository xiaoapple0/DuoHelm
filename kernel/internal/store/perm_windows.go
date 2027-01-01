//go:build windows

package store

import (
	"os"

	"github.com/xiaoapple0/duohelm/internal/winacl"
)

// Windows 上 os.Chmod 与 umask 都不设置 NTFS DACL，POSIX 权限位与 uid 没有意义；改用 NTFS DACL 表达“仅本人可访问”
// （判定口径与错误信息见 internal/winacl 的包注释）。currentUID 仅为满足跨平台签名，返回 -1，不参与校验。
func currentUID() int { return -1 }

// mkdirPrivate 新建目录并一步设置受保护的私有 DACL（当前用户与 SYSTEM 完全控制、对子对象可继承）：
// 目录里随后创建的 duohelm.db、marketdata.db、duohelm.lock、secrets.enc、api.json 都继承它。已存在时返回 os.ErrExist，不修改它。
func mkdirPrivate(path string) error { return winacl.SetPrivateDir(path) }

// chmodPrivate 在 Windows 上无事可做：mkdirPrivate 创建时已经设好 DACL。
func chmodPrivate(string) error { return nil }

// checkDirPerm 校验已存在目录实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators，且不是重解析点；
// 不自动修改，过宽时由 prepareDataDir 包装为 ErrDataDir。
func checkDirPerm(path string, _ os.FileInfo, _ int) error { return winacl.CheckPrivateDir(path) }
