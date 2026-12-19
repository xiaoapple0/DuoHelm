// app.js 的离线单测：状态机转换、状态栏展示数据、急停 / 解除交互、错误边界与状态栏隔离、轮询与路由。
// 全部经注入的假 call / 假事件流 / 假时钟 / 假 DOM 驱动，不访问网络、不依赖真实 sleep。
import assert from "node:assert/strict";
import test from "node:test";

import {
  CALL_TIMEOUT_MS,
  HALTED_TEXT,
  PAGES,
  POLL_MS,
  REASON_MAX_BYTES,
  REQUIRED_IDS,
  connectionOf,
  createApp,
  initialState,
  normalizeHalt,
  reduce,
  routeFromHash,
  viewModel,
} from "../app.js";
import { ConnectError } from "./connect.js";
import { FakeDocument, FakeEvent, FakeWindow, buildShell, settle } from "./fakedom.testutil.mjs";

// ---------- 测试替身 ----------

class FakeClock {
  timers = new Map();
  #id = 0;
  setTimeout(fn, ms) {
    this.timers.set(++this.#id, { fn, ms });
    return this.#id;
  }
  clearTimeout(id) {
    this.timers.delete(id);
  }
  /** 触发当前所有待处理定时器一次。 */
  async fireAll() {
    const due = [...this.timers.entries()];
    for (const [id, t] of due) {
      this.timers.delete(id);
      t.fn();
    }
    await settle();
  }
}

const HALT_OFF = {};
const haltOn = (extra = {}) => ({ halted: true, sinceNs: "1790000000000000000", reason: "手动", byClient: "web", ...extra });
const status = (over = {}) => ({
  kernelVersion: "v0.3.0",
  apiVersion: 1,
  halt: HALT_OFF,
  plugins: { active: 2, off: 1 },
  taskCount: 3,
  ...over,
});

/** 可脚本化的假 call：handlers[method] 是函数或固定响应；记录每次调用。 */
function makeCall(handlers) {
  const calls = [];
  const fn = async (method, req, opts) => {
    calls.push({ method, req, opts });
    const h = handlers[method];
    if (h === undefined) throw new ConnectError("unimplemented", `未脚本化的方法 ${method}`);
    return typeof h === "function" ? h(req, calls.filter((c) => c.method === method).length) : h;
  };
  fn.calls = calls;
  fn.count = (m) => calls.filter((c) => c.method === m).length;
  return fn;
}

function makeWatch() {
  const w = { stopped: false };
  const fn = (opts) => {
    w.opts = opts;
    w.started = (w.started ?? 0) + 1;
    const done = new Promise((resolve) => {
      opts.signal.addEventListener("abort", () => {
        w.stopped = true;
        resolve();
      });
    });
    return { stop() {}, done };
  };
  fn.w = w;
  return fn;
}

/** 默认探测结果为本机模式（不裁剪）；远程模式用例传入自己的 probe。 */
const LOCAL_PROBE = async () => ({ kind: "local" });

function setup(handlers, { pages, confirm, ...extra } = {}) {
  const doc = new FakeDocument();
  buildShell(doc, REQUIRED_IDS);
  const win = new FakeWindow();
  const call = makeCall(handlers);
  const watch = makeWatch();
  const clock = new FakeClock();
  const app = createApp({ doc, win, call, watch, clock, pages, confirm, storage: undefined, probe: LOCAL_PROBE, ...extra });
  const el = (id) => doc.getElementById(id);
  return { doc, win, call, watch, w: watch.w, clock, app, el };
}

async function started(handlers, opts) {
  const s = setup(handlers, opts);
  await s.app.start();
  await settle();
  return s;
}

// ---------- 状态机 ----------

test("connectionOf：事件流状态与一元调用结果合成连接状态", () => {
  const cases = [
    [{ watch: "connecting", api: "unknown" }, "connecting"],
    [{ watch: "connected", api: "unknown" }, "connected"],
    [{ watch: "connected", api: "ok" }, "connected"],
    [{ watch: "reconnecting", api: "ok" }, "reconnecting"],
    [{ watch: "failed", api: "ok" }, "unreachable"],
    [{ watch: "stopped", api: "ok" }, "unreachable"],
    [{ watch: "connected", api: "failed" }, "unreachable"], // GetStatus 失败优先于仍“连着”的事件流
    [{ watch: "reconnecting", api: "failed" }, "unreachable"],
  ];
  for (const [patch, want] of cases) {
    assert.equal(connectionOf({ ...initialState(), ...patch }), want, JSON.stringify(patch));
  }
});

test("reduce：watch / snapshot / snapshotFailed / halt 转换；不修改旧状态", () => {
  const s0 = initialState();
  const s1 = reduce(s0, { type: "watch", status: "connected" });
  assert.equal(s0.watch, "connecting");
  assert.equal(s1.watch, "connected");

  const s2 = reduce(s1, { type: "snapshot", res: status({ halt: haltOn() }), keepHalt: false });
  assert.equal(s2.api, "ok");
  assert.equal(s2.kernelVersion, "v0.3.0");
  assert.deepEqual(s2.plugins, { off: 1, starting: 0, active: 2, paused: 0, failed: 0, incompatible: 0 });
  assert.equal(s2.halt.halted, true);

  // keepHalt：保留当前急停状态，其余字段照常更新
  const s3 = reduce(s2, { type: "snapshot", res: status({ halt: HALT_OFF, kernelVersion: "v0.4.0" }), keepHalt: true });
  assert.equal(s3.halt.halted, true);
  assert.equal(s3.kernelVersion, "v0.4.0");

  const s4 = reduce(s3, { type: "snapshotFailed" });
  assert.equal(s4.api, "failed");
  assert.equal(s4.halt.halted, true, "失败不清空最后一次已知的急停状态");

  const s5 = reduce(s4, { type: "halt", halt: HALT_OFF });
  assert.equal(s5.halt.halted, false);
  assert.equal(reduce(s5, { type: "unknown-action" }), s5);
});

test("normalizeHalt：缺失 / 非对象是未知（null），零值字段是未急停", () => {
  assert.equal(normalizeHalt(undefined), null);
  assert.equal(normalizeHalt("x"), null);
  assert.equal(normalizeHalt([]), null);
  assert.deepEqual(normalizeHalt({}), { halted: false, sinceNs: null, reason: "", byClient: "" });
  assert.equal(normalizeHalt({ halted: "true" }).halted, false, "只有布尔 true 才算急停");
  assert.equal(normalizeHalt({ halted: true, sinceNs: "5" }).sinceNs, "5");
});

test("snapshot 缺 halt 字段时急停状态是未知而不是未急停", () => {
  const s = reduce(initialState(), { type: "snapshot", res: { kernelVersion: "v1" }, keepHalt: false });
  assert.equal(s.halt, null);
  assert.equal(viewModel({ ...s, watch: "connected" }).mode, "unknown");
});

// ---------- 展示数据 ----------

test("viewModel：连接文案是 已连接 / 正在重连 / 内核未响应", () => {
  const label = (patch) => viewModel({ ...initialState(), ...patch }).connLabel;
  assert.equal(label({ watch: "connected", api: "ok" }), "已连接");
  assert.equal(label({ watch: "reconnecting" }), "正在重连");
  assert.equal(label({ watch: "connected", api: "failed" }), "内核未响应");
});

test("viewModel：已急停显示固定文字，按钮变为解除；详情含时间、来源与原因", () => {
  const vm = viewModel({
    ...initialState(),
    watch: "connected",
    api: "ok",
    halt: normalizeHalt(haltOn({ reason: "行情异常", byClient: "cli" })),
  });
  assert.equal(vm.badge, HALTED_TEXT);
  assert.equal(HALTED_TEXT, "已急停 HALTED");
  assert.equal(vm.mode, "halted");
  assert.deepEqual(vm.button, { action: "resume", label: "解除急停", disabled: false, why: "" });
  assert.equal(vm.showReason, false);
  assert.match(vm.detail, /来自 cli/);
  assert.match(vm.detail, /原因：行情异常/);
  assert.match(vm.title, /已急停 HALTED/);
});

test("viewModel：急停显示 fail-closed——未知与失联时不显示成“未急停”", () => {
  const base = { ...initialState(), watch: "connected", api: "ok" };
  assert.equal(viewModel({ ...base, halt: null }).badge, "急停状态未知");
  assert.equal(viewModel({ ...base, halt: normalizeHalt({}) }).badge, "未急停");
  // 内核失联：最后一次读到“未急停”已不可信
  const lostRunning = viewModel({ ...base, api: "failed", halt: normalizeHalt({}) });
  assert.equal(lostRunning.mode, "unknown");
  assert.equal(lostRunning.badge, "急停状态未知");
  // 内核失联：最后一次读到“已急停”继续显示已急停，并标注可能过期
  const lostHalted = viewModel({ ...base, api: "failed", halt: normalizeHalt(haltOn()) });
  assert.equal(lostHalted.badge, HALTED_TEXT);
  assert.match(lostHalted.detail, /可能已过期/);
  // 未知时急停按钮仍然可用
  assert.equal(viewModel({ ...base, halt: null }).button.disabled, false);
  assert.equal(viewModel({ ...base, halt: null }).button.action, "halt");
});

test("viewModel：操作进行中按钮禁用；插件计数文案", () => {
  const base = { ...initialState(), watch: "connected", api: "ok", halt: normalizeHalt({}) };
  assert.equal(viewModel({ ...base, busy: "halting" }).button.disabled, true);
  assert.equal(viewModel({ ...base, busy: "resuming" }).button.action, "resume");
  assert.equal(viewModel(base).pluginsText, "插件 —");
  const p = viewModel({ ...base, plugins: { off: 1, starting: 0, active: 2, paused: 1, failed: 1, incompatible: 1 } });
  assert.equal(p.pluginsText, "插件 2/6 活跃 · 2 异常");
  assert.match(p.pluginsTitle, /失败 1/);
});

// ---------- 装配：状态栏 ----------

test("start：拉取快照并渲染状态栏；事件流以全部主题订阅且带取消信号", async () => {
  const s = await started({ GetStatus: status() });
  assert.equal(s.call.count("GetStatus"), 1);
  assert.equal(s.call.calls[0].opts.timeoutMs, CALL_TIMEOUT_MS);
  assert.equal(s.el("status-version").textContent, "内核 v0.3.0");
  assert.equal(s.el("status-plugins").textContent, "插件 2/3 活跃");
  assert.equal(s.el("status-halt").textContent, "未急停");
  assert.equal(s.el("statusbar").getAttribute("data-halt"), "running");
  assert.equal(s.el("halt-button").textContent, "急停");
  assert.deepEqual(s.w.opts.topicPrefixes, []);
  assert.equal(s.w.opts.signal.aborted, false);

  s.w.opts.onStatusChange("connected");
  assert.equal(s.el("status-conn-text").textContent, "已连接");
  assert.equal(s.el("status-conn").getAttribute("data-state"), "connected");
  s.w.opts.onStatusChange("reconnecting", { delayMs: 1000 });
  assert.equal(s.el("status-conn-text").textContent, "正在重连");
  s.w.opts.onStatusChange("failed");
  assert.equal(s.el("status-conn-text").textContent, "内核未响应");
});

test("start：GetStatus 失败显示内核未响应与急停未知；定时轮询恢复后回到已连接", async () => {
  let fail = true;
  const s = await started({
    GetStatus: () => {
      if (fail) throw new ConnectError("unavailable", "拒绝连接");
      return status();
    },
  });
  s.w.opts.onStatusChange("connected");
  assert.equal(s.el("status-conn-text").textContent, "内核未响应");
  assert.equal(s.el("status-halt").textContent, "急停状态未知");
  assert.equal(s.el("status-version").textContent, "内核 —");

  assert.equal([...s.clock.timers.values()].filter((t) => t.ms === POLL_MS).length, 1, "已安排下一次轮询");
  fail = false;
  await s.clock.fireAll();
  assert.equal(s.call.count("GetStatus"), 2);
  assert.equal(s.el("status-conn-text").textContent, "已连接");
  assert.equal(s.el("status-halt").textContent, "未急停");
});

test("事件：pluginStateChanged 与重同步触发刷新（并发请求合并），haltChanged 直接采纳", async () => {
  const s = await started({ GetStatus: status() });
  assert.equal(s.call.count("GetStatus"), 1);

  s.w.opts.onEvent({ pluginStateChanged: { name: "x" } });
  s.w.opts.onResync({ reason: "reconnected" });
  s.w.opts.onResync({ reason: "eventsDropped", dropped: 3 });
  await settle();
  // 第一次刷新进行中到达的两次请求合并成一次追加刷新
  assert.equal(s.call.count("GetStatus"), 3);

  const before = s.call.count("GetStatus");
  s.w.opts.onEvent({ haltChanged: { halt: haltOn({ reason: "其他客户端急停" }) } });
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);
  assert.equal(s.el("halt-button").textContent, "解除急停");
  assert.equal(s.call.count("GetStatus"), before, "haltChanged 带完整状态时不必再拉快照");

  s.w.opts.onEvent({ taskRun: { taskId: "t" } });
  await settle();
  assert.equal(s.call.count("GetStatus"), before, "与状态栏无关的事件不触发刷新");
});

