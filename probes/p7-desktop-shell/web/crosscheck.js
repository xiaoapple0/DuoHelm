// 跨源检查的纯逻辑（与 DOM、fetch 解耦，便于离线测试）。
//
// 内核可能还没拉起就绪：/probe/info 的 kernelAddr 为空时拼出来的 URL（http:///…）在发出请求之前就会抛 TypeError，
// 与“浏览器因跨源策略拒绝”无法区分，会让 7.2-3 在从未向内核发过任何请求的情况下假通过。所以必须先拿到合法的回环地址，
// 拿不到就明确判“没有测成”（fail-closed）。

const LOOPBACK_ADDR = /^127\.0\.0\.1:([0-9]{1,5})$/;

export function isLoopbackAddr(addr) {
  const m = typeof addr === "string" ? LOOPBACK_ADDR.exec(addr) : null;
  if (!m) return false;
  const port = Number(m[1]);
  return port >= 1 && port <= 65535;
}

// 轮询 fetchInfo() 直到 kernelAddr 是合法的回环地址；超过 maxTries 次返回 null。
export async function waitKernelInfo(fetchInfo, sleep, maxTries = 120, delayMs = 500) {
  for (let i = 0; i < maxTries; i++) {
    try {
      const info = await fetchInfo();
      if (info && isLoopbackAddr(info.kernelAddr)) return info;
    } catch {
      // 外壳暂时不可达也按“还没就绪”处理，继续等
    }
    if (i < maxTries - 1) await sleep(delayMs);
  }
  return null;
}

// 汇总上报：kernelAddr 必须是被测的真实地址；results 里除“简单请求”外的每一项都必须被拒，且没有任何一项读到响应。
export function summarize(kernelAddr, results) {
  const strict = results.filter((r) => r.name !== "simple-no-cors");
  const blocked = isLoopbackAddr(kernelAddr) && strict.length >= 2 && strict.every((r) => r.rejected) && results.every((r) => !r.readable);
  return { blocked, kernelAddr: kernelAddr || "", results };
}
