// 离线测试用的最小假 DOM：只实现 ui.js / app.js 用到的那部分（元素树、属性、事件冒泡、焦点），
// 不依赖 jsdom 等第三方库。本文件是测试辅助，不属于运行时资源：后缀 .testutil.mjs 不进入 //go:embed 清单。

export class FakeEvent {
  constructor(type, init = {}) {
    this.type = type;
    this.target = null;
    this.defaultPrevented = false;
    this.propagationStopped = false;
    Object.assign(this, init);
  }

  preventDefault() {
    this.defaultPrevented = true;
  }

  stopPropagation() {
    this.propagationStopped = true;
  }
}

export class FakeElement {
  nodeType = 1;
  parent = null;
  children = [];
  #attrs = new Map();
  #listeners = new Map();
  #text = "";
  id = "";
  className = "";
  value = "";

  constructor(doc, tagName) {
    this.ownerDocument = doc;
    this.tagName = String(tagName).toUpperCase();
  }

  get isConnected() {
    for (let n = this; n; n = n.parent) if (n === this.ownerDocument.body) return true;
    return false;
  }

  setAttribute(name, value) {
    this.#attrs.set(name, String(value));
  }

  getAttribute(name) {
    return this.#attrs.has(name) ? this.#attrs.get(name) : null;
  }

  hasAttribute(name) {
    return this.#attrs.has(name);
  }

  removeAttribute(name) {
    this.#attrs.delete(name);
  }

  get textContent() {
    return this.children.length > 0 ? this.children.map((c) => c.textContent).join("") : this.#text;
  }

  set textContent(v) {
    this.children.forEach((c) => (c.parent = null));
    this.children = [];
    this.#text = String(v);
  }

  append(...nodes) {
    for (const n of nodes) {
      n.remove?.();
      n.parent = this;
      this.children.push(n);
    }
  }

  appendChild(n) {
    this.append(n);
    return n;
  }

  replaceChildren(...nodes) {
    this.children.forEach((c) => (c.parent = null));
    this.children = [];
    this.#text = "";
    this.append(...nodes);
  }

  remove() {
    if (!this.parent) return;
    this.parent.children = this.parent.children.filter((c) => c !== this);
    this.parent = null;
  }

  addEventListener(type, fn) {
    if (!this.#listeners.has(type)) this.#listeners.set(type, []);
    this.#listeners.get(type).push(fn);
  }

  removeEventListener(type, fn) {
    const list = this.#listeners.get(type);
    if (list) this.#listeners.set(type, list.filter((f) => f !== fn));
  }

  listenerCount(type) {
    return (this.#listeners.get(type) ?? []).length;
  }

  /** 触发事件并向父级冒泡（stopPropagation 后停止）。 */
  dispatchEvent(ev) {
    if (!ev.target) ev.target = this;
    let top = this;
    for (let n = this; n && !ev.propagationStopped; n = n.parent) {
      top = n;
      for (const fn of [...(n.#listeners.get(ev.type) ?? [])]) fn(ev);
    }
    // 已挂在文档树上的事件继续冒泡到 document（与真实 DOM 一致）
    if (!ev.propagationStopped && top === this.ownerDocument.documentElement) this.ownerDocument.fire(ev);
    return !ev.defaultPrevented;
  }

  click() {
    if (this.hasAttribute("disabled")) return;
    this.dispatchEvent(new FakeEvent("click"));
  }

  focus() {
    this.ownerDocument.activeElement = this;
  }

  /** 按文档顺序收集满足条件的后代。 */
  findAll(pred) {
    const out = [];
    const walk = (n) => {
      for (const c of n.children) {
        if (pred(c)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }

  find(pred) {
    return this.findAll(pred)[0] ?? null;
  }
}

export class FakeDocument {
  title = "";
  activeElement = null;

  constructor() {
    this.documentElement = new FakeElement(this, "html");
    this.body = new FakeElement(this, "body");
    this.documentElement.append(this.body);
  }

  #listeners = new Map();

  createElement(tag) {
    return new FakeElement(this, tag);
  }

  addEventListener(type, fn) {
    if (!this.#listeners.has(type)) this.#listeners.set(type, []);
    this.#listeners.get(type).push(fn);
  }

  removeEventListener(type, fn) {
    this.#listeners.set(type, (this.#listeners.get(type) ?? []).filter((f) => f !== fn));
  }

  listenerCount(type) {
    return (this.#listeners.get(type) ?? []).length;
  }

  /** 供元素冒泡到文档层时调用。 */
  fire(ev) {
    for (const fn of [...(this.#listeners.get(ev.type) ?? [])]) fn(ev);
  }

  /** 直接在文档上派发事件（焦点在 body 之外的无元素位置时的键盘事件）。 */
  dispatchEvent(ev) {
    if (!ev.target) ev.target = this.body;
    this.fire(ev);
    return !ev.defaultPrevented;
  }

  getElementById(id) {
    return this.body.find((n) => n.id === id);
  }
}

/** 假 window：只含 location.hash 与 hashchange 监听。 */
export class FakeWindow {
  location = { hash: "" };
  #listeners = new Map();

  addEventListener(type, fn) {
    if (!this.#listeners.has(type)) this.#listeners.set(type, []);
    this.#listeners.get(type).push(fn);
  }

  removeEventListener(type, fn) {
    this.#listeners.set(type, (this.#listeners.get(type) ?? []).filter((f) => f !== fn));
  }

  listenerCount(type) {
    return (this.#listeners.get(type) ?? []).length;
  }

  navigate(hash) {
    this.location.hash = hash;
    for (const fn of [...(this.#listeners.get("hashchange") ?? [])]) fn(new FakeEvent("hashchange"));
  }
}

/** 在假文档里搭出与 index.html 同 id 的主壳骨架（shell.test.mjs 核对 index.html 含这些 id）。 */
export function buildShell(doc, ids) {
  const make = (tag, id, parent) => {
    const el = doc.createElement(tag);
    el.id = id;
    parent.append(el);
    return el;
  };
  const root = doc.createElement("div");
  doc.body.append(root);
  const tags = {
    "nav-list": "ul",
    "theme-toggle": "button",
    "halt-reason": "input",
    "halt-button": "button",
    view: "main",
    statusbar: "footer",
  };
  for (const id of ids) make(tags[id] ?? "span", id, root);
  doc.getElementById("halt-button")?.setAttribute("data-action", "halt");
  return root;
}

/** 让已就绪的微任务与回调跑完（宏任务切换，不是等待时间）。 */
export async function settle(times = 5) {
  for (let i = 0; i < times; i++) await new Promise((r) => setImmediate(r));
}
