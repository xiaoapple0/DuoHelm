# 全局急停（Halt）

本参考文档描述内核的全局急停 `kernel/internal/halt`（M3.1）：一个持久化的内核级单一开关，处于急停时调度引擎拒绝放行任务触发。它描述当前已落地的实现：`Controller`（`Open` / `State` / `Halt` / `Resume` / `Allow`）、迁移 `0040_halt.sql`、`kernel.halt` / `kernel.resume` 审计与 `kernel.halt` 事件。

> **已由 `duohelm daemon` 装配（M3.3）**：daemon 在启动时调用 `halt.Open`（读不出或行不合法即拒绝启动，Fail-Closed），并把同一个 `Controller` 设为 `scheduler.Options.Gate`；控制 API 的 `GetHalt`（M3.2b，经 `api.HaltReader` 小接口读取）与 `Halt` / `Resume`（M3.2c，经 `api.HaltController` 小接口转发，`actor` 固定为 `user`、`client` 取自请求头）由 `kernel/cmd/duohelm/controlapi.go` 的 `haltAdapter` 接到它上面。因此急停后调度器的触发会被拦截（记为跳过，原因 `halted`），并经事件总线发布 `kernel.halt`，由 `WatchEvents` 转发；装配细节见 [控制 API](control-api.md) 的“daemon 中的装配（M3.3）”。CLI 的 `halt` / `resume`（M3.4c）与 TUI 的 `H` / `R`（M3.5b）已接入，见 [CLI 与 TUI](cli-tui.md)。

## 职责与边界

- **负责**：
  - 内核级急停开关的持久化（表 `halt_state`，至多一行）与内存缓存；
  - `Halt` / `Resume`：在**同一个**写事务里更新 `halt_state` 并写明文审计，提交后更新内存并发布事件；幂等；
  - 实现 `scheduler.Gate`：`Allow` 只读内存快照，急停时返回 `(false, "halted")`；
  - `Open` 对非法行 Fail-Closed。
- **不负责**：
  - 停用或暂停插件：平台阶段插件没有交易能力，急停**只拦截调度器触发**；将来订单与网关接入后，它们同样以本开关为准；
  - “解除需要人工确认”：由客户端负责（CLI 交互确认 / `--yes`，TUI 二次确认），本包不做交互；
  - 错过触发的补偿：解除后下一次到点的触发恢复正常，急停期间错过的触发按各任务自己的 misfire 策略处理（`halt` 不做补偿）；
  - CLI、TUI 的急停操作（`duohelm halt` / `resume` 已在 M3.4c 实现，见 [CLI 与 TUI](cli-tui.md)；TUI 的 `H` / `R` 已在 M3.5b 实现；`duohelm status` 已在 M3.4a 显示急停状态）；控制 API 的适配器在 daemon（`kernel/cmd/duohelm/controlapi.go`，M3.3）。
- **依赖方向**：只依赖 [`store`](../../kernel/internal/store/tx.go)（`WithWriteTx`）、[`audit`](../../kernel/internal/audit/audit.go)（`AppendTx`）、[`eventbus`](../../kernel/internal/eventbus/bus.go) 与 [`scheduler`](../../kernel/internal/scheduler/engine.go)（仅为 `Gate` 与 `Task` 类型）；**不依赖 `config`**、`supervisor`、`proctree`、`pluginipc`、`secrets`、`api`，由 `archtest` 规则 **R18** 机械锁定（只检查 `halt` 自己的直接 import，含测试文件；黑名单不含将来新增的包与 `manifest`——`scheduler` 本身依赖 `manifest`——这两类直接依赖由评审把关）。反过来，除 `kernel/cmd/duohelm` 与 `halt` 自身外，任何包（含测试文件）不得导入 `halt`，由 **R17** 锁定：`scheduler` 的测试用假 `Gate`，不需要导入它；`api` 经自己定义的小接口与它解耦，由 daemon 的 `haltAdapter` 接入。

