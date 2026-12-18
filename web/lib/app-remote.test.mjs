// app.js 远程模式集成测试：模式判定、未配对提示页、风险横幅、角色裁剪、解除急停二次验证、密钥库锁定态与解锁、会话失效与恢复。
// 全部经注入的假探测 / 假 call / 假事件流 / 假时钟 / 假 DOM 驱动，离线、不依赖真实 sleep。
import assert from "node:assert/strict";
import test from "node:test";

import { REQUIRED_IDS, createApp } from "../app.js";
import { ConnectError } from "./connect.js";
import { FakeDocument, FakeWindow, buildShell, settle } from "./fakedom.testutil.mjs";
import { ACTION_RESUME, REAUTH_HEADER, normalizeSession } from "./remote.js";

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
  async fireAll() {
    const due = [...this.timers.entries()];
    for (const [id, t] of due) {
      this.timers.delete(id);
      t.fn();
    }
    await settle(8);
  }
}

const dev = (role) => ({ deviceId: "d1", name: "手机", role, createdAtNs: "1790000000000000000", lastSeenNs: "1790000100000000000", current: true });
const remoteProbe = (role = "admin", over = {}) => ({
  kind: "remote",
  session: normalizeSession({
    device: dev(role),
    devices: [dev(role)],
    listenNonLoopback: true,
    riskNotice: "监听在非回环地址",
    secrets: { supported: true, locked: false, backend: "file" },
    passkey: { available: false, reason: "ip_host", registered: 0 },
    ...over,
  }),
});
const lockedProbe = (role = "admin") => remoteProbe(role, { secrets: { supported: true, locked: true, backend: "file" } });

const haltOn = { halted: true, sinceNs: "1790000000000000000", reason: "手动", byClient: "web" };
const P = (name) => ({ name, pluginId: `${name}.id`, state: "PLUGIN_STATE_ACTIVE" });

function setup({ probes, handlers = {}, reauth, unlock, confirm, fetch } = {}) {
  const doc = new FakeDocument();
  buildShell(doc, REQUIRED_IDS);
  const win = new FakeWindow();
  const clock = new FakeClock();
  const calls = [];
  const call = async (method, req, opts) => {
    calls.push({ method, req, opts });
    const h = { GetStatus: { kernelVersion: "v0.3.0", halt: {}, plugins: { active: 1 } }, ListPlugins: { plugins: [P("sim-echo")] }, ...handlers }[method];
    if (h === undefined) throw new ConnectError("unimplemented", `未脚本化的方法 ${method}`);
    return typeof h === "function" ? h(req, calls.filter((c) => c.method === method).length) : h;
  };
  const w = { started: 0 };
  const watch = (opts) => {
    w.started++;
    w.opts = opts;
    const done = new Promise((resolve) => opts.signal.addEventListener("abort", resolve));
    return { stop() {}, done };
  };
  const queue = [...probes];
  let probeCount = 0;
  const probe = async () => {
    probeCount++;
    return queue.length > 1 ? queue.shift() : queue[0];
  };
  const app = createApp({ doc, win, call, watch, clock, probe, reauth, unlock, confirm, fetch, storage: undefined, credentials: undefined, webauthn: false });
  const el = (id) => doc.getElementById(id);
  return { doc, win, clock, calls, w, app, el, probeCount: () => probeCount, count: (m) => calls.filter((c) => c.method === m).length };
}

async function started(opts) {
  const s = setup(opts);
  await s.app.start();
  await settle();
  return s;
}

const hidden = (el) => el.hasAttribute("hidden");
const pluginButton = (s, action) => s.el("view").findAll((n) => n.getAttribute("data-plugin") === "sim-echo" && n.getAttribute("data-action") === action)[0];
const navRoutes = (s) => s.el("nav-list").findAll((n) => n.getAttribute("data-route")).map((n) => n.getAttribute("data-route"));

// ---------- 模式判定 ----------

test("本机模式：不显示横幅与锁定提示，不展示“设备与安全”，轮询时不再探测会话", async () => {
  const s = await started({ probes: [{ kind: "local" }] });
  assert.equal(hidden(s.el("remote-banner")), true);
  assert.equal(hidden(s.el("status-secrets")), true);
  assert.equal(hidden(s.el("status-unlock")), true);
  assert.deepEqual(navRoutes(s), ["plugins", "tasks", "audit"]);
  assert.equal(pluginButton(s, "pause").hasAttribute("disabled"), false);
  await s.clock.fireAll();
  assert.equal(s.probeCount(), 1, "本机模式只在启动时探测一次");
  assert.equal(s.w.started, 1);
});

