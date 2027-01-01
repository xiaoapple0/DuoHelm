// Package archtest 用 Go 测试锁定仓库的包依赖方向（模块边界）。本包没有生产代码，全部内容在 _test.go 里。
//
// 做法：用 go/build 解析根模块下每个包的 import（不启动子进程、不联网），在包依赖图上按表驱动的规则
// 检查“来源包不得（直接或经其他项目内包间接）依赖目标包”，违规时输出完整依赖链。规则表见 rules_test.go 的
// importRules，M1 起追加内核内部单向依赖时只需在表里加一行。
//
// 首批 4 条规则（Issue #7 M0.5，编号 R1–R4）：
//  1. kernel/cli/...、kernel/tui/... 不得依赖 kernel/internal/...（与内核交互走生成的契约 gen/go/...，本规则只禁止依赖 kernel/internal，不限制其他包）。
//     M3.7 把来源扩展到 kernel/client/...（客户端连接层）与 kernel/apistate/...（状态文件格式）：它们是客户端与内核共用的包，
//     同样不得依赖内核内部实现。选择“扩展 R1 的来源”而不是新增一条规则，是因为四个包的约束与禁止目标完全相同；
//     apistate 同时被 api 依赖，所以 apistate 里的违规 import 会让 R1 与 R16 一起报错（见反例的期望规则）；
//  2. gateway/... 不得依赖 kernel/internal/...；
//  3. 根 internal/... 不得依赖 kernel/...、gateway/...；
//  4. kernel/...、gateway/...、gen/...、根 internal/... 不得依赖 probes/...，
//     根 go.mod 也不得 require / replace 任何 probes/ 模块。
//
// M1 内核运行时层追加 3 条规则（Issue #20 M1.9，设计见 docs/subsystems/plugin-supervisor.md）：
// （Issue #85 G0b：两个底层原语 proctree、pluginipc 已从 kernel/internal 下沉到根 internal/，供网关托管真实插件进程复用，
// 下面 R6–R9、R11 的“proctree、pluginipc”都指 internal/proctree、internal/pluginipc；supervisor 仍在 kernel/internal。
// 下沉后根 internal 受 R3 约束，R7 与 R11 里对两者的约束与 R3 有重叠，保留是为了让规则表继续逐项写明运行时层的边界。）
//   - R6：kernel/internal/manifest/... 不得（直接或间接）依赖 supervisor、proctree、pluginipc（清单解析层不得依赖运行时层）；
//   - R7：proctree 与 pluginipc 互不（直接或间接）依赖，且都不得依赖 supervisor（两个底层原语只在 supervisor 汇合）；
//   - R8：除 supervisor 与 proctree 自己外，kernel/internal/... 与根 internal/... 下的包不得直接依赖 proctree。R8 只检查直接 import
//     （含来源包自己的测试文件，不展开传递依赖）：经 supervisor 间接依赖 proctree 是合法的，经其他中间包依赖则由那个
//     中间包自己的直接 import 被抓到。R8 只覆盖 kernel/internal 与根 internal，不覆盖 kernel/cmd 与 gateway（cmd 经 supervisor 使用进程树，
//     其不直接依赖 proctree 由 kernel/cmd/duohelm 的实现与评审保证，本规则不检查它）。
//
// M2 本地基础设施层追加 7 条规则（Issue #36 M2.8c，编号从 R9 顺延，R5 是下面的探针 README 守卫；设计见
// docs/subsystems/storage.md 的“包依赖方向”一节）。基础设施层指 store、audit、config、secrets、eventbus、scheduler：
//   - R9：基础设施层不得依赖插件运行时层 supervisor、proctree、pluginipc；
//   - R10：eventbus 是叶子包，不得依赖任何 kernel/internal 包（因此它必须保持单个包）；
//   - R11：反向禁止——supervisor、proctree、pluginipc、manifest 不得依赖任何基础设施包，supervisor 与事件总线、审计的
//     连接只在 daemon（kernel/cmd/duohelm）里经 OnStateChange 回调完成；
//   - R12：store 是最底层，不得依赖 audit、config、secrets、eventbus、scheduler（含传递依赖），
//     也不得直接导入 kernel/ 下除自身以外的任何包（含测试文件）；
//   - R13：audit 只依赖 store，不得依赖 config、secrets、scheduler、eventbus；
//   - R14：secrets 不得依赖 audit、config、scheduler；
//   - R15：只有 kernel/internal/store（精确匹配，不含子包）可以直接导入 modernc.org/sqlite（含其子路径），只检查直接
//     import，其他包经 store 间接使用是合法的。它是规则表的一行：来源模式 "..." 表示整个根模块，目标模式带 "ext:" 前缀表示
//     绝对 import 路径（外部模块）。sql.Open("sqlite", ...) 按驱动名打开、没有 import，不在检查范围内。
//
// M3 控制 API 追加 1 条规则（Issue #63 M3.2a，设计见 docs/subsystems/control-api.md）：
//   - R16：控制 API 服务端 kernel/internal/api 不得依赖任何其他 kernel/internal 包（它在本包里定义小接口，由 daemon 写适配器接入）；
//     与 R10 同理，它必须保持单个包，子包依赖 api 本身也会被判为违规。
//
// M3.7 收尾追加 4 条规则（Issue #63 M3.7，编号接在 R16 之后；设计见 docs/subsystems/control-api.md、halt.md、cli-tui.md）：
//   - R17：除 kernel/cmd/duohelm 与包自身（api、halt 及各自子包）外，任何包不得直接导入 kernel/internal/api 与 kernel/internal/halt。
//     只检查直接 import，且包含来源包自己的测试文件：archtest 把测试依赖与生产依赖合并检查，无法写“只允许测试依赖”的例外，
//     scheduler 的测试用假 Gate，不需要导入 halt。kernel/cmd/duohelm 是精确匹配，它的子包不在豁免范围；
//   - R18：kernel/internal/halt 只可依赖 store、audit、eventbus、scheduler（用于 Gate 类型），不得依赖 config、secrets、
//     supervisor、proctree、pluginipc、api。只检查直接 import：白名单以黑名单形式表达，不含将来新增的包与 manifest
//     （scheduler 本身依赖 manifest），这两类直接依赖由评审把关；
//   - R19：只有 kernel/cli/...（含子包）、kernel/cmd/duohelm 与 gateway/cmd/duohelm-gateway（均为精确匹配）可以直接导入 github.com/spf13/cobra（含子路径）；
//   - R20：只有 kernel/tui/...（含子包）可以直接导入 github.com/charmbracelet/ 下的库。
//     R19、R20 与 R15 同型：来源是整个根模块，目标是外部模块（"ext:" 前缀），只检查直接 import（含测试文件）。
//
// 桌面外壳与零构建前端追加 3 条规则（Issue #84 D3，编号接在 R20 之后；设计见 docs/subsystems/desktop-shell.md）：
//   - R21：web/... 只能依赖标准库：不得依赖项目内任何包、第三方库或 import "C"。目标模式 nonStdlibPattern 匹配全部非标准库路径
//     （第一个路径段含 "." 的都算，"C" 与相对路径也算），把白名单表达成规则表的一行；只检查直接 import（含测试文件）；
//   - R22：独立模块 desktop/（它自带 go.mod，根模块的包扫描会跳过它，由 desktop_test.go 单独解析）的任何包（含测试文件）不得依赖
//     <根模块>/kernel/internal/... 与 <根模块>/probes/...；desktop/go.mod 的模块路径必须是 <根模块>/desktop，必须 `replace <根模块> => ..`，
//     不得 require / replace probes 模块或 replace 到 probes 目录（与根 go.mod 共用 replaceViolations）。扫描除了 12 种构建环境，
//     还解析 Linux 的 -tags gtk3 环境；desktop/ 读不到、解析失败或没有任何包都按“未知”判失败；
//   - R23：Wails（github.com/wailsapp/...）只能出现在 desktop/：根模块任何包不得直接导入它，根 go.mod 不得 require 它
//     （根模块保持纯 Go、无 CGO）。与 R15、R19、R20 同型。
//
// 显式非回环出站入口追加 1 条规则（Issue #85 G0a，编号接在 R23 之后；设计见 internal/egress 的包注释）：
//   - R24：只有 kernel/internal/gatewayclient 与 internal/update（均为精确匹配，不含子包；含各自的测试文件）可以直接导入
//     internal/egress，其余包出站只能经只连回环的 internal/netguard。只检查直接 import：它们的上游调用方（如 daemon）
//     经它们间接使用 egress 是合法的。egress 自身及子包不受约束；规则表的禁止目标若不存在（目录被改名或搬走），
//     规则会静默失效，由 TestEgressRuleTargetExists 判失败。独立模块 desktop/ 不在根模块扫描范围内、但 Go 的 internal 规则允许它导入
//     根 internal/egress，所以 desktop_test.go 的 desktopRules 对整个 desktop 模块（含测试文件与 -tags gtk3 环境）单独施加同一条 R24。
//
// 跨机网关的架构守卫追加 6 条规则（Issue #85 G4b，编号接在 R24 之后；设计见 docs/subsystems/gateway.md）：
//   - R25：internal/gwcrypto（含子包与测试文件）只能依赖标准库与根 internal 的其他包（目前只有 internal/netguard、internal/testsandbox），
//     不得依赖第三方库、import "C"（CGO）、生成契约 gen，或 internal 之外的任何项目内包（web、desktop、kernel、gateway、probes 与将来新增的顶层包）；只检查直接 import。
//     目标用新增的 nonInternalPattern 表达白名单（既非标准库、也不在根模块 internal/... 之内；名字与根模块相近的路径、cgo 伪包 "C"、相对路径与空路径都算违规，Fail-Closed）。
//     导入 kernel、gateway、probes 的违规会与 R3 / R4 同时报告，反例按 "R25+R3" 形式断言。
//   - R26：kernel/internal/gatewayclient 只依赖 store、audit、secrets、eventbus 与 internal/egress、internal/gwcrypto、生成契约；
//     不得直接依赖 config、scheduler、halt、api、manifest、supervisor、proctree、pluginipc 与 kernel/cli、kernel/tui、kernel/client。
//     只检查直接 import（secrets 自己依赖 manifest 是合法的传递依赖）。
//   - R27：只有 kernel/cmd/duohelm（精确匹配，不含子包）与 gatewayclient 自身可以直接导入 gatewayclient；规则表的禁止目标若不存在，
//     由 TestGatewayclientRuleTargetExists 判失败。
//   - R28：kernel 的任何包（含传递依赖）不得依赖 gateway，是 R2 的反方向；二者共用的代码只在根 internal、gen/go 与 kernel/apistate。
//   - R29：网关内只有 gateway/internal/host（含子包）可以直接导入 internal/proctree 与 internal/pluginipc（R8 在内核侧的对应收口）。
//   - R30：网关内部分层 state ← auth、guard ← server ← admin，host 是叶子（不依赖也不被 state、auth、guard、server、admin 依赖）；检查传递依赖。
//
// 远程网页管理的依赖边界追加 2 条规则（Issue #86 R4b，编号接在 R30 之后；设计见 docs/subsystems/remote-web.md）：
//   - R31：只有 kernel/cmd/duohelm（精确匹配，不含子包）与 remote 自身（含子包）可以直接导入 kernel/internal/remote；
//     任何其他包（含测试文件、客户端 kernel/cli、kernel/tui、kernel/client 与 gateway）都不得导入。与 R17、R27 同型：远程服务只在 daemon 里汇合，
//     开关与设备管理只经本机回环控制 API 的 RemoteAdminService 到达 daemon。导入 remote 的客户端、网关与根 internal 会与 R1、R2、R3 同时报告，
//     反例按 "R1+R31" 形式断言。规则表的禁止目标若不存在（目录被改名或搬走），由 TestRemoteRuleTargetExists 判失败。只检查直接 import。
//   - R32：kernel/internal/remote（含子包与测试文件）只依赖 store、audit、secrets、web、生成契约与根 internal 的辅助包（winacl、testsandbox），
//     不得直接依赖 api、halt（R17 同时禁止）、gatewayclient（R27 同时禁止）、config、scheduler、eventbus、manifest、supervisor、proctree、pluginipc
//     与客户端层 kernel/cli、kernel/tui、kernel/client。只检查直接 import（secrets 自己依赖 manifest 是合法的传递依赖）；黑名单不含将来新增的包，由评审把关（与 R18 同型）。
//
// 打包与更新的依赖边界追加 5 条规则（Issue #87 P8.4b，编号接在 R32 之后；设计见 docs/subsystems/packaging-update.md）：
//   - R33：internal/pyenv（含子包与测试文件）只能依赖标准库、github.com/pelletier/go-toml/v2 与 internal/testsandbox，不得依赖其他任何包
//     （egress、netguard、proctree、pluginipc、update、kernel、gateway、gen、web、其他第三方库与 import "C"）。pyenv 只调 uv 子进程，自己不联网、不托管进程。
//     白名单由规则表新增的 Allow 字段表达：Forbidden 取 nonStdlibPattern，Allow 列出放行项，将来新增的依赖必须先改规则（Fail-Closed）。只检查直接 import。
//   - R34：只有 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway（均精确匹配，不含子包；含测试文件）与 pyenv 自身可以直接导入 internal/pyenv：
//     环境准备只在命令入口汇合，kernel/internal（尤其 supervisor：它永远不创建环境）、gateway/internal 与根 internal 的其他包都不得导入。只检查直接 import。
//     独立模块 desktop/ 不在根模块扫描范围内、但 Go 的 internal 规则允许它导入，所以 desktop_test.go 的 desktopRules 对整个 desktop 模块（含测试文件与 -tags gtk3 环境）单独施加同一条 R34。
//   - R35：internal/update（含子包 cmd/duohelm-sign 与测试文件）只能依赖标准库、golang.org/x/sys、internal/egress、internal/winacl 与 internal/testsandbox；
//     internal/updatecli 只能依赖标准库、internal/update 与 internal/testsandbox（出站只在 update.Downloader 里经 egress 发生）。两者纯 Go 无 CGO，不依赖 kernel、gateway、cobra 与任何外壳框架。
//     与 R33 同型的白名单，两组来源分开列出。只检查直接 import。
//   - R36：internal/update 只能被 internal/updatecli、kernel/cli、gateway/cmd/duohelm-gateway 直接导入；internal/updatecli 只能被 kernel/cli、kernel/cmd/duohelm、
//     gateway/cmd/duohelm-gateway 直接导入（均精确匹配，含测试文件；两组分开列出）：更新能力只在命令入口汇合。独立模块 desktop/ 不在根模块扫描范围内，
//     但 Go 的 internal 规则允许它导入这两个包（直接导入 update 还会经 update.Downloader 间接获得 egress 的出站能力而绕过 R24），
//     所以 desktop_test.go 的 desktopRules 对整个 desktop 模块（含测试文件与 -tags gtk3 环境）单独施加同一条 R36；将来外壳接入更新入口时须先同步改 R36 与 desktopRules。只检查直接 import。
//   - R37：kernel/internal/runver（含子包与测试文件）只能依赖标准库、kernel/internal/store、kernel/internal/audit 与 internal/testsandbox（与 R33 同型的白名单，不依赖 api、halt、supervisor、update 等其余包）；
//     且只有 kernel/cmd/duohelm（精确匹配，不含子包）与 runver 自身可以直接导入它（与 R17、R27、R31 同型的收口：版本变化后的 kernel.updated 审计只在 daemon 启动路径里写）。两组分开列出，只检查直接 import。
//     原先“archtest 尚未为 runver 新增依赖规则”的已知边界（storage.md、README）由本规则关闭。
//     R33、R35、R37 的来源模式（internal/pyenv、internal/update、internal/updatecli、kernel/internal/runver）在目录消失时会自行报“没有匹配到任何包”，所以 R34、R36 与 R37 第二组的禁止目标不需要再单独写“目标存在”测试。
//   - R38：internal/updatecli/builtin（Issue #151 U1：按发布渠道写死的内置更新源白名单、默认清单地址与信任公钥，渠道名由 -ldflags 注入；含子包与测试文件）只能依赖标准库、internal/update 与 internal/updatecli；
//     且只有 kernel/cmd/duohelm、gateway/cmd/duohelm-gateway（均精确匹配，不含子包）与 builtin 自身可以直接导入它：kernel/cli 与 updatecli 只消费入口装配好的 Env，内置信任集只在二进制入口装配。
//     两组分开列出，第一组的来源模式在目录消失时会自行报“没有匹配到任何包”；独立模块 desktop/ 由 desktopRules 对 internal/updatecli/... 的禁止覆盖。只检查直接 import。
//   - R39：kernel/internal/marketdata/barstore（行情库的 K 线与复权因子存取，Issue #196；含子包与测试文件）只能依赖标准库、kernel/internal/store、kernel/internal/marketdata、
//     kernel/internal/scheduler/civil 与 internal/testsandbox（与 R33 同型的白名单，只检查直接 import）。
//
// 历史行情唯一入口（Issue #196，设计见 docs/subsystems/marketdata.md）：
//   - R40：kernel/internal/marketdata/history 不得（直接或间接）依赖 kernel/internal/supervisor 与 kernel/internal/scheduler（精确匹配，civil 子包不受限）；
//   - 源码扫描（marketdata_test.go 的 TestHistoryServiceHasSingleEntry，不是依赖规则）：根模块里除入口包目录与 gen/ 之外的非测试 .go 文件不得出现
//     标识符 NewHistoryServiceClient 或以 HistoryService_ 开头的标识符、对历史契约 historyv1connect 包的导入、以 /duohelm.marketdata.history.v1. 开头的
//     字符串字面量。只用请求与响应类型不受限制；运行时拼接的方法名、反射与独立模块（desktop/、probes/）不在检查范围内。解析失败或没有扫描到入口包判失败。
//
// 允许的方向：audit → store；config、scheduler → store、audit；config、secrets、scheduler → manifest（只用它导出的校验函数）；
// scheduler → eventbus。基础设施包依赖 manifest，所以 manifest 的主包文件（而不是无人导入的子包）依赖运行时层时，
// 这些基础设施包也会经它间接依赖运行时层，同时触发 R9。
//
// probes/ 约定（Issue #7 M0.6，约定文档见 probes/README.md，实现见 probes_test.go）在规则 4 之上追加：
//   - 规则 4（续）：probes/<名称>/ 必须自带 go.mod 且模块路径为 <根模块>/probes/<名称>；
//     probes/ 根目录下不得直接放 .go 文件或 go.mod；任何 go.work 的 use / replace 不得指向 probes
//     （相对路径按 go.work 所在目录解析）；根 .gitattributes 必须让 probes/ 整体 export-ignore
//     （git archive 与 GitHub 源码包据此排除，这是目前唯一存在的发布选取机制，最终发布产物清单留到 M4 验收）；
//   - 规则 5：probes/<名称>/README.md 必须有非空的「运行方法」「通过标准」「实测结论」三个二级小节。
//
// 扫描口径与限制：
//   - 构建环境的 GOROOT / GOPATH 被清空：ImportDir 只读源文件的 import，保留它们只会让每次解析多做 EvalSymlinks，
//     在 Windows 上让本包的数百个反例用例慢到数分钟（解析结果与清空前逐包一致）。
//   - 来源包自己的测试文件（_test.go）里的 import 也算；传递路径只沿生产代码 import 走。
//   - 对 {linux, windows, darwin} × {amd64, arm64} × {cgo 开, 关} 共 12 种构建环境各解析一遍并取并集，
//     系统、架构专属文件和 //go:build !cgo 文件里的违规不会漏。自定义 build tag 下才编译的文件不在其中。
//   - 自带 go.mod 的子目录是独立模块（如 probes/ 下的探针），不属于根模块，不被扫描；desktop/ 是例外，由 R22 单独扫描。
//   - 读取、解析失败，或某条规则的任何一个来源模式没匹配到包，都按“未知”判失败，而不是当作“没有违规”。
//   - go.work 与 .gitattributes 同样按“未知即失败”处理：无法解析的 go.work、无法判定的 .gitattributes 写法
//     （含 **、引号、[!...]、POSIX 字符类的模式，会定义 export-ignore 的 [attr] 宏，
//     export-ignore 所在行里的行尾注释等非法属性写法）、读取失败都返回错误；
//     .gitattributes 的解析器另有与真实 git archive 的交叉验证测试。
//   - 不覆盖：反射或运行时拼出的 import，以及 linkname 指令等绕过 import 的引用；符号链接指向的探针目录；
//     $GIT_DIR/info/attributes 与子目录里的 .gitattributes；core.ignorecase 对 .gitattributes 模式大小写的影响；
//     经环境变量 GOWORK 指定的工作区文件。
//
// 每条规则都有反例测试：在临时目录里构造一个真正违反该规则的模块，确认只有该规则报错
// （Red-before-Green，见 archtest_test.go 的 TestRulesRejectViolations）。
package archtest
