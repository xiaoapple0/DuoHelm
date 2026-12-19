// connect.js 的离线单测：注入假 fetch 与假时钟，不访问网络、不依赖真实 sleep。
import assert from "node:assert/strict";
import test from "node:test";

import {
  ConnectError,
  FrameParser,
  MAX_FRAME_BYTES,
  SERVICE,
  WATCHDOG_MS,
  callUnary,
  encodeEnvelope,
  watchEvents,
} from "./connect.js";

// ---------- 测试替身 ----------

// 可手动推进的假时钟：只有 advance 会触发定时器。
class FakeClock {
  now = 0;
  #id = 0;
  timers = new Map();
  delays = []; // 每次 setTimeout 的时长（含看门狗），按调用顺序

  setTimeout(fn, ms) {
    const id = ++this.#id;
    this.delays.push(ms);
    this.timers.set(id, { at: this.now + ms, fn });
    return id;
  }

  clearTimeout(id) {
    this.timers.delete(id);
  }

  // 非看门狗的定时器时长，即重连退避序列。
  get backoffs() {
    return this.delays.filter((d) => d !== WATCHDOG_MS);
  }

  async advance(ms) {
    const target = this.now + ms;
    for (;;) {
      await settle();
      let next = null;
      for (const [id, t] of this.timers) {
        if (t.at <= target && (next === null || t.at < next.t.at)) next = { id, t };
      }
      if (next === null) break;
      this.timers.delete(next.id);
      this.now = Math.max(this.now, next.t.at);
      next.t.fn();
    }
    this.now = target;
    await settle();
  }
}

// 让所有已就绪的微任务与回调跑完（真实宏任务切换，不是等待时间）。
async function settle() {
  for (let i = 0; i < 5; i++) await new Promise((r) => setImmediate(r));
}

const frame = (obj, flags = 0) => encodeEnvelope(obj, flags);
const endFrame = (obj = {}) => frame(obj, 0x02);
const eventFrame = (event) => frame({ event });
const heartbeat = (seq) => eventFrame({ seq: String(seq), tsNs: "1", topic: "kernel.heartbeat", heartbeat: {} });
const haltEvent = (seq) =>
  eventFrame({ seq: String(seq), tsNs: "1", topic: "kernel.halt", haltChanged: { halt: { halted: true } } });

// 一次流式连接：测试用 push / end / fail 控制响应体，取消信号会让读取以 AbortError 失败。
function streamConn(signal, { status = 200, headers } = {}) {
  let ctrl;
  let cancelled = false;
  const conn = {
    signal,
    // 连接已被拆除：读者主动 cancel，或请求信号已取消（真实 fetch 取消时同样会终止响应体）
    get cancelled() {
      return cancelled || (signal ? signal.aborted : false);
    },
  };
  const body = new ReadableStream({
    start(c) {
      ctrl = c;
    },
    cancel() {
      cancelled = true;
    },
  });
  const onAbort = () => {
    try {
      ctrl.error(new DOMException("aborted", "AbortError"));
    } catch {
      // 流已关闭
    }
  };
  if (signal) signal.addEventListener("abort", onAbort, { once: true });
  conn.response = new Response(body, {
    status,
    headers: headers ?? { "Content-Type": "application/connect+json" },
  });
  conn.push = (bytes) => ctrl.enqueue(bytes);
  conn.end = () => ctrl.close();
  conn.fail = (e) => ctrl.error(e);
  return conn;
}

// 假 fetch：每次调用按脚本取下一个步骤；步骤是 (req) => Response | Promise<Response> | 抛错。
function scriptedFetch(steps) {
  const calls = [];
  const fn = async (url, init) => {
    const call = { url, init };
    calls.push(call);
    const step = steps[calls.length - 1];
    if (!step) throw new TypeError(`脚本里没有第 ${calls.length} 次 fetch`);
    return step(call);
  };
  fn.calls = calls;
  return fn;
}

const jsonResponse = (obj, status = 200, headers = { "Content-Type": "application/json" }) =>
  new Response(JSON.stringify(obj), { status, headers });

