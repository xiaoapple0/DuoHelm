package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

const (
	peersVersion  = 1
	maxPeersBytes = 64 << 10
	// MaxKernelIDLen 是内核标识的最大字节数。
	MaxKernelIDLen = 128
)

// ErrPeerExists 表示该指纹已在白名单里。
var ErrPeerExists = errors.New("state: 该内核指纹已在白名单中")

// PairedKernel 是一个已配对内核：它的客户端叶证书 SHA-256 指纹（64 位小写十六进制）是 mTLS 白名单的唯一依据。
type PairedKernel struct {
	// Fingerprint 是内核客户端叶证书的规范指纹。
	Fingerprint string
	// KernelID 是配对时内核自报的标识，仅供诊断，不参与认证。
	KernelID string
	// PairedAtNs 是配对时刻（Unix 纳秒），必须为正。
	PairedAtNs int64
}

// ValidateKernelID 校验内核标识：非空、不超过 [MaxKernelIDLen] 字节、合法 UTF-8 且不含控制字符。
func ValidateKernelID(id string) error {
	switch {
	case id == "":
		return errors.New("state: kernel_id 不能为空")
	case len(id) > MaxKernelIDLen:
		return fmt.Errorf("state: kernel_id 超过 %d 字节", MaxKernelIDLen)
	case !utf8.ValidString(id):
		return errors.New("state: kernel_id 不是合法 UTF-8")
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return errors.New("state: kernel_id 含控制字符")
		}
	}
	return nil
}

// validate 要求指纹已是规范形式（64 位小写十六进制）、内核标识合法、时刻为正。
func (p PairedKernel) validate() error {
	canon, err := gwcrypto.ParseFingerprint(p.Fingerprint)
	if err != nil || canon != p.Fingerprint {
		return errors.New("state: 内核指纹不是规范的 64 位小写十六进制")
	}
	if err := ValidateKernelID(p.KernelID); err != nil {
		return err
	}
	if p.PairedAtNs <= 0 {
		return errors.New("state: paired_at_ns 必须为正")
	}
	return nil
}

// peersDoc 是读盘时的外层文档：条目保持原始 JSON，逐条交给 decodeStrict，使白名单条目与顶层同一严格口径。
type peersDoc struct {
	Version int               `json:"version"`
	Peers   []json.RawMessage `json:"peers"`
}

// peersSaveDoc 是写盘时的外层文档。
type peersSaveDoc struct {
	Version int       `json:"version"`
	Peers   []peerDoc `json:"peers"`
}

type peerDoc struct {
	Fingerprint string `json:"fingerprint"`
	KernelID    string `json:"kernel_id"`
	PairedAtNs  int64  `json:"paired_at_ns"`
}

func loadPeers(dir string) ([]PairedKernel, error) {
	data, err := readPrivateFile(dir, peersFile, maxPeersBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc peersDoc
	if err := decodeStrict(peersFile, data, &doc, "version", "peers"); err != nil {
		return nil, err
	}
	if doc.Version != peersVersion {
		return nil, fmt.Errorf("%w: %s 的 version %d 不认识（只认识 %d）", ErrCorrupt, peersFile, doc.Version, peersVersion)
	}
	if doc.Peers == nil { // JSON null：字段在但值不是数组，不当作空白名单
		return nil, fmt.Errorf("%w: %s 的 peers 不是数组", ErrCorrupt, peersFile)
	}
	out := make([]PairedKernel, 0, len(doc.Peers))
	for _, raw := range doc.Peers {
		var d peerDoc
		if err := decodeStrict(peersFile, raw, &d, "fingerprint", "kernel_id", "paired_at_ns"); err != nil {
			return nil, fmt.Errorf("%w: %s 含非法条目: %w", ErrCorrupt, peersFile, err)
		}
		p := PairedKernel(d)
		if err := p.validate(); err != nil {
			return nil, fmt.Errorf("%w: %s 含非法条目: %w", ErrCorrupt, peersFile, err)
		}
		if slices.ContainsFunc(out, func(q PairedKernel) bool { return q.Fingerprint == p.Fingerprint }) {
			return nil, fmt.Errorf("%w: %s 含重复指纹", ErrCorrupt, peersFile)
		}
		out = append(out, p)
	}
	return out, nil
}

func savePeers(dir string, peers []PairedKernel) error {
	doc := peersSaveDoc{Version: peersVersion, Peers: make([]peerDoc, 0, len(peers))}
	for _, p := range peers {
		doc.Peers = append(doc.Peers, peerDoc(p))
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("state: 编码 %s: %w", peersFile, err)
	}
	return writeFileAtomic(dir, peersFile, append(data, '\n'))
}

// Peers 返回已配对内核列表的副本。
func (s *Store) Peers() []PairedKernel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.peers)
}

// Fingerprints 返回已配对内核的指纹列表（副本），供 mTLS 白名单每次握手实时取用；只读内存快照，不做磁盘 I/O。
func (s *Store) Fingerprints() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.peers))
	for i, p := range s.peers {
		out[i] = p.Fingerprint
	}
	return out
}

// AddPeer 校验 p 并把它追加进白名单：先原子写盘（含 fsync），成功后才更新内存快照；落盘失败则白名单保持不变，
// 调用方据此把配对视为失败。指纹已存在返回 [ErrPeerExists]。
func (s *Store) AddPeer(p PairedKernel) error {
	if err := p.validate(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cur := s.Peers()
	if slices.ContainsFunc(cur, func(q PairedKernel) bool { return q.Fingerprint == p.Fingerprint }) {
		return ErrPeerExists
	}
	next := append(cur, p)
	if err := savePeers(s.dir, next); err != nil {
		return err
	}
	s.mu.Lock()
	s.peers = next
	s.mu.Unlock()
	return nil
}

// RemovePeer 从白名单移除指纹为 fingerprint 的内核并原子写盘，返回是否真的移除了条目；不存在时不写盘。
// 落盘失败则白名单保持不变（该内核仍可连接，调用方须报告 unpair 失败）。
func (s *Store) RemovePeer(fingerprint string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	cur := s.Peers()
	next := slices.DeleteFunc(cur, func(q PairedKernel) bool { return q.Fingerprint == fingerprint })
	if len(next) == len(cur) {
		return false, nil
	}
	if err := savePeers(s.dir, next); err != nil {
		return false, err
	}
	s.mu.Lock()
	s.peers = next
	s.mu.Unlock()
	return true, nil
}

// ClearPeers 清空白名单（平台阶段的 unpair：一个网关只配对一个内核）并原子写盘，返回被移除的数量。
// 白名单本来为空时不写盘；落盘失败则白名单保持不变。
func (s *Store) ClearPeers() (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n := len(s.Peers())
	if n == 0 {
		return 0, nil
	}
	if err := savePeers(s.dir, nil); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.peers = nil
	s.mu.Unlock()
	return n, nil
}
