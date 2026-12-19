// ui.js 的离线单测：错误边界隔离、确认弹窗的可访问性（ESC / 焦点管理）、主题偏好与格式化工具。
import assert from "node:assert/strict";
import test from "node:test";

import { FakeDocument, FakeEvent, settle } from "./fakedom.testutil.mjs";
import {
  THEME_KEY,
  applyTheme,
  cleanReason,
  confirmDialog,
  focusableIn,
  formatTimeNs,
  loadThemePref,
  mountSafe,
  nextThemePref,
  saveThemePref,
  truncateUtf8,
} from "./ui.js";

const byAction = (root, action) => root.find((n) => n.getAttribute("data-action") === action);

function key(target, k, extra = {}) {
  const ev = new FakeEvent("keydown", { key: k, ...extra });
  target.dispatchEvent(ev);
  return ev;
}

// ---------- mountSafe ----------

test("mountSafe：正常渲染返回 true 且不出现错误提示", async () => {
  const doc = new FakeDocument();
  const box = doc.createElement("div");
  doc.body.append(box);
  const ok = await mountSafe(box, (c) => {
    const p = c.ownerDocument.createElement("p");
    p.textContent = "你好";
    c.append(p);
  });
  assert.equal(ok, true);
  assert.equal(box.textContent, "你好");
  assert.equal(byAction(box, "retry"), null);
});

test("mountSafe：同步抛错只在本区域渲染“已停止工作 · 重试”，半成品被清掉，错误不外抛", async () => {
  const doc = new FakeDocument();
  const box = doc.createElement("div");
  doc.body.append(box);
  const ok = await mountSafe(box, (c) => {
    c.append(c.ownerDocument.createElement("span"));
    throw new Error("渲染炸了");
  });
  assert.equal(ok, false);
  assert.match(box.textContent, /已停止工作/);
  assert.match(box.textContent, /渲染炸了/);
  assert.ok(byAction(box, "retry"));
  assert.equal(box.find((n) => n.tagName === "SPAN"), null, "半成品内容必须被清掉");
});

test("mountSafe：异步渲染被拒绝同样被隔离", async () => {
  const doc = new FakeDocument();
  const box = doc.createElement("div");
  doc.body.append(box);
  const ok = await mountSafe(box, async () => {
    await Promise.resolve();
    throw new Error("异步炸了");
  });
  assert.equal(ok, false);
  assert.match(box.textContent, /异步炸了/);
});

test("mountSafe：区域故障不影响同级的其他区域（状态栏与急停按钮）", async () => {
  const doc = new FakeDocument();
  const view = doc.createElement("main");
  const statusbar = doc.createElement("footer");
  const haltButton = doc.createElement("button");
  haltButton.textContent = "急停";
  let clicks = 0;
  haltButton.addEventListener("click", () => clicks++);
  statusbar.append(haltButton);
  doc.body.append(view, statusbar);

  await mountSafe(view, () => {
    throw new Error("页面坏了");
  });

  assert.match(view.textContent, /已停止工作/);
  assert.equal(statusbar.children.length, 1);
  assert.equal(haltButton.textContent, "急停");
  haltButton.click();
  assert.equal(clicks, 1);
});

test("mountSafe：没有 onRetry 时点击重试用同一个 renderFn 重新挂载", async () => {
  const doc = new FakeDocument();
  const box = doc.createElement("div");
  doc.body.append(box);
  let calls = 0;
  await mountSafe(box, (c) => {
    calls++;
    if (calls === 1) throw new Error("第一次失败");
    c.textContent = "恢复了";
  });
  byAction(box, "retry").click();
  await settle();
  assert.equal(calls, 2);
  assert.equal(box.textContent, "恢复了");
});

test("mountSafe：点击重试调用 onRetry；onRetry 抛错仍停留在错误提示并显示新错误", async () => {
  const doc = new FakeDocument();
  const box = doc.createElement("div");
  doc.body.append(box);
  let retried = 0;
  await mountSafe(
    box,
    () => {
      throw new Error("旧错误");
    },
    () => {
      retried++;
      throw new Error("重试也失败");
    },
  );
  byAction(box, "retry").click();
  await settle();
  assert.equal(retried, 1);
  assert.match(box.textContent, /已停止工作/);
  assert.match(box.textContent, /重试也失败/);
});

