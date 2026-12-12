// 前端 Connect 客户端与重连状态机的离线测试：node --test（Node ≥ 22），不访问网络、不需要浏览器。
import assert from "node:assert/strict";
import test from "node:test";
import { ConnectError, FrameParser, encodeEnvelope, parseStream } from "./connect.js";
import { Watcher, percentile } from "./watch.js";
import { isLoopbackAddr, summarize, waitKernelInfo } from "./crosscheck.js";

const enc = new TextEncoder();
const frame = (flag, obj) => {
  const p = enc.encode(JSON.stringify(obj));
  const out = new Uint8Array(5 + p.length);
  out[0] = flag;
  new DataView(out.buffer).setUint32(1, p.length, false);
  out.set(p, 5);
  return out;
};
const concat = (...parts) => {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let i = 0;
  for (const p of parts) { out.set(p, i); i += p.length; }
  return out;
};

test("encodeEnvelope: 1 字节标志 + 4 字节大端长度 + JSON", () => {
  const e = encodeEnvelope({ afterSeq: 3 });
  assert.equal(e[0], 0);
  assert.equal(new DataView(e.buffer).getUint32(1, false), e.length - 5);
  assert.equal(new TextDecoder().decode(e.slice(5)), '{"afterSeq":3}');
});

test("FrameParser: 一帧被拆成多个网络块", () => {
  const p = new FrameParser();
  const f = frame(0, { seq: 1, text: "你好" });
  const got = [];
  for (let i = 0; i < f.length; i++) got.push(...p.push(f.slice(i, i + 1))); // 逐字节喂入，含 4 字节长度头与多字节 UTF-8 被切开
  assert.equal(got.length, 1);
  assert.equal(JSON.parse(new TextDecoder().decode(got[0].payload)).text, "你好");
  assert.equal(p.pending, 0);
});

test("FrameParser: 一个网络块里有多帧，含结束帧", () => {
  const p = new FrameParser();
  const got = p.push(concat(frame(0, { seq: 1 }), frame(0, { seq: 2 }), frame(2, {})));
  assert.deepEqual(got.map((f) => f.flag), [0, 0, 2]);
});

test("FrameParser: 残留的半帧可被发现；压缩 / 未知标志 / 超长帧抛错", () => {
  const p = new FrameParser();
  p.push(frame(0, { seq: 1 }).slice(0, 7));
  assert.equal(p.pending, 7);
  assert.throws(() => new FrameParser().push(frame(1, {})), ConnectError);
  assert.throws(() => new FrameParser().push(frame(0x80, {})), ConnectError);
  assert.throws(() => new FrameParser().push(new Uint8Array([0, 0xff, 0xff, 0xff, 0xff])), ConnectError);
});

const readerOf = (chunks, failAfter) => {
  let i = 0;
  return {
    async read() {
      if (failAfter !== undefined && i >= failAfter) throw new TypeError("network error");
      return i < chunks.length ? { done: false, value: chunks[i++] } : { done: true };
    },
    async cancel() {},
  };
};
const collect = async (reader) => { const out = []; for await (const m of parseStream(reader)) out.push(m); return out; };

test("parseStream: 正常结束帧", async () => {
  const msgs = await collect(readerOf([frame(0, { seq: 1 }), frame(0, { seq: 2 }), frame(2, {})]));
  assert.deepEqual(msgs.map((m) => m.seq), [1, 2]);
});

test("parseStream: 结束帧带 error 抛 ConnectError 并保留 code", async () => {
  await assert.rejects(collect(readerOf([frame(0, { seq: 1 }), frame(2, { error: { code: "out_of_range", message: "太旧" } })])), (e) => e instanceof ConnectError && e.code === "out_of_range");
});

test("parseStream: 没有结束帧就断了、帧中间被截断、读取抛错，都是 unavailable", async () => {
  for (const reader of [readerOf([frame(0, { seq: 1 })]), readerOf([frame(0, { seq: 1 }).slice(0, 6)]), readerOf([frame(0, { seq: 1 })], 1)]) {
    await assert.rejects(collect(reader), (e) => e instanceof ConnectError && e.code === "unavailable");
  }
});

test("parseStream: 结束帧之后的数据帧是协议错误", async () => {
  await assert.rejects(collect(readerOf([concat(frame(2, {}), frame(0, { seq: 9 }))])), ConnectError);
});

// ---- Watcher ----

