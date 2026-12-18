# 进程内事件总线（Eventbus）

本参考文档描述内核的进程内发布订阅事件总线 `kernel/internal/eventbus`（M2.3）。它描述当前已落地的实现：总线本身，以及调度器（M2.7c）发布的运行事件（见下文“Topic 清单”），以及 `duohelm daemon`（M2.8b）发布的插件状态变化事件，还有全局急停 `kernel/internal/halt`（M3.1）发布的 `kernel.halt` 事件；daemon 的订阅者是控制 API 的事件流适配器（M3.3，`kernel/cmd/duohelm/controlapi.go` 的 `eventAdapter`，每条 `WatchEvents` 流订阅一次空前缀）。

## 职责与边界

- **负责**：
  - 内核模块之间的进程内广播：`Publish` 把一条 `Event` 投递给所有 Topic 前缀匹配的订阅；
  - Topic 与订阅前缀的校验、按 `.` 边界的前缀匹配；
  - 每个订阅独立的有界缓冲、满缓冲丢弃与丢弃计数；
  - 事件时间戳 `TsNs` 经可注入时钟填写。
- **不负责**：
  - 持久化、回放、跨进程或跨机器投递（Issue #36 明确排除；需要可靠留痕的信息走审计与存储，不走事件）；
  - 事件内容的 schema：`Payload` 是 `any`，各发布者自己约定并写进自己的文档；
  - 各发布者 Topic 的 Payload 约定（由发布者自己记录，本文只登记 Topic 清单）。
- 它是**叶子包**：不依赖任何 `kernel/internal` 包，调用它的包（`scheduler`、daemon）单向依赖它。该依赖方向由 `archtest` 规则 R10 机械锁定（叶子包，不依赖任何 `kernel/internal` 包；`supervisor` 等运行时层与清单层也不得反向依赖它，R11），见 [本地存储](storage.md) 的“包依赖方向”一节。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约（Topic 语法、非法输入行为、丢弃与顺序语义、关闭语义、已知限制） | [`kernel/internal/eventbus/bus.go`](../../kernel/internal/eventbus/bus.go) 的包注释 |
| `Bus`、`Subscription`、`Event`、`Options` | [`kernel/internal/eventbus/bus.go`](../../kernel/internal/eventbus/bus.go) |
| Topic / 前缀校验与 `.` 边界匹配 | [`kernel/internal/eventbus/topic.go`](../../kernel/internal/eventbus/topic.go) |
| 可注入时钟 `Clock` 与 `SystemClock` | [`kernel/internal/eventbus/clock.go`](../../kernel/internal/eventbus/clock.go) |

## 主运行时路径

1. `New(Options{Clock})` 创建总线；`Clock` 为空用 `SystemClock`。
2. `Subscribe(prefix, buffer)` 校验前缀与缓冲区，创建容量为 `buffer` 的通道并登记订阅。
3. `Publish(ev)`：校验 Topic → 取总线锁 → 总线已关闭则返回 → 用 `Clock` 写入 `TsNs` → 依订阅顺序遍历，对前缀匹配者做**非阻塞发送**，缓冲区满则 `Dropped` 加一 → 释放锁。
4. 订阅者从 `Subscription.C()` 读取；不再需要时 `Subscription.Close()`。
5. 停机时 `Bus.Close()` 关闭所有订阅的通道。

## 状态转换

`Bus`：`open` →（`Close`）→ `closed`，不可逆，`Close` 幂等。`Subscription`：`open` →（`Subscription.Close` 或 `Bus.Close`）→ `closed`，不可逆，同样幂等。关闭只会使通道被关闭，通道内已缓冲的事件仍可读完。

## 重要约束

