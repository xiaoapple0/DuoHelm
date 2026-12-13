// 三个主视图（插件 / 任务 / 审计）共用的小工具：建元素、错误文案、纳秒时间与时长、合并刷新器。
//
// 零依赖；所有文本一律经 textContent / 属性写入（不拼 HTML），与严格 CSP 兼容。

/** 创建元素：cls 与 text 都可省略。text 走 textContent，不会被当作 HTML。 */
export function h(doc, tag, cls, text) {
  const el = doc.createElement(tag);
  if (cls) el.className = cls;
  if (text !== undefined && text !== null) el.textContent = String(text);
  return el;
}

/** 展示用错误文案：ConnectError 的 message 就是后端给出的明确文案，原样展示。 */
export function errText(e) {
  const m = e && typeof e === "object" && "message" in e ? e.message : e;
  const text = String(m ?? "").trim();
  return text || "未知错误";
}

/** 响应必须是对象；缺失、数组、字符串等一律视为格式错误（读取失败不等于“空”）。 */
export function asObject(res, what) {
  if (!res || typeof res !== "object" || Array.isArray(res)) throw new Error(`${what}响应格式错误`);
  return res;
}

/** 响应里的列表字段：proto3 会省略空数组，所以缺失（undefined / null）才是空列表；存在但不是数组则是格式错误。 */
export function listField(res, key, what) {
  const v = asObject(res, what)[key];
  if (v === undefined || v === null) return [];
  if (!Array.isArray(v)) throw new Error(`${what}响应的 ${key} 不是列表`);
  return v;
}

/** 列表元素必须是对象。 */
export function itemObject(item, what) {
  if (!item || typeof item !== "object" || Array.isArray(item)) throw new Error(`${what}含非法条目`);
  return item;
}

/** 字符串字段：非字符串视为缺省。 */
export function str(v) {
  return typeof v === "string" ? v : "";
}

/** int64（十进制字符串或数字）→ bigint；缺失或非法返回 null（未知，不等于 0）。 */
export function int64(v) {
  if (typeof v === "string" && /^-?\d+$/.test(v)) return BigInt(v);
  if (typeof v === "number" && Number.isSafeInteger(v)) return BigInt(v);
  return null;
}

/** 无符号计数（如 consecutiveFailures）：非法值按 0。 */
export function count(v) {
  return Number.isFinite(v) && v >= 0 ? Math.floor(v) : 0;
}

/**
 * 两个纳秒时刻之间的时长，如 "850 ms"、"3.2 s"、"2 min 5 s"。任一端缺失、非法或结束早于开始返回 "—"。
 */
export function formatDurationNs(startNs, endNs) {
  const a = int64(startNs);
  const b = int64(endNs);
  if (a === null || b === null || a <= 0n || b < a) return "—";
  const ms = Number((b - a) / 1_000_000n);
  if (ms < 1000) return `${ms} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)} s`;
  const totalSec = Math.floor(ms / 1000);
  if (totalSec < 3600) return `${Math.floor(totalSec / 60)} min ${totalSec % 60} s`;
  return `${Math.floor(totalSec / 3600)} h ${Math.floor((totalSec % 3600) / 60)} min`;
}

/**
 * 合并刷新器：把“首次加载 + 事件触发的重复刷新”收敛成串行执行，并保证
 * - 刷新进行中又来请求只会在结束后再补一次（不并发、不丢）；
 * - 首次加载成功之前收到的请求只记账，首次加载结束后补一次（首次加载本身可能早于事件）；
 * - 视图被卸载（signal 已取消）后晚到的响应不再改写 DOM。
 *
 * fetchData() 取数（可抛错），apply(data) 渲染，onRefreshError(e) 展示刷新失败（保留旧内容）。
 * initial() 的失败会向上抛（交给 mountSafe 的“已停止工作 · 重试”）；refresh() 永不抛。
 *
 * @template T
 * @param {{fetchData: () => Promise<T>, apply: (data: T) => void, onRefreshError: (e: unknown) => void,
 *          onRefreshOk?: () => void, signal?: AbortSignal}} o
 */
export function createRefresher(o) {
  const { fetchData, apply, onRefreshError, onRefreshOk, signal } = o;
  let loaded = false;
  let running = false;
  let again = false;
  const dead = () => Boolean(signal && signal.aborted);

  async function loop() {
    running = true;
    try {
      do {
        again = false;
        try {
          const data = await fetchData();
          if (dead()) return;
          apply(data);
          onRefreshOk?.();
        } catch (e) {
          if (dead()) return;
          onRefreshError(e);
        }
      } while (again && !dead());
    } finally {
      running = false;
    }
  }

  return {
    /** 首次加载：失败抛错；成功后若期间有事件请求则补一次刷新。 */
    async initial() {
      const data = await fetchData();
      if (dead()) return;
      apply(data);
      loaded = true;
      if (again) {
        again = false;
        await loop();
      }
    },
    /** 请求一次刷新（事件、手动刷新、操作之后都走它）。 */
    request() {
      if (dead()) return Promise.resolve();
      if (!loaded || running) {
        again = true;
        return Promise.resolve();
      }
      return loop();
    },
    get loaded() {
      return loaded;
    },
  };
}
