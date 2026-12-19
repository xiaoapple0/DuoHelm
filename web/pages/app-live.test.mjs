// app.js 与三个真实页面的集成测试：页面注册、路由切换、WatchEvents 事件分发（实时刷新与全量重同步）、
// 重试与卸载。全部经注入的假 call / 假事件流 / 假时钟 / 假 DOM 驱动，离线、不依赖真实 sleep。
import assert from "node:assert/strict";
import test from "node:test";

import { PAGES, REQUIRED_IDS, createApp } from "../app.js";
import { ConnectError } from "../lib/connect.js";
import { FakeDocument, FakeWindow, buildShell, settle } from "../lib/fakedom.testutil.mjs";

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
}

function makeCall(handlers) {
  const calls = [];
  const fn = async (method, req, opts) => {
    calls.push({ method, req, opts });
    const h = handlers[method];
    if (h === undefined) throw new ConnectError("unimplemented", `未脚本化的方法 ${method}`);
    return typeof h === "function" ? h(req, calls.filter((c) => c.method === method).length, opts) : h;
  };
  fn.calls = calls;
  fn.count = (m) => calls.filter((c) => c.method === m).length;
  return fn;
}

function makeWatch() {
  const w = {};
  const fn = (opts) => {
    w.opts = opts;
    const done = new Promise((resolve) => opts.signal.addEventListener("abort", resolve));
    return { stop() {}, done };
  };
  fn.w = w;
  return fn;
}

const P = (name, state = "PLUGIN_STATE_ACTIVE") => ({ name, pluginId: `${name}.id`, state });
const status = () => ({ kernelVersion: "v0.3.0", halt: {}, plugins: { active: 1 } });

function setup(handlers, { pages } = {}) {
  const doc = new FakeDocument();
  buildShell(doc, REQUIRED_IDS);
  const win = new FakeWindow();
  const call = makeCall({ GetStatus: status(), ListPlugins: { plugins: [P("sim")] }, ListTasks: { tasks: [] }, ListAudit: {}, ...handlers });
  const watch = makeWatch();
  const app = createApp({ doc, win, call, watch, clock: new FakeClock(), pages, storage: undefined, probe: async () => ({ kind: "local" }) });
  return { doc, win, call, w: watch.w, app, el: (id) => doc.getElementById(id) };
}

async function started(handlers, opts) {
  const s = setup(handlers, opts);
  await s.app.start();
  await settle();
  return s;
}

const cards = (root) => root.findAll((n) => n.className === "plugin-card");

test("页面注册表：插件页是首页，其后是任务页与审计页，均为真实页面", () => {
  assert.deepEqual(PAGES.map((p) => [p.id, p.title]), [["plugins", "插件"], ["tasks", "任务"], ["audit", "审计"]]);
  for (const p of PAGES) assert.equal(typeof p.render, "function");
});

test("start：默认渲染插件墙；页面读取调用带超时与取消信号，不再是占位页", async () => {
  const s = await started({});
  assert.equal(s.app.route, "plugins");
  assert.equal(cards(s.el("view")).length, 1);
  assert.doesNotMatch(s.el("view").textContent, /后续版本/);
  const list = s.call.calls.find((c) => c.method === "ListPlugins");
  assert.equal(list.opts.timeoutMs > 0, true);
  assert.ok(list.opts.signal);
});

test("事件：pluginStateChanged 同时刷新状态栏快照与插件墙；taskRun 与 haltChanged 不刷新插件墙", async () => {
  let state = "PLUGIN_STATE_STARTING";
  const s = await started({ ListPlugins: () => ({ plugins: [P("sim", state)] }) });
  assert.equal(cards(s.el("view"))[0].getAttribute("data-state"), "starting");
  const gs = s.call.count("GetStatus");

  state = "PLUGIN_STATE_ACTIVE";
  s.w.opts.onEvent({ pluginStateChanged: { name: "sim" } });
  await settle();
  assert.equal(s.call.count("ListPlugins"), 2);
  assert.equal(s.call.count("GetStatus"), gs + 1);
  assert.equal(cards(s.el("view"))[0].getAttribute("data-state"), "active");

  s.w.opts.onEvent({ taskRun: { taskId: "t" } });
  s.w.opts.onEvent({ haltChanged: { halt: { halted: true, sinceNs: "5", reason: "x" } } });
  await settle();
  assert.equal(s.call.count("ListPlugins"), 2);
  assert.equal(s.el("status-halt").textContent, "已急停 HALTED"); // 状态栏照常处理
});

