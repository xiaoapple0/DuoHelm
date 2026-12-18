// 远程模式的页面与交互（Issue #86 R3c）：
//   - renderUnauthenticated：未配对 / 会话失效提示页（粘贴一次性链接后点“确认配对”，以 POST 兑换，防预览误消费）；
//   - requestReauth：高危操作统一的二次验证框（自动判断 Passkey 是否可用，否则切本机一次性确认码）；
//   - unlockSecretsFlow：密钥库远程解锁表单（口令 + 二次验证，口令只以字节形式发送并立即清零）；
//   - render：“设备与安全”页（已配对设备与最近访问时间、admin 绑定 Passkey、密钥库状态）。
//
// 所有文本只经 textContent / 属性写入；外部依赖（远程客户端、navigator.credentials、fetch）都由 deps 注入，便于离线测试。
// 界面上的角色裁剪只是提示，真正的裁决在服务端。

import { focusableIn, formatTimeNs } from "../lib/ui.js";
import {
  ACTION_UNLOCK,
  ROLE_LABELS,
  capabilitiesFor,
  denyReason,
  isCeremonyCancelled,
  parsePairInput,
  passkeyAssert,
  passkeyRegister,
  redeemConfirmCode,
  reauthPlan,
  secretsView,
  submitPairing,
} from "../lib/remote.js";
import { errText, h } from "./common.js";

function button(doc, label, action, cls = "btn") {
  const b = h(doc, "button", cls, label);
  b.type = "button";
  b.setAttribute("data-action", action);
  return b;
}

function setHidden(el, hidden) {
  if (hidden) el.setAttribute("hidden", "");
  else el.removeAttribute("hidden");
}

/** 把错误整理成给人看的一行；限速锁定时带上剩余等待秒数。 */
function failText(e) {
  const base = errText(e);
  return e && e.retryAfterSec ? `${base}（约 ${Math.ceil(e.retryAfterSec)} 秒后可再试）` : base;
}

// ---------- 未登录：配对 / 会话失效提示页 ----------

/**
 * @param {Element} container
 * @param {{onPaired: () => void | Promise<void>, fetch?: typeof fetch, signal?: AbortSignal}} deps
 */
export function renderUnauthenticated(container, deps) {
  const doc = container.ownerDocument;
  const box = h(doc, "section", "pair-page");
  box.setAttribute("data-page", "unauthenticated");
  box.append(h(doc, "h1", "page-title", "此浏览器尚未配对或会话已失效"));
  box.append(
    h(doc, "p", "", "远程管理要求每个浏览器先配对：没有配对过、设备已被吊销或会话已过期时，都需要重新配对。在配对之前，状态、插件与急停均不可用。"),
  );
  const steps = h(doc, "ol", "pair-steps");
  steps.append(
    h(doc, "li", "", "在运行 DuoHelm 的主机上执行 duohelm remote pair --role <readonly|ops|admin> --name <设备名>，得到一次性配对链接（有效期短，只能使用一次）。"),
    h(doc, "li", "", "把链接粘贴到下面，点击“确认配对”。也可以直接在此浏览器打开该链接，页面同样会先让你确认再配对。"),
  );
  box.append(steps);

  const label = h(doc, "label", "pair-field");
  label.append(h(doc, "span", "", "配对链接"));
  const input = h(doc, "input", "pair-input");
  input.type = "text";
  input.autocomplete = "off";
  input.spellcheck = false;
  input.setAttribute("data-role", "pair-link");
  input.setAttribute("placeholder", "https://…/pair/…");
  label.append(input);
  const confirm = button(doc, "确认配对", "pair", "btn btn-primary");
  const status = h(doc, "p", "pair-status", "");
  status.setAttribute("role", "alert");
  setHidden(status, true);
  box.append(label, confirm, status);
  container.append(box);

  const show = (text) => {
    status.textContent = text;
    setHidden(status, !text);
  };
  let busy = false;
  confirm.addEventListener("click", async () => {
    if (busy) return;
    const token = parsePairInput(input.value);
    input.value = ""; // 令牌不在页面上停留，也不进入任何其他位置
    if (!token) {
      show("没有找到有效的配对链接，请粘贴 duohelm remote pair 输出的完整链接。");
      return;
    }
    busy = true;
    confirm.setAttribute("disabled", "");
    show("正在配对…");
    try {
      await submitPairing(token, { fetch: deps.fetch, signal: deps.signal });
      show("");
      await deps.onPaired();
    } catch (e) {
      show(failText(e));
    } finally {
      busy = false;
      confirm.removeAttribute("disabled");
    }
  });
}