test("远程模式（非回环监听）：顶部常驻风险横幅，并多出“设备与安全”页", async () => {
  const s = await started({ probes: [remoteProbe("admin")] });
  assert.equal(hidden(s.el("remote-banner")), false);
  assert.match(s.el("remote-banner").textContent, /风险提示：监听在非回环地址/);
  assert.deepEqual(navRoutes(s), ["plugins", "tasks", "audit", "security"]);
  const loop = await started({ probes: [remoteProbe("admin", { listenNonLoopback: false })] });
  assert.equal(hidden(loop.el("remote-banner")), true, "回环监听不显示风险横幅");
});

// ---------- 角色裁剪 ----------

test("readonly：插件写按钮全部禁用并说明原因，一键急停仍可用，解除急停禁用", async () => {
  const s = await started({ probes: [remoteProbe("readonly")] });
  for (const action of ["start", "stop", "pause"]) {
    assert.equal(pluginButton(s, action).hasAttribute("disabled"), true, action);
    assert.match(pluginButton(s, action).getAttribute("title"), /仅保留一键急停/);
  }
  const halt = s.el("halt-button");
  assert.equal(halt.hasAttribute("disabled"), false);
  await s.app.haltNow();
  assert.equal(s.count("Halt"), 1, "readonly 可以急停");

  const h = await started({ probes: [remoteProbe("readonly")], handlers: { GetStatus: { halt: haltOn } } });
  assert.equal(h.el("halt-button").getAttribute("data-action"), "resume");
  assert.equal(h.el("halt-button").hasAttribute("disabled"), true);
  assert.match(h.el("halt-button").getAttribute("title"), /admin/);
});

test("ops：可以启停暂停插件，但解除急停被禁用；resumeFlow 不会弹窗也不发请求", async () => {
  let confirms = 0;
  const s = await started({
    probes: [remoteProbe("ops")],
    handlers: { GetStatus: { halt: haltOn } },
    confirm: async () => (confirms++, { confirmed: true, value: "" }),
  });
  assert.equal(pluginButton(s, "pause").hasAttribute("disabled"), false);
  assert.equal(s.el("halt-button").hasAttribute("disabled"), true);
  await s.app.resumeFlow();
  assert.equal(confirms, 0);
  assert.equal(s.count("Resume"), 0);
});

test("轮询发现角色降级：当前页面立即按新角色重绘", async () => {
  const s = await started({ probes: [remoteProbe("admin"), remoteProbe("readonly")] });
  assert.equal(pluginButton(s, "pause").hasAttribute("disabled"), false);
  await s.clock.fireAll();
  assert.equal(pluginButton(s, "pause").hasAttribute("disabled"), true);
});

// ---------- 解除急停的二次验证 ----------

test("admin 解除急停：确认后先二次验证，授权令牌放进请求头发给 Resume", async () => {
  const reauthCalls = [];
  const s = await started({
    probes: [remoteProbe("admin")],
    handlers: { GetStatus: { halt: haltOn }, Resume: { halt: {} } },
    confirm: async () => ({ confirmed: true, value: "排查完毕" }),
    reauth: async (doc, opts, deps) => (reauthCalls.push(opts), { token: "TOK-1" }),
  });
  await s.app.resumeFlow();
  assert.equal(reauthCalls.length, 1);
  assert.equal(reauthCalls[0].action, ACTION_RESUME);
  assert.equal(reauthCalls[0].session.device.role, "admin");
  const resume = s.calls.find((c) => c.method === "Resume");
  assert.deepEqual(resume.req, { reason: "排查完毕" });
  assert.deepEqual(resume.opts.headers, { [REAUTH_HEADER]: "TOK-1" });
  assert.equal(s.app.viewModel().mode, "running");
});

test("admin 解除急停：二次验证被取消则不发 Resume，保持急停", async () => {
  const s = await started({
    probes: [remoteProbe("admin")],
    handlers: { GetStatus: { halt: haltOn }, Resume: { halt: {} } },
    confirm: async () => ({ confirmed: true, value: "" }),
    reauth: async () => null,
  });
  await s.app.resumeFlow();
  assert.equal(s.count("Resume"), 0);
  assert.equal(s.app.viewModel().mode, "halted");
});

