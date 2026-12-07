# DuoHelm

DuoHelm 目前处在**平台建设阶段（Issue #7 的 M0）**：只有 monorepo 骨架、构建与静态检查的工程护栏和 Agent 协作基础设施，**没有任何业务功能或运行时逻辑**（插件托管、调度、事件总线等属于 M1 及以后）。

## 当前交付内容

- **Go 根模块** `github.com/xiaoapple0/duohelm`（版本见下文工具链表）：
  - `kernel/cmd/duohelm`：内核、CLI、TUI 共用二进制的最小入口，目前只支持 `--version`；`kernel/cli`、`kernel/tui` 是占位包；`kernel/internal` 尚无内容。
  - `gateway/cmd/duohelm-gateway`：独立网关宿主的最小入口，目前只支持 `--version`。
  - `proto/` 与 `gen/go/`：用 `buf` 管理的第一份占位契约（`duohelm.plugin.v1` 的 `PluginLifecycle`），生成的 Go 代码入库，CI 校验它与重新生成的结果一致。
  - `internal/testsandbox`：零污染测试沙箱，把用户目录与临时目录重定向到测试私有目录，清理代理、Git 与 `DUOHELM_` 环境变量，并检查测试启动的后台任务与子进程在测试结束前退出。
  - `internal/netguard`：受控拨号入口，项目自己的网络客户端经它拨号时只能连接本机回环，非回环目标在拨号前即被拒绝（不是整个进程的断网）。
  - `kernel/archtest`：用测试锁定包依赖方向（`kernel/cli`、`kernel/tui`、`gateway` 不得依赖 `kernel/internal`，根 `internal` 不得依赖 `kernel`、`gateway`，生产代码不得依赖 `probes/`）以及 `probes/` 约定。
  - `probes/`：技术可行性探针目录，每个探针是独立 Go 模块，约定见 [probes/README.md](probes/README.md)；目前有探针 P1（[probes/p1-local-ipc](probes/p1-local-ipc/README.md)，本地通信）与探针 P2（[probes/p2-process-tree](probes/p2-process-tree/README.md)，进程树清理）。
  - `sdk/python/`：只有一个只含包名与版本的 `pyproject.toml` 占位，Python 工具链尚未接入。
- **Agent 协作基础设施**（只需 Node.js 与 Git）：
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
- [docs/agent-operations.md](docs/agent-operations.md)：多 Agent Worktree 隔离、`suite.lock` 测试互斥锁、公开 Issue 信任边界与夜间审计 SOP

## 环境要求与工具链

### 工具链版本

下表是版本的**文档副本**，真源是“真源文件”一列。升级时先改真源，再改本表；`node scripts/check-repo-guards.mjs` 会逐行核对本表与真源，并检查本文、`AGENTS.md`、`docs/code-standards.md` 里复述的 `task@版本` 调用命令与“Node.js ≥ N”要求，不一致即报错。

| 工具 | 版本 | 真源文件 |
| --- | --- | --- |
| Go | 1.26.0 | `go.mod` 的 `go` 行 |
| Node.js | ≥ 22 | `.github/workflows/*.yml` 的 `node-version` |
| Buf CLI | v1.76.0 | `Taskfile.yml` 的 `BUF_VERSION` |
| golangci-lint | v2.15.0 | `Taskfile.yml` 的 `GOLANGCI_LINT_VERSION` |
| go-task | v3.55.0 | `.github/workflows/go.yml` 的 `TASK` |
| protoc-gen-go | v1.36.12 | `proto/buf.gen.yaml` |
| protoc-gen-go-grpc | v1.6.2 | `proto/buf.gen.yaml` |

- **Go**：`go.mod` 的 `go` 行是构建与测试要求的最低版本，CI 的构建、测试 job 用 `go-version-file: go.mod` 读取它。内核与网关是纯 Go（无 CGO），CI 用 `CGO_ENABLED=0 go build ./kernel/... ./gateway/...` 验收。
- **Buf、golangci-lint、go-task** 不需要预先安装：`Taskfile.yml` 与 CI 都经 `go run <模块>@<固定版本>` 调用它们，首次运行需要联网下载到 Go 模块缓存，之后走缓存。它们要求的 Go 版本可能比 `go.mod` 里的新，本机 `GOTOOLCHAIN` 保持默认的 `auto` 即可自动取用更新的工具链；设为 `local` 时则需要本机 Go 不低于这些工具要求的版本。
- **Node.js ≥ 22**（与 CI 一致；`node --test "scripts/*.test.mjs"` 的 glob 参数需要 Node 21+）与 **Git ≥ 2.31**（`with-suite-lock` 依赖 `git rev-parse --path-format=absolute`）用于仓库守卫与协作脚本。
- **Shell**：PowerShell 脚本兼容 Windows PowerShell 5.1 与 PowerShell 7+。`with-suite-lock` 在 Windows 上由 PowerShell 持锁（Git Bash 入口也需要 `powershell.exe` 或 `pwsh.exe`；手动直接运行 `.ps1` 时，默认的脚本执行策略可能拒绝加载，需要像 `Taskfile.yml` 那样加 `-ExecutionPolicy Bypass`），在 Linux 等系统上需要 util-linux 的 `flock`（macOS 默认没有，可 `brew install flock`）。

