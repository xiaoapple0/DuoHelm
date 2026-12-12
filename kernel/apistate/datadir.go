package apistate

import (
	"fmt"
	"os"
	"path/filepath"
)

// DefaultDataDirName 是默认数据目录在用户配置目录下的目录名。
const DefaultDataDirName = "duohelm"

// DefaultDataDir 返回默认数据目录 <os.UserConfigDir()>/duohelm（Windows 为 %AppData%\duohelm，
// macOS 为 ~/Library/Application Support/duohelm，Linux 为 $XDG_CONFIG_HOME/duohelm 或 ~/.config/duohelm）。
//
// 它是 daemon 与 CLI / TUI 共用的唯一实现，保证两边在省略 --data-dir 时指向同一个目录；目录本身不要求已存在。
// 取不到用户配置目录（HOME 等环境变量缺失）是错误：不退化到当前目录或临时目录。
func DefaultDataDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("无法确定默认数据目录（%w），请用 --data-dir 指定", err)
	}
	return filepath.Join(base, DefaultDataDirName), nil
}
