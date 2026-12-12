//go:build !windows && !linux && !darwin

package memsample

import "errors"

const defaultMetric = "unsupported"

func listProcs() ([]procInfo, error)     { return nil, errors.New("本平台不支持内存采样") }
func extraProcs([]procInfo, []int) []int { return nil }
func memBytes(procInfo) (uint64, string, error) {
	return 0, "", errors.New("本平台不支持内存采样")
}