test("过期快照不得把刚确认的急停改回未急停", async () => {
  let release;
  const s = await started({
    // 第 1 次：初始快照；第 2 次：挂起的旧快照（内核尚未急停）；第 3 次起：追加刷新，故意一直挂起，
    // 这样断言时看到的只可能是“旧快照晚到之后”的状态，不会被追加刷新的结果掩盖
    GetStatus: (_req, n) =>
      n === 1 ? status() : n === 2 ? new Promise((res) => (release = () => res(status({ halt: HALT_OFF })))) : new Promise(() => {}),
    Halt: { halt: haltOn() },
  });
  s.app.refresh(); // 第 2 次 GetStatus 挂起：此刻内核还没急停
  await settle();
  s.el("halt-button").click(); // 急停成功
  await settle();
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);

  release(); // 旧快照（急停之前发出）晚到
  await settle();
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT, "旧快照的 halt 字段必须被丢弃");
  assert.equal(s.call.count("GetStatus"), 3, "发现快照过期后追加一次刷新");
});

// ---------- 装配：急停 ----------

test("急停：点击立即调用 Halt（不弹确认），成功后高亮并切换为解除，清空原因", async () => {
  let dialogs = 0;
  const s = await started(
    { GetStatus: status(), Halt: { halt: haltOn({ reason: "观察到异常" }) } },
    { confirm: async () => (dialogs++, { confirmed: true, value: "" }) },
  );
  s.el("halt-reason").value = "  观察到异常\n";
  s.el("halt-button").click();
  await settle();

  const halts = s.call.calls.filter((c) => c.method === "Halt");
  assert.equal(halts.length, 1);
  assert.deepEqual(halts[0].req, { reason: "观察到异常" });
  assert.equal(dialogs, 0, "急停不需要确认");
  assert.equal(s.el("status-halt").textContent, "已急停 HALTED");
  assert.equal(s.el("statusbar").getAttribute("data-halt"), "halted");
  assert.equal(s.el("halt-button").textContent, "解除急停");
  assert.equal(s.el("halt-button").getAttribute("data-action"), "resume");
  assert.equal(s.el("halt-reason").hasAttribute("hidden"), true);
  assert.equal(s.el("halt-reason").value, "");
  assert.equal(s.doc.title, "已急停 HALTED · DuoHelm");
  assert.equal(s.app.getState().busy, null);
});

