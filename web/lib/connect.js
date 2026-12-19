// 零依赖、零构建的 Connect JSON 客户端：一元调用 callUnary 与服务端流 watchEvents。
//
// 前端只请求同源相对路径 /api/...，由外壳的 Go 侧反向代理到内核并注入 Token；本模块不接触任何凭证，
// 也不使用任何 Wails 绑定。线协议以 proto/duohelm/kernel/v1/kernel.proto 与 connect-go 的 JSON 编码为准：
// 字段名为 lowerCamelCase、int64 为十进制字符串、枚举为名字字符串（见 types.d.ts）。
//
// 时间可注入：clock = { setTimeout(fn, ms), clearTimeout(handle) }，退避与 90 秒看门狗都经它，
// 测试不靠真实 sleep。

export const SERVICE = "duohelm.kernel.v1.KernelService";
export const API_BASE = "/api";
/** 单帧负载上限（含）。超过即判协议错误，不分配内存。 */
export const MAX_FRAME_BYTES = 4 * 1024 * 1024;
/** 事件流看门狗：这么久没有收到任何消息（含服务端每 30 秒一条的 Heartbeat）就主动断开重连。 */
export const WATCHDOG_MS = 90_000;
export const BACKOFF_MIN_MS = 1000;
export const BACKOFF_MAX_MS = 30_000;

const FLAG_COMPRESSED = 0x01;
const FLAG_END_STREAM = 0x02;
const MAX_MESSAGE_CHARS = 2048;

/** 重试也无法改善的错误码：事件流遇到它们时停止并报告，不再重连。 */
const NON_RETRYABLE = new Set(["invalid_argument", "unimplemented", "permission_denied"]);
/** 事件里客户端认识的 payload 字段；其他（含将来新增的类型）一律忽略。 */
const KNOWN_PAYLOADS = ["pluginStateChanged", "taskRun", "haltChanged"];

export const defaultClock = {
  setTimeout: (fn, ms) => globalThis.setTimeout(fn, ms),
  clearTimeout: (h) => globalThis.clearTimeout(h),
};

/** Connect 错误。message 是服务端给出的错误文案（可直接展示），code 是 Connect 小写错误码。 */
export class ConnectError extends Error {
  constructor(code, message, { details, httpStatus, cause } = {}) {
    super(truncate(message) || code, cause === undefined ? undefined : { cause });
    this.name = "ConnectError";
    this.code = code;
    if (details !== undefined) this.details = details;
    if (httpStatus !== undefined) this.httpStatus = httpStatus;
  }
}

function truncate(s) {
  const text = typeof s === "string" ? s : "";
  return text.length > MAX_MESSAGE_CHARS ? `${text.slice(0, MAX_MESSAGE_CHARS)}…` : text;
}

function validCode(code) {
  return typeof code === "string" && /^[a-z_]{1,32}$/.test(code) ? code : "unknown";
}

// Connect 规范里 HTTP 状态到错误码的映射；响应体不是 Connect 错误 JSON 时用它。
function codeFromHttpStatus(status) {
  switch (status) {
    case 400: return "invalid_argument";
    case 401: return "unauthenticated";
    case 403: return "permission_denied";
    case 404: return "unimplemented";
    case 429:
    case 502:
    case 503:
    case 504: return "unavailable";
    default: return "unknown";
  }
}

async function errorFromResponse(res) {
  const fallback = codeFromHttpStatus(res.status);
  let body = null;
  // 读取响应体失败（含取消 / 超时的 AbortError）要向上抛，由调用方映射为 canceled / deadline_exceeded
  const text = await res.text();
  try {
    body = JSON.parse(text);
  } catch {
    // 非 JSON 的错误响应（代理或网关页面）：只保留 HTTP 状态，不回显正文
  }
  if (body && typeof body === "object" && typeof body.code === "string") {
    return new ConnectError(validCode(body.code), body.message, { details: body.details, httpStatus: res.status });
  }
  return new ConnectError(fallback, `HTTP ${res.status}`, { httpStatus: res.status });
}

function transportError(e, cause) {
  if (e instanceof ConnectError) return e;
  return new ConnectError("unavailable", `无法连接内核: ${e && e.message ? e.message : e}`, { cause });
}

function checkMethod(method) {
  if (typeof method !== "string" || !/^[A-Za-z][A-Za-z0-9]*$/.test(method)) {
    throw new ConnectError("invalid_argument", "方法名不合法");
  }
}

