package apistate

import (
	"bytes"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

const (
	// FileName 是状态文件在数据目录下的固定文件名。
	FileName = "api.json"
	// Version 是当前认识的文件格式版本。
	Version = 1
	// TokenBytes 是会话 Token 的随机字节数（Base64URL 无填充编码后为 43 个字符）。
	TokenBytes = 32
	// RedactedToken 是 [State] 在任何格式化输出里代替 Token 的占位文本。
	RedactedToken = "[REDACTED]"

	// maxFileBytes 是读取状态文件的大小上限；合法内容只有 200 字节上下，超限视为非法而不是继续读。
	maxFileBytes = 4096
)

var (
	// ErrNotRunning 表示状态文件不存在：内核没有在运行（或还没写完状态文件）。它是唯一表示“未运行”的结果。
	ErrNotRunning = errors.New("apistate: 状态文件不存在，内核未在运行")
	// ErrInvalid 表示状态文件存在但不可信（版本不认识、字段缺失或多余、addr 不是回环地址、权限过宽、不是普通文件等）。
	// Fail-Closed：调用方不得尝试连接。
	ErrInvalid = errors.New("apistate: 状态文件无效")
)

// State 是状态文件的内容。零值不合法；字段含义见包注释。
//
// 它没有 json 标签，文件格式由内部的线格式结构定义：直接 json.Marshal 一个 State 只会得到屏蔽 Token 的形式。
type State struct {
	Addr        string // 监听地址，"127.0.0.1:<port>" 或 "[::1]:<port>"
	Token       string // 会话 Token，Base64URL（无填充）；永远不要打印它
	PID         int    // 内核进程 ID（仅供诊断）
	StartedAtNs int64  // 内核启动时刻（Unix 纳秒）
}

// fileDoc 是 api.json 的线格式。
type fileDoc struct {
	Version     int    `json:"version"`
	Addr        string `json:"addr"`
	Token       string `json:"token"`
	PID         int    `json:"pid"`
	StartedAtNs int64  `json:"started_at_ns"`
}

// Redacted 返回 Token 被替换为 [RedactedToken] 的副本，可安全用于展示。
func (s State) Redacted() State {
	s.Token = RedactedToken
	return s
}

// String 返回屏蔽 Token 的描述。
func (s State) String() string {
	return fmt.Sprintf("apistate.State{Addr:%q Token:%s PID:%d StartedAtNs:%d}", s.Addr, RedactedToken, s.PID, s.StartedAtNs)
}

// GoString 让 %#v 同样屏蔽 Token。
func (s State) GoString() string { return s.String() }

// Format 接管全部 fmt 动词（%v %+v %#v %s %q %x 等），保证任何格式化路径都不会输出 Token。
func (s State) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// LogValue 让 slog 记录 State 时屏蔽 Token。
func (s State) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("addr", s.Addr), slog.String("token", RedactedToken),
		slog.Int("pid", s.PID), slog.Int64("started_at_ns", s.StartedAtNs),
	)
}

// MarshalJSON 输出屏蔽 Token 的 JSON（不是文件格式）；写文件只经 [Write]。
func (s State) MarshalJSON() ([]byte, error) {
	return json.Marshal(fileDoc{Version: Version, Addr: s.Addr, Token: RedactedToken, PID: s.PID, StartedAtNs: s.StartedAtNs})
}

// Validate 检查 State 的各字段合法：addr 是 IP 字面量回环地址加端口 1–65535（不接受主机名、zone、IPv4 映射地址与非规范写法），
// token 是 [TokenBytes] 字节的 Base64URL（无填充）编码，pid 与 started_at_ns 为正。
// 返回的错误都满足 errors.Is(err, ErrInvalid)，错误信息不含 Token。
func (s State) Validate() error {
	ap, err := netip.ParseAddrPort(s.Addr)
	switch {
	case err != nil:
		return fmt.Errorf("%w: addr 不是 IP:端口: %q", ErrInvalid, s.Addr)
	case ap.Addr().Zone() != "" || ap.Addr().Is4In6() || ap.String() != s.Addr:
		return fmt.Errorf("%w: addr 不是规范的回环地址写法: %q", ErrInvalid, s.Addr)
	case !ap.Addr().IsLoopback():
		return fmt.Errorf("%w: addr 不是回环地址: %q", ErrInvalid, s.Addr)
	case ap.Port() == 0:
		return fmt.Errorf("%w: addr 端口不能为 0: %q", ErrInvalid, s.Addr)
	}
	// encoding/base64 即使在 Strict 模式下也会静默忽略 \r 和 \n，所以必须先断言编码后的长度恰好吻合，
	// 否则带换行的 token 会绕过校验。
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s.Token)
	if len(s.Token) != base64.RawURLEncoding.EncodedLen(TokenBytes) || err != nil || len(raw) != TokenBytes {
		return fmt.Errorf("%w: token 不是 %d 字节的 Base64URL（无填充）编码", ErrInvalid, TokenBytes)
	}
	if s.PID <= 0 {
		return fmt.Errorf("%w: pid 必须为正", ErrInvalid)
	}
	if s.StartedAtNs <= 0 {
		return fmt.Errorf("%w: started_at_ns 必须为正", ErrInvalid)
	}
	return nil
}

