// 跨源检查：页面里直接 fetch 内核的回环地址必须失败。
// 这个页面故意没有 CSP（index.html 的 CSP connect-src 'self' 会在网络层之前就拦下，那样测不到内核与浏览器同源策略这一层），
// 以内嵌 iframe 的形式随主页面加载，结果经 /probe/report 交给外壳。
const info = await (await fetch("/probe/info", { cache: "no-store" })).json();
const url = `http://${info.kernelAddr}/duohelm.kernel.v1.KernelService/GetStatus`;

async function attempt(name, init) {
  try {
    const res = await fetch(url, init);
    // no-cors 的请求会成功发出但响应是不透明的（status 0，读不到内容）；其余能走到这里就说明跨源读取成功了。
    return { name, rejected: false, type: res.type, status: res.status, readable: res.type !== "opaque" };
  } catch (e) {
    return { name, rejected: true, error: String(e && e.name ? e.name : e) };
  }
}

const results = [
  // 非简单请求（JSON + 自定义头）：需要预检，内核不开放 CORS 且拒绝带 Origin 的请求，预检失败 → fetch 抛 TypeError。
  await attempt("json-post", { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" }),
  await attempt("authorization-header", { method: "POST", headers: { "Content-Type": "application/json", Authorization: "Bearer 00" }, body: "{}" }),
  // 简单请求（text/plain、no-cors）：请求能发出，但页面读不到响应。
  await attempt("simple-no-cors", { method: "POST", mode: "no-cors", headers: { "Content-Type": "text/plain" }, body: "{}" }),
];
const blocked = results.filter((r) => r.name !== "simple-no-cors").every((r) => r.rejected) && results.every((r) => !r.readable);
if (info.reportMs > 0) {
  await fetch("/probe/report", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ kind: "crossorigin", stats: { blocked, results }, dump: "" }) });
}