### 任务入口

`Taskfile.yml` 是 Go 与 `buf` 任务的统一入口，Windows、macOS、Linux 上用同一套任务名。本机没有安装 `task` 时用下面的形式（以下把它简写为 `task`）：

```sh
go run github.com/go-task/task/v3/cmd/task@v3.55.0 <任务名>
```

| 任务 | 作用 |
| --- | --- |
| `build` | `go build ./...` |
| `test` | `go test ./...`，经仓库级套件锁运行（所有 worktree 共享，同一时刻只跑一套） |
| `test:unlocked` | 不拿套件锁直接 `go test ./...`，只应在确认没有其他会话在跑全量测试时使用 |
| `fmt:check` | `gofmt -l .` 的输出必须为空 |
| `vet` | `go vet ./...` |
| `lint` | 固定版本的 `golangci-lint`，只扫描根模块（不含 `probes/` 下的独立模块） |
| `buf:lint` | 对 `proto/` 运行 `buf lint` |
| `buf:breaking` | 对比 `BUF_BREAKING_BASE`（默认 `origin/main`）上的契约，检查是否引入破坏性变更 |
| `generate` | 由 `proto/` 重新生成 `gen/go/` |
| `generate:check` | 校验入库的 `gen/` 与干净目录重新生成的结果一致 |

### 持续集成

- `.github/workflows/ci.yml`：仓库治理守卫（Node），在 Linux 与 Windows 上运行，另有 PR 提交信息守卫。
- `.github/workflows/go.yml`：
  - Linux、Windows、macOS 三平台运行 `go build`、`go vet`、`gofmt -l`、`go test`，以及 `CGO_ENABLED=0` 的内核与网关构建；
  - Linux 与 macOS 另跑 `go test -race ./...`（Windows 的 `-race` 要等 runner 的 C 工具链验证后再启用）；
  - Linux 上运行 `golangci-lint`、`buf lint`、生成物一致性检查，PR 上还有 `buf breaking`。
- 守卫的 Node 入口与 Go 的 `task` 入口彼此独立，互不替代。

### 已约定、尚未落地

下面几项是已确定的约定，但仓库里还没有对应的代码或 CI，**现在不要求遵守，也没有机械守卫**；首批相关代码引入时再落地并移出本节：

- **日志**：内核与网关用标准库 `log/slog`（目前没有任何日志代码）。
- **Python 插件工具链**：用 `uv` 为每个插件管理独立虚拟环境（`pyproject.toml` + `uv.lock`），用 `ruff` 与 `pyright` 做静态检查，在引入首批 Python 代码时接入 CI。

## 无人值守边界

- **自动恢复，无需人工**：测试锁的持有者崩溃或被杀后，下一个等待者直接接手（无论它用的是 Bash 还是 PowerShell 入口）；夜间复盘的结果分支已推送、但开 PR 失败时，下次运行只补开 PR，不再调用模型。
- **保留原状态，下次自动重试**：夜间复盘没有写出审计摘要、补丁越出 `LESSONS.md` / `docs/code-standards.md` 或改动了水位线、守卫或提交信息检查失败时，不发布、不推进水位线；没有新提交或仍有未关闭的复盘 PR 时直接跳过。
- **必须等人决定**：合入任何 PR（包括复盘 PR 与其中的规则晋升）；水位线格式错误或不在 `main` 历史上时修正 `LESSONS.md` 第 1 行；外部/社区 PR 触发“先查害、再执行”熔断时的裁决，以及运行或吸收公开 Issue 中未获维护者授权作者在正文或评论附带的补丁、脚本或复现代码；等锁超时时排查仍在占锁的进程。

## 本地校验

提交或推送前运行仓库级机械守卫，以及对应的 Go 检查（完整清单见 [AGENTS.md](AGENTS.md) 的“本地必跑守卫检查”）：

```sh
node scripts/check-repo-guards.mjs
node --test "scripts/*.test.mjs"
node scripts/check-commit-messages.mjs origin/main..HEAD
```
