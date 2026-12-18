// 主壳的 UI 基础件：区域级错误边界 mountSafe、可访问的确认弹窗 confirmDialog、主题偏好与少量格式化工具。
//
// 零依赖，只经传入的 document / container 操作 DOM，所有文本一律用 textContent（不拼接 HTML），
// 因此不会引入脚本注入，也与严格 CSP（无内联脚本 / 样式）兼容。

const MAX_ERROR_CHARS = 300;

// ---------- 区域级错误边界 ----------

// 每个容器最近一次 mountSafe 的序号：较早发起的异步渲染晚到时，不得覆盖新的内容或错误提示。
const mountSeq = new WeakMap();

function errorText(err) {
  const raw = err && typeof err === "object" && "message" in err ? err.message : err;
  const text = String(raw ?? "未知错误");
  return text.length > MAX_ERROR_CHARS ? `${text.slice(0, MAX_ERROR_CHARS)}…` : text;
}

function renderFailure(container, err, retry) {
  const doc = container.ownerDocument;
  const box = doc.createElement("div");
  box.className = "region-error";
  box.setAttribute("role", "alert");
  const title = doc.createElement("p");
  title.className = "region-error-title";
  title.textContent = "已停止工作";
  const detail = doc.createElement("p");
  detail.className = "region-error-detail";
  detail.textContent = errorText(err);
  const button = doc.createElement("button");
  button.type = "button";
  button.className = "btn";
  button.setAttribute("data-action", "retry");
  button.textContent = "重试";
  button.addEventListener("click", retry);
  box.append(title, detail, button);
  container.replaceChildren(box);
}

/**
 * 区域级错误边界：在 container 里渲染 renderFn(container)；renderFn 同步抛错或返回的 Promise 被拒绝时，
 * 只把这个容器换成“已停止工作 · 重试”提示（半成品内容一并清掉），错误不会向外传播，
 * 因此页面或卡片的故障绝不会波及容器之外的区域（尤其是底部状态栏与急停按钮）。
 *
 * 点击“重试”：先调用 onRetry（若有）；onRetry 抛错或返回被拒绝的 Promise 时仍停留在错误提示。
 * 没有传 onRetry 时直接用同一个 renderFn 重新挂载。较早发起、较晚完成的异步渲染会被丢弃。
 *
 * @param {Element} container
 * @param {(container: Element) => void | Promise<void>} renderFn
 * @param {() => void | Promise<void>} [onRetry]
 * @returns {Promise<boolean>} 渲染成功为 true，失败为 false；永不 reject。
 */
export function mountSafe(container, renderFn, onRetry) {
  const seq = (mountSeq.get(container) ?? 0) + 1;
  mountSeq.set(container, seq);
  const current = () => mountSeq.get(container) === seq;

  const retry = async () => {
    if (!current()) return;
    if (typeof onRetry !== "function") {
      await mountSafe(container, renderFn, onRetry);
      return;
    }
    try {
      await onRetry();
    } catch (e) {
      if (current()) renderFailure(container, e, retry);
    }
  };
  const fail = (err) => {
    if (!current()) return false;
    try {
      renderFailure(container, err, retry);
    } catch (e) {
      // 连错误提示都画不出来（容器已不在文档中等）：吞掉，绝不外抛
      console.error("渲染错误提示失败", e);
    }
    return false;
  };

  container.replaceChildren();
  let result;
  try {
    result = renderFn(container);
  } catch (e) {
    return Promise.resolve(fail(e));
  }
  if (result && typeof result.then === "function") {
    return Promise.resolve(result).then(
      () => current(),
      (e) => fail(e),
    );
  }
  return Promise.resolve(true);
}

// ---------- 确认弹窗 ----------

const openDialogs = new WeakMap(); // document -> 当前打开的弹窗的 cancel 函数
let nextDialogId = 1;

function isFocusable(el) {
  if (!el || el.nodeType !== 1) return false;
  if (el.hasAttribute("disabled") || el.hasAttribute("hidden")) return false;
  const tag = String(el.tagName).toLowerCase();
  if (tag === "button" || tag === "input" || tag === "select" || tag === "textarea") return true;
  if (tag === "a") return el.hasAttribute("href");
  const tabindex = el.getAttribute("tabindex");
  return tabindex !== null && tabindex !== "-1";
}

