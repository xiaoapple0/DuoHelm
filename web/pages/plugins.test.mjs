// plugins.js 的离线单测：状态映射、按钮可用性、卡片渲染、操作与错误文案、空态 / 错误态、实时刷新与合并。
import assert from "node:assert/strict";
import test from "node:test";

import { ConnectError } from "../lib/connect.js";
import { settle } from "../lib/fakedom.testutil.mjs";
import { mountSafe } from "../lib/ui.js";
import { applyRoleDenial, buttonsFor, mapPlugin, mapPlugins, render, stateOf } from "./plugins.js";
import { byAttr, byTag, deferred, makeCtx, mount, text } from "./pages.testutil.mjs";

const P = (over = {}) => ({ name: "sim-echo", pluginId: "sim.echo", state: "PLUGIN_STATE_ACTIVE", ...over });

const cards = (root) => root.findAll((n) => n.className === "plugin-card");
const card = (root, name) => cards(root).find((c) => c.getAttribute("data-plugin") === name);
const button = (root, name, action) =>
  byTag(root, "button").find((b) => b.getAttribute("data-plugin") === name && b.getAttribute("data-action") === action);

// ---------- 纯函数 ----------

test("stateOf：六个已知状态与未知值", () => {
  const cases = {
    PLUGIN_STATE_OFF: ["off", "未启用"],
    PLUGIN_STATE_STARTING: ["starting", "启动中"],
    PLUGIN_STATE_ACTIVE: ["active", "活跃"],
    PLUGIN_STATE_PAUSED: ["paused", "已暂停"],
    PLUGIN_STATE_FAILED: ["failed", "失败"],
    PLUGIN_STATE_INCOMPATIBLE: ["incompatible", "不兼容"],
  };
  for (const [raw, [key, label]] of Object.entries(cases)) assert.deepEqual(stateOf(raw), { key, label }, raw);
  // 零值（JSON 里被省略）、UNSPECIFIED、将来新增的枚举、非字符串、原型链上的名字都是“未知”
  for (const bad of [undefined, null, "", "PLUGIN_STATE_UNSPECIFIED", "PLUGIN_STATE_NEW", 3, {}, "toString", "__proto__"]) {
    assert.deepEqual(stateOf(bad), { key: "unknown", label: "未知" }, String(bad));
  }
});

test("buttonsFor：按状态启用 / 禁用启动、停用、暂停", () => {
  const dis = (key, disabled = false) => {
    const b = buttonsFor(key, disabled);
    return [b.start.disabled, b.stop.disabled, b.pause.disabled];
  };
  //                          启动   停用   暂停
  assert.deepEqual(dis("off"), [false, false, true]);
  assert.deepEqual(dis("off", true), [false, true, true]); // 已 off 且已在停用列表：停用是空操作
  assert.deepEqual(dis("starting"), [true, false, false]);
  assert.deepEqual(dis("active"), [true, false, false]);
  assert.deepEqual(dis("paused"), [false, false, true]);
  assert.deepEqual(dis("failed"), [false, false, true]);
  assert.deepEqual(dis("incompatible"), [true, false, true]);
  assert.deepEqual(dis("unknown"), [true, false, true]);
  // 非 off 状态下的 disabled 标记不影响“停用”可用（列表里有但在运行：照常停止）
  assert.deepEqual(dis("active", true), [true, false, false]);
  // 被禁用的按钮都带原因文案（用作 title）
  assert.match(buttonsFor("active", false).start.why, /已在运行/);
  assert.match(buttonsFor("incompatible", false).start.why, /不兼容/);
  assert.match(buttonsFor("off", false).pause.why, /启动中或活跃/);
});