- **Topic 语法**：用 `.` 分隔的非空段；每段以小写 ASCII 字母开头，其后只含小写字母、数字与下划线（如 `scheduler.run.finished`、`plugin.state`）。
- **非法输入一律 panic（而不是返回错误）**：非法 Topic（`Publish`）、非法订阅前缀、小于 1 的缓冲区（`Subscribe`）。Topic 与前缀是代码常量，写错是编程错误；`Publish` 也没有返回值。校验先于“总线已关闭”的判断，所以关闭后用非法 Topic 发布同样 panic。空串是合法的订阅前缀，不是合法的 Topic。
- **前缀按 `.` 边界匹配**：`scheduler` 匹配 `scheduler` 与 `scheduler.run.finished`，**不**匹配 `schedulerx.a`；空前缀订阅全部。前缀本身须是合法 Topic（不能以 `.` 结尾）。
- **`Publish` 永不阻塞发布者**：整条路径只有非阻塞发送。订阅者缓冲区满时丢弃发给它的这一条（**丢新保旧**），累加该订阅的 `Dropped()`，其他订阅者不受影响。“至多一次”语义：订阅者可用 `Dropped()` 发现自己漏了事件，但无法取回。缓冲区大小由订阅方按自己的消费速度选择。
- **全序与保序**：所有 `Publish` 在总线内部被同一把互斥锁串行化，所有订阅者看到同一个全序，单个订阅者的事件保持发布顺序（丢弃只造成缺口，不重排）。
- **`TsNs` 总是由总线填写**（Unix 纳秒，经 `Clock`），调用方传入的值被覆盖；因为取时间发生在串行区内，投递顺序上的 `TsNs` 不会倒退（前提是时钟本身单调）。`Clock.Now` 在持有总线锁时被调用，因此必须不阻塞、不得回调同一个总线。本包的非测试代码里只有 `clock.go` 这个文件可以直接读取系统时间（`systemClock` 定义在其中），`guard_test.go` 对其余非测试文件机械检查（口径是文件级豁免，不是只放行某个函数；同一文件以多个别名导入 `time` 也会被识别，点导入直接判违规）。
- **`Payload` 约定为发布后不再被任何一方修改**；总线不做深拷贝，所有订阅者共享同一个引用。
- **关闭后的行为**：`Subscription.Close` 之后不再投递，也不再累加 `Dropped`；`Bus.Close` 之后 `Publish` 是空操作，`Subscribe` 返回通道已关闭的订阅（不是永远等不到事件的通道）；`Dropped()` 在关闭后仍可读。
- **并发**：`Publish`、`Subscribe`、两种 `Close` 可由多个 goroutine 同时调用。发送与关闭通道都在总线锁下，不会向已关闭的通道发送。
- **订阅者不得因总线而泄漏**：持有订阅的模块必须在停机时 `Close` 它（或由 `Bus.Close` 统一关闭）；总线不为订阅者启动任何 goroutine。

## Topic 清单