test("本机模式解除急停：不走二次验证、不带授权请求头（行为与此前一致）", async () => {
  const s = await started({
    probes: [{ kind: "local" }],
    handlers: { GetStatus: { halt: haltOn }, Resume: { halt: {} } },
    confirm: async () => ({ confirmed: true, value: "" }),
    reauth: async () => assert.fail("本机模式不应二次验证"),
  });
  await s.app.resumeFlow();
  const resume = s.calls.find((c) => c.method === "Resume");
  assert.equal(resume.opts.headers, undefined);
});

// ---------- 密钥库锁定态 ----------

test("锁定态：状态栏提示已锁定，admin 的解锁按钮可用并打开解锁表单，成功后提示消失", async () => {
  const unlockCalls = [];
  const s = await started({
    probes: [lockedProbe("admin"), remoteProbe("admin")], // 第二次探测（解锁后）：已解锁
    unlock: async (doc, deps, getSession) => (unlockCalls.push(getSession().device.role), true),
  });
  assert.equal(hidden(s.el("status-secrets")), false);
  assert.match(s.el("status-secrets").textContent, /密钥库已锁定/);
  assert.equal(hidden(s.el("status-unlock")), false);
  assert.equal(s.el("status-unlock").hasAttribute("disabled"), false);
  s.el("status-unlock").click();
  await settle(8);
  assert.deepEqual(unlockCalls, ["admin"]);
  assert.equal(hidden(s.el("status-secrets")), true, "解锁后重新探测，锁定提示消失");
  assert.equal(hidden(s.el("status-unlock")), true);
});

test("锁定态：ops 也能看到锁定提示，但解锁按钮禁用并说明需要 admin，点击不打开表单", async () => {
  const s = await started({ probes: [lockedProbe("ops")], unlock: async () => assert.fail("非 admin 不应打开解锁表单") });
  assert.equal(hidden(s.el("status-secrets")), false);
  assert.equal(s.el("status-unlock").hasAttribute("disabled"), true);
  assert.match(s.el("status-unlock").getAttribute("title"), /admin/);
  s.el("status-unlock").click();
  await settle();
});

test("锁定态：用户取消解锁表单后提示仍在", async () => {
  const s = await started({ probes: [lockedProbe("admin")], unlock: async () => false });
  s.el("status-unlock").click();
  await settle(8);
  assert.equal(hidden(s.el("status-secrets")), false);
  assert.equal(s.el("status-unlock").hasAttribute("disabled"), false);
});

test("锁定态：解锁表单因会话失效而返回 false 时立即重新探测并落到配对提示页（不等下一次轮询）", async () => {
  const s = await started({ probes: [lockedProbe("admin"), { kind: "unauthenticated" }], unlock: async () => false });
  s.el("status-unlock").click();
  await settle(10);
  assert.match(s.el("view").textContent, /尚未配对或会话已失效/);
  assert.equal(s.probeCount(), 2);
});

test("未配对 / 会话失效后直接调用 haltNow：不发 Halt 请求；急停遇到 unauthenticated 时立即重新探测", async () => {
  const u = await started({ probes: [{ kind: "unauthenticated" }] });
  await u.app.haltNow();
  assert.equal(u.count("Halt"), 0, "未配对时没有急停能力");

  const s = await started({
    probes: [remoteProbe("readonly"), { kind: "unauthenticated" }],
    handlers: {
      Halt: () => {
        throw new ConnectError("unauthenticated", "未认证");
      },
    },
  });
  await s.app.haltNow();
  await settle(8);
  assert.match(s.el("view").textContent, /尚未配对或会话已失效/);
});

// ---------- 未配对与会话失效 ----------

test("未配对：只显示配对提示页，不启动事件流、不请求内核、没有轮询，急停按钮禁用", async () => {
  const s = await started({ probes: [{ kind: "unauthenticated" }] });
  assert.match(s.el("view").textContent, /尚未配对或会话已失效/);
  assert.equal(s.w.started, 0);
  assert.equal(s.calls.length, 0);
  assert.equal(s.clock.timers.size, 0);
  assert.equal(s.el("halt-button").hasAttribute("disabled"), true);
  assert.match(s.el("halt-button").getAttribute("title"), /配对/);
  assert.equal(s.el("status-conn-text").textContent, "未配对");
  assert.deepEqual(navRoutes(s), []);
  assert.equal(s.app.viewModel().mode, "unknown");
});