// 监听器：把 watchEvents 的回调记成一个有序日志。
function recorder() {
  const log = { statuses: [], events: [], resyncs: [], errors: [] };
  return {
    log,
    callbacks: {
      onStatusChange: (s, info) => log.statuses.push(info ? [s, info] : s),
      onEvent: (e) => log.events.push(e),
      onResync: (r) => log.resyncs.push(r),
      onError: (e) => log.errors.push(e),
    },
  };
}

const statusNames = (log) => log.statuses.map((s) => (Array.isArray(s) ? s[0] : s));

// ---------- callUnary ----------

test("callUnary: 正常一元调用发出规定的请求并返回解析后的 JSON", async () => {
  const fetch = scriptedFetch([() => jsonResponse({ kernelVersion: "1.2.3", apiVersion: 1 })]);
  const out = await callUnary("GetStatus", {}, { fetch });
  assert.deepEqual(out, { kernelVersion: "1.2.3", apiVersion: 1 });
  const [{ url, init }] = fetch.calls;
  assert.equal(url, `/api/${SERVICE}/GetStatus`);
  assert.equal(init.method, "POST");
  assert.equal(init.headers["Content-Type"], "application/json");
  assert.equal(init.headers["Connect-Protocol-Version"], "1");
  assert.equal(init.body, "{}");
  assert.equal(init.redirect, "error");
});

test("callUnary: 请求体是传入对象的 JSON", async () => {
  const fetch = scriptedFetch([() => jsonResponse({})]);
  await callUnary("StartPlugin", { name: "sim-echo" }, { fetch });
  assert.equal(fetch.calls[0].init.body, '{"name":"sim-echo"}');
});

test("callUnary: 额外请求头（远程二次验证授权令牌）随请求发出，但不能覆盖协议必需头", async () => {
  const fetch = scriptedFetch([() => jsonResponse({})]);
  await callUnary("Resume", {}, { fetch, headers: { "Duohelm-Reauth-Token": "tok", "Content-Type": "text/plain", "Connect-Protocol-Version": "2" } });
  const { headers } = fetch.calls[0].init;
  assert.equal(headers["Duohelm-Reauth-Token"], "tok");
  assert.equal(headers["Content-Type"], "application/json");
  assert.equal(headers["Connect-Protocol-Version"], "1");
});

test("callUnary: Connect 错误体解析为结构化 ConnectError", async () => {
  const fetch = scriptedFetch([
    () => jsonResponse({ code: "failed_precondition", message: "插件已在运行", details: [{ type: "x" }] }, 400),
  ]);
  await assert.rejects(callUnary("StartPlugin", { name: "a" }, { fetch }), (e) => {
    assert.ok(e instanceof ConnectError);
    assert.equal(e.code, "failed_precondition"); // 以体里的 code 为准，不被 HTTP 400 覆盖
    assert.equal(e.message, "插件已在运行");
    assert.equal(e.httpStatus, 400);
    assert.deepEqual(e.details, [{ type: "x" }]);
    return true;
  });
});

test("callUnary: 非 Connect 错误体按 HTTP 状态映射错误码且不回显正文", async () => {
  const cases = [
    [401, "unauthenticated"],
    [403, "permission_denied"],
    [404, "unimplemented"],
    [429, "unavailable"],
    [502, "unavailable"],
    [500, "unknown"],
  ];
  for (const [status, code] of cases) {
    const fetch = scriptedFetch([() => new Response("<html>secret-page</html>", { status })]);
    await assert.rejects(callUnary("GetStatus", {}, { fetch }), (e) => {
      assert.equal(e.code, code, `HTTP ${status}`);
      assert.ok(!e.message.includes("secret-page"));
      return true;
    });
  }
});

test("callUnary: 错误体里的 code 不合法时按 unknown 处理", async () => {
  const fetch = scriptedFetch([() => jsonResponse({ code: "<script>", message: "x" }, 500)]);
  await assert.rejects(callUnary("GetStatus", {}, { fetch }), (e) => e.code === "unknown");
});

