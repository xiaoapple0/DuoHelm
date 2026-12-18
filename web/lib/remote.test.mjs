// lib/remote.js 的离线单测：远程客户端、会话探测、角色能力裁剪、Passkey / 确认码回退判断、配对兑换与展示数据。
// 全部经注入的假 fetch / 假 WebAuthn / 假时钟驱动，不访问网络。
import assert from "node:assert/strict";
import test from "node:test";

import { ConnectError } from "./connect.js";
import {
  ACTION_RESUME,
  ACTION_UNLOCK,
  REAUTH_HEADER,
  b64urlDecode,
  b64urlEncode,
  bannerView,
  callRemote,
  capabilitiesFor,
  denyReason,
  makeRemoteApi,
  normalizeConfirmCode,
  normalizeSession,
  parsePairInput,
  passkeyAssert,
  passkeyRegister,
  probeRemote,
  reauthPlan,
  redeemConfirmCode,
  secretsView,
  submitPairing,
  webauthnSupported,
} from "./remote.js";

// ---------- 测试替身 ----------

const TOKEN = "A".repeat(43);

const dev = (role, over = {}) => ({ deviceId: "d1", name: "手机", role, createdAtNs: "1790000000000000000", lastSeenNs: "1790000100000000000", current: true, ...over });

/** 服务端 GetSession 的线格式。 */
export const sessionJSON = (role = "admin", over = {}) => ({
  device: dev(role),
  devices: [dev(role)],
  listenNonLoopback: true,
  riskNotice: "监听在非回环地址",
  secrets: { supported: true, locked: false, backend: "file" },
  passkey: { available: true, rpId: "nas.ts.net", registered: 1 },
  ...over,
});

const remoteOf = (role = "admin", over = {}) => ({ kind: "remote", session: normalizeSession(sessionJSON(role, over)) });

function jsonRes(status, body, headers = {}) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: { get: (k) => headers[k] ?? null },
    text: async () => (typeof body === "string" ? body : JSON.stringify(body)),
    json: async () => (typeof body === "string" ? JSON.parse(body) : body),
  };
}

function fakeFetch(handler) {
  const calls = [];
  const fn = async (url, init) => {
    calls.push({ url, init });
    return handler(url, init, calls.length);
  };
  fn.calls = calls;
  return fn;
}

// ---------- base64url ----------

test("base64url：往返一致，非法输入被拒", () => {
  const bytes = new Uint8Array([0, 1, 2, 250, 251, 252, 253, 254, 255]);
  const s = b64urlEncode(bytes);
  assert.equal(/[+/=]/.test(s), false);
  assert.deepEqual([...b64urlDecode(s)], [...bytes]);
  assert.equal(b64urlEncode(new Uint8Array(0).buffer), "");
  for (const bad of ["", "a", "ab+/", "ab=", "ab cd", "a\nb", null, 5]) assert.throws(() => b64urlDecode(bad), /base64url/, String(bad));
});

// ---------- callRemote ----------

test("callRemote：POST JSON 到 /api/duohelm.remote.v1/<方法>，同源凭据、不跟随重定向", async () => {
  const f = fakeFetch(() => jsonRes(200, { ok: 1 }));
  const res = await callRemote("BeginAssertion", { json: { action: "x" }, fetch: f });
  assert.deepEqual(res, { ok: 1 });
  const { url, init } = f.calls[0];
  assert.equal(url, "/api/duohelm.remote.v1/BeginAssertion");
  assert.equal(init.method, "POST");
  assert.equal(init.credentials, "same-origin");
  assert.equal(init.redirect, "error");
  assert.equal(init.headers["Content-Type"], "application/json");
  assert.equal(init.body, '{"action":"x"}');
});

test("callRemote：服务端错误保留 code / message / reason 与 Retry-After", async () => {
  const f = fakeFetch(() => jsonRes(429, { code: "resource_exhausted", message: "尝试过于频繁", reason: "locked" }, { "Retry-After": "30" }));
  await assert.rejects(callRemote("RedeemConfirmCode", { json: {}, fetch: f }), (e) => {
    assert.ok(e instanceof ConnectError);
    assert.equal(e.code, "resource_exhausted");
    assert.equal(e.reason, "locked");
    assert.equal(e.retryAfterSec, 30);
    assert.equal(e.message, "尝试过于频繁");
    return true;
  });
});

