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
// # 写入与读取
//
//   - [Write] 先写同目录的临时文件（权限 0600），fsync 后原子重命名到 api.json，读者不会读到半截文件；
//   - [Read] 是 Fail-Closed 的：文件不存在返回 [ErrNotRunning]（唯一表示“内核没有在运行”的结果）；
//     版本不认识、字段缺失 / 多余 / 重复 / 大小写不符、addr 不是回环地址、文件不是普通文件、POSIX 上权限比 0600 宽，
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
//   - 本包只依赖标准库，不依赖 kernel/internal/...：CLI / TUI 要读它，受 archtest R1 约束；
//   - Windows 上 0600 不会设置 NTFS DACL，文件的访问控制依赖数据目录所在用户目录的默认 ACL（数据目录自身的私有化由 store 负责）；
//     Windows 上读者打开文件期间，Write / Remove 可能因共享冲突失败并返回错误，不会静默覆盖；
//   - 本包不处理并发写入者：同一数据目录同一时刻只有一个内核实例（store 的数据目录单实例锁保证）；
//   - Read 不检查 pid 是否存活：内核崩溃后遗留的 api.json 会读成功，连接失败时由调用方报“内核未响应”。
package apistate
