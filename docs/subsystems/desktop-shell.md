# 桌面外壳与主壳前端（`web/` + `desktop/`）

本参考文档描述两个紧密配合、但依赖约束完全不同的部分：**零构建主壳前端 `web/`**（根模块里的纯静态资源包）与**桌面外壳 `desktop/`**（独立 Go 模块，可执行文件 `duohelm-desktop`，Wails v3）。它们是 [控制 API](control-api.md) 的两个客户端形态之一（另一个是 [CLI 与 TUI](cli-tui.md)），本身**没有任何业务功能**：只有插件管理、任务与运行记录只读页、审计浏览与链校验、全局急停 / 解除。

> **状态**：Issue #84 的 D0–D3 已全部落地；Issue #86 R3c 在 `web/` 内落地远程模式前端（见“远程模式”一节）。技术决策（Wails `v3.1.0`、Windows 回环代理、Linux `-tags gtk3`）见 [平台技术选型决策记录](../decisions/platform-tech-stack.md) 的“客户端形态：桌面外壳”；探针 P7 的实测原始数据见 [probes/p7-desktop-shell](../../probes/p7-desktop-shell/README.md)（探针是历史留档，正式代码不依赖它）。

## 职责与边界

- **`web/`（根模块 `github.com/xiaoapple0/duohelm/web`，纯 Go、无 CGO）**：
  - 提供前端静态资源：原生 HTML / CSS / ES 模块，不使用任何前端框架、打包工具或 npm 运行时依赖；`//go:embed` **逐个列出运行文件**（`index.html styles.css app.js lib/connect.js lib/remote.js lib/ui.js pages/*.js`，不用目录通配），因此 `*.test.mjs`、`*.testutil.mjs`、`*.d.ts` 不会进入二进制；导出 `func Files() fs.FS`，根目录就是 `web/` 本身；
  - 前端只请求同源相对路径 `/api/duohelm.kernel.v1.KernelService/<方法>`（Connect JSON 一元调用与服务端流 `WatchEvents`），**不使用** Wails 的 Go 方法绑定或 Wails JS 事件，因此同一份前端被桌面外壳与网页远程管理（`kernel/internal/remote` 的 `web.Files()` 静态前端）共用；远程模式下另请求同源 `/api/duohelm.remote.v1/<方法>`（见下文“远程模式（Issue #86 R3c）”）；
  - 页面：底部常驻状态栏（连接状态、内核版本、插件计数、固定文字 `已急停 HALTED`、急停 / 解除二次确认）、插件卡片墙、任务与运行记录、审计日志与哈希链校验；区域级错误边界保证任一页面抛错都不影响状态栏与急停按钮；
  - 远程模式（R3c）：启动时探测 `GetSession` 判定本机 / 远程 / 未配对；未配对页（POST 确认配对）、非回环监听风险横幅、按角色裁剪写操作、“设备与安全”页、高危操作统一二次验证弹窗、密钥库锁定提示与远程解锁、375px 手机布局；
  - 只包含静态资源与浏览器端逻辑，**不能**读取 `api.json`、不持有 Token。
- **`desktop/`（独立模块 `github.com/xiaoapple0/duohelm/desktop`）**：
  - `duohelm-desktop` 主程序：Wails 窗口、系统托盘、单实例、最小系统通知；
  - 复用或拉起**脱离外壳生命周期**的 `duohelm daemon`（`internal/daemonctl`）；
  - 同源 `/api/` 反向代理，Token 只在 Go 侧注入（`internal/proxy`）；
  - Windows 上的本机回环 HTTP 承载层（`internal/loopback`）；
  - 出站静态守卫的同口径副本（`internal/guardtest`）。
- **不负责**：
  - 任何业务功能（行情、交易、通知、日报、配置表单、网关配对、iframe UI 插件宿主——主壳只在插件页预留插槽的占位注释）；
  - 服务端、鉴权与状态文件写入（[控制 API](control-api.md)）；
  - 网页远程管理的服务端（HTTPS、设备配对、角色授权、二次验证，属 `kernel/internal/remote`，见 [本地存储](storage.md)）：本文档只描述 `web/` 里的前端部分；桌面外壳的反向代理不转发 `RemoteAdminService` 与 `duohelm.remote.v1`，桌面里的页面按本机模式运行；
  - 开机自启（平台后续阶段）；桌面外壳目前没有接入自动更新入口（更新能力在 `duohelm update` 与 `duohelm-gateway update`，契约见 [打包、uv 引导与自动更新](packaging-update.md)）；Windows NSIS 安装包与可选的 Authenticode 签名钩子（Issue #87 P8.3a-1）、Windows 桌面绿色版 `.zip`（Issue #160；解压后双击即用，参数由下文“发行布局发现”补齐，数据仍在用户数据目录，更新只提示手动升级）、macOS DMG（内含 `.app`，环境变量门控的签名与公证）与 Linux deb / AppImage（Issue #87 P8.3a-2）由 `packaging/` 构建，见 [packaging/README.md](../../packaging/README.md)，本子系统只提供外壳参数（`--daemon-arg`）；
  - 删除 `probes/p7-desktop-shell/`。