test("callRemote：非 JSON 错误只留 HTTP 状态映射的 code，不回显正文；网络错误为 unavailable", async () => {
  const html = fakeFetch(() => jsonRes(404, "<html>secret page</html>"));
  await assert.rejects(callRemote("GetSession", { fetch: html }), (e) => e.code === "unimplemented" && !e.message.includes("secret"));
  const down = fakeFetch(() => {
    throw new TypeError("net down");
  });
  await assert.rejects(callRemote("GetSession", { fetch: down }), (e) => e.code === "unavailable");
});

test("callRemote：超时由注入时钟触发，方法名非法被拒", async () => {
  const timers = [];
  const clock = { setTimeout: (fn) => (timers.push(fn), timers.length), clearTimeout() {} };
  const hang = (url, init) => new Promise((_, rej) => init.signal.addEventListener("abort", () => rej(new Error("aborted"))));
  const p = callRemote("GetSession", { fetch: hang, clock, timeoutMs: 5 });
  timers[0]();
  await assert.rejects(p, (e) => e.code === "deadline_exceeded");
  await assert.rejects(callRemote("../x", { fetch: hang }), (e) => e.code === "invalid_argument");
});

test("makeRemoteApi.unlock：口令以 octet-stream 原始字节发送，授权令牌放请求头，不经 JSON", async () => {
  const f = fakeFetch(() => jsonRes(200, { locked: false }));
  const pass = new TextEncoder().encode("口令123");
  await makeRemoteApi({ fetch: f }).unlock(pass, "tok");
  const { url, init } = f.calls[0];
  assert.equal(url, "/api/duohelm.remote.v1/UnlockSecrets");
  assert.equal(init.headers["Content-Type"], "application/octet-stream");
  assert.equal(init.headers[REAUTH_HEADER], "tok");
  assert.equal(init.body, pass);
});

// ---------- 会话探测 ----------

test("probeRemote：200 → 远程；401 → 未配对；404 → 本机；其余（5xx / 网络 / 格式错误）→ 未知", async () => {
  const kind = async (h) => (await probeRemote({ fetch: fakeFetch(h) })).kind;
  assert.equal(await kind(() => jsonRes(200, sessionJSON("ops"))), "remote");
  assert.equal(await kind(() => jsonRes(401, { code: "unauthenticated", message: "未认证" })), "unauthenticated");
  assert.equal(await kind(() => jsonRes(404, "not found")), "local");
  assert.equal(await kind(() => jsonRes(404, { code: "not_found", message: "没有这个接口" })), "local");
  assert.equal(await kind(() => jsonRes(500, { code: "internal", message: "x" })), "unknown");
  assert.equal(await kind(() => jsonRes(403, { code: "permission_denied", message: "x" })), "unknown");
  assert.equal(await kind(() => jsonRes(200, { device: dev("root") })), "unknown"); // 未知角色不当作任何角色
  assert.equal(await kind(() => jsonRes(200, "{}")), "unknown");
  assert.equal(await kind(() => { throw new TypeError("x"); }), "unknown");
  const ok = await probeRemote({ fetch: fakeFetch(() => jsonRes(200, sessionJSON("ops"))) });
  assert.equal(ok.session.device.role, "ops");
});

test("normalizeSession：缺必需字段 / 未知角色 / 设备列表含非法项 → null；风险标志缺失按有风险", () => {
  assert.equal(normalizeSession(null), null);
  assert.equal(normalizeSession([]), null);
  const s = sessionJSON("admin");
  assert.equal(normalizeSession({ ...s, secrets: undefined }), null);
  assert.equal(normalizeSession({ ...s, passkey: "x" }), null);
  assert.equal(normalizeSession({ ...s, device: dev("superuser") }), null);
  assert.equal(normalizeSession({ ...s, devices: [dev("admin"), { deviceId: "" }] }), null);
  assert.equal(normalizeSession({ ...s, devices: "x" }), null);
  const noFlag = normalizeSession({ ...s, listenNonLoopback: undefined });
  assert.equal(noFlag.listenNonLoopback, true);
  assert.equal(normalizeSession({ ...s, listenNonLoopback: false }).listenNonLoopback, false);
  // devices 缺失时退化为本设备
  const solo = normalizeSession({ ...s, devices: undefined });
  assert.deepEqual(solo.devices.map((d) => d.deviceId), ["d1"]);
});

