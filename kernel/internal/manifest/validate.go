package manifest

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// 受限格式。Go 的 RE2 中 `$` 只匹配文本末尾（不像 Python 会放过末尾换行），所以这些锚点是严格的。
var (
	pluginIDRe   = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9-]+)+$`)
	entrypointRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)*$`)
	identifierRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	// 单条 PEP 440 版本说明符：比较符 + 点分数字版本（可带 .* 通配后缀）。
	pySpecifierRe = regexp.MustCompile(`^(?:(?:==|!=) ?[0-9]+(?:\.[0-9]+)*(?:\.\*)?|(?:>=|<=|>|<) ?[0-9]+(?:\.[0-9]+)*|~= ?[0-9]+(?:\.[0-9]+)+)$`)
)

// maxIdentifierLen 限制 secrets / config 标识符的长度。
const maxIdentifierLen = 128

// 清单允许的取值集合。
const (
	KindInfrastructure = "infrastructure"
	KindFeature        = "feature"

	PlatformWindows = "windows"
	PlatformMacOS   = "macos"
	PlatformLinux   = "linux"

	RuntimePython = "python"
)

// Validate 按 fail-closed 规则校验清单，返回全部违规（errors.Join）。
// Parse 已经调用它；手工构造的 Manifest 在使用前必须自行调用。
func (m *Manifest) Validate() error {
	if m == nil {
		return errors.New("manifest: 清单为空")
	}
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("manifest: "+format, args...))
	}

	p := &m.Plugin
	if err := ValidatePluginID(p.ID); err != nil {
		add("plugin.id：%v", err)
	}
	if strings.TrimSpace(p.Name) == "" {
		add("plugin.name 必填且不能为空白")
	} else if strings.ContainsFunc(p.Name, unicode.IsControl) {
		add("plugin.name 不得包含控制字符")
	}
	if p.Version == "" {
		add("plugin.version 必填且不能为空")
	} else if _, err := ParseSemVer(p.Version); err != nil {
		add("plugin.version %q 不是合法 SemVer：%v", p.Version, err)
	}

	switch p.Kind {
	case KindInfrastructure:
		if p.Tier != 1 && p.Tier != 2 {
			add("plugin.kind=%q 时 plugin.tier 只能是 1 或 2，实际 %d", p.Kind, p.Tier)
		}
	case KindFeature:
		if p.Tier != 2 && p.Tier != 3 {
			add("plugin.kind=%q 时 plugin.tier 只能是 2 或 3，实际 %d", p.Kind, p.Tier)
		}
		if len(m.Permissions.Secrets) > 0 {
			add("plugin.kind=%q 时 permissions.secrets 必须为空", p.Kind)
		}
		if len(m.Permissions.Network) > 0 {
			add("plugin.kind=%q 时 permissions.network 必须为空", p.Kind)
		}
		if m.Platform.Gateway {
			add("plugin.kind=%q 时 platform.gateway 必须为 false", p.Kind)
		}
	case "":
		add("plugin.kind 必填且不能为空")
	default:
		add("plugin.kind %q 不合法，只允许 %q 或 %q", p.Kind, KindInfrastructure, KindFeature)
	}

	if _, err := parseContracts(p.Contracts); err != nil {
		add("plugin.contracts：%v", err)
	}

	switch p.Runtime {
	case RuntimePython:
	case "":
		add("plugin.runtime 必填且不能为空")
	default:
		add("plugin.runtime %q 不合法，M1 只允许 %q", p.Runtime, RuntimePython)
	}
	if p.Entrypoint == "" {
		add("plugin.entrypoint 必填且不能为空")
	} else if !entrypointRe.MatchString(p.Entrypoint) {
		add("plugin.entrypoint %q 必须是 Python 模块名 %s（不得是 shell 命令或带参数）", p.Entrypoint, entrypointRe)
	}
	if p.RequiresPython != nil {
		if err := checkPythonSpecifier(*p.RequiresPython); err != nil {
			add("plugin.requires-python %q 不合法：%v", *p.RequiresPython, err)
		}
	}

	checkNative(m.Platform.Native, add)

	for _, e := range checkNetwork(m.Permissions.Network) {
		add("permissions.network：%v", e)
	}
	for _, e := range checkIdentifiers(m.Permissions.Secrets) {
		add("permissions.secrets：%v", e)
	}
	for _, e := range checkIdentifiers(m.Permissions.Config) {
		add("permissions.config：%v", e)
	}

	t := &m.Timeouts
	checkTimeout(t.HandshakeMS, "handshake_ms", MaxHandshakeMS, add)
	checkTimeout(t.HealthMS, "health_ms", MaxHealthMS, add)
	checkTimeout(t.ShutdownMS, "shutdown_ms", MaxShutdownMS, add)

	return errors.Join(errs...)
}