| Topic | 发布者 | Payload | 说明 |
| --- | --- | --- | --- |
| `scheduler.run.started` / `scheduler.run.finished` / `scheduler.run.skipped` / `scheduler.run.missed` | `scheduler.Engine`（M2.7c） | `scheduler.RunEvent`（按值） | 运行记录每次状态变化、在 `sched_run` 提交之后发布；字段与时机见 [scheduler.md](scheduler.md) 的“事件”一节 |
| `plugin.state` | `duohelm daemon`（M2.8b，`kernel/cmd/duohelm/pluginstate.go`） | `main.PluginStateEvent`（按值：`PluginID`、`PluginDir`、`From`、`To`、`Reason`） | 某个插件的 Supervisor 发生一次状态变化，在对应的 `plugin.state` 审计提交之后发布；`PluginID` 在清单读不出时为空串，`PluginDir` 是插件目录名。事件不保证送达（见上文丢弃语义），需要可靠记录请读审计 |
| `kernel.halt` | `halt.Controller`（M3.1，`kernel/internal/halt`） | `halt.State`（按值：`Halted`、`SinceNs`、`Reason`、`ByClient`） | 全局急停或解除成功后、在对应审计与 `halt_state` 的事务提交之后发布（急停与解除共用，由 `Halted` 区分）；已处于目标状态的幂等调用不发布。已由 `duohelm daemon` 装配（M3.3），并经控制 API 的 `WatchEvents` 转发给客户端。契约见 [halt.md](halt.md) |
| `gateway.state` | `gatewayclient.Manager`（Issue #85 G3a-2，`kernel/internal/gatewayclient`） | `gatewayclient.StateEvent`（按值：`GatewayID`、`State`、`Previous`、`Reason`） | 某个已配对网关的连接状态（`locked` / `offline` / `reconciling` / `online`）每次变化后在同一临界区内发布，顺序与状态变化一致；状态未变不发布。daemon 已装配该 Manager（Issue #85 G3b-1），`eventAdapter` 把它转成控制 API 的 `Event.gateway_state_changed`；同一个 Manager 也订阅 `kernel.halt`（经 daemon 的 `haltForwarder`）以向网关同步急停。契约见 [本地存储](storage.md) “常驻心跳、Fail-Closed 与重连对账” |
| `secrets.lock_state` | `duohelm daemon`（Issue #86 R2c，`kernel/cmd/duohelm/secretslock.go`，在 `secrets.LockedStore` 的 `OnStateChange` 回调里发布） | `secrets.LockStateEvent`（按值：`Locked`） | 仅在以 `--secrets-deferred-unlock` 启动时存在：密钥库解锁成功（`Locked=false`）或从解锁态锁回（`Locked=true`）后发布，顺序与锁态变化一致；失败的解锁、重复锁回、`Close` 不发布。daemon 内部订阅它以通知 `gatewayclient.Manager.Unlock`；尚未经控制 API 转发给客户端。同一变化另写一条 `secrets.lock_state` 审计。契约见 [密钥库](secrets.md) |

## 失败与兼容行为

- `plugin.state` 事件的 Payload 类型 `PluginStateEvent` 目前定义在 `package main`（`kernel/cmd/duohelm`），其他包无法导入它做类型断言；该类型留在 `package main`，因为目前唯一的订阅者也在 `kernel/cmd/duohelm`：控制 API 的事件流（M3.2d）经 `api.EventSource` 小接口订阅、并在 `api` 里定义了自己的值类型（`api.PluginStateEvent` 等），daemon（M3.3）的 `eventAdapter` 为每条 `WatchEvents` 流调用一次 `Subscribe("", 256)`，在转发协程里把总线 Payload 转成这些类型，`Close` 取消订阅并等转发协程退出（见 [控制 API](control-api.md)）。若将来有 `package main` 之外的订阅者需要对该类型做类型断言，须把它移到共享包里。
- 没有可返回的错误：失败模式只有“编程错误 panic”与“缓冲区满丢弃”。
- 不持久化：进程退出后事件全部消失；晚于事件发布才订阅的订阅者看不到该事件。
- 投递代价与订阅数成正比（锁下线性扫描）；M2 的订阅者数量很少，不做索引优化，订阅者数量级显著增长时再评估。
- 仅 Linux / macOS 在 CI 上运行 `-race`；Windows 暂不运行（见仓库验证约定）。

## 验证命令

```sh
go test ./kernel/internal/eventbus/ -count=1
CGO_ENABLED=1 go test -race ./kernel/internal/eventbus/   # Linux / macOS
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
task lint
task test
```

测试全部离线、在 `internal/testsandbox` 沙箱内运行，不靠 `sleep`，覆盖：前缀边界（`scheduler` 不匹配 `schedulerx.a`、空前缀、更长前缀不匹配更短 Topic）、非法 Topic / 前缀 / 缓冲区的 panic（含关闭后）、假时钟填写并覆盖 `TsNs`、永不读取的订阅者不阻塞 `Publish` 且不影响其他订阅者（发布在后台协程里完成，卡死只由宽松的失败兜底超时报告）、丢弃计数与“丢新保旧”及读空后恢复、多发布者并发下各发布者保序且所有订阅者看到同一全序与单调 `TsNs`、两种 `Close` 的幂等与关闭后行为、多 goroutine 同时 `Publish` / `Subscribe` / `Close` / `Bus.Close`，以及禁止本包非测试代码（`clock.go` 除外）直接使用系统时间的静态守卫及其别名 / 多别名 / 点导入夹具用例。
