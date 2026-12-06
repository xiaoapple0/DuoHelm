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

### 验证顺序：CI 必跑的检查先在本地跑

**改动 Go 代码后，推送前必须在本地以 Taskfile 固定的版本运行 CI 的同一套静态检查（至少 `golangci-lint run ./...`）；本地跑不了时在 Commit Body 写明，并预期 CI 会红，不得把 lint 当成“推送后再看”的默认步骤。**
- 原因与场景：多个提交只在本机跑了 `go vet` / `go test` 就推送，lint 问题只能靠 PR 上的 CI 发现，每次都要追加一个修复提交、多跑一轮 CI。errcheck、staticcheck SA9009、QF1001 都是 `go vet` 不报、`golangci-lint` 必报的问题。7e696b0 的 body 自己写明这是同一 PR 第三次只能靠 CI 发现问题。CI 环境相关的假设（如 job 级 `env` 能否覆盖 setup-go 写入 `GITHUB_ENV` 的值）同样应在提交前查证，或在 body 里写明未验证。正确做法：推送前运行 `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@<Taskfile 固定版本> run ./...`（或 `task lint`），模块缓存缺失时先在联网状态下预热，而不是记为 Not run 后交给 CI。
- 证据：
  - 6ce6273（2026-12-05，PR #12）：前三个提交未跑 lint，补跑后修 16 处 errcheck；
  - b20989a（2026-12-05，PR #11）：上一提交的 job 级 `GOTOOLCHAIN: auto` 未经验证，PR CI 的 lint job 红；
  - fef6906（2026-12-06，PR #13）：PR CI 报 staticcheck SA9009；
  - 7e696b0（2026-12-06，PR #13）：PR CI 报 staticcheck QF1001；
  - 4b13ce5（2026-12-06，PR #13）：macOS 作业因 `go mod edit` 子进程与 TempDir 清理竞态而红，只能靠 CI 发现（佐证）。
- Seen 2× (2026-12-05, 2026-12-06).

### 新守卫：提交前先对抗性地找放行缺口

**新增或扩展守卫时，提交前必须按被守卫工具的真实语义逐项构造“看似合规、实际违规”的反例（字段出现但取值无效、大小写不敏感的文件系统、注释与引号、多个来源模式逐个匹配、相对路径按所在目录解析），并尽量与真实工具交叉验证；不能判定的写法按 unknown 失败。**
- 原因与场景：本区间三个新守卫都在合入前被审阅指出放行缺口，各自追加了修复提交：netguard 的静态守卫把“`Transport` 字段出现”当成“字段有效”，显式 `Transport: nil` 被放进合规用例；archtest 依赖规则守卫漏掉带版本的 replace、大小写变体、单个来源模式失配、非“不存在”的 stat 错误；probes 守卫漏掉 probes/ 根目录的 .go 文件、`.gitattributes` 行尾注释与 `[!x]` 取反（与真实 git 语义相反）、go.work 中相对 go.work 所在目录的 use/replace。这类缺口不会让任何既有测试变红，只有主动扮演“绕过者”才能发现。
- 证据：
  - 8e49fa0 → 9a37e5c（2026-12-05，PR #12）：`Transport: nil` 放行，注释中的 gRPC 用法签名不符无法编译；
  - 85fa939 → 31de539（2026-12-06，PR #13）：审阅指出四处盲区与 fail-closed 缺口；
  - 3a3fb29 → 7dae1ad（2026-12-06，PR #14）：首个提交 18 分钟后修三处阻塞漏报与解析口径。
- Seen 2× (2026-12-05, 2026-12-06).

### 范围外的同类点必须落到可追踪的位置

**修复中发现但不在本次范围内的同类问题，必须当场修复或开 Issue 跟踪并在 Commit Body 引用编号；只在 PR 正文里披露不算处理。**
- 原因与场景：a143941 修复了 `scripts/check-generated.mjs` 中区分大小写的“是否直接运行”判断（Windows 上会静默退出 0、什么都不检查），并指出 `scripts/nightly-audit.mjs` 有同样写法，但只在 PR 中披露、留给 Maintainer。PR 合入后没有 Issue 跟踪，截至 8f007a9 该处（`scripts/nightly-audit.mjs` 的 `isDirectRun`）仍是区分大小写比较。披露在已合入 PR 的正文里，之后没有人会再看到。
- 证据：a143941（2026-12-05，PR #10）；`gh issue list --search isDirectRun --state all` 于 2026-12-06 无结果。
- Seen 1× (2026-12-05).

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
