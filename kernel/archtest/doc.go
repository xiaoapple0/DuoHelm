// Package archtest 用 Go 测试锁定仓库的包依赖方向（模块边界）。本包没有生产代码，全部内容在 _test.go 里。
//
// 做法：用 go/build 解析根模块下每个包的 import（不启动子进程、不联网），在包依赖图上按表驱动的规则
// 检查“来源包不得（直接或经其他项目内包间接）依赖目标包”，违规时输出完整依赖链。规则表见 rules_test.go 的
// importRules，M1 起追加内核内部单向依赖时只需在表里加一行。
//
// 首批 4 条规则（Issue #7 M0.5，编号 R1–R4）：
//  1. kernel/cli/...、kernel/tui/... 不得依赖 kernel/internal/...（与内核交互走生成的契约 gen/go/...，本规则只禁止依赖 kernel/internal，不限制其他包）；
//  2. gateway/... 不得依赖 kernel/internal/...；
//  3. 根 internal/... 不得依赖 kernel/...、gateway/...；
//  4. kernel/...、gateway/...、gen/...、根 internal/... 不得依赖 probes/...，
//     根 go.mod 也不得 require / replace 任何 probes/ 模块。
//
// M1 内核运行时层追加 3 条规则（Issue #20 M1.9，设计见 docs/subsystems/plugin-supervisor.md）：
//   - R6：kernel/internal/manifest/... 不得（直接或间接）依赖 supervisor、proctree、pluginipc（清单解析层不得依赖运行时层）；
//   - R7：proctree 与 pluginipc 互不（直接或间接）依赖，且都不得依赖 supervisor（两个底层原语只在 supervisor 汇合）；
//   - R8：除 supervisor 与 proctree 自己外，kernel/internal/... 下的包不得直接依赖 proctree。R8 只检查直接 import
//     （含来源包自己的测试文件，不展开传递依赖）：经 supervisor 间接依赖 proctree 是合法的，经其他中间包依赖则由那个
//     中间包自己的直接 import 被抓到。R8 只覆盖 kernel/internal，不覆盖 kernel/cmd（cmd 经 supervisor 使用进程树，
//     其不直接依赖 proctree 由 kernel/cmd/duohelm 的实现与评审保证，本规则不检查它）。
//
// probes/ 约定（Issue #7 M0.6，约定文档见 probes/README.md，实现见 probes_test.go）在规则 4 之上追加：
//   - 规则 4（续）：probes/<名称>/ 必须自带 go.mod 且模块路径为 <根模块>/probes/<名称>；
//     probes/ 根目录下不得直接放 .go 文件或 go.mod；任何 go.work 的 use / replace 不得指向 probes
//     （相对路径按 go.work 所在目录解析）；根 .gitattributes 必须让 probes/ 整体 export-ignore
//     （git archive 与 GitHub 源码包据此排除，这是目前唯一存在的发布选取机制，最终发布产物清单留到 M4 验收）；
//   - 规则 5：probes/<名称>/README.md 必须有非空的「运行方法」「通过标准」「实测结论」三个二级小节。
//
// 扫描口径与限制：
//   - 来源包自己的测试文件（_test.go）里的 import 也算；传递路径只沿生产代码 import 走。
//   - 对 {linux, windows, darwin} × {amd64, arm64} × {cgo 开, 关} 共 12 种构建环境各解析一遍并取并集，
//     系统、架构专属文件和 //go:build !cgo 文件里的违规不会漏。自定义 build tag 下才编译的文件不在其中。
//   - 自带 go.mod 的子目录是独立模块（如 probes/ 下的探针），不属于根模块，不被扫描。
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