// Path 返回数据目录下状态文件的路径。
func Path(dataDir string) string { return filepath.Join(dataDir, FileName) }

// ValidateFileName 检查自定义状态文件名：必须是非空的纯文件名（不含路径分隔符、冒号、NUL，不是 "." 或 ".."），
// 且以 ".json" 结尾并有文件名主体（不接受单独的 ".json"）。网关（gateway-api.json）等同机服务经 [WriteFile] / [ReadFile] / [RemoveFile] 复用本包的格式与权限口径时用它约束文件名。
//
// 冒号在三个平台上一律拒绝，不依赖 [filepath.VolumeName]：它只在 Windows 上识别盘符，Unix 上恒返回空串，
// 会放过 "C:x.json"；NTFS 备用数据流（"x.json:stream"）在 Windows 上也不属于卷名。
func ValidateFileName(name string) error {
	switch {
	case name == "" || name == "." || name == "..":
		return fmt.Errorf("apistate: 状态文件名 %q 不合法", name)
	case strings.ContainsAny(name, `/\:`) || strings.ContainsRune(name, 0) || filepath.Base(name) != name || filepath.VolumeName(name) != "":
		return fmt.Errorf("apistate: 状态文件名 %q 不是纯文件名", name)
	case !strings.HasSuffix(name, ".json") || name == ".json":
		return fmt.Errorf("apistate: 状态文件名 %q 必须是带文件名主体、以 .json 结尾的名称", name)
	}
	return nil
}

// Write 校验 s 后把它原子地写成 <dataDir>/api.json：先在同目录创建临时文件（权限 0600）并写入、fsync，
// 再重命名覆盖目标；任一步失败都会删除临时文件，原有的 api.json 保持不变。
// Windows 上目标正被别的进程读取时，重命名会遇到共享冲突，此时有界重试（见 [IsSharingConflict]），超过上限才返回错误。
// 写入 Token 之前临时文件已被收紧到仅本人可访问（POSIX 0600；Windows 是受保护的私有 DACL，并经同一个句柄复核，复核失败则不写入）。
// 写入的版本固定为 [Version]。dataDir 必须已存在。
func Write(dataDir string, s State) error { return WriteFile(dataDir, FileName, s) }

