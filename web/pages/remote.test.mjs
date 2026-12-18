// pages/remote.js 的离线单测：未登录配对页、高危二次验证框（Passkey / 确认码回退）、密钥库解锁表单与“设备与安全”页（含锁定态渲染）。
import assert from "node:assert/strict";
import test from "node:test";

import { FakeEvent, settle } from "../lib/fakedom.testutil.mjs";
import { ACTION_RESUME, ACTION_UNLOCK, normalizeSession } from "../lib/remote.js";
import { all, byAttr, makeCtx, mount, text } from "./pages.testutil.mjs";
import remotePage, { render, renderUnauthenticated, requestReauth, unlockSecretsFlow } from "./remote.js";

const TOKEN = "B".repeat(43);

const dev = (role, over = {}) => ({ deviceId: "d1", name: "手机", role, createdAtNs: "1790000000000000000", lastSeenNs: "1790000100000000000", current: true, ...over });
const sessionOf = (role = "admin", over = {}) =>
  normalizeSession({
    device: dev(role),
    devices: [dev(role)],
    listenNonLoopback: true,
    secrets: { supported: true, locked: false, backend: "file" },
    passkey: { available: true, rpId: "nas.ts.net", registered: 1 },
    ...over,
  });

const find = (root, attr, value) => byAttr(root, attr, value)[0];
const btn = (root, action) => find(root, "data-action", action);
const isHidden = (el) => el.hasAttribute("hidden");

// ---------- 未登录：配对页 ----------

test("配对页：渲染不发任何请求；说明配对步骤，链接只在点击“确认配对”时以 POST 兑换", async () => {
  const { container } = mount();
  const fetched = [];
  let paired = 0;
  renderUnauthenticated(container, {
    onPaired: async () => void paired++,
    fetch: async (url, init) => (fetched.push({ url, init }), { type: "opaqueredirect", status: 0 }),
  });
  assert.equal(fetched.length, 0, "渲染本身（相当于 GET 预览）不得消费令牌");
  assert.match(text(container), /尚未配对或会话已失效/);
  assert.match(text(container), /duohelm remote pair/);
  const input = find(container, "data-role", "pair-link");
  input.value = `https://nas.ts.net:8443/pair/${TOKEN}`;
  btn(container, "pair").click();
  await settle();
  assert.equal(fetched.length, 1);
  assert.equal(fetched[0].url, `/pair/${TOKEN}`);
  assert.equal(fetched[0].init.method, "POST");
  assert.equal(input.value, "", "令牌不在页面输入框里停留");
  assert.equal(paired, 1);
  assert.equal(text(container).includes(TOKEN), false);
});

test("配对页：粘贴内容不含有效令牌时不发请求；服务端拒绝时显示原因且不回显令牌", async () => {
  const { container } = mount();
  const fetched = [];
  renderUnauthenticated(container, {
    onPaired: async () => assert.fail("失败时不得进入已配对流程"),
    fetch: async (url) => (fetched.push(url), { type: "basic", status: 404 }),
  });
  const input = find(container, "data-role", "pair-link");
  const status = find(container, "role", "alert");
  input.value = "not a link";
  btn(container, "pair").click();
  await settle();
  assert.equal(fetched.length, 0);
  assert.match(text(status), /没有找到有效的配对链接/);
  input.value = `/pair/${TOKEN}`;
  btn(container, "pair").click();
  await settle();
  assert.equal(fetched.length, 1);
  assert.match(text(status), /无效、已过期或已使用/);
  assert.equal(text(container).includes(TOKEN), false);
  assert.equal(btn(container, "pair").hasAttribute("disabled"), false, "失败后可再次尝试");
});

test("配对页：onPaired 抛错（会话没建立）时在页内显示原因", async () => {
  const { container } = mount();
  renderUnauthenticated(container, {
    onPaired: async () => {
      throw new Error("浏览器没有保存会话");
    },
    fetch: async () => ({ type: "opaqueredirect", status: 0 }),
  });
  find(container, "data-role", "pair-link").value = TOKEN;
  btn(container, "pair").click();
  await settle();
  assert.match(text(find(container, "role", "alert")), /没有保存会话/);
});

