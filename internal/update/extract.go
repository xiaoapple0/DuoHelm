package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// 安全解压器（Issue #87 P8.2a-2）：把已通过 SHA-256 校验的更新包（.tar.gz / .zip）解到一个全新的目录，
// 防 Zip Slip 与 Zip Bomb。它只做“解压”，不判断包是否可信——可信性由清单签名与制品摘要负责（见包注释）。
//
// 策略一律 Fail-Closed：任何一个条目不合规，整包拒绝，并清理已经写出的全部内容。
//   - 条目类型只放行普通文件与目录；符号链接、硬链接、设备、FIFO、PAX 全局头、稀疏文件类型等一律拒绝；
//   - 条目路径必须是相对路径，拒绝绝对路径、盘符、含 ".." 的穿越、反斜杠、冒号（NTFS 备用数据流）、控制字符、
//     Windows 保留设备名、以点或空格结尾的名字、空路径段与过深过长的路径；大小写折叠后相同的两个条目视为重名；
//   - 目标目录必须不存在或为空的真目录（不是符号链接）：解压树里从一开始就没有链接，而包里又不允许出现链接，
//     所以写入不可能经链接逃出目标目录；文件以 O_EXCL 创建，不覆盖已有内容；
//   - 限额：条目数、单文件字节数、总解压字节数。限额按“实际读出的字节”计，不信任头里声明的大小
//     （zip 头里的 UncompressedSize 与 tar 头的 Size 都可能撒谎）；声明值超限则在读取前就拒绝；
//   - 文件权限归一：含任一可执行位的一律 0755，其余 0644；不保留 setuid / setgid / sticky 与所有者，目录一律 0755；
//     修改时间不保留。
//
// 已知边界：并发的本机恶意进程在解压过程中把目标目录内的子目录换成链接属于 TOCTOU，不在本包防护范围
// （目标目录应是更新器自己创建的私有临时目录）；macOS 上 Unicode 规范化（NFC / NFD）不同但视觉相同的重名只靠
// 大小写折叠判重，不做规范化。

// 哨兵错误，调用方用 errors.Is 判断。
var (
	// ErrUnsafeArchive 表示压缩包含不合规条目（路径穿越、链接、特殊文件、重名等）或结构非法。
	ErrUnsafeArchive = errors.New("压缩包含不安全的条目")
	// ErrArchiveTooLarge 表示条目数、单文件大小或总解压字节数超出 [Limits]（防 Zip Bomb）。
	ErrArchiveTooLarge = errors.New("压缩包超出解压限额")
	// ErrUnsupportedFormat 表示 format 不是可解压的 "tar.gz" 或 "zip"。
	ErrUnsupportedFormat = errors.New("不支持的压缩包格式")
	// ErrInvalidLimits 表示 [Limits] 里有非正数或过大的限额。
	ErrInvalidLimits = errors.New("解压限额非法")
)

// 路径形状上限。它们只约束条目名本身，与 Limits 里的字节数限额无关。
const (
	maxEntryPath      = 1024
	maxEntryComponent = 255
	maxEntryDepth     = 64
	maxLimitValue     = 1 << 50
	// tarOverhead 是 tar 流里每个条目允许的头与填充开销，用来给解压后的 tar 流设总字节上限
	// （总上限 = MaxTotalSize + MaxFiles × tarOverhead + tarBase），防止头部与填充本身被拿来当炸弹。
	tarOverhead = 8 << 10
	tarBase     = 1 << 20
)

// Limits 是解压限额。三项都必须为正数：零值不是“不限制”，而是非法（[ErrInvalidLimits]）。
type Limits struct {
	MaxFiles     int   // 条目总数（含目录）
	MaxFileSize  int64 // 单个文件解压后的字节数
	MaxTotalSize int64 // 全部文件解压后的总字节数
}

// DefaultLimits 返回更新包的默认限额：10000 个条目、单文件 512 MiB、总计 2 GiB。
func DefaultLimits() Limits {
	return Limits{MaxFiles: 10000, MaxFileSize: 512 << 20, MaxTotalSize: 2 << 30}
}

func (l Limits) validate() error {
	if l.MaxFiles <= 0 || l.MaxFileSize <= 0 || l.MaxTotalSize <= 0 ||
		l.MaxFileSize > maxLimitValue || l.MaxTotalSize > maxLimitValue || int64(l.MaxFiles) > maxLimitValue {
		return fmt.Errorf("%w: %+v", ErrInvalidLimits, l)
	}
	return nil
}

func unsafeEntry(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsafeArchive, fmt.Sprintf(format, args...))
}