test("callUnary: 网络失败为 unavailable，200 但响应体不是 JSON 为 internal", async () => {
  await assert.rejects(
    callUnary("GetStatus", {}, { fetch: scriptedFetch([() => Promise.reject(new TypeError("Failed to fetch"))]) }),
    (e) => e.code === "unavailable" && e.message.includes("Failed to fetch"),
  );
  await assert.rejects(
    callUnary("GetStatus", {}, { fetch: scriptedFetch([() => new Response("not json", { status: 200 })]) }),
    (e) => e.code === "internal",
  );
});

test("callUnary: 不合法的方法名在发请求之前被拒绝", async () => {
  const fetch = scriptedFetch([() => jsonResponse({})]);
  for (const bad of ["", "Get/Status", "../x", "Get Status", "1Get", undefined]) {
    await assert.rejects(callUnary(bad, {}, { fetch }), (e) => e.code === "invalid_argument");
  }
  assert.equal(fetch.calls.length, 0);
});

test("callUnary: 调用方取消为 canceled，已取消的信号不发请求", async () => {
  const ctl = new AbortController();
  const fetch = scriptedFetch([
    ({ init }) =>
      new Promise((_, reject) => init.signal.addEventListener("abort", () => reject(new DOMException("x", "AbortError")))),
  ]);
  const p = callUnary("GetStatus", {}, { fetch, signal: ctl.signal });
  await settle();
  ctl.abort();
  await assert.rejects(p, (e) => e.code === "canceled");

  const before = fetch.calls.length;
  await assert.rejects(callUnary("GetStatus", {}, { fetch, signal: ctl.signal }), (e) => e.code === "canceled");
  assert.equal(fetch.calls.length, before);
});

test("callUnary: 读取非 2xx 错误响应体期间取消或超时，仍为 canceled / deadline_exceeded", async () => {
  const hangingBody = ({ init }) => {
    const res = new Response("{}", { status: 503 });
    res.text = () =>
      new Promise((_, reject) => init.signal.addEventListener("abort", () => reject(new DOMException("x", "AbortError"))));
    return res;
  };
  const ctl = new AbortController();
  const p = callUnary("GetStatus", {}, { fetch: scriptedFetch([hangingBody]), signal: ctl.signal });
  await settle();
  ctl.abort();
  await assert.rejects(p, (e) => e.code === "canceled");

  const clock = new FakeClock();
  const q = callUnary("GetStatus", {}, { fetch: scriptedFetch([hangingBody]), clock, timeoutMs: 1000 });
  const settled = assert.rejects(q, (e) => e.code === "deadline_exceeded");
  await clock.advance(1000);
  await settled;
});

test("callUnary: 超过 timeoutMs 为 deadline_exceeded，成功后清掉定时器", async () => {
  const clock = new FakeClock();
  const hang = scriptedFetch([
    ({ init }) =>
      new Promise((_, reject) => init.signal.addEventListener("abort", () => reject(new DOMException("x", "AbortError")))),
  ]);
  const p = callUnary("GetStatus", {}, { fetch: hang, clock, timeoutMs: 5000 });
  const settled = assert.rejects(p, (e) => e.code === "deadline_exceeded");
  await clock.advance(4999);
  assert.equal(clock.timers.size, 1, "未到点定时器仍在");
  await clock.advance(1);
  await settled;
  assert.equal(clock.timers.size, 0);

  await callUnary("GetStatus", {}, { fetch: scriptedFetch([() => jsonResponse({})]), clock, timeoutMs: 5000 });
  assert.equal(clock.timers.size, 0, "成功返回后不留定时器");
});

test("callUnary: 外部信号的监听在调用结束后移除", async () => {
  const ctl = new AbortController();
  let added = 0;
  let removed = 0;
  const add = ctl.signal.addEventListener.bind(ctl.signal);
  const remove = ctl.signal.removeEventListener.bind(ctl.signal);
  ctl.signal.addEventListener = (...a) => (added++, add(...a));
  ctl.signal.removeEventListener = (...a) => (removed++, remove(...a));
  await callUnary("GetStatus", {}, { fetch: scriptedFetch([() => jsonResponse({})]), signal: ctl.signal });
  assert.equal(added, 1);
  assert.equal(removed, 1);
});

// ---------- FrameParser ----------

