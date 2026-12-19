package update

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// SemVer 是严格解析后的语义化版本（X.Y.Z[-预发布]）。
type SemVer struct {
	Major, Minor, Patch uint64
	// Pre 是预发布标识符（不含前导连字符），空串表示正式版本。
	Pre string
}

var semverRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

// ParseSemVer 严格解析 X.Y.Z 或 X.Y.Z-预发布：
// 不接受 v 前缀、数字前导零、空白、构建元数据（+build）与超出 uint64 的数字。
// 拒绝构建元数据是有意的：SemVer 规定它不参与优先级，两个仅构建元数据不同的版本会被判为相等，
// 更新场景里这等于允许同一个版本号对应两份不同产物，所以直接视为非法。
func ParseSemVer(s string) (SemVer, error) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return SemVer{}, fmt.Errorf("版本号 %q 不是严格 SemVer（必须是 X.Y.Z 或 X.Y.Z-预发布，数字不带前导零，不接受 v 前缀、空白与构建元数据）", s)
	}
	var v SemVer
	for i, dst := range []*uint64{&v.Major, &v.Minor, &v.Patch} {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return SemVer{}, fmt.Errorf("版本号 %q 的数字部分超出范围", s)
		}
		*dst = n
	}
	if m[4] != "" {
		for _, id := range strings.Split(m[4], ".") {
			if isNumeric(id) && len(id) > 1 && id[0] == '0' {
				return SemVer{}, fmt.Errorf("版本号 %q 的预发布标识符 %q 含前导零", s, id)
			}
		}
		v.Pre = m[4]
	}
	return v, nil
}

func (v SemVer) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

// Compare 按 SemVer 2.0.0 第 11 条比较优先级：a < b 返回 -1，相等返回 0，a > b 返回 1。
func (v SemVer) Compare(o SemVer) int {
	for _, p := range [][2]uint64{{v.Major, o.Major}, {v.Minor, o.Minor}, {v.Patch, o.Patch}} {
		if c := cmpUint(p[0], p[1]); c != 0 {
			return c
		}
	}
	switch {
	case v.Pre == o.Pre:
		return 0
	case v.Pre == "": // 正式版本高于同号预发布
		return 1
	case o.Pre == "":
		return -1
	}
	a, b := strings.Split(v.Pre, "."), strings.Split(o.Pre, ".")
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := cmpPreID(a[i], b[i]); c != 0 {
			return c
		}
	}
	return cmpUint(uint64(len(a)), uint64(len(b)))
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// cmpPreID 比较单个预发布标识符：纯数字按数值比较且低于含字母的标识符，其余按 ASCII 字典序。
// 纯数字标识符可能超出 uint64，所以按“去前导零后的长度、再字典序”比较，不做数值转换。
func cmpPreID(a, b string) int {
	an, bn := isNumeric(a), isNumeric(b)
	switch {
	case an && bn:
		if len(a) != len(b) {
			return cmpUint(uint64(len(a)), uint64(len(b)))
		}
		return strings.Compare(a, b)
	case an:
		return -1
	case bn:
		return 1
	}
	return strings.Compare(a, b)
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