// ---------- 二次验证框 ----------

const deps = (over = {}) => ({
  api: { call: async () => assert.fail("不应调用"), unlock: async () => assert.fail("不应调用") },
  credentials: undefined,
  webauthn: true,
  ...over,
});

const dialogOf = (doc) => find(doc.body, "data-dialog", "reauth");
const startReauth = (doc, session, d, opts = {}) =>
  requestReauth(doc, { title: "解除急停：二次验证", action: ACTION_RESUME, session, ...opts }, d);

test("二次验证框：Passkey 可用时默认走 Passkey，一键验证后返回授权令牌", async () => {
  const { doc } = mount();
  const calls = [];
  const api = {
    call: async (m, j) => {
      calls.push(m);
      return m === "BeginAssertion" ? { challenge: "AQID", rpId: "nas.ts.net", allowCredIds: ["CQk"] } : { token: "TOK", action: j.action };
    },
  };
  const credentials = {
    get: async () => ({ rawId: new Uint8Array([9, 9]).buffer, response: { authenticatorData: new Uint8Array([1]).buffer, clientDataJSON: new Uint8Array([2]).buffer, signature: new Uint8Array([3]).buffer } }),
  };
  const p = startReauth(doc, sessionOf("admin"), deps({ api, credentials }));
  const dlg = dialogOf(doc);
  assert.equal(find(dlg, "data-mode", "passkey") !== undefined, true);
  assert.equal(isHidden(find(dlg, "data-role", "confirm-code").parent), true, "Passkey 模式不显示确认码输入");
  assert.match(text(btn(dlg, "confirm")), /Passkey/);
  assert.equal(isHidden(btn(dlg, "switch")), false, "可手动改用确认码");
  btn(dlg, "confirm").click();
  assert.deepEqual(await p, { token: "TOK" });
  assert.deepEqual(calls, ["BeginAssertion", "FinishAssertion"]);
  assert.equal(dialogOf(doc), undefined, "验证完成后弹窗关闭");
});

test("二次验证框：IP 访问（Passkey 不可用）自动切到本机确认码并说明原因，且不提供切回 Passkey", async () => {
  const { doc } = mount();
  const session = sessionOf("admin", { passkey: { available: false, reason: "ip_host", hint: "x", registered: 0 } });
  const redeemed = [];
  const api = {
    call: async (m, j) => {
      redeemed.push([m, j]);
      return { token: "CODE-TOK", action: j.action };
    },
  };
  const p = startReauth(doc, session, deps({ api }));
  const dlg = dialogOf(doc);
  assert.equal(find(dlg, "data-mode", "code") !== undefined, true);
  assert.match(text(dlg), /IP 地址/);
  assert.match(text(dlg), /duohelm remote confirm-code/);
  assert.equal(isHidden(btn(dlg, "switch")), true);
  find(dlg, "data-role", "confirm-code").value = "7k3m-9qxa";
  btn(dlg, "confirm").click();
  assert.deepEqual(await p, { token: "CODE-TOK" });
  assert.deepEqual(redeemed, [["RedeemConfirmCode", { action: ACTION_RESUME, code: "7K3M9QXA" }]]);
});

test("二次验证框：浏览器不支持 WebAuthn、或尚未绑定 Passkey 时同样回退确认码", async () => {
  const { doc } = mount();
  const p1 = startReauth(doc, sessionOf("admin"), deps({ webauthn: false }));
  assert.equal(find(dialogOf(doc), "data-mode", "code") !== undefined, true);
  assert.match(text(dialogOf(doc)), /不支持 WebAuthn/);
  btn(dialogOf(doc), "cancel").click();
  assert.equal(await p1, null);
  const p2 = startReauth(doc, sessionOf("admin", { passkey: { available: true, rpId: "nas.ts.net", registered: 0 } }), deps());
  assert.match(text(dialogOf(doc)), /还没有绑定 Passkey/);
  btn(dialogOf(doc), "cancel").click();
  assert.equal(await p2, null);
});