test("FrameParser: 一个网络块里的多帧与逐字节拆分得到相同的帧", () => {
  const bytes = new Uint8Array([...frame({ a: 1 }), ...frame({ b: "二" }), ...endFrame({})]);
  const decode = (f) => JSON.parse(new TextDecoder().decode(f.payload));

  const whole = new FrameParser().push(bytes);
  const p = new FrameParser();
  const split = [];
  for (const b of bytes) split.push(...p.push(new Uint8Array([b])));

  for (const frames of [whole, split]) {
    assert.deepEqual(frames.map((f) => f.flags), [0, 0, 2]);
    assert.deepEqual(frames.map(decode), [{ a: 1 }, { b: "二" }, {}]);
  }
  assert.equal(p.pending, false);
});

test("FrameParser: 跨 chunk 在帧头与负载中间切开，pending 反映残留", () => {
  const bytes = frame({ hello: "world" });
  const p = new FrameParser();
  assert.deepEqual(p.push(bytes.subarray(0, 3)), []);
  assert.equal(p.pending, true);
  assert.deepEqual(p.push(bytes.subarray(3, 8)), []);
  assert.equal(p.pending, true);
  const out = p.push(bytes.subarray(8));
  assert.equal(out.length, 1);
  assert.equal(p.pending, false);
});

test("FrameParser: 长度为 0 的帧可以解析", () => {
  const out = new FrameParser().push(new Uint8Array([0, 0, 0, 0, 0]));
  assert.equal(out.length, 1);
  assert.equal(out[0].payload.length, 0);
});

test("FrameParser: 压缩标志（0x01 及含它的组合）被拒绝", () => {
  for (const flags of [0x01, 0x03, 0xff]) {
    assert.throws(
      () => new FrameParser().push(new Uint8Array([flags, 0, 0, 0, 0])),
      (e) => e instanceof ConnectError && e.message.includes("压缩"),
      `flags=0x${flags.toString(16)}`,
    );
  }
});

test("FrameParser: 未知标志被拒绝", () => {
  for (const flags of [0x04, 0x06, 0x10, 0x80, 0xfe]) {
    assert.throws(
      () => new FrameParser().push(new Uint8Array([flags, 0, 0, 0, 0])),
      (e) => e instanceof ConnectError && e.message.includes("未知的帧标志"),
      `flags=0x${flags.toString(16)}`,
    );
  }
});

test("FrameParser: 超过 4 MiB 的帧在读完帧头时就被拒绝，恰好 4 MiB 通过", () => {
  const header = (len) => {
    const h = new Uint8Array(5);
    new DataView(h.buffer).setUint32(1, len, false);
    return h;
  };
  assert.equal(MAX_FRAME_BYTES, 4 * 1024 * 1024);
  assert.throws(
    () => new FrameParser().push(header(MAX_FRAME_BYTES + 1)),
    (e) => e instanceof ConnectError && e.code === "resource_exhausted",
  );
  assert.throws(() => new FrameParser().push(header(0xffffffff)), (e) => e.code === "resource_exhausted");
  const p = new FrameParser();
  assert.deepEqual(p.push(header(MAX_FRAME_BYTES)), []);
  assert.equal(p.pending, true);
});

// ---------- watchEvents ----------

// 起一个 watchEvents：fetch 的前 n 次调用各自返回一个可控的流式连接。
function steps(n, opts) {
  const conns = [];
  const make = (call) => {
    const c = streamConn(call.init.signal, opts);
    conns.push(c);
    return c.response;
  };
  return { conns, list: Array.from({ length: n }, () => make) };
}

function watchWith(n, extra = {}, opts) {
  const s = steps(n, opts);
  const clock = new FakeClock();
  const rec = recorder();
  const fetch = scriptedFetch(s.list);
  const w = watchEvents({ clock, fetch, ...rec.callbacks, ...extra });
  return { w, clock, rec, fetch, conns: s.conns };
}

