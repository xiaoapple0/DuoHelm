// 远程模式（Issue #86 R3c）的前端逻辑：会话探测、角色能力裁剪、二次验证路径判断、Passkey 与确认码、配对兑换、解锁密钥库。
//
// 同一份 web/ 既被本机桌面外壳使用，也被 `duohelm remote` 开启的 HTTPS 远程端口使用。区分办法：远程端口
// 在 /api/duohelm.remote.v1/GetSession 提供会话信息，本机控制 API 没有这个接口（404）。
//
//   200 → 远程模式（已配对设备）；401 → 远程端口但浏览器未配对或会话已失效；404 → 本机模式；其余 → 未知。
//
// 这里的一切角色裁剪只是“减少无谓请求并说明原因”的界面提示：真正的裁决永远在服务端（Authorize 白名单、二次验证令牌），
// 前端被绕过也不会获得任何额外权限。本模块纯 ES 标准 API，零依赖，所有外部依赖（fetch / 时钟 / WebAuthn）都可注入。

import { ConnectError, defaultClock } from "./connect.js";

export const REMOTE_BASE = "/api/duohelm.remote.v1";
/** 高危动作名：与服务端角色表里的完整方法名一致，授权令牌绑定到它。 */
export const ACTION_RESUME = "/duohelm.kernel.v1.KernelService/Resume";
export const ACTION_UNLOCK = "/duohelm.remote.v1/UnlockSecrets";
/** 携带高危操作授权令牌的请求头（服务端在进入内核 handler 前删除它）。 */
export const REAUTH_HEADER = "Duohelm-Reauth-Token";
export const CONFIRM_CODE_LEN = 8;
const CONFIRM_CODE_ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";
export const PAIR_PATH_PREFIX = "/pair/";
const PAIR_TOKEN_RE = /^[A-Za-z0-9_-]{43}$/;
const REMOTE_TIMEOUT_MS = 15_000;
/** Passkey 仪式（需要用户触碰 / 验证）的超时。 */
const CEREMONY_TIMEOUT_MS = 60_000;

export const ROLES = ["readonly", "ops", "admin"];
export const ROLE_LABELS = { readonly: "只读", ops: "运维", admin: "管理" };

// ---------- base64url ----------

/** Uint8Array / ArrayBuffer → base64url（无填充）。 */
export function b64urlEncode(bytes) {
  const u8 = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  let bin = "";
  for (const b of u8) bin += String.fromCharCode(b);
  return btoa(bin).replaceAll("+", "-").replaceAll("/", "_").replaceAll("=", "");
}

