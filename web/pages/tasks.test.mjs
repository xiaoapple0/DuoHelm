// tasks.js 的离线单测：任务 / 运行记录映射、展开与空态 / 错误态、实时刷新与响应乱序保护。
import assert from "node:assert/strict";
import test from "node:test";

import { ConnectError } from "../lib/connect.js";
import { settle } from "../lib/fakedom.testutil.mjs";
import { formatTimeNs, mountSafe } from "../lib/ui.js";
import { RUN_LIMIT, mapRun, mapRuns, mapTask, mapTasks, render, runStatusLabel } from "./tasks.js";
import { byTag, deferred, makeCtx, mount, text } from "./pages.testutil.mjs";

const NS = (sec) => String(BigInt(sec) * 1_000_000_000n + 1_700_000_000_000_000_000n);
const T = (over = {}) => ({ id: "heartbeat", handler: "kernel.noop", enabled: true, triggerSummary: "每 30 秒", nextRunNs: NS(100), ...over });
const R = (over = {}) => ({ runId: "r1", scheduledForNs: NS(10), startedAtNs: NS(10), finishedAtNs: NS(12), status: "succeeded", ...over });

const items = (root) => root.findAll((n) => n.className === "task-item");
const item = (root, id) => items(root).find((n) => n.getAttribute("data-task") === id);
const head = (root, id) => byTag(root, "button").find((b) => b.getAttribute("data-action") === "toggle" && b.getAttribute("data-task") === id);
const runRows = (root) => root.findAll((n) => n.className === "run-row");

// ---------- 纯函数 ----------

test("mapTask：字段映射；enabled 缺省为 false；没有 next_run_ns 时区分未启用与无下一次触发", () => {
  const m = mapTask(T());
  assert.equal(m.id, "heartbeat");
  assert.equal(m.handler, "kernel.noop");
  assert.equal(m.enabled, true);
  assert.equal(m.triggerSummary, "每 30 秒");
  assert.equal(m.nextRun, formatTimeNs(NS(100)));

  const off = mapTask({ id: "x", handler: "h", triggerSummary: "一次性" });
  assert.equal(off.enabled, false);
  assert.equal(off.nextRun, "未启用");
  assert.equal(mapTask({ id: "x", enabled: true }).nextRun, "—");
  assert.equal(mapTask({ id: "x", enabled: true, nextRunNs: "0" }).nextRun, "—");
  assert.equal(mapTask({ id: "x", enabled: true, nextRunNs: "abc" }).nextRun, "—");
  assert.equal(mapTask({ id: "x" }).handler, "—");
  assert.equal(mapTask({ id: "x" }).triggerSummary, "—");
  assert.throws(() => mapTask(null), /非法条目/);
});

test("mapTasks：缺失 tasks 是空列表；格式错误抛错", () => {
  assert.deepEqual(mapTasks({}), []);
  assert.equal(mapTasks({ tasks: [T(), T({ id: "b" })] }).length, 2);
  for (const bad of [null, "x", [], { tasks: {} }, { tasks: [1] }]) assert.throws(() => mapTasks(bad), Error, JSON.stringify(bad));
});

test("runStatusLabel：五个已知状态与未知值原样展示", () => {
  assert.deepEqual(
    ["running", "succeeded", "failed", "skipped", "missed"].map(runStatusLabel),
    ["运行中", "成功", "失败", "已跳过", "已错过"],
  );
  assert.equal(runStatusLabel("brand-new"), "brand-new");
  assert.equal(runStatusLabel(""), "未知");
  assert.equal(runStatusLabel(undefined), "未知");
  assert.equal(runStatusLabel("toString"), "toString");
});

test("mapRun：起止时刻缺失的处理（running 无结束、skipped / missed 无开始）与耗时", () => {
  const ok = mapRun(R());
  assert.equal(ok.statusLabel, "成功");
  assert.equal(ok.startedAt, formatTimeNs(NS(10)));
  assert.equal(ok.finishedAt, formatTimeNs(NS(12)));
  assert.equal(ok.duration, "2.0 s");

  const running = mapRun(R({ status: "running", finishedAtNs: undefined }));
  assert.equal(running.finishedAt, "进行中");
  assert.equal(running.duration, "—");

  const skipped = mapRun({ runId: "r", scheduledForNs: NS(5), status: "skipped", reason: "全局急停中" });
  assert.equal(skipped.startedAt, "—");
  assert.equal(skipped.finishedAt, "—");
  assert.equal(skipped.duration, "—");
  assert.equal(skipped.reason, "全局急停中");
});