test("配对：点“确认配对”以 POST 兑换后重新探测，进入已配对界面并启动事件流", async () => {
  const fetched = [];
  const s = await started({
    probes: [{ kind: "unauthenticated" }, remoteProbe("ops")],
    fetch: async (url, init) => (fetched.push([url, init.method]), { type: "opaqueredirect", status: 0 }),
  });
  const input = s.el("view").findAll((n) => n.getAttribute("data-role") === "pair-link")[0];
  input.value = `https://nas.ts.net:8443/pair/${"C".repeat(43)}`;
  s.el("view").findAll((n) => n.getAttribute("data-action") === "pair")[0].click();
  await settle(10);
  assert.deepEqual(fetched, [[`/pair/${"C".repeat(43)}`, "POST"]]);
  assert.equal(s.w.started, 1);
  assert.deepEqual(navRoutes(s), ["plugins", "tasks", "audit", "security"]);
  assert.equal(s.el("halt-button").hasAttribute("disabled"), false);
  assert.doesNotMatch(s.el("view").textContent, /尚未配对/);
});

test("配对后仍探测不到会话（Cookie 未保存）：留在提示页并说明原因", async () => {
  const s = await started({
    probes: [{ kind: "unauthenticated" }],
    fetch: async () => ({ type: "opaqueredirect", status: 0 }),
  });
  s.el("view").findAll((n) => n.getAttribute("data-role") === "pair-link")[0].value = "D".repeat(43);
  s.el("view").findAll((n) => n.getAttribute("data-action") === "pair")[0].click();
  await settle(10);
  assert.match(s.el("view").textContent, /没有保存会话/);
  assert.equal(s.w.started, 0);
});

test("会话失效（轮询发现被吊销）：停止事件流与轮询，回到配对提示页，状态回到“未知”", async () => {
  const s = await started({ probes: [remoteProbe("admin"), { kind: "unauthenticated" }], handlers: { GetStatus: { halt: haltOn } } });
  assert.equal(s.app.viewModel().mode, "halted");
  const signal = s.w.opts.signal;
  await s.clock.fireAll();
  assert.equal(signal.aborted, true, "事件流被停止");
  assert.match(s.el("view").textContent, /尚未配对或会话已失效/);
  assert.equal(s.app.viewModel().mode, "unknown", "旧的急停状态不再可信");
  assert.equal(s.clock.timers.size, 0, "不再轮询");
  assert.equal(s.el("halt-button").hasAttribute("disabled"), true);
  assert.equal(hidden(s.el("remote-banner")), true);
});

test("会话失效（内核调用返回 unauthenticated）：立即重新探测并落到配对提示页", async () => {
  let n = 0;
  const s = await started({
    probes: [remoteProbe("readonly"), { kind: "unauthenticated" }],
    handlers: {
      GetStatus: () => {
        if (++n > 1) throw new ConnectError("unauthenticated", "未认证");
        return { halt: {} };
      },
    },
  });
  await s.app.refresh();
  await settle(8);
  assert.match(s.el("view").textContent, /尚未配对或会话已失效/);
});

// ---------- 探测失败 ----------

test("探测失败（未知）：按最小权限展示（写按钮禁用、急停可用），下次轮询恢复为本机模式后放开", async () => {
  const s = await started({ probes: [{ kind: "unknown", error: new Error("net") }, { kind: "local" }] });
  assert.equal(pluginButton(s, "pause").hasAttribute("disabled"), true);
  assert.match(pluginButton(s, "pause").getAttribute("title"), /最小权限/);
  assert.equal(s.el("halt-button").hasAttribute("disabled"), false);
  await s.clock.fireAll();
  assert.equal(pluginButton(s, "pause").hasAttribute("disabled"), false);
});

test("已配对后的暂时性探测失败不推翻最后一次已知会话（横幅与角色保持）", async () => {
  const s = await started({ probes: [remoteProbe("ops"), { kind: "unknown", error: new Error("5xx") }] });
  await s.clock.fireAll();
  assert.equal(s.app.remote.kind, "remote");
  assert.equal(hidden(s.el("remote-banner")), false);
  assert.equal(pluginButton(s, "pause").hasAttribute("disabled"), false);
});

test("stop()：解除全部监听并停止事件流", async () => {
  const s = await started({ probes: [lockedProbe("admin")] });
  const signal = s.w.opts.signal;
  await s.app.stop();
  assert.equal(signal.aborted, true);
  assert.equal(s.el("status-unlock").listenerCount("click"), 0);
  assert.equal(s.clock.timers.size, 0);
});