const NOW0 = 1_000_000;
function harness({ script, startStatus = [{ epoch: 100 }] }) {
  let clock = NOW0;
  const requests = [];
  const sleeps = [];
  const statuses = [...startStatus];
  const ac = new AbortController();
  const w = new Watcher({
    now: () => clock,
    getStatus: async () => {
      const s = statuses.length > 1 ? statuses.shift() : statuses[0];
      if (s instanceof Error) throw s;
      return s;
    },
    openStream: (req) => script.next(req, { setClock: (t) => { clock = t; } }),
    sleep: async (ms) => { sleeps.push(ms); clock += ms; if (sleeps.length >= script.maxSleeps) ac.abort(); },
  });
  return { w, ac, requests, sleeps, statuses, clock: () => clock };
}
const ev = (seq, epoch, ts, replay = false) => ({ seq, epoch, tsNs: String(BigInt(Math.round(ts * 1e6))), replay });

test("Watcher: 同实例断线后带 {epoch, afterSeq} 续推，序号连续则无缺口，退避在收到事件后归零", async () => {
  const seen = [];
  let call = 0;
  const script = {
    maxSleeps: 3,
    async *next(req, ctl) {
      seen.push(req);
      call++;
      if (call === 1) { yield ev(1, 100, NOW0 - 5); yield ev(2, 100, NOW0 - 5); throw new ConnectError("unavailable", "断"); }
      if (call === 2) { ctl.setClock(NOW0 + 3000); yield ev(3, 100, NOW0 - 2000, true); yield ev(4, 100, NOW0 + 2999); throw new ConnectError("unavailable", "又断"); }
      throw new ConnectError("unavailable", "连不上");
    },
  };
  const h = harness({ script });
  await h.w.run(h.ac.signal);
  assert.deepEqual(seen[0], {});
  assert.deepEqual(seen[1], { epoch: 100, afterSeq: 2 });
  assert.deepEqual(seen[2], { epoch: 100, afterSeq: 4 });
  const s = h.w.snapshot();
  assert.equal(s.gaps, 0);
  assert.equal(s.newInstances, 0);
  assert.equal(s.liveEvents, 3, "补发的积压事件不计入延迟统计");
  assert.equal(s.replayed, 1);
  assert.equal(s.sameOutages, 1, "只有收到事件的那次重连才有恢复时间；第三次一直没连上");
  // 前两次中断后都收到了事件 → 退避归零，等 1s；第 3 次没连上，退避已翻倍 → 2s。
  assert.deepEqual(h.sleeps, [1000, 1000, 2000]);
});

test("Watcher: 一直连不上时指数退避 1s→2s→…→30s 封顶", async () => {
  const script = { maxSleeps: 9, async *next() { throw new ConnectError("unavailable", "拒绝"); } };
  const h = harness({ script });
  await h.w.run(h.ac.signal);
  assert.deepEqual(h.sleeps, [1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000, 30000]);
  assert.equal(h.w.snapshot().reconnects, 9);
});

test("Watcher: GetStatus 失败同样退避重连", async () => {
  const script = { maxSleeps: 2, async *next() { yield ev(1, 100, NOW0); } };
  const h = harness({ script, startStatus: [new TypeError("fetch failed")] });
  await h.w.run(h.ac.signal);
  assert.deepEqual(h.sleeps, [1000, 2000]);
});

test("Watcher: epoch 变了计为新实例而不是缺口，重新订阅不带 afterSeq", async () => {
  const seen = [];
  let call = 0;
  const script = {
    maxSleeps: 2,
    async *next(req, ctl) {
      seen.push(req);
      call++;
      if (call === 1) { yield ev(1, 100, NOW0); yield ev(2, 100, NOW0); throw new ConnectError("unavailable", "崩溃"); }
      ctl.setClock(NOW0 + 4000);
      yield ev(1, 200, NOW0 + 3999); // 新实例 seq 从 1 重新开始
      yield ev(2, 200, NOW0 + 3999);
      throw new ConnectError("unavailable", "断");
    },
  };
  const h = harness({ script, startStatus: [{ epoch: 100 }, { epoch: 200 }] });
  await h.w.run(h.ac.signal);
  assert.deepEqual(seen[1], {}, "epoch 变了不能带旧实例的 afterSeq");
  const s = h.w.snapshot();
  assert.equal(s.newInstances, 1);
  assert.equal(s.gaps, 0, "seq 从 1 重新开始是预期行为，不是缺口");
  assert.equal(s.newOutages, 1);
  assert.ok(s.maxNewOutageMs >= 4000, `新实例恢复时间应从最后一条旧事件算起: ${s.maxNewOutageMs}`);
});

test("Watcher: 事件里的 epoch 与 GetStatus 之后不一致（两次调用之间崩溃）也计为新实例", async () => {
  const script = {
    maxSleeps: 1,
    async *next() { yield ev(5, 100, NOW0); yield ev(1, 300, NOW0); throw new ConnectError("unavailable", "断"); },
  };
  const h = harness({ script });
  await h.w.run(h.ac.signal);
  const s = h.w.snapshot();
  assert.equal(s.newInstances, 1);
  assert.equal(s.gaps, 0);
});