test("事件：重连成功与 eventsDropped 的重同步全量刷新状态栏与当前页面", async () => {
  const s = await started({});
  const gs = s.call.count("GetStatus");
  s.w.opts.onResync({ reason: "reconnected" });
  await settle();
  assert.equal(s.call.count("GetStatus"), gs + 1);
  assert.equal(s.call.count("ListPlugins"), 2);
  s.w.opts.onResync({ reason: "eventsDropped", dropped: 4 });
  await settle();
  assert.equal(s.call.count("ListPlugins"), 3);
});

test("事件按当前路由分发：任务页收 taskRun，审计页收 haltChanged / pluginStateChanged", async () => {
  const s = await started({ ListTasks: { tasks: [{ id: "hb", enabled: true }] }, ListAudit: { records: [{ seq: "1" }] } });
  s.win.navigate("#/tasks");
  await settle();
  assert.equal(s.app.route, "tasks");
  assert.equal(s.call.count("ListTasks"), 1);
  s.w.opts.onEvent({ taskRun: { taskId: "hb", status: "succeeded" } });
  await settle();
  assert.equal(s.call.count("ListTasks"), 2);
  s.w.opts.onEvent({ pluginStateChanged: { name: "sim" } });
  await settle();
  assert.equal(s.call.count("ListTasks"), 2, "任务页不关心插件事件");
  assert.equal(s.call.count("ListPlugins"), 1, "插件页已卸载，不再收到事件");

  s.win.navigate("#/audit");
  await settle();
  assert.equal(s.call.count("ListAudit"), 1);
  s.w.opts.onEvent({ haltChanged: { halt: { halted: true, sinceNs: "5" } } });
  await settle();
  assert.equal(s.call.count("ListAudit"), 2);
  s.w.opts.onEvent({ taskRun: { taskId: "hb" } });
  await settle();
  assert.equal(s.call.count("ListAudit"), 2);
});

test("切换路由：旧页面的取消信号被触发，其晚到的响应不再改写新页面", async () => {
  let release;
  const s = await started({
    ListPlugins: (_req, n) => (n === 1 ? { plugins: [P("sim")] } : new Promise((r) => (release = () => r({ plugins: [P("late")] })))),
  });
  s.w.opts.onEvent({ pluginStateChanged: {} }); // 插件页发起第 2 次刷新并挂起
  await settle();
  const signal = s.call.calls.filter((c) => c.method === "ListPlugins").at(-1).opts.signal;
  assert.equal(signal.aborted, false);
  s.win.navigate("#/tasks");
  await settle();
  assert.equal(signal.aborted, true);
  release();
  await settle();
  assert.equal(cards(s.el("view")).length, 0);
  assert.equal(s.el("view").findAll((n) => n.className === "task-list").length, 1);
});

test("页面实时处理器抛错只记日志，不影响状态栏与后续事件", async () => {
  const pages = [
    {
      id: "boom",
      title: "炸",
      render(c, ctx) {
        ctx.onLive(() => {
          throw new Error("页面坏了");
        });
        c.textContent = "ok";
      },
    },
  ];
  const s = await started({}, { pages });
  const origError = console.error;
  const logged = [];
  console.error = (...a) => logged.push(a.join(" "));
  try {
    assert.doesNotThrow(() => s.w.opts.onEvent({ haltChanged: { halt: { halted: true, sinceNs: "1" } } }));
    assert.doesNotThrow(() => s.w.opts.onResync({ reason: "reconnected" }));
  } finally {
    console.error = origError;
  }
  assert.equal(s.el("status-halt").textContent, "已急停 HALTED");
  assert.ok(logged.some((l) => l.includes("页面实时刷新失败")));
});