test("watchEvents: 发出分帧请求，增量解码事件，Heartbeat 与未知 payload 不外传", async () => {
  const { w, rec, fetch, conns, clock } = watchWith(1, { topicPrefixes: ["plugin", "kernel.halt"] });
  await settle();
  const { url, init } = fetch.calls[0];
  assert.equal(url, `/api/${SERVICE}/WatchEvents`);
  assert.equal(init.method, "POST");
  assert.equal(init.headers["Content-Type"], "application/connect+json");
  assert.equal(init.headers["Connect-Accept-Encoding"], "identity");
  assert.deepEqual(init.body, encodeEnvelope({ topicPrefixes: ["plugin", "kernel.halt"] }));
  assert.deepEqual(statusNames(rec.log), ["connecting", "connected"]);

  const bytes = new Uint8Array([
    ...heartbeat(1),
    ...haltEvent(2),
    ...eventFrame({ seq: "3", topic: "future.thing", futureThing: { x: 1 } }),
    ...eventFrame({
      seq: "4",
      topic: "plugin.state",
      pluginStateChanged: { name: "a", from: "PLUGIN_STATE_OFF", to: "PLUGIN_STATE_STARTING" },
    }),
  ]);
  // 每次只给 7 字节，帧头与负载都会被切断
  for (let i = 0; i < bytes.length; i += 7) {
    conns[0].push(bytes.subarray(i, i + 7));
    await settle();
  }
  assert.deepEqual(
    rec.log.events.map((e) => e.seq),
    ["2", "4"],
  );
  assert.equal(rec.log.events[0].haltChanged.halt.halted, true);
  assert.equal(rec.log.events[1].pluginStateChanged.to, "PLUGIN_STATE_STARTING");
  assert.deepEqual(rec.log.resyncs, []);

  w.stop();
  await w.done;
  assert.equal(clock.timers.size, 0);
});

test("watchEvents: EventsDropped 触发 onResync 且不当作事件", async () => {
  const { w, rec, conns } = watchWith(1);
  await settle();
  conns[0].push(eventFrame({ seq: "1", topic: "events.dropped", eventsDropped: { dropped: "12" } }));
  conns[0].push(haltEvent(2));
  await settle();
  assert.deepEqual(rec.log.resyncs, [{ reason: "eventsDropped", dropped: 12 }]);
  assert.deepEqual(rec.log.events.map((e) => e.seq), ["2"]);
  w.stop();
  await w.done;
});

test("watchEvents: 结束帧之前断开视为断线，按 1s 退避重连并触发 onResync(reconnected)", async () => {
  const { w, rec, clock, conns, fetch } = watchWith(2);
  await settle();
  conns[0].push(haltEvent(1));
  conns[0].end(); // 没有结束帧就关闭
  await settle();

  assert.equal(rec.log.errors.length, 1);
  assert.equal(rec.log.errors[0].code, "unavailable");
  assert.equal(statusNames(rec.log).at(-1), "reconnecting");
  assert.equal(rec.log.statuses.at(-1)[1].delayMs, 1000);
  assert.equal(fetch.calls.length, 1, "退避期间不重连");
  assert.deepEqual(rec.log.resyncs, []);

  await clock.advance(999);
  assert.equal(fetch.calls.length, 1);
  await clock.advance(1);
  assert.equal(fetch.calls.length, 2);
  assert.deepEqual(statusNames(rec.log), ["connecting", "connected", "reconnecting", "connected"]);
  assert.deepEqual(rec.log.resyncs, [{ reason: "reconnected" }]);
  assert.ok(conns[0].cancelled, "旧连接的 reader 已取消");

  w.stop();
  await w.done;
});

test("watchEvents: 帧中间断开同样是断线", async () => {
  const { w, rec, clock, conns } = watchWith(2);
  await settle();
  conns[0].push(haltEvent(1).subarray(0, 9));
  conns[0].end();
  await settle();
  assert.equal(rec.log.errors[0].code, "unavailable");
  await clock.advance(1000);
  assert.equal(conns.length, 2);
  w.stop();
  await w.done;
});