test("mapPlugin：字段映射、零值缺省与缺名称", () => {
  const m = mapPlugin(
    P({ state: "PLUGIN_STATE_PAUSED", reason: "连续异常", autoPaused: true, consecutiveFailures: 3, disabled: true, inBackoff: true }),
  );
  assert.equal(m.name, "sim-echo");
  assert.equal(m.pluginId, "sim.echo");
  assert.equal(m.stateKey, "paused");
  assert.equal(m.stateLabel, "已暂停");
  assert.equal(m.reason, "连续异常");
  assert.equal(m.autoPaused, true);
  assert.equal(m.inBackoff, true);
  assert.equal(m.disabled, true);
  assert.equal(m.consecutiveFailures, 3);

  const z = mapPlugin({ name: "a", state: "PLUGIN_STATE_OFF" });
  assert.equal(z.pluginId, "");
  assert.equal(z.autoPaused, false);
  assert.equal(z.disabled, false);
  assert.equal(z.consecutiveFailures, 0);
  assert.equal(z.reason, "");
  assert.equal(mapPlugin({ name: "a", consecutiveFailures: -2 }).consecutiveFailures, 0);

  // 没有名称的插件无法操作：全部按钮禁用
  const noName = mapPlugin({ state: "PLUGIN_STATE_ACTIVE" });
  assert.equal(noName.name, "");
  for (const b of Object.values(noName.buttons)) assert.equal(b.disabled, true);

  assert.throws(() => mapPlugin(null), /非法条目/);
  assert.throws(() => mapPlugin("x"), /非法条目/);
  assert.throws(() => mapPlugin([]), /非法条目/);
});

test("mapPlugins：缺失的 plugins 是空列表；响应或字段类型错误是错误而不是空", () => {
  assert.deepEqual(mapPlugins({}), []);
  assert.deepEqual(mapPlugins({ plugins: [] }), []);
  assert.equal(mapPlugins({ plugins: [P(), P({ name: "b" })] }).length, 2);
  for (const bad of [null, undefined, "x", 3, [], { plugins: {} }, { plugins: "x" }, { plugins: [null] }]) {
    assert.throws(() => mapPlugins(bad), Error, JSON.stringify(bad));
  }
});

// ---------- 渲染 ----------

test("render：卡片展示 name、plugin_id、状态徽章、reason、自动暂停、连续失败与停用标记", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListPlugins: {
      plugins: [
        P({ name: "alpha", pluginId: "a.id", state: "PLUGIN_STATE_PAUSED", reason: "连续 3 次异常退出", autoPaused: true, consecutiveFailures: 3 }),
        P({ name: "beta", pluginId: "", state: "PLUGIN_STATE_OFF", disabled: true }),
        P({ name: "gamma", state: "PLUGIN_STATE_STARTING", inBackoff: true }),
        P({ name: "delta", state: "PLUGIN_STATE_FAILED", reason: "清单损坏" }),
        P({ name: "eps", state: "PLUGIN_STATE_INCOMPATIBLE", reason: "契约版本不满足" }),
        P({ name: "zeta", state: "PLUGIN_STATE_ACTIVE" }),
      ],
    },
  });
  await render(container, t.ctx);

  assert.equal(cards(container).length, 6);
  const alpha = card(container, "alpha");
  assert.equal(alpha.getAttribute("data-state"), "paused");
  assert.equal(byAttr(alpha, "data-state", "paused").find((n) => n.className === "badge").textContent, "已暂停");
  assert.match(text(alpha), /alpha/);
  assert.match(text(alpha), /a\.id/);
  assert.match(text(alpha), /连续失败3/);
  assert.match(text(alpha), /连续 3 次异常退出/);
  assert.match(text(alpha), /异常自动暂停/);
  assert.doesNotMatch(text(alpha), /已停用/);

  const beta = card(container, "beta");
  assert.match(text(beta), /已停用/);
  assert.match(text(beta), /—/); // 没有 plugin_id
  assert.match(text(card(container, "gamma")), /退避重试中/);
  for (const [name, label] of [["delta", "失败"], ["eps", "不兼容"], ["zeta", "活跃"], ["beta", "未启用"], ["gamma", "启动中"]]) {
    assert.equal(card(container, name).find((n) => n.className === "badge").textContent, label, name);
  }
  assert.match(text(container), /共 6 个插件/);
  // 页面向上下文注册了实时刷新
  assert.equal(t.hasLive(), true);
});

