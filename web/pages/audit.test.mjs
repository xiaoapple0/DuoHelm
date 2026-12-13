// audit.js 的离线单测：JSON 缩进、记录映射、分页窗口计算、链校验展示、翻页 / 展开 / 实时刷新与错误态。
import assert from "node:assert/strict";
import test from "node:test";

import { ConnectError } from "../lib/connect.js";
import { settle } from "../lib/fakedom.testutil.mjs";
import { formatTimeNs, mountSafe } from "../lib/ui.js";
import { PAGE_SIZE, mapRecord, mapRecords, mapVerify, planPage, prettyJson, render } from "./audit.js";
import { byTag, deferred, makeCtx, mount, text } from "./pages.testutil.mjs";

const HASH = (n) => String(n).padStart(2, "0").repeat(32).slice(0, 64);
const TS = (n) => String(1_700_000_000_000_000_000n + BigInt(n) * 1_000_000_000n);
const REC = (seq, over = {}) => ({
  seq: String(seq),
  tsNs: TS(seq),
  actor: "user",
  action: "plugin.stop",
  payloadJson: `{"name":"sim","n":${seq}}`,
  hashHex: HASH(seq % 100),
  ...over,
});

/** 模拟一条 1..total 的审计链，按真实服务端语义响应 ListAudit。 */
function chain(total, calls) {
  return (req) => {
    calls?.push(req);
    if (req.descending) {
      const out = [];
      for (let s = total; s >= 1 && out.length < req.limit; s--) out.push(REC(s));
      return { records: out };
    }
    const after = Number(req.afterSeq ?? 0);
    const out = [];
    for (let s = after + 1; s <= total && out.length < req.limit; s++) out.push(REC(s));
    return { records: out };
  };
}

const rows = (root) => root.findAll((n) => n.className === "audit-row");
const seqs = (root) => rows(root).map((r) => r.getAttribute("data-seq"));
const details = (root) => root.findAll((n) => n.className === "audit-detail");
const action = (root, name) => byTag(root, "button").find((b) => b.getAttribute("data-action") === name);
const toggle = (root, seq) => byTag(root, "button").find((b) => b.getAttribute("data-action") === "toggle" && b.getAttribute("data-seq") === String(seq));
const verifyBox = (root) => root.find((n) => n.className === "verify-result");

// ---------- 纯函数 ----------

