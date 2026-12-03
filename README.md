# DuoHelm

项目说明待补充。

## 开发与 Agent 自动化协作

本仓库采用 **Agent-Native 自动化开发 + 工程护栏（Human-on-the-loop）** 研发规范，核心入口与制度如下：

- [CLAUDE.md](CLAUDE.md) / [AGENTS.md](AGENTS.md)：Coding Agent 统一入口与核心硬纪律
- [LESSONS.md](LESSONS.md)：夜间复盘教训库与“三振晋升 → 规则代码化”演进闭环
- [docs/code-standards.md](docs/code-standards.md)：代码、测试（强制 Red-before-Green）、提交审计账本与合入规范
- [docs/subsystems/README.md](docs/subsystems/README.md)：子系统架构契约索引与维护规则
- [docs/contributors.md](docs/contributors.md)：社区 PR“先查害、再执行”安全防线与声誉治理
- [docs/agent-operations.md](docs/agent-operations.md)：多 Agent Worktree 隔离、`suite.lock` 测试互斥锁与夜间审计 SOP

**环境要求**：Node.js ≥ 22（与 CI 一致；`node --test "scripts/*.test.mjs"` 的 glob 参数需要 Node 21+）、Git ≥ 2.31（`with-suite-lock` 依赖 `git rev-parse --path-format=absolute`）；PowerShell 脚本兼容 Windows PowerShell 5.1 与 PowerShell 7+。`with-suite-lock` 在 Windows 上由 PowerShell 持锁（Git Bash 入口也需要 `powershell.exe` 或 `pwsh.exe`），在 Linux 等系统上需要 util-linux 的 `flock`。

本地校验仓库级机械守卫：

```sh
node scripts/check-repo-guards.mjs
node --test "scripts/*.test.mjs"
node scripts/check-commit-messages.mjs origin/main..HEAD
```
