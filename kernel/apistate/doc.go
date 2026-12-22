// Package apistate 是 DuoHelm 控制 API 的“状态文件”：内核（daemon）启动后把监听地址与本次会话 Token 写进
// 数据目录下的 api.json，CLI / TUI 等同机客户端读它来发现并连接内核（M3.2a）。
//
// # 文件格式
//
// 路径固定为 <数据目录>/api.json（[FileName]），内容为一个 JSON 对象，字段固定、全部必填：
//
//	{"version":1,"addr":"127.0.0.1:<port>","token":"<base64url>","pid":<int>,"started_at_ns":<int>}
//
// token 是 32 字节随机数的 Base64URL（无填充）编码，每次内核启动都会轮换。
//
// # 自定义文件名
//
// 同机服务（网关的 gateway-api.json，G2c）复用同一套格式、权限口径与 Fail-Closed 读取：[WriteFile] / [ReadFile] / [RemoveFile]
// 与 [Write] / [Read] / [Remove] 行为完全一致，只是文件名由调用方指定；[ValidateFileName] 要求它是以 .json 结尾且有文件名主体的纯文件名
// （不含路径分隔符、冒号与 NUL，不是 . 或 ..；冒号在三平台一律拒绝，以免 Unix 上放过 C:x.json、Windows 上放过 NTFS 备用数据流），不合法的文件名既不会被写入也不会被读取（读取返回 [ErrInvalid]）。
// 文件内容里的 pid 与 addr 口径不变，调用方负责保证目录里同一时刻只有一个写入者。
//
// # 写入与读取
//
//   - [Write] 先写同目录的临时文件（POSIX 权限 0600；Windows 上在写入 Token 之前先给这个新文件设置受保护的仅本人 + SYSTEM DACL，
//     再对同一个句柄复核，复核失败则返回错误且 Token 不落盘），fsync 后原子重命名到 api.json，读者不会读到半截文件；
//   - [Read] 是 Fail-Closed 的：文件不存在返回 [ErrNotRunning]（唯一表示“内核没有在运行”的结果）；
//     版本不认识、字段缺失 / 多余 / 重复 / 大小写不符、addr 不是回环地址、文件不是普通文件、POSIX 上权限比 0600 宽、
//     Windows 上实际生效的 NTFS DACL 允许了当前用户、SYSTEM、Administrators 之外的主体（或无法确认），
//     都返回 [ErrInvalid]；其他读取失败返回带原因的普通错误。除“成功”以外的任何结果，调用方都不得尝试连接；
//   - [Remove] 只删除内容仍是自己写入的那一份（比较 token），避免误删新实例写的文件。
//
// # Token 保密
//
// [State] 的 String / Format / GoString / LogValue / MarshalJSON 都屏蔽 Token（输出 [RedactedToken]），
// 因此用 %v、%+v、%#v、slog 或 json 打印整个 State 不会泄露它。Token 只应出现在状态文件与请求头里，
// 调用方取 State.Token 时自行负责不写进日志、错误信息与审计。
//
// # 依赖与已知限制
//
//   - 本包只依赖标准库，以及仅 Windows 才编译的根 internal/winacl 与 golang.org/x/sys/windows，不依赖 kernel/internal/...：
//     CLI / TUI 要读它，受 archtest R1 约束；
//   - Windows 上 os.Chmod 与 umask 不设置 NTFS DACL，所以改用 DACL 表达与 0600 等价的“仅本人可访问”：Read 对已打开的句柄调用
//     winacl.CheckPrivateHandle（先打开、再校验同一个句柄，无 TOCTOU），过宽时返回的错误同时满足 errors.Is(err, ErrInvalid) 与
//     errors.Is(err, winacl.ErrInsecure)，含真实路径与可复制的 icacls 修复指引；本包不自动修改已存在对象的权限，
//     只对 Write 自己刚创建的临时文件设权。数据目录自身的私有化由 store 负责；
//     Windows 上读者打开文件期间，Write 的重命名与 Remove 的删除会遇到共享冲突：两者都做有界重试（5 秒），读者一直不放手才返回错误，
//     不会静默覆盖（真正的权限错误与共享冲突同为 ERROR_ACCESS_DENIED，因此也要等满上限才报出）；
//     反过来，重命名或删除的瞬间，单次 [Read] 仍可能偶发共享冲突并返回普通错误（不是 ErrNotRunning / ErrInvalid），Read 自身不重试；
//   - 本包不处理并发写入者：同一数据目录同一时刻只有一个内核实例（store 的数据目录单实例锁保证）；
//   - Read 不检查 pid 是否存活：内核崩溃后遗留的 api.json 会读成功，连接失败时由调用方报“内核未响应”。
package apistate