## 单一真相源（Source of Truth）

| 内容 | 位置 |
| --- | --- |
| 前端嵌入清单与 `Files()` | [`web/embed.go`](../../web/embed.go)（[`embed_test.go`](../../web/embed_test.go) 核对磁盘上的运行文件与嵌入清单一致，漏列会失败，也断言测试文件不被嵌入） |
| Connect JSON 客户端、分帧解码、退避重连与 90 秒看门狗 | [`web/lib/connect.js`](../../web/lib/connect.js)，类型声明 [`web/lib/types.d.ts`](../../web/lib/types.d.ts) |
| 主壳、状态栏与急停 | [`web/index.html`](../../web/index.html)、[`web/styles.css`](../../web/styles.css)、[`web/app.js`](../../web/app.js)、[`web/lib/ui.js`](../../web/lib/ui.js) |
| 三个主视图 | [`web/pages/`](../../web/pages) |
| 远程模式客户端与纯逻辑（会话探测、能力矩阵、二次验证方案、横幅 / 密钥库视图、配对提交） | [`web/lib/remote.js`](../../web/lib/remote.js) |
| 未配对页、二次验证弹窗、远程解锁流程、“设备与安全”页 | [`web/pages/remote.js`](../../web/pages/remote.js) |
| 内核复用 / 拉起、残留判定、进程脱离 | [`desktop/internal/daemonctl`](../../desktop/internal/daemonctl)（`platform_unix.go`、`platform_windows.go`） |
| 同源代理、崩溃恢复 | [`desktop/internal/proxy`](../../desktop/internal/proxy) |
| Windows 回环承载层与四道访问控制 | [`desktop/internal/loopback`](../../desktop/internal/loopback) |
| 主程序、参数、托盘急停、窗口生命周期 | [`desktop/cmd/duohelm-desktop`](../../desktop/cmd/duohelm-desktop) |
| 模块依赖与 Wails 版本 | [`desktop/go.mod`](../../desktop/go.mod) |
| 依赖方向守卫 R21–R23 | [`kernel/archtest/rules_test.go`](../../kernel/archtest/rules_test.go)（R21、R23）、[`kernel/archtest/desktop_test.go`](../../kernel/archtest/desktop_test.go)（R22） |
| 三平台 CI | [`.github/workflows/desktop.yml`](../../.github/workflows/desktop.yml) |
| 与真实 `duohelm daemon` 的联调回归 | [`desktop/internal/proxy/e2e_test.go`](../../desktop/internal/proxy/e2e_test.go) |

## 同源代理与安全模型

核心原则：**Token 永不进入 JavaScript**。`api.json` 里的会话 Token 只由外壳的 Go 侧读取，页面与 JS 看不到它，浏览器也没有机会直接带 `Authorization` 访问内核。

1. **同源 `/api/`**：页面与 `/api/` 来自同一个源。`internal/proxy` 的 `Proxy`（`http.Handler`）只接受 `/api/` 前缀，剥离 `/api` 后转发到内核的回环 IP 字面量地址；转发前**删除**客户端传入的 `Origin`、`Referer`、`Cookie`、`Authorization`、`Sec-Fetch-*`，改写 `Host` 为内核监听地址，注入 `Authorization: Bearer <token>` 与 `DuoHelm-Client: desktop`。内核一侧另有 `Origin` 非空一律 403、`Host` 严格匹配，两道互为补强。
2. **逐帧透传**：`ReverseProxy.FlushInterval = -1`，传输层基于 `netguard.NewTransport()`（`http.Client.Timeout == 0`），`WatchEvents` 服务端流逐帧到达页面。`desktop/` 的出站一律经根模块 `internal/netguard`，由 `desktop/internal/guardtest` 机械检查（根模块的 `netguard` 守卫扫描不进入独立模块）。
3. **崩溃恢复范围**：仅当当前内核**由本外壳拉起**（`Started`）且没有用户停机意图时，上游连接被拒绝或中断才自动恢复——按代际单飞（最小间隔 500 ms，时钟可注入）调用 `daemonctl.Ensure` 并热切换代理目标。**复用的已有内核**（用户经 CLI / systemd 自行运行）退出后**不自动拉起**，避免用户主动 Ctrl+C / `systemctl stop` 后被外壳悄悄拉回；状态栏显示“内核未响应”，需要再次启动内核时由 Go 侧显式调用 `Proxy.Ensure`。目前只有外壳启动时会调用它，前端还没有“启动内核”按钮：复用的内核退出后，用户需要重启外壳或用 CLI / systemd 自行启动 daemon（见“已知限制”）。可安全重放的非流式请求重试一次；流式请求返回 502，由前端重连；内核返回 401 / 403 时只重读 `api.json` 更新目标，不重试当次请求。代理自己的错误是固定文案的 Connect 风格 JSON，不含 Token 与路径。
4. **绝不出现双内核**：外壳侧的代际单飞与 Wails 单实例只是第一道去重；最终兜底是 `kernel/internal/store` 的**数据目录独占锁**（同一数据目录同时只能有一个 `duohelm daemon` 存活）。并发两次 `Ensure`（含与 CLI、TUI、第二台外壳竞争）最终只存活一个 daemon，另一个因数据目录锁退出，`Ensure` 复用存活者；`daemonctl` 的进程测试覆盖这一点。