test("二次验证框：Passkey 被取消时留在框内提示并可改用确认码；确认码错误显示原因且可重试", async () => {
  const { doc } = mount();
  let attempts = 0;
  const api = {
    call: async (m, j) => {
      if (m === "BeginAssertion") return { challenge: "AQID", rpId: "nas.ts.net", allowCredIds: [] };
      attempts++;
      if (attempts === 1) {
        const e = new Error("确认码无效、已过期或已使用");
        e.reason = "confirm_code_invalid";
        throw e;
      }
      return { token: "OK", action: j.action };
    },
  };
  const credentials = {
    get: async () => {
      const e = new Error("user cancelled");
      e.name = "NotAllowedError";
      throw e;
    },
  };
  const p = startReauth(doc, sessionOf("admin"), deps({ api, credentials }));
  const dlg = dialogOf(doc);
  btn(dlg, "confirm").click();
  await settle();
  assert.match(text(find(dlg, "role", "alert")), /已取消或超时/);
  assert.equal(dialogOf(doc) !== undefined, true, "仍然打开");
  btn(dlg, "switch").click();
  assert.equal(find(dlg, "data-mode", "code") !== undefined, true);
  const code = find(dlg, "data-role", "confirm-code");
  code.value = "7K3M9QXA";
  btn(dlg, "confirm").click();
  await settle();
  assert.match(text(find(dlg, "role", "alert")), /确认码无效/);
  assert.equal(code.value, "", "失败的确认码被清空");
  code.value = "7K3M9QXA";
  btn(dlg, "confirm").click();
  assert.deepEqual(await p, { token: "OK" });
});

test("二次验证框：确认码格式不对不发请求；ESC 取消返回 null", async () => {
  const { doc } = mount();
  const p = startReauth(doc, sessionOf("admin", { passkey: { available: false, reason: "ip_host", registered: 0 } }), deps());
  const dlg = dialogOf(doc);
  find(dlg, "data-role", "confirm-code").value = "abc";
  btn(dlg, "confirm").click();
  await settle();
  assert.match(text(find(dlg, "role", "alert")), /8 位/);
  doc.dispatchEvent(new FakeEvent("keydown", { key: "Escape" }));
  assert.equal(await p, null);
  assert.equal(dialogOf(doc), undefined);
});

test("二次验证框：Passkey 模式下 Tab / Shift+Tab 的焦点陷阱不会落到被隐藏的确认码输入框", async () => {
  const { doc } = mount();
  const p = startReauth(doc, sessionOf("admin"), deps());
  const dlg = dialogOf(doc);
  const code = find(dlg, "data-role", "confirm-code");
  const cancel = btn(dlg, "cancel");
  const ok = btn(dlg, "confirm");
  ok.focus();
  doc.dispatchEvent(new FakeEvent("keydown", { key: "Tab" }));
  assert.equal(doc.activeElement, cancel, "最后一个按钮 Tab 回到第一个可见可聚焦元素（取消），而不是隐藏的确认码输入框");
  assert.notEqual(doc.activeElement, code);
  doc.dispatchEvent(new FakeEvent("keydown", { key: "Tab", shiftKey: true }));
  assert.equal(doc.activeElement, ok, "第一个 Shift+Tab 回到最后一个按钮");
  cancel.click();
  assert.equal(await p, null);
});

// ---------- 密钥库解锁表单 ----------

const lockedSession = (role = "admin") => sessionOf(role, { secrets: { supported: true, locked: true, backend: "file" }, passkey: { available: false, reason: "ip_host", registered: 0 } });

function fillAndSubmitUnlock(doc, pass, code = "7K3M9QXA") {
  const dlg = dialogOf(doc);
  find(dlg, "data-role", "passphrase").value = pass;
  find(dlg, "data-role", "confirm-code").value = code;
  btn(dlg, "confirm").click();
}

