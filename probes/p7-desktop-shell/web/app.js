// 零构建原生 ES 模块：页面只请求同源的 /api/...（外壳在 Go 侧注入 Token 并反向代理到内核）。
import { serverStream, unary } from "./connect.js";
import { Watcher } from "./watch.js";

const $ = (id) => document.getElementById(id);
const sleep = (ms, signal) =>
  new Promise((resolve) => {
    const t = setTimeout(resolve, ms);
    signal.addEventListener("abort", () => { clearTimeout(t); resolve(); }, { once: true });
  });

// 页面 JS 能读到的全部字符串，上报给外壳：由外壳（持有 Token 的一侧）判断里面有没有 Token。
// 覆盖：DOM、Cookie（HttpOnly 的读不到，所以看不到会话 Cookie）、两种存储、资源加载记录、响应头与响应体。
let lastResponse = "";
function dump() {
  const parts = [document.documentElement.outerHTML, document.cookie, JSON.stringify({ ...localStorage }), JSON.stringify({ ...sessionStorage }), lastResponse];
  for (const e of performance.getEntriesByType("resource")) parts.push(e.name, JSON.stringify(e.serverTiming || []));
  return parts.join("\n");
}

// 首屏就绪：首次 GetStatus 的结果已显示在页面上、且浏览器完成了一次绘制，才通知外壳（7.4 冷启动的终点）。每次页面加载只通知一次。
let readySent = false;
function markReady(st) {
  if (readySent) return;
  readySent = true;
  requestAnimationFrame(() => requestAnimationFrame(() => {
    fetch("/probe/ready", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ perfMs: performance.now(), epoch: st.epoch }) }).catch(() => {});
  }));
}

async function getStatus(signal) {
  const st = await unary("GetStatus", {}, {
    signal,
    onResponse: (res) => { lastResponse = [...res.headers].map(([k, v]) => `${k}: ${v}`).join("\n"); },
  });
  lastResponse += "\n" + JSON.stringify(st);
  $("kernelStatus").textContent = `版本 ${st.version}，epoch ${st.epoch}，已运行 ${st.uptimeMs} ms`;
  markReady(st);
  return st;
}

function render(w) {
  const s = w.snapshot();
  $("state").textContent = s.state;
  $("epoch").textContent = s.epoch ?? "—";
  $("seq").textContent = s.lastSeq ?? "—";
  $("reconnects").textContent = s.reconnects;
  $("gaps").textContent = `${s.gaps}（缺失 ${s.missing} 条）`;
  $("newInstances").textContent = s.newInstances;
  $("latency").textContent = s.latencyP95Ms === null ? "—" : `P95 ${s.latencyP95Ms.toFixed(0)} ms，最大 ${s.latencyMaxMs.toFixed(0)} ms（${s.liveEvents} 条实时事件）`;
}

async function report(kind, stats, reportMs) {
  if (!reportMs) return;
  try {
    await fetch("/probe/report", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ kind, stats, dump: dump() }) });
  } catch {
    // 上报失败不影响页面本身
  }
}

async function main() {
  $("origin").textContent = location.origin;
  $("script").textContent = "ES 模块已执行";
  const info = await (await fetch("/probe/info", { cache: "no-store" })).json();
  $("mode").textContent = info.mode;
  const ctrl = new AbortController();
  const w = new Watcher({
    getStatus,
    openStream: (req, signal) => serverStream("WatchEvents", req, { signal }),
    sleep,
    onChange: render,
  });
  if (info.reportMs > 0) setInterval(() => report("stats", { ...w.snapshot(), origin: location.origin, userAgent: navigator.userAgent }, info.reportMs), info.reportMs);
  window.__watcher = w; // 便于在 DevTools 里查看
  await w.run(ctrl.signal);
}

main().catch((e) => { $("script").textContent = `启动失败: ${e}`; });
