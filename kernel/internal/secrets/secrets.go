// Package secrets 是内核的密钥库：按固定 id 保存、读取、删除小段机密字节（API 密钥、令牌等）。
//
// 本包定义统一的 [Store] 接口、可判别的错误类型与 [Open] 入口，并实现口令加密文件后端
// （<数据目录>/secrets.enc，Argon2id 从口令派生密钥，XChaCha20-Poly1305 逐条加密）。
// 系统密钥库后端（backend "keyring"）按平台自写薄封装：Windows 凭据管理器（advapi32）、Linux Secret Service（godbus）、
// macOS 钥匙串（/usr/bin/security -i），服务名固定为 [KeyringService]。
//
// # 后端必须显式选择
//
// [Options.Backend] 只能是 [BackendKeyring] 或 [BackendFile]；空值与未知值都是错误。本包不提供
// “系统密钥库不可用时静默退回文件”：文件后端需要口令，静默切换会让用户以为密钥仍在系统密钥库里。
//
// # 系统密钥库后端（keyring）
//
// 每一次调用（含 [Open] 的可达性探测）都带超时（[DefaultKeyringTimeout]，5 秒）：超时、总线不可达、密钥库被锁或需要交互授权，
// 一律返回 [ErrUnavailable]，而不是挂起；调用方自己的 ctx 取消 / 超时则返回 ctx 的错误。超时后这次写入或删除是否已生效是未知的。
// 后端不会静默退回文件。条目不存在返回 [ErrNotFound]。
//
// # 锁定态启动与内存解锁
//
// [OpenLocked] 返回以锁定态启动的 [LockedStore]（只支持文件后端）：不读口令文件、不碰 secrets.enc，Get / Set / Delete 返回 [ErrLocked]，
// 直到 [LockedStore.Unlock] 用内存中的口令解锁（口令不落盘，Unlock 返回前尽力清零；错口令返回 [ErrBadPassphrase] 并保持锁定），
// [LockedStore.Lock] 可重新锁回，锁态变化经 [LockedOptions.OnStateChange] 回调通知（daemon 转发为 [TopicLockState] 事件）。
// 远程入口应用 [ReadPassphrase] 把口令流式读进 []byte、不经 string。
//
// # 约束
//
//   - id：先经 manifest.ValidateIdentifier 校验（与清单 permissions.secrets 同一口径），再限定为小写
//     ^[a-z0-9_][a-z0-9_.-]*$、长度 1–[MaxIDLen] 字节。含大写或超长一律返回 [ErrInvalidArgument]，
//     不做小写化，也不做“只差大小写”的冲突检测。这样两个后端行为一致，并避开 Windows 凭据名不区分大小写等差异。
//   - 值：最长 [MaxValueSize] 字节（Windows 凭据管理器的上限，两个后端统一）。长度为 0 的值被允许。
//   - 敏感值（密钥值、口令、派生密钥）不得出现在日志、错误信息与 panic 信息中。本包自身不写任何日志，
//     并由 guard_test.go 机械禁止非测试代码导入 log 与 log/slog。
//
// # 文件后端的已知限制
//
//   - 口令错误与“kdf 在合法上下限内被篡改”（如改了 salt，或合法范围内的 time）在密码学上无法区分，
//     都返回 [ErrBadPassphrase]；校验块（check）自身的密文被篡改同理。version / alg 不符、参数越出上下限、
//     JSON 结构或 nonce 长度异常，在运行 Argon2 之前就返回 [ErrCorrupted]。
//   - [Open] 会解密并认证全部条目，任何一条认证失败即返回 [ErrCorrupted]，不返回部分数据；
//     [Store.Get] 对单条再次认证，失败同样返回 [ErrCorrupted]。
//   - secrets.enc 与口令文件必须“仅本人可访问”，否则以 [ErrInsecurePermissions] 拒绝，且不自动修改权限：
//     POSIX 上权限不得含任何组 / 其他用户位（即不宽于 0600）；Windows 上 os.Chmod 与 umask 不设置 NTFS DACL，
//     改为校验实际生效的 DACL（含从父目录继承的 ACE）只允许当前用户、SYSTEM 与 Administrators，所有者须为当前用户或
//     Administrators（口径与 icacls 修复指引见 internal/winacl 的包注释）。两个平台都是先 os.Open、再对同一个已打开的句柄校验
//     （符号链接校验的是目标），不存在“检查一个对象、读取另一个对象”的间隙。Windows 上 secrets.enc 靠数据目录
//     （由 store 创建并设置受保护的私有 DACL）的继承获得同样的权限；口令文件由用户自己创建，位置不受本包控制，
//     放在 %AppData% 等继承了过宽 ACE 的目录里会被拒绝，按错误信息里的 icacls 指引修复。
//   - secrets.enc 最大 16 MiB（读取与写入共用上限）；条目 key 必须是合法 id，否则打开时返回 [ErrCorrupted]。
//   - 内存清零只是尽力而为：Go 的垃圾回收可能已复制过缓冲区，调用方拿到的值由调用方负责。
//   - 不做进程间并发保护：同一数据目录同一时刻只允许一个内核进程打开（由 store 的单实例锁保证，
//     调用方须在持有该锁时才 [Open]）。本包只保证同一 [Store] 内的并发安全。
package secrets

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

const (
	// MaxValueSize 是单个值的最大字节数：Windows 凭据管理器的上限，两个后端统一（P3 门禁结论）。
	MaxValueSize = 2560
	// MaxIDLen 是 id 的最大字节数。
	MaxIDLen = 128
)

// Backend 是密钥库后端的名字。
type Backend string