test("解锁表单：口令 + 确认码验证后以原始字节提交（令牌绑定解锁动作），随后被清零", async () => {
  const { doc } = mount();
  let sent;
  const api = {
    call: async (m, j) => {
      assert.equal(j.action, ACTION_UNLOCK);
      return { token: "UNLOCK-TOK", action: j.action };
    },
    unlock: async (bytes, token) => {
      sent = { text: new TextDecoder().decode(bytes), token, bytes };
      return { locked: false };
    },
  };
  const p = unlockSecretsFlow(doc, deps({ api }), () => lockedSession());
  await settle();
  const dlg = dialogOf(doc);
  assert.equal(find(dlg, "data-role", "passphrase").type, "password");
  fillAndSubmitUnlock(doc, "对的口令");
  assert.equal(await p, true);
  assert.deepEqual({ text: sent.text, token: sent.token }, { text: "对的口令", token: "UNLOCK-TOK" });
  assert.deepEqual([...sent.bytes], new Array(sent.bytes.length).fill(0), "提交后口令字节被清零");
  assert.equal(dialogOf(doc), undefined);
});

test("解锁表单：口令为空不提交；口令错误后回到表单（授权令牌已消耗，须重新验证）并提示；取消返回 false", async () => {
  const { doc } = mount();
  let tries = 0;
  const api = {
    call: async (m, j) => ({ token: `T${++tries}`, action: j.action }),
    unlock: async (bytes, token) => {
      if (token === "T1") {
        const e = new Error("口令错误");
        e.reason = "bad_passphrase";
        throw e;
      }
      return { locked: false };
    },
  };
  const p = unlockSecretsFlow(doc, deps({ api }), () => lockedSession());
  await settle();
  fillAndSubmitUnlock(doc, "", "7K3M9QXA");
  await settle();
  assert.match(text(find(dialogOf(doc), "role", "alert")), /请输入口令/);
  assert.equal(tries, 0, "口令为空时不消耗确认码");
  fillAndSubmitUnlock(doc, "错的", "7K3M9QXA");
  await settle(10);
  const second = dialogOf(doc);
  assert.match(text(find(second, "role", "alert")), /口令错误/);
  assert.match(text(find(second, "role", "alert")), /重新验证/);
  assert.equal(find(second, "data-role", "passphrase").value, "", "口令不在表单里残留");
  btn(second, "cancel").click();
  assert.equal(await p, false);
});

test("解锁表单：会话在重试间失效（getSession 取不到）时中止并返回 false，不抛 TypeError、不再弹窗", async () => {
  const { doc } = mount();
  let session = lockedSession();
  const api = {
    call: async (m, j) => ({ token: "T", action: j.action }),
    unlock: async () => {
      session = undefined; // 解锁请求期间设备被吊销，轮询已把会话切走
      const e = new Error("口令错误");
      e.reason = "bad_passphrase";
      throw e;
    },
  };
  const p = unlockSecretsFlow(doc, deps({ api }), () => session);
  await settle();
  fillAndSubmitUnlock(doc, "口令");
  assert.equal(await p, false);
  assert.equal(dialogOf(doc), undefined, "会话失效后不再重弹解锁框");
});

test("解锁表单：解锁请求返回 unauthenticated 时中止并返回 false，不再重弹解锁框", async () => {
  const { doc } = mount();
  let unlockCalls = 0;
  const api = {
    call: async (m, j) => ({ token: "T", action: j.action }),
    unlock: async () => {
      unlockCalls++;
      const e = new Error("未认证");
      e.code = "unauthenticated";
      throw e;
    },
  };
  const p = unlockSecretsFlow(doc, deps({ api }), () => lockedSession());
  await settle();
  fillAndSubmitUnlock(doc, "口令");
  assert.equal(await p, false);
  assert.equal(unlockCalls, 1);
  assert.equal(dialogOf(doc), undefined);
});