/**
 * 一元调用：POST /api/duohelm.kernel.v1.KernelService/<method>，application/json。
 * 失败一律抛 ConnectError：服务端错误带原始 code 与 message；网络错误为 unavailable；
 * 调用方取消为 canceled；超过 timeoutMs 为 deadline_exceeded。
 * @param {string} method
 * @param {object} [request]
 * @param {{signal?: AbortSignal, timeoutMs?: number, clock?: typeof defaultClock, fetch?: typeof fetch, base?: string, headers?: Record<string, string>}} [opts]
 * @returns {Promise<any>}
 */
export async function callUnary(method, request = {}, opts = {}) {
  const { signal, timeoutMs, clock = defaultClock, fetch: fetchImpl = globalThis.fetch, base = API_BASE, headers } = opts;
  checkMethod(method);
  if (signal && signal.aborted) throw new ConnectError("canceled", "调用已取消");

  const ctl = new AbortController();
  let timedOut = false;
  let timer;
  const onAbort = () => ctl.abort();
  if (signal) signal.addEventListener("abort", onAbort, { once: true });
  if (timeoutMs > 0) {
    timer = clock.setTimeout(() => {
      timedOut = true;
      ctl.abort();
    }, timeoutMs);
  }
  const fail = (e) => {
    if (timedOut) return new ConnectError("deadline_exceeded", `调用超过 ${timeoutMs} ms 未完成`, { cause: e });
    if (ctl.signal.aborted) return new ConnectError("canceled", "调用已取消", { cause: e });
    return transportError(e, e);
  };
  try {
    let res;
    try {
      res = await fetchImpl(`${base}/${SERVICE}/${method}`, {
        method: "POST",
        // 额外请求头（如远程模式的二次验证授权令牌）先铺底，协议必需的两项固定在后，不可被覆盖
        headers: { ...headers, "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
        body: JSON.stringify(request ?? {}),
        signal: ctl.signal,
        cache: "no-store",
        redirect: "error",
      });
    } catch (e) {
      throw fail(e);
    }
    if (!res.ok) {
      try {
        throw await errorFromResponse(res);
      } catch (e) {
        throw e instanceof ConnectError ? e : fail(e);
      }
    }
    try {
      return await res.json();
    } catch (e) {
      if (e instanceof SyntaxError) throw new ConnectError("internal", "响应不是合法的 JSON", { cause: e });
      throw fail(e);
    }
  } finally {
    if (timer !== undefined) clock.clearTimeout(timer);
    if (signal) signal.removeEventListener("abort", onAbort);
  }
}

/** 把一条消息封成 Connect 分帧：1 字节标志 + 4 字节大端长度 + JSON 负载（服务端流的请求消息也要分帧）。 */
export function encodeEnvelope(obj, flags = 0) {
  const payload = new TextEncoder().encode(JSON.stringify(obj));
  const out = new Uint8Array(5 + payload.length);
  out[0] = flags;
  new DataView(out.buffer).setUint32(1, payload.length, false);
  out.set(payload, 5);
  return out;
}

/**
 * 增量分帧解析器：一帧可能被拆成多个网络块，一个网络块也可能含多帧。
 * 压缩标志、未知标志与超长帧一律抛 ConnectError（不猜测、不跳过）；超长在读完 5 字节帧头时就拒绝，不分配负载内存。
 */
export class FrameParser {
  #header = new Uint8Array(5);
  #headerLen = 0;
  #flags = 0;
  #payload = null;
  #filled = 0;

  /** 还有未凑成整帧的残留字节（流在帧中间断开时据此判错）。 */
  get pending() {
    return this.#headerLen > 0 || this.#payload !== null;
  }

  /** @param {Uint8Array} chunk @returns {{flags: number, payload: Uint8Array}[]} */
  push(chunk) {
    const frames = [];
    let off = 0;
    while (off < chunk.length) {
      if (this.#payload === null) {
        const n = Math.min(5 - this.#headerLen, chunk.length - off);
        this.#header.set(chunk.subarray(off, off + n), this.#headerLen);
        this.#headerLen += n;
        off += n;
        if (this.#headerLen < 5) break;
        const flags = this.#header[0];
        if (flags & FLAG_COMPRESSED) throw new ConnectError("internal", "拒绝压缩的流消息");
        if (flags !== 0 && flags !== FLAG_END_STREAM) {
          throw new ConnectError("internal", `未知的帧标志 0x${flags.toString(16)}`);
        }
        const len = new DataView(this.#header.buffer).getUint32(1, false);
        if (len > MAX_FRAME_BYTES) {
          throw new ConnectError("resource_exhausted", `帧长度 ${len} 超过上限 ${MAX_FRAME_BYTES}`);
        }
        this.#headerLen = 0;
        if (len === 0) {
          frames.push({ flags, payload: new Uint8Array(0) });
          continue;
        }
        this.#flags = flags;
        this.#payload = new Uint8Array(len);
        this.#filled = 0;
      } else {
        const n = Math.min(this.#payload.length - this.#filled, chunk.length - off);
        this.#payload.set(chunk.subarray(off, off + n), this.#filled);
        this.#filled += n;
        off += n;
        if (this.#filled === this.#payload.length) {
          frames.push({ flags: this.#flags, payload: this.#payload });
          this.#payload = null;
        }
      }
    }
    return frames;
  }
}

const utf8 = new TextDecoder("utf-8", { fatal: true });

function parseFramePayload(payload) {
  try {
    return JSON.parse(utf8.decode(payload));
  } catch (e) {
    throw new ConnectError("internal", "流消息不是合法的 UTF-8 JSON", { cause: e });
  }
}

/**
 * 订阅内核事件（WatchEvents 服务端流），断线自动重连，直到 stop() 或 signal 取消。
 *
 * 回调（均可选；回调抛错只记 console.error，不中断事件流）：
 * - onEvent(event)：已知类型的事件（pluginStateChanged / taskRun / haltChanged）；Heartbeat 只用来喂看门狗，
 *   不认识的 payload 被忽略。
 * - onResync({ reason, dropped? })：上层应重新拉取全量快照。reason 为 "reconnected"（重连后流已建立；
 *   首次连接成功时不触发）或 "eventsDropped"（服务端告知订阅过慢丢了事件，dropped 为丢弃条数）。
 *   WatchEvents 不支持断线续传，两种情况下事件都可能丢失。
 * - onStatusChange(status, info)：status 为 "connecting" | "connected" | "reconnecting" | "failed" | "stopped"；
 *   reconnecting 的 info 为 { error, delayMs, attempt }。
 * - onError(error)：每次连接失败或结束的 ConnectError（含看门狗超时 deadline_exceeded）。
 *
 * 重连：指数退避 1s → 2s → … 上限 30s，收到流上第一条消息后归零；无结束帧就断开、结束帧带 error、
 * 协议错误（压缩 / 未知标志 / 超长帧 / 畸形 JSON）与 90 秒看门狗都按断线处理。invalid_argument、unimplemented、
 * permission_denied 重试无意义：status 变为 "failed" 并结束，不再重连。
 *
 * @returns {{ stop(): void, done: Promise<void> }} done 在停止或 failed 后 resolve，从不 reject。
 */
export function watchEvents(opts = {}) {
  const {
    topicPrefixes = [],
    onEvent,
    onResync,
    onStatusChange,
    onError,
    signal,
    clock = defaultClock,
    fetch: fetchImpl = globalThis.fetch,
    base = API_BASE,
  } = opts;

  const life = new AbortController();
  const stop = () => life.abort();
  if (signal) {
    if (signal.aborted) life.abort();
    else signal.addEventListener("abort", stop, { once: true });
  }

  let status = null;
  const setStatus = (next, info) => {
    if (next === status && next !== "reconnecting") return;
    status = next;
    safe(onStatusChange, next, info);
  };

  let backoffStep = 0;
  const body = encodeEnvelope({ topicPrefixes });

  // 单次连接：返回导致它结束的 ConnectError（调用方取消返回 null）。
  async function connectOnce(attempt) {
    const ctl = new AbortController();
    const abortOuter = () => ctl.abort();
    life.signal.addEventListener("abort", abortOuter, { once: true });
    if (life.signal.aborted) ctl.abort();
    let watchdogFired = false;
    let timer;
    const arm = () => {
      if (timer !== undefined) clock.clearTimeout(timer);
      timer = clock.setTimeout(() => {
        watchdogFired = true;
        ctl.abort();
      }, WATCHDOG_MS);
    };
    // 即使 fetch 或流实现忽略 signal，取消 / 看门狗也能让等待立即结束
    const aborted = new Promise((_, reject) => {
      const onAbort = () => reject(new DOMException("aborted", "AbortError"));
      if (ctl.signal.aborted) onAbort();
      else ctl.signal.addEventListener("abort", onAbort, { once: true });
    });
    aborted.catch(() => {});
    const race = (p) => Promise.race([p, aborted]);

    let reader = null;
    try {
      arm();
      const res = await race(
        fetchImpl(`${base}/${SERVICE}/WatchEvents`, {
          method: "POST",
          headers: {
            "Content-Type": "application/connect+json",
            "Connect-Protocol-Version": "1",
            "Connect-Accept-Encoding": "identity",
          },
          body,
          signal: ctl.signal,
          cache: "no-store",
          redirect: "error",
        }),
      );
      if (!res.ok) throw await race(errorFromResponse(res));
      const mediaType = (res.headers.get("Content-Type") || "").split(";")[0].trim().toLowerCase();
      if (mediaType !== "application/connect+json") {
        throw new ConnectError("internal", "事件流响应的 Content-Type 不是 application/connect+json");
      }
      const encoding = res.headers.get("Connect-Content-Encoding");
      if (encoding && encoding.trim().toLowerCase() !== "identity") throw new ConnectError("internal", "拒绝压缩的事件流");
      if (!res.body) throw new ConnectError("internal", "事件流响应没有消息体");

      arm();
      setStatus("connected");
      if (attempt > 0) safe(onResync, { reason: "reconnected" });

      reader = res.body.getReader();
      const parser = new FrameParser();
      let ended = false;
      let endError = null;
      for (;;) {
        const { done, value } = await race(reader.read());
        if (done) break;
        if (!(value instanceof Uint8Array)) throw new ConnectError("internal", "事件流块不是字节数据");
        for (const frame of parser.push(value)) {
          arm();
          if (ended) throw new ConnectError("internal", "结束帧之后还有数据");
          if (frame.flags & FLAG_END_STREAM) {
            ended = true;
            const end = parseFramePayload(frame.payload);
            if (end === null || typeof end !== "object" || Array.isArray(end)) {
              throw new ConnectError("internal", "结束帧不是 JSON 对象");
            }
            if (end.error) {
              endError = new ConnectError(validCode(end.error.code), end.error.message, { details: end.error.details });
            }
            continue;
          }
          const msg = parseFramePayload(frame.payload);
          // 只有收到合法的流内消息（含 Heartbeat）才归零退避；结束帧（含带 error 的）与畸形帧不归零，
          // 否则服务端反复返回流错误时会退化为固定 1s 重试
          backoffStep = 0;
          dispatch(msg);
        }
        if (ended) {
          // 结束帧是流的最后一帧：同一块里它之后的字节已在上面判为错误，这里不再等待连接关闭
          if (parser.pending) throw new ConnectError("internal", "结束帧之后还有数据");
          break;
        }
      }
      if (!ended || parser.pending) throw new ConnectError("unavailable", "事件流在结束帧之前中断");
      return endError ?? new ConnectError("unavailable", "事件流已由服务端结束");
    } catch (e) {
      if (watchdogFired) {
        return new ConnectError("deadline_exceeded", `${WATCHDOG_MS / 1000} 秒内没有收到任何消息（含心跳），已断开重连`);
      }
      if (life.signal.aborted) return null;
      return transportError(e, e);
    } finally {
      if (timer !== undefined) clock.clearTimeout(timer);
      life.signal.removeEventListener("abort", abortOuter);
      if (reader) reader.cancel().catch(() => {});
      ctl.abort();
    }
  }

  function dispatch(msg) {
    const ev = msg && typeof msg === "object" ? msg.event : null;
    if (!ev || typeof ev !== "object") return;
    if ("heartbeat" in ev) return;
    if ("eventsDropped" in ev) {
      const dropped = Number(ev.eventsDropped && ev.eventsDropped.dropped);
      safe(onResync, { reason: "eventsDropped", dropped: Number.isFinite(dropped) ? dropped : 0 });
      return;
    }
    if (KNOWN_PAYLOADS.some((k) => k in ev)) safe(onEvent, ev);
  }

  // 可被取消的等待：到点或取消都会 resolve。
  function sleep(ms) {
    return new Promise((resolve) => {
      if (life.signal.aborted) return resolve();
      let handle;
      const finish = () => {
        clock.clearTimeout(handle);
        life.signal.removeEventListener("abort", finish);
        resolve();
      };
      handle = clock.setTimeout(finish, ms);
      life.signal.addEventListener("abort", finish, { once: true });
    });
  }

  async function run() {
    try {
      for (let attempt = 0; !life.signal.aborted; attempt++) {
        if (attempt === 0) setStatus("connecting");
        const err = await connectOnce(attempt);
        if (life.signal.aborted || err === null) break;
        safe(onError, err);
        if (NON_RETRYABLE.has(err.code)) {
          setStatus("failed", { error: err });
          return;
        }
        const delayMs = Math.min(BACKOFF_MIN_MS * 2 ** Math.min(backoffStep, 16), BACKOFF_MAX_MS);
        backoffStep++;
        setStatus("reconnecting", { error: err, delayMs, attempt: attempt + 1 });
        await sleep(delayMs);
      }
      setStatus("stopped");
    } finally {
      if (signal) signal.removeEventListener("abort", stop);
    }
  }

  return { stop, done: run() };
}

function safe(fn, ...args) {
  if (typeof fn !== "function") return;
  try {
    fn(...args);
  } catch (e) {
    console.error("watchEvents 回调抛出异常", e);
  }
}