test("mapRuns：按计划时刻倒序（最新在前），非法时刻排最后，同值保持原顺序", () => {
  const res = {
    runs: [
      R({ runId: "old", scheduledForNs: NS(1) }),
      R({ runId: "new", scheduledForNs: NS(30) }),
      R({ runId: "bad", scheduledForNs: undefined }),
      R({ runId: "mid-a", scheduledForNs: NS(20) }),
      R({ runId: "mid-b", scheduledForNs: NS(20) }),
    ],
  };
  assert.deepEqual(mapRuns(res).map((r) => r.runId), ["new", "mid-a", "mid-b", "old", "bad"]);
  assert.deepEqual(mapRuns({}), []);
  assert.throws(() => mapRuns({ runs: 3 }), Error);
  assert.throws(() => mapRuns(null), Error);
});

// ---------- 渲染 ----------

test("render：列表展示 id、handler、启用状态、trigger_summary、next_run", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListTasks: { tasks: [T(), T({ id: "nightly", handler: "report", enabled: false, triggerSummary: "cron 0 3 * * *", nextRunNs: undefined })] },
  });
  await render(container, t.ctx);
  assert.equal(items(container).length, 2);
  const a = text(item(container, "heartbeat"));
  assert.match(a, /heartbeat/);
  assert.match(a, /已启用/);
  assert.match(a, /处理器 kernel\.noop/);
  assert.match(a, /触发 每 30 秒/);
  assert.match(a, new RegExp(`下次 ${formatTimeNs(NS(100))}`));
  const b = text(item(container, "nightly"));
  assert.match(b, /未启用/);
  assert.match(b, /下次 未启用/);
  assert.match(text(container), /共 2 个任务/);
  // 页面是只读的：没有任何写入类按钮（只有展开与刷新）
  const actions = byTag(container, "button").map((x) => x.getAttribute("data-action"));
  assert.deepEqual([...new Set(actions)].sort(), ["reload", "toggle"]);
});

test("render：空态与首次加载失败", async () => {
  const { container } = mount();
  await render(container, makeCtx({ ListTasks: {} }).ctx);
  assert.match(text(container), /没有注册任何任务/);

  const c2 = mount().container;
  const t = makeCtx({
    ListTasks: () => {
      throw new ConnectError("internal", "读库失败");
    },
  });
  assert.equal(await mountSafe(c2, (c) => render(c, t.ctx)), false);
  assert.match(text(c2), /已停止工作/);
  assert.match(text(c2), /读库失败/);
  assert.doesNotMatch(text(c2), /没有注册任何任务/);
});

test("展开：点击任务调用 ListTaskRuns（带 limit），倒序展示状态、原因与起止时刻；再点收起", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListTasks: { tasks: [T()] },
    ListTaskRuns: {
      runs: [
        R({ runId: "r2", scheduledForNs: NS(40), status: "failed", reason: "handler 返回错误" }),
        R({ runId: "r3", scheduledForNs: NS(50), status: "skipped", startedAtNs: undefined, finishedAtNs: undefined, reason: "全局急停中" }),
        R({ runId: "r1", scheduledForNs: NS(30) }),
      ],
    },
  });
  await render(container, t.ctx);
  assert.equal(runRows(container).length, 0);
  head(container, "heartbeat").click();
  await settle();
  const call = t.calls.find((c) => c.method === "ListTaskRuns");
  assert.deepEqual(call.req, { taskId: "heartbeat", limit: RUN_LIMIT });
  const rows = runRows(container);
  assert.equal(rows.length, 3);
  assert.deepEqual(rows.map((r) => r.getAttribute("data-status")), ["skipped", "failed", "succeeded"]);
  assert.match(text(rows[0]), /已跳过/);
  assert.match(text(rows[0]), /全局急停中/);
  assert.match(text(rows[1]), /handler 返回错误/);
  assert.equal(head(container, "heartbeat").getAttribute("aria-expanded"), "true");

  head(container, "heartbeat").click();
  await settle();
  assert.equal(runRows(container).length, 0);
  assert.equal(head(container, "heartbeat").getAttribute("aria-expanded"), "false");
});