### Windows 回环承载层（`internal/loopback`）

**为什么需要**：探针 P7 实测，Wails `v3.1.0` 在 Windows 上的资源处理器（`responsewriter_windows.go`）会把流式响应整体缓冲到连接结束（`WatchEvents` 延迟 27–29 秒），macOS / Linux 的 `AssetOptions.Handler` 不缓冲（P95 < 2 ms）。所以 `--proxy-mode auto`（默认）在 **Windows 上用本机回环 HTTP 服务**（`127.0.0.1:0`）同时托管 `web.Files()` 页面与 `/api/`，WebView 直接导航到它；macOS / Linux 用 Wails 资源处理器。可用 `--proxy-mode wails|loopback` 强制指定。

**为什么必须有访问控制**：回环端口对本机所有进程与所有网页可见，任何网页都可以向 `http://127.0.0.1:<port>/api/` 发请求（CSRF / DNS 重绑定），而代理会替请求注入内核 Token。所以每个请求按固定顺序通过四道判定，任一失败立即返回固定文案的 403，**不带任何 `Access-Control-*` 头**：

| 顺序 | 判定 | 规则 |
| --- | --- | --- |
| 1 | `Host` | 严格等于 `127.0.0.1:<端口>`（挡 DNS 重绑定） |
| 2 | `Origin` | 缺失，或严格等于 `http://127.0.0.1:<端口>`（入口请求要求缺失） |
| 3 | `Sec-Fetch-Site` | 头缺失则放行；存在时必须恰好一个且在允许集合内：入口请求（`/_auth/<钥匙>`）只允许 `none`；顶层导航（`Sec-Fetch-Mode: navigate`）允许 `none` / `same-origin`；其余请求只允许 `same-origin`；`same-site` / `cross-site` 与任何未知取值一律拒绝 |
| 4 | 凭据 | 入口请求必须携带未过期、未使用的一次性钥匙；其余请求必须携带有效的会话 Cookie |

- **一次性钥匙**：`EntryURL()` 每次生成新的 32 字节随机钥匙（Base64URL），默认 60 秒有效，用后即焚；前三道失败不消耗钥匙；时钟可注入。`GET /_auth/<钥匙>` 命中后签发 32 字节随机会话 Cookie（`HttpOnly; SameSite=Strict; Path=/`）并 `303` 重定向到 `/`，钥匙不会留在地址栏或历史记录里。会话只保存在内存里（最多保留最近 16 个，窗口销毁重建会再次调用 `EntryURL`），`Close` 之后全部失效；密钥与 Cookie 都用常量时间比较。
- **保密**：日志只记录失败的判定名称与请求方法，不含路径、查询串、钥匙、Cookie 或任何请求头的值。
- **已知边界**：Cookie 按主机而不是按端口隔离，浏览器会把它也发给 `127.0.0.1` 上的其他端口；该 Cookie 只对本服务有意义，且本机同用户进程本来就能读 `api.json`，不当作额外风险。Cookie 没有 `Secure` 标志（明文回环）。

## 进程脱离语义

外壳与内核是**两个互相独立的生命周期**：外壳可以退出、崩溃甚至被强杀，后台内核继续运行；这是设计目标，不是副作用。