const (
	// BackendKeyring 是系统密钥库后端（Windows 凭据管理器 / Linux Secret Service / macOS 钥匙串）。
	BackendKeyring Backend = "keyring"
	// BackendFile 是口令加密文件后端。
	BackendFile Backend = "file"
)

// 可判别的错误：用 errors.Is 判断。返回的错误可能带有更多上下文，但不含任何敏感值。
var (
	// ErrNotFound 表示 id 对应的条目不存在。
	ErrNotFound = errors.New("secrets: 条目不存在")
	// ErrUnavailable 表示所选后端当前不可用（系统密钥库不可达 / 超时 / 被锁 / 本平台没有该后端）。
	ErrUnavailable = errors.New("secrets: 后端不可用")
	// ErrBadPassphrase 表示口令错误，或 kdf 参数在合法上下限内被篡改（二者无法区分）。
	ErrBadPassphrase = errors.New("secrets: 口令错误（或 kdf 参数在合法范围内被篡改，二者无法区分）")
	// ErrCorrupted 表示文件结构、版本、算法或参数越界，或条目密文认证失败（被篡改 / 挪用）。
	ErrCorrupted = errors.New("secrets: 密钥文件已损坏或被篡改")
	// ErrInvalidArgument 表示调用方传入了非法参数：id 不合法、值超长、选项缺失或口令为空等。
	ErrInvalidArgument = errors.New("secrets: 参数非法")
	// ErrInsecurePermissions 表示密钥文件或口令文件“不是仅本人可访问”（POSIX 上权限宽于 0600；Windows 上 DACL 允许了当前用户、SYSTEM 与 Administrators 之外的主体）；本包不会自动修改。
	ErrInsecurePermissions = errors.New("secrets: 文件权限过宽")
	// ErrClosed 表示 Store 已关闭。
	ErrClosed = errors.New("secrets: 密钥库已关闭")
)

// Store 是密钥库。所有方法都可被多个 goroutine 并发调用。
//
// 两个后端返回的实现都实现了 io.Closer：Close 之后所有操作返回 [ErrClosed]（文件后端还会尽力清零内存中的派生密钥）。
type Store interface {
	// Set 保存（或覆盖）id 对应的值。value 长度不得超过 [MaxValueSize]。
	Set(ctx context.Context, id string, value []byte) error
	// Get 返回 id 对应的值；条目不存在返回 [ErrNotFound]。返回的切片归调用方所有。
	Get(ctx context.Context, id string) ([]byte, error)
	// Delete 删除 id 对应的条目；条目不存在返回 [ErrNotFound]。
	Delete(ctx context.Context, id string) error
}

// Options 是 [Open] 的参数。
type Options struct {
	// Backend 必须显式选择，空值与未知值报错。
	Backend Backend
	// DataDir 是数据目录的绝对路径（文件后端必填，且必须已存在；目录的创建与 0700 权限由 store 负责）。
	// 密钥库文件固定为 <DataDir>/secrets.enc。
	DataDir string
	// PassphraseFile 是保存口令的文件路径（文件后端必填；POSIX 上权限不得宽于 0600，Windows 上 DACL 必须仅本人可访问）。
	// 读取后只去掉末尾的一个 "\n" 或 "\r\n"，其余字节（含其他空白）原样作为口令；去掉后为空则报错。
	PassphraseFile string
}

// Open 按 opts.Backend 打开密钥库。文件后端在 secrets.enc 不存在时创建它（立即写入校验块），
// 存在时校验并解锁；口令错误返回 [ErrBadPassphrase]。
func Open(ctx context.Context, opts Options) (Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch opts.Backend {
	case BackendFile:
		s, err := openFile(ctx, opts, productionDeps())
		if err != nil {
			return nil, err // 不能返回带类型的 nil *fileStore：它装进接口后不等于 nil
		}
		return s, nil
	case BackendKeyring:
		s, err := openKeyring(ctx, productionKeyringDeps())
		if err != nil {
			return nil, err // 同上：不返回带类型的 nil
		}
		return s, nil
	case "":
		return nil, fmt.Errorf("%w: 必须显式选择 backend（%q 或 %q），不做静默回退", ErrInvalidArgument, BackendKeyring, BackendFile)
	default:
		return nil, fmt.Errorf("%w: 未知 backend %q", ErrInvalidArgument, string(opts.Backend))
	}
}

// validateID 校验条目 id：先复用 manifest.ValidateIdentifier，再按 P3 结论限定为小写字符集与 1–MaxIDLen 字节。
// 第二步自己逐字节检查（而不是只靠第一步的长度与字符集），使本包的口径不依赖 manifest 将来的放宽。
func validateID(id string) error {
	if err := manifest.ValidateIdentifier(id); err != nil {
		return fmt.Errorf("%w: id %w", ErrInvalidArgument, err)
	}
	if len(id) < 1 || len(id) > MaxIDLen {
		return fmt.Errorf("%w: id 长度须为 1–%d 字节", ErrInvalidArgument, MaxIDLen)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		lower := c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		switch {
		case lower, digit, c == '_':
		case i > 0 && (c == '.' || c == '-'):
		default:
			return fmt.Errorf("%w: id %q 只允许小写 ^[a-z0-9_][a-z0-9_.-]*$（含大写不会被小写化）", ErrInvalidArgument, id)
		}
	}
	return nil
}

// validateValue 校验值长度（只有上限；零长度值被允许）。
func validateValue(value []byte) error {
	if len(value) > MaxValueSize {
		return fmt.Errorf("%w: 值长度 %d 超过上限 %d 字节", ErrInvalidArgument, len(value), MaxValueSize)
	}
	return nil
}

// secretsFilePath 是密钥库文件的固定路径。
func secretsFilePath(dataDir string) string {
	return filepath.Join(filepath.Clean(dataDir), "secrets.enc")
}
