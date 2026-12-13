// Package tui 是 duohelm 的终端界面（`duohelm tui`，Bubble Tea + Lip Gloss），内核的又一个客户端：
// 只依赖 kernel/client、gen/go/...、Bubble Tea / Lip Gloss 与标准库，不得依赖 kernel/internal/...（archtest R1），
// 与内核交互走生成的控制 API 契约；发送的客户端类型固定为 client.TypeTUI。
//
// 结构：[Model] 的 Update / View 是纯函数式的，所有 I/O 都经注入的 [API] 与 tea.Cmd 完成，
// 所以测试直接构造消息驱动 Update、断言 View 的文本，不需要真实 TTY；[Run] 才装配真实客户端与 Bubble Tea 程序。
//
// 范围（M3.5a）：底部状态栏（连接状态、内核版本、急停状态、最近刷新时间）、插件卡片墙（≥ 80 列多列，更窄单列）、
// 选择与插件启停暂停操作、q / Ctrl+C 退出。
// 范围（M3.5b）：H 立即急停、R 加 y 二次确认解除、t 任务面板（任务表与选中任务的最近运行记录）；启动取快照、
// 之后订阅 WatchEvents 由事件驱动刷新（不再轮询）；事件流结束或看门狗超时进入“正在重连”，按 1s–30s 指数退避
// 重新读取状态文件、先取快照再订阅，断线期间界面保持可用。
//
// 取当前时间只经注入的 client.Clock（guard_test.go 机械检查）；退避定时用 Bubble Tea 的 tea.Tick（经 Config.After 注入），测试里直接投递消息。
// 内核与插件给出的文本（插件名、原因、版本等）经 [clean] 转义不可打印字符后才显示，不能控制用户的终端。
package tui