- **复用优先**：`daemonctl.Ensure` 读 `apistate.Read(DataDir)`，状态有效则经 `netguard` 调一次 `GetStatus`（带 Token 与 `DuoHelm-Client: desktop`，默认 5 秒超时）：成功即**复用**，返回值标明“复用已有内核”或“由本外壳拉起”（决定 D2b 的自动恢复范围）。
- **只信任“连接被拒”**：判定 `api.json` 为残留，只信任连接被拒绝（POSIX `ECONNREFUSED`，Windows `WSAECONNREFUSED = 10061`，探测超时不低于 5 秒——Windows 回环 SYN 重试约 2 秒，过短会把它误判成超时）以及 `ErrNotRunning`（状态文件不存在）。超时、非 200、鉴权失败等其他一切错误都是“**内核状态未知**”，报错且**不拉起第二个实例**。`ErrInvalid` 的状态文件先备份为 `api.json.corrupt-<时间戳>` 再拉起。
- **脱离外壳拉起**：
  - POSIX：`SysProcAttr{Setsid: true}`，内核是新会话的首进程，外壳进程组收到 `SIGHUP` 不会波及内核；
  - Windows：先试 `DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB`；被作业对象拒绝（`ERROR_ACCESS_DENIED`）时回退为不带 `CREATE_BREAKAWAY_FROM_JOB` 并记警告日志。回退后内核仍留在外层作业对象内，若外层作业设置了“关闭即终止”，内核会随它回收——这是 Windows 作业对象的限制，不是外壳能解决的。
- **`--daemon-arg=<参数>`（Issue #87 P8.3a-1）**：可重复，原样追加到外壳拉起 `duohelm daemon` 的参数里（排在 `--plugins-dir` 之后）。外壳自己不解释这些参数，只拒绝空白值与会改变数据目录的 `--data-dir` 形式（数据目录只由外壳的 `--data-dir` 决定，否则外壳与 daemon 会看到不同的状态文件）。真相源是 [`config.go`](../../desktop/cmd/duohelm-desktop/config.go) 的 `checkDaemonArgs`。
- **发行布局发现（Issue #158）**：`--plugins-dir` 与 `--daemon-arg` **都没有显式给出**时（例如直接双击 `duohelm-desktop.exe`），外壳按自己所在目录补齐参数：同级有 `plugins/` 则用作插件目录；另外同时有 `wheels/` 与 `python/` 时追加 `--auto-setup-venv --offline-venv --wheel-dir --python-dir`；只有 `plugins/`（开发布局）不追加环境准备参数；没有 `plugins/` 什么都不补。有 `plugins/` 但 `wheels/`、`python/` 只有其一、同名项不是目录、悬空链接或检查出错，外壳报错退出（退出码 2），不当作“没有”，也不会退回联网准备环境。显式给出任一参数即完全不发现。macOS `.app` 的可执行文件目录没有这些子目录，仍由 launcher 传参；Linux deb 的安装目录是完整布局，从终端直接运行 `duohelm-desktop` 与 `.desktop` 条目参数一致。真相源是 [`layout.go`](../../desktop/cmd/duohelm-desktop/layout.go) 的 `discoverLayout`。
- **关窗不退出**：默认 `--close-mode destroy`——关窗销毁 WebView 窗口（`DisableQuitOnLastWindowClosed: true`），外壳驻留托盘，点托盘“显示窗口”或第二实例转交时重建窗口；`hide` 只隐藏。真正退出前先置退出标志放行 `WindowClosing` 钩子。托盘“退出外壳”**不停止**后台 daemon。
- **单实例与启动顺序**：Wails `UniqueID` 固定为 `cn.duohelm.desktop`（Linux 上被用作 D-Bus 名称，每段须以字母或下划线开头，单测锁定）；“复用或拉起内核”放在 `ApplicationStarted` 之后，防止第二实例先拉起内核。
- **托盘急停**：由 Go 侧经根模块 `kernel/client` 直接调用 `Halt`，不经 WebView、前端或同源代理，因此窗口已销毁时也可用。
- **Windows WebView2 数据目录**：`WebviewUserDataPath` 定向到 `<数据目录>/webview2`，测试里定向到临时目录，不写 `%APPDATA%`。

## 主运行时路径

1. **启动**：`duohelm-desktop` 解析参数（显式给出的路径参数不得为空串），创建代理（此时还没有内核目标）并按 `--proxy-mode` 选定承载方式；Wails `application.New` 里单实例检查先于一切，第二实例转交后退出；窗口、托盘随后建立。
2. **拉起内核**：`ApplicationStarted` 之后在后台调用 `Proxy.Ensure`（启动期 `Ensure` 与第一次请求触发的恢复共用同一把单飞锁，只会拉起一个内核）；无论成功与否都创建窗口，失败只记日志并发系统通知，前端自行重连。首个窗口要等 `Ensure` 结束后才创建：数据目录由 daemon 以私有权限创建，避免 WebView2 先建出权限不对的目录。
3. **请求路径**：页面 → 同源 `/api/...` → （Windows：回环服务的四道判定 → ）`Proxy`（剥离浏览器头、注入 Token 与 `DuoHelm-Client: desktop`）→ 内核回环地址；静态页面来自 `web.Files()`。前端启动时拉取快照并订阅 `WatchEvents`，事件流重连成功或收到 `EventsDropped` 时重新拉取快照（流不支持续传）。
4. **关窗 / 唤醒 / 退出**：关窗按 `--close-mode` 销毁或隐藏窗口，外壳留在托盘；托盘“显示窗口”或第二实例转交重建 / 显示窗口；托盘“退出外壳”置退出标志后 `app.Quit()`，后台 daemon 不受影响。

