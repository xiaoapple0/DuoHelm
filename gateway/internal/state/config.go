package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
)

const (
	configVersion  = 1
	maxConfigBytes = 64 << 10
	// MaxAllowedMethods 是方法白名单的条目数上限。
	MaxAllowedMethods = 256
	// DefaultMaxCallsPerMinute 是每分钟最大转发调用次数的默认值。
	DefaultMaxCallsPerMinute uint32 = 60
)

// 默认放行的方法（回声服务与插件生命周期探活）。字面量与 gen/go 里的 FullMethodName 去掉前导斜杠后一致，
// 由 config_test.go 对照生成常量防止漂移（本包不为取常量而导入 gen）。
const (
	methodEcho       = "duohelm.echo.v1.EchoService/Echo"
	methodEchoStream = "duohelm.echo.v1.EchoService/EchoStream"
	methodHealth     = "duohelm.plugin.v1.PluginLifecycle/Health"
)

// methodRE 约束白名单条目：`<proto 包名>.<服务名>/<方法名>`，不带前导斜杠，包名至少一段。
var methodRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)+/[A-Za-z_][A-Za-z0-9_]*$`)

// Config 是网关本地兜底限额与“禁止执行”开关，持久化在数据目录的 guard.json。
// 字段语义与 gateway.proto 的 GuardConfig / SafetyState.execution_disabled 一致；
// “限额只允许调低”与转发裁决属 gateway/internal/guard，本包只负责校验与持久化。
type Config struct {
	// AllowedMethods 是允许转发的方法白名单（每项形如 `duohelm.echo.v1.EchoService/Echo`）；空表示不允许转发任何方法。
	AllowedMethods []string
	// MaxCallsPerMinute 是每分钟允许转发的最大调用次数，恒大于 0。
	MaxCallsPerMinute uint32
	// ExecutionDisabled 为 true 时网关拒绝一切转发调用；网关重启后保持。
	ExecutionDisabled bool
}

// DefaultConfig 是 guard.json 缺失时使用的配置：只放行 Echo、EchoStream 与生命周期 Health，每分钟 60 次，允许执行。
func DefaultConfig() Config {
	return Config{
		AllowedMethods:    []string{methodEcho, methodEchoStream, methodHealth},
		MaxCallsPerMinute: DefaultMaxCallsPerMinute,
	}
}

// Validate 检查白名单条目格式、数量与不重复，以及每分钟上限大于 0。
func (c Config) Validate() error {
	if c.MaxCallsPerMinute == 0 {
		return errors.New("state: max_calls_per_minute 必须大于 0")
	}
	if len(c.AllowedMethods) > MaxAllowedMethods {
		return fmt.Errorf("state: allowed_methods 超过 %d 项", MaxAllowedMethods)
	}
	for i, m := range c.AllowedMethods {
		if !methodRE.MatchString(m) {
			return fmt.Errorf("state: allowed_methods[%d] 不是 `<包名>.<服务名>/<方法名>` 形式", i)
		}
		if slices.Contains(c.AllowedMethods[:i], m) {
			return fmt.Errorf("state: allowed_methods[%d] 重复", i)
		}
	}
	return nil
}

func (c Config) clone() Config {
	c.AllowedMethods = slices.Clone(c.AllowedMethods)
	return c
}

type configDoc struct {
	Version           int      `json:"version"`
	AllowedMethods    []string `json:"allowed_methods"`
	MaxCallsPerMinute uint32   `json:"max_calls_per_minute"`
	ExecutionDisabled bool     `json:"execution_disabled"`
}

func loadConfig(dir string) (Config, error) {
	data, err := readPrivateFile(dir, configFile, maxConfigBytes)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultConfig(), nil
	}
	if err != nil {
		return Config{}, err
	}
	var doc configDoc
	if err := decodeStrict(configFile, data, &doc, "version", "allowed_methods", "max_calls_per_minute", "execution_disabled"); err != nil {
		return Config{}, err
	}
	if doc.Version != configVersion {
		return Config{}, fmt.Errorf("%w: %s 的 version %d 不认识（只认识 %d）", ErrCorrupt, configFile, doc.Version, configVersion)
	}
	if doc.AllowedMethods == nil { // JSON null：字段在但值不是数组，不当作空白名单
		return Config{}, fmt.Errorf("%w: %s 的 allowed_methods 不是数组", ErrCorrupt, configFile)
	}
	cfg := Config{AllowedMethods: doc.AllowedMethods, MaxCallsPerMinute: doc.MaxCallsPerMinute, ExecutionDisabled: doc.ExecutionDisabled}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("%w: %s: %w", ErrCorrupt, configFile, err)
	}
	return cfg, nil
}

// Config 返回当前本地配置的副本（内存快照，不做磁盘 I/O）。
func (s *Store) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.clone()
}

// SaveConfig 校验 c 后原子写盘（含 fsync），成功后才更新内存快照；落盘失败则配置保持不变，调用方须报告失败
// （尤其是 ExecutionDisabled 开启失败时不能假装已禁止执行）。
func (s *Store) SaveConfig(c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	c = c.clone()
	if c.AllowedMethods == nil {
		c.AllowedMethods = []string{}
	}
	data, err := json.Marshal(configDoc{Version: configVersion, AllowedMethods: c.AllowedMethods, MaxCallsPerMinute: c.MaxCallsPerMinute, ExecutionDisabled: c.ExecutionDisabled})
	if err != nil {
		return fmt.Errorf("state: 编码 %s: %w", configFile, err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := writeFileAtomic(s.dir, configFile, append(data, '\n')); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = c
	s.mu.Unlock()
	return nil
}
