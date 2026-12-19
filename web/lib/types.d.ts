// duohelm.kernel.v1.KernelService 的 JSON 类型，供 JSDoc 引用：
//   /** @type {import("./types").GetStatusResponse} */
// 本文件只做类型声明，不进入嵌入清单（web/embed.go 显式列出运行文件）。
//
// 线格式取自 connect-go 的 JSON 编码（protojson 默认选项），以 proto/duohelm/kernel/v1/kernel.proto 为准：
//   - 字段名 lowerCamelCase（snake_case 的 started_at_ns → startedAtNs）；
//   - int64 是十进制字符串（Int64），不是 number，不得直接做数值比较；
//   - 枚举是名字字符串；零值字段（0、false、空串、空数组）通常被省略，所以读取时按“缺省即零值”处理；
//   - proto3 optional 字段未设置表示“没有这个值”，绝不是 0。

/** int64 的 JSON 表示：十进制字符串（Unix 纳秒、序号等）。 */
export type Int64 = string;

/** Connect 错误码（小写）。 */
export type ConnectCode =
  | "canceled" | "unknown" | "invalid_argument" | "deadline_exceeded" | "not_found"
  | "already_exists" | "permission_denied" | "resource_exhausted" | "failed_precondition"
  | "aborted" | "out_of_range" | "unimplemented" | "internal" | "unavailable"
  | "data_loss" | "unauthenticated";

export type PluginState =
  | "PLUGIN_STATE_UNSPECIFIED" | "PLUGIN_STATE_OFF" | "PLUGIN_STATE_STARTING" | "PLUGIN_STATE_ACTIVE"
  | "PLUGIN_STATE_PAUSED" | "PLUGIN_STATE_FAILED" | "PLUGIN_STATE_INCOMPATIBLE";

export interface HaltState {
  halted?: boolean;
  sinceNs?: Int64;
  reason?: string;
  byClient?: string;
}

export interface PluginCounts {
  off?: number;
  starting?: number;
  active?: number;
  paused?: number;
  failed?: number;
  incompatible?: number;
}

export interface PluginInfo {
  name?: string;
  pluginId?: string;
  state?: PluginState;
  reason?: string;
  autoPaused?: boolean;
  consecutiveFailures?: number;
  launches?: number;
  inBackoff?: boolean;
  disabled?: boolean;
}

export interface TaskInfo {
  id?: string;
  handler?: string;
  enabled?: boolean;
  triggerSummary?: string;
  /** 没有可预期的下一次触发时不存在。 */
  nextRunNs?: Int64;
}

export interface TaskRun {
  runId?: string;
  scheduledForNs?: Int64;
  /** skipped、missed 没有开始时刻，此时不存在。 */
  startedAtNs?: Int64;
  /** 仍在运行时不存在。 */
  finishedAtNs?: Int64;
  /** running、succeeded、failed、skipped、missed 之一；遇到其他取值应原样展示。 */
  status?: string;
  reason?: string;
}

export interface AuditRecord {
  seq?: Int64;
  tsNs?: Int64;
  actor?: string;
  action?: string;
  /** 已脱敏的规范化 JSON 文本。 */
  payloadJson?: string;
  hashHex?: string;
}

// ---- 请求与响应 ----

export type GetStatusRequest = Record<string, never>;
export interface GetStatusResponse {
  kernelVersion?: string;
  apiVersion?: number;
  startedAtNs?: Int64;
  halt?: HaltState;
  plugins?: PluginCounts;
  taskCount?: number;
}

export type ListPluginsRequest = Record<string, never>;
export interface ListPluginsResponse { plugins?: PluginInfo[] }

export interface PluginRequest { name: string }
export type StartPluginRequest = PluginRequest;
export type StopPluginRequest = PluginRequest;
export type PausePluginRequest = PluginRequest;
export interface PluginResponse { plugin?: PluginInfo }
export type StartPluginResponse = PluginResponse;
export type StopPluginResponse = PluginResponse;
export type PausePluginResponse = PluginResponse;

export type ListTasksRequest = Record<string, never>;
export interface ListTasksResponse { tasks?: TaskInfo[] }

export interface ListTaskRunsRequest {
  taskId: string;
  /** 0 表示默认 50；有效范围 1–500。 */
  limit?: number;
}
export interface ListTaskRunsResponse { runs?: TaskRun[] }

export interface ListAuditRequest {
  /** 仅 descending 为 false 时有效；int64 请求字段可传数字或十进制字符串。 */
  afterSeq?: Int64 | number;
  /** 0 表示默认 100；有效范围 1–1000。 */
  limit?: number;
  descending?: boolean;
}
export interface ListAuditResponse { records?: AuditRecord[] }