## 状态转换

**内核（`daemonctl.Ensure` 的判定）**：

| `api.json` 与探测结果 | 动作 |
| --- | --- |
| 不存在（`ErrNotRunning`） | 拉起新 daemon，等待新 `api.json` 就绪 → `Started` |
| 有效且 `GetStatus` 成功 | 复用 → `Reused` |
| 有效但连接被拒（`ECONNREFUSED` / `WSAECONNREFUSED`） | 视为残留，拉起新 daemon → `Started` |
| 无效（`ErrInvalid`） | 备份为 `api.json.corrupt-<时间戳>` 后拉起 → `Started`；Windows 上文件正被别的进程读取时有界重试（5 秒），每次重试前重新确认它仍然无效 |
| 有效但超时、非 200、鉴权失败等其他错误 | 报“内核状态未知”，**不拉起** |

**等待就绪时子进程提前退出（Issue #159）**：按子进程的退出码区分，不靠时间窗口猜测。

| 子进程退出 | 动作 |
| --- | --- |
| 退出码 `apistate.ExitDataDirLocked`（4） | 别的实例正持有数据目录、可能还没写出 `api.json`：继续轮询到就绪（`Reused`）或期限到（默认 20 秒） |
| 其他（含退出码 0、被信号终止） | 立即再探测一次：已有可用内核则 `Reused`，否则马上返回 `ErrNotReady`，错误里带退出信息，不等到期限 |

`--daemon-bin` 指向不认识退出码 4 的旧版内核时，并发拉起中抢锁落败的一方可能提前报错；随包分发的两个二进制同版本，不受影响。崩溃循环时单次恢复因此更快结束，反复拉起的频率由 `proxy` 的最小恢复间隔（500 ms）约束。

**自动恢复**：仅在“`Started` 且无用户停机意图”时，上游被拒绝或中断才触发单飞 `Ensure`；`Reused` 的内核退出后只更新状态为未响应，不拉起。

**窗口**（`destroy` 模式）：无窗口（托盘驻留）⇄ 有窗口：关窗 → 销毁；托盘 / 第二实例 → 重建（回环模式每次重建都领取新的一次性入口钥匙）；退出标志置位后 `WindowClosing` 不再被取消。

## 失败与兼容行为

- 状态文件读取、解析、探测失败一律是“未知”，**绝不等同于“内核没有运行”**；只有明确的“连接被拒”或“状态文件不存在”才拉起内核。
- 回环承载层四道判定任一失败返回固定文案 403，不回显请求内容；代理自己的错误是固定文案 Connect JSON；日志、错误信息与 panic 都不含 Token、一次性钥匙与会话 Cookie。
- 流式请求不重放：上游中断返回 502，由前端按 1 s–30 s 指数退避重连并重新取快照。
- 启动期拉起内核失败不阻止窗口创建；系统通知失败只记日志。
- 兼容性：`web/` 与 `desktop/` 只依赖 `KernelService` 的已发布 Connect 契约（`proto/duohelm/kernel/v1/kernel.proto`），契约的破坏性变更由 `task buf:breaking` 在 PR 阶段拦截；`desktop/` 对根模块的 `web`、`kernel/apistate`、`kernel/client`、`internal/netguard`、`gen/go` 导出面的任何改动都会让 `desktop.yml` 在三平台编译与测试。

## 远程模式（Issue #86 R3c）

同一份 `web/` 前端既在桌面外壳（本机）里运行，也由 `kernel/internal/remote` 的 `Server` 经 `web.Files()` 提供给远程浏览器。前端启动时 POST `/api/duohelm.remote.v1/GetSession` 判定模式（`web/lib/remote.js` 的 `probeRemote`），之后每轮轮询顺带刷新一次：

| GetSession 结果 | 模式 | 前端行为 |
| --- | --- | --- |
| 200 | `remote`（带角色与设备信息） | 按角色裁剪；非回环监听时显示常驻风险横幅 |
| 401 | `unauthenticated` | 停止监听与轮询，只渲染“未配对 / 会话已失效”页 |
| 404 | `local` | 桌面外壳或回环直连（反向代理对未知 `/api/` 路径返回 404），行为与此前一致，没有远程专属入口 |
| 其他 / 网络错误 | `unknown` | 最小权限：只保留急停，下一轮重试；已有远程会话时短暂的 `unknown` 沿用上次会话 |