test("mountSafe：较早发起、较晚完成的异步渲染失败不得覆盖新内容", async () => {
  const doc = new FakeDocument();
  const box = doc.createElement("div");
  doc.body.append(box);
  let rejectOld;
  const old = mountSafe(box, () => new Promise((_, rej) => (rejectOld = rej)));
  await mountSafe(box, (c) => {
    c.textContent = "新页面";
  });
  rejectOld(new Error("旧页面晚到的错误"));
  assert.equal(await old, false);
  assert.equal(box.textContent, "新页面");
});

test("mountSafe：错误文案按纯文本展示（不当作 HTML），过长被截断", async () => {
  const doc = new FakeDocument();
  const box = doc.createElement("div");
  doc.body.append(box);
  await mountSafe(box, () => {
    throw new Error(`<img src=x onerror=alert(1)>${"长".repeat(1000)}`);
  });
  assert.equal(box.find((n) => n.tagName === "IMG"), null);
  assert.ok(box.textContent.length < 600);
});

// ---------- confirmDialog ----------

function openDialog(doc, opts = {}) {
  const opener = doc.createElement("button");
  doc.body.append(opener);
  opener.focus();
  const result = confirmDialog(doc, { title: "确认？", message: "说明", ...opts });
  const backdrop = doc.body.find((n) => n.className === "modal-backdrop");
  return { opener, result, backdrop, dialog: backdrop.children[0] };
}

test("confirmDialog：具备 dialog 语义，默认焦点落在取消上", () => {
  const doc = new FakeDocument();
  const { dialog } = openDialog(doc);
  assert.equal(dialog.getAttribute("role"), "dialog");
  assert.equal(dialog.getAttribute("aria-modal"), "true");
  assert.ok(dialog.getAttribute("aria-labelledby"));
  assert.ok(dialog.getAttribute("aria-describedby"));
  assert.equal(doc.activeElement, byAction(dialog, "cancel"));
});

test("confirmDialog：ESC 取消并把焦点还给打开前的元素，弹窗移除", async () => {
  const doc = new FakeDocument();
  const { opener, result, backdrop, dialog } = openDialog(doc);
  const ev = key(doc.activeElement, "Escape");
  assert.equal(ev.defaultPrevented, true);
  assert.deepEqual(await result, { confirmed: false, value: "" });
  assert.equal(backdrop.isConnected, false);
  assert.equal(doc.activeElement, opener);
  assert.equal(dialog.parent, backdrop);
});

test("confirmDialog：点击确认返回 confirmed 与输入值；点击取消与点击遮罩视为取消", async () => {
  const doc = new FakeDocument();
  let d = openDialog(doc, { input: { label: "原因" } });
  d.dialog.find((n) => n.tagName === "INPUT").value = "排查完毕";
  byAction(d.dialog, "confirm").click();
  assert.deepEqual(await d.result, { confirmed: true, value: "排查完毕" });

  d = openDialog(doc, { input: { label: "原因" } });
  d.dialog.find((n) => n.tagName === "INPUT").value = "不应返回";
  byAction(d.dialog, "cancel").click();
  assert.deepEqual(await d.result, { confirmed: false, value: "" });

  d = openDialog(doc);
  d.backdrop.dispatchEvent(new FakeEvent("click")); // target 是遮罩本身
  assert.deepEqual(await d.result, { confirmed: false, value: "" });
});

test("confirmDialog：点在弹窗内部不会被当成点击遮罩", async () => {
  const doc = new FakeDocument();
  const { dialog, backdrop } = openDialog(doc);
  dialog.dispatchEvent(new FakeEvent("click")); // 冒泡到遮罩，但 target 是弹窗
  await settle();
  assert.equal(backdrop.isConnected, true);
  byAction(dialog, "cancel").click();
});

test("confirmDialog：Tab / Shift+Tab 在弹窗内循环，不会跳出", async () => {
  const doc = new FakeDocument();
  const { dialog } = openDialog(doc, { input: { label: "原因" } });
  const input = dialog.find((n) => n.tagName === "INPUT");
  const cancel = byAction(dialog, "cancel");
  const confirm = byAction(dialog, "confirm");

  confirm.focus();
  assert.equal(key(confirm, "Tab").defaultPrevented, true);
  assert.equal(doc.activeElement, input, "最后一个再 Tab 回到第一个");

  assert.equal(key(input, "Tab", { shiftKey: true }).defaultPrevented, true);
  assert.equal(doc.activeElement, confirm, "第一个 Shift+Tab 回到最后一个");

  // 中间位置交给浏览器默认行为
  cancel.focus();
  assert.equal(key(cancel, "Tab").defaultPrevented, false);
  byAction(dialog, "cancel").click();
});

