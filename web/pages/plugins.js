// 插件页（首页默认视图）：卡片墙展示全部插件，并提供启动 / 停用 / 暂停操作。
//
// 分两层，便于离线测试：
//   - 纯函数：stateOf、buttonsFor、mapPlugin、mapPlugins（线格式 → 展示数据），不碰 DOM；
//   - render(container, ctx)：把数据接到 DOM 与 ctx（call / signal / onLive）上。
//
// 取舍：
//   - 按钮是否可点只是“减少无谓请求”的提示，真正的状态机在内核：被禁用的按钮不发请求，
//     未被禁用的按钮即使内核拒绝（FailedPrecondition 等）也只是展示后端给出的明确错误文案；
//   - 操作成功或失败之后都重新拉取列表（失败时状态也可能已变，例如启动失败后插件变为 failed）；
//   - 读到未知状态（含 PLUGIN_STATE_UNSPECIFIED 或将来新增的枚举）显示“未知”，不当作任何一种已知状态，
//     只留“停用”（任何状态都可调用且幂等）。

import { createRefresher, count, errText, h, itemObject, listField, str } from "./common.js";

// 扩展面板插槽（预留，本任务不实现）：后续 M4+ 的 UI 插件将在这里（页面底部或侧边）以受控方式挂载
// 扩展面板。当前只保留位置说明，不创建 iframe 宿主、不读取任何插件提供的 UI 资源。
// <extension-panels-slot />

/** PluginState 枚举名 → 状态键与中文标签。零值与未识别的取值一律归为 unknown。 */
const STATES = {
  PLUGIN_STATE_OFF: { key: "off", label: "未启用" },
  PLUGIN_STATE_STARTING: { key: "starting", label: "启动中" },
  PLUGIN_STATE_ACTIVE: { key: "active", label: "活跃" },
  PLUGIN_STATE_PAUSED: { key: "paused", label: "已暂停" },
  PLUGIN_STATE_FAILED: { key: "failed", label: "失败" },
  PLUGIN_STATE_INCOMPATIBLE: { key: "incompatible", label: "不兼容" },
};
const UNKNOWN_STATE = { key: "unknown", label: "未知" };

export function stateOf(raw) {
  return (typeof raw === "string" && Object.hasOwn(STATES, raw) ? STATES[raw] : UNKNOWN_STATE);
}

/** 三个操作对应的 RPC 与按钮文案。 */
export const ACTIONS = {
  start: { method: "StartPlugin", label: "启动" },
  stop: { method: "StopPlugin", label: "停用" },
  pause: { method: "PausePlugin", label: "暂停" },
};

/**
 * 按当前状态决定三个按钮是否可用（与 proto 的 FailedPrecondition 语义一致）：
 * - 启动：只在 off / paused / failed 可用（starting、active 已在运行；incompatible 启动必然失败；unknown 不猜）；
 * - 暂停：只在 starting / active 可用；
 * - 停用：任何状态可用（幂等），唯一例外是“已 off 且已在停用列表”（再点只是空操作）。
 * @returns {{start: {disabled: boolean, why: string}, stop: {disabled: boolean, why: string}, pause: {disabled: boolean, why: string}}}
 */
export function buttonsFor(stateKey, disabled) {
  const startOk = stateKey === "off" || stateKey === "paused" || stateKey === "failed";
  const pauseOk = stateKey === "starting" || stateKey === "active";
  const stopDone = stateKey === "off" && disabled === true;
  return {
    start: { disabled: !startOk, why: startOk ? "" : startWhy(stateKey) },
    stop: { disabled: stopDone, why: stopDone ? "已经停用" : "" },
    pause: { disabled: !pauseOk, why: pauseOk ? "" : "只有启动中或活跃的插件可以暂停" },
  };
}

function startWhy(stateKey) {
  switch (stateKey) {
    case "starting":
    case "active":
      return "插件已在运行";
    case "incompatible":
      return "插件与当前内核或平台不兼容，无法启动";
    default:
      return "插件状态未知，无法启动";
  }
}

/**
 * 远程模式的角色裁剪：当前角色没有插件写权限（readonly）时，三个写按钮一律禁用并给出原因。
 * 这只是界面提示，真正的裁决在服务端（Authorize 白名单）。denied 为空串表示不裁剪。
 */
export function applyRoleDenial(buttons, denied) {
  if (!denied) return buttons;
  const out = {};
  for (const [action, b] of Object.entries(buttons)) out[action] = { disabled: true, why: denied, denied: true };
  return out;
}