func checkNative(native []string, add func(string, ...any)) {
	if len(native) == 0 {
		add("platform.native 必填且不能为空")
		return
	}
	seen := map[string]bool{}
	for _, v := range native {
		switch v {
		case PlatformWindows, PlatformMacOS, PlatformLinux:
		default:
			add("platform.native 含不合法的值 %q，只允许 windows、macos、linux", v)
			continue
		}
		if seen[v] {
			add("platform.native 含重复项 %q", v)
		}
		seen[v] = true
	}
}

// ValidatePluginID 校验插件 ID（清单 plugin.id）：非空，且是反向域名格式
// ^[a-z0-9]+(\.[a-z0-9-]+)+$（只含小写 ASCII 字母、数字、点与连字符，至少两段）。
// 不设长度上限。Go 的 "$" 只匹配文本末尾，末尾换行同样被拒绝。
// 它是 plugin.id 格式的唯一真相源：清单校验与其他包（配置命名空间、调度任务等）都应调用它，不得复制正则。
func ValidatePluginID(id string) error {
	if id == "" {
		return errors.New("必填且不能为空")
	}
	if !pluginIDRe.MatchString(id) {
		return fmt.Errorf("%q 不是反向域名格式 %s", id, pluginIDRe)
	}
	return nil
}

// ValidateIdentifier 校验通用标识符（清单 permissions.secrets / permissions.config 的单项）：
// 非空，匹配 ^[A-Za-z0-9_][A-Za-z0-9_.-]*$，最长 maxIdentifierLen（128）字节。
// 它是该格式的唯一真相源：密钥 id、配置 key、调度任务 id 等应调用它，不得复制正则。
func ValidateIdentifier(s string) error {
	if s == "" {
		return errors.New("不得为空串")
	}
	if len(s) > maxIdentifierLen || !identifierRe.MatchString(s) {
		return fmt.Errorf("%q 不是合法标识符（%s，最长 %d）", s, identifierRe, maxIdentifierLen)
	}
	return nil
}

// checkIdentifiers 校验 secrets / config：每项是合法标识符（ValidateIdentifier），且不重复。
func checkIdentifiers(items []string) []error {
	var errs []error
	seen := map[string]bool{}
	for _, it := range items {
		if err := ValidateIdentifier(it); err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[it] {
			errs = append(errs, fmt.Errorf("含重复项 %q", it))
		}
		seen[it] = true
	}
	return errs
}

func checkTimeout(v *int64, name string, limit int64, add func(string, ...any)) {
	if v == nil {
		return // 省略：取内核默认值
	}
	if *v <= 0 {
		add("timeouts.%s 显式写了 %d，必须大于 0（想用内核默认值请省略该键）", name, *v)
	} else if *v > limit {
		add("timeouts.%s = %d 超过内核上限 %d", name, *v, limit)
	}
}

// checkPythonSpecifier 校验 requires-python：逗号分隔的 PEP 440 版本说明符。
func checkPythonSpecifier(s string) error {
	// 只允许说明符两侧出现半角空格；换行、制表符等其他空白一律拒绝（不能用 TrimSpace）。
	if strings.Trim(s, " ") == "" {
		return errors.New("不能为空")
	}
	for _, part := range strings.Split(s, ",") {
		part = strings.Trim(part, " ")
		if !pySpecifierRe.MatchString(part) {
			return fmt.Errorf("说明符 %q 不是“比较符 + 数字版本”", part)
		}
	}
	return nil
}