### 为什么不经 `config`

`config.Set` 写的 `config.change` 审计只有新旧值的哈希，审计链里看不出某次变更是急停还是解除，也查不到发起的客户端与原因；而配置表里只保留最新值，后续操作会覆盖掉之前的客户端与原因。急停是需要事后追查的安全操作，必须在审计链里留下**明文**记录，因此用专用表与专用审计 action。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约（语义、事务与审计、Fail-Closed、并发、已知限制） | [`kernel/internal/halt/doc.go`](../../kernel/internal/halt/doc.go) 的包注释 |
| `Controller`、`State`、`Open` / `Halt` / `Resume` / `Allow`、行校验、`Topic*` / `Action*` 常量 | [`kernel/internal/halt/halt.go`](../../kernel/internal/halt/halt.go) |
| 可注入时钟 `Clock` 与 `SystemClock` | [`kernel/internal/halt/clock.go`](../../kernel/internal/halt/clock.go) |
| 表结构 | [`kernel/internal/store/migrations/0040_halt.sql`](../../kernel/internal/store/migrations/0040_halt.sql) |
| 守卫（非测试代码不得直接读系统时间） | [`kernel/internal/halt/guard_test.go`](../../kernel/internal/halt/guard_test.go) |

## 表结构（迁移 `0040_halt.sql`）

```sql
CREATE TABLE halt_state (
  id         INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
  halted     INTEGER NOT NULL CHECK (halted IN (0, 1)),   -- 1 = 急停中
  since_ns   INTEGER NOT NULL,                             -- 最近一次状态变化的 UTC 纳秒时间戳
  reason     TEXT    NOT NULL DEFAULT '',                  -- 最近一次变化的原因（可空串）
  by_client  TEXT    NOT NULL                              -- 发起方客户端类型（cli / tui / kernel ...）
);
```

- 表里**至多一行**（`id` 只能是 1）；**没有这一行视为从未急停**（`State` 零值）。
- 该行始终记录**最近一次状态变化**：急停时是急停的时刻 / 原因 / 客户端；解除后行被更新为解除的时刻 / 原因 / 客户端（`halted = 0`）。更早的历史在审计链里（见下），不在这张表里。
- 编号 `0040` 登记在 [migrations/README.md](../../kernel/internal/store/migrations/README.md)；迁移只增不改。

## 主运行时路径

1. `Open(ctx, st, log, bus, clock)`：读 `halt_state` 并**严格校验**（见“失败语义”），缓存为内存快照；`bus` 可为 nil（不发布事件），`clock` 为 nil 用 `SystemClock`。
2. `State()` / `Allow()`：只读内存快照（原子指针），不做 I/O、不等待写事务，并发安全。`Allow` 未急停返回 `(true, "")`，急停返回 `(false, "halted")`，scheduler 把本次触发记为 `skipped`，原因 `gate_denied: halted`，不调用 handler。
3. `Halt(ctx, actor, client, reason)` / `Resume(...)`：
   1. 校验 `client`（必填，≤ 64 字节）与 `reason`（可空，≤ 256 字节）：合法 UTF-8 且不含控制字符，否则 `ErrInvalid`，不读不写；
   2. 取互斥锁（`Halt` / `Resume` 之间串行化）；已处于目标状态则**直接返回当前状态**，不写库、不写审计、不发事件；
   3. 用注入时钟取 `since_ns`，对新状态做与 `Open` **同一套**校验（保证写进去的状态下次一定能 `Open`）；
   4. 在**一个** `store.WithWriteTx` 里 upsert `halt_state` 并 `audit.AppendTx` 写审计；任一步失败整个事务回滚；
   5. 提交成功后更新内存快照并发布 `kernel.halt` 事件；事务失败时内存状态、库与事件都不变，返回错误。

## 审计与事件

