// 主壳入口：路由、底部常驻状态栏（连接状态 / 内核版本 / 插件计数 / 急停）与一键急停 / 解除。
//
// 页面（插件 / 任务 / 审计）在 web/pages/ 下，由本模块按路由挂载，并把 WatchEvents 事件分发给当前页面做实时刷新。
//
// 结构分两层，便于离线测试：
//   - 纯函数：reduce（状态机）、connectionOf、viewModel（状态 → 展示数据）、routeFromHash，不碰 DOM；
//   - createApp(env)：把状态机接到 DOM、Connect 客户端与事件流上，所有外部依赖（document / fetch 包装 /
//     时钟 / 事件流）都由 env 注入。
// 在没有 document 的环境（node:test）里导入本模块不会自启动；浏览器里加载页面时在文件末尾自动 start。
//
// 远程模式（Issue #86 R3c）：同一份前端也由 `duohelm remote` 开启的 HTTPS 远程端口提供。启动时探测 GetSession：
//   - 404 → 本机模式（桌面外壳 / 回环），行为与此前完全一致；
//   - 401 → 未配对或会话失效，只渲染配对提示页，不启动事件流与轮询；
//   - 200 → 已配对：按角色裁剪写按钮、非回环监听时常驻风险横幅、密钥库锁定态提示与 admin 解锁、解除急停走二次验证。
// 界面裁剪只是提示，裁决始终在服务端；探测失败（unknown）时按最小权限展示并在每次轮询时重试。
//
// 安全相关的取舍：
//   - 急停是安全操作：点击立即调用 Halt，不弹确认；原因（可选）本地清洗并按 UTF-8 字节截断，
//     绝不因为原因过长或含控制字符被服务端拒绝而急停失败。
//   - 解除急停必须经二次确认。
//   - 读不到状态就是“未知”，绝不显示成“未急停”（见 viewModel）。
//   - 状态栏与页面区域互相隔离：页面渲染经 mountSafe，抛错只影响页面区域。

import { callUnary, defaultClock, watchEvents } from "./lib/connect.js";
import {
  ACTION_RESUME,
  REAUTH_HEADER,
  bannerView,
  capabilitiesFor,
  denyReason,
  makeRemoteApi,
  probeRemote,
  secretsView,
  webauthnSupported,
} from "./lib/remote.js";
import {
  THEME_LABELS,
  applyTheme,
  cleanReason,
  confirmDialog,
  formatTimeNs,
  loadThemePref,
  mountSafe,
  nextThemePref,
  saveThemePref,
  truncateUtf8,
} from "./lib/ui.js";
import auditPage from "./pages/audit.js";
import pluginsPage from "./pages/plugins.js";
import securityPage, { renderUnauthenticated, requestReauth, unlockSecretsFlow } from "./pages/remote.js";
import tasksPage from "./pages/tasks.js";

/** 周期性 GetStatus 的间隔：事件流只在 90 秒无消息后才判死，轮询让“内核未响应”更快显现。 */
export const POLL_MS = 10_000;
/** 一元调用（含 Halt / Resume）的超时。 */
export const CALL_TIMEOUT_MS = 10_000;
/** 服务端对急停 / 解除原因的长度上限（字节）。 */
export const REASON_MAX_BYTES = 256;
/** 固定的急停标记文字：不能只靠颜色表达。 */
export const HALTED_TEXT = "已急停 HALTED";

/** index.html 里 app.js 依赖的元素 id；shell.test.mjs 核对它们都存在。 */
export const REQUIRED_IDS = [
  "nav-list",
  "theme-toggle",
  "view",
  "statusbar",
  "status-conn",
  "status-conn-text",
  "status-version",
  "status-plugins",
  "status-halt",
  "status-halt-detail",
  "halt-reason",
  "halt-button",
  "status-notice",
  "remote-banner",
  "status-secrets",
  "status-unlock",
];

const CONN_LABELS = {
  connecting: "正在连接",
  connected: "已连接",
  reconnecting: "正在重连",
  unreachable: "内核未响应",
};