export type VerifyAuditRequest = Record<string, never>;
export interface VerifyAuditResponse {
  valid?: boolean;
  recordCount?: Int64;
  tailSeq?: Int64;
  tailHashHex?: string;
  failedSeq?: Int64;
  reason?: string;
}

export type GetHaltRequest = Record<string, never>;
export interface GetHaltResponse { halt?: HaltState }

/** reason 最长 256 字节。 */
export interface HaltRequest { reason?: string }
export interface HaltResponse { halt?: HaltState }
/** reason 最长 256 字节。 */
export interface ResumeRequest { reason?: string }
export interface ResumeResponse { halt?: HaltState }

// ---- 事件流 ----

export interface PluginStateChanged {
  name?: string;
  pluginId?: string;
  from?: PluginState;
  to?: PluginState;
  reason?: string;
}

export interface TaskRunEvent {
  taskId?: string;
  runId?: string;
  status?: string;
  reason?: string;
  scheduledForNs?: Int64;
}

export interface HaltChanged { halt?: HaltState }
export interface EventsDropped { dropped?: Int64 }

export interface WatchEventsRequest { topicPrefixes?: string[] }

/** 流里的一条事件；oneof payload 至多出现一个字段。 */
export interface KernelEvent {
  seq?: Int64;
  tsNs?: Int64;
  topic?: string;
  pluginStateChanged?: PluginStateChanged;
  taskRun?: TaskRunEvent;
  haltChanged?: HaltChanged;
  eventsDropped?: EventsDropped;
  heartbeat?: Record<string, never>;
}
export interface WatchEventsResponse { event?: KernelEvent }

// ---- connect.js 的公开类型 ----

/** watchEvents 交给 onEvent 的事件：只含已知类型（pluginStateChanged / taskRun / haltChanged）。 */
export type WatchedEvent = KernelEvent;

export interface ResyncInfo {
  /** reconnected：重连后流已建立；eventsDropped：服务端告知订阅过慢丢了事件。 */
  reason: "reconnected" | "eventsDropped";
  /** 仅 eventsDropped：丢弃的事件条数。 */
  dropped?: number;
}

export type WatchStatus = "connecting" | "connected" | "reconnecting" | "failed" | "stopped";

export interface Clock {
  setTimeout(fn: () => void, ms: number): unknown;
  clearTimeout(handle: unknown): void;
}

/** 方法名到 [请求, 响应] 类型的映射，供 callUnary 的 JSDoc 使用。 */
export interface UnaryMethods {
  GetStatus: [GetStatusRequest, GetStatusResponse];
  ListPlugins: [ListPluginsRequest, ListPluginsResponse];
  StartPlugin: [StartPluginRequest, StartPluginResponse];
  StopPlugin: [StopPluginRequest, StopPluginResponse];
  PausePlugin: [PausePluginRequest, PausePluginResponse];
  ListTasks: [ListTasksRequest, ListTasksResponse];
  ListTaskRuns: [ListTaskRunsRequest, ListTaskRunsResponse];
  ListAudit: [ListAuditRequest, ListAuditResponse];
  VerifyAudit: [VerifyAuditRequest, VerifyAuditResponse];
  GetHalt: [GetHaltRequest, GetHaltResponse];
  Halt: [HaltRequest, HaltResponse];
  Resume: [ResumeRequest, ResumeResponse];
}

// ---------- 远程模式（kernel/internal/remote，Issue #86）：/api/duohelm.remote.v1/<方法> ----------
// 这些接口只存在于远程 HTTPS 端口；本机回环 / 桌面外壳的 /api 没有它们（GetSession 返回 404，前端据此判定为本机模式）。

export type RemoteRole = "readonly" | "ops" | "admin";

export interface RemoteDevice {
  deviceId: string;
  name: string;
  role: RemoteRole;
  createdAtNs: Int64;
  lastSeenNs: Int64;
  /** 是否是当前浏览器所用的设备。 */
  current: boolean;
}

/** GetSession 响应。devices：readonly / ops 只有本设备一项，admin 是全部未吊销设备。 */
export interface RemoteSession {
  device: RemoteDevice;
  devices: RemoteDevice[];
  listenNonLoopback: boolean;
  riskNotice?: string;
  secrets: { supported: boolean; locked: boolean; backend?: string };
  passkey: { available: boolean; rpId?: string; registered: number; reason?: string; hint?: string };
}
