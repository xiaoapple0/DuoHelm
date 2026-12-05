# DuoHelm

DuoHelm 的业务功能尚未开始实现。目前仓库里是**开发基础设施**：让多个 Coding Agent 能在同一仓库里各自独立工作，并让维护者凭证据决定是否合入。

- **开箱可用**（只需 Node.js 与 Git，见下文环境要求）：
  - Agent 入口与规范：`CLAUDE.md` → `AGENTS.md`、`LESSONS.md`。
  - 仓库守卫与提交信息守卫：`scripts/check-*.mjs`，PR CI 会运行。
  - 每个任务一个独立 worktree：`scripts/new-worktree.*`。
  - 仓库级测试套件锁：`scripts/with-suite-lock.*`，bash 与 PowerShell 两种入口共用同一把锁。
  - 在隔离环境中运行的脚本测试：`scripts/*.test.mjs`。
- **需要额外配置**：夜间复盘审计（`.github/workflows/nightly-audit.yml`）。
  - 需要在仓库 Secrets 中配置 `ANTHROPIC_API_KEY`，并在仓库设置中允许 GitHub Actions 创建 pull request。
  - 首次启用时，请从 `main` 手动触发一次，确认能开出复盘 PR。
  - 未配置时，它只输出提示并成功退出。

## 开发与 Agent 自动化协作

本仓库采用 **Agent-Native 自动化开发 + 工程护栏（Human-on-the-loop）** 研发规范，核心入口与制度如下：

- [CLAUDE.md](CLAUDE.md) / [AGENTS.md](AGENTS.md)：Coding Agent 统一入口与核心硬纪律
- [LESSONS.md](LESSONS.md)：夜间复盘教训库与“三振晋升 → 规则代码化”演进闭环
- [docs/code-standards.md](docs/code-standards.md)：代码、测试（强制 Red-before-Green）、提交审计账本与合入规范
- [docs/subsystems/README.md](docs/subsystems/README.md)：子系统架构契约索引与维护规则
- [docs/contributors.md](docs/contributors.md)：社区 PR 与外部 Issue 代码“先查害、再执行”安全防线与声誉治理
- [docs/agent-operations.md](docs/agent-operations.md)：多 Agent Worktree 隔离、`suite.lock` 测试互斥锁、公开 Issue 评论信任边界与夜间审计 SOP

**环境要求**：Node.js ≥ 22（与 CI 一致；`node --test "scripts/*.test.mjs"` 的 glob 参数需要 Node 21+）、Git ≥ 2.31（`with-suite-lock` 依赖 `git rev-parse --path-format=absolute`）；PowerShell 脚本兼容 Windows PowerShell 5.1 与 PowerShell 7+。`with-suite-lock` 在 Windows 上由 PowerShell 持锁（Git Bash 入口也需要 `powershell.exe` 或 `pwsh.exe`），在 Linux 等系统上需要 util-linux 的 `flock`。

**无人值守边界**：

- **自动恢复，无需人工**：测试锁的持有者崩溃或被杀后，下一个等待者直接接手（无论它用的是 Bash 还是 PowerShell 入口）；夜间复盘的结果分支已推送、但开 PR 失败时，下次运行只补开 PR，不再调用模型。
- **保留原状态，下次自动重试**：夜间复盘没有写出审计摘要、补丁越出 `LESSONS.md` / `docs/code-standards.md` 或改动了水位线、守卫或提交信息检查失败时，不发布、不推进水位线；没有新提交或仍有未关闭的复盘 PR 时直接跳过。
- **必须等人决定**：合入任何 PR（包括复盘 PR 与其中的规则晋升）；水位线格式错误或不在 `main` 历史上时修正 `LESSONS.md` 第 1 行；外部/社区 PR 触发“先查害、再执行”熔断时的裁决，以及运行或吸收公开 Issue 中非维护者评论附带的补丁、脚本或复现代码；等锁超时时排查仍在占锁的进程。

本地校验仓库级机械守卫：

```sh
node scripts/check-repo-guards.mjs
node --test "scripts/*.test.mjs"
node scripts/check-commit-messages.mjs origin/main..HEAD
```