test("prettyJson：缩进展示且不改动任何 token（含超过 2^53 的整数与转义）", () => {
  const raw = '{"a":1,"big":12345678901234567890,"s":"x,y:{z}\\"q\\"","arr":[1,{"k":null}],"e":{},"ea":[]}';
  const p = prettyJson(raw);
  assert.equal(p.json, true);
  assert.equal(
    p.text,
    ['{', '  "a": 1,', '  "big": 12345678901234567890,', '  "s": "x,y:{z}\\"q\\"",', '  "arr": [', '    1,', '    {', '      "k": null', '    }', '  ],', '  "e": {},', '  "ea": []', '}'].join("\n"),
  );
  // 去掉空白后与原文完全一致（只改了空白）
  assert.equal(p.text.replace(/\s+(?=(?:[^"]*"[^"]*")*[^"]*$)/g, ""), raw);
  assert.equal(JSON.stringify(JSON.parse(p.text)), JSON.stringify(JSON.parse(raw)));
});

test("prettyJson：空与非法 JSON 的处理", () => {
  assert.deepEqual(prettyJson(""), { text: "", json: false });
  assert.deepEqual(prettyJson("   "), { text: "", json: false });
  assert.deepEqual(prettyJson(undefined), { text: "", json: false });
  assert.deepEqual(prettyJson("{oops"), { text: "{oops", json: false });
  assert.deepEqual(prettyJson('{"a":1}x'), { text: '{"a":1}x', json: false });
  assert.deepEqual(prettyJson("42"), { text: "42", json: true });
  assert.deepEqual(prettyJson('"hi"'), { text: '"hi"', json: true });
});

test("mapRecord：字段映射、缺省值与非法 seq", () => {
  const m = mapRecord(REC(7));
  assert.equal(m.seq, "7");
  assert.equal(m.time, formatTimeNs(TS(7)));
  assert.equal(m.actor, "user");
  assert.equal(m.action, "plugin.stop");
  assert.match(m.payload, /"name": "sim"/);
  assert.equal(m.payloadIsJson, true);
  assert.equal(m.hashShort, HASH(7).slice(0, 12));

  const bare = mapRecord({ seq: "1" });
  assert.equal(bare.actor, "—");
  assert.equal(bare.hashShort, "—");
  assert.equal(bare.payload, "（无负载）");
  assert.equal(bare.payloadEmpty, true);
  assert.equal(bare.time, "—");

  for (const bad of [{}, { seq: "0" }, { seq: "-1" }, { seq: "x" }, { seq: 1.5 }, null, []]) {
    assert.throws(() => mapRecord(bad), Error, JSON.stringify(bad));
  }
  assert.equal(mapRecord({ seq: 3 }).seq, "3"); // int64 也可能以数字出现
});

test("mapRecords：按 seq 倒序，并报告序号是否连续；缺失 records 是空列表", () => {
  const a = mapRecords({ records: [REC(3), REC(5), REC(4)] });
  assert.deepEqual(a.rows.map((r) => r.seq), ["5", "4", "3"]);
  assert.equal(a.continuous, true);
  assert.equal(mapRecords({ records: [REC(5), REC(3)] }).continuous, false);
  assert.deepEqual(mapRecords({}), { rows: [], continuous: true });
  assert.throws(() => mapRecords({ records: "x" }), Error);
  assert.throws(() => mapRecords(null), Error);
  // 大序号不丢精度
  assert.equal(mapRecords({ records: [REC("9007199254740993"), REC("9007199254740992")] }).continuous, true);
});

test("planPage：第 1 页降序取最新；后续页用升序窗口；越过链头返回 null", () => {
  assert.deepEqual(planPage(1, null), { req: { descending: true, limit: 50 }, hi: null, lo: null });
  const p2 = planPage(2, 120n);
  assert.deepEqual(p2.req, { afterSeq: "20", limit: 50, descending: false });
  assert.deepEqual([p2.hi, p2.lo], [70n, 20n]);
  const p3 = planPage(3, 120n);
  assert.deepEqual(p3.req, { afterSeq: "0", limit: 20, descending: false }); // 最后一页不满
  assert.equal(p3.lo, 0n);
  assert.equal(planPage(4, 120n), null);
  assert.equal(planPage(2, 50n), null); // 只有一页
  assert.equal(planPage(2, null), null); // 缺锚点
  assert.equal(planPage(0, 10n), null);
  assert.equal(planPage(1.5, 10n), null);
});

test("mapVerify：valid 只有明确为 true 才算通过；失败给出 failed_seq 与 reason", () => {
  const ok = mapVerify({ valid: true, recordCount: "12", tailSeq: "12", tailHashHex: HASH(12) });
  assert.deepEqual([ok.valid, ok.recordCount, ok.tailSeq, ok.tailHash], [true, "12", "12", HASH(12)]);
  // 空链：valid 为 true 但其他字段全部被省略
  const empty = mapVerify({ valid: true });
  assert.deepEqual([empty.valid, empty.recordCount, empty.tailHash], [true, "0", ""]);

  const bad = mapVerify({ failedSeq: "5", reason: "hash_mismatch" });
  assert.deepEqual([bad.valid, bad.failedSeq, bad.reason], [false, "5", "hash_mismatch"]);
  assert.equal(mapVerify({}).valid, false);
  assert.equal(mapVerify({ valid: "true" }).valid, false);
  assert.equal(mapVerify({ valid: 1 }).valid, false);
  // valid=true 却有记录而没有链尾哈希：响应不可信，抛错而不是显示通过
  assert.throws(() => mapVerify({ valid: true, recordCount: "3", tailSeq: "3" }), /链尾哈希/);
  for (const badRes of [null, "x", []]) assert.throws(() => mapVerify(badRes), Error);
});

// ---------- 渲染与翻页 ----------

test("render：最新在前展示第一页，请求为降序 limit=50；展示序号、时间、操作者、动作与哈希前缀", async () => {
  const { container } = mount();
  const calls = [];
  const t = makeCtx({ ListAudit: chain(120, calls) });
  await render(container, t.ctx);
  assert.deepEqual(calls[0], { descending: true, limit: PAGE_SIZE });
  assert.equal(rows(container).length, 50);
  assert.equal(seqs(container)[0], "120");
  assert.equal(seqs(container).at(-1), "71");
  const first = text(rows(container)[0]);
  assert.match(first, /120/);
  assert.match(first, new RegExp(formatTimeNs(TS(120))));
  assert.match(first, /plugin\.stop/);
  assert.match(first, new RegExp(HASH(20).slice(0, 12)));
  assert.match(text(container), /第 1 页/);
  assert.equal(action(container, "newer").hasAttribute("disabled"), true);
  assert.equal(action(container, "older").hasAttribute("disabled"), false);
});

test("翻页：较旧 / 较新 / 回到最新；用升序窗口，页内仍是最新在前，最后一页不满", async () => {
  const { container } = mount();
  const calls = [];
  const t = makeCtx({ ListAudit: chain(120, calls) });
  await render(container, t.ctx);

  action(container, "older").click();
  await settle();
  assert.deepEqual(calls[1], { afterSeq: "20", limit: 50, descending: false });
  assert.equal(seqs(container)[0], "70");
  assert.equal(seqs(container).at(-1), "21");
  assert.match(text(container), /第 2 页/);
  assert.equal(container.find((n) => n.className === "page-banner" && !n.hasAttribute("hidden") && n.textContent !== ""), null);

  action(container, "older").click();
  await settle();
  assert.deepEqual(calls[2], { afterSeq: "0", limit: 20, descending: false });
  assert.equal(rows(container).length, 20);
  assert.equal(seqs(container).at(-1), "1");
  assert.equal(action(container, "older").hasAttribute("disabled"), true, "到链头后不能再往旧翻");

  action(container, "newer").click();
  await settle();
  assert.equal(seqs(container)[0], "70");

  action(container, "latest").click();
  await settle();
  assert.deepEqual(calls.at(-1), { descending: true, limit: PAGE_SIZE });
  assert.equal(seqs(container)[0], "120");
});

test("翻页：恰好一页或更少时没有“较旧”；空链显示空态", async () => {
  const one = mount().container;
  await render(one, makeCtx({ ListAudit: chain(50) }).ctx);
  assert.equal(action(one, "older").hasAttribute("disabled"), true);
  const few = mount().container;
  await render(few, makeCtx({ ListAudit: chain(3) }).ctx);
  assert.equal(rows(few).length, 3);
  assert.equal(action(few, "older").hasAttribute("disabled"), true);

  const empty = mount().container;
  await render(empty, makeCtx({ ListAudit: {} }).ctx);
  assert.equal(rows(empty).length, 0);
  assert.match(text(empty), /审计日志里还没有记录/);
});

test("翻页：翻到旧页期间新写入的记录不会让页码错位（锚点固定在第 1 页的最大 seq）", async () => {
  const { container } = mount();
  let total = 120;
  const calls = [];
  const t = makeCtx({ ListAudit: (req) => chain(total, calls)(req) });
  await render(container, t.ctx);
  total = 130; // 翻页前又写了 10 条
  action(container, "older").click();
  await settle();
  // 窗口仍按 top=120 计算：seq 21..70
  assert.deepEqual(calls.at(-1), { afterSeq: "20", limit: 50, descending: false });
  assert.equal(seqs(container)[0], "70");
});

test("翻页：失败时停留在原页并显示横幅，不丢掉已加载的数据", async () => {
  const { container } = mount();
  let fail = false;
  const base = chain(120);
  const t = makeCtx({
    ListAudit: (req) => {
      if (fail) throw new ConnectError("internal", "读库失败");
      return base(req);
    },
  });
  await render(container, t.ctx);
  fail = true;
  action(container, "older").click();
  await settle();
  assert.match(text(container), /加载失败：读库失败/);
  assert.equal(seqs(container)[0], "120");
  assert.match(text(container), /第 1 页/);
  fail = false;
  action(container, "older").click(); // 恢复后同一操作可重试成功
  await settle();
  assert.equal(seqs(container)[0], "70");
});

test("翻页：第 1 页刷新在途时点“较旧”，刷新成功后仍然加载用户指定的页，不被旧页码覆盖", async () => {
  const { container } = mount();
  const gate = deferred();
  const base = chain(120);
  const t = makeCtx({
    ListAudit: async (req, n) => {
      if (n === 2) await gate.promise; // 事件触发的第 1 页刷新卡在途中
      return base(req);
    },
  });
  await render(container, t.ctx);
  t.fire({ kind: "haltChanged" });
  await settle();
  action(container, "older").click(); // 刷新在途时用户翻页
  gate.resolve();
  await settle();
  assert.match(text(container), /第 2 页/);
  assert.equal(seqs(container)[0], "70");
});

test("翻页：第 1 页刷新在途时点“较旧”，刷新失败后仍然加载用户指定的页，不退回旧页码", async () => {
  const { container } = mount();
  const gate = deferred();
  const base = chain(120);
  const t = makeCtx({
    ListAudit: async (req, n) => {
      if (n === 2) {
        await gate.promise;
        throw new ConnectError("unavailable", "无法连接内核");
      }
      return base(req);
    },
  });
  await render(container, t.ctx);
  t.fire({ kind: "haltChanged" });
  await settle();
  action(container, "older").click();
  gate.resolve();
  await settle();
  assert.match(text(container), /第 2 页/);
  assert.equal(seqs(container)[0], "70");
});

test("翻页：翻到第 3 页的请求在途时点“回到最新”，不被在途页码覆盖", async () => {
  const { container } = mount();
  const gate = deferred();
  const base = chain(200);
  const t = makeCtx({
    ListAudit: async (req, n) => {
      if (n === 3) await gate.promise; // 第 3 页的请求卡在途中
      return base(req);
    },
  });
  await render(container, t.ctx);
  action(container, "older").click();
  await settle();
  assert.match(text(container), /第 2 页/);
  action(container, "older").click(); // 第 3 页在途
  await settle();
  action(container, "latest").click(); // 在途期间回到最新
  gate.resolve();
  await settle();
  assert.match(text(container), /第 1 页/);
  assert.equal(seqs(container)[0], "200");
});

test("翻页：第 1 页的“较旧”以 planPage 为准，链头不足一页但记录缺口时不显示可点却报错的按钮", async () => {
  const { container } = mount();
  // 链头 seq=30，本页 30 条但最旧一条是 5（缺 1..4）：旧口径会认为还有更旧的页，planPage(2) 却无锚点窗口。
  const t = makeCtx({
    ListAudit: () => ({ records: Array.from({ length: 26 }, (_, i) => REC(30 - i)) }),
  });
  await render(container, t.ctx);
  assert.equal(action(container, "older").hasAttribute("disabled"), true);
});

test("记录不连续或条数与窗口不符时明确警告，而不是静默展示", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListAudit: (req) => {
      if (req.descending) return { records: [REC(10), REC(9), REC(7)] };
      return { records: [] };
    },
  });
  await render(container, t.ctx);
  assert.match(text(container), /序号不连续/);
  assert.match(text(container), /校验哈希链/);

  const c2 = mount().container;
  const t2 = makeCtx({
    ListAudit: (req) => {
      if (req.descending) return chain(120)(req);
      return { records: [REC(70), REC(69)] }; // 窗口应有 50 条
    },
  });
  await render(c2, t2.ctx);
  action(c2, "older").click();
  await settle();
  assert.match(text(c2), /本页应有 50 条记录，实际收到 2 条/);
});

test("render：首次加载失败交给错误边界，不显示成空日志；响应格式错误同理", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListAudit: () => {
      throw new ConnectError("unauthenticated", "缺少或错误的 Token");
    },
  });
  assert.equal(await mountSafe(container, (c) => render(c, t.ctx)), false);
  assert.match(text(container), /已停止工作/);
  assert.match(text(container), /缺少或错误的 Token/);
  assert.doesNotMatch(text(container), /还没有记录/);

  const c2 = mount().container;
  assert.equal(await mountSafe(c2, (c) => render(c, makeCtx({ ListAudit: { records: [{ seq: "x" }] } }).ctx)), false);
  assert.doesNotMatch(text(c2), /还没有记录/);
});

