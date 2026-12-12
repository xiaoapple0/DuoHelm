// 跨源检查：页面里直接 fetch 内核的回环地址必须失败。
// 这个页面故意没有 CSP（index.html 的 CSP connect-src 'self' 会在网络层之前就拦下，那样测不到内核与浏览器同源策略这一层），
// 以内嵌 iframe 的形式随主页面加载，结果经 /probe/report 交给外壳。
import { summarize, waitKernelInfo } from "./crosscheck.js";

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const getInfo = async () => (await fetch("/probe/info", { cache: "no-store" })).json();

async function attempt(url, name, init) {
  try {
    const res = await fetch(url, init);
    // no-cors 的请求会成功发出但响应是不透明的（status 0，读不到内容）；其余能走到这里就说明跨源读取成功了。
    return { name, rejected: false, type: res.type, status: res.status, readable: res.type !== "opaque" };
  } catch (e) {
    return { name, rejected: true, error: String(e && e.name ? e.name : e) };
  }
}

// 内核可能还在拉起：等到拿到合法的回环地址再测；等不到就如实上报“没有测成”，不能当作“被拒”。
const info = await waitKernelInfo(getInfo, sleep);
let report;
let reportMs = 0;
if (info === null) {
  report = { blocked: false, kernelAddr: "", results: [], error: "等了 60 秒仍没有拿到内核的回环地址，跨源检查没有进行" };
  try { reportMs = (await getInfo()).reportMs; } catch { /* 外壳不可达：没法上报，检查程序会因收不到结果判失败 */ }
} else {
  reportMs = info.reportMs;
  const url = `http://${info.kernelAddr}/duohelm.kernel.v1.KernelService/GetStatus`;
  const results = [
    // 非简单请求（JSON + 自定义头）：需要预检，内核不开放 CORS 且拒绝带 Origin 的请求，预检失败 → fetch 抛 TypeError。
    await attempt(url, "json-post", { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" }),
    await attempt(url, "authorization-header", { method: "POST", headers: { "Content-Type": "application/json", Authorization: "Bearer 00" }, body: "{}" }),
    // 简单请求（text/plain、no-cors）：请求能发出，但页面读不到响应。
    await attempt(url, "simple-no-cors", { method: "POST", mode: "no-cors", headers: { "Content-Type": "text/plain" }, body: "{}" }),
  ];
  report = summarize(info.kernelAddr, results);
}
if (reportMs > 0) {
  await fetch("/probe/report", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ kind: "crossorigin", stats: report, dump: "" }) });
}