/** base64url（无填充）→ Uint8Array；非法字符或长度抛错。 */
export function b64urlDecode(s) {
  if (typeof s !== "string" || !/^[A-Za-z0-9_-]+$/.test(s) || s.length % 4 === 1) throw new Error("不是合法的 base64url");
  const std = s.replaceAll("-", "+").replaceAll("_", "/") + "=".repeat((4 - (s.length % 4)) % 4);
  const bin = atob(std);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

// ---------- 远程 HTTP 客户端 ----------

function validCode(code) {
  return typeof code === "string" && /^[a-z_]{1,32}$/.test(code) ? code : "unknown";
}

function codeFromStatus(status) {
  switch (status) {
    case 400: return "invalid_argument";
    case 401: return "unauthenticated";
    case 403: return "permission_denied";
    case 404: return "unimplemented";
    case 409: return "already_exists";
    case 429:
    case 502:
    case 503:
    case 504: return "unavailable";
    default: return "unknown";
  }
}

/** 远程接口的错误体：{code, message, reason?}（与 Connect 一元 JSON 错误同形）；reason 是机器可读的原因，429 另带 Retry-After 秒数。 */
async function remoteErrorFrom(res) {
  const text = await res.text();
  let body = null;
  try {
    body = JSON.parse(text);
  } catch {
    // 非 JSON（代理页面等）：只保留状态码，不回显正文
  }
  const known = body && typeof body === "object" && typeof body.code === "string";
  const err = new ConnectError(known ? validCode(body.code) : codeFromStatus(res.status), known ? body.message : `HTTP ${res.status}`, {
    httpStatus: res.status,
  });
  if (known && typeof body.reason === "string") err.reason = body.reason;
  const retry = Number(res.headers?.get?.("Retry-After"));
  if (Number.isFinite(retry) && retry > 0) err.retryAfterSec = retry;
  return err;
}

/**
 * 调用远程专用接口 POST /api/duohelm.remote.v1/<method>。json 与 body 二选一：json 以 application/json 发送，
 * body（Uint8Array）以 contentType 发送（解锁密钥库的口令用 application/octet-stream，不经 JSON 与 string）。
 * 失败一律抛 ConnectError（可带 reason / retryAfterSec）。
 * @param {string} method
 * @param {{json?: object, body?: Uint8Array, contentType?: string, headers?: Record<string, string>, signal?: AbortSignal,
 *          timeoutMs?: number, clock?: typeof defaultClock, fetch?: typeof fetch}} [opts]
 */
export async function callRemote(method, opts = {}) {
  const { json, body, contentType, headers, signal, timeoutMs = REMOTE_TIMEOUT_MS, clock = defaultClock, fetch: fetchImpl = globalThis.fetch } = opts;
  if (typeof method !== "string" || !/^[A-Za-z]+$/.test(method)) throw new ConnectError("invalid_argument", "方法名不合法");
  if (signal && signal.aborted) throw new ConnectError("canceled", "调用已取消");
  const ctl = new AbortController();
  let timedOut = false;
  const onAbort = () => ctl.abort();
  if (signal) signal.addEventListener("abort", onAbort, { once: true });
  const timer = timeoutMs > 0 ? clock.setTimeout(() => ((timedOut = true), ctl.abort()), timeoutMs) : undefined;
  const fail = (e) => {
    if (e instanceof ConnectError) return e;
    if (timedOut) return new ConnectError("deadline_exceeded", `调用超过 ${timeoutMs} ms 未完成`, { cause: e });
    if (ctl.signal.aborted) return new ConnectError("canceled", "调用已取消", { cause: e });
    return new ConnectError("unavailable", `无法连接服务: ${e && e.message ? e.message : e}`, { cause: e });
  };
  try {
    let res;
    try {
      res = await fetchImpl(`${REMOTE_BASE}/${method}`, {
        method: "POST",
        headers: { ...headers, "Content-Type": contentType ?? "application/json", "Connect-Protocol-Version": "1" },
        body: body ?? JSON.stringify(json ?? {}),
        signal: ctl.signal,
        cache: "no-store",
        redirect: "error",
        credentials: "same-origin",
      });
    } catch (e) {
      throw fail(e);
    }
    try {
      if (!res.ok) throw await remoteErrorFrom(res);
      return await res.json();
    } catch (e) {
      throw e instanceof SyntaxError ? new ConnectError("internal", "响应不是合法的 JSON", { cause: e }) : fail(e);
    }
  } finally {
    if (timer !== undefined) clock.clearTimeout(timer);
    if (signal) signal.removeEventListener("abort", onAbort);
  }
}

/** 绑定了 fetch / 时钟的远程客户端，供页面与二次验证流程注入替身。 */
export function makeRemoteApi(env = {}) {
  const base = { ...(env.fetch ? { fetch: env.fetch } : {}), ...(env.clock ? { clock: env.clock } : {}) };
  return {
    call: (method, json, extra = {}) => callRemote(method, { json, ...base, ...extra }),
    /** 解锁密钥库：口令是原始字节（调用方在返回后清零）；授权令牌放请求头。 */
    unlock: (passBytes, token, extra = {}) =>
      callRemote("UnlockSecrets", { body: passBytes, contentType: "application/octet-stream", headers: { [REAUTH_HEADER]: token }, ...base, ...extra }),
  };
}

// ---------- 会话信息 ----------

function isObj(v) {
  return v !== null && typeof v === "object" && !Array.isArray(v);
}

function normDevice(d) {
  if (!isObj(d) || typeof d.deviceId !== "string" || !d.deviceId || !ROLES.includes(d.role)) return null;
  return {
    deviceId: d.deviceId,
    name: typeof d.name === "string" ? d.name : "",
    role: d.role,
    createdAtNs: d.createdAtNs ?? null,
    lastSeenNs: d.lastSeenNs ?? null,
    current: d.current === true,
  };
}

/** 校验并规范 GetSession 响应；不合法（缺必需字段、未知角色）返回 null——读不懂就是未知，不当作任何角色。 */
export function normalizeSession(raw) {
  if (!isObj(raw) || !isObj(raw.secrets) || !isObj(raw.passkey)) return null;
  const device = normDevice(raw.device);
  if (!device) return null;
  let devices = [device];
  if (raw.devices !== undefined && raw.devices !== null) {
    if (!Array.isArray(raw.devices)) return null;
    devices = raw.devices.map(normDevice);
    if (devices.some((d) => d === null)) return null;
  }
  const pk = raw.passkey;
  return {
    device,
    devices,
    // 缺失按“有风险”处理（向提示的方向失败）
    listenNonLoopback: raw.listenNonLoopback !== false,
    riskNotice: typeof raw.riskNotice === "string" ? raw.riskNotice : "",
    secrets: {
      supported: raw.secrets.supported === true,
      locked: raw.secrets.locked === true,
      backend: typeof raw.secrets.backend === "string" ? raw.secrets.backend : "",
    },
    passkey: {
      available: pk.available === true,
      rpId: typeof pk.rpId === "string" ? pk.rpId : "",
      registered: Number.isFinite(pk.registered) && pk.registered > 0 ? Math.floor(pk.registered) : 0,
      reason: typeof pk.reason === "string" ? pk.reason : "",
      hint: typeof pk.hint === "string" ? pk.hint : "",
    },
  };
}

/**
 * 探测当前页面是否处于远程会话模式。返回 { kind, session?, error? }：
 * - "remote"：已配对，session 是规范化的会话信息；
 * - "unauthenticated"：远程端口但没有有效会话（未配对 / 被吊销 / Cookie 过期）；
 * - "local"：本机控制 API（没有远程接口，404）；
 * - "unknown"：网络错误、5xx、响应格式不对等，error 是原因（调用方应稍后重试，期间按最小权限展示）。
 */
export async function probeRemote(opts = {}) {
  let raw;
  try {
    raw = await callRemote("GetSession", opts);
  } catch (e) {
    if (e instanceof ConnectError) {
      if (e.code === "unauthenticated") return { kind: "unauthenticated" };
      if (e.code === "unimplemented" || e.code === "not_found") return { kind: "local" };
    }
    return { kind: "unknown", error: e };
  }
  const session = normalizeSession(raw);
  return session ? { kind: "remote", session } : { kind: "unknown", error: new Error("会话信息格式错误") };
}

// ---------- 角色能力裁剪 ----------

const NO_CAPS = { halt: false, pluginWrite: false, resume: false, unlockSecrets: false, devices: false, bindPasskey: false };
/** 本机模式：控制 API 在回环上由 Token 保护，界面不裁剪。 */
const LOCAL_CAPS = { halt: true, pluginWrite: true, resume: true, unlockSecrets: false, devices: false, bindPasskey: false };

/**
 * 当前能力（界面提示用，裁决在服务端）。remote 是 { kind, session }：
 * - 本机模式：不裁剪；
 * - 远程已配对：readonly 只有急停；ops 加插件启停暂停；admin 再加解除急停、解锁密钥库、设备列表与绑定 Passkey；
 * - 未配对：什么都不能做；未知（探测失败）：只保留急停入口，其余按最小权限。
 */
export function capabilitiesFor(remote) {
  switch (remote && remote.kind) {
    case "local":
      return LOCAL_CAPS;
    case "remote": {
      const role = remote.session.device.role;
      const ops = role === "ops" || role === "admin";
      const admin = role === "admin";
      return { halt: true, pluginWrite: ops, resume: admin, unlockSecrets: admin, devices: admin, bindPasskey: admin };
    }
    case "unknown":
      return { ...NO_CAPS, halt: true };
    default:
      return NO_CAPS;
  }
}

const DENY_REASONS = {
  pluginWrite: "当前设备角色没有权限启停或暂停插件，需要 ops 或 admin 角色（请在本机用 duohelm remote 命令调整）",
  resume: "解除急停需要 admin 角色并通过二次验证",
  unlockSecrets: "解锁密钥库需要 admin 角色并通过二次验证",
  bindPasskey: "只有 admin 设备可以绑定 Passkey",
  devices: "完整设备列表只对 admin 设备可见",
};

/** 某项能力被裁掉时给用户看的原因（readonly 要明确说明“仅保留急停”）。 */
export function denyReason(cap, remote) {
  if (remote && remote.kind === "unknown") return "暂时无法确认当前设备的角色，已按最小权限处理；稍后会自动重试";
  if (remote && remote.kind === "unauthenticated") return "此浏览器尚未配对或会话已失效";
  const role = remote && remote.kind === "remote" ? remote.session.device.role : null;
  const base = DENY_REASONS[cap] ?? "当前设备角色无权执行此操作";
  return role === "readonly" ? `${base}。只读设备仅保留一键急停` : base;
}

// ---------- 二次验证：Passkey 与确认码 ----------

/** 浏览器能否使用 WebAuthn：安全上下文且有 PublicKeyCredential 与 navigator.credentials。 */
export function webauthnSupported(win) {
  return Boolean(win && win.isSecureContext !== false && win.PublicKeyCredential && win.navigator && win.navigator.credentials);
}

const PASSKEY_REASON_TEXT = {
  ip_host: "通过 IP 地址访问时无法使用 Passkey（WebAuthn 要求域名，例如 Tailscale MagicDNS 域名）",
  insecure_transport: "Passkey 只能在 HTTPS 下使用",
  invalid_host: "无法从当前访问地址得到合法域名，不能使用 Passkey",
};

/**
 * 二次验证走哪条路：Passkey 可用（域名 + HTTPS、浏览器支持 WebAuthn、本设备在该域名下已绑定）就优先 Passkey；
 * 否则回退到本机一次性确认码，并说明原因（引导用户）。
 * @returns {{primary: "passkey" | "code", canUsePasskey: boolean, note: string}}
 */
export function reauthPlan(session, env = {}) {
  const pk = session.passkey;
  if (!pk.available) {
    const why = PASSKEY_REASON_TEXT[pk.reason] ?? "当前访问方式不支持 Passkey";
    return { primary: "code", canUsePasskey: false, note: `${why}，请使用本机确认码（在运行 DuoHelm 的主机上执行 duohelm remote confirm-code）。` };
  }
  if (!env.webauthn) {
    return { primary: "code", canUsePasskey: false, note: "此浏览器不支持 WebAuthn，请使用本机确认码（在运行 DuoHelm 的主机上执行 duohelm remote confirm-code）。" };
  }
  if (pk.registered < 1) {
    return {
      primary: "code",
      canUsePasskey: false,
      note: "此设备在当前域名下还没有绑定 Passkey（admin 可在“设备与安全”页绑定），请先使用本机确认码（duohelm remote confirm-code）。",
    };
  }
  return { primary: "passkey", canUsePasskey: true, note: "" };
}

/** 规范确认码输入：去掉空格与连字符并转大写；格式（8 位 Crockford Base32）不对返回 null。 */
export function normalizeConfirmCode(input) {
  const s = String(input ?? "").replace(/[\s-]/g, "").toUpperCase();
  if (s.length !== CONFIRM_CODE_LEN) return null;
  for (const ch of s) if (!CONFIRM_CODE_ALPHABET.includes(ch)) return null;
  return s;
}

/** 路径 B：用本机确认码换取授权令牌。 */
export async function redeemConfirmCode(api, action, code) {
  const norm = normalizeConfirmCode(code);
  if (!norm) throw new Error("确认码应为 8 位字母或数字（可含空格与连字符）");
  return tokenFrom(await api.call("RedeemConfirmCode", { action, code: norm }));
}

function tokenFrom(res) {
  if (!isObj(res) || typeof res.token !== "string" || !res.token) throw new Error("服务端没有返回授权令牌");
  return res.token;
}

function pubKeyCred(cred, what) {
  if (!cred || !cred.response || !(cred.rawId instanceof ArrayBuffer || ArrayBuffer.isView(cred.rawId))) throw new Error(`浏览器没有返回有效的 ${what} 凭据`);
  return cred;
}

/** 路径 A：Passkey 断言（挑战 → 浏览器验证 → 提交），换取授权令牌。credentials 是 navigator.credentials（可注入）。 */
export async function passkeyAssert(api, credentials, action) {
  const o = await api.call("BeginAssertion", { action });
  const ids = Array.isArray(o.allowCredIds) ? o.allowCredIds : [];
  const cred = pubKeyCred(
    await credentials.get({
      publicKey: {
        challenge: b64urlDecode(o.challenge),
        rpId: o.rpId,
        allowCredentials: ids.map((id) => ({ type: "public-key", id: b64urlDecode(id) })),
        userVerification: "required",
        timeout: CEREMONY_TIMEOUT_MS,
      },
    }),
    "Passkey",
  );
  const r = cred.response;
  return tokenFrom(
    await api.call("FinishAssertion", {
      action,
      credId: b64urlEncode(cred.rawId),
      authenticatorData: b64urlEncode(r.authenticatorData),
      clientDataJson: b64urlEncode(r.clientDataJSON),
      signature: b64urlEncode(r.signature),
    }),
  );
}

/** admin 设备为自身绑定 Passkey（只保存公钥与凭据 ID）。返回 { credId, rpId }。 */
export async function passkeyRegister(api, credentials) {
  const o = await api.call("BeginRegistration", {});
  const exclude = Array.isArray(o.excludeCredIds) ? o.excludeCredIds : [];
  const cred = pubKeyCred(
    await credentials.create({
      publicKey: {
        challenge: b64urlDecode(o.challenge),
        rp: { id: o.rpId, name: "DuoHelm" },
        user: { id: new TextEncoder().encode(o.userId), name: o.userName || o.userId, displayName: o.userName || o.userId },
        pubKeyCredParams: [{ type: "public-key", alg: -7 }], // ES256：服务端只接受它
        excludeCredentials: exclude.map((id) => ({ type: "public-key", id: b64urlDecode(id) })),
        authenticatorSelection: { userVerification: "required", residentKey: "preferred" },
        attestation: "none",
        timeout: CEREMONY_TIMEOUT_MS,
      },
    }),
    "Passkey",
  );
  const r = cred.response;
  const res = await api.call("FinishRegistration", { attestationObject: b64urlEncode(r.attestationObject), clientDataJson: b64urlEncode(r.clientDataJSON) });
  return { credId: typeof res.credId === "string" ? res.credId : "", rpId: typeof res.rpId === "string" ? res.rpId : "" };
}

/** WebAuthn 仪式被用户取消 / 超时（NotAllowedError）：可以重试或改用确认码，不算错误。 */
export function isCeremonyCancelled(e) {
  return Boolean(e && (e.name === "NotAllowedError" || e.name === "AbortError"));
}

// ---------- 配对 ----------

/** 从用户粘贴的内容里取出一次性配对令牌：完整链接、/pair/<令牌> 或裸令牌。令牌只会被 POST 回当前站点自己。 */
export function parsePairInput(input) {
  const s = String(input ?? "").trim();
  if (PAIR_TOKEN_RE.test(s)) return s;
  const m = /\/pair\/([A-Za-z0-9_-]{43})(?:[/?#]|$)/.exec(s);
  return m ? m[1] : null;
}

/**
 * 兑换配对令牌：POST /pair/<令牌>（绝不 GET：GET 只渲染确认页，聊天软件的链接预览才不会消费令牌）。
 * 成功时服务端经 Set-Cookie 签发会话（HttpOnly，脚本读不到）并 303；失败抛带中文原因的错误，不回显令牌。
 */
export async function submitPairing(token, env = {}) {
  const fetchImpl = env.fetch ?? globalThis.fetch;
  if (!PAIR_TOKEN_RE.test(token)) throw new Error("配对链接格式不对");
  let res;
  try {
    res = await fetchImpl(`${PAIR_PATH_PREFIX}${token}`, { method: "POST", redirect: "manual", credentials: "same-origin", cache: "no-store", signal: env.signal });
  } catch (e) {
    throw new Error(`无法连接服务: ${e && e.message ? e.message : e}`);
  }
  if (res.type === "opaqueredirect" || (res.status >= 200 && res.status < 400)) return;
  if (res.status === 404) throw new Error("链接无效、已过期或已使用，请在本机重新执行 duohelm remote pair");
  if (res.status === 429) throw new Error("尝试过于频繁，已被临时锁定，请稍后再试");
  if (res.status === 403) throw new Error("此地址不接受明文 HTTP 配对，请改用 HTTPS 地址");
  throw new Error(`配对失败（HTTP ${res.status}），请在本机重新生成配对链接`);
}

// ---------- 状态栏与横幅的展示数据（纯函数） ----------

/** 非回环监听时顶部常驻的风险提示横幅。 */
export function bannerView(remote) {
  if (!remote || remote.kind !== "remote" || !remote.session.listenNonLoopback) return { visible: false, text: "" };
  const text = remote.session.riskNotice || "远程管理正监听在非回环地址上，同一网络里的其他设备可以连接到它。";
  return { visible: true, text: `风险提示：${text}` };
}

/** 密钥库锁定态：状态栏提示，以及是否向当前角色提供解锁入口（未支持远程解锁或已解锁则不显示）。 */
export function secretsView(remote) {
  if (!remote || remote.kind !== "remote" || !remote.session.secrets.supported || !remote.session.secrets.locked) {
    return { visible: false, text: "", canUnlock: false, why: "" };
  }
  const canUnlock = capabilitiesFor(remote).unlockSecrets;
  return {
    visible: true,
    text: "密钥库已锁定：依赖密钥的功能暂不可用",
    canUnlock,
    why: canUnlock ? "" : denyReason("unlockSecrets", remote),
  };
}