- **未配对页**：用户粘贴配对链接或 43 位令牌，页面用 `fetch(POST /pair/<令牌>, redirect: "manual")` 兑换并由浏览器保存 `HttpOnly` 会话 Cookie，不使用表单提交（CSP `form-action 'none'`）；`GET /pair/<令牌>` 只由服务端渲染确认页、不消费令牌，因此消息软件的链接预览不会误兑换。令牌在点击后立即从输入框清除，不进入日志、错误文案或页面文本。
- **角色裁剪（只是体验，授权永远以服务端为准）**：`readonly` 只保留急停；`ops` 增加插件启动 / 停用 / 暂停；`admin` 再增加解除急停、远程解锁密钥库、设备列表与 Passkey 绑定。被裁剪的按钮禁用并带“原因”文案（`title` 与页面说明），不是静默隐藏；未配对时连急停也禁用。本机模式保留原有全部能力，但没有远程专属能力（远程解锁、设备列表、Passkey）。
- **高危操作二次验证**（`Resume`、`UnlockSecrets`）：`requestReauth` 统一弹窗；浏览器支持 WebAuthn 且会话允许 Passkey（HTTPS + 非 IP 域名）时优先 Passkey，否则回退本机一次性确认码（8 位 Crockford Base32，在本机经 `duohelm remote confirm-code` 取得）。成功后拿到单次、60 秒、绑定设备与动作的令牌，经 `Duohelm-Reauth-Token` 请求头发给目标方法（`connect.js` 的 `callUnary` 支持附加头）。令牌与确认码不进入日志或页面文本。
- **密钥库锁定**：`GetSession` 报告密钥库锁定时状态栏显示“密钥库已锁定”；admin 可点“解锁”，经二次验证后把口令以 `application/octet-stream` 原始字节发送（不经 JSON 或字符串）并在 `finally` 里清零。解锁失败会消耗授权令牌，所以流程在口令错误时重新走二次验证；非 admin 只看到锁定提示与原因。
- **“设备与安全”页**（`pages/remote.js`，仅远程模式出现在导航里）：本设备（角色、设备名）、已配对设备表（设备名、角色、最近访问时间、配对时间，当前设备带“本设备”标记；仅 admin 能列出全部设备，其他角色只看到本设备）、admin 的 Passkey 绑定（仅 HTTPS + 非 IP 域名可用，否则提示改用本机确认码）、密钥库状态与远程解锁入口。设备吊销、改角色与创建配对链接只能在本机 `duohelm remote` 命令里做，网页没有这些入口。
- **375px 手机布局**：≤ 640px 时顶部横幅、紧凑导航、视图、状态栏四行堆叠；弹窗按钮铺满、配对输入框与解锁按钮不溢出。`shell.test.mjs` 机械核对 `.shell` 的 `grid-template-areas` 与窄屏断点位于样式表末尾。

## 依赖方向与守卫（`archtest` R21–R23，另含 R24、R34、R36 在 `desktop/` 上的同型约束）

| 规则 | 约束 | 位置 |
| --- | --- | --- |
| R21 | `web/...` 只能依赖标准库：不得依赖项目内任何包（含 `gen`、`internal`、`kernel`、`gateway`）、第三方库或 `import "C"`（以“非标准库”白名单表达，将来新增的包同样被覆盖；检查测试文件与全部 12 种构建环境） | `rules_test.go` 的 `importRules` |
| R22 | 独立模块 `desktop/` 的任何包（含测试文件）不得依赖 `kernel/internal/...` 与 `probes/...`；`desktop/go.mod` 的模块路径必须是 `<根模块>/desktop`，必须 `replace <根模块> => ..`，不得 require / replace probes 模块或 replace 到 probes 目录。外壳只经生成契约 `gen/go`、`kernel/apistate`、`kernel/client`、根 `internal/netguard`、`web` 与同源 HTTP 与内核交互。扫描在 12 种构建环境之外再解析 Linux 的 `-tags gtk3` | [`desktop_test.go`](../../kernel/archtest/desktop_test.go) |
| R24（desktop 部分） | 根模块的 R24 只允许 `kernel/internal/gatewayclient` 与 `internal/update` 直接导入 `internal/egress`（显式非回环出站入口，Issue #85 G0a）；根模块扫描会整体跳过 `desktop/`，所以同一约束在 `desktopRules` 里对整个 desktop 模块（含测试文件与 gtk3 环境）单独施加：`desktop/` 不得直接导入 `internal/egress`，出站只能经 `internal/netguard` | [`desktop_test.go`](../../kernel/archtest/desktop_test.go)（根模块部分见 `rules_test.go`） |
| R34（desktop 部分） | 根模块的 R34 只允许 `kernel/cli`、`kernel/cmd/duohelm`、`gateway/cmd/duohelm-gateway` 直接导入 `internal/pyenv`（环境准备只在命令入口汇合，Issue #87 P8.4b）；`desktop/` 不在根模块扫描内、但 Go 的 `internal` 规则允许它导入，所以 `desktopRules` 对整个 desktop 模块（含测试文件与 gtk3 环境）单独禁止直接导入 `internal/pyenv` | [`desktop_test.go`](../../kernel/archtest/desktop_test.go)（根模块部分见 `rules_test.go`） |
| R36（desktop 部分） | 根模块的 R36 限定 `internal/update` 与 `internal/updatecli` 只能被命令入口直接导入（更新能力只在命令入口汇合）；`desktopRules` 对整个 desktop 模块单独禁止直接导入这两个包：直接导入 `update` 还会经 `update.Downloader` 间接获得 `egress` 的非回环出站能力而绕过 R24。外壳目前没有接入自动更新入口，`desktop/` 下没有任何包导入这三个包 | [`desktop_test.go`](../../kernel/archtest/desktop_test.go)（根模块部分见 `rules_test.go`） |
| R23 | Wails 只能出现在独立模块 `desktop/`：根模块任何包不得直接导入 `github.com/wailsapp/...`，根 `go.mod` 不得 require 它（根模块保持纯 Go、无 CGO） | `rules_test.go`（`importRules` 与 `checkGoMod`） |