test("展开：没有运行记录的空态；加载失败是错误态（不显示为空）；缓存为空时刷新失败也要提示", async () => {
  const { container } = mount();
  let fail = false;
  const t = makeCtx({
    ListTasks: { tasks: [T(), T({ id: "b" })] },
    ListTaskRuns: (req) => {
      if (fail && req.taskId === "b") throw new ConnectError("not_found", "任务不存在");
      if (fail) throw new ConnectError("unavailable", "内核未响应");
      return {};
    },
  });
  await render(container, t.ctx);
  head(container, "heartbeat").click();
  await settle();
  assert.match(text(item(container, "heartbeat")), /还没有运行记录/);

  // 已缓存“空”的任务再次加载失败：保留空态，同时明确提示刷新失败（不能悄悄显示成“没有记录”）
  fail = true;
  t.fire({ kind: "taskRun", event: { taskRun: { taskId: "heartbeat" } } });
  await settle();
  assert.match(text(item(container, "heartbeat")), /刷新失败：内核未响应/);

  // 从未成功加载过的任务：错误态，不是空态
  head(container, "b").click();
  await settle();
  const t2 = text(item(container, "b"));
  assert.match(t2, /加载运行记录失败：任务不存在/);
  assert.doesNotMatch(t2, /还没有运行记录/);
});

test("展开：加载中显示占位，完成后替换", async () => {
  const { container } = mount();
  const gate = deferred();
  const t = makeCtx({ ListTasks: { tasks: [T()] }, ListTaskRuns: async () => (await gate.promise, { runs: [R()] }) });
  await render(container, t.ctx);
  head(container, "heartbeat").click();
  await settle();
  assert.match(text(item(container, "heartbeat")), /正在加载运行记录/);
  gate.resolve();
  await settle();
  assert.equal(runRows(container).length, 1);
});

// ---------- 实时刷新 ----------

test("实时：taskRun 刷新任务列表，并只刷新该任务已展开的运行记录", async () => {
  const { container } = mount();
  let nextNs = NS(100);
  const runsFor = { heartbeat: [R({ runId: "a" })], nightly: [R({ runId: "n" })] };
  const t = makeCtx({
    ListTasks: () => ({ tasks: [T({ nextRunNs: nextNs }), T({ id: "nightly" })] }),
    ListTaskRuns: (req) => ({ runs: runsFor[req.taskId] }),
  });
  await render(container, t.ctx);
  head(container, "heartbeat").click();
  head(container, "nightly").click();
  await settle();
  assert.equal(t.count("ListTaskRuns"), 2);

  nextNs = NS(130);
  runsFor.heartbeat = [R({ runId: "b", scheduledForNs: NS(60) }), R({ runId: "a" })];
  t.fire({ kind: "taskRun", event: { taskRun: { taskId: "heartbeat", runId: "b", status: "succeeded" } } });
  await settle();
  assert.equal(t.count("ListTasks"), 2);
  assert.equal(t.count("ListTaskRuns"), 3, "只刷新 heartbeat 的运行记录");
  assert.equal(t.calls.at(-1).req.taskId, "heartbeat");
  assert.match(text(item(container, "heartbeat")), new RegExp(`下次 ${formatTimeNs(NS(130))}`));
  assert.equal(runRows(item(container, "heartbeat")).length, 2);

  // 未展开任务的事件只刷新列表
  t.fire({ kind: "taskRun", event: { taskRun: { taskId: "ghost" } } });
  await settle();
  assert.equal(t.count("ListTasks"), 3);
  assert.equal(t.count("ListTaskRuns"), 3);
});