// Extract 把 archivePath 按 format（"tar.gz" 或 "zip"）解压到 dest，语义见 [ExtractTarGz] 与 [ExtractZip]。
// archivePath 必须是普通文件。
func Extract(archivePath, format, dest string, lim Limits) error {
	if err := lim.validate(); err != nil {
		return err
	}
	if format != "tar.gz" && format != "zip" {
		return fmt.Errorf("%w: %q", ErrUnsupportedFormat, format)
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("打开压缩包: %w", err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("读取压缩包信息: %w", err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%w: %s 不是普通文件", ErrUnsafeArchive, archivePath)
	}
	if format == "zip" {
		return ExtractZip(f, st.Size(), dest, lim)
	}
	return ExtractTarGz(f, dest, lim)
}

// ExtractTarGz 把 gzip 压缩的 tar 流解压到 dest。dest 须不存在（会创建）或是空目录；失败时清理已写出的全部内容
// （自己创建的 dest 整个删除，原本就存在的空 dest 清空）。成功前会读完整个 gzip 流，使截断与校验错误被发现。
func ExtractTarGz(r io.Reader, dest string, lim Limits) (err error) {
	if err := lim.validate(); err != nil {
		return err
	}
	x, err := newExtractor(dest, lim)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			x.cleanup()
		}
	}()

	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("%w: gzip 头非法: %v", ErrUnsafeArchive, err)
	}
	defer func() { _ = gz.Close() }()
	br := &budgetReader{r: gz, left: lim.MaxTotalSize + int64(lim.MaxFiles)*tarOverhead + tarBase}
	tr := tar.NewReader(br)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return wrapReadErr("读取 tar 条目", err)
		}
		if err := x.countEntry(); err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = x.addDir(hdr.Name)
		case tar.TypeReg:
			err = x.addFile(hdr.Name, hdr.Mode, hdr.Size, tr)
		default:
			err = unsafeEntry("条目 %q 的类型 %q 不是普通文件或目录（链接、设备等一律拒绝）", hdr.Name, string(hdr.Typeflag))
		}
		if err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.Discard, br); err != nil {
		return wrapReadErr("读取 gzip 尾部", err)
	}
	return nil
}

// ExtractZip 把 zip 归档解压到 dest，dest 与失败清理的语义同 [ExtractTarGz]。
func ExtractZip(ra io.ReaderAt, size int64, dest string, lim Limits) (err error) {
	if err := lim.validate(); err != nil {
		return err
	}
	x, err := newExtractor(dest, lim)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			x.cleanup()
		}
	}()

	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return fmt.Errorf("%w: zip 结构非法: %v", ErrUnsafeArchive, err)
	}
	if len(zr.File) > lim.MaxFiles {
		return fmt.Errorf("%w: 条目数 %d 超过上限 %d", ErrArchiveTooLarge, len(zr.File), lim.MaxFiles)
	}
	for _, f := range zr.File {
		if err := x.countEntry(); err != nil {
			return err
		}
		if f.Flags&0x1 != 0 {
			return unsafeEntry("条目 %q 已加密，不支持", f.Name)
		}
		mode := f.Mode()
		switch {
		case mode.IsDir():
			err = x.addDir(f.Name)
		case mode.IsRegular():
			// 以 / 结尾的名字在 zip 读取端一定被判为目录（上面的分支），所以这里的名字不会以 / 结尾。
			err = x.addZipFile(f, mode)
		default:
			err = unsafeEntry("条目 %q 的类型 %s 不是普通文件或目录（符号链接、设备等一律拒绝）", f.Name, mode.Type())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func wrapReadErr(what string, err error) error {
	if errors.Is(err, ErrArchiveTooLarge) {
		return err
	}
	return fmt.Errorf("%w: %s: %v", ErrUnsafeArchive, what, err)
}

type claim struct {
	exact string
	dir   bool
}

type extractor struct {
	dest    string
	created bool // dest 是本次创建的
	lim     Limits
	entries int
	total   int64
	claimed map[string]claim // 大小写折叠后的路径 → 已占用者
}

// newExtractor 准备 dest：不存在则创建；已存在则必须是空的真目录（不是符号链接）。
func newExtractor(dest string, lim Limits) (*extractor, error) {
	if dest == "" {
		return nil, errors.New("解压目标目录不得为空")
	}
	abs, err := filepath.Abs(dest)
	if err != nil {
		return nil, fmt.Errorf("解析解压目标目录: %w", err)
	}
	x := &extractor{dest: abs, lim: lim, claimed: map[string]claim{}}
	st, err := os.Lstat(abs)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return nil, fmt.Errorf("创建解压目标目录: %w", err)
		}
		x.created = true
	case err != nil:
		return nil, fmt.Errorf("检查解压目标目录: %w", err)
	case !st.IsDir():
		return nil, fmt.Errorf("解压目标 %s 已存在且不是目录（符号链接也不接受）", abs)
	default:
		ents, err := os.ReadDir(abs)
		if err != nil {
			return nil, fmt.Errorf("读取解压目标目录: %w", err)
		}
		if len(ents) != 0 {
			return nil, fmt.Errorf("解压目标目录 %s 非空", abs)
		}
	}
	return x, nil
}