/** PluginInfo → 展示数据。缺省的布尔与数字按 proto3 零值处理；name 缺失时不可操作。 */
export function mapPlugin(info) {
  const p = itemObject(info, "插件列表");
  const state = stateOf(p.state);
  const name = str(p.name);
  const disabled = p.disabled === true;
  const buttons = buttonsFor(state.key, disabled);
  if (!name) {
    for (const b of Object.values(buttons)) {
      b.disabled = true;
      b.why = "插件缺少名称，无法操作";
    }
  }
  return {
    name,
    pluginId: str(p.pluginId),
    stateKey: state.key,
    stateLabel: state.label,
    reason: str(p.reason),
    autoPaused: p.autoPaused === true,
    inBackoff: p.inBackoff === true,
    disabled,
    consecutiveFailures: count(p.consecutiveFailures),
    buttons,
  };
}

/** ListPluginsResponse → 展示数据数组（保持服务端顺序：按 name 升序）。 */
export function mapPlugins(res) {
  return listField(res, "plugins", "插件列表").map(mapPlugin);
}

// ---------- 渲染 ----------

function tag(doc, text, kind) {
  const el = h(doc, "span", "tag", text);
  el.setAttribute("data-tag", kind);
  return el;
}

function row(doc, label, value, mono = false) {
  const wrap = h(doc, "div", "card-row");
  wrap.append(h(doc, "dt", "card-label", label), h(doc, "dd", mono ? "card-value mono" : "card-value", value));
  return wrap;
}

function buttonKey(name, action) {
  return `${name}|${action}`;
}

function buildCard(doc, p, ui) {
  const card = h(doc, "article", "plugin-card");
  card.setAttribute("data-plugin", p.name);
  card.setAttribute("data-state", p.stateKey);

  const head = h(doc, "div", "card-head");
  head.append(h(doc, "h2", "card-title", p.name || "（未命名）"));
  const badge = h(doc, "span", "badge", p.stateLabel);
  badge.setAttribute("data-state", p.stateKey);
  head.append(badge);
  card.append(head);

  const tags = h(doc, "div", "card-tags");
  if (p.disabled) tags.append(tag(doc, "已停用", "disabled"));
  if (p.autoPaused) tags.append(tag(doc, "异常自动暂停", "auto-paused"));
  if (p.inBackoff) tags.append(tag(doc, "退避重试中", "backoff"));
  if (tags.children.length > 0) card.append(tags);

  const dl = h(doc, "dl", "card-info");
  dl.append(row(doc, "插件 ID", p.pluginId || "—", true));
  dl.append(row(doc, "连续失败", p.consecutiveFailures));
  if (p.reason) dl.append(row(doc, "原因", p.reason));
  card.append(dl);

  const err = ui.errors.get(p.name);
  if (err) {
    const box = h(doc, "p", "card-error", err);
    box.setAttribute("role", "alert");
    card.append(box);
  }

  const busy = ui.busy.get(p.name);
  const actions = h(doc, "div", "card-actions");
  for (const [action, meta] of Object.entries(ACTIONS)) {
    const b = ui.denied ? applyRoleDenial(p.buttons, ui.denied)[action] : p.buttons[action];
    const btn = h(doc, "button", action === "start" ? "btn btn-primary" : "btn", meta.label);
    btn.type = "button";
    btn.setAttribute("data-action", action);
    btn.setAttribute("data-plugin", p.name);
    if (b.disabled || busy) btn.setAttribute("disabled", "");
    if (b.disabled && b.why) btn.setAttribute("title", b.why);
    if (b.denied) btn.setAttribute("data-denied", "role");
    if (busy === action) btn.setAttribute("aria-busy", "true");
    if (!b.disabled && !busy) btn.addEventListener("click", () => ui.act(p.name, action));
    ui.register(buttonKey(p.name, action), btn);
    actions.append(btn);
  }
  card.append(actions);
  return card;
}