test("watchEvents: 干净的结束帧也会重连；结束帧带 error 时按该错误上报", async () => {
  const { w, rec, clock, conns } = watchWith(3);
  await settle();
  conns[0].push(endFrame({}));
  await settle();
  assert.equal(rec.log.errors[0].code, "unavailable");
  assert.ok(rec.log.errors[0].message.includes("服务端结束"));
  await clock.advance(1000);
  assert.equal(conns.length, 2);

  conns[1].push(endFrame({ error: { code: "unavailable", message: "内核停机中" } }));
  await settle();
  assert.equal(rec.log.errors[1].code, "unavailable");
  assert.equal(rec.log.errors[1].message, "内核停机中");
  // 结束帧不是流内数据消息，不归零退避：第 1 次断线 1s，第 2 次（带 error 的结束帧）2s
  assert.equal(rec.log.statuses.at(-1)[1].delayMs, 2000);
  await clock.advance(1999);
  assert.equal(conns.length, 2);
  await clock.advance(1);
  assert.equal(conns.length, 3);
  w.stop();
  await w.done;
});

test("watchEvents: 连续收到带 error 的结束帧或畸形帧时，退避按 1s→2s→4s 递增而不是固定 1s", async () => {
  const { w, rec, clock, conns } = watchWith(5);
  await settle();
  const errEnd = endFrame({ error: { code: "unavailable", message: "内核繁忙" } });
  const malformed = new Uint8Array([0, 0, 0, 0, 3, 0x7b, 0x7b, 0x7b]);
  const script = [errEnd, malformed, errEnd, endFrame({})];
  for (let i = 0; i < script.length; i++) {
    conns[i].push(script[i]);
    await settle();
    await clock.advance(1000 * 2 ** i);
    assert.equal(conns.length, Math.min(i + 2, 5), `第 ${i + 1} 次失败后按 ${1000 * 2 ** i}ms 重连`);
  }
  assert.deepEqual(clock.backoffs.slice(0, 4), [1000, 2000, 4000, 8000]);
  assert.equal(rec.log.errors.length, 4);
  w.stop();
  await w.done;
});

test("watchEvents: 合法数据帧（含心跳）归零退避，其后的结束帧错误重新从 1s 开始", async () => {
  const { w, clock, conns } = watchWith(4);
  await settle();
  conns[0].push(endFrame({}));
  await settle();
  await clock.advance(1000);
  conns[1].push(endFrame({}));
  await settle();
  await clock.advance(2000);
  conns[2].push(heartbeat(1));
  await settle();
  conns[2].push(endFrame({ error: { code: "unavailable", message: "x" } }));
  await settle();
  assert.deepEqual(clock.backoffs.slice(0, 3), [1000, 2000, 1000]);
  w.stop();
  await w.done;
});

test("watchEvents: 结束帧之后还有数据帧或多余字节视为协议错误并重连", async () => {
  const a = watchWith(2);
  await settle();
  a.conns[0].push(new Uint8Array([...endFrame({}), ...haltEvent(1)]));
  await settle();
  assert.equal(a.rec.log.errors[0].code, "internal");
  assert.deepEqual(a.rec.log.events, []);
  await a.clock.advance(1000);
  assert.equal(a.conns.length, 2);
  a.w.stop();
  await a.w.done;

  const b = watchWith(1);
  await settle();
  b.conns[0].push(new Uint8Array([...endFrame({}), 0x00]));
  await settle();
  assert.equal(b.rec.log.errors[0].code, "internal");
  b.w.stop();
  await b.w.done;
});

test("watchEvents: 压缩帧、未知标志、超长帧、畸形 JSON 都被拒绝并重连，不外传任何事件", async () => {
  const hugeHeader = new Uint8Array(5);
  new DataView(hugeHeader.buffer).setUint32(1, MAX_FRAME_BYTES + 1, false);
  const badInputs = [
    ["压缩帧", new Uint8Array([0x01, 0, 0, 0, 2, 0x7b, 0x7d]), "internal"],
    ["未知标志", new Uint8Array([0x40, 0, 0, 0, 2, 0x7b, 0x7d]), "internal"],
    ["超长帧", hugeHeader, "resource_exhausted"],
    ["畸形 JSON", new Uint8Array([0, 0, 0, 0, 3, 0x7b, 0x7b, 0x7b]), "internal"],
    ["非法 UTF-8", new Uint8Array([0, 0, 0, 0, 2, 0xff, 0xfe]), "internal"],
    ["空负载", new Uint8Array([0, 0, 0, 0, 0]), "internal"],
  ];
  for (const [name, bytes, code] of badInputs) {
    const { w, rec, clock, conns } = watchWith(2);
    await settle();
    conns[0].push(bytes);
    await settle();
    assert.equal(rec.log.errors[0]?.code, code, name);
    assert.deepEqual(rec.log.events, [], name);
    assert.ok(conns[0].cancelled, `${name}: 出错的连接被取消`);
    await clock.advance(1000);
    assert.equal(conns.length, 2, `${name}: 退避后重连`);
    w.stop();
    await w.done;
  }
});