守卫遵循 `archtest` 的统一约定：读取、解析失败或来源范围没匹配到任何包都按“未知”判失败；每条规则都有只触发它自己的反例（`archtest_test.go` 的 `violationCases`，`TestEveryRuleHasViolationCase` 机械核对）。已知限制：反射或 `linkname` 绕过 import 的引用不在检查范围内；`desktop/` 之外的自定义 build tag 不在扫描中。

> 为什么 `desktop/` 可以导入根模块的 `internal/...`：`desktop` 模块路径在 `github.com/xiaoapple0/duohelm/` 前缀下，Go 的 `internal` 规则允许；它实际只用其中的 `internal/netguard`，不得用 `internal/egress`（R24 的 desktop 部分）。`kernel/internal/...` 由 Go 自身就不允许 `desktop/` 导入，R22 让违规在 `go build` 之前以完整依赖链报错，并在目录被改名、搬走时仍然有效。

## 构建依赖

- **根模块**（`web/` 所在）：`CGO_ENABLED=0 go build ./kernel/... ./gateway/... ./web/...` 在三平台必须通过；根 `go.mod` 不含 Wails。
- **`desktop/` 模块**（不在根模块的 `./...` 之内，需要进入 `desktop/` 单独运行）：
  - 固定依赖 `github.com/wailsapp/wails/v3 v3.1.0`，经 `replace github.com/xiaoapple0/duohelm => ..` 复用根模块；
  - 唯一直接依赖 Wails 的包是 `desktop/cmd/duohelm-desktop`，`daemonctl`、`proxy`、`loopback` 都是纯 Go，可在三平台用普通 `go test` 运行；
  - **Windows**：`CGO_ENABLED=0`（Wails 在 Windows 上走纯 Go），WebView2 运行时（Windows 11 自带）；
  - **macOS**：系统 WKWebView，需要 CGO；
  - **Linux**：必须 `-tags gtk3`（Wails `v3.1.0` 默认是 GTK4 / WebKitGTK 6.0，而目标发行版基线 Ubuntu 22.04 / Debian 12 广泛提供 WebKit2GTK 4.1），安装 `pkg-config libwebkit2gtk-4.1-dev libgtk-3-dev libayatana-appindicator3-dev`。GTK4 与无 CGO 的 purego 路径**没有评估**，升级 Wails 前需要重新验证。
- 前端：无构建步骤；离线单测只需要 Node.js ≥ 22，无 npm 安装。

## 验证命令

```sh
# 根模块：前端嵌入包、架构守卫、纯 Go 构建
CGO_ENABLED=0 go build ./kernel/... ./gateway/... ./web/...
go test ./web/... ./kernel/archtest/...
task web:test              # node --test "web/lib/*.test.mjs" "web/pages/*.test.mjs"

# desktop 模块（独立）：在 desktop/ 目录里运行；Linux 需 GOFLAGS=-tags=gtk3 与上述系统包
cd desktop
gofmt -l .
go vet ./...
go test ./...              # 含 desktop ↔ 真实 duohelm daemon 的离线联调回归（Linux 与 macOS CI 另加 -race）
go build ./cmd/duohelm-desktop
```