// ---------- “设备与安全”页 ----------

function renderPage(session, over = {}) {
  const { container, doc } = mount();
  const remote = { kind: "remote", session };
  const h = makeCtx({});
  const ctx = {
    ...h.ctx,
    remote: () => ctx.state,
    state: remote,
    deps: deps(over.deps),
    refreshSession: over.refreshSession ?? (async () => {}),
    unlockSecrets: over.unlockSecrets ?? (async () => false),
  };
  return { container, doc, ctx, h, ready: render(container, ctx) };
}

test("页面注册信息：路由 id 与标题", () => {
  assert.equal(remotePage.id, "security");
  assert.equal(remotePage.title, "设备与安全");
});

test("设备与安全页：admin 看到全部设备与最近访问时间，可绑定 Passkey", async () => {
  const session = sessionOf("admin", { devices: [dev("admin"), dev("readonly", { deviceId: "d2", name: "平板", current: false, lastSeenNs: "1790000200000000000" })] });
  const { container, ready } = renderPage(session);
  await ready;
  const rows = all(container, (n) => n.tagName === "TR" && n.getAttribute("data-device"));
  assert.deepEqual(rows.map((r) => r.getAttribute("data-device")), ["d1", "d2"]);
  assert.match(text(rows[0]), /本设备/);
  assert.match(text(rows[1]), /平板/);
  assert.match(text(rows[1]), /只读/);
  assert.match(text(rows[1]), /\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/, "显示最近访问时间");
  const bind = btn(container, "bind-passkey");
  assert.equal(bind.hasAttribute("disabled"), false);
  assert.match(text(container), /nas\.ts\.net/);
});

test("设备与安全页：readonly 只看到本设备并说明原因，绑定 Passkey 被禁用并带原因", async () => {
  const { container, ready } = renderPage(sessionOf("readonly"));
  await ready;
  assert.equal(all(container, (n) => n.tagName === "TR" && n.getAttribute("data-device")).length, 1);
  assert.match(text(container), /只显示本设备/);
  assert.match(text(container), /只读设备/);
  const bind = btn(container, "bind-passkey");
  assert.equal(bind.hasAttribute("disabled"), true);
  assert.match(bind.getAttribute("title"), /admin/);
});

test("设备与安全页：IP 访问时 Passkey 不可用——显示服务端提示，绑定按钮禁用", async () => {
  const session = sessionOf("admin", { passkey: { available: false, reason: "ip_host", hint: "WebAuthn 不支持用 IP 地址访问，请使用本机确认码。", registered: 0 } });
  const { container, ready } = renderPage(session);
  await ready;
  assert.match(text(container), /不支持用 IP 地址访问/);
  const bind = btn(container, "bind-passkey");
  assert.equal(bind.hasAttribute("disabled"), true);
  assert.match(bind.getAttribute("title"), /IP/);
});

test("设备与安全页：绑定 Passkey 走注册流程并刷新会话；用户取消只提示不报错", async () => {
  const calls = [];
  let refreshed = 0;
  const api = {
    call: async (m, j) => {
      calls.push(m);
      return m === "BeginRegistration" ? { challenge: "AQID", rpId: "nas.ts.net", origin: "https://nas.ts.net", userId: "d1", userName: "手机", excludeCredIds: [] } : { credId: "c", rpId: "nas.ts.net" };
    },
  };
  let cancel = true;
  const credentials = {
    create: async () => {
      if (cancel) {
        const e = new Error("x");
        e.name = "NotAllowedError";
        throw e;
      }
      return { rawId: new Uint8Array([1]).buffer, response: { attestationObject: new Uint8Array([1]).buffer, clientDataJSON: new Uint8Array([2]).buffer } };
    },
  };
  const { container, ready } = renderPage(sessionOf("admin"), { deps: { api, credentials }, refreshSession: async () => void refreshed++ });
  await ready;
  btn(container, "bind-passkey").click();
  await settle();
  assert.match(text(find(container, "role", "status")), /已取消或超时/);
  assert.equal(refreshed, 0);
  cancel = false;
  btn(container, "bind-passkey").click();
  await settle();
  assert.deepEqual(calls, ["BeginRegistration", "BeginRegistration", "FinishRegistration"]);
  assert.match(text(find(container, "role", "status")), /已绑定/);
  assert.equal(refreshed, 1);
});

