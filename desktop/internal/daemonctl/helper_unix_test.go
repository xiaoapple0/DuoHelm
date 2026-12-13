//go:build unix

package daemonctl

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// sessionID 返回当前进程所在会话的 ID（Setsid 之后等于自己的 PID）。
func sessionID() string {
	sid, err := unix.Getsid(0)
	if err != nil {
		return ""
	}
	return strconv.Itoa(sid)
}