export function focusableIn(root) {
  const out = [];
  const walk = (node) => {
    for (const child of node.children ?? []) {
      // 带 hidden 的节点整棵子树都不可聚焦（如被隐藏的 <label> 里的 <input>）
      if (child.hasAttribute && child.hasAttribute("hidden")) continue;
      if (isFocusable(child)) out.push(child);
      walk(child);
    }
  };
  walk(root);
  return out;
}

/**
 * 可访问的确认弹窗（role="dialog" aria-modal）：打开时焦点移入弹窗（默认落在“取消”上，避免回车误确认），
 * Tab / Shift+Tab 在弹窗内循环，ESC、点击遮罩或“取消”都视为取消，关闭后焦点还给打开前的元素。
 * 同一 document 同时只会有一个弹窗：再次打开会先把前一个按取消关闭。
 *
 * @param {Document} doc
 * @param {{title: string, message?: string, confirmLabel?: string, cancelLabel?: string,
 *          danger?: boolean, input?: {label: string, placeholder?: string, maxLength?: number},
 *          initialFocus?: "cancel" | "confirm" | "input"}} opts
 * @returns {Promise<{confirmed: boolean, value: string}>} 永不 reject；取消时 confirmed 为 false。
 */
export function confirmDialog(doc, opts) {
  const previous = openDialogs.get(doc);
  if (previous) previous();

  const {
    title,
    message = "",
    confirmLabel = "确认",
    cancelLabel = "取消",
    danger = false,
    input = null,
    initialFocus = "cancel",
  } = opts;
  const opener = doc.activeElement ?? null;

  const backdrop = doc.createElement("div");
  backdrop.className = "modal-backdrop";
  const dialog = doc.createElement("div");
  dialog.className = danger ? "modal modal-danger" : "modal";
  dialog.setAttribute("role", "dialog");
  dialog.setAttribute("aria-modal", "true");
  dialog.setAttribute("tabindex", "-1"); // 可被点击聚焦，焦点留在弹窗内部而不是掉到 body
  const titleId = `dialog-title-${nextDialogId++}`;
  dialog.setAttribute("aria-labelledby", titleId);

  const heading = doc.createElement("h2");
  heading.id = titleId;
  heading.className = "modal-title";
  heading.textContent = title;
  dialog.append(heading);

  if (message) {
    const body = doc.createElement("p");
    body.id = `${titleId}-desc`;
    body.className = "modal-message";
    body.textContent = message;
    dialog.setAttribute("aria-describedby", body.id);
    dialog.append(body);
  }

  let field = null;
  if (input) {
    const label = doc.createElement("label");
    label.className = "modal-field";
    const caption = doc.createElement("span");
    caption.textContent = input.label;
    field = doc.createElement("input");
    field.type = "text";
    field.autocomplete = "off";
    field.setAttribute("data-role", "dialog-input");
    if (input.placeholder) field.placeholder = input.placeholder;
    if (input.maxLength) field.maxLength = input.maxLength;
    label.append(caption, field);
    dialog.append(label);
  }

  const actions = doc.createElement("div");
  actions.className = "modal-actions";
  const cancelButton = doc.createElement("button");
  cancelButton.type = "button";
  cancelButton.className = "btn";
  cancelButton.setAttribute("data-action", "cancel");
  cancelButton.textContent = cancelLabel;
  const confirmButton = doc.createElement("button");
  confirmButton.type = "button";
  confirmButton.className = danger ? "btn btn-danger" : "btn btn-primary";
  confirmButton.setAttribute("data-action", "confirm");
  confirmButton.textContent = confirmLabel;
  actions.append(cancelButton, confirmButton);
  dialog.append(actions);
  backdrop.append(dialog);

  return new Promise((resolve) => {
    let closed = false;
    const close = (confirmed) => {
      if (closed) return;
      closed = true;
      doc.removeEventListener("keydown", onKeyDown);
      if (openDialogs.get(doc) === cancel) openDialogs.delete(doc);
      backdrop.remove();
      if (opener && typeof opener.focus === "function") opener.focus();
      resolve({ confirmed, value: confirmed && field ? field.value : "" });
    };
    const cancel = () => close(false);
    openDialogs.set(doc, cancel);

    cancelButton.addEventListener("click", cancel);
    confirmButton.addEventListener("click", () => close(true));
    // 只有直接点在遮罩本身（不是弹窗内部）才算取消
    backdrop.addEventListener("click", (ev) => {
      if (ev.target === backdrop) cancel();
    });
    // 挂在 document 上而不是 dialog 上：点击弹窗标题 / 空白处或更高 z-index 的状态栏后，焦点会落到 body 或
    // 弹窗外，此时键盘事件不经过 dialog；挂在 document 才能让 ESC 与 Tab 焦点陷阱始终有效。close() 时移除。
    const onKeyDown = (ev) => {
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        cancel();
        return;
      }
      if (ev.key === "Enter" && field && ev.target === field) {
        // 中文等输入法组合态下的回车是“上屏 / 选词”，不是确认；keyCode 229 兼容旧 WebKit / Chromium。
        if (ev.isComposing || ev.keyCode === 229) return;
        ev.preventDefault();
        close(true);
        return;
      }
      if (ev.key !== "Tab") return;
      const items = focusableIn(dialog);
      if (items.length === 0) return;
      const first = items[0];
      const last = items[items.length - 1];
      const active = doc.activeElement;
      if (ev.shiftKey && (active === first || !items.includes(active))) {
        ev.preventDefault();
        last.focus();
      } else if (!ev.shiftKey && (active === last || !items.includes(active))) {
        ev.preventDefault();
        first.focus();
      }
    };
    doc.addEventListener("keydown", onKeyDown);

    doc.body.append(backdrop);
    const target = initialFocus === "input" && field ? field : initialFocus === "confirm" ? confirmButton : cancelButton;
    target.focus();
  });
}

