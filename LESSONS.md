<!-- reviewed-through: 8f007a90068f3bf9764c5b8f49c4f593871339ab (2026-12-06 12:10 +0800) -->
# 合并工作教训库（Lessons from Merged Work）

DuoHelm 的日常开发、审查与演进由 Coding Agents 协同完成，人类 Maintainer 负责把控架构边界、产品决策、安全终审与规则升级。

每次夜间复盘审计（Nightly Audit，流程见 [Agent 运维操作手册](docs/agent-operations.md)）会回看当日合入的提交，专门排查三类问题：

- **当天或短期内再次返工的修复**（修漏 sibling、未追踪全路径、掩盖根因）；
- **本不该合入的变更**（范围外改动、破坏既有契约、跳过安全检查、陈旧树覆盖他人提交）；
- **验证过于薄弱的提交**（未手破复现、只跑局部测试、未在真实边界或沙箱下验证、遗留红测）。

在修改代码前必须先阅读本文件。每条教训固定包含：**规则、原因、精确证据（commit / PR / issue）以及出现天数（`Seen N×`）**。

## 演进与晋升机制

1. **三振晋升（3-Day Promotion）**：同一类失误在 **3 个不同日期** 的复盘中被记录（`Seen 3×`），必须从本文件的“活跃教训”晋升写入 [docs/code-standards.md](docs/code-standards.md)，并在本文件“已晋升至代码规范”中留档。
2. **规则代码化（Rule-to-Guard）**：> **当一条规则反复被遗漏时，把检查放到工作已经必经的路径上（When a rule keeps being missed, put its check where the work already runs）。**
   能做成静态扫描、结构校验、契约校验或单元测试守卫的规则，优先下沉到 `scripts/check-repo-guards.mjs` 或对应子包的自动化测试中，而不是无限拉长文本提示词。

## 记录模板

新增教训时请严格遵循以下格式：

```markdown
**<一句可执行的明确规则。>**
- 原因与场景：说明旧做法如何失效、为什么容易被忽略，以及正确的检查/实现方式。
- 证据：列出具体 commit SHA、PR 或 Issue 编号及日期。
- Seen 1× (YYYY-MM-DD).
```

---

## 活跃教训（Active Lessons）

### 验证盲区

**提交前必须在本机跑完 CI 里会跑的 lint 与目标平台检查（golangci-lint、三平台），跑不了就先在 body 写明并预期 CI 可能红，不得把“推上去看 CI”当验证手段。**
- 原因与场景：多个 PR 的第一版只跑了 `go vet` 与 `go test`，lint 与 macOS 上的问题要靠 CI 才暴露，随后产生一串只为修红灯的补丁提交。M0.5 的 PR #13 一个分支上就连续三次因此返工（SA9009、macOS 子进程竞态、QF1001），7e696b0 的 body 自己也承认“第三次只能靠 CI 才发现”。正确做法：提交前用固定版本的 golangci-lint（`go run ...@v2.15.0 run ./...`）和与 CI 相同的任务入口跑一遍，并避免在测试里起会写沙箱 HOME 的子进程。
- 证据：6ce6273（2026-12-05，16 处 errcheck，body 自述为验证顺序疏漏）；b20989a（2026-12-05，上一提交只验证了“local 会失败”，没验证 job 级 env 能否压过 setup-go，PR #11 的 CI 才暴露）；fef6906、4b13ce5、7e696b0（2026-12-06，PR #13，SA9009、macOS TempDir 竞态、QF1001，均由 CI 报出）。
- Seen 2× (2026-12-06).

### 守卫与文档的口径

**新增或改动机械守卫时，对“解析失败 / 状态未知 / 大小写与平台差异”各写一条先红后绿的反例，并核对文档与报错文案的措辞不强于守卫的实际检查。**
- 原因与场景：新守卫的第一版常把“读不到、不认识、写法不同”放行，要等审阅者对抗性实测才发现；文字描述（注释、Desc、报错文案）也常比实现更严或与真实 API 签名不符，读者会误以为已被机械保证。这违反基线规则“失败即 unknown”，应在第一版就自带这类反例，而不是靠评审补。另外 a143941 修了 `isDirectRun` 的大小写比较，但明知 `scripts/nightly-audit.mjs:310-311` 仍是区分大小写的同类写法，只在 PR 披露而未修，属于已知遗留的 sibling。
- 证据：a143941（2026-12-05，守卫入口判断在 Windows 上可能静默通过）；9a37e5c（2026-12-05，注释与真实 gRPC 签名不符、`Transport: nil` 被放过）；31de539（2026-12-06，四处 fail-open：带版本 replace、大小写、From 模式合集、`err == nil` 吞错）；7dae1ad（2026-12-06，probes 守卫三处漏报与 git 口径分叉）；2e227c9（2026-12-06，R1 描述比检查更严）。
- Seen 2× (2026-12-06).

---

## 已晋升至代码规范（Moved to Code Standards）

以下规则作为 DuoHelm 项目启动阶段的初始工程基线直接写入 [docs/code-standards.md](docs/code-standards.md)（未经本仓库的 `Seen 3×` 流程）。今后 DuoHelm 在自身复盘中若发现某条基线规则不适用，可以按证据修订或降级：

- 修复必须覆盖所有同类 sibling，并端到端追踪全路径；
- 变更必须重算所有建立在旧假设上的下游逻辑与测试；
- 读取、解析或校验失败意味着 `unknown`，绝不等于 `empty`、`none` 或 `equal`；
- 强制手破复现（Red-before-Green），禁止写出在旧代码上也能通过的空壳测试；
- 主干红测即刻止血，禁止以 `fails the same on origin/main`、`passes alone`、`under load` 作为放行借口；
- Commit Body 作为不可抵赖的审计账本，且合入强制 `--match-head-commit`；
- 多 Agent 必须通过独立 `git worktree` 与仓库级 `suite.lock`（所有 worktree 共享）隔离并发冲突。

---

## 已固化为机械守卫（Promoted to Guard Tests）

以下规则已由 [scripts/check-repo-guards.mjs](scripts/check-repo-guards.mjs) 与 [scripts/check-commit-messages.mjs](scripts/check-commit-messages.mjs) 机械强制执行（CI 与本地必跑）：

- 必需治理文档（`CLAUDE.md`、`AGENTS.md`、`LESSONS.md`、`docs/code-standards.md`、`docs/subsystems/README.md`、`docs/contributors.md`、`docs/agent-operations.md`、`.github/pull_request_template.md`）不得缺失；
- `CLAUDE.md` 必须同时注入 `@AGENTS.md` 与 `@LESSONS.md`；
- `LESSONS.md` 必须维护有效的 `<!-- reviewed-through: ... -->` 审计水位线标记；
- 治理与设计文档中的相对 Markdown 链接不得断链；
- `docs/subsystems/` 下的每份子系统设计文档必须在 `docs/subsystems/README.md` 登记索引；
- 会在 push 到 `main` 时运行的 CI 工作流，`cancel-in-progress` 只能是 `false` 或引用 ref / 事件类型的条件表达式，确保主干能产出完整绿构建作为发布锚点；
- PR 中每个非合并提交的 subject 必须是 `<area>: <行为变化>`（描述部分用中文书写，至少含一个汉字），body 必须包含 `Not run` / `Not tried` / `Not covered` 披露行；
- PR 标题须满足与 subject 相同的格式与中文要求（[.github/workflows/pr-title.yml](.github/workflows/pr-title.yml)，标题被编辑时重跑）。