| 项 | 内容 |
| --- | --- |
| 审计 action | `kernel.halt`（进入急停）、`kernel.resume`（解除） |
| 审计 actor | 由调用方传入；客户端发起的操作为 `user`（audit 校验其格式） |
| 审计 payload | `{"client": <客户端类型>, "reason": <原因，可为空串>}`（明文；键名不命中 audit 的脱敏子串）。调用方可经 `halt.WithAuditExtra(ctx, extra)` 附加字段（如远程管理的 `device_id`、`role`、`remote_addr`）并入 payload；与 `client`、`reason` 同名的附加键被丢弃，幂等空操作不写审计所以附加字段不生效；附加值须是可 JSON 序列化的标量，不得含口令、Token 等敏感值；无附加字段时 payload 与此前逐字节一致 |
| 同事务保证 | 急停 / 解除与它的审计**在同一事务里提交**，不会出现有状态变化没有审计（或有审计状态没变） |
| 事件 Topic | `kernel.halt`（急停与解除都用它，由 `State.Halted` 区分），Payload 是 `halt.State`（**按值**） |
| 事件时机 | 在事务**提交之后**发布；不保证送达（总线满缓冲丢弃），需要可靠状态请读 `State()` 或审计 |

## 失败语义（Fail-Closed）

- `Open` 读到的行不合法一律返回满足 `errors.Is(err, ErrCorruptState)` 的错误，**调用方必须拒绝启动（daemon 自 M3.3 起即如此）**，而不是当作“未急停”：`id` 不是 1、`halted` 不是 0 / 1、`since_ns` 不为正、`by_client` 为空 / 超长 / 含控制字符 / 非法 UTF-8、`reason` 超长 / 含控制字符 / 非法 UTF-8、列的动态类型不符（SQLite 弱类型：`INTEGER` 列里存了文本、`TEXT` 列里存了 blob）、行数超过 1。
- 读取 `halt_state` 本身失败（表不存在、查询出错）同样返回错误：**读取失败意味着未知，不等于未急停**。
- `since_ns` 必须为正：时钟给出 ≤ 0 或超出纳秒可表示范围的时间时，`Halt` / `Resume` 拒绝写入，而不是写出下次无法 `Open` 的行。
- 已知限制：幂等空操作不写审计，所以不校验 `actor`（非法 `actor` 只在真正写入时被 audit 拒绝并整体回滚）；内存状态假定本进程是该数据目录的唯一写入者（store 的数据目录单实例锁保证）。

## 验证命令

```sh
go test ./kernel/internal/halt/...
```

测试覆盖：未急停放行 / 急停拦截且原因为 `halted` / 解除后放行；重启（重新 `Open` 同一数据库）后状态保持（急停与解除两种）；急停 / 解除各写一条审计且 actor 与 payload 逐字节正确；**同事务**（在 `audit_log` 上建 `BEFORE INSERT` 触发器注入真实失败，`Halt` 与 `Resume` 失败后内存、`halt_state`、审计与事件都不变，移除触发器后同样操作成功且链无空洞）与非法 `actor` 回滚；幂等（重复 `Halt`、未急停时 `Resume`、重复 `Resume` 都不写库 / 审计 / 事件，返回值不变）；事件 Topic 与按值 Payload；`bus` 与时钟为 nil；非法 `client` / `reason`（空、超长、非法 UTF-8、控制字符）与恰好上限；时钟给出非法时间时拒绝写入；`Open` 对 13 种非法行（含绕过 `CHECK` 的 `halted = 2`、文本 / blob 类型、`id = 2`）返回 `ErrCorruptState`、合法行被接受、读取失败是错误；迁移 `0040_halt` 的登记与 `CHECK`；并发 `Halt` / `Resume` / `State` / `Allow` 后审计严格交替且与内存、重启后状态一致，审计全链 `Verify` 通过；静态守卫（非测试代码不得直接读取系统时间，含别名与点导入的对抗性用例）。并发测试须在 Linux / macOS 上另跑 `CGO_ENABLED=1 go test -race ./kernel/internal/halt/...`（Windows 无 cgo 工具链）。
