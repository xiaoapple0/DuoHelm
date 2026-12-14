package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrDataDir 表示数据目录不可用：不是绝对路径、不是普通目录、权限过宽或无法创建。
var ErrDataDir = errors.New("state: 数据目录不可用")

// 数据目录下的文件名。
const (
	identityFile = "identity.json"
	peersFile    = "peers.json"
	configFile   = "guard.json"
)

// Store 是网关私有数据目录上的状态仓库。方法并发安全：
// 读取只访问内存快照（不做磁盘 I/O，可放心用在 TLS 握手热路径），写入先落盘再替换快照。
type Store struct {
	dir string

	// writeMu 串行化全部写入（含磁盘 I/O）；mu 只保护快照的读写，持有期间绝不做 I/O，所以读取不会被磁盘写入阻塞。
	writeMu sync.Mutex
	mu      sync.RWMutex
	peers   []PairedKernel
	cfg     Config
}

// Open 校验并（必要时）创建私有数据目录，并加载已配对内核白名单与本地配置：
//   - dataDir 必须是绝对路径；不存在则创建为私有目录，已存在则必须是普通目录（不是符号链接或目录联接）且权限私有；
//   - peers.json 缺失为空白名单、guard.json 缺失为 [DefaultConfig]（都不会在 Open 里写盘）；
//     文件存在但不可信返回 [ErrCorrupt]，不会当作“空白名单”或“默认限额”继续。
//
// 身份（证书与私钥）不在 Open 里加载，见 [Store.LoadOrCreateIdentity]。
func Open(dataDir string) (*Store, error) {
	if err := prepareDataDir(dataDir, currentUID(), mkdirPrivate); err != nil {
		return nil, err
	}
	s := &Store{dir: filepath.Clean(dataDir)}
	peers, err := loadPeers(s.dir)
	if err != nil {
		return nil, err
	}
	cfg, err := loadConfig(s.dir)
	if err != nil {
		return nil, err
	}
	s.peers, s.cfg = peers, cfg
	return s, nil
}

// Dir 返回数据目录的路径（已 Clean）。
func (s *Store) Dir() string { return s.dir }

// prepareDataDir 的 mkdir 是“创建新的私有目录”的注入点：返回 nil 表示本次真的创建了目录；
// 返回满足 errors.Is(err, os.ErrExist) 的错误表示已被别人先建好——这时只做已存在目录的校验，不对它设权。
// Lstat 返回“不存在”以外的错误表示状态未知，原样报错，不当作“不存在”去创建。
func prepareDataDir(dataDir string, uid int, mkdir func(string) error) error {
	if !filepath.IsAbs(dataDir) {
		return fmt.Errorf("%w: %q 不是绝对路径", ErrDataDir, dataDir)
	}
	if strings.ContainsRune(dataDir, 0) {
		return fmt.Errorf("%w: 路径含 NUL 字符", ErrDataDir)
	}
	dataDir = filepath.Clean(dataDir)

	_, err := os.Lstat(dataDir)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(dataDir), 0o700); err != nil {
			return fmt.Errorf("%w: 创建上级目录: %w", ErrDataDir, err)
		}
		err := mkdir(dataDir)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: 创建 %s: %w", ErrDataDir, dataDir, err)
		}
		// 只有本次调用真的创建了目录才收紧权限；先确认它不是符号链接再 chmod：os.Chmod 会跟随链接。
		if err == nil {
			fi, err := os.Lstat(dataDir)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrDataDir, err)
			}
			if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 && fi.IsDir() {
				if err := chmodPrivate(dataDir); err != nil {
					return fmt.Errorf("%w: 收紧 %s 权限: %w", ErrDataDir, dataDir, err)
				}
			}
		}
	default:
		return fmt.Errorf("%w: 无法检查 %s: %w", ErrDataDir, dataDir, err)
	}

	// 创建后重新 Lstat：校验的是最终落盘的状态。Go 在 Windows 上对目录联接置 ModeIrregular 而不是 ModeSymlink，两者都拒绝。
	fi, err := os.Lstat(dataDir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDataDir, err)
	}
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: %s 不是普通目录（符号链接、目录联接或文件）", ErrDataDir, dataDir)
	}
	if err := checkDirPerm(dataDir, fi, uid); err != nil {
		return fmt.Errorf("%w: %w", ErrDataDir, err)
	}
	return nil
}