// cleanup 删除本次写出的全部内容：自己创建的 dest 整个删除，原本存在的空 dest 清空（它解压前就是空的）。
func (x *extractor) cleanup() {
	if x.created {
		_ = os.RemoveAll(x.dest)
		return
	}
	ents, err := os.ReadDir(x.dest)
	if err != nil {
		return
	}
	for _, e := range ents {
		_ = os.RemoveAll(filepath.Join(x.dest, e.Name()))
	}
}

func (x *extractor) countEntry() error {
	x.entries++
	if x.entries > x.lim.MaxFiles {
		return fmt.Errorf("%w: 条目数超过上限 %d", ErrArchiveTooLarge, x.lim.MaxFiles)
	}
	return nil
}

func (x *extractor) addDir(name string) error {
	rel, err := cleanEntryName(name, true)
	if err != nil {
		return err
	}
	if rel == "" { // "./" 根目录条目：dest 本身已存在
		return nil
	}
	if err := x.claim(rel, true); err != nil {
		return err
	}
	full, err := x.target(rel)
	if err != nil {
		return err
	}
	return os.MkdirAll(full, 0o755)
}

func (x *extractor) addFile(name string, mode int64, declared int64, r io.Reader) error {
	rel, err := cleanEntryName(name, false)
	if err != nil {
		return err
	}
	if rel == "" {
		return unsafeEntry("文件条目名 %q 没有文件名", name)
	}
	return x.writeFile(rel, name, fileMode(mode&0o777), declared, r)
}

func (x *extractor) addZipFile(f *zip.File, mode os.FileMode) error {
	rel, err := cleanEntryName(f.Name, false)
	if err != nil {
		return err
	}
	if rel == "" {
		return unsafeEntry("文件条目名 %q 没有文件名", f.Name)
	}
	declared := int64(-1) // 超过 int64 的声明值视为超限
	if f.UncompressedSize64 <= uint64(maxLimitValue) {
		declared = int64(f.UncompressedSize64)
	}
	rc, err := f.Open()
	if err != nil {
		return unsafeEntry("无法读取条目 %q: %v", f.Name, err)
	}
	defer func() { _ = rc.Close() }()
	return x.writeFile(rel, f.Name, fileMode(int64(mode.Perm())), declared, rc)
}

func fileMode(perm int64) os.FileMode {
	if perm&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// writeFile 写出一个普通文件。declared 是头里声明的大小（负数表示非法或超大），只用于提前拒绝，实际限额按读出的字节算。
func (x *extractor) writeFile(rel, name string, perm os.FileMode, declared int64, r io.Reader) error {
	if declared < 0 {
		return fmt.Errorf("%w: 条目 %q 声明的大小非法", ErrArchiveTooLarge, name)
	}
	if declared > x.lim.MaxFileSize {
		return fmt.Errorf("%w: 条目 %q 声明 %d 字节，超过单文件上限 %d", ErrArchiveTooLarge, name, declared, x.lim.MaxFileSize)
	}
	if declared > x.lim.MaxTotalSize-x.total {
		return fmt.Errorf("%w: 加上条目 %q 后超过总上限 %d", ErrArchiveTooLarge, name, x.lim.MaxTotalSize)
	}
	if err := x.claim(rel, false); err != nil {
		return err
	}
	full, err := x.target(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("创建目录: %w", err)
	}
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("创建文件 %q: %w", rel, err)
	}
	budget := min(x.lim.MaxFileSize, x.lim.MaxTotalSize-x.total)
	n, copyErr := io.Copy(f, io.LimitReader(r, budget+1))
	closeErr := f.Close()
	x.total += n
	switch {
	case copyErr != nil:
		return wrapReadErr(fmt.Sprintf("解压条目 %q", name), copyErr)
	case n > budget:
		return fmt.Errorf("%w: 条目 %q 超过单文件上限 %d 或总上限 %d", ErrArchiveTooLarge, name, x.lim.MaxFileSize, x.lim.MaxTotalSize)
	case closeErr != nil:
		return fmt.Errorf("写入文件 %q: %w", rel, closeErr)
	}
	return nil
}