// ---------- 详情 ----------

test("详情：点击展开显示缩进的脱敏 JSON 与完整哈希，再点收起；展开状态在刷新后保留", async () => {
  const { container } = mount();
  const t = makeCtx({ ListAudit: chain(5) });
  await render(container, t.ctx);
  assert.equal(details(container).length, 0);
  toggle(container, 5).click();
  assert.equal(details(container).length, 1);
  const d = text(details(container)[0]);
  assert.match(d, /"name": "sim"/);
  assert.match(d, new RegExp(HASH(5)));
  assert.equal(toggle(container, 5).getAttribute("aria-expanded"), "true");

  t.fire({ kind: "haltChanged" });
  await settle();
  assert.equal(details(container).length, 1, "刷新后仍展开");

  toggle(container, 5).click();
  assert.equal(details(container).length, 0);
});

test("详情：非法 JSON 的负载按原文展示并说明；负载内容按纯文本，不当作 HTML", async () => {
  const { container } = mount();
  const evil = "<img src=x onerror=alert(1)>";
  const t = makeCtx({
    ListAudit: { records: [REC(2, { payloadJson: evil }), REC(1, { payloadJson: "" })] },
  });
  await render(container, t.ctx);
  toggle(container, 2).click();
  toggle(container, 1).click();
  assert.equal(container.findAll((n) => n.tagName === "IMG").length, 0);
  const [d2, d1] = details(container).map(text);
  assert.match(d2, /不是合法 JSON/);
  assert.match(d2, /<img src=x/);
  assert.match(d1, /（无负载）/);
  assert.doesNotMatch(d1, /不是合法 JSON/);
});