test("render：按钮按状态禁用并带原因提示；被禁用的按钮点击不发请求", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListPlugins: { plugins: [P({ name: "run", state: "PLUGIN_STATE_ACTIVE" }), P({ name: "off", state: "PLUGIN_STATE_OFF", disabled: true })] },
  });
  await render(container, t.ctx);
  const dis = (name, action) => button(container, name, action).hasAttribute("disabled");
  assert.deepEqual([dis("run", "start"), dis("run", "stop"), dis("run", "pause")], [true, false, false]);
  assert.deepEqual([dis("off", "start"), dis("off", "stop"), dis("off", "pause")], [false, true, true]);
  assert.match(button(container, "run", "start").getAttribute("title"), /已在运行/);
  assert.equal(button(container, "run", "stop").getAttribute("title"), null);

  button(container, "run", "start").click();
  button(container, "off", "pause").click();
  await settle();
  assert.equal(t.count("StartPlugin") + t.count("PausePlugin") + t.count("StopPlugin"), 0);
});

test("render：空态", async () => {
  const { container } = mount();
  await render(container, makeCtx({ ListPlugins: {} }).ctx);
  assert.equal(cards(container).length, 0);
  assert.match(text(container), /没有发现任何插件/);
  assert.match(text(container), /共 0 个插件/);
});

test("render：首次加载失败时 reject，由错误边界显示“已停止工作 · 重试”，且不显示空态", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListPlugins: () => {
      throw new ConnectError("unavailable", "内核未响应");
    },
  });
  const ok = await mountSafe(container, (c) => render(c, t.ctx));
  assert.equal(ok, false);
  assert.match(text(container), /已停止工作/);
  assert.match(text(container), /内核未响应/);
  assert.doesNotMatch(text(container), /没有发现任何插件/);

  // 响应格式错误同样是错误，而不是“没有插件”
  const c2 = mount().container;
  const bad = makeCtx({ ListPlugins: { plugins: "oops" } });
  assert.equal(await mountSafe(c2, (c) => render(c, bad.ctx)), false);
  assert.doesNotMatch(text(c2), /没有发现任何插件/);
});

test("render：名称等字段按纯文本展示，不当作 HTML", async () => {
  const { container } = mount();
  const evil = '<img src=x onerror="alert(1)">';
  await render(container, makeCtx({ ListPlugins: { plugins: [P({ name: evil, reason: evil })] } }).ctx);
  assert.equal(container.findAll((n) => n.tagName === "IMG").length, 0);
  assert.match(text(container), /<img src=x/);
});

// ---------- 操作 ----------

test("操作：启动成功后调用 StartPlugin 并刷新列表；操作期间该卡片按钮全部禁用", async () => {
  const { container } = mount();
  const gate = deferred();
  let state = "PLUGIN_STATE_OFF";
  const t = makeCtx({
    ListPlugins: () => ({ plugins: [P({ name: "sim", state })] }),
    StartPlugin: async () => {
      await gate.promise;
      state = "PLUGIN_STATE_ACTIVE";
      return { plugin: P({ name: "sim", state }) };
    },
  });
  await render(container, t.ctx);
  button(container, "sim", "start").click();
  await settle();
  assert.deepEqual(t.calls.find((c) => c.method === "StartPlugin").req, { name: "sim" });
  // 进行中：三个按钮都禁用，重复点击不会再发请求
  for (const a of ["start", "stop", "pause"]) assert.equal(button(container, "sim", a).hasAttribute("disabled"), true, a);
  assert.equal(button(container, "sim", "start").getAttribute("aria-busy"), "true");
  button(container, "sim", "start").click();

  gate.resolve();
  await settle();
  assert.equal(t.count("StartPlugin"), 1);
  assert.equal(t.count("ListPlugins"), 2); // 首次加载 + 操作后刷新
  assert.equal(card(container, "sim").getAttribute("data-state"), "active");
  assert.equal(button(container, "sim", "start").hasAttribute("disabled"), true);
  assert.equal(button(container, "sim", "pause").hasAttribute("disabled"), false);
});

