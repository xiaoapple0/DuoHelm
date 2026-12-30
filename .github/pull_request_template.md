<!-- PR 标题格式：`<area>: <中文行为描述>`，例如 `docs: README 说明当前交付内容`。area 为小写英文，冒号为半角；CI 会检查标题。 -->

## 变更目标与语义说明（Goal & Semantic Changes）

<!-- 描述本次 PR 解决什么问题，受影响子系统的触发条件以及 Before / After 可观察行为；纯重构请明确声明保持既有契约不变。 -->

- **目标**：
- **受影响子系统**：（链接到 `docs/subsystems/` 对应文档，或注明“无既有子系统受影响”）
- **Before / After 行为**：
- **接口 / 状态 / 兼容 / 失败行为变化**：

## 同类点与下游影响排查（Siblings & Downstream）

<!-- 修复是否已全仓排查所有同类分支、调用方、错误文案或下游依赖？ -->

- 已排查位置：

## 手破复现证明（Red-before-Green / Break it by hand）

<!-- 必填：说明回退修复或手动破坏守卫目标后，哪个测试以何种真实 FAIL 报错（编译报错或 skip 不算），以及恢复后转绿。纯文档无逻辑改动请注明不适用并说明原因。 -->

- **破坏方式**：
- **失败测试与真实输出（Red）**：
- **恢复后结果（Green）**：

## 验证记录与未覆盖披露（Verification & Not Run）

<!-- 列出实跑的精确命令、基准 SHA/运行环境与最终结果；任何未运行的项必须显式列出，不可省略。 -->

- **已运行检查**：
  - [ ] `node scripts/check-repo-guards.mjs`
  - [ ] `node scripts/check-commit-messages.mjs origin/main..HEAD`
  - [ ] `task fmt:check`、`task vet`、`task lint`
  - [ ] `task test:affected`（写明选中的范围；全量由 PR CI 运行）
  - [ ] 其他命令：
- **未运行 / 未实测项（Not run / Not tried）**：

## 规范与安全自检（Checklist）

- [ ] 本 PR 仅包含单一目标，已核对 `git show --stat HEAD` 无多余/陈旧文件
- [ ] 已阅读 `AGENTS.md`、`LESSONS.md` 与 `docs/code-standards.md`
- [ ] 若改动了子系统契约，已在同一 PR 同步更新 `docs/subsystems/` 对应文档
- [ ] 提交的 Commit Body 已包含完整的验证审计账本
- [ ] 外部/社区 PR 已确认未触发 `docs/contributors.md` 中的“先查害、再执行”熔断项（若涉及 `.github/`、依赖或权限变更，已明确说明供 Maintainer 人工审查）