// WriteFile 与 [Write] 完全相同，只是文件名由 name 指定（须通过 [ValidateFileName]），供网关的 gateway-api.json 等复用同一套格式与权限口径。
func WriteFile(dataDir, name string, s State) error {
	if dataDir == "" {
		return errors.New("apistate: 数据目录不能为空")
	}
	if err := ValidateFileName(name); err != nil {
		return err
	}
	if err := s.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(fileDoc{Version: Version, Addr: s.Addr, Token: s.Token, PID: s.PID, StartedAtNs: s.StartedAtNs})
	if err != nil {
		return fmt.Errorf("apistate: 编码状态文件: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dataDir, name+".tmp-*") // CreateTemp 以 0600 创建
	if err != nil {
		return fmt.Errorf("apistate: 创建临时文件: %w", err)
	}
	tmpName := tmp.Name()
	fail := func(step string, err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("apistate: %s: %w", step, err)
	}
	if err := restrictFile(tmp); err != nil {
		return fail("设置或确认临时文件权限", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail("写临时文件", err)
	}
	if err := tmp.Sync(); err != nil {
		return fail("fsync 临时文件", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("apistate: 关闭临时文件: %w", err)
	}
	if err := replaceStateFile(tmpName, filepath.Join(dataDir, name)); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("apistate: 重命名为 %s: %w", name, err)
	}
	syncDir(dataDir) // 尽力而为：让重命名本身也落盘
	return nil
}

// Read 读取并校验 <dataDir>/api.json。返回值语义见包注释：只有 err == nil 时 State 才可用于连接。
func Read(dataDir string) (State, error) { return ReadFile(dataDir, FileName) }

// ReadFile 与 [Read] 完全相同，只是文件名由 name 指定（须通过 [ValidateFileName]，否则返回 [ErrInvalid]）。
func ReadFile(dataDir, name string) (State, error) {
	if err := ValidateFileName(name); err != nil {
		return State{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	p := filepath.Join(dataDir, name)
	lfi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, ErrNotRunning
	}
	if err != nil {
		return State{}, fmt.Errorf("apistate: 检查状态文件: %w", err)
	}
	if !lfi.Mode().IsRegular() {
		return State{}, fmt.Errorf("%w: %s 不是普通文件（模式 %s），不跟随符号链接", ErrInvalid, name, lfi.Mode().Type())
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, ErrNotRunning
	}
	if err != nil {
		return State{}, fmt.Errorf("apistate: 打开状态文件: %w", err)
	}
	defer func() { _ = f.Close() }()
	// 对已打开的句柄再检查一次（含权限：POSIX 权限位、Windows 的 NTFS DACL，都在读取内容之前）：被读取的就是被校验的那个文件。不比较 Lstat 与句柄是否同一文件：
	// Write 的原子重命名随时可能合法地替换 api.json，那不是“被篡改”，只会让读者读到新的完整版本。
	fi, err := f.Stat()
	if err != nil {
		return State{}, fmt.Errorf("apistate: 检查状态文件: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return State{}, fmt.Errorf("%w: %s 不是普通文件（模式 %s）", ErrInvalid, name, fi.Mode().Type())
	}
	if err := checkFilePerm(f, fi, name); err != nil {
		return State{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return State{}, fmt.Errorf("apistate: 读取状态文件: %w", err)
	}
	if len(data) > maxFileBytes {
		return State{}, fmt.Errorf("%w: 文件超过 %d 字节", ErrInvalid, maxFileBytes)
	}
	return parse(data)
}

// parse 严格解析文件内容。不用 json.Unmarshal 直接解到结构体：它对键名大小写不敏感、重复键取末值、缺失字段取零值，
// 与“字段固定、全部必填”的口径不符。
func parse(data []byte) (State, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return State{}, fmt.Errorf("%w: 内容不是 JSON 对象", ErrInvalid)
	}
	var (
		doc  fileDoc
		seen = map[string]bool{}
	)
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return State{}, fmt.Errorf("%w: JSON 键无法解析", ErrInvalid)
		}
		if seen[key] {
			return State{}, fmt.Errorf("%w: 字段 %q 重复", ErrInvalid, key)
		}
		seen[key] = true
		var dst any
		switch key {
		case "version":
			dst = &doc.Version
		case "addr":
			dst = &doc.Addr
		case "token":
			dst = &doc.Token
		case "pid":
			dst = &doc.PID
		case "started_at_ns":
			dst = &doc.StartedAtNs
		default:
			return State{}, fmt.Errorf("%w: 未知字段 %q", ErrInvalid, key)
		}
		if err := dec.Decode(dst); err != nil {
			return State{}, fmt.Errorf("%w: 字段 %q 的值类型不符", ErrInvalid, key)
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return State{}, fmt.Errorf("%w: JSON 对象未正常结束", ErrInvalid)
	}
	if _, err := dec.Token(); err != io.EOF {
		return State{}, fmt.Errorf("%w: JSON 对象之后还有多余内容", ErrInvalid)
	}
	for _, k := range []string{"version", "addr", "token", "pid", "started_at_ns"} {
		if !seen[k] {
			return State{}, fmt.Errorf("%w: 缺少字段 %q", ErrInvalid, k)
		}
	}
	if doc.Version != Version {
		return State{}, fmt.Errorf("%w: 不认识的 version %d（只认识 %d）", ErrInvalid, doc.Version, Version)
	}
	s := State{Addr: doc.Addr, Token: doc.Token, PID: doc.PID, StartedAtNs: doc.StartedAtNs}
	if err := s.Validate(); err != nil {
		return State{}, err
	}
	return s, nil
}

// Remove 删除 <dataDir>/api.json，但只在文件内容仍是 expect（比较 token，常量时间）时才删：
// 文件已不存在返回 nil；内容已是别的实例写的（token 不同）也返回 nil 且不删除，避免误删新实例的文件；
// 文件存在但无法读取或解析时返回错误且不删除（无法确认它是自己的）。
// 这里的“读 → 比较 → 删除”不是原子的，依赖数据目录单实例锁保证同一时刻只有一个写入者。
func Remove(dataDir string, expect State) error { return RemoveFile(dataDir, FileName, expect) }

// RemoveFile 与 [Remove] 完全相同，只是文件名由 name 指定（须通过 [ValidateFileName]）。
func RemoveFile(dataDir, name string, expect State) error {
	if err := ValidateFileName(name); err != nil {
		return err
	}
	cur, err := readForRemove(dataDir, name)
	if errors.Is(err, ErrNotRunning) {
		return nil
	}
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(cur.Token), []byte(expect.Token)) != 1 {
		return nil
	}
	if err := removeStateFile(filepath.Join(dataDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("apistate: 删除 %s: %w", name, err)
	}
	return nil
}

// readForRemove 与 Read 同一口径，区别只在不做 POSIX 权限检查：权限被改宽的文件仍应能被它的写入者清理。
func readForRemove(dataDir, name string) (State, error) {
	p := filepath.Join(dataDir, name)
	lfi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, ErrNotRunning
	}
	if err != nil {
		return State{}, fmt.Errorf("apistate: 检查状态文件: %w", err)
	}
	if !lfi.Mode().IsRegular() {
		return State{}, fmt.Errorf("%w: %s 不是普通文件", ErrInvalid, name)
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, ErrNotRunning
	}
	if err != nil {
		return State{}, fmt.Errorf("apistate: 读取状态文件: %w", err)
	}
	if len(data) > maxFileBytes {
		return State{}, fmt.Errorf("%w: 文件超过 %d 字节", ErrInvalid, maxFileBytes)
	}
	return parse(data)
}