test("操作：停用与暂停调用对应的 RPC，写操作不带取消信号", async () => {
  const { container } = mount();
  const t = makeCtx({
    ListPlugins: { plugins: [P({ name: "sim", state: "PLUGIN_STATE_ACTIVE" })] },
    StopPlugin: { plugin: P() },
    PausePlugin: { plugin: P() },
  });
  await render(container, t.ctx);
  button(container, "sim", "pause").click();
  await settle();
  button(container, "sim", "stop").click();
  await settle();
  const writes = t.calls.filter((c) => c.method !== "ListPlugins");
  assert.deepEqual(writes.map((c) => [c.method, c.req]), [["PausePlugin", { name: "sim" }], ["StopPlugin", { name: "sim" }]]);
  for (const w of writes) assert.equal(w.extra, undefined, "写操作不应挂 signal");
  // 读取挂 signal
  assert.equal(t.calls[0].extra.signal, t.ctx.signal);
});

test("操作：后端拒绝时展示明确的错误文案，仍刷新列表，下一次操作清除旧错误", async () => {
  const { container } = mount();
  let n = 0;
  const t = makeCtx({
    ListPlugins: () => ({ plugins: [P({ name: "sim", state: "PLUGIN_STATE_FAILED", reason: "拉起失败" })] }),
    StartPlugin: () => {
      n++;
      if (n === 1) throw new ConnectError("failed_precondition", "插件清单损坏，无法启动");
      return { plugin: P({ name: "sim" }) };
    },
  });
  await render(container, t.ctx);
  button(container, "sim", "start").click();
  await settle();
  const err = card(container, "sim").find((c) => c.className === "card-error");
  assert.ok(err);
  assert.equal(err.getAttribute("role"), "alert");
  assert.equal(err.textContent, "启动失败：插件清单损坏，无法启动");
  assert.equal(t.count("ListPlugins"), 2, "失败后也要刷新，状态可能已变");
  // 失败后按钮恢复可点
  assert.equal(button(container, "sim", "start").hasAttribute("disabled"), false);

  button(container, "sim", "start").click();
  await settle();
  assert.equal(card(container, "sim").find((c) => c.className === "card-error"), null);
});

test("操作：刷新失败时保留旧卡片并显示横幅；下一次刷新成功后横幅消失", async () => {
  const { container } = mount();
  let fail = false;
  const t = makeCtx({
    ListPlugins: () => {
      if (fail) throw new ConnectError("unavailable", "无法连接内核");
      return { plugins: [P({ name: "sim" })] };
    },
  });
  await render(container, t.ctx);
  fail = true;
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  const banner = byAttr(container, "role", "alert").find((n) => n.className === "page-banner");
  assert.equal(banner.hasAttribute("hidden"), false);
  assert.match(banner.textContent, /刷新失败：无法连接内核/);
  assert.equal(cards(container).length, 1, "保留上次成功加载的卡片");

  fail = false;
  t.fire({ kind: "resync" });
  await settle();
  assert.equal(banner.hasAttribute("hidden"), true);
  assert.equal(banner.textContent, "");
});

