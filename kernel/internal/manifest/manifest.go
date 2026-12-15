// Package manifest 加载并校验插件目录下的 duohelm.toml 清单。
//
// 校验是 fail-closed 的：清单读取、解析或校验中的任何异常（未知键、重复键、缺必填、空串、非法格式、
// 超限的文件）一律返回错误，调用方拿到非 nil 的 *Manifest 就意味着它通过了全部规则。
// 本包只做静态校验，不做运行期网络出站拦截（permissions.network 在 M1 只是被校验的声明）。
//
// 范围：M1 已落地的 [plugin]、[platform]、[permissions]、[timeouts]。后续里程碑的
// [gateway.guard]、[requires]、[ui] 目前被当作未知键拒绝，待引入时再同步扩展 Schema 与单测。
//
// 本包是纯 Go（无 CGO），清单解析层不依赖 supervisor、internal/proctree、internal/pluginipc 等运行时层。
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// FileName 是插件目录下清单文件的固定名称。
const FileName = "duohelm.toml"

// MaxFileSize 是清单文件允许的最大字节数。清单只是几十行声明，超限一律视为异常而不是截断读取。
const MaxFileSize = 1 << 20

// Manifest 是 duohelm.toml 的解析结果。字段与 TOML 键一一对应，未识别的键在解析时报错。
type Manifest struct {
	Plugin      Plugin      `toml:"plugin"`
	Platform    Platform    `toml:"platform"`
	Permissions Permissions `toml:"permissions"`
	Timeouts    Timeouts    `toml:"timeouts"`
}

// Plugin 对应 [plugin] 表。
type Plugin struct {
	ID        string   `toml:"id"`
	Name      string   `toml:"name"`
	Version   string   `toml:"version"`
	Kind      string   `toml:"kind"`
	Tier      int      `toml:"tier"`
	Contracts []string `toml:"contracts"`
	Runtime   string   `toml:"runtime"`
	// Entrypoint 是受限的 Python 模块名（不是 shell 命令，不含空格与参数）。
	Entrypoint string `toml:"entrypoint"`
	// RequiresPython 为 nil 表示省略；显式写空串会被拒绝，所以用指针区分两者。
	RequiresPython *string `toml:"requires-python"`
}

// Platform 对应 [platform] 表。
type Platform struct {
	// Native 是插件原生支持的平台，取值只允许 windows、macos、linux。
	Native  []string `toml:"native"`
	Gateway bool     `toml:"gateway"`
}

// Permissions 对应 [permissions] 表，省略的列表等价于空。
type Permissions struct {
	Network []string `toml:"network"`
	Secrets []string `toml:"secrets"`
	Config  []string `toml:"config"`
}

// Timeouts 对应 [timeouts] 表，单位毫秒。用指针区分“省略（取内核默认）”与“显式写了 <= 0（报错）”。
type Timeouts struct {
	HandshakeMS *int64 `toml:"handshake_ms"`
	HealthMS    *int64 `toml:"health_ms"`
	ShutdownMS  *int64 `toml:"shutdown_ms"`
}