test("急停：不填原因时请求体不带 reason", async () => {
  const s = await started({ GetStatus: status(), Halt: { halt: haltOn() } });
  s.el("halt-button").click();
  await settle();
  assert.deepEqual(s.call.calls.find((c) => c.method === "Halt").req, {});
});

test("急停：过长原因按 UTF-8 字节截断后仍然提交，不会因超限被拒而急停失败", async () => {
  const s = await started({ GetStatus: status(), Halt: (req) => ({ halt: haltOn({ reason: req.reason }) }) });
  s.el("halt-reason").value = "停".repeat(200); // 600 字节
  s.el("halt-button").click();
  await settle();
  const sent = s.call.calls.find((c) => c.method === "Halt").req.reason;
  assert.ok(new TextEncoder().encode(sent).length <= REASON_MAX_BYTES);
  assert.ok(sent.length > 0);
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);
  assert.match(s.el("status-notice").textContent, /已截断/);
});

test("急停：失败时显示服务端错误文案、不显示已急停，并重新拉取真实状态", async () => {
  const s = await started({
    GetStatus: status(),
    Halt: () => {
      throw new ConnectError("internal", "审计写入失败");
    },
  });
  s.el("halt-button").click();
  await settle();
  assert.match(s.el("status-notice").textContent, /急停失败：审计写入失败/);
  assert.equal(s.el("status-notice").hasAttribute("hidden"), false);
  assert.equal(s.el("status-halt").textContent, "未急停");
  assert.equal(s.el("halt-button").textContent, "急停", "失败后按钮恢复，可以立即重试");
  assert.equal(s.el("halt-button").hasAttribute("disabled"), false);
  assert.equal(s.call.count("GetStatus"), 2, "失败后重新拉取快照");
});

