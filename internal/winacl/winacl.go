// Package winacl 为 Windows 上的私有目录与文件提供“仅本人可访问”的 NTFS DACL 设置与校验，
// 使 Windows 获得与 POSIX 下 0700 / 0600 等价的隔离（os.Chmod 与 umask 在 Windows 上不设置 DACL）。
// 纯 Go、无 CGO，只用 golang.org/x/sys/windows 已封装的函数。
//
// # 判定口径
//
// 只看对象实际生效的 DACL（含从父目录继承来的 ACE），不要求设置 SE_DACL_PROTECTED，
// 因此手工建在 %AppData% 下、只继承了本人 / SYSTEM / Administrators 权限的目录是合法的：
//   - 允许的主体（白名单）：当前进程用户（令牌用户 SID）、SYSTEM（S-1-5-18）、Administrators（S-1-5-32-544）；
//   - ACE 类型 fail-closed：允许型 ACE 校验其 SID；拒绝型 ACE 忽略（只会更严）；其他任何类型（对象 ACE、回调 ACE
//     或无法解析的类型）一律报错，不静默跳过；
//   - 带 INHERIT_ONLY_ACE 的 ACE 只有主体是 CREATOR OWNER（S-1-3-0）时豁免，白名单主体照常允许，其他主体
//     （Users、Authenticated Users、Everyone 等）判为过宽——它们虽不作用于目录本身，却会被之后在目录里新建的文件继承；
//   - DACL 缺失或为 NULL（所有人完全访问）判为过宽；
//   - 所有者必须是当前用户或 Administrators（GitHub Actions 的 windows-latest 以提权管理员运行，新建对象的所有者
//     常是 Administrators 而不是当前用户）。
//
// 判定函数 evaluate 不调用任何系统 API，输入是所有者与 ACE 列表（SID 为字符串）以及可注入的当前用户 SID，
// 因此表驱动测试在任何账户与 runner 上结果都确定，也能在非 Windows 平台运行。
//
// # 入口
//
//   - [SetPrivateDir]：新建目录并一步设置受保护的私有 DACL（本包选择“新建并设权”，不对已存在的目录设权）；
//   - [CheckPrivateDir]：以不跟随重解析点的方式打开目录并校验；
//   - CheckPrivateHandle（仅 Windows，签名使用 windows.Handle）：校验调用方已打开的句柄，供“先打开、再按同一句柄校验”
//     的调用方避免 TOCTOU（kernel/internal/secrets 校验口令文件与 secrets.enc 用它）。
//
// 校验过宽返回满足 errors.Is(err, [ErrInsecure]) 的错误，包含过宽的 SID 与区分目录 / 文件的 icacls 修复指引；
// 本包从不自动修改已存在对象的权限。
//
// # 非 Windows 平台
//
// 实现不编译：SetPrivateDir 与 CheckPrivateDir 是返回 nil 的桩（POSIX 由各调用方用权限位与属主校验），
// CheckPrivateHandle 不存在（其签名依赖仅 Windows 可用的类型）；调用方只应在 Windows 专属文件里使用它。
//
// # 已知边界
//
// 不处理 SACL（审计 ACE）；校验不检查访问掩码，白名单之外的主体只要有任一允许型 ACE 即判过宽。
package winacl