test("首次加载失败：只在页面区域显示“已停止工作”，状态栏不受影响；点重试重新挂载并恢复", async () => {
  let fail = true;
  const s = await started({
    ListPlugins: () => {
      if (fail) throw new ConnectError("unavailable", "内核未响应");
      return { plugins: [P("sim")] };
    },
  });
  assert.match(s.el("view").textContent, /已停止工作/);
  assert.match(s.el("view").textContent, /内核未响应/);
  assert.equal(s.el("status-halt").textContent, "未急停");
  assert.equal(s.el("halt-button").hasAttribute("disabled"), false);

  fail = false;
  s.el("view").find((n) => n.getAttribute("data-action") === "retry").click();
  await settle();
  assert.equal(cards(s.el("view")).length, 1);
  assert.doesNotMatch(s.el("view").textContent, /已停止工作/);
  // 重试之后实时刷新仍然有效
  s.w.opts.onEvent({ pluginStateChanged: {} });
  await settle();
  assert.equal(s.call.count("ListPlugins"), 3);
});

test("stop：取消当前页面的信号并停止分发事件", async () => {
  const s = await started({});
  const signal = s.call.calls.find((c) => c.method === "ListPlugins").opts.signal;
  await s.app.stop();
  assert.equal(signal.aborted, true);
  const n = s.call.count("ListPlugins");
  s.w.opts.onEvent({ pluginStateChanged: {} });
  await settle();
  assert.equal(s.call.count("ListPlugins"), n);
});

test("页面操作：在 app 里停用插件后插件墙按最新状态刷新", async () => {
  let state = "PLUGIN_STATE_ACTIVE";
  const s = await started({
    ListPlugins: () => ({ plugins: [P("sim", state)] }),
    StopPlugin: () => {
      state = "PLUGIN_STATE_OFF";
      return { plugin: P("sim", state) };
    },
  });
  const stop = s.el("view").findAll((n) => n.tagName === "BUTTON").find((b) => b.getAttribute("data-action") === "stop");
  stop.click();
  await settle();
  assert.equal(s.call.count("StopPlugin"), 1);
  assert.equal(cards(s.el("view"))[0].getAttribute("data-state"), "off");
});

test("切换到没有注册处理器的页面后，旧页面的处理器不再收到事件", async () => {
  const seen = [];
  const pages = [
    { id: "a", title: "A", render: (c, ctx) => (ctx.onLive((ev) => seen.push(ev.kind)), (c.textContent = "A")) },
    { id: "b", title: "B", render: (c) => (c.textContent = "B") },
  ];
  const s = await started({}, { pages });
  s.w.opts.onEvent({ pluginStateChanged: {} });
  assert.deepEqual(seen, ["pluginStateChanged"]);
  s.win.navigate("#/b");
  await settle();
  s.w.opts.onEvent({ pluginStateChanged: {} });
  s.w.opts.onResync({ reason: "reconnected" });
  assert.deepEqual(seen, ["pluginStateChanged"]);
});

test("点击重试会取消失败那次挂载的信号，并用全新的上下文重新挂载", async () => {
  const signals = [];
  let fail = true;
  const pages = [
    {
      id: "a",
      title: "A",
      render(c, ctx) {
        signals.push(ctx.signal);
        if (fail) throw new Error("渲染失败");
        c.textContent = "好了";
      },
    },
  ];
  const s = await started({}, { pages });
  assert.match(s.el("view").textContent, /已停止工作/);
  fail = false;
  s.el("view").find((n) => n.getAttribute("data-action") === "retry").click();
  await settle();
  assert.equal(s.el("view").textContent, "好了");
  assert.equal(signals.length, 2);
  assert.notEqual(signals[0], signals[1]);
  assert.equal(signals[0].aborted, true);
  assert.equal(signals[1].aborted, false);
});