test("急停：内核响应的状态不是已急停时按失败处理（fail-closed）", async () => {
  const s = await started({ GetStatus: status(), Halt: { halt: {} } });
  s.el("halt-button").click();
  await settle();
  assert.match(s.el("status-notice").textContent, /急停失败/);
  assert.notEqual(s.el("status-halt").textContent, HALTED_TEXT);
});

test("急停：进行中重复点击不会重复发请求，按钮显示处理中", async () => {
  let release;
  const s = await started({
    GetStatus: status(),
    Halt: () => new Promise((res) => (release = () => res({ halt: haltOn() }))),
  });
  s.el("halt-button").click();
  await settle();
  assert.equal(s.el("halt-button").hasAttribute("disabled"), true);
  assert.equal(s.el("halt-button").textContent, "正在急停…");
  s.app.els["halt-button"].dispatchEvent(new FakeEvent("click")); // 绕过 disabled 的第二次点击
  await settle();
  assert.equal(s.call.count("Halt"), 1);
  release();
  await settle();
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);
});

// ---------- 装配：解除急停 ----------

async function haltedApp(extra = {}) {
  const s = await started({ GetStatus: status({ halt: haltOn() }), ...extra });
  assert.equal(s.el("halt-button").getAttribute("data-action"), "resume");
  return s;
}
const dialogOf = (s) => s.doc.body.find((n) => n.className === "modal-backdrop")?.children[0] ?? null;
const act = (root, a) => root.find((n) => n.getAttribute("data-action") === a);