// ---------- 主题偏好 ----------

export const THEME_KEY = "duohelm.theme";
export const THEME_PREFS = ["system", "light", "dark"];
export const THEME_LABELS = { system: "跟随系统", light: "浅色", dark: "深色" };

/** 读取主题偏好；storage 不可用（隐私模式抛错）或值非法一律回退为 "system"。 */
export function loadThemePref(storage) {
  try {
    const v = storage && storage.getItem(THEME_KEY);
    return THEME_PREFS.includes(v) ? v : "system";
  } catch {
    return "system";
  }
}

/** 保存主题偏好；失败（配额 / 隐私模式）时静默，偏好仍在本次会话内生效。 */
export function saveThemePref(storage, pref) {
  try {
    if (storage && THEME_PREFS.includes(pref)) storage.setItem(THEME_KEY, pref);
  } catch {
    // 无法持久化不影响使用
  }
}

/** 循环切换：system → light → dark → system。 */
export function nextThemePref(pref) {
  const i = THEME_PREFS.indexOf(pref);
  return THEME_PREFS[(i + 1) % THEME_PREFS.length];
}

/** 把偏好应用到 <html data-theme>：system 移除属性（交给 prefers-color-scheme），light / dark 强制。 */
export function applyTheme(doc, pref) {
  const root = doc.documentElement;
  if (pref === "light" || pref === "dark") root.setAttribute("data-theme", pref);
  else root.removeAttribute("data-theme");
}

// ---------- 格式化工具 ----------

const pad = (n, width = 2) => String(n).padStart(width, "0");

/**
 * 把 Unix 纳秒（int64 十进制字符串或数字）格式化为本地时间 "YYYY-MM-DD HH:mm:ss"。
 * 缺失、非数字或超出 Date 范围时返回 "—"，不抛错（读取失败就是未知，不是 0 时刻）。
 */
export function formatTimeNs(ns) {
  if (ns === undefined || ns === null || ns === "") return "—";
  let ms;
  try {
    const big = BigInt(ns);
    if (big <= 0n) return "—"; // proto3 时间戳零值是“未设置”，不是 1970 年
    ms = Number(big / 1_000_000n);
  } catch {
    return "—";
  }
  const d = new Date(ms);
  if (!Number.isFinite(d.getTime())) return "—";
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

/** 清洗用户输入的“原因”：控制字符换成空格并合并空白、去首尾空白（服务端拒绝含控制字符的文本）。 */
export function cleanReason(text) {
  return String(text ?? "")
    .replace(/[\p{Cc}\p{Zl}\p{Zp}]/gu, " ")
    .replace(/\s+/g, " ")
    .trim();
}

/** 把文本按 UTF-8 字节数截到不超过 maxBytes，且不切断一个码点。返回 { text, truncated }。 */
export function truncateUtf8(text, maxBytes) {
  const enc = new TextEncoder();
  if (enc.encode(text).length <= maxBytes) return { text, truncated: false };
  let out = "";
  let used = 0;
  for (const ch of text) {
    const n = enc.encode(ch).length;
    if (used + n > maxBytes) break;
    out += ch;
    used += n;
  }
  return { text: out, truncated: true };
}