test("设备与安全页（锁定态渲染）：锁定时显示“已锁定”，admin 有解锁按钮，ops 的按钮禁用并说明原因", async () => {
  const locked = { supported: true, locked: true, backend: "file" };
  const admin = renderPage(sessionOf("admin", { secrets: locked }));
  await admin.ready;
  assert.match(text(admin.container), /已锁定/);
  const unlock = btn(admin.container, "unlock-secrets");
  assert.equal(unlock.hasAttribute("disabled"), false);

  const ops = renderPage(sessionOf("ops", { secrets: locked }));
  await ops.ready;
  const opsUnlock = btn(ops.container, "unlock-secrets");
  assert.equal(opsUnlock.hasAttribute("disabled"), true);
  assert.match(opsUnlock.getAttribute("title"), /admin/);
});

test("设备与安全页（锁定态渲染）：已解锁或后端不需要远程解锁时没有解锁按钮", async () => {
  const unlocked = renderPage(sessionOf("admin", { secrets: { supported: true, locked: false, backend: "file" } }));
  await unlocked.ready;
  assert.match(text(unlocked.container), /已解锁/);
  assert.equal(btn(unlocked.container, "unlock-secrets"), undefined);
  const none = renderPage(sessionOf("admin", { secrets: { supported: false, locked: false } }));
  await none.ready;
  assert.match(text(none.container), /不需要远程解锁/);
  assert.equal(btn(none.container, "unlock-secrets"), undefined);
});

test("设备与安全页：点击解锁调用 ctx.unlockSecrets，成功后提示；会话变化事件触发重绘", async () => {
  let called = 0;
  const page = renderPage(sessionOf("admin", { secrets: { supported: true, locked: true, backend: "file" } }), {
    unlockSecrets: async () => {
      called++;
      return true;
    },
  });
  await page.ready;
  btn(page.container, "unlock-secrets").click();
  await settle();
  assert.equal(called, 1);
  assert.match(text(find(page.container, "role", "status")), /已解锁/);
  page.ctx.state = { kind: "remote", session: sessionOf("admin", { secrets: { supported: true, locked: false, backend: "file" } }) };
  page.h.fire({ kind: "session" });
  assert.equal(btn(page.container, "unlock-secrets"), undefined, "会话变为已解锁后按钮消失");
});

test("设备与安全页：ctx.unlockSecrets 抛错时在页内提示，不产生未处理拒绝，按钮可再次点击", async () => {
  const unhandled = [];
  const onUnhandled = (e) => unhandled.push(e);
  process.on("unhandledRejection", onUnhandled);
  try {
    let called = 0;
    const page = renderPage(sessionOf("admin", { secrets: { supported: true, locked: true, backend: "file" } }), {
      unlockSecrets: async () => {
        called++;
        throw new Error("探测异常");
      },
    });
    await page.ready;
    btn(page.container, "unlock-secrets").click();
    await settle(8);
    await new Promise((r) => setImmediate(r));
    assert.equal(called, 1);
    assert.match(text(find(page.container, "role", "status")), /解锁失败.*探测异常/);
    assert.deepEqual(unhandled, []);
    btn(page.container, "unlock-secrets").click();
    await settle(8);
    assert.equal(called, 2, "busy 已复位，可重试");
  } finally {
    process.off("unhandledRejection", onUnhandled);
  }
});

test("设备与安全页：不是远程会话时只给出说明，不渲染设备信息", async () => {
  const { container, ctx } = renderPage(sessionOf("admin"));
  ctx.state = { kind: "local" };
  await render(container, ctx);
  assert.match(text(container), /不是远程会话/);
});