// Parse 解析并校验清单内容。任何错误都返回 nil *Manifest。
func Parse(data []byte) (*Manifest, error) {
	if len(data) > MaxFileSize {
		return nil, fmt.Errorf("manifest: 清单超过 %d 字节上限", MaxFileSize)
	}
	// UTF-8 BOM 常由 Windows 编辑器写入。它不是 TOML 内容，剥掉后再交给解析器，行为在各平台一致。
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	// 先解成通用树做键名检查（见 checkKeys），再解进结构体；任一步失败都不返回清单。
	var tree map[string]any
	if err := toml.Unmarshal(data, &tree); err != nil {
		var derr *toml.DecodeError
		if errors.As(err, &derr) {
			return nil, fmt.Errorf("manifest: 解析失败：\n%s", derr.String())
		}
		return nil, fmt.Errorf("manifest: 解析失败：%w", err)
	}
	if errs := checkKeys(tree, reflect.TypeOf(Manifest{})); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	var m Manifest
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			return nil, fmt.Errorf("manifest: 存在未知键（拒绝静默忽略）：\n%s", strict.String())
		}
		var derr *toml.DecodeError
		if errors.As(err, &derr) {
			return nil, fmt.Errorf("manifest: 解析失败：\n%s", derr.String())
		}
		return nil, fmt.Errorf("manifest: 解析失败：%w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Load 读取 dir/duohelm.toml 并解析校验。清单必须是不超过 MaxFileSize 的普通文件：
//   - dir 为空或纯空白一律拒绝，不会退回读取当前工作目录；
//   - 清单本身是符号链接、目录、FIFO、套接字或设备节点时，在打开之前就拒绝
//     （os.Open 会跟随符号链接读到目录外的任意文件，打开 FIFO 还会永久阻塞）；
//   - 经 os.Root 打开，清单路径无法借符号链接逃出插件目录。
func Load(dir string) (*Manifest, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("manifest: 插件目录不能为空")
	}
	path := filepath.Join(dir, FileName)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("manifest: 打开插件目录失败：%w", err)
	}
	defer func() { _ = root.Close() }()
	linfo, err := root.Lstat(FileName)
	if err != nil {
		return nil, fmt.Errorf("manifest: 读取清单信息失败：%w", err)
	}
	if err := requireRegular(path, linfo.Mode()); err != nil {
		return nil, err
	}
	f, err := root.Open(FileName)
	if err != nil {
		return nil, fmt.Errorf("manifest: 打开清单失败：%w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("manifest: 读取清单信息失败：%w", err)
	}
	if err := requireRegular(path, info.Mode()); err != nil {
		return nil, err
	}
	// 多读一个字节以识别“读取期间变大”的文件，而不是静默截断后继续解析。
	data, err := io.ReadAll(io.LimitReader(f, MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("manifest: 读取清单失败：%w", err)
	}
	m, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s：%w", path, err)
	}
	return m, nil
}

// requireRegular 只放行普通文件：符号链接、目录、FIFO、套接字、设备节点都拒绝。
// 它既用于打开前的 Lstat（不跟随链接），也用于打开后的 Stat 二次校验。
func requireRegular(path string, mode fs.FileMode) error {
	if !mode.IsRegular() {
		return fmt.Errorf("manifest: %s 不是普通文件（符号链接、目录、FIFO 等均被拒绝，类型 %v）", path, mode.Type())
	}
	return nil
}

// 内核对各生命周期超时的默认值与上限（毫秒）。清单省略取默认值，超过上限一律报错。
const (
	DefaultHandshakeMS int64 = 5000
	DefaultHealthMS    int64 = 2000
	DefaultShutdownMS  int64 = 5000

	MaxHandshakeMS int64 = 30000
	MaxHealthMS    int64 = 10000
	MaxShutdownMS  int64 = 30000
)

// EffectiveTimeouts 是应用内核默认值后的实际超时。
type EffectiveTimeouts struct {
	Handshake time.Duration
	Health    time.Duration
	Shutdown  time.Duration
}

// EffectiveTimeouts 返回应用内核默认值后的超时。它假定清单已通过 Validate，
// 对未校验的显式 <= 0 或超上限取值不做修正，而是按内核默认值回退，避免产生 0 或无限超时。
func (m *Manifest) EffectiveTimeouts() EffectiveTimeouts {
	if m == nil {
		// 与包内其他方法一致：nil 清单不 panic，按内核默认值处理。
		return EffectiveTimeouts{
			Handshake: time.Duration(DefaultHandshakeMS) * time.Millisecond,
			Health:    time.Duration(DefaultHealthMS) * time.Millisecond,
			Shutdown:  time.Duration(DefaultShutdownMS) * time.Millisecond,
		}
	}
	pick := func(v *int64, def, limit int64) time.Duration {
		if v == nil || *v <= 0 || *v > limit {
			return time.Duration(def) * time.Millisecond
		}
		return time.Duration(*v) * time.Millisecond
	}
	return EffectiveTimeouts{
		Handshake: pick(m.Timeouts.HandshakeMS, DefaultHandshakeMS, MaxHandshakeMS),
		Health:    pick(m.Timeouts.HealthMS, DefaultHealthMS, MaxHealthMS),
		Shutdown:  pick(m.Timeouts.ShutdownMS, DefaultShutdownMS, MaxShutdownMS),
	}
}