// ---------- 角色能力裁剪 ----------

test("capabilitiesFor：角色矩阵——readonly 只有急停，ops 加插件写，admin 加解除急停 / 解锁 / 设备 / Passkey", () => {
  const caps = (role) => capabilitiesFor(remoteOf(role));
  assert.deepEqual(caps("readonly"), { halt: true, pluginWrite: false, resume: false, unlockSecrets: false, devices: false, bindPasskey: false });
  assert.deepEqual(caps("ops"), { halt: true, pluginWrite: true, resume: false, unlockSecrets: false, devices: false, bindPasskey: false });
  assert.deepEqual(caps("admin"), { halt: true, pluginWrite: true, resume: true, unlockSecrets: true, devices: true, bindPasskey: true });
});

test("capabilitiesFor：本机模式不裁剪；未配对什么都不能做（含急停）；未知只保留急停入口", () => {
  const local = capabilitiesFor({ kind: "local" });
  assert.equal(local.halt && local.pluginWrite && local.resume, true);
  assert.equal(local.unlockSecrets || local.devices || local.bindPasskey, false, "远程专有能力在本机模式不存在");
  assert.deepEqual(Object.values(capabilitiesFor({ kind: "unauthenticated" })), [false, false, false, false, false, false]);
  const unknown = capabilitiesFor({ kind: "unknown" });
  assert.equal(unknown.halt, true);
  assert.equal(unknown.pluginWrite || unknown.resume || unknown.unlockSecrets, false);
  assert.deepEqual(capabilitiesFor(undefined), capabilitiesFor({ kind: "unauthenticated" }));
});

test("denyReason：readonly 的原因明确说明“仅保留一键急停”，各状态文案不同", () => {
  assert.match(denyReason("pluginWrite", remoteOf("readonly")), /ops 或 admin/);
  assert.match(denyReason("pluginWrite", remoteOf("readonly")), /仅保留一键急停/);
  assert.doesNotMatch(denyReason("pluginWrite", remoteOf("ops")), /仅保留一键急停/);
  assert.match(denyReason("resume", remoteOf("ops")), /admin/);
  assert.match(denyReason("halt", { kind: "unauthenticated" }), /配对/);
  assert.match(denyReason("pluginWrite", { kind: "unknown" }), /最小权限/);
});

// ---------- 二次验证路径 ----------

const plan = (passkey, webauthn = true) => reauthPlan(normalizeSession(sessionJSON("admin", { passkey })), { webauthn });

test("reauthPlan：域名 + HTTPS + 已绑定 + 浏览器支持 → 优先 Passkey", () => {
  const p = plan({ available: true, rpId: "nas.ts.net", registered: 2 });
  assert.deepEqual(p, { primary: "passkey", canUsePasskey: true, note: "" });
});

test("reauthPlan：IP 访问（服务端判定不可用）→ 回退本机确认码，并明确说明原因与做法", () => {
  const p = plan({ available: false, reason: "ip_host", hint: "x", registered: 0 });
  assert.equal(p.primary, "code");
  assert.equal(p.canUsePasskey, false);
  assert.match(p.note, /IP 地址/);
  assert.match(p.note, /duohelm remote confirm-code/);
});

test("reauthPlan：非 HTTPS、非法 Host、浏览器不支持 WebAuthn、尚未绑定 Passkey 各自回退并给出不同原因", () => {
  assert.match(plan({ available: false, reason: "insecure_transport" }).note, /HTTPS/);
  assert.match(plan({ available: false, reason: "invalid_host" }).note, /合法域名/);
  assert.match(plan({ available: false, reason: "future_reason" }).note, /不支持 Passkey/);
  const noBrowser = plan({ available: true, rpId: "nas.ts.net", registered: 1 }, false);
  assert.equal(noBrowser.primary, "code");
  assert.match(noBrowser.note, /不支持 WebAuthn/);
  const unbound = plan({ available: true, rpId: "nas.ts.net", registered: 0 });
  assert.equal(unbound.primary, "code");
  assert.match(unbound.note, /还没有绑定 Passkey/);
});

