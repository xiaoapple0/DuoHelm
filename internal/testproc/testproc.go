// Package testproc 为测试提供进程树的观察、存活判断与清理。
//
// 按裸 PID 判断会出错：Windows 在父进程退出后不改写子进程记录的父 PID，PID 又会复用，只沿父 PID 遍历会把无关进程
// 算成后代；原进程退出后同一个 PID 可能属于另一个进程，按 PID 探活与终止会误判、误杀。本包因此：
//   - 计算后代时，在 Windows 上要求子进程的启动时间不早于父进程；
//   - 登记之后只经引用（Ref）判断存活与终止：Windows 持有进程句柄；POSIX 仍按 PID 判断，但一旦观察到进程退出
//     （含僵尸）就永久记住，之后不再向该 PID 发信号。
//
// 只记录进程的 PID、父 PID、进程名、启动时间与是否命中识别标记。命令行可能含敏感参数，不返回、不保存、不输出。
//
// 限制：某个中间进程先退出后，它的子进程无法再经进程表关联到根进程。
package testproc

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ErrGone 表示要登记的进程已经退出（或不存在）。
var ErrGone = errors.New("testproc: 进程已退出")

// errStale 表示同一个 PID 上的进程与快照对不上，快照需要重读。
var errStale = errors.New("testproc: 进程与快照对不上")

const (
	captureRounds = 3                // Capture 在快照过期时最多读取进程表的次数
	queryTimeout  = 60 * time.Second // 单次进程表查询命令的上限；慢 CI 上 PowerShell 冷启动可能要很久
	pollInterval  = 20 * time.Millisecond
	stderrLimit   = 2048 // 查询失败时附进错误的 stderr 上限（字节）
)

// Info 是进程的一次观察结果。
type Info struct {
	PID, PPID int
	Name      string
	Start     time.Time // 零值表示读不到
	Marked    bool      // 命令行是否包含 Capture 的识别标记；Open 不检查，恒为 false
}