test("解除：点击先弹二次确认，取消则不调用 Resume 且保持急停", async () => {
  const s = await haltedApp({ Resume: { halt: {} } });
  s.el("halt-button").click();
  await settle();
  const dialog = dialogOf(s);
  assert.ok(dialog, "必须弹出确认框");
  assert.equal(dialog.getAttribute("role"), "dialog");
  assert.equal(s.call.count("Resume"), 0, "确认之前不得调用 Resume");

  act(dialog, "cancel").click();
  await settle();
  assert.equal(s.call.count("Resume"), 0);
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);
  assert.equal(dialogOf(s), null);
});

test("解除：ESC 等同取消", async () => {
  const s = await haltedApp({ Resume: { halt: {} } });
  s.el("halt-button").click();
  await settle();
  s.doc.activeElement.dispatchEvent(new FakeEvent("keydown", { key: "Escape" }));
  await settle();
  assert.equal(s.call.count("Resume"), 0);
  assert.equal(dialogOf(s), null);
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);
});

test("解除：确认后带原因调用 Resume，成功后恢复为未急停", async () => {
  const s = await haltedApp({ Resume: { halt: {} } });
  s.el("halt-button").click();
  await settle();
  const dialog = dialogOf(s);
  dialog.find((n) => n.tagName === "INPUT").value = " 已排查 ";
  act(dialog, "confirm").click();
  await settle();

  const resumes = s.call.calls.filter((c) => c.method === "Resume");
  assert.equal(resumes.length, 1);
  assert.deepEqual(resumes[0].req, { reason: "已排查" });
  assert.equal(s.el("status-halt").textContent, "未急停");
  assert.equal(s.el("halt-button").textContent, "急停");
  assert.equal(s.el("statusbar").getAttribute("data-halt"), "running");
  assert.equal(s.doc.title, "DuoHelm");
});

