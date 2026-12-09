package secrets

import "golang.org/x/sys/windows"

// processAlive 报告 pid 对应的进程是否还在运行：打不开说明已经不存在；打开后看退出码是否仍是 STILL_ACTIVE。
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h) //nolint:errcheck // 测试辅助，关闭失败无影响
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}