// String 只含 PID、父 PID、进程名与启动时间。
func (i Info) String() string {
	start := "unknown"
	if !i.Start.IsZero() {
		start = i.Start.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("pid=%d ppid=%d name=%q start=%s", i.PID, i.PPID, i.Name, start)
}

// Ref 是对一个已登记进程的引用。用完须 Close。
type Ref struct {
	info   Info
	os     osRef
	closed bool
}

// Info 返回登记时的观察结果。
func (r *Ref) Info() Info { return r.info }

// String 同 Info.String。
func (r *Ref) String() string { return r.info.String() }

// Alive 报告登记时的那个进程是否仍在运行。无法判断时按“仍在运行”处理，让断言暴露问题。
func (r *Ref) Alive() bool { return r.os.alive() }

// Kill 终止登记时的那个进程（只此一个，不含子进程）；进程已退出时什么都不做。
func (r *Ref) Kill() {
	if !r.closed {
		r.os.kill()
	}
}

// Close 释放引用占用的系统资源，可重复调用。关闭后不得再靠它判断存活。
func (r *Ref) Close() {
	if !r.closed {
		r.closed = true
		r.os.close()
	}
}

// Descendants 由进程表计算 root 的全部后代（不含 root），按广度优先排列。
//
// checkStart 为真时，启动时间早于父进程的“子进程”记录的是一个已退出、PID 被复用的旧父进程，它与它的子孙都不算后代
// （启动时间相同算后代）；root 或任何候选后代读不到启动时间时返回错误。root 不在表中返回错误。
func Descendants(table []Info, root int, checkStart bool) ([]Info, error) {
	var top *Info
	children := map[int][]Info{}
	for _, p := range table {
		if p.PID == root {
			top = &p
		}
		children[p.PPID] = append(children[p.PPID], p)
	}
	if top == nil {
		return nil, fmt.Errorf("testproc: 进程表里没有根进程 %d", root)
	}
	if checkStart && top.Start.IsZero() {
		return nil, fmt.Errorf("testproc: 根进程缺少启动时间：%s", top)
	}
	seen := map[int]bool{root: true}
	queue := []Info{*top}
	for i := 0; i < len(queue); i++ {
		parent := queue[i]
		for _, c := range children[parent.PID] {
			if seen[c.PID] {
				continue
			}
			if checkStart {
				if c.Start.IsZero() {
					return nil, fmt.Errorf("testproc: 候选后代缺少启动时间：%s", c)
				}
				if c.Start.Before(parent.Start) {
					continue
				}
			}
			seen[c.PID] = true
			queue = append(queue, c)
		}
	}
	return queue[1:], nil
}

// Capture 读取进程表，登记 root 的全部后代。marker 非空时，命令行含它的进程的 Info.Marked 为真。
//
// 快照之后某个进程已退出（或 PID 已换成别的进程）时，关闭本轮全部引用并重读整张进程表；不会把它当作“已退出”丢掉。
func Capture(root int, marker string) ([]*Ref, error) {
	return capture(root, checkStart, func() ([]Info, error) { return readTable(marker) }, openInfo)
}

func capture(root int, checkStart bool, read func() ([]Info, error), open func(Info) (*Ref, error)) ([]*Ref, error) {
	var last error
	for range captureRounds {
		table, err := read()
		if err != nil {
			return nil, err
		}
		found, err := Descendants(table, root, checkStart)
		if err != nil {
			return nil, err
		}
		refs, err := openAll(found, open)
		switch {
		case err == nil:
			return refs, nil
		case errors.Is(err, ErrGone), errors.Is(err, errStale):
			last = err
		default:
			return nil, err
		}
	}
	return nil, fmt.Errorf("testproc: 读了 %d 次进程表仍与实际进程对不上: %w", captureRounds, last)
}

// openAll 逐个登记；任何一个失败都关闭已经打开的引用。
func openAll(infos []Info, open func(Info) (*Ref, error)) ([]*Ref, error) {
	refs := make([]*Ref, 0, len(infos))
	for _, info := range infos {
		ref, err := open(info)
		if err != nil {
			for _, r := range refs {
				r.Close()
			}
			return nil, fmt.Errorf("testproc: 登记 %s: %w", info, err)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// WaitGone 在同一个期限内等待全部进程退出，返回到期后仍在运行的引用。
func WaitGone(refs []*Ref, timeout time.Duration) []*Ref {
	deadline := time.Now().Add(timeout)
	left := refs
	for {
		expired := !time.Now().Before(deadline)
		var alive []*Ref
		for _, r := range left {
			if r.Alive() {
				alive = append(alive, r)
			}
		}
		if len(alive) == 0 || expired {
			return alive
		}
		left = alive
		time.Sleep(pollInterval)
	}
}

// TB 是 RequireGone 需要的 testing.TB 子集；单独声明是为了能用替身验证失败路径。
type TB interface {
	Helper()
	Errorf(format string, args ...any)
}

// RequireGone 断言全部进程在期限内退出：每个残留报一条错误；有残留且 scene 非 nil 时再附一次现场（如 daemon 日志）。
func RequireGone(t TB, refs []*Ref, timeout time.Duration, scene func() string) {
	t.Helper()
	left := WaitGone(refs, timeout)
	for _, r := range left {
		t.Errorf("进程在 %v 后仍然存活：%s", timeout, r)
	}
	if len(left) > 0 && scene != nil {
		t.Errorf("残留进程的现场：\n%s", scene())
	}
}

// queryError 包装进程表查询命令的失败，附上截断后的 stderr；只有退出码时看不出原因。
// 不附 stdout：里面可能有命令行。
func queryError(ctxErr, err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if msg := strings.TrimSpace(string(exit.Stderr)); msg != "" {
			if len(msg) > stderrLimit {
				msg = strings.ToValidUTF8(msg[:stderrLimit], "") + "…"
			}
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return fmt.Errorf("testproc: 读取进程表失败: %w", errors.Join(ctxErr, err))
}

// ---- 进程表解析 ----
//
// 解析失败的错误只给行号，不带原文：原文可能含命令行。

// splitColumns 从行首切出 n 个以空白分隔的列，rest 是其余部分（内部空白原样保留）。
func splitColumns(line string, n int) (cols []string, rest string, ok bool) {
	rest = strings.TrimSpace(line)
	for range n {
		if rest == "" {
			return nil, "", false
		}
		end := strings.IndexFunc(rest, unicode.IsSpace)
		if end < 0 {
			end = len(rest)
		}
		cols = append(cols, rest[:end])
		rest = strings.TrimLeftFunc(rest[end:], unicode.IsSpace)
	}
	return cols, rest, true
}

// eachLine 对每个非空行调用 parse；一行都没有时返回错误。
func eachLine(out string, parse func(line string) error) error {
	lines := 0
	for i, line := range strings.Split(strings.TrimPrefix(out, "\uFEFF"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if err := parse(line); err != nil {
			return fmt.Errorf("testproc: 进程表第 %d 行无法解析: %w", i+1, err)
		}
		lines++
	}
	if lines == 0 {
		return errors.New("testproc: 进程表为空")
	}
	return nil
}

var errColumns = errors.New("缺列")

func parsePIDs(pid, ppid string) (int, int, error) {
	p, err1 := strconv.Atoi(pid)
	pp, err2 := strconv.Atoi(ppid)
	if err1 != nil || err2 != nil || p < 0 || pp < 0 {
		return 0, 0, errors.New("PID 不是非负整数")
	}
	return p, pp, nil
}

// filetimeUnixEpoch 是 1970-01-01 对应的 Windows FILETIME（自 1601 年起的 100 纳秒数）。
const filetimeUnixEpoch = 116444736000000000

// parseWindowsTable 解析“PID 父PID 启动时间(FILETIME，0 为缺失) 标记(0/1) 进程名”。
func parseWindowsTable(out string) ([]Info, error) {
	var table []Info
	err := eachLine(out, func(line string) error {
		cols, name, ok := splitColumns(line, 4)
		if !ok || name == "" {
			return errColumns
		}
		pid, ppid, err := parsePIDs(cols[0], cols[1])
		if err != nil {
			return err
		}
		ft, err := strconv.ParseInt(cols[2], 10, 64)
		if err != nil || ft < 0 {
			return errors.New("启动时间不是非负整数")
		}
		if cols[3] != "0" && cols[3] != "1" {
			return errors.New("标记列不是 0 或 1")
		}
		info := Info{PID: pid, PPID: ppid, Name: name, Marked: cols[3] == "1"}
		if ft != 0 {
			info.Start = time.Unix(0, (ft-filetimeUnixEpoch)*100).UTC()
		}
		table = append(table, info)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return table, nil
}

// parsePosixTable 解析 `ps -o pid= -o ppid= -o stat= -o lstart= -o command=`（LC_ALL=C，lstart 占五列）。
// 僵尸行视为已退出，不进结果。命令行只用来匹配 marker。Name 由 parsePosixNames 另行提供。
func parsePosixTable(out, marker string) ([]Info, error) {
	var table []Info
	err := eachLine(out, func(line string) error {
		cols, rest, ok := splitColumns(line, 3)
		if !ok {
			return errColumns
		}
		pid, ppid, err := parsePIDs(cols[0], cols[1])
		if err != nil {
			return err
		}
		if strings.HasPrefix(cols[2], "Z") {
			return nil
		}
		date, command, ok := splitColumns(rest, 5)
		if !ok {
			return errColumns
		}
		start, err := time.ParseInLocation(time.ANSIC, strings.Join(date, " "), time.Local)
		if err != nil {
			return errors.New("启动时间格式不对")
		}
		table = append(table, Info{PID: pid, PPID: ppid, Start: start, Marked: marker != "" && strings.Contains(command, marker)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return table, nil
}

// parsePosixNames 解析 `ps -o pid= -o ucomm=`，进程名取整个剩余部分（可含空格）。
func parsePosixNames(out string) (map[int]string, error) {
	names := map[int]string{}
	err := eachLine(out, func(line string) error {
		cols, name, ok := splitColumns(line, 1)
		if !ok || name == "" {
			return errColumns
		}
		pid, err := strconv.Atoi(cols[0])
		if err != nil || pid < 0 {
			return errors.New("PID 不是非负整数")
		}
		names[pid] = name
		return nil
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}