// ---------- 高危操作二次验证框 ----------

let nextDialogId = 1;

/**
 * 统一的高危操作二次验证框。返回 { token, passphrase? }（用户完成验证）或 null（取消）；永不 reject。
 * 路径选择见 reauthPlan：Passkey 可用就优先 Passkey，否则（或用户主动切换 / Passkey 失败后）使用本机一次性确认码。
 * 验证失败留在框内显示原因，可重试或切换路径；授权令牌单次有效且很快过期，调用方应立即用它发起高危请求。
 *
 * @param {Document} doc
 * @param {{title: string, message?: string, action: string, session: import("../lib/types").RemoteSession,
 *          passphrase?: {label: string}, error?: string, confirmLabel?: string}} opts
 * @param {{api: {call: Function}, credentials?: CredentialsContainer, webauthn: boolean}} deps
 */
export function requestReauth(doc, opts, deps) {
  const plan = reauthPlan(opts.session, { webauthn: deps.webauthn });
  const opener = doc.activeElement ?? null;
  let mode = plan.primary;

  const backdrop = h(doc, "div", "modal-backdrop");
  const dialog = h(doc, "div", "modal modal-danger");
  dialog.setAttribute("role", "dialog");
  dialog.setAttribute("aria-modal", "true");
  dialog.setAttribute("tabindex", "-1");
  dialog.setAttribute("data-dialog", "reauth");
  const titleId = `reauth-title-${nextDialogId++}`;
  dialog.setAttribute("aria-labelledby", titleId);
  const heading = h(doc, "h2", "modal-title", opts.title);
  heading.id = titleId;
  dialog.append(heading);
  if (opts.message) dialog.append(h(doc, "p", "modal-message", opts.message));

  let passField = null;
  if (opts.passphrase) {
    const label = h(doc, "label", "modal-field");
    label.append(h(doc, "span", "", opts.passphrase.label));
    passField = h(doc, "input", "");
    passField.type = "password";
    passField.autocomplete = "off";
    passField.setAttribute("data-role", "passphrase");
    label.append(passField);
    dialog.append(label);
  }

  const verify = h(doc, "div", "reauth-verify");
  verify.setAttribute("data-mode", mode);
  const verifyTitle = h(doc, "p", "reauth-title", "");
  const verifyNote = h(doc, "p", "modal-message", "");
  const codeLabel = h(doc, "label", "modal-field");
  codeLabel.append(h(doc, "span", "", "本机一次性确认码"));
  const codeField = h(doc, "input", "");
  codeField.type = "text";
  codeField.autocomplete = "off";
  codeField.spellcheck = false;
  codeField.setAttribute("data-role", "confirm-code");
  codeField.setAttribute("placeholder", "8 位，例如 7K3M-9QXA");
  codeLabel.append(codeField);
  verify.append(verifyTitle, verifyNote, codeLabel);
  dialog.append(verify);

  const errBox = h(doc, "p", "modal-error", "");
  errBox.setAttribute("role", "alert");
  dialog.append(errBox);

  const actions = h(doc, "div", "modal-actions");
  const cancelBtn = button(doc, "取消", "cancel");
  const switchBtn = button(doc, "", "switch", "btn btn-ghost");
  const okBtn = button(doc, opts.confirmLabel ?? "验证并继续", "confirm", "btn btn-danger");
  actions.append(cancelBtn, switchBtn, okBtn);
  dialog.append(actions);
  backdrop.append(dialog);

  const showError = (text) => {
    errBox.textContent = text;
    setHidden(errBox, !text);
  };
  function layout() {
    verify.setAttribute("data-mode", mode);
    if (mode === "passkey") {
      verifyTitle.textContent = "使用已绑定的 Passkey 验证";
      verifyNote.textContent = "浏览器会提示你完成指纹、面容或设备 PIN 验证。";
      setHidden(codeLabel, true);
      okBtn.textContent = "用 Passkey 验证";
      switchBtn.textContent = "改用本机确认码";
      setHidden(switchBtn, false);
    } else {
      verifyTitle.textContent = "使用本机一次性确认码验证";
      verifyNote.textContent = plan.note || "在运行 DuoHelm 的主机上执行 duohelm remote confirm-code，把输出的确认码填到这里（有效期很短，只能使用一次）。";
      setHidden(codeLabel, false);
      okBtn.textContent = opts.confirmLabel ?? "验证并继续";
      switchBtn.textContent = "改用 Passkey";
      setHidden(switchBtn, !plan.canUsePasskey);
    }
  }
  layout();
  showError(opts.error ?? "");

  return new Promise((resolve) => {
    let closed = false;
    let busy = false;
    const close = (value) => {
      if (closed) return;
      closed = true;
      doc.removeEventListener("keydown", onKeyDown);
      if (passField) passField.value = "";
      codeField.value = "";
      backdrop.remove();
      if (opener && typeof opener.focus === "function") opener.focus();
      resolve(value);
    };
    const setBusy = (on) => {
      busy = on;
      for (const b of [cancelBtn, switchBtn, okBtn]) {
        if (on) b.setAttribute("disabled", "");
        else b.removeAttribute("disabled");
      }
      okBtn.setAttribute("aria-busy", on ? "true" : "false");
    };

    async function submit() {
      if (busy) return;
      let pass = null;
      if (passField) {
        pass = new TextEncoder().encode(passField.value);
        if (pass.length === 0) {
          showError("请输入口令。");
          passField.focus();
          return;
        }
      }
      showError("");
      setBusy(true);
      try {
        const token = mode === "passkey" ? await passkeyAssert(deps.api, deps.credentials, opts.action) : await redeemConfirmCode(deps.api, opts.action, codeField.value);
        if (passField) passField.value = "";
        close({ token, ...(pass ? { passphrase: pass } : {}) });
      } catch (e) {
        pass?.fill(0);
        showError(mode === "passkey" && isCeremonyCancelled(e) ? "Passkey 验证已取消或超时，可以重试，或改用本机确认码。" : failText(e));
        if (mode === "code") codeField.value = "";
        setBusy(false);
      }
    }

    cancelBtn.addEventListener("click", () => close(null));
    okBtn.addEventListener("click", submit);
    switchBtn.addEventListener("click", () => {
      if (busy) return;
      mode = mode === "passkey" ? "code" : "passkey";
      showError("");
      layout();
    });
    backdrop.addEventListener("click", (ev) => {
      if (ev.target === backdrop && !busy) close(null);
    });
    const onKeyDown = (ev) => {
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        if (!busy) close(null);
        return;
      }
      if (ev.key === "Enter" && (ev.target === codeField || ev.target === passField)) {
        if (ev.isComposing || ev.keyCode === 229) return; // 输入法组合态的回车只是上屏
        ev.preventDefault();
        submit();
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
    (passField ?? (mode === "code" ? codeField : okBtn)).focus();
  });
}

// ---------- 密钥库远程解锁 ----------

/**
 * 解锁表单：口令 + 二次验证 → 一次性授权令牌 → 以原始字节提交。口令只存在于输入框与一个 Uint8Array，提交后立即清零。
 * 授权令牌单次有效：口令错误时令牌已被消耗，所以回到表单（带原因）重新验证。返回 true 表示已解锁，false 表示用户取消
 * 或会话已失效（getSession() 取不到会话、或服务端返回 unauthenticated：此时不再重弹表单，由上层重新探测会话并切到配对页）。
 * @param {Document} doc
 * @param {{api: {call: Function, unlock: Function}, credentials?: CredentialsContainer, webauthn: boolean}} deps
 * @param {() => import("../lib/types").RemoteSession | undefined} getSession
 */
export async function unlockSecretsFlow(doc, deps, getSession) {
  let error = "";
  for (;;) {
    const session = getSession();
    if (!session) return false; // 会话在两轮之间失效（被吊销 / 过期）
    const r = await requestReauth(
      doc,
      {
        title: "解锁密钥库",
        message: "输入密钥库口令并完成二次验证。口令只经 HTTPS 发送到内核内存，不落盘，也不会写入日志与审计。",
        action: ACTION_UNLOCK,
        session,
        passphrase: { label: "密钥库口令" },
        confirmLabel: "验证并解锁",
        error,
      },
      deps,
    );
    if (!r) return false;
    try {
      await deps.api.unlock(r.passphrase, r.token);
      return true;
    } catch (e) {
      if (e && e.reason === "already_unlocked") return true;
      if (e && e.code === "unauthenticated") return false;
      error = e && e.reason === "bad_passphrase" ? "口令错误。验证已使用，请重新验证后再试。" : `解锁失败：${failText(e)}`;
    } finally {
      r.passphrase.fill(0);
    }
  }
}

// ---------- “设备与安全”页 ----------

function cell(doc, text, cls) {
  return h(doc, "td", cls ?? "", text);
}

function sectionOf(doc, title) {
  const s = h(doc, "section", "sec-section");
  s.append(h(doc, "h2", "sec-title", title));
  return s;
}

function line(doc, label, value) {
  const p = h(doc, "p", "sec-line");
  p.append(h(doc, "span", "muted", `${label}：`), h(doc, "span", "", value));
  return p;
}

/**
 * 页面渲染入口。ctx 额外提供：remote()（当前 { kind, session }）、deps（api / credentials / webauthn）、
 * refreshSession()（重新拉取会话信息）、unlockSecrets()（打开解锁表单，成功后返回 true）。
 */
export async function render(container, ctx) {
  const doc = container.ownerDocument;
  const title = h(doc, "h1", "page-title", "设备与安全");
  const body = h(doc, "div", "sec-body");
  const note = h(doc, "p", "page-banner", "");
  note.setAttribute("role", "status");
  setHidden(note, true);
  container.append(title, note, body);
  let busy = false;

  const say = (text) => {
    note.textContent = text;
    setHidden(note, !text);
  };

  function draw() {
    const remote = ctx.remote();
    body.replaceChildren();
    if (remote.kind !== "remote") {
      body.append(h(doc, "p", "empty muted", "当前不是远程会话，没有可显示的设备信息。"));
      return;
    }
    const session = remote.session;
    const caps = capabilitiesFor(remote);

    const me = sectionOf(doc, "本设备");
    me.append(line(doc, "名称", session.device.name || "（未命名）"), line(doc, "角色", `${ROLE_LABELS[session.device.role]}（${session.device.role}）`));
    me.append(
      h(
        doc,
        "p",
        "muted",
        session.device.role === "readonly" ? "只读设备：可以查看一切并使用一键急停，其他写操作都被禁用。" : "新增、吊销设备与修改角色只能在运行 DuoHelm 的主机上用 duohelm remote 命令完成，远程界面不提供。",
      ),
    );
    body.append(me);

    const devs = sectionOf(doc, "已配对设备");
    const wrap = h(doc, "div", "table-scroll");
    const table = h(doc, "table", "data-table");
    const head = h(doc, "tr", "");
    for (const t of ["名称", "角色", "最近访问", "配对时间"]) head.append(h(doc, "th", "", t));
    const thead = h(doc, "thead", "");
    thead.append(head);
    table.append(thead);
    const tbody = h(doc, "tbody", "");
    for (const d of session.devices) {
      const tr = h(doc, "tr", "");
      tr.setAttribute("data-device", d.deviceId);
      const name = cell(doc, d.name || "（未命名）");
      if (d.current) name.append(h(doc, "span", "tag", "本设备"));
      tr.append(name, cell(doc, ROLE_LABELS[d.role]), cell(doc, formatTimeNs(d.lastSeenNs), "mono"), cell(doc, formatTimeNs(d.createdAtNs), "mono"));
      tbody.append(tr);
    }
    table.append(tbody);
    wrap.append(table);
    devs.append(wrap);
    if (!caps.devices) devs.append(h(doc, "p", "muted", `${denyReason("devices", remote)}，这里只显示本设备。`));
    body.append(devs);

    const pk = sectionOf(doc, "Passkey");
    const pki = session.passkey;
    if (pki.available) {
      pk.append(line(doc, "域名", pki.rpId), line(doc, "本设备已绑定", `${pki.registered} 个`));
    } else {
      pk.append(h(doc, "p", "muted", pki.hint || "当前访问方式不支持 Passkey，高危操作请使用本机确认码。"));
    }
    const bind = button(doc, "绑定 Passkey", "bind-passkey", "btn btn-primary");
    const canBind = caps.bindPasskey && pki.available && ctx.deps.webauthn;
    if (!canBind) {
      bind.setAttribute("disabled", "");
      bind.setAttribute("title", !caps.bindPasskey ? denyReason("bindPasskey", remote) : !pki.available ? pki.hint || "当前访问方式不支持 Passkey" : "此浏览器不支持 WebAuthn");
    } else {
      bind.addEventListener("click", async () => {
        if (busy) return;
        busy = true;
        bind.setAttribute("disabled", "");
        say("请在浏览器提示里完成 Passkey 绑定…");
        try {
          await passkeyRegister(ctx.deps.api, ctx.deps.credentials);
          say("Passkey 已绑定。之后高危操作可以直接用它验证。");
          await ctx.refreshSession();
        } catch (e) {
          say(isCeremonyCancelled(e) ? "Passkey 绑定已取消或超时。" : `Passkey 绑定失败：${failText(e)}`);
        } finally {
          busy = false;
          if (!ctx.signal.aborted) draw();
        }
      });
    }
    pk.append(bind);
    body.append(pk);

    const sv = secretsView(remote);
    const sec = sectionOf(doc, "密钥库");
    if (!session.secrets.supported) {
      sec.append(h(doc, "p", "muted", "此内核的密钥库在启动时已打开，不需要远程解锁。"));
    } else {
      sec.append(line(doc, "状态", session.secrets.locked ? "已锁定" : "已解锁"));
      if (sv.visible) {
        const unlock = button(doc, "解锁密钥库", "unlock-secrets", "btn btn-primary");
        if (!sv.canUnlock) {
          unlock.setAttribute("disabled", "");
          unlock.setAttribute("title", sv.why);
        } else {
          unlock.addEventListener("click", async () => {
            if (busy) return;
            busy = true;
            try {
              if (await ctx.unlockSecrets()) say("密钥库已解锁。");
            } catch (e) {
              say(`解锁失败：${failText(e)}`); // 不外抛，避免未处理拒绝
            } finally {
              busy = false;
              if (!ctx.signal.aborted) draw();
            }
          });
        }
        sec.append(unlock);
        if (!sv.canUnlock) sec.append(h(doc, "p", "muted", sv.why));
      }
    }
    body.append(sec);
  }

  draw();
  ctx.onLive?.((ev) => {
    if (ev.kind === "session" || ev.kind === "resync") draw();
  });
}

export default { id: "security", title: "设备与安全", render };
