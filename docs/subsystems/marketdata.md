# 行情契约与基础类型（Market Data）

本参考文档描述内核与行情插件之间的两份契约（实时、历史）和内核的行情基础包 `kernel/internal/marketdata`。

> **现状**：目前只有契约、基础类型和内核契约表登记。**没有任何行情插件实现**，内核里也**没有运行时调用方**：内核不提供按契约取得插件连接的方法，没有代码调用这两个服务或导入 `marketdata` 包。声明了行情契约的插件可以通过兼容判定并启动，但在调用通道落地前不会被使用。

## 职责与边界

- **负责**：
  - 统一实时行情与历史行情插件的接口、单位、时间标记与错误码约定；
  - 统一证券代码（只收沪深股票与 ETF）的唯一解析入口；
  - 快照、K 线、复权因子的内核类型与单条数据校验；
  - 在内核契约表登记两份契约（均为 1.0.0）。
- **不负责**（均未实现）：
  - 行情插件、按契约取得插件连接或调用插件；
  - proto 消息与 Go 类型之间的转换（由以后实际调用契约的代码负责，转换后必须调用 `Validate()`）；
  - “快照是否仍算实时价”的判断、发送缓冲、缺口补齐（只在契约里定了规则）；
  - 存储、K 线合成、交易时段计算、交易日历与调度。
- **网关不装行情插件**：网关有自己的契约表（[`gateway/internal/host/host.go`](../../gateway/internal/host/host.go)），只登记能转发的契约，行情契约不在其中，网关继续拒绝它们。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 实时契约：字段、单位、快照不能丢、积压超限、缺口补齐、生效与实时价、发送顺序、错误码 | [`realtime.proto`](../../proto/duohelm/marketdata/realtime/v1/realtime.proto) 的注释 |
| 历史契约：四个查询、请求次数、复权因子语义 | [`history.proto`](../../proto/duohelm/marketdata/history/v1/history.proto) 的注释 |
| 契约名常量与内核契约表 | [`kernel/internal/manifest/contracts.go`](../../kernel/internal/manifest/contracts.go)（`RealtimeMarketDataContract`、`HistoryMarketDataContract`、`KernelContracts`） |
| 证券代码、号段表与两种错误 | [`kernel/internal/marketdata/symbol.go`](../../kernel/internal/marketdata/symbol.go) |
| `Price`、`Interval`、`Snapshot`、`Bar`、`AdjustFactor` 与校验 | [`kernel/internal/marketdata/types.go`](../../kernel/internal/marketdata/types.go) |
| 生成代码 | `gen/go/duohelm/marketdata/`、`gen/python/duohelm/marketdata/`（只经 `task generate` 更新） |

两份契约各自定义消息，不共享公共 proto 包，可以各自升级版本；内核用 `marketdata` 的类型统一两边。

## 主运行时路径

当前已落地的运行时路径只有插件启动时的契约协商：

1. `manifest.CheckCompatibility` 用 `KernelContracts()` 比对插件清单声明的契约；
2. 握手请求把内核契约表（含两份行情契约）发给插件，握手校验见 [插件进程托管引擎](plugin-supervisor.md)。

行情数据本身的调用路径尚未实现。

## 状态转换

实时订阅里，**连接状态**和**代码是否生效**是两件事：

- 连接状态（连接中 / 已连接 / 已中断）只描述连接本身。“已连接”只表示可以发订阅请求，不代表订阅完成。
- 代码是否生效看它是否在某个已连接连接的 `live_symbols` 里；分配到连接（`assigned_symbols`）不算生效。
- 代码离开 `live_symbols` 后，之前的快照立即不再算实时价；重新生效后要收到新快照才恢复。
- 订阅已发出、尚未生效时从当前连接收到的行情先暂存，生效状态发出后再发；始终没有生效的，按缺口处理。

各状态的约定、生效判据与状态和快照的先后顺序以 [`realtime.proto`](../../proto/duohelm/marketdata/realtime/v1/realtime.proto) 的注释为准。

## 重要约束

- 证券代码只接受 `600000.SH` 形式，不自动纠正；品种由交易所与代码前三位共同决定，不在号段表里一律拒绝。号段表尚未与交易所公布的代码段文件核对。
- 价格是 0.0001 元的整数（未复权），成交量单位是股 / 份。
- 分钟 K 线用开始时刻标记；快照属于哪一分钟以来源时刻为准，没有时用收到时刻（Go 侧 `Snapshot.Time()`）。
- 分钟线开始时刻必须是 +08:00 的整分钟，UTC 时刻会被拒绝。
- `marketdata` 的非测试代码只依赖标准库与 `scheduler/civil`（目前没有 `archtest` 规则锁定这一点，由评审把关）。
- 两份契约只追加字段，不改号、不删字段（`task buf:breaking`）。
- 盘后固定价格交易是否计入日线量与快照累计量、订阅答复方式、成交量单位与复权因子精度等来源行为尚未核实，由各插件用真实返回核对。

## 失败与兼容行为

- `ParseSymbol` / `NewSymbol`：写法不对返回 `ErrInvalidSymbol`；格式正确但不支持（含北交所、B 股、指数、LOF、REITs）返回 `ErrUnsupportedSecurity`。
- `Validate()` 只报错、不修正数据。
- **快照不能丢**：插件不得抽样、合并或丢弃；等待发送的消息积压超限时以 `DATA_LOSS` 结束整条流。调用方重新订阅并补齐缺口，规则见 [`realtime.proto`](../../proto/duohelm/marketdata/realtime/v1/realtime.proto)。
- 订阅流上一次不合法或超容量的更新会结束整条流，全部订阅失效。
- 插件要求 `^1.1` 时被内核判为不兼容。

上述发送、积压与订阅行为目前只是契约约定，没有实现也没有行为测试。

## 验证命令

```sh
go test ./kernel/internal/marketdata/ ./kernel/internal/manifest/ ./kernel/internal/supervisor/
uv run --frozen --directory sdk/python pytest -q tests/test_smoke.py
task buf:lint
task buf:breaking
task generate:check
```