// ---------- 链校验 ----------

test("校验：通过时展示 valid、记录数、链尾序号与链尾哈希", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListAudit: chain(12),
    VerifyAudit: { valid: true, recordCount: "12", tailSeq: "12", tailHashHex: HASH(12) },
  });
  await render(container, t.ctx);
  assert.equal(verifyBox(container), null);
  action(container, "verify").click();
  await settle();
  assert.equal(t.count("VerifyAudit"), 1);
  const box = verifyBox(container);
  assert.equal(box.getAttribute("data-valid"), "true");
  const s = text(box);
  assert.match(s, /哈希链完整（valid = true）/);
  assert.match(s, /记录数12/);
  assert.match(s, /链尾序号12/);
  assert.match(s, new RegExp(HASH(12)));
  assert.doesNotMatch(s, /此后又有新记录写入/);
});

test("校验：未通过时展示 valid=false、首个出错 failed_seq 与 reason；缺字段也按未通过", async () => {
  const { container } = mount();
  let res = { failedSeq: "7", reason: "hash_mismatch" };
  const t = makeCtx({ ListAudit: chain(12), VerifyAudit: () => res });
  await render(container, t.ctx);
  action(container, "verify").click();
  await settle();
  let box = verifyBox(container);
  assert.equal(box.getAttribute("data-valid"), "false");
  assert.match(text(box), /校验未通过（valid = false）/);
  assert.match(text(box), /首个出错序号7/);
  assert.match(text(box), /hash_mismatch/);

  res = {}; // 零值全被省略：不能当作通过
  action(container, "verify").click();
  await settle();
  box = verifyBox(container);
  assert.equal(box.getAttribute("data-valid"), "false");
  assert.match(text(box), /内核未给出原因/);
});