// ---------- 状态机 ----------

export function initialState() {
  return {
    // 事件流状态（watchEvents 的 status）：connecting | connected | reconnecting | failed | stopped
    watch: "connecting",
    // 最近一次 GetStatus 的结果：unknown | ok | failed
    api: "unknown",
    kernelVersion: null,
    /** @type {{off: number, starting: number, active: number, paused: number, failed: number, incompatible: number} | null} */
    plugins: null,
    /** @type {{halted: boolean, sinceNs: string | null, reason: string, byClient: string} | null} null 表示未知 */
    halt: null,
    /** 正在进行的急停操作：null | "halting" | "resuming" */
    busy: null,
    /** @type {{kind: "error" | "info", text: string} | null} */
    notice: null,
  };
}

function count(v) {
  return Number.isFinite(v) && v >= 0 ? Math.floor(v) : 0;
}

/** 把响应里的 PluginCounts 规范成数字（缺省即 0）；对象缺失返回 null（未知）。 */
export function normalizePlugins(p) {
  if (!p || typeof p !== "object") return null;
  return {
    off: count(p.off),
    starting: count(p.starting),
    active: count(p.active),
    paused: count(p.paused),
    failed: count(p.failed),
    incompatible: count(p.incompatible),
  };
}

/** 规范 HaltState：缺失 / 非对象 → null（未知，不等于“未急停”）；零值字段缺省为未急停。 */
export function normalizeHalt(h) {
  if (!h || typeof h !== "object" || Array.isArray(h)) return null;
  return {
    halted: h.halted === true,
    sinceNs: typeof h.sinceNs === "string" || typeof h.sinceNs === "number" ? String(h.sinceNs) : null,
    reason: typeof h.reason === "string" ? h.reason : "",
    byClient: typeof h.byClient === "string" ? h.byClient : "",
  };
}

/**
 * 状态转换（纯函数，返回新对象）。action：
 * - { type: "watch", status }：事件流状态变化；
 * - { type: "snapshot", res, keepHalt }：GetStatus 成功；keepHalt 为 true 时不覆盖当前急停状态（快照发出之后急停状态已变过）；
 * - { type: "snapshotFailed" }：GetStatus 失败；
 * - { type: "halt", halt }：从 Halt / Resume 响应或 haltChanged 事件得到的急停状态；
 * - { type: "busy", busy } / { type: "notice", notice }。
 */
export function reduce(state, action) {
  switch (action.type) {
    case "watch":
      return { ...state, watch: action.status };
    case "snapshot": {
      const res = action.res && typeof action.res === "object" ? action.res : {};
      return {
        ...state,
        api: "ok",
        kernelVersion: typeof res.kernelVersion === "string" && res.kernelVersion ? res.kernelVersion : null,
        plugins: normalizePlugins(res.plugins),
        halt: action.keepHalt ? state.halt : normalizeHalt(res.halt),
      };
    }
    case "snapshotFailed":
      return { ...state, api: "failed" };
    case "halt":
      return { ...state, halt: normalizeHalt(action.halt) };
    case "busy":
      return { ...state, busy: action.busy };
    case "notice":
      return { ...state, notice: action.notice };
    default:
      return state;
  }
}

/** 连接状态：connecting | connected | reconnecting | unreachable。一元调用失败优先于事件流状态。 */
export function connectionOf(state) {
  if (state.api === "failed") return "unreachable";
  switch (state.watch) {
    case "connected":
      return "connected";
    case "reconnecting":
      return "reconnecting";
    case "failed":
    case "stopped":
      return "unreachable";
    default:
      return "connecting";
  }
}

/**
 * 状态 → 展示数据（纯函数）。remote 是 { kind, session? }（见 lib/remote.js），缺省为本机模式（不裁剪）：
 * 远程模式下，没有“解除急停”能力的角色（非 admin）看到的解除按钮是禁用的并带原因；未配对时急停按钮也不可用。
 */