test("focusableIn：跳过带 hidden 的节点的整棵子树（被隐藏的 label 里的 input 不可聚焦）", () => {
  const doc = new FakeDocument();
  const root = doc.createElement("div");
  const label = doc.createElement("label");
  const hiddenInput = doc.createElement("input");
  label.append(hiddenInput);
  label.setAttribute("hidden", "");
  const shownBtn = doc.createElement("button");
  const nestedBtn = doc.createElement("button");
  const wrap = doc.createElement("div");
  wrap.append(nestedBtn);
  root.append(label, shownBtn, wrap);
  assert.deepEqual(focusableIn(root), [shownBtn, nestedBtn]);
  label.removeAttribute("hidden");
  assert.deepEqual(focusableIn(root), [hiddenInput, shownBtn, nestedBtn], "取消隐藏后恢复可聚焦");
});

test("confirmDialog：输入框里按回车确认", async () => {
  const doc = new FakeDocument();
  const { dialog, result } = openDialog(doc, { input: { label: "原因" }, initialFocus: "input" });
  const input = dialog.find((n) => n.tagName === "INPUT");
  assert.equal(doc.activeElement, input);
  input.value = "ok";
  key(input, "Enter");
  assert.deepEqual(await result, { confirmed: true, value: "ok" });
});

test("confirmDialog：输入法组合态（isComposing / keyCode 229）下的回车只是上屏，不得确认", async () => {
  const doc = new FakeDocument();
  const { dialog, result, backdrop } = openDialog(doc, { input: { label: "原因" }, initialFocus: "input" });
  const input = dialog.find((n) => n.tagName === "INPUT");
  input.value = "已排";
  assert.equal(key(input, "Enter", { isComposing: true }).defaultPrevented, false);
  assert.equal(key(input, "Enter", { keyCode: 229 }).defaultPrevented, false);
  await settle();
  assert.equal(backdrop.isConnected, true, "组合态回车不应关闭弹窗");
  input.value = "已排查";
  key(input, "Enter", { isComposing: false, keyCode: 13 }); // 组合结束后的回车才确认
  assert.deepEqual(await result, { confirmed: true, value: "已排查" });
});

test("confirmDialog：弹窗带 tabindex=-1，焦点落在弹窗容器 / body / 弹窗外元素时 ESC 仍能关闭", async () => {
  for (const place of ["dialog", "body", "outside"]) {
    const doc = new FakeDocument();
    const outside = doc.createElement("footer");
    doc.body.append(outside);
    const { dialog, result, backdrop, opener } = openDialog(doc);
    assert.equal(dialog.getAttribute("tabindex"), "-1");
    const from = { dialog, body: doc.body, outside }[place];
    from.focus();
    const ev = key(from, "Escape");
    assert.equal(ev.defaultPrevented, true, place);
    assert.deepEqual(await result, { confirmed: false, value: "" }, place);
    assert.equal(backdrop.isConnected, false, place);
    assert.equal(doc.activeElement, opener, place);
  }
});

test("confirmDialog：焦点不在弹窗内的按钮上（body / 弹窗容器 / 弹窗外）时 Tab 与 Shift+Tab 被拉回弹窗", async () => {
  const doc = new FakeDocument();
  const outside = doc.createElement("button");
  doc.body.append(outside);
  const { dialog } = openDialog(doc);
  const cancel = byAction(dialog, "cancel");
  const confirm = byAction(dialog, "confirm");
  for (const from of [doc.body, dialog, outside]) {
    from.focus();
    assert.equal(key(from, "Tab").defaultPrevented, true);
    assert.equal(doc.activeElement, cancel, "Tab 回到第一个可聚焦元素");
    from.focus();
    assert.equal(key(from, "Tab", { shiftKey: true }).defaultPrevented, true);
    assert.equal(doc.activeElement, confirm, "Shift+Tab 回到最后一个可聚焦元素");
  }
  cancel.click();
});

test("confirmDialog：关闭后移除 document 上的 keydown 监听，且不再响应按键", async () => {
  const doc = new FakeDocument();
  const { dialog, result } = openDialog(doc);
  assert.equal(doc.listenerCount("keydown"), 1);
  byAction(dialog, "cancel").click();
  await result;
  assert.equal(doc.listenerCount("keydown"), 0);

  const second = openDialog(doc);
  assert.equal(doc.listenerCount("keydown"), 1, "再次打开只有一个监听");
  key(doc.body, "Escape");
  await second.result;
  assert.equal(doc.listenerCount("keydown"), 0);
  assert.equal(key(doc.body, "Tab").defaultPrevented, false, "已关闭后的 Tab 不再被劫持");
});

