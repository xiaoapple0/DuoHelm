// Package host 是网关的最小插件宿主（Issue #85 G2e）：把一个插件目录（如 plugins/sim-echo）托管成一个真实的子进程，
// 并把它作为 [server.Backend]（到托管插件的 gRPC 连接）交给网关转发层，所以内核经网关调用的契约与插件在本机运行时完全一致。
//
// 一次 [Start] 依次完成（任一步失败都返回错误，且此时没有任何进程、会话目录或连接残留）：
//
//  1. 读取 <插件目录>/duohelm.toml，只解析宿主需要的字段（见 [Manifest]）：插件身份、契约声明、runtime 与 entrypoint；
//  2. 定位 <插件目录>/.venv 里的解释器。.venv 必须由人预先 uv sync --frozen 准备好，宿主不创建它，缺失时返回
//     [ErrVenvMissing]，提示里带准备命令（自动准备属 #87）；
//  3. 经 pluginipc.Session 建立会话私有目录、一次性会话 Token 与环境变量，经 proctree.Start 把
//     python -m <entrypoint> 作为一棵受管进程树拉起（stdout / stderr 逐行脱敏 Token 后转发到日志）；
//  4. 等待就绪文件、建连、Handshake，并校验插件自报的 plugin_id / plugin_version / 契约与清单一致；再做一次 Health，必须就绪。
//
// 之后后台按间隔做 Health 探活：进程退出或连续失败达阈值，插件转入 Failed，[Host.Conn] 随即返回错误
// （转发层对内核只报告固定的 Unavailable）。平台阶段宿主**不自动重启**插件：重启意味着重新握手并轮换会话 Token，
// 其退避与稳定窗口语义留给业务阶段；需要恢复时重启网关。
//
// [Host.Stop]（及无返回值的 [Host.Close]，满足网关 CLI 的 Backend 接口）按 Shutdown RPC → proctree.Terminate 强杀整棵树
// → 关闭连接 → 收尽日志 → 删除会话目录的顺序收尾。网关进程被强杀（SIGKILL / TerminateProcess）时没有任何收尾代码可跑，
// 此时靠 proctree 的机制清理：Windows 的 Job Object 随句柄关闭杀掉整个 Job，Linux / macOS 的 watchdog 在管道 EOF 后杀掉整个进程组
// （保证范围与已知边界见 internal/proctree 的包注释，宿主不夸大）。
//
// 清单与 supervisor 的关系：内核侧的 kernel/internal/manifest 与 kernel/internal/supervisor 受 archtest R2 约束，网关不得导入，
// 所以本包只实现网关需要的最小子集，不是 supervisor 的复制：没有六状态机、没有退避重启，也不做平台兼容判定
// （网关本来就是为“原生不支持该平台之外的主机”准备的）。清单里宿主不读取的键（permissions、timeouts 等）被忽略，
// 它们的完整校验仍属于内核清单层，网关侧不对其作任何安全承诺。
//
// 受 archtest R2 约束，本包不得导入 kernel/internal。
package host
