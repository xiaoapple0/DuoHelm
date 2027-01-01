package manifest

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// LifecycleContract 是每个插件都必须声明的主生命周期契约名。
const LifecycleContract = "duohelm.plugin.v1"

// 行情插件的契约名（proto 包名），内核按它查找实时与历史行情插件。
const (
	RealtimeMarketDataContract = "duohelm.marketdata.realtime.v1"
	HistoryMarketDataContract  = "duohelm.marketdata.history.v1"
)

// SemVer 是 CheckCompatibility 使用的语义化版本。预发布后缀 Pre 只用于展示与 ParseSemVer 的往返，
// 契约兼容性只比较 Major 与 Minor。
type SemVer struct {
	Major, Minor, Patch uint32
	Pre                 string
}

func (v SemVer) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

var semverRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

// ParseSemVer 解析 X.Y.Z[-预发布]。不接受 v 前缀、前导零与构建元数据（+build）；
// 数值超过 uint32 视为非法而不是回绕。
func ParseSemVer(s string) (SemVer, error) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return SemVer{}, errors.New("必须是 X.Y.Z 或 X.Y.Z-预发布（数字不带前导零，不接受 v 前缀与构建元数据）")
	}
	var v SemVer
	for i, dst := range []*uint32{&v.Major, &v.Minor, &v.Patch} {
		n, err := strconv.ParseUint(m[i+1], 10, 32)
		if err != nil {
			return SemVer{}, fmt.Errorf("版本号 %q 超出范围", m[i+1])
		}
		*dst = uint32(n)
	}
	if m[4] != "" {
		for _, id := range strings.Split(m[4], ".") {
			// SemVer：纯数字的预发布标识符不得有前导零。
			if len(id) > 1 && id[0] == '0' && strings.Trim(id, "0123456789") == "" {
				return SemVer{}, fmt.Errorf("预发布标识符 %q 含前导零", id)
			}
		}
		v.Pre = m[4]
	}
	return v, nil
}

// ContractRequirement 是清单里一条契约声明解析后的结果：需要内核提供同大版本、
// 次版本不低于 Minor 的实现（即 ^Major.Minor）。
type ContractRequirement struct {
	Name  string // 契约包名，如 duohelm.plugin.v1
	Major uint32 // 等于包名后缀 v<N> 的 N
	Minor uint32
}

func (r ContractRequirement) String() string {
	return fmt.Sprintf("%s ^%d.%d", r.Name, r.Major, r.Minor)
}

// 契约包名以 .v<N> 结尾（N 为不带前导零的正整数）；声明可带 " ^<major>.<minor>"（恰好一个空格）。
var (
	contractNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:\.[a-z][a-z0-9_]*)*\.v([1-9][0-9]*)$`)
	contractSpecRe = regexp.MustCompile(`^(\S+?)(?: \^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))?$`)
)

// parseContracts 解析并校验 plugin.contracts：非空、契约名不重复、包含 LifecycleContract、
// 版本主号等于包名后缀，省略版本范围等价于 ^<N>.0。
func parseContracts(specs []string) ([]ContractRequirement, error) {
	if len(specs) == 0 {
		return nil, errors.New("必填且不能为空")
	}
	var (
		out  []ContractRequirement
		errs []error
		seen = map[string]bool{}
	)
	for _, spec := range specs {
		req, err := parseContract(spec)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[req.Name] {
			errs = append(errs, fmt.Errorf("契约 %q 重复声明", req.Name))
			continue
		}
		seen[req.Name] = true
		out = append(out, req)
	}
	if !seen[LifecycleContract] {
		errs = append(errs, fmt.Errorf("必须包含 %s", LifecycleContract))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func parseContract(spec string) (ContractRequirement, error) {
	m := contractSpecRe.FindStringSubmatch(spec)
	if m == nil {
		return ContractRequirement{}, fmt.Errorf("契约声明 %q 必须是“<包名>”或“<包名> ^<major>.<minor>”", spec)
	}
	nm := contractNameRe.FindStringSubmatch(m[1])
	if nm == nil {
		return ContractRequirement{}, fmt.Errorf("%q 的契约包名 %q 必须以 .v<N> 结尾（N 为正整数，如 duohelm.plugin.v1）", spec, m[1])
	}
	suffix, err := strconv.ParseUint(nm[1], 10, 32)
	if err != nil {
		return ContractRequirement{}, fmt.Errorf("%q 的包名后缀 v%s 超出范围", spec, nm[1])
	}
	req := ContractRequirement{Name: m[1], Major: uint32(suffix)}
	if m[2] == "" {
		return req, nil // 省略版本范围：^<N>.0
	}
	major, err1 := strconv.ParseUint(m[2], 10, 32)
	minor, err2 := strconv.ParseUint(m[3], 10, 32)
	if err1 != nil || err2 != nil {
		return ContractRequirement{}, fmt.Errorf("%q 的版本范围超出范围", spec)
	}
	if uint32(major) != req.Major {
		return ContractRequirement{}, fmt.Errorf("%q 的版本范围主号 %d 与包名后缀 v%d 不一致", spec, major, req.Major)
	}
	req.Minor = uint32(minor)
	return req, nil
}

// ContractRequirements 返回清单声明的全部契约需求。声明不合法时返回错误。
func (m *Manifest) ContractRequirements() ([]ContractRequirement, error) {
	if m == nil {
		return nil, errors.New("manifest: 清单为空")
	}
	reqs, err := parseContracts(m.Plugin.Contracts)
	if err != nil {
		return nil, fmt.Errorf("manifest: plugin.contracts：%w", err)
	}
	return reqs, nil
}

// KernelContracts 返回内核内建的契约版本表（契约包名 → 内核实现的版本）的副本。
// 内核每新增或升级一份契约实现，在这里同步登记；没有登记的契约一律视为内核不支持。
func KernelContracts() map[string]SemVer {
	return map[string]SemVer{
		LifecycleContract: {Major: 1, Minor: 0, Patch: 0},
		"duohelm.echo.v1": {Major: 1, Minor: 0, Patch: 0},

		RealtimeMarketDataContract: {Major: 1, Minor: 0, Patch: 0},
		HistoryMarketDataContract:  {Major: 1, Minor: 0, Patch: 0},
	}
}

// CheckCompatibility 判断内核是否满足清单声明的每一份契约：内核必须登记了该契约，
// 且其大版本等于需求的大版本、次版本不低于需求的次版本。声明本身不合法也是错误；
// 它从清单原始声明重新解析，不依赖 Validate 是否被调用过。
func CheckCompatibility(m *Manifest, kernelContracts map[string]SemVer) error {
	reqs, err := m.ContractRequirements()
	if err != nil {
		return err
	}
	var errs []error
	for _, req := range reqs {
		have, ok := kernelContracts[req.Name]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("内核不支持契约 %s", req.Name))
		case have.Major != req.Major:
			errs = append(errs, fmt.Errorf("契约 %s：插件需要大版本 %d，内核提供 %s", req.Name, req.Major, have))
		case have.Minor < req.Minor:
			errs = append(errs, fmt.Errorf("契约 %s：插件需要 ^%d.%d，内核只提供 %s", req.Name, req.Major, req.Minor, have))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	sort.SliceStable(errs, func(i, j int) bool { return errs[i].Error() < errs[j].Error() })
	name := "（未命名）"
	if m.Plugin.ID != "" {
		name = fmt.Sprintf("%q", m.Plugin.ID)
	}
	return fmt.Errorf("manifest: 插件 %s 与内核契约不兼容：%w", name, errors.Join(errs...))
}