// target 把已校验的相对路径（正斜杠）映射到 dest 下的真实路径；再做一次包含检查作为纵深防御，
// 万一 cleanEntryName 有疏漏也不会写到 dest 之外。
func (x *extractor) target(rel string) (string, error) {
	full := filepath.Join(x.dest, filepath.FromSlash(rel))
	r, err := filepath.Rel(x.dest, full)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return "", unsafeEntry("条目路径 %q 逃出了解压目录", rel)
	}
	return full, nil
}

// claim 登记 rel 及其全部父目录：同一路径（大小写折叠后）只能被占用一次，文件与目录不得同名，
// 目录条目可以重复出现（含被先前文件的隐式父目录占用）。
func (x *extractor) claim(rel string, dir bool) error {
	parts := strings.Split(rel, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		leafFile := i == len(parts)-1 && !dir
		key := strings.ToLower(p)
		if c, ok := x.claimed[key]; ok {
			switch {
			case c.exact != p:
				return unsafeEntry("路径 %q 与 %q 仅大小写不同，在不区分大小写的文件系统上会互相覆盖", p, c.exact)
			case leafFile || !c.dir:
				return unsafeEntry("路径 %q 重复出现，或同时被用作文件与目录", p)
			}
			continue
		}
		x.claimed[key] = claim{exact: p, dir: !leafFile}
	}
	return nil
}

var reservedDeviceNames = func() map[string]bool {
	m := map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}
	for i := 1; i <= 9; i++ {
		m[fmt.Sprintf("COM%d", i)] = true
		m[fmt.Sprintf("LPT%d", i)] = true
	}
	return m
}()

// cleanEntryName 校验并规范化条目名，返回以正斜杠分隔、不含首尾斜杠的相对路径；
// 目录条目 "./" 返回 ""（表示根）。只允许开头的 "./"，其余位置的 "." 与任何 ".." 都拒绝。
func cleanEntryName(name string, isDir bool) (string, error) {
	if name == "" {
		return "", unsafeEntry("条目名为空")
	}
	if len(name) > maxEntryPath {
		return "", unsafeEntry("条目名超过 %d 字节", maxEntryPath)
	}
	if !utf8.ValidString(name) {
		return "", unsafeEntry("条目名 %q 不是合法 UTF-8", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`\:*?"<>|`, r) {
			return "", unsafeEntry("条目名 %q 含非法字符 %q（控制字符、反斜杠、冒号等）", name, r)
		}
	}
	if strings.HasPrefix(name, "/") {
		return "", unsafeEntry("条目名 %q 是绝对路径", name)
	}
	trimmed := name
	if strings.HasSuffix(trimmed, "/") {
		if !isDir {
			return "", unsafeEntry("文件条目名 %q 以 / 结尾", name)
		}
		trimmed = strings.TrimSuffix(trimmed, "/")
	}
	var out []string
	for i, p := range strings.Split(trimmed, "/") {
		switch {
		case p == "":
			return "", unsafeEntry("条目名 %q 含空路径段", name)
		case p == "." && i == 0:
			continue
		case p == "." || p == "..":
			return "", unsafeEntry("条目名 %q 含 %q 路径段（路径穿越）", name, p)
		case len(p) > maxEntryComponent:
			return "", unsafeEntry("条目名 %q 的路径段超过 %d 字节", name, maxEntryComponent)
		case strings.HasSuffix(p, ".") || strings.HasSuffix(p, " "):
			return "", unsafeEntry("条目名 %q 的路径段 %q 以点或空格结尾（Windows 会静默改名）", name, p)
		}
		base := strings.ToUpper(p)
		if i := strings.IndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
		if reservedDeviceNames[base] {
			return "", unsafeEntry("条目名 %q 的路径段 %q 是 Windows 保留设备名", name, p)
		}
		out = append(out, p)
	}
	if len(out) > maxEntryDepth {
		return "", unsafeEntry("条目名 %q 嵌套超过 %d 层", name, maxEntryDepth)
	}
	return strings.Join(out, "/"), nil
}

// budgetReader 限制从底层读出的总字节数；超出时返回 [ErrArchiveTooLarge]，恰好读完不算超限。
type budgetReader struct {
	r    io.Reader
	left int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.left <= 0 {
		var one [1]byte
		n, err := b.r.Read(one[:])
		if n > 0 {
			return 0, fmt.Errorf("%w: 解压后的数据流超过总字节数上限", ErrArchiveTooLarge)
		}
		return 0, err
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
}