三平台 CI 是 [`.github/workflows/desktop.yml`](../../.github/workflows/desktop.yml)（`desktop/` 不在 `go.yml` 的 `./...` 之内，两者入口独立、互不替代）。联调回归在零污染沙箱里由“外壳替身进程”拉起真实 `duohelm daemon`，验证 `proxy` 直连与 `loopback` 两条路径对真实内核转发 `GetStatus`、`Halt` / `Resume`，`WatchEvents` 在状态变化后 10 秒内（远小于 30 秒心跳）收到 `HaltChanged`，硬杀外壳替身后确认 daemon 仍是同一进程且可被新的 `Ensure` 复用，最后终止 daemon 并确认没有残留进程与监听。

## 重要约束

- 前端**严禁**使用 Wails 的 Go 方法绑定或 Wails JS 事件，**严禁**引入前端框架、打包工具或 npm 运行时依赖，页面保持严格 CSP 友好（无内联脚本 / 事件属性 / 样式、无外链字体或 CDN）。
- 新增运行文件必须在 `web/embed.go` 的嵌入清单里追加，且只能依赖标准库（R21）。
- 会话 Token（`api.json`）与回环会话 Cookie 不得出现在 JS、DOM、日志、错误信息、panic 或测试失败输出中；代理转发必须走 `netguard`。
- `WatchEvents` 不支持按序号续传：断线或收到 `EventsDropped` 后，前端必须重新拉取快照并重新订阅；服务端每 30 秒一条 `Heartbeat`，前端 90 秒无任何消息视为断开重连（可注入时钟）。
- `duohelm-desktop` 不得 import `probes/`（探针只是验证代码）；探针 P7 的设计结论以本文档与决策记录为准。
- 测试必须在 `internal/testsandbox` 或独立临时目录里离线运行，不触碰真实 `%APPDATA%` / `~/.config`。

## 已知限制

- **Linux 内存**：探针 P7 在 CI 的 `xvfb-run`（无 GPU 软件渲染）下实测，外壳进程树 PSS 空闲 345.3 MB、销毁 WebView 驻留托盘后 172.3 MB，均超出当时设定的 200 MB / 100 MB 阈值（Windows 70.5 MB、macOS 69.0 MB 满足）。阈值**没有被放宽**。决策门禁 `DESKTOP_SMOKE` 已由 Maintainer 放行，但**仓库里没有留存 Linux 真机（带 GPU、窗口管理器与真实托盘）的复测数据，也没有书面豁免文件**；在有真机数据或书面豁免之前，Linux 的内存指标应按“超出阈值、未复测”理解。
- macOS 冷启动在 2 秒阈值两侧波动（1.6–2.2 秒，`macos-latest` 共享虚拟机上的单次运行），需要真机复测。
- Linux 只支持 GTK3 / WebKitGTK 4.1 路径（`-tags gtk3`），官方说明 GTK3 的保留期只到 Wails v3.1；真实桌面（GNOME / KDE 等）的托盘行为没有实测。
- 复用的已有内核退出后外壳不会自动拉起（设计如此），但前端目前没有“启动内核”按钮，只能重启外壳或自行启动 daemon。
- 回环承载层只在 Windows 上默认启用；Cookie 按主机而不是按端口隔离（见上）。
- 打包（NSIS / DMG / deb / AppImage）、代码签名、公证、WebView2 运行时分发与自动更新**不在**本子系统范围内，由打包更新子系统负责（见 [打包、uv 引导与自动更新](packaging-update.md)；桌面外壳所在的独立模块 `desktop/` 不在根模块 `archtest` 的扫描范围内，R34 / R36 由 `desktop_test.go` 的 `desktopRules` 单独施加：`desktop/` 不得直接导入 `internal/pyenv`、`internal/update`、`internal/updatecli`，将来外壳接入更新入口时须先同步改 R36 与 `desktopRules`）：Windows NSIS 安装包（Issue #87 P8.3a-1）由 `packaging/` 构建并带 WebView2 检测提示（不内置引导程序、不联网下载），其开始菜单快捷方式用 `--daemon-arg` 让拉起的 daemon 带 `--auto-setup-venv --offline-venv --wheel-dir --python-dir`（首次启动在用户数据目录离线建插件环境）；macOS DMG 的 `.app` 以 shell launcher（`CFBundleExecutable`）补齐同样的参数后 exec 外壳，Linux deb 的 `.desktop` 与 AppImage 的 `AppRun` 用同口径参数（Issue #87 P8.3a-2，AppImage 的常驻内核落地到用户数据目录运行）；这些安装包的构建与验包由发布流水线 `.github/workflows/release-package.yml` 覆盖（Issue #87 P8.3b），真实的代码签名与公证凭证不在仓库内、保持环境变量门控。
- 托盘交互与窗口激活等需要真实桌面的手动项，探针与 CI 都没有覆盖。