/** 页面渲染入口：页面注册表的 render(container, ctx)。返回的 Promise 在首次加载完成后 resolve，失败则 reject（由错误边界接管）。 */
export async function render(container, ctx) {
  const doc = container.ownerDocument;
  const ui = {
    denied: "", // 远程模式下当前角色无插件写权限的原因（空串 = 不裁剪）
    busy: new Map(), // name → 正在进行的操作
    errors: new Map(), // name → 最近一次操作失败的后端文案
    act: (name, action) => act(name, action),
    register: (key, btn) => buttons.set(key, btn),
  };
  let buttons = new Map(); // 当前画面上的按钮：key → 元素，重绘时用来还原焦点
  let pendingFocus = null; // 点击过但当时被禁用（进行中）的按钮，操作结束后把焦点还给它
  let plugins = [];

  const title = h(doc, "h1", "page-title", "插件");
  const toolbar = h(doc, "div", "page-toolbar");
  const summary = h(doc, "span", "muted page-summary", "");
  const reload = h(doc, "button", "btn", "刷新");
  reload.type = "button";
  reload.setAttribute("data-action", "reload");
  toolbar.append(summary, reload);
  const banner = h(doc, "div", "page-banner", "");
  banner.setAttribute("role", "alert");
  banner.setAttribute("hidden", "");
  const roleNote = h(doc, "p", "page-note", "");
  roleNote.setAttribute("data-role", "role-note");
  roleNote.setAttribute("hidden", "");
  const grid = h(doc, "div", "plugin-grid");
  container.append(title, toolbar, roleNote, banner, grid);

  // 当前角色的写权限（远程模式）：每次重绘都重新读取，角色或会话变化后立即反映
  function syncRole() {
    const caps = ctx.caps?.();
    ui.denied = caps && !caps.pluginWrite ? ctx.denyReason?.("pluginWrite") || "当前设备角色无权启停插件" : "";
    roleNote.textContent = ui.denied;
    if (ui.denied) roleNote.removeAttribute("hidden");
    else roleNote.setAttribute("hidden", "");
  }

  function dead() {
    return Boolean(ctx.signal && ctx.signal.aborted);
  }

  function draw() {
    if (dead()) return;
    syncRole();
    // 重绘会销毁按钮：记住焦点在哪个按钮上，重绘后还给同一个按钮（键盘操作不丢焦点）。
    const active = doc.activeElement;
    let focusKey = pendingFocus;
    for (const [k, b] of buttons) if (b === active) focusKey = k;
    buttons = new Map();
    grid.replaceChildren();
    if (plugins.length === 0) {
      grid.append(h(doc, "p", "empty muted", "没有发现任何插件。"));
      summary.textContent = "共 0 个插件";
    } else {
      for (const p of plugins) grid.append(buildCard(doc, p, ui));
      summary.textContent = `共 ${plugins.length} 个插件`;
    }
    pendingFocus = null;
    const target = focusKey ? buttons.get(focusKey) : undefined;
    if (!target) return;
    if (target.hasAttribute("disabled")) {
      pendingFocus = focusKey; // 操作进行中：结束后再还
      return;
    }
    // 只在焦点已经丢失（落在 body 或已被移除的元素上）时还原，不抢用户后来移走的焦点
    const now = doc.activeElement;
    if (!now || now === doc.body || now.isConnected === false) target.focus();
  }

  const refresher = createRefresher({
    signal: ctx.signal,
    fetchData: async () => mapPlugins(await ctx.call("ListPlugins", {}, { signal: ctx.signal })),
    apply(list) {
      plugins = list;
      draw();
    },
    onRefreshOk() {
      banner.setAttribute("hidden", "");
      banner.textContent = "";
    },
    onRefreshError(e) {
      banner.textContent = `刷新失败：${errText(e)}（以下为上次成功加载的数据）`;
      banner.removeAttribute("hidden");
    },
  });

  async function act(name, action) {
    if (!name || ui.busy.has(name) || ui.denied) return;
    ui.busy.set(name, action);
    ui.errors.delete(name);
    pendingFocus = buttonKey(name, action);
    draw();
    try {
      // 写操作不挂 signal：一旦发出就不因切换页面而取消，结果由随后的刷新反映。
      await ctx.call(ACTIONS[action].method, { name });
    } catch (e) {
      ui.errors.set(name, `${ACTIONS[action].label}失败：${errText(e)}`);
    } finally {
      ui.busy.delete(name);
    }
    draw();
    await refresher.request();
    draw();
  }

  reload.addEventListener("click", () => {
    refresher.request();
  });

  // 实时刷新：插件状态变化与全量重同步（重连 / eventsDropped）都重新拉取列表。
  ctx.onLive?.((ev) => {
    if (ev.kind === "pluginStateChanged" || ev.kind === "resync") refresher.request();
    else if (ev.kind === "session") draw();
  });

  await refresher.initial();
}

export default { id: "plugins", title: "插件", render };