test("解除：失败时仍显示已急停并给出错误文案；响应仍是急停也按失败处理", async () => {
  let s = await haltedApp({
    Resume: () => {
      throw new ConnectError("failed_precondition", "审计链异常");
    },
  });
  s.el("halt-button").click();
  await settle();
  act(dialogOf(s), "confirm").click();
  await settle();
  assert.match(s.el("status-notice").textContent, /解除急停失败：审计链异常/);
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);

  s = await haltedApp({ Resume: { halt: haltOn() } });
  s.el("halt-button").click();
  await settle();
  act(dialogOf(s), "confirm").click();
  await settle();
  assert.match(s.el("status-notice").textContent, /解除急停失败/);
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);
});

// ---------- 错误边界与状态栏隔离 ----------

test("页面渲染抛错只影响页面区域：状态栏照常更新，急停仍然可用", async () => {
  const pages = [
    {
      id: "boom",
      title: "坏页",
      render() {
        throw new Error("页面崩溃");
      },
    },
  ];
  const s = await started({ GetStatus: status(), Halt: { halt: haltOn() } }, { pages });
  assert.match(s.el("view").textContent, /已停止工作/);
  assert.match(s.el("view").textContent, /页面崩溃/);

  // 状态栏仍随快照 / 事件更新
  assert.equal(s.el("status-version").textContent, "内核 v0.3.0");
  s.w.opts.onStatusChange("connected");
  assert.equal(s.el("status-conn-text").textContent, "已连接");

  // 急停仍然可用
  s.el("halt-button").click();
  await settle();
  assert.equal(s.call.count("Halt"), 1);
  assert.equal(s.el("status-halt").textContent, HALTED_TEXT);
});

test("页面重试：修复后点击重试恢复页面，状态栏不受影响", async () => {
  let broken = true;
  const pages = [
    {
      id: "flaky",
      title: "不稳定",
      render(c) {
        if (broken) throw new Error("暂时故障");
        c.textContent = "正常内容";
      },
    },
  ];
  const s = await started({ GetStatus: status() }, { pages });
  broken = false;
  act(s.el("view"), "retry").click();
  await settle();
  assert.equal(s.el("view").textContent, "正常内容");
  assert.equal(s.el("status-halt").textContent, "未急停");
});

test("状态栏渲染本身出错也不外抛（不会中断事件处理）", async () => {
  const s = await started({ GetStatus: status() });
  s.el("status-version").setAttribute = () => {};
  Object.defineProperty(s.el("status-version"), "textContent", {
    set() {
      throw new Error("渲染坏了");
    },
    get() {
      return "";
    },
  });
  const origError = console.error;
  console.error = () => {};
  try {
    assert.doesNotThrow(() => s.w.opts.onStatusChange("connected"));
  } finally {
    console.error = origError;
  }
});

// ---------- 路由与生命周期 ----------

test("routeFromHash：已知路由命中，未知 / 畸形回到首页", () => {
  assert.equal(routeFromHash("#/tasks", PAGES), "tasks");
  assert.equal(routeFromHash("#/audit", PAGES), "audit");
  for (const bad of ["", "#", "#/", "#/nope", "#/tasks/extra", "#/Tasks", undefined, "#/../x"]) {
    assert.equal(routeFromHash(bad, PAGES), PAGES[0].id, String(bad));
  }
});

test("导航：按页面表渲染链接，hash 变化切换页面并标记当前项", async () => {
  const rendered = [];
  const pages = ["a", "b"].map((id) => ({
    id,
    title: id.toUpperCase(),
    render(c) {
      rendered.push(id);
      c.textContent = `页面 ${id}`;
    },
  }));
  const s = await started({ GetStatus: status() }, { pages });
  const links = s.el("nav-list").findAll((n) => n.tagName === "A");
  assert.deepEqual(links.map((a) => a.getAttribute("href")), ["#/a", "#/b"]);
  assert.equal(links[0].getAttribute("aria-current"), "page");
  assert.equal(s.el("view").textContent, "页面 a");

  s.win.navigate("#/b");
  await settle();
  assert.equal(s.el("view").textContent, "页面 b");
  assert.equal(links[0].hasAttribute("aria-current"), false);
  assert.equal(links[1].getAttribute("aria-current"), "page");
  assert.deepEqual(rendered, ["a", "b"]);
});