test("实时：resync 刷新列表与全部已展开任务的运行记录；pluginStateChanged 与 haltChanged 不刷新", async () => {
  const { container } = mount();
  const t = makeCtx({ ListTasks: { tasks: [T(), T({ id: "b" })] }, ListTaskRuns: { runs: [R()] } });
  await render(container, t.ctx);
  head(container, "heartbeat").click();
  head(container, "b").click();
  await settle();
  t.fire({ kind: "pluginStateChanged" });
  t.fire({ kind: "haltChanged" });
  await settle();
  assert.equal(t.count("ListTasks"), 1);
  t.fire({ kind: "resync", reason: "eventsDropped" });
  await settle();
  assert.equal(t.count("ListTasks"), 2);
  assert.equal(t.count("ListTaskRuns"), 4);
});

test("实时：任务从列表中消失后自动收起并丢弃旧记录", async () => {
  const { container } = mount();
  let list = [T(), T({ id: "b" })];
  const t = makeCtx({ ListTasks: () => ({ tasks: list }), ListTaskRuns: { runs: [R()] } });
  await render(container, t.ctx);
  head(container, "b").click();
  await settle();
  assert.equal(runRows(container).length, 1);
  list = [T()];
  t.fire({ kind: "resync" });
  await settle();
  assert.equal(item(container, "b"), undefined);
  assert.equal(runRows(container).length, 0);
});

test("乱序保护：较早发起、较晚返回的运行记录响应不得覆盖较新的", async () => {
  const { container } = mount();
  const gates = [deferred(), deferred()];
  const t = makeCtx({
    ListTasks: { tasks: [T()] },
    ListTaskRuns: async (_req, n) => {
      await gates[n - 1].promise;
      return { runs: [R({ runId: `call-${n}`, reason: `第 ${n} 次请求` })] };
    },
  });
  await render(container, t.ctx);
  head(container, "heartbeat").click();
  await settle();
  t.fire({ kind: "taskRun", event: { taskRun: { taskId: "heartbeat" } } });
  await settle();
  assert.equal(t.count("ListTaskRuns"), 2);
  gates[1].resolve(); // 后发起的先返回
  await settle();
  gates[0].resolve(); // 先发起的后返回，必须被丢弃
  await settle();
  assert.match(text(item(container, "heartbeat")), /第 2 次请求/);
  assert.doesNotMatch(text(item(container, "heartbeat")), /第 1 次请求/);
});

test("实时：刷新运行记录失败时保留旧记录并提示", async () => {
  const { container } = mount();
  let fail = false;
  const t = makeCtx({
    ListTasks: { tasks: [T()] },
    ListTaskRuns: () => {
      if (fail) throw new ConnectError("unavailable", "内核未响应");
      return { runs: [R({ reason: "旧记录" })] };
    },
  });
  await render(container, t.ctx);
  head(container, "heartbeat").click();
  await settle();
  fail = true;
  t.fire({ kind: "taskRun", event: { taskRun: { taskId: "heartbeat" } } });
  await settle();
  const s = text(item(container, "heartbeat"));
  assert.match(s, /旧记录/);
  assert.match(s, /刷新失败：内核未响应/);
});

test("卸载：signal 取消后晚到的响应不再改写 DOM", async () => {
  const { container } = mount();
  const gate = deferred();
  const t = makeCtx({
    ListTasks: { tasks: [T()] },
    ListTaskRuns: async () => (await gate.promise, { runs: [R()] }),
  });
  await render(container, t.ctx);
  head(container, "heartbeat").click();
  await settle();
  t.abort();
  gate.resolve();
  await settle();
  assert.equal(runRows(container).length, 0);
});

test("文本按纯文本展示，不当作 HTML", async () => {
  const { container } = mount();
  const evil = "<script>alert(1)</script>";
  const t = makeCtx({ ListTasks: { tasks: [T({ id: "x", handler: evil })] }, ListTaskRuns: { runs: [R({ reason: evil })] } });
  await render(container, t.ctx);
  head(container, "x").click();
  await settle();
  assert.equal(container.findAll((n) => n.tagName === "SCRIPT").length, 0);
  assert.match(text(container), /<script>alert\(1\)<\/script>/);
});
