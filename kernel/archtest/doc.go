// Package archtest 用 Go 测试锁定仓库的包依赖方向（模块边界）。本包没有生产代码，全部内容在 _test.go 里。
//
// 做法：用 go/build 解析根模块下每个包的 import（不启动子进程、不联网），在包依赖图上按表驱动的规则
// 检查“来源包不得（直接或经其他项目内包间接）依赖目标包”，违规时输出完整依赖链。规则表见 rules_test.go 的
// importRules，M1 起追加内核内部单向依赖时只需在表里加一行。
//
// 首批 4 条规则（Issue #7 M0.5）：
//  1. kernel/cli/...、kernel/tui/... 不得依赖 kernel/internal/...（与内核交互走生成的契约 gen/go/...，本规则只禁止依赖 kernel/internal，不限制其他包）；
//  2. gateway/... 不得依赖 kernel/internal/...；
//  3. 根 internal/... 不得依赖 kernel/...、gateway/...；
//  4. kernel/...、gateway/...、gen/...、根 internal/... 不得依赖 probes/...，
//     根 go.mod 也不得 require / replace 任何 probes/ 模块。
//
// 扫描口径与限制：
//   - 来源包自己的测试文件（_test.go）里的 import 也算；传递路径只沿生产代码 import 走。
//   - 对 {linux, windows, darwin} × {amd64, arm64} × {cgo 开, 关} 共 12 种构建环境各解析一遍并取并集，
//     系统、架构专属文件和 //go:build !cgo 文件里的违规不会漏。自定义 build tag 下才编译的文件不在其中。
//   - 自带 go.mod 的子目录是独立模块（如 probes/ 下的探针），不属于根模块，不被扫描。
//   - 读取、解析失败，或某条规则的任何一个来源模式没匹配到包，都按“未知”判失败，而不是当作“没有违规”。
//   - 不覆盖：go.work 的 use 指令（M0.6 约定探针不加入 go.work）、反射或运行时拼出的 import，
//     以及 linkname 指令等绕过 import 的引用。
//
// 每条规则都有反例测试：在临时目录里构造一个真正违反该规则的模块，确认只有该规则报错
// （Red-before-Green，见 archtest_test.go 的 TestRulesRejectViolations）。
package archtest
