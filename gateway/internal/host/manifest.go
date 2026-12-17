package host

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const (
	// ManifestFileName 是插件目录下清单文件的固定名称。
	ManifestFileName = "duohelm.toml"
	// maxManifestSize 是清单文件允许的最大字节数（与内核清单层一致）：超限视为异常而不是截断读取。
	maxManifestSize = 1 << 20
	// lifecycleContract 是每个插件都必须声明并实现的主生命周期契约。
	lifecycleContract = "duohelm.plugin.v1"
	runtimePython     = "python"
)

var (
	// 与 kernel/internal/manifest 的格式一致：entrypoint 是受限的 Python 模块名，不是命令行，不能带参数或以 - 开头。
	entrypointRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)*$`)
	pluginIDRe   = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9-]+)+$`)
	// contractNameRe 匹配形如 duohelm.echo.v1 的契约名，主版本号取自末尾的 vN。
	contractNameRe = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)*\.v([0-9]+)$`)
)

// ContractReq 是清单声明的一份契约需求：契约名与至少要实现的版本（^Major.Minor）。
type ContractReq struct {
	Name         string
	Major, Minor uint32
}

// Manifest 是宿主从 duohelm.toml 读取的最小子集。
type Manifest struct {
	// PluginID、Version 是握手时插件自报身份必须与之逐字相等的值。
	PluginID string
	Version  string
	// Entrypoint 是 python -m 的模块名，已校验为受限格式。
	Entrypoint string
	// Contracts 是清单声明的全部契约需求，必含 duohelm.plugin.v1。
	Contracts []ContractReq
}

// tomlManifest 是 TOML 的解码形状。宿主不读取的键与表被忽略（见包注释）。
type tomlManifest struct {
	Plugin struct {
		ID         string   `toml:"id"`
		Version    string   `toml:"version"`
		Runtime    string   `toml:"runtime"`
		Entrypoint string   `toml:"entrypoint"`
		Contracts  []string `toml:"contracts"`
	} `toml:"plugin"`
}

// LoadManifest 读取 dir/duohelm.toml 并校验宿主需要的字段，失败即返回错误（fail closed）：
// 清单必须是不超过 1 MiB 的普通文件（符号链接、目录一律拒绝，与内核清单层口径一致）；
// plugin.id / version / runtime / entrypoint / contracts 必须齐全且格式合法；runtime 只允许 python。
func LoadManifest(dir string) (*Manifest, error) {
	path := filepath.Join(dir, ManifestFileName)
	li, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("host: 读取插件清单 %s: %w", path, err)
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("host: 插件清单 %s 不是普通文件（模式 %v）", path, li.Mode().Type())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("host: 读取插件清单 %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("host: 读取插件清单 %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() || !os.SameFile(li, fi) { // 防止 Lstat 与 Open 之间被换成别的文件
		return nil, fmt.Errorf("host: 插件清单 %s 在读取过程中被替换", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxManifestSize+1))
	if err != nil {
		return nil, fmt.Errorf("host: 读取插件清单 %s: %w", path, err)
	}
	if len(data) > maxManifestSize {
		return nil, fmt.Errorf("host: 插件清单 %s 超过 %d 字节上限", path, maxManifestSize)
	}
	var raw tomlManifest
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("host: 解析插件清单 %s: %w", path, err)
	}
	return buildManifest(&raw)
}

func buildManifest(raw *tomlManifest) (*Manifest, error) {
	p := raw.Plugin
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	switch {
	case p.ID == "":
		add("plugin.id 必填且不能为空")
	case !pluginIDRe.MatchString(p.ID):
		add("plugin.id %q 不是合法的反向域名 ID %s", p.ID, pluginIDRe)
	}
	if strings.TrimSpace(p.Version) == "" {
		add("plugin.version 必填且不能为空")
	}
	if p.Runtime != runtimePython {
		add("plugin.runtime 必须是 %q（网关宿主只支持 Python 插件），实际 %q", runtimePython, p.Runtime)
	}
	switch {
	case p.Entrypoint == "":
		add("plugin.entrypoint 必填且不能为空")
	case !entrypointRe.MatchString(p.Entrypoint):
		add("plugin.entrypoint %q 必须是 Python 模块名 %s（不得是 shell 命令或带参数）", p.Entrypoint, entrypointRe)
	}
	reqs, err := parseContracts(p.Contracts)
	if err != nil {
		add("plugin.contracts: %w", err)
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("host: 插件清单不合法：%w", errors.Join(errs...))
	}
	return &Manifest{PluginID: p.ID, Version: p.Version, Entrypoint: p.Entrypoint, Contracts: reqs}, nil
}

// parseContracts 解析 "<契约名> ^M.m" 形式的声明：非空、契约名不重复、包含主生命周期契约、版本主号等于包名后缀；
// 省略版本范围等价于 ^<N>.0。只支持 ^ 范围，其余写法一律拒绝而不是按宽松语义放过。
func parseContracts(specs []string) ([]ContractReq, error) {
	if len(specs) == 0 {
		return nil, errors.New("必填且不能为空")
	}
	var (
		out  []ContractReq
		errs []error
		seen = map[string]bool{}
	)
	for _, spec := range specs {
		req, err := parseContract(spec)
		if err != nil {
			errs = append(errs, fmt.Errorf("%q: %w", spec, err))
			continue
		}
		if seen[req.Name] {
			errs = append(errs, fmt.Errorf("契约 %s 重复声明", req.Name))
			continue
		}
		seen[req.Name] = true
		out = append(out, req)
	}
	if !seen[lifecycleContract] {
		errs = append(errs, fmt.Errorf("必须包含 %s", lifecycleContract))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func parseContract(spec string) (ContractReq, error) {
	fields := strings.Fields(spec)
	if len(fields) == 0 || len(fields) > 2 || strings.TrimSpace(spec) != spec {
		return ContractReq{}, errors.New("格式应为 \"<契约名> ^<主版本>.<次版本>\"")
	}
	m := contractNameRe.FindStringSubmatch(fields[0])
	if m == nil {
		return ContractReq{}, fmt.Errorf("契约名 %q 不合法（应形如 duohelm.echo.v1）", fields[0])
	}
	nameMajor, err := strconv.ParseUint(m[2], 10, 32)
	if err != nil {
		return ContractReq{}, fmt.Errorf("契约名 %q 的主版本号越界", fields[0])
	}
	req := ContractReq{Name: fields[0], Major: uint32(nameMajor)}
	if len(fields) == 1 {
		return req, nil
	}
	rng, ok := strings.CutPrefix(fields[1], "^")
	if !ok {
		return ContractReq{}, fmt.Errorf("版本范围 %q 不受支持（只支持 ^<主版本>.<次版本>）", fields[1])
	}
	maj, min, ok := strings.Cut(rng, ".")
	if !ok {
		return ContractReq{}, fmt.Errorf("版本范围 %q 必须是 ^<主版本>.<次版本>", fields[1])
	}
	major, err1 := parseUint(maj)
	minor, err2 := parseUint(min)
	if err1 != nil || err2 != nil {
		return ContractReq{}, fmt.Errorf("版本范围 %q 必须是 ^<主版本>.<次版本>（十进制整数）", fields[1])
	}
	if major != req.Major {
		return ContractReq{}, fmt.Errorf("版本范围 %q 的主版本与契约名 %s 不一致", fields[1], req.Name)
	}
	req.Minor = minor
	return req, nil
}

// parseUint 严格解析十进制无符号整数：拒绝空串、符号、前导零与越界。
func parseUint(s string) (uint32, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || strconv.FormatUint(n, 10) != s {
		return 0, fmt.Errorf("%q 不是规范的十进制整数", s)
	}
	return uint32(n), nil
}

// semverRe 匹配 <主>.<次>.<修订>[-预发布][+构建]，数字部分另经 parseUint 拒绝前导零。
var semverRe = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

// parseSemVerMajorMinor 严格解析握手里插件报告的契约版本，返回主、次版本号；契约兼容性只比较这两项。
func parseSemVerMajorMinor(s string) (major, minor uint32, err error) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, errors.New("不是 <主>.<次>.<修订> 形式的 SemVer")
	}
	if major, err = parseUint(m[1]); err != nil {
		return 0, 0, err
	}
	if minor, err = parseUint(m[2]); err != nil {
		return 0, 0, err
	}
	if _, err = parseUint(m[3]); err != nil {
		return 0, 0, err
	}
	return major, minor, nil
}