test("watchEvents: 响应头按媒体类型规范化比较——大小写与参数可接受，前缀碰撞被拒绝", async () => {
  const { w, rec, conns } = watchWith(1, {}, {
    headers: { "Content-Type": "Application/Connect+JSON; charset=utf-8", "Connect-Content-Encoding": " Identity " },
  });
  await settle();
  assert.deepEqual(statusNames(rec.log), ["connecting", "connected"]);
  conns[0].push(haltEvent(1));
  await settle();
  assert.equal(rec.log.events.length, 1);
  w.stop();
  await w.done;
});

test("watchEvents: 响应 Content-Type 不对或带压缩编码时拒绝", async () => {
  for (const headers of [
    { "Content-Type": "application/json" },
    { "Content-Type": "text/html" },
    { "Content-Type": "application/connect+jsonx" },
    { "Content-Type": "application/connect+json", "Connect-Content-Encoding": "gzip" },
  ]) {
    const { w, rec, conns } = watchWith(1, {}, { headers });
    await settle();
    assert.equal(rec.log.errors[0]?.code, "internal", JSON.stringify(headers));
    assert.equal(statusNames(rec.log).includes("connected"), false);
    w.stop();
    await w.done;
    assert.ok(conns.length >= 1);
  }
});

test("watchEvents: 退避 1s→2s→…→30s 封顶，收到消息后归零", async () => {
  const failures = Array.from({ length: 8 }, () => () => Promise.reject(new TypeError("offline")));
  const clock = new FakeClock();
  const rec = recorder();
  const conns = [];
  const fetch = scriptedFetch([
    ...failures,
    (call) => {
      const c = streamConn(call.init.signal);
      conns.push(c);
      return c.response;
    },
    (call) => {
      const c = streamConn(call.init.signal);
      conns.push(c);
      return c.response;
    },
  ]);
  const w = watchEvents({ clock, fetch, ...rec.callbacks });
  await settle();
  for (const d of [1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000]) await clock.advance(d);
  assert.deepEqual(clock.backoffs.slice(0, 8), [1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000]);
  assert.equal(fetch.calls.length, 9);
  assert.equal(conns.length, 1);
  assert.deepEqual(rec.log.errors.map((e) => e.code), Array(8).fill("unavailable"));

  conns[0].push(heartbeat(1)); // 收到一条消息：退避归零
  await settle();
  conns[0].end();
  await settle();
  assert.equal(clock.backoffs.at(-1), 1000);
  await clock.advance(1000);
  assert.equal(fetch.calls.length, 10);
  w.stop();
  await w.done;
});

test("watchEvents: 90 秒看门狗——心跳续命，满 90 秒无消息才断开重连", async () => {
  const { w, rec, clock, conns, fetch } = watchWith(2);
  await settle();
  await clock.advance(89_999);
  assert.equal(rec.log.errors.length, 0, "89.999s 不触发");
  conns[0].push(heartbeat(1)); // 重置看门狗
  await settle();
  await clock.advance(89_999);
  assert.equal(rec.log.errors.length, 0, "心跳之后重新计 90s");
  conns[0].push(new Uint8Array([...heartbeat(2)]).subarray(0, 4)); // 只有半个帧头，不算消息
  await settle();
  await clock.advance(1);
  assert.equal(rec.log.errors.length, 1);
  assert.equal(rec.log.errors[0].code, "deadline_exceeded");
  assert.ok(rec.log.errors[0].message.includes("90"));
  assert.equal(statusNames(rec.log).at(-1), "reconnecting");
  assert.equal(fetch.calls.length, 1);
  assert.ok(conns[0].cancelled);

  await clock.advance(1000);
  assert.equal(fetch.calls.length, 2);
  assert.deepEqual(rec.log.resyncs, [{ reason: "reconnected" }]);
  w.stop();
  await w.done;
});

