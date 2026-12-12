package memsample

import (
	"regexp"
	"strconv"
	"strings"
)

// footprintRE 匹配 macOS footprint 工具头部的汇总行，如 “Safari [1234]: 64-bit    Footprint: 76 MB (16384 bytes per page)”。
// 本函数与平台无关，便于在任意平台上做单元测试；只在 macOS 上被调用。
var footprintRE = regexp.MustCompile(`Footprint:\s+([0-9]+(?:\.[0-9]+)?)\s*(bytes|B|KB|MB|GB)\b`)

// parseFootprint 取输出里第一处 Footprint（进程自己的汇总行）。解析不出（格式变了、工具报错）返回 false，调用方必须回退并注明，
// 不能当成 0 字节。
func parseFootprint(out string) (uint64, bool) {
	m := footprintRE.FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	mult := map[string]float64{"bytes": 1, "B": 1, "KB": 1 << 10, "MB": 1 << 20, "GB": 1 << 30}[strings.TrimSpace(m[2])]
	return uint64(v * mult), true
}