test("主题切换按钮循环偏好并写入 localStorage", async () => {
  const doc = new FakeDocument();
  buildShell(doc, REQUIRED_IDS);
  const store = new Map();
  const storage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v) };
  const app = createApp({ doc, win: new FakeWindow(), call: makeCall({ GetStatus: status() }), watch: makeWatch(), clock: new FakeClock(), storage, probe: LOCAL_PROBE });
  await app.start();
  const toggle = doc.getElementById("theme-toggle");
  assert.equal(toggle.textContent, "主题：跟随系统");
  toggle.click();
  assert.equal(doc.documentElement.getAttribute("data-theme"), "light");
  assert.equal(store.get("duohelm.theme"), "light");
  toggle.click();
  assert.equal(doc.documentElement.getAttribute("data-theme"), "dark");
  assert.equal(toggle.textContent, "主题：深色");
  await app.stop();
});

test("缺少必需元素时 createApp 直接报错（不静默降级）", () => {
  const doc = new FakeDocument();
  buildShell(doc, REQUIRED_IDS.filter((id) => id !== "halt-button"));
  assert.throws(() => createApp({ doc, win: new FakeWindow() }), /halt-button/);
});

test("stop：取消在途 GetStatus，晚到的响应不再改写状态栏", async () => {
  let release;
  const pending = new Promise((r) => (release = r));
  const s = setup({ GetStatus: (_req, n) => (n === 1 ? pending : status({ halt: haltOn() })) });
  const startedP = s.app.start();
  await settle();
  const first = s.call.calls.find((c) => c.method === "GetStatus");
  assert.ok(first.opts.signal, "GetStatus 必须带取消信号");
  assert.equal(first.opts.signal.aborted, false);
  const before = s.el("status-halt").textContent;
  await s.app.stop();
  assert.equal(first.opts.signal.aborted, true, "stop() 必须取消在途 GetStatus");
  release(status({ halt: haltOn() })); // 假 call 忽略 signal，模拟晚到响应
  await startedP;
  await settle();
  assert.equal(s.el("status-halt").textContent, before, "停止后晚到的快照不得改写状态栏");
  assert.equal(s.app.getState().api, "unknown");
  assert.equal(s.call.count("GetStatus"), 1, "停止后不再继续刷新");
  assert.equal(s.clock.timers.size, 0, "停止后不再安排轮询");
});

test("stop：在途 GetStatus 以取消失败收尾时不记为“内核未响应”", async () => {
  let rejectIt;
  const pending = new Promise((_res, rej) => (rejectIt = rej));
  const s = setup({ GetStatus: () => pending });
  const startedP = s.app.start();
  await settle();
  await s.app.stop();
  rejectIt(new ConnectError("canceled", "调用已取消"));
  await startedP;
  await settle();
  assert.equal(s.app.getState().api, "unknown");
});

test("解除：原因过长被截断时同样提示已截断（与急停一致）", async () => {
  const s = await haltedApp({ Resume: { halt: {} } });
  s.el("halt-button").click();
  await settle();
  const dialog = dialogOf(s);
  dialog.find((n) => n.tagName === "INPUT").value = "停".repeat(200);
  act(dialog, "confirm").click();
  await settle();
  const sent = s.call.calls.find((c) => c.method === "Resume").req.reason;
  assert.ok(new TextEncoder().encode(sent).length <= REASON_MAX_BYTES);
  assert.equal(s.el("status-halt").textContent, "未急停");
  assert.match(s.el("status-notice").textContent, /已截断/);
});

test("stop：取消事件流、清除轮询、移除监听", async () => {
  const s = await started({ GetStatus: status() });
  assert.equal(s.win.listenerCount("hashchange"), 1);
  assert.ok(s.clock.timers.size > 0);
  await s.app.stop();
  assert.equal(s.w.opts.signal.aborted, true);
  assert.equal(s.w.stopped, true);
  assert.equal(s.clock.timers.size, 0);
  assert.equal(s.win.listenerCount("hashchange"), 0);
  assert.equal(s.el("halt-button").listenerCount("click"), 0);
});