test("watchEvents: 看门狗也覆盖迟迟不返回响应头的 fetch（即使 fetch 忽略 signal）", async () => {
  const clock = new FakeClock();
  const rec = recorder();
  const fetch = scriptedFetch([() => new Promise(() => {}), (call) => streamConn(call.init.signal).response]);
  const w = watchEvents({ clock, fetch, ...rec.callbacks });
  await settle();
  await clock.advance(WATCHDOG_MS);
  assert.equal(rec.log.errors[0]?.code, "deadline_exceeded");
  await clock.advance(1000);
  assert.equal(fetch.calls.length, 2);
  w.stop();
  await w.done;
});

test("watchEvents: HTTP 错误按错误码处理——unauthenticated 重试，invalid_argument 停止", async () => {
  const clock = new FakeClock();
  const rec = recorder();
  const fetch = scriptedFetch([
    () => new Response("", { status: 401 }),
    () => jsonResponse({ code: "invalid_argument", message: "前缀不合法" }, 400),
  ]);
  const w = watchEvents({ clock, fetch, ...rec.callbacks });
  await settle();
  assert.equal(rec.log.errors[0].code, "unauthenticated");
  assert.equal(statusNames(rec.log).at(-1), "reconnecting");
  await clock.advance(1000);
  assert.equal(rec.log.errors[1].code, "invalid_argument");
  assert.equal(rec.log.errors[1].message, "前缀不合法");
  assert.equal(statusNames(rec.log).at(-1), "failed");
  await w.done; // 不再重连，done 自行结束
  await clock.advance(120_000);
  assert.equal(fetch.calls.length, 2);
  assert.equal(clock.timers.size, 0);
});

test("watchEvents: 取消信号清理一切——连接、reader、定时器、监听", async () => {
  const ctl = new AbortController();
  const { w, rec, clock, conns, fetch } = watchWith(1, { signal: ctl.signal });
  await settle();
  conns[0].push(haltEvent(1));
  await settle();
  assert.equal(clock.timers.size, 1, "只有看门狗在计时");

  ctl.abort();
  await w.done;
  assert.equal(statusNames(rec.log).at(-1), "stopped");
  assert.equal(conns[0].signal.aborted, true);
  assert.ok(conns[0].cancelled);
  assert.equal(clock.timers.size, 0);
  assert.equal(rec.log.errors.length, 0, "主动取消不算错误");
  await clock.advance(120_000);
  assert.equal(fetch.calls.length, 1, "取消后不再重连");
});

test("watchEvents: 退避等待期间取消立即结束，不再发请求", async () => {
  const { w, rec, clock, conns, fetch } = watchWith(2);
  await settle();
  conns[0].end();
  await settle();
  assert.equal(statusNames(rec.log).at(-1), "reconnecting");
  assert.equal(clock.timers.size, 1);
  w.stop();
  await w.done;
  assert.equal(clock.timers.size, 0);
  assert.equal(statusNames(rec.log).at(-1), "stopped");
  await clock.advance(120_000);
  assert.equal(fetch.calls.length, 1);
});

test("watchEvents: 传入已取消的信号时不发请求", async () => {
  const ctl = new AbortController();
  ctl.abort();
  const fetch = scriptedFetch([]);
  const rec = recorder();
  const w = watchEvents({ clock: new FakeClock(), fetch, signal: ctl.signal, ...rec.callbacks });
  await w.done;
  assert.equal(fetch.calls.length, 0);
  assert.equal(statusNames(rec.log).at(-1), "stopped");
});

test("watchEvents: 回调抛错不会中断事件流", async () => {
  const seen = [];
  const original = console.error;
  console.error = () => {};
  try {
    const { w, conns } = watchWith(1, {
      onEvent: (e) => {
        seen.push(e.seq);
        throw new Error("回调出错");
      },
    });
    await settle();
    conns[0].push(new Uint8Array([...haltEvent(1), ...haltEvent(2)]));
    await settle();
    assert.deepEqual(seen, ["1", "2"]);
    w.stop();
    await w.done;
  } finally {
    console.error = original;
  }
});