test("操作：重绘后焦点留在同一个按钮上（键盘操作不丢焦点）", async () => {
  const { doc, container } = mount();
  const t = makeCtx({
    ListPlugins: { plugins: [P({ name: "sim", state: "PLUGIN_STATE_ACTIVE" })] },
    PausePlugin: { plugin: P() },
  });
  await render(container, t.ctx);
  // 焦点在“停用”上，事件触发重绘
  button(container, "sim", "stop").focus();
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  const again = button(container, "sim", "stop");
  assert.equal(doc.activeElement, again);

  // 点“暂停”（进行中按钮被禁用、焦点丢失），操作结束且按钮重新可用后焦点还回去；
  // 此处假的 ListPlugins 仍是 active，所以暂停按钮重新可用
  const pause = button(container, "sim", "pause");
  pause.focus();
  pause.click();
  await settle();
  assert.equal(doc.activeElement, button(container, "sim", "pause"));
});

// ---------- 实时刷新 ----------

test("实时：pluginStateChanged 与 resync 触发刷新，taskRun 与 haltChanged 不触发", async () => {
  const { container } = mount();
  let state = "PLUGIN_STATE_STARTING";
  const t = makeCtx({ ListPlugins: () => ({ plugins: [P({ name: "sim", state })] }) });
  await render(container, t.ctx);
  assert.equal(card(container, "sim").getAttribute("data-state"), "starting");

  state = "PLUGIN_STATE_ACTIVE";
  t.fire({ kind: "taskRun" });
  t.fire({ kind: "haltChanged" });
  await settle();
  assert.equal(t.count("ListPlugins"), 1);

  t.fire({ kind: "pluginStateChanged", event: { pluginStateChanged: { name: "sim" } } });
  await settle();
  assert.equal(t.count("ListPlugins"), 2);
  assert.equal(card(container, "sim").getAttribute("data-state"), "active");

  state = "PLUGIN_STATE_FAILED";
  t.fire({ kind: "resync", reason: "reconnected" });
  await settle();
  assert.equal(card(container, "sim").getAttribute("data-state"), "failed");
});

test("实时：刷新进行中的多次事件合并为一次补刷新，不并发请求", async () => {
  const { container } = mount();
  const gates = [];
  let inflight = 0;
  let maxInflight = 0;
  const t = makeCtx({
    ListPlugins: async (_req, n) => {
      if (n === 1) return { plugins: [P({ name: "sim" })] };
      inflight++;
      maxInflight = Math.max(maxInflight, inflight);
      const g = deferred();
      gates.push(g);
      await g.promise;
      inflight--;
      return { plugins: [P({ name: "sim", state: "PLUGIN_STATE_PAUSED" })] };
    },
  });
  await render(container, t.ctx);
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  assert.equal(gates.length, 1);
  // 进行中又来 3 个事件
  t.fire({ kind: "pluginStateChanged" });
  t.fire({ kind: "pluginStateChanged" });
  t.fire({ kind: "resync" });
  await settle();
  assert.equal(gates.length, 1, "进行中不发第二个请求");
  gates[0].resolve();
  await settle();
  assert.equal(gates.length, 2, "结束后只补一次");
  gates[1].resolve();
  await settle();
  assert.equal(gates.length, 2);
  assert.equal(maxInflight, 1);
  assert.equal(card(container, "sim").getAttribute("data-state"), "paused");
});

test("实时：首次加载进行中收到的事件在加载完成后补一次刷新", async () => {
  const { container } = mount();
  const gate = deferred();
  let state = "PLUGIN_STATE_STARTING";
  const t = makeCtx({
    ListPlugins: async (_req, n) => {
      const snapshot = state;
      if (n === 1) await gate.promise;
      return { plugins: [P({ name: "sim", state: snapshot })] };
    },
  });
  const done = render(container, t.ctx);
  await settle();
  state = "PLUGIN_STATE_ACTIVE";
  t.fire({ kind: "pluginStateChanged" }); // 首次响应（旧快照）之前到达的事件
  gate.resolve();
  await done;
  await settle();
  assert.equal(t.count("ListPlugins"), 2);
  assert.equal(card(container, "sim").getAttribute("data-state"), "active");
});