test("webauthnSupported：需要安全上下文、PublicKeyCredential 与 navigator.credentials", () => {
  const ok = { isSecureContext: true, PublicKeyCredential: function PKC() {}, navigator: { credentials: {} } };
  assert.equal(webauthnSupported(ok), true);
  assert.equal(webauthnSupported({ ...ok, isSecureContext: false }), false);
  assert.equal(webauthnSupported({ ...ok, PublicKeyCredential: undefined }), false);
  assert.equal(webauthnSupported({ ...ok, navigator: {} }), false);
  assert.equal(webauthnSupported(undefined), false);
});

test("normalizeConfirmCode：去空格与连字符并转大写；长度或字符集不对返回 null", () => {
  assert.equal(normalizeConfirmCode("7k3m-9qxa"), "7K3M9QXA");
  assert.equal(normalizeConfirmCode(" 7K3M 9QXA "), "7K3M9QXA");
  for (const bad of ["", "7K3M9QX", "7K3M9QXAA", "7K3M9QXI", "7K3M9QXO", "7K3M9QXU", "7K3M9QX!", null]) assert.equal(normalizeConfirmCode(bad), null, String(bad));
});

test("redeemConfirmCode：格式不对不发请求；合法时提交规范化后的确认码与动作", async () => {
  const calls = [];
  const api = { call: async (m, j) => (calls.push([m, j]), { token: "tok", action: j.action }) };
  await assert.rejects(redeemConfirmCode(api, ACTION_RESUME, "bad"), /8 位/);
  assert.equal(calls.length, 0);
  assert.equal(await redeemConfirmCode(api, ACTION_RESUME, "7k3m-9qxa"), "tok");
  assert.deepEqual(calls[0], ["RedeemConfirmCode", { action: ACTION_RESUME, code: "7K3M9QXA" }]);
  await assert.rejects(redeemConfirmCode({ call: async () => ({}) }, ACTION_UNLOCK, "7K3M9QXA"), /授权令牌/);
});

test("passkeyAssert：挑战 → navigator.credentials.get → 提交 base64url 字段，换取授权令牌", async () => {
  const calls = [];
  const api = {
    call: async (m, j) => {
      calls.push([m, j]);
      if (m === "BeginAssertion") return { challenge: b64urlEncode(new Uint8Array([1, 2, 3])), rpId: "nas.ts.net", action: j.action, allowCredIds: [b64urlEncode(new Uint8Array([9, 9]))] };
      return { token: "T", action: j.action };
    },
  };
  let seen;
  const credentials = {
    get: async (opts) => {
      seen = opts;
      return {
        rawId: new Uint8Array([9, 9]).buffer,
        response: { authenticatorData: new Uint8Array([4]).buffer, clientDataJSON: new Uint8Array([5]).buffer, signature: new Uint8Array([6]).buffer },
      };
    },
  };
  assert.equal(await passkeyAssert(api, credentials, ACTION_RESUME), "T");
  assert.deepEqual([...seen.publicKey.challenge], [1, 2, 3]);
  assert.equal(seen.publicKey.rpId, "nas.ts.net");
  assert.equal(seen.publicKey.userVerification, "required");
  assert.deepEqual([...seen.publicKey.allowCredentials[0].id], [9, 9]);
  assert.deepEqual(calls[1], ["FinishAssertion", { action: ACTION_RESUME, credId: b64urlEncode(new Uint8Array([9, 9])), authenticatorData: "BA", clientDataJson: "BQ", signature: "Bg" }]);
  await assert.rejects(passkeyAssert(api, { get: async () => null }, ACTION_RESUME), /有效的 Passkey/);
});

test("passkeyRegister：只请求 ES256 + 无 attestation + 要求用户验证，提交 attestationObject 与 clientDataJson", async () => {
  const calls = [];
  const api = {
    call: async (m, j) => {
      calls.push([m, j]);
      if (m === "BeginRegistration") return { challenge: "AQID", rpId: "nas.ts.net", origin: "https://nas.ts.net", userId: "d1", userName: "手机", excludeCredIds: ["CQk"] };
      return { credId: "cid", rpId: "nas.ts.net" };
    },
  };
  let seen;
  const credentials = {
    create: async (opts) => {
      seen = opts.publicKey;
      return { rawId: new Uint8Array([1]).buffer, response: { attestationObject: new Uint8Array([7]).buffer, clientDataJSON: new Uint8Array([8]).buffer } };
    },
  };
  assert.deepEqual(await passkeyRegister(api, credentials), { credId: "cid", rpId: "nas.ts.net" });
  assert.deepEqual(seen.pubKeyCredParams, [{ type: "public-key", alg: -7 }]);
  assert.equal(seen.attestation, "none");
  assert.equal(seen.authenticatorSelection.userVerification, "required");
  assert.equal(seen.rp.id, "nas.ts.net");
  assert.deepEqual([...seen.excludeCredentials[0].id], [9, 9]);
  assert.deepEqual(calls[1], ["FinishRegistration", { attestationObject: "Bw", clientDataJson: "CA" }]);
});