export function viewModel(state, remote = { kind: "local" }) {
  const conn = connectionOf(state);

  // 急停显示是 fail-closed 的：从未读到状态，或内核无响应时最后一次读到的是“未急停”，都显示“未知”，
  // 不会让人误以为一切安全；最后一次读到“已急停”则继续显示已急停（更安全的方向），并标注可能过期。
  let mode;
  if (state.halt === null) mode = "unknown";
  else if (state.halt.halted) mode = "halted";
  else mode = conn === "unreachable" ? "unknown" : "running";

  let badge;
  let detail = "";
  if (mode === "halted") {
    badge = HALTED_TEXT;
    const parts = [`自 ${formatTimeNs(state.halt.sinceNs)}`];
    if (state.halt.byClient) parts.push(`来自 ${state.halt.byClient}`);
    if (state.halt.reason) parts.push(`原因：${state.halt.reason}`);
    if (conn === "unreachable") parts.push("内核未响应，状态可能已过期");
    detail = parts.join(" · ");
  } else if (mode === "running") {
    badge = "未急停";
  } else {
    badge = "急停状态未知";
  }

  const busy = state.busy;
  let button;
  if (busy === "halting") button = { action: "halt", label: "正在急停…", disabled: true };
  else if (busy === "resuming") button = { action: "resume", label: "正在解除…", disabled: true };
  else if (mode === "halted") button = { action: "resume", label: "解除急停", disabled: false };
  else button = { action: "halt", label: "急停", disabled: false };
  button.why = "";
  const caps = capabilitiesFor(remote);
  if (button.action === "halt" && !caps.halt) {
    button.disabled = true;
    button.why = denyReason("halt", remote);
  } else if (button.action === "resume" && !caps.resume) {
    button.disabled = true;
    button.why = denyReason("resume", remote);
  }

  const p = state.plugins;
  let pluginsText = "插件 —";
  let pluginsTitle = "";
  if (p) {
    const total = p.off + p.starting + p.active + p.paused + p.failed + p.incompatible;
    const abnormal = p.failed + p.incompatible;
    pluginsText = `插件 ${p.active}/${total} 活跃`;
    if (abnormal > 0) pluginsText += ` · ${abnormal} 异常`;
    pluginsTitle =
      `未启用 ${p.off} · 启动中 ${p.starting} · 活跃 ${p.active} · 已暂停 ${p.paused} · 失败 ${p.failed} · 不兼容 ${p.incompatible}`;
  }

  return {
    conn: remote.kind === "unauthenticated" ? "unreachable" : conn,
    // 未配对时不是“内核未响应”，而是根本没有会话
    connLabel: remote.kind === "unauthenticated" ? "未配对" : CONN_LABELS[conn],
    version: state.kernelVersion ? `内核 ${state.kernelVersion}` : "内核 —",
    pluginsText,
    pluginsTitle,
    mode,
    badge,
    detail,
    button,
    showReason: mode !== "halted",
    notice: state.notice,
    title: mode === "halted" ? `${HALTED_TEXT} · DuoHelm` : "DuoHelm",
  };
}

// ---------- 路由与页面 ----------

/**
 * 页面注册表。每项 { id, title, render(container, ctx) }；render 可返回 Promise，抛错由 mountSafe 隔离。
 * 首项是默认首页。ctx（每次挂载一个新的）：
 * - call(method, req, extra)：Connect 一元调用（已带超时与时钟；读取类调用应传 { signal: ctx.signal }）；
 * - signal：页面被卸载（切换路由、重试、stop）时取消，晚到的响应不应再改写 DOM；
 * - onLive(handler)：注册实时刷新处理器，handler({ kind, event? })，kind 为 "pluginStateChanged" | "taskRun" |
 *   "haltChanged"（事件流上的对应事件）或 "resync"（重连成功或收到 eventsDropped，上层应全量刷新快照）；
 *   每个页面只有一个处理器，卸载后自动失效。
 */
export const PAGES = [pluginsPage, tasksPage, auditPage];