test("校验：调用失败显示“校验未能完成”并给出后端文案，不显示通过；进行中按钮禁用且不重复请求", async () => {
  const { container } = mount();
  const gate = deferred();
  let fail = true;
  const t = makeCtx({
    ListAudit: chain(3),
    VerifyAudit: async () => {
      await gate.promise;
      if (fail) throw new ConnectError("internal", "读库失败");
      return { valid: true, recordCount: "3", tailSeq: "3", tailHashHex: HASH(3) };
    },
  });
  await render(container, t.ctx);
  action(container, "verify").click();
  await settle();
  assert.equal(action(container, "verify").hasAttribute("disabled"), true);
  assert.equal(verifyBox(container).getAttribute("data-valid"), "pending");
  action(container, "verify").click(); // 被禁用，无效
  gate.resolve();
  await settle();
  assert.equal(t.count("VerifyAudit"), 1);
  assert.equal(verifyBox(container).getAttribute("data-valid"), "error");
  assert.match(text(verifyBox(container)), /校验未能完成/);
  assert.match(text(verifyBox(container)), /读库失败/);
  assert.equal(action(container, "verify").hasAttribute("disabled"), false);

  fail = false;
  action(container, "verify").click();
  await settle();
  assert.equal(verifyBox(container).getAttribute("data-valid"), "true");
});