// ---------- 配对 ----------

test("parsePairInput：完整链接、路径或裸令牌都能取出令牌，其余一律 null", () => {
  assert.equal(parsePairInput(`https://nas.ts.net:8443/pair/${TOKEN}`), TOKEN);
  assert.equal(parsePairInput(`  /pair/${TOKEN}?x=1 `), TOKEN);
  assert.equal(parsePairInput(TOKEN), TOKEN);
  for (const bad of ["", "hello", `/pair/${TOKEN}x`, `/pair/${"A".repeat(42)}`, "/pair/" + "!".repeat(43), null]) assert.equal(parsePairInput(bad), null, String(bad));
});

test("submitPairing：只 POST（绝不 GET），不跟随重定向；成功判定与各失败原因", async () => {
  const f = fakeFetch(() => ({ type: "opaqueredirect", status: 0 }));
  await submitPairing(TOKEN, { fetch: f });
  assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0].url, `/pair/${TOKEN}`);
  assert.equal(f.calls[0].init.method, "POST");
  assert.equal(f.calls[0].init.redirect, "manual");
  assert.equal(f.calls[0].init.credentials, "same-origin");

  const status = (s) => submitPairing(TOKEN, { fetch: fakeFetch(() => ({ type: "basic", status: s })) });
  await status(200);
  await assert.rejects(status(404), /无效、已过期或已使用/);
  await assert.rejects(status(429), /过于频繁/);
  await assert.rejects(status(403), /明文 HTTP/);
  await assert.rejects(status(500), /HTTP 500/);
  await assert.rejects(submitPairing("short", { fetch: f }), /格式/);
  assert.equal(f.calls.length, 1, "格式不对不发请求");
  await assert.rejects(submitPairing(TOKEN, { fetch: fakeFetch(() => { throw new TypeError("net"); }) }), (e) => /无法连接/.test(e.message) && !e.message.includes(TOKEN));
});

// ---------- 状态栏 / 横幅展示数据 ----------

test("bannerView：只有远程模式且监听非回环地址才显示风险横幅，文案取服务端给出的提示", () => {
  assert.deepEqual(bannerView({ kind: "local" }), { visible: false, text: "" });
  assert.deepEqual(bannerView({ kind: "unauthenticated" }), { visible: false, text: "" });
  assert.equal(bannerView(remoteOf("readonly", { listenNonLoopback: false })).visible, false);
  const b = bannerView(remoteOf("readonly"));
  assert.equal(b.visible, true);
  assert.match(b.text, /监听在非回环地址/);
  assert.match(bannerView(remoteOf("ops", { riskNotice: "" })).text, /非回环地址/, "服务端没给文案时用兜底文案");
});

test("secretsView：锁定态在状态栏提示；只有 admin 能解锁，其他角色看到原因；未锁定或不支持则不显示", () => {
  const locked = { supported: true, locked: true, backend: "file" };
  const admin = secretsView(remoteOf("admin", { secrets: locked }));
  assert.equal(admin.visible, true);
  assert.equal(admin.canUnlock, true);
  assert.match(admin.text, /已锁定/);
  const ops = secretsView(remoteOf("ops", { secrets: locked }));
  assert.equal(ops.visible, true);
  assert.equal(ops.canUnlock, false);
  assert.match(ops.why, /admin/);
  assert.equal(secretsView(remoteOf("admin", { secrets: { supported: true, locked: false } })).visible, false);
  assert.equal(secretsView(remoteOf("admin", { secrets: { supported: false, locked: true } })).visible, false);
  assert.equal(secretsView({ kind: "local" }).visible, false);
});
