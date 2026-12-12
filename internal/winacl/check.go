package winacl

import (
	"errors"
	"fmt"
	"strings"
)

// ErrInsecure 表示对象的 DACL 或所有者允许了白名单之外的主体（“过宽”）。
// 读取失败、未知 ACE 类型等“无法确认”的情况返回的是普通错误，不满足 errors.Is(err, ErrInsecure)，但同样是拒绝。
var ErrInsecure = errors.New("winacl: 访问控制过宽")

// 允许的主体与特殊主体（SID 字符串形式）。
const (
	sidSystem        = "S-1-5-18"     // NT AUTHORITY\SYSTEM
	sidAdministrator = "S-1-5-32-544" // BUILTIN\Administrators
	sidCreatorOwner  = "S-1-3-0"      // CREATOR OWNER：只在继承时被替换成真正的创建者
)

// ACE 类型与标志，取自 winnt.h；判定函数不调用系统 API，所以不依赖 golang.org/x/sys/windows，三平台都能测。
const (
	aceTypeAccessAllowed = 0
	aceTypeAccessDenied  = 1
	aceFlagInheritOnly   = 0x08
)

// ace 是 DACL 里的一条访问控制项。sid 是 SID 的字符串形式，只对允许 / 拒绝两种类型有意义。
type ace struct {
	typ   uint8
	flags uint8
	sid   string
}

// daclState 区分 DACL 的三种状态：缺失与 NULL 都等于“所有人完全访问”，必须判为过宽。
type daclState int

const (
	daclPresent daclState = iota
	daclMissing           // 安全描述符里没有 DACL（GetSecurityDescriptorDacl 报 present=false）
	daclNull              // 有 DACL 但为 NULL
)

// descriptor 是判定所需的安全描述符内容：所有者与 DACL。
type descriptor struct {
	owner string
	state daclState
	aces  []ace
}

// errUnsupportedACE 表示遇到了不认识的 ACE 类型。白名单之外的类型（对象 ACE、回调 ACE 等）不能静默跳过。
var errUnsupportedACE = errors.New("winacl: 不支持的 ACE 类型")

// evaluate 判定 d 是否“仅本人可访问”。currentSID 是当前用户的 SID 字符串；path 只用于错误信息与修复指引，
// isDir 决定指引是否带 (OI)(CI)。
func evaluate(d descriptor, currentSID, path string, isDir bool) error {
	switch d.state {
	case daclMissing:
		return fmt.Errorf("%w: %s 没有 DACL（所有人完全访问）。%s", ErrInsecure, path, repairHint(path, isDir, nil, false))
	case daclNull:
		return fmt.Errorf("%w: %s 的 DACL 为 NULL（所有人完全访问）。%s", ErrInsecure, path, repairHint(path, isDir, nil, false))
	}

	var offenders []string
	seen := map[string]bool{}
	flag := func(sid string) {
		if !seen[sid] {
			seen[sid] = true
			offenders = append(offenders, sid)
		}
	}
	if d.owner == "" {
		return fmt.Errorf("%w: 无法确认 %s 的所有者", ErrInsecure, path)
	}
	badOwner := !strings.EqualFold(d.owner, currentSID) && d.owner != sidAdministrator
	for i, a := range d.aces {
		switch a.typ {
		case aceTypeAccessDenied:
			// 拒绝项只会让访问更严，忽略。
		case aceTypeAccessAllowed:
			if allowedPrincipal(a.sid, currentSID) {
				continue
			}
			// 仅用于继承的 ACE 不作用于对象本身，但会被之后在目录里新建的文件继承：只有 CREATOR OWNER 会被
			// 替换成真正的创建者，可以豁免；其他主体（Users、Everyone……）照常算过宽。
			if a.flags&aceFlagInheritOnly != 0 && a.sid == sidCreatorOwner {
				continue
			}
			flag(a.sid)
		default:
			return fmt.Errorf("%w: %s 的第 %d 条 ACE 类型为 %d，无法确认是否仅本人可访问", errUnsupportedACE, path, i, a.typ)
		}
	}
	if len(offenders) == 0 && !badOwner {
		return nil
	}
	var problems []string
	if len(offenders) > 0 {
		problems = append(problems, "DACL 允许了 "+strings.Join(offenders, "、")+" 访问")
	}
	if badOwner {
		problems = append(problems, "所有者是 "+d.owner)
	}
	return fmt.Errorf("%w: %s 的%s（只允许当前用户 %s、SYSTEM 与 Administrators；所有者须为当前用户或 Administrators）。%s",
		ErrInsecure, path, strings.Join(problems, "，"), currentSID, repairHint(path, isDir, offenders, badOwner))
}

func allowedPrincipal(sid, currentSID string) bool {
	return strings.EqualFold(sid, currentSID) || sid == sidSystem || sid == sidAdministrator
}

// repairHint 给出手动修复指引（内核不会自动修改已存在对象的权限）。目录要带 (OI)(CI) 继承标志并保留 SYSTEM，
// 否则目录里已有与之后新建的文件会丢掉权限；文件不带继承标志。icacls 的 /remove 接受 *SID 形式。
func repairHint(path string, isDir bool, offenders []string, badOwner bool) string {
	grant := `"%USERNAME%:F" "SYSTEM:F"`
	if isDir {
		grant = `"%USERNAME%:(OI)(CI)F" "SYSTEM:(OI)(CI)F"`
	}
	hint := fmt.Sprintf(`修复: icacls "%s" /inheritance:r /grant:r %s`, path, grant)
	for _, sid := range offenders {
		hint += fmt.Sprintf(` /remove "*%s"`, sid)
	}
	if isDir {
		hint += "（目录内已有文件加 /T）"
	}
	if badOwner {
		// /setowner 是独立的操作模式，不与 /inheritance、/grant 混在同一条命令里。
		hint += fmt.Sprintf(`；所有者另用单独一条命令修正: icacls "%s" /setowner "%%USERNAME%%"`, path)
	}
	return hint
}