test("卸载：signal 取消后晚到的响应不再改写 DOM，事件也不再触发请求", async () => {
  const { container } = mount();
  const gate = deferred();
  const t = makeCtx({
    ListPlugins: async (_req, n) => {
      if (n === 1) return { plugins: [P({ name: "sim" })] };
      await gate.promise;
      return { plugins: [P({ name: "other" })] };
    },
  });
  await render(container, t.ctx);
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  t.abort();
  gate.resolve();
  await settle();
  assert.deepEqual(cards(container).map((c) => c.getAttribute("data-plugin")), ["sim"]);
  const before = t.count("ListPlugins");
  t.fire({ kind: "pluginStateChanged" });
  await settle();
  assert.equal(t.count("ListPlugins"), before);
});

test("刷新按钮：手动刷新重新拉取列表", async () => {
  const { container } = mount();
  const t = makeCtx({ ListPlugins: { plugins: [P()] } });
  await render(container, t.ctx);
  byTag(container, "button").find((b) => b.getAttribute("data-action") === "reload").click();
  await settle();
  assert.equal(t.count("ListPlugins"), 2);
});

// ---------- 远程模式：角色裁剪 ----------

test("applyRoleDenial：有拒绝原因时三个写按钮全部禁用并带同一原因；无原因时原样返回", () => {
  const base = buttonsFor("off", false);
  assert.equal(applyRoleDenial(base, ""), base);
  const denied = applyRoleDenial(base, "只读设备仅保留一键急停");
  for (const action of ["start", "stop", "pause"]) assert.deepEqual(denied[action], { disabled: true, why: "只读设备仅保留一键急停", denied: true }, action);
});

const caps = (pluginWrite) => ({ pluginWrite });

test("角色裁剪：readonly 的启动 / 停用 / 暂停按钮全部禁用并提示原因，点击不发请求", async () => {
  const { container } = mount();
  const h = makeCtx({ ListPlugins: { plugins: [P()] }, PausePlugin: {} });
  h.ctx.caps = () => caps(false);
  h.ctx.denyReason = () => "只读设备仅保留一键急停";
  await render(container, h.ctx);
  for (const action of ["start", "stop", "pause"]) {
    const b = button(container, "sim-echo", action);
    assert.equal(b.hasAttribute("disabled"), true, action);
    assert.equal(b.getAttribute("title"), "只读设备仅保留一键急停", action);
    assert.equal(b.getAttribute("data-denied"), "role", action);
    b.click();
  }
  await settle();
  assert.equal(h.count("PausePlugin") + h.count("StartPlugin") + h.count("StopPlugin"), 0);
  const note = container.findAll((n) => n.getAttribute("data-role") === "role-note")[0];
  assert.equal(note.hasAttribute("hidden"), false);
  assert.match(text(note), /只读设备仅保留一键急停/);
});

test("角色裁剪：有写权限（ops / admin / 本机）时按钮按插件状态正常可用，没有角色提示", async () => {
  const { container } = mount();
  const h = makeCtx({ ListPlugins: { plugins: [P()] } });
  h.ctx.caps = () => caps(true);
  await render(container, h.ctx);
  assert.equal(button(container, "sim-echo", "pause").hasAttribute("disabled"), false);
  assert.equal(button(container, "sim-echo", "pause").getAttribute("data-denied"), null);
  assert.equal(container.findAll((n) => n.getAttribute("data-role") === "role-note")[0].hasAttribute("hidden"), true);
});

test("角色裁剪：会话变化事件（session）立即重绘，角色降级后按钮随即被禁用", async () => {
  const { container } = mount();
  const h = makeCtx({ ListPlugins: { plugins: [P()] } });
  let write = true;
  h.ctx.caps = () => caps(write);
  h.ctx.denyReason = () => "无权限";
  await render(container, h.ctx);
  assert.equal(button(container, "sim-echo", "pause").hasAttribute("disabled"), false);
  write = false;
  h.fire({ kind: "session" });
  assert.equal(button(container, "sim-echo", "pause").hasAttribute("disabled"), true);
});