/** "#/tasks" → "tasks"；未知或缺失回到首页（首项）。 */
export function routeFromHash(hash, pages) {
  const m = /^#\/([a-z0-9_-]+)$/.exec(String(hash ?? ""));
  const found = m && pages.find((p) => p.id === m[1]);
  return (found ?? pages[0]).id;
}

// ---------- 装配 ----------

function errMessage(e) {
  return e && typeof e === "object" && "message" in e && e.message ? String(e.message) : String(e);
}

/**
 * @param {{
 *   doc: Document, win: Window, storage?: Storage, pages?: typeof PAGES,
 *   call?: typeof callUnary, watch?: typeof watchEvents, confirm?: typeof confirmDialog,
 *   clock?: typeof defaultClock, fetch?: typeof fetch,
 *   probe?: typeof probeRemote, remoteApi?: ReturnType<typeof makeRemoteApi>, credentials?: CredentialsContainer,
 *   webauthn?: boolean, reauth?: typeof requestReauth, unlock?: typeof unlockSecretsFlow,
 * }} env
 */
export function createApp(env) {
  const { doc, win, storage, pages = PAGES, call = callUnary, watch = watchEvents, confirm = confirmDialog } = env;
  const clock = env.clock ?? defaultClock;
  const probe = env.probe ?? probeRemote;
  const reauth = env.reauth ?? requestReauth;
  const unlock = env.unlock ?? unlockSecretsFlow;
  // 远程模式的依赖：远程客户端、浏览器 WebAuthn 与二次验证框都可注入（测试里用替身，浏览器里取真实实现）
  const remoteDeps = {
    api: env.remoteApi ?? makeRemoteApi({ fetch: env.fetch, clock }),
    credentials: env.credentials ?? win.navigator?.credentials,
    webauthn: env.webauthn ?? webauthnSupported(win),
  };

  const els = {};
  for (const id of REQUIRED_IDS) {
    const el = doc.getElementById(id);
    if (!el) throw new Error(`index.html 缺少元素 #${id}`);
    els[id] = el;
  }

  let state = initialState();
  let stopped = false;
  let haltEpoch = 0; // 每次采纳新的急停状态加一，用于丢弃过期快照里的急停字段
  let themePref = loadThemePref(storage);
  let watcher = null;
  let pollTimer = null;
  let currentRoute = null;
  let viewCtl = null; // 当前页面的取消控制器：换页、重试、stop 时取消
  let liveHandler = null; // 当前页面注册的实时刷新处理器
  const abort = new AbortController();
  let runCtl = null; // 事件流与轮询的取消控制器：会话失效时只停这一层，配对后重新建立
  // 远程探测结果 { kind: local | remote | unauthenticated | unknown, session? }；探测完成之前按未知（最小权限）处理
  let remote = { kind: "unknown" };
  let unlocking = false;

  // extra.signal 仅用于可随 stop() 取消的只读调用（GetStatus）；Halt / Resume 不传，已发出的急停请求不被取消。
  const api = (method, req, extra = {}) =>
    call(method, req, { timeoutMs: CALL_TIMEOUT_MS, clock, ...(env.fetch ? { fetch: env.fetch } : {}), ...extra });

  // ----- 状态栏渲染（只写状态栏自己的元素；任何异常都不外抛） -----
  function renderStatus() {
    try {
      const vm = viewModel(state, remote);
      els["status-conn"].setAttribute("data-state", vm.conn);
      els["status-conn-text"].textContent = vm.connLabel;
      els["status-version"].textContent = vm.version;
      els["status-plugins"].textContent = vm.pluginsText;
      els["status-plugins"].setAttribute("title", vm.pluginsTitle);
      els["status-halt"].textContent = vm.badge;
      els["status-halt"].setAttribute("data-halt", vm.mode);
      els["status-halt-detail"].textContent = vm.detail;
      els.statusbar.setAttribute("data-halt", vm.mode);
      els["halt-button"].textContent = vm.button.label;
      els["halt-button"].setAttribute("data-action", vm.button.action);
      els["halt-button"].setAttribute("aria-busy", state.busy ? "true" : "false");
      if (vm.button.why) els["halt-button"].setAttribute("title", vm.button.why);
      else els["halt-button"].removeAttribute("title");
      toggleAttr(els["halt-button"], "disabled", vm.button.disabled);
      toggleAttr(els["halt-reason"], "hidden", !vm.showReason);
      const notice = els["status-notice"];
      notice.textContent = vm.notice ? vm.notice.text : "";
      notice.setAttribute("data-kind", vm.notice ? vm.notice.kind : "");
      toggleAttr(notice, "hidden", !vm.notice);
      doc.title = vm.title;
      renderRemoteBars();
    } catch (e) {
      console.error("状态栏渲染失败", e);
    }
  }

  // 风险横幅与密钥库锁定提示（远程模式专有；其他模式恒隐藏）
  function renderRemoteBars() {
    const banner = bannerView(remote);
    els["remote-banner"].textContent = banner.text;
    toggleAttr(els["remote-banner"], "hidden", !banner.visible);
    const sv = secretsView(remote);
    els["status-secrets"].textContent = sv.text;
    toggleAttr(els["status-secrets"], "hidden", !sv.visible);
    toggleAttr(els["status-unlock"], "hidden", !sv.visible);
    toggleAttr(els["status-unlock"], "disabled", !sv.canUnlock || unlocking);
    if (sv.why) els["status-unlock"].setAttribute("title", sv.why);
    else els["status-unlock"].removeAttribute("title");
  }

  function toggleAttr(el, name, on) {
    if (on) el.setAttribute(name, "");
    else el.removeAttribute(name);
  }

  function dispatch(action) {
    state = reduce(state, action);
    renderStatus();
  }

  function applyHalt(halt) {
    haltEpoch++;
    dispatch({ type: "halt", halt });
  }

  // ----- 快照刷新：合并并发请求，过期快照不覆盖较新的急停状态 -----
  let refreshing = false;
  let refreshAgain = false;
  async function refresh() {
    if (refreshing) {
      refreshAgain = true;
      return;
    }
    refreshing = true;
    try {
      do {
        refreshAgain = false;
        const epoch = haltEpoch;
        try {
          const res = await api("GetStatus", {}, { signal: abort.signal });
          if (stopped) return; // stop() 之后晚到的响应不再改写已停止实例的状态与 DOM
          const stale = epoch !== haltEpoch;
          dispatch({ type: "snapshot", res, keepHalt: stale });
          if (stale) refreshAgain = true;
        } catch (e) {
          if (stopped) return;
          dispatch({ type: "snapshotFailed" });
          // 远程会话被吊销 / 过期：立即重新探测，让界面落到“请重新配对”，而不是一直显示“内核未响应”
          if (e && e.code === "unauthenticated" && remote.kind === "remote") refreshSession();
        }
      } while (refreshAgain && !stopped);
    } finally {
      refreshing = false;
    }
  }

  function schedulePoll() {
    if (stopped || !runCtl) return;
    pollTimer = clock.setTimeout(async () => {
      pollTimer = null;
      await refresh();
      await refreshSession(); // 远程模式：角色变化、吊销与密钥库锁定态；本机模式立即返回
      schedulePoll();
    }, POLL_MS);
  }

  // ----- 远程会话 -----
  const probeOpts = () => ({ signal: abort.signal, clock, ...(env.fetch ? { fetch: env.fetch } : {}) });
  let sessionRefreshing = null;
  /** 重新探测远程会话（本机模式不探测）；并发调用合并。 */
  function refreshSession() {
    if (stopped || remote.kind === "local") return Promise.resolve();
    if (sessionRefreshing) return sessionRefreshing;
    sessionRefreshing = (async () => {
      try {
        const res = await probe(probeOpts());
        if (!stopped) await applyProbe(res);
      } finally {
        sessionRefreshing = null;
      }
    })();
    return sessionRefreshing;
  }

  const securityPg = env.securityPage ?? securityPage;
  /** 当前可见的页面：远程模式多一个“设备与安全”；未配对时没有页面。 */
  function activePages() {
    if (remote.kind === "remote") return [...pages, securityPg];
    if (remote.kind === "unauthenticated") return [];
    return pages;
  }

  /** 应用一次探测结果：切换模式、启停事件流与轮询、刷新导航 / 页面 / 状态栏。返回首次装配的完成 Promise。 */
  async function applyProbe(res) {
    const prev = remote;
    // 暂时性故障（网络、5xx）不推翻最后一次已知的远程会话：服务端仍逐请求裁决；下次轮询继续重试
    if (res.kind === "unknown" && prev.kind === "remote") return;
    remote = res.kind === "remote" ? { kind: "remote", session: res.session } : { kind: res.kind };
    if (remote.kind === "unauthenticated") {
      await showUnauth();
      return;
    }
    const firstStart = !runCtl;
    const roleChanged = prev.kind === "remote" && remote.kind === "remote" && prev.session.device.role !== remote.session.device.role;
    renderStatus();
    let first;
    if (firstStart || prev.kind !== remote.kind || roleChanged) {
      renderNav();
      first = renderRoute();
    } else {
      dispatchLive({ kind: "session" });
    }
    const initial = startRuntime();
    await Promise.all([first, initial]);
  }

  function showUnauth() {
    stopRuntime();
    state = initialState(); // 会话已失效：旧的状态与急停信息不再可信，回到“未知”
    if (viewCtl) viewCtl.abort();
    const ctl = new AbortController();
    viewCtl = ctl;
    liveHandler = null;
    currentRoute = null;
    renderNav();
    renderStatus();
    return mountSafe(els.view, (c) => renderUnauthenticated(c, { onPaired, fetch: env.fetch, signal: ctl.signal }), () => showUnauth());
  }

  async function onPaired() {
    const res = await probe(probeOpts());
    if (res.kind === "unauthenticated") {
      throw new Error("配对已被接受，但浏览器没有保存会话；请确认没有禁用 Cookie，并通过 HTTPS（或回环地址）访问");
    }
    await applyProbe(res);
  }

  async function unlockSecrets() {
    if (unlocking || remote.kind !== "remote" || !capabilitiesFor(remote).unlockSecrets) return false;
    unlocking = true;
    renderRemoteBars();
    try {
      const ok = await unlock(doc, remoteDeps, () => remote.session);
      // 成功：刷新锁定态；失败（含会话在解锁期间失效）：重新探测，失效时立即切到配对页而不是等下一次轮询
      await refreshSession();
      return ok;
    } finally {
      unlocking = false;
      renderRemoteBars();
    }
  }

  // ----- 事件流 -----
  // 事件分发给当前页面：处理器抛错只记日志，不影响状态栏与事件流。
  function dispatchLive(info) {
    const handler = liveHandler;
    if (!handler) return;
    try {
      handler(info);
    } catch (e) {
      console.error("页面实时刷新失败", e);
    }
  }

  function onEvent(ev) {
    if (ev.haltChanged) {
      const halt = normalizeHalt(ev.haltChanged.halt);
      if (halt) applyHalt(halt);
      else refresh();
      dispatchLive({ kind: "haltChanged", event: ev });
    } else if (ev.pluginStateChanged) {
      refresh();
      dispatchLive({ kind: "pluginStateChanged", event: ev });
    } else if (ev.taskRun) {
      dispatchLive({ kind: "taskRun", event: ev });
    }
  }

  // ----- 急停 / 解除 -----
  function failNotice(what, e) {
    dispatch({
      type: "notice",
      notice: { kind: "error", text: `${what}失败：${errMessage(e)}。可重试，或在终端运行 duohelm ${what === "急停" ? "halt" : "resume"}。` },
    });
  }

  async function doHalt() {
    if (state.busy || !capabilitiesFor(remote).halt) return;
    const { text, truncated } = truncateUtf8(cleanReason(els["halt-reason"].value), REASON_MAX_BYTES);
    dispatch({ type: "notice", notice: null });
    dispatch({ type: "busy", busy: "halting" });
    try {
      const res = await api("Halt", text ? { reason: text } : {});
      const halt = normalizeHalt(res && res.halt);
      if (!halt || !halt.halted) throw new Error("内核响应的状态不是已急停");
      applyHalt(halt);
      els["halt-reason"].value = "";
      if (truncated) dispatch({ type: "notice", notice: { kind: "info", text: `原因超过 ${REASON_MAX_BYTES} 字节，已截断后提交` } });
    } catch (e) {
      failNotice("急停", e);
      if (e && e.code === "unauthenticated" && remote.kind === "remote") refreshSession();
      refresh();
    } finally {
      dispatch({ type: "busy", busy: null });
    }
  }

  async function doResume() {
    if (state.busy || !capabilitiesFor(remote).resume) return;
    const answer = await confirm(doc, {
      title: "解除全局急停？",
      message: "解除后调度器将恢复放行任务触发；急停期间错过的触发不会补偿。请确认已排除急停原因。",
      confirmLabel: "解除急停",
      cancelLabel: "保持急停",
      danger: true,
      input: { label: "解除原因（可选）", placeholder: "例如：已排查完毕", maxLength: REASON_MAX_BYTES },
    });
    if (!answer.confirmed || state.busy) return;
    // 远程模式：解除急停是高危操作，须先完成二次验证（Passkey，或本机一次性确认码），授权令牌随请求头发出
    let extra = {};
    if (remote.kind === "remote") {
      const r = await reauth(
        doc,
        { title: "解除急停：二次验证", message: "解除急停属于高危操作，需要再验证一次。", action: ACTION_RESUME, session: remote.session, confirmLabel: "验证并解除" },
        remoteDeps,
      );
      if (!r || state.busy) return;
      extra = { headers: { [REAUTH_HEADER]: r.token } };
    }
    const { text, truncated } = truncateUtf8(cleanReason(answer.value), REASON_MAX_BYTES);
    dispatch({ type: "notice", notice: null });
    dispatch({ type: "busy", busy: "resuming" });
    try {
      const res = await api("Resume", text ? { reason: text } : {}, extra);
      const halt = normalizeHalt(res && res.halt);
      if (!halt || halt.halted) throw new Error("内核响应的状态仍是已急停");
      applyHalt(halt);
      if (truncated) dispatch({ type: "notice", notice: { kind: "info", text: `原因超过 ${REASON_MAX_BYTES} 字节，已截断后提交` } });
    } catch (e) {
      failNotice("解除急停", e);
      if (e && e.code === "unauthenticated" && remote.kind === "remote") refreshSession();
      refresh();
    } finally {
      dispatch({ type: "busy", busy: null });
    }
  }

  function onHaltClick() {
    const run = viewModel(state, remote).button.action === "resume" ? doResume : doHalt;
    run().catch((e) => console.error("急停操作异常", e));
  }

  // ----- 主题 -----
  function renderTheme() {
    applyTheme(doc, themePref);
    const label = `主题：${THEME_LABELS[themePref]}`;
    els["theme-toggle"].textContent = label;
    els["theme-toggle"].setAttribute("aria-label", `${label}（点击切换）`);
  }

  function onThemeClick() {
    themePref = nextThemePref(themePref);
    saveThemePref(storage, themePref);
    renderTheme();
  }

  // ----- 导航与页面 -----
  function renderNav() {
    const list = els["nav-list"];
    list.replaceChildren();
    for (const page of activePages()) {
      const li = doc.createElement("li");
      const a = doc.createElement("a");
      a.className = "nav-link";
      a.setAttribute("href", `#/${page.id}`);
      a.setAttribute("data-route", page.id);
      a.textContent = page.title;
      li.append(a);
      list.append(li);
    }
  }

  function markNav(id) {
    for (const li of els["nav-list"].children) {
      for (const a of li.children) {
        if (a.getAttribute("data-route") === id) a.setAttribute("aria-current", "page");
        else a.removeAttribute("aria-current");
      }
    }
  }

  function renderRoute() {
    const list = activePages();
    if (list.length === 0) return Promise.resolve(false); // 未配对：没有页面，由 showUnauth 接管视图
    const id = routeFromHash(win.location.hash, list);
    currentRoute = id;
    const page = list.find((p) => p.id === id);
    try {
      markNav(id);
    } catch (e) {
      console.error("导航渲染失败", e);
    }
    if (viewCtl) viewCtl.abort();
    const ctl = new AbortController();
    viewCtl = ctl;
    liveHandler = null;
    const ctx = {
      call: api,
      signal: ctl.signal,
      // 远程模式：当前能力（界面提示用，裁决在服务端）、会话与二次验证依赖
      caps: () => capabilitiesFor(remote),
      denyReason: (cap) => denyReason(cap, remote),
      remote: () => remote,
      deps: remoteDeps,
      refreshSession,
      unlockSecrets,
      onLive(handler) {
        if (viewCtl === ctl && !ctl.signal.aborted) liveHandler = handler;
      },
    };
    // 点“重试”重新走一遍路由挂载（新的 ctx 与取消控制器），而不是复用已失败页面的旧 ctx
    return mountSafe(els.view, (container) => page.render(container, ctx), () => renderRoute());
  }

  const onHashChange = () => {
    renderRoute();
  };
  const onUnlockClick = () => {
    unlockSecrets().catch((e) => console.error("解锁密钥库异常", e));
  };

  // ----- 事件流与轮询的生命周期（会话失效时停、重新配对后再启） -----
  function startRuntime() {
    if (runCtl || stopped) return Promise.resolve();
    const ctl = new AbortController();
    runCtl = ctl;
    watcher = watch({
      topicPrefixes: [],
      signal: ctl.signal,
      clock,
      ...(env.fetch ? { fetch: env.fetch } : {}),
      onEvent,
      onResync: (info) => {
        refresh();
        refreshSession();
        dispatchLive({ kind: "resync", reason: info && info.reason });
      },
      onStatusChange: (status) => {
        if (runCtl === ctl) dispatch({ type: "watch", status });
      },
    });
    const initial = refresh();
    schedulePoll();
    return initial;
  }

  function stopRuntime() {
    if (!runCtl) return;
    runCtl.abort();
    runCtl = null;
    if (pollTimer !== null) clock.clearTimeout(pollTimer);
    pollTimer = null;
  }

  return {
    els,
    getState: () => state,
    viewModel: () => viewModel(state, remote),
    get remote() {
      return remote;
    },
    refreshSession,
    get route() {
      return currentRoute;
    },
    refresh,
    renderRoute,
    haltNow: doHalt,
    resumeFlow: doResume,

    async start() {
      renderTheme();
      renderNav();
      renderStatus();
      els["halt-button"].addEventListener("click", onHaltClick);
      els["theme-toggle"].addEventListener("click", onThemeClick);
      els["status-unlock"].addEventListener("click", onUnlockClick);
      win.addEventListener("hashchange", onHashChange);
      // 先判定模式再启动事件流：未配对的远程浏览器不该去连必然 401 的事件流与轮询
      const res = await probe(probeOpts());
      if (stopped) return;
      await applyProbe(res);
    },

    stop() {
      stopped = true;
      abort.abort();
      stopRuntime();
      if (viewCtl) viewCtl.abort();
      liveHandler = null;
      els["status-unlock"].removeEventListener("click", onUnlockClick);
      els["halt-button"].removeEventListener("click", onHaltClick);
      els["theme-toggle"].removeEventListener("click", onThemeClick);
      win.removeEventListener("hashchange", onHashChange);
      return watcher ? watcher.done : Promise.resolve();
    },
  };
}

// ---------- 浏览器自启动 ----------

function safeLocalStorage() {
  try {
    return window.localStorage;
  } catch {
    return undefined; // 隐私模式 / 被禁用：主题偏好只在本次会话内生效
  }
}

if (typeof document !== "undefined" && typeof window !== "undefined" && document.getElementById("statusbar")) {
  createApp({ doc: document, win: window, storage: safeLocalStorage() })
    .start()
    .catch((e) => console.error("主壳启动失败", e));
}