test("confirmDialog：再次打开会先把上一个按取消关闭，同一时刻只有一个弹窗", async () => {
  const doc = new FakeDocument();
  const first = openDialog(doc);
  const second = openDialog(doc);
  assert.deepEqual(await first.result, { confirmed: false, value: "" });
  assert.equal(first.backdrop.isConnected, false);
  assert.equal(second.backdrop.isConnected, true);
  assert.equal(doc.body.findAll((n) => n.className === "modal-backdrop").length, 1);
  byAction(second.dialog, "cancel").click();
  await second.result;
});

test("confirmDialog：标题与说明按纯文本展示", () => {
  const doc = new FakeDocument();
  const { dialog } = openDialog(doc, { title: "<b>x</b>", message: "<script>1</script>" });
  assert.equal(dialog.find((n) => n.tagName === "B" || n.tagName === "SCRIPT"), null);
  assert.match(dialog.textContent, /<b>x<\/b>/);
  byAction(dialog, "cancel").click();
});

// ---------- 主题 ----------

function memoryStorage(initial = {}, { throws = false } = {}) {
  const m = new Map(Object.entries(initial));
  return {
    getItem(k) {
      if (throws) throw new Error("denied");
      return m.has(k) ? m.get(k) : null;
    },
    setItem(k, v) {
      if (throws) throw new Error("denied");
      m.set(k, String(v));
    },
  };
}

test("主题偏好：非法值与存储异常回退为 system；循环切换；落盘", () => {
  assert.equal(loadThemePref(undefined), "system");
  assert.equal(loadThemePref(memoryStorage({ [THEME_KEY]: "dark" })), "dark");
  assert.equal(loadThemePref(memoryStorage({ [THEME_KEY]: "neon" })), "system");
  assert.equal(loadThemePref(memoryStorage({}, { throws: true })), "system");

  assert.equal(nextThemePref("system"), "light");
  assert.equal(nextThemePref("light"), "dark");
  assert.equal(nextThemePref("dark"), "system");
  assert.equal(nextThemePref("bogus"), "system");

  const st = memoryStorage();
  saveThemePref(st, "dark");
  assert.equal(st.getItem(THEME_KEY), "dark");
  saveThemePref(st, "neon");
  assert.equal(st.getItem(THEME_KEY), "dark", "非法偏好不落盘");
  assert.doesNotThrow(() => saveThemePref(memoryStorage({}, { throws: true }), "light"));
});

test("applyTheme：light / dark 写 data-theme，system 移除交给 prefers-color-scheme", () => {
  const doc = new FakeDocument();
  applyTheme(doc, "dark");
  assert.equal(doc.documentElement.getAttribute("data-theme"), "dark");
  applyTheme(doc, "light");
  assert.equal(doc.documentElement.getAttribute("data-theme"), "light");
  applyTheme(doc, "system");
  assert.equal(doc.documentElement.hasAttribute("data-theme"), false);
});

// ---------- 格式化与清洗 ----------

test("formatTimeNs：int64 字符串 → 本地时间；缺失 / 非法为 —", () => {
  const ns = String(BigInt(Date.UTC(2026, 11, 13, 12, 0, 0)) * 1_000_000n);
  const d = new Date(Date.UTC(2026, 11, 13, 12, 0, 0));
  const pad = (n) => String(n).padStart(2, "0");
  assert.equal(
    formatTimeNs(ns),
    `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`,
  );
  for (const bad of [undefined, null, "", "abc", "1.5", "99999999999999999999999999", "0", 0, "-5"]) {
    assert.equal(formatTimeNs(bad), "—", String(bad));
  }
});

test("cleanReason：控制字符与换行换成空格、合并空白、去首尾", () => {
  assert.equal(cleanReason("  a\tb\nc\u0000d  "), "a b c d");
  assert.equal(cleanReason(undefined), "");
});

test("truncateUtf8：按字节上限截断且不切断码点", () => {
  assert.deepEqual(truncateUtf8("abc", 3), { text: "abc", truncated: false });
  assert.deepEqual(truncateUtf8("abcd", 3), { text: "abc", truncated: true });
  const r = truncateUtf8("中文原因", 7); // 每个汉字 3 字节 → 最多 2 个
  assert.deepEqual(r, { text: "中文", truncated: true });
  assert.equal(truncateUtf8("😀😀", 5).text, "😀");
  const long = truncateUtf8("急".repeat(200), 256);
  assert.ok(new TextEncoder().encode(long.text).length <= 256);
});