test("校验：重新校验开始时清掉旧结果；校验之后又有新记录时提示需要重新校验", async () => {
  const { container } = mount();
  let total = 12;
  const t = makeCtx({
    ListAudit: (req) => chain(total)(req),
    VerifyAudit: () => ({ valid: true, recordCount: "12", tailSeq: "12", tailHashHex: HASH(12) }),
  });
  await render(container, t.ctx);
  action(container, "verify").click();
  await settle();
  assert.doesNotMatch(text(verifyBox(container)), /此后又有新记录写入/);
  total = 15;
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  assert.match(text(verifyBox(container)), /此后又有新记录写入/);
});

test("校验：空链校验通过（省略 tail_seq）后又有新记录写入，同样提示需要重新校验", async () => {
  const { container } = mount();
  let total = 0;
  const t = makeCtx({
    ListAudit: (req) => (total === 0 ? {} : chain(total)(req)),
    VerifyAudit: { valid: true },
  });
  await render(container, t.ctx);
  action(container, "verify").click();
  await settle();
  assert.equal(verifyBox(container).getAttribute("data-valid"), "true");
  assert.doesNotMatch(text(verifyBox(container)), /此后又有新记录写入/);
  total = 2;
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  assert.match(text(verifyBox(container)), /此后又有新记录写入/);
});

test("校验：校验时刻使用可注入的时钟", async () => {
  const { container } = mount();
  const t = makeCtx({ ListAudit: chain(1), VerifyAudit: { valid: true, recordCount: "1", tailSeq: "1", tailHashHex: HASH(1) } });
  t.ctx.now = () => 1_700_000_000_000;
  await render(container, t.ctx);
  action(container, "verify").click();
  await settle();
  assert.match(text(verifyBox(container)), new RegExp(`校验时刻${formatTimeNs(TS(0))}`));
});

// ---------- 实时刷新 ----------

test("实时：第 1 页收到 pluginStateChanged / haltChanged / resync 时刷新，taskRun 不刷新", async () => {
  const { container } = mount();
  let total = 3;
  const t = makeCtx({ ListAudit: (req) => chain(total)(req) });
  await render(container, t.ctx);
  t.fire({ kind: "taskRun" });
  await settle();
  assert.equal(t.count("ListAudit"), 1);
  total = 4;
  t.fire({ kind: "haltChanged" });
  await settle();
  assert.equal(t.count("ListAudit"), 2);
  assert.equal(seqs(container)[0], "4");
  total = 5;
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  assert.equal(seqs(container)[0], "5");
  total = 6;
  t.fire({ kind: "resync", reason: "reconnected" });
  await settle();
  assert.equal(seqs(container)[0], "6");
});

test("实时：正在翻看旧页时事件不刷新（不打断阅读）；回到最新后恢复刷新", async () => {
  const { container } = mount();
  let total = 120;
  const t = makeCtx({ ListAudit: (req) => chain(total)(req) });
  await render(container, t.ctx);
  action(container, "older").click();
  await settle();
  const before = t.count("ListAudit");
  total = 121;
  t.fire({ kind: "haltChanged" });
  t.fire({ kind: "resync" });
  await settle();
  assert.equal(t.count("ListAudit"), before);
  action(container, "latest").click();
  await settle();
  assert.equal(seqs(container)[0], "121");
  total = 122;
  t.fire({ kind: "haltChanged" });
  await settle();
  assert.equal(seqs(container)[0], "122");
});

test("实时：刷新失败保留旧记录并显示横幅", async () => {
  const { container } = mount();
  let fail = false;
  const base = chain(3);
  const t = makeCtx({
    ListAudit: (req) => {
      if (fail) throw new ConnectError("unavailable", "无法连接内核");
      return base(req);
    },
  });
  await render(container, t.ctx);
  fail = true;
  t.fire({ kind: "haltChanged" });
  await settle();
  assert.match(text(container), /加载失败：无法连接内核/);
  assert.equal(rows(container).length, 3);
});

test("卸载：signal 取消后晚到的响应不再改写 DOM", async () => {
  const { container } = mount();
  const gate = deferred();
  const base = chain(3);
  const t = makeCtx({
    ListAudit: async (req, n) => {
      if (n === 1) return base(req);
      await gate.promise;
      return chain(9)(req);
    },
  });
  await render(container, t.ctx);
  t.fire({ kind: "haltChanged" });
  await settle();
  t.abort();
  gate.resolve();
  await settle();
  assert.equal(seqs(container)[0], "3");
});