test("Watcher: 同一实例内序号跳号 / 回退计为缺口", async () => {
  const script = {
    maxSleeps: 1,
    async *next() { yield ev(1, 100, NOW0); yield ev(4, 100, NOW0); yield ev(4, 100, NOW0); throw new ConnectError("unavailable", "断"); },
  };
  const h = harness({ script });
  await h.w.run(h.ac.signal);
  const s = h.w.snapshot();
  assert.equal(s.gaps, 2);
  assert.equal(s.missing, 2);
});

test("Watcher: 到达时刻与 tsNs 之差；第 n 条晚于第 n+1 条发出就是缓冲（orderViolations）", async () => {
  const script = {
    maxSleeps: 1,
    async *next(_req, ctl) {
      ctl.setClock(NOW0 + 10); yield ev(1, 100, NOW0);
      ctl.setClock(NOW0 + 1010); yield ev(2, 100, NOW0 + 1000); // 正常：第 1 条（NOW0+10）早于第 2 条的发出时刻（NOW0+1000）
      ctl.setClock(NOW0 + 3000); yield ev(3, 100, NOW0 + 2000); // 第 2 条在 NOW0+1010 到达，早于第 3 条发出：正常；第 3 条本身晚了 1s
      ctl.setClock(NOW0 + 3001); yield ev(4, 100, NOW0 + 3000); // 第 3 条在 NOW0+3000 才到达，而第 4 条已在 NOW0+3000 发出：被攒着
      throw new ConnectError("unavailable", "断");
    },
  };
  const h = harness({ script });
  await h.w.run(h.ac.signal);
  const s = h.w.snapshot();
  assert.equal(s.orderViolations, 1);
  assert.equal(s.latencyMaxMs, 1000);
});

test("percentile: 最近秩法", () => {
  assert.equal(percentile([], 95), null);
  assert.equal(percentile([5], 95), 5);
  const xs = Array.from({ length: 100 }, (_, i) => i + 1);
  assert.equal(percentile(xs, 95), 95);
  assert.equal(percentile(xs, 50), 50);
});

// ---- 跨源检查的纯逻辑 ----

test("isLoopbackAddr: 只接受 127.0.0.1:<1..65535>", () => {
  assert.equal(isLoopbackAddr("127.0.0.1:8080"), true);
  for (const bad of ["", undefined, null, 5, "127.0.0.1", "127.0.0.1:0", "127.0.0.1:65536", "localhost:80", "10.0.0.1:80", "127.0.0.1:80/x", "evil.com/127.0.0.1:80", " 127.0.0.1:80"]) {
    assert.equal(isLoopbackAddr(bad), false, String(bad));
  }
});

test("waitKernelInfo: 内核没就绪（地址为空 / 请求失败）时继续等，就绪后返回；一直不就绪返回 null", async () => {
  let n = 0;
  const infos = [{ kernelAddr: "" }, null, "boom", { kernelAddr: "127.0.0.1:9", reportMs: 5000 }];
  const fetchInfo = async () => {
    const v = infos[n++];
    if (v === "boom") throw new Error("外壳暂时不可达");
    return v;
  };
  const slept = [];
  const got = await waitKernelInfo(fetchInfo, async (ms) => slept.push(ms), 10, 7);
  assert.deepEqual(got, { kernelAddr: "127.0.0.1:9", reportMs: 5000 });
  assert.deepEqual(slept, [7, 7, 7]);
  const never = await waitKernelInfo(async () => ({ kernelAddr: "" }), async () => {}, 4, 1);
  assert.equal(never, null);
});

test("summarize: 地址不合法（没有真的测过）一律 blocked=false，即使每个请求都‘被拒’", () => {
  const rejected = [
    { name: "json-post", rejected: true, error: "TypeError" },
    { name: "authorization-header", rejected: true, error: "TypeError" },
    { name: "simple-no-cors", rejected: false, type: "opaque", status: 0, readable: false },
  ];
  assert.equal(summarize("127.0.0.1:1234", rejected).blocked, true);
  assert.equal(summarize("", rejected).blocked, false);
  assert.equal(summarize(undefined, rejected).blocked, false);
  assert.equal(summarize("127.0.0.1:1234", []).blocked, false); // 一项都没测
  const leaked = [rejected[0], { name: "authorization-header", rejected: false, type: "cors", status: 200, readable: true }, rejected[2]];
  assert.equal(summarize("127.0.0.1:1234", leaked).blocked, false);
  assert.equal(summarize("127.0.0.1:1234", rejected).kernelAddr, "127.0.0.1:1234");
});
