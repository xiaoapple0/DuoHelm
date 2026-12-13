// 页面离线测试的公共替身：假 DOM 容器、可脚本化的 ctx（call / signal / onLive）、可手动完成的 Promise。
// 测试辅助，不属于运行时资源：后缀 .testutil.mjs 不进入 //go:embed 清单。
import { ConnectError } from "../lib/connect.js";
import { FakeDocument } from "../lib/fakedom.testutil.mjs";

export function mount() {
  const doc = new FakeDocument();
  const container = doc.createElement("main");
  doc.body.append(container);
  return { doc, container };
}

export function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

/**
 * 可脚本化的 ctx。handlers[method] 是固定响应或函数 (req, n, extra) => 响应 / Promise；
 * 未脚本化的方法抛 unimplemented。fire(info) 模拟 app.js 分发实时事件。
 */
export function makeCtx(handlers = {}) {
  const calls = [];
  const ctl = new AbortController();
  let handler = null;
  const ctx = {
    signal: ctl.signal,
    async call(method, req, extra) {
      calls.push({ method, req, extra });
      const h = handlers[method];
      if (h === undefined) throw new ConnectError("unimplemented", `未脚本化的方法 ${method}`);
      const n = calls.filter((c) => c.method === method).length;
      return typeof h === "function" ? h(req, n, extra) : h;
    },
    onLive(fn) {
      handler = fn;
    },
  };
  return {
    ctx,
    calls,
    count: (m) => calls.filter((c) => c.method === m).length,
    fire: (info) => handler && handler(info),
    hasLive: () => handler !== null,
    abort: () => ctl.abort(),
  };
}

export const all = (root, pred) => root.findAll(pred);
export const byTag = (root, tag) => root.findAll((n) => n.tagName === tag.toUpperCase());
export const byAttr = (root, name, value) => root.findAll((n) => n.getAttribute(name) === value);
export const text = (el) => el.textContent;
