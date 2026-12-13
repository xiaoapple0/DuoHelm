// 审计页：最新在前的审计日志分页、脱敏 JSON 详情展开，以及“校验哈希链”（VerifyAudit）。
//
// 分页：ListAudit 的降序模式只返回“链尾最新 N 条”，没有“往前翻”的游标。审计链的 seq 从 1 起严格 +1
// （链校验保证），所以第 1 页用降序取最新 N 条并记下最大 seq（锚点 top），第 p 页（p > 1）改用升序的
// (after_seq, limit) 取窗口 (top - p*N, top - (p-1)*N]，再反转成最新在前。锚点只在重新加载第 1 页时更新，
// 翻到旧页期间新写入的记录不会让页码错位。取回的序号若不连续、条数与窗口不符，页面会明确警告（不静默展示）。
//
// 纯函数（prettyJson、mapRecord、mapRecords、planPage、mapVerify）负责数据映射，render 负责 DOM 与刷新。

import { createRefresher, errText, h, int64, itemObject, listField, str } from "./common.js";
import { formatTimeNs } from "../lib/ui.js";

export const PAGE_SIZE = 50;
const HASH_SHORT = 12;

// ---------- 数据映射 ----------

/**
 * 缩进展示 payload_json，只调整空白，不改变任何 token（数字、转义原样保留；不经 JSON.parse 再 stringify，
 * 否则超过 2^53 的整数会被悄悄改写）。不是合法 JSON 时原样返回并标记 json=false。
 * @returns {{text: string, json: boolean}}
 */
export function prettyJson(raw) {
  const src = str(raw);
  if (src.trim() === "") return { text: "", json: false };
  try {
    JSON.parse(src);
  } catch {
    return { text: src, json: false };
  }
  let out = "";
  let depth = 0;
  const pad = () => "  ".repeat(depth);
  for (let i = 0; i < src.length; i++) {
    const c = src[i];
    if (c === '"') {
      let j = i + 1;
      while (j < src.length && src[j] !== '"') j += src[j] === "\\" ? 2 : 1;
      out += src.slice(i, j + 1);
      i = j;
    } else if (c === "{" || c === "[") {
      let k = i + 1;
      while (k < src.length && /\s/.test(src[k])) k++;
      if (src[k] === (c === "{" ? "}" : "]")) {
        out += c + src[k]; // 空对象 / 空数组保持一行
        i = k;
      } else {
        depth++;
        out += `${c}\n${pad()}`;
      }
    } else if (c === "}" || c === "]") {
      depth--;
      out += `\n${pad()}${c}`;
    } else if (c === ",") {
      out += `,\n${pad()}`;
    } else if (c === ":") {
      out += ": ";
    } else if (!/\s/.test(c)) {
      out += c;
    }
  }
  return { text: out, json: true };
}

/** AuditRecord → 展示数据。seq 缺失或非法直接抛错：没有序号的记录无法定位，也会破坏分页。 */
export function mapRecord(rec) {
  const r = itemObject(rec, "审计记录");
  const seq = int64(r.seq);
  if (seq === null || seq <= 0n) throw new Error("审计记录的序号非法");
  const payload = prettyJson(r.payloadJson);
  const hashHex = str(r.hashHex);
  return {
    seq: seq.toString(),
    seqBig: seq,
    time: formatTimeNs(r.tsNs),
    actor: str(r.actor) || "—",
    action: str(r.action) || "—",
    payload: payload.text || "（无负载）",
    payloadEmpty: payload.text === "",
    payloadIsJson: payload.json,
    hashHex,
    hashShort: hashHex ? hashHex.slice(0, HASH_SHORT) : "—",
  };
}

/** ListAuditResponse → 按 seq 倒序（最新在前）的展示数据，并报告序号是否连续。 */
export function mapRecords(res) {
  const rows = listField(res, "records", "审计日志").map(mapRecord);
  rows.sort((a, b) => (a.seqBig === b.seqBig ? 0 : a.seqBig > b.seqBig ? -1 : 1));
  let continuous = true;
  for (let i = 1; i < rows.length; i++) if (rows[i - 1].seqBig - rows[i].seqBig !== 1n) continuous = false;
  return { rows, continuous };
}

/**
 * 第 page 页（从 1 起）的请求与期望窗口。page 1 取最新 N 条；page > 1 需要锚点 top（第 1 页的最大 seq）。
 * 窗口超出链头（hi <= 0）返回 null。
 * @returns {{req: object, hi: bigint | null, lo: bigint | null} | null}
 */
export function planPage(page, top, size = PAGE_SIZE) {
  if (!Number.isInteger(page) || page < 1) return null;
  if (page === 1) return { req: { descending: true, limit: size }, hi: null, lo: null };
  if (typeof top !== "bigint") return null;
  const n = BigInt(size);
  const hi = top - BigInt(page - 1) * n;
  if (hi <= 0n) return null;
  const lo = hi - n > 0n ? hi - n : 0n;
  return { req: { afterSeq: lo.toString(), limit: Number(hi - lo), descending: false }, hi, lo };
}

/** VerifyAuditResponse → 展示数据。valid 只有明确为 true 才算通过（零值被省略，缺失即未通过）。 */
export function mapVerify(res) {
  if (!res || typeof res !== "object" || Array.isArray(res)) throw new Error("链校验响应格式错误");
  const valid = res.valid === true;
  const recordCount = int64(res.recordCount) ?? 0n;
  const tailSeq = int64(res.tailSeq);
  const failedSeq = int64(res.failedSeq);
  const tailHash = str(res.tailHashHex);
  if (valid && recordCount > 0n && !tailHash) throw new Error("链校验响应缺少链尾哈希");
  return {
    valid,
    recordCount: recordCount.toString(),
    tailSeq: tailSeq === null ? "" : tailSeq.toString(),
    tailSeqBig: tailSeq,
    tailHash,
    failedSeq: failedSeq === null ? "" : failedSeq.toString(),
    reason: str(res.reason),
  };
}

// ---------- 渲染 ----------

function btn(doc, text, action, cls = "btn") {
  const b = h(doc, "button", cls, text);
  b.type = "button";
  b.setAttribute("data-action", action);
  return b;
}

function buildVerify(doc, v) {
  const box = h(doc, "div", "verify-result");
  box.setAttribute("role", "status");
  if (v.pending) {
    box.setAttribute("data-valid", "pending");
    box.append(h(doc, "p", "muted", "正在校验哈希链…"));
    return box;
  }
  if (v.error) {
    box.setAttribute("data-valid", "error");
    box.append(h(doc, "p", "verify-title", "校验未能完成"), h(doc, "p", "card-error", v.error));
    return box;
  }
  const m = v.result;
  box.setAttribute("data-valid", m.valid ? "true" : "false");
  box.append(h(doc, "p", "verify-title", m.valid ? "✔ 哈希链完整（valid = true）" : "✘ 哈希链校验未通过（valid = false）"));
  const dl = h(doc, "dl", "card-info");
  const row = (label, value, mono) => {
    const wrap = h(doc, "div", "card-row");
    wrap.append(h(doc, "dt", "card-label", label), h(doc, "dd", mono ? "card-value mono" : "card-value", value));
    dl.append(wrap);
  };
  if (m.valid) {
    row("记录数", m.recordCount);
    if (m.tailSeq) row("链尾序号", m.tailSeq);
    if (m.tailHash) row("链尾哈希", m.tailHash, true);
  } else {
    row("首个出错序号", m.failedSeq || "—");
    row("原因", m.reason || "内核未给出原因");
  }
  row("校验时刻", v.at);
  box.append(dl);
  if (v.newerRecords) box.append(h(doc, "p", "muted", "此后又有新记录写入，需要重新校验才能覆盖它们。"));
  return box;
}

export async function render(container, ctx) {
  const doc = container.ownerDocument;
  const dead = () => Boolean(ctx.signal && ctx.signal.aborted);
  const nowNs = () => String(BigInt(Math.floor(ctx.now ? ctx.now() : Date.now())) * 1_000_000n);

  const state = { page: 1, top: null, rows: [], hasOlder: false, warn: "" };
  let wantedPage = 1; // 用户最近一次想看的页；在途请求完成时不得覆写它（否则会吞掉途中点击的翻页）
  let inFlightPage = 1; // 当前（或最近一次）在途请求对应的页
  const expanded = new Set(); // 展开详情的 seq
  /** @type {{pending?: boolean, error?: string, result?: ReturnType<typeof mapVerify>, at?: string} | null} */
  let verify = null;

  const title = h(doc, "h1", "page-title", "审计");
  const toolbar = h(doc, "div", "page-toolbar");
  const pager = h(doc, "span", "pager");
  const newer = btn(doc, "较新", "newer");
  const pageLabel = h(doc, "span", "muted page-summary", "");
  const older = btn(doc, "较旧", "older");
  const latest = btn(doc, "回到最新", "latest");
  pager.append(latest, newer, pageLabel, older);
  const reload = btn(doc, "刷新", "reload");
  const verifyBtn = btn(doc, "校验哈希链", "verify", "btn btn-primary");
  toolbar.append(pager, reload, verifyBtn);
  const banner = h(doc, "div", "page-banner", "");
  banner.setAttribute("role", "alert");
  banner.setAttribute("hidden", "");
  const verifyBox = h(doc, "div", "verify-slot");
  const body = h(doc, "div", "audit-body");
  container.append(title, toolbar, banner, verifyBox, body);

  function setDisabled(el, on) {
    if (on) el.setAttribute("disabled", "");
    else el.removeAttribute("disabled");
  }

  function drawVerify() {
    setDisabled(verifyBtn, Boolean(verify && verify.pending));
    verifyBox.replaceChildren();
    if (!verify) return;
    const v = { ...verify };
    // 空链校验通过时 tail_seq 被省略，此时链尾视为 0（任何新记录都比它新）。
    const tail = v.result ? (v.result.tailSeqBig ?? (v.result.valid && v.result.recordCount === "0" ? 0n : null)) : null;
    if (tail !== null && state.page === 1 && state.rows.length > 0) {
      v.newerRecords = state.rows[0].seqBig > tail;
    }
    verifyBox.append(buildVerify(doc, v));
  }

  function draw() {
    if (dead()) return;
    pageLabel.textContent = `第 ${state.page} 页 · 每页 ${PAGE_SIZE} 条`;
    setDisabled(newer, state.page <= 1);
    setDisabled(latest, state.page <= 1);
    setDisabled(older, !state.hasOlder);
    drawVerify();

    body.replaceChildren();
    if (state.warn) {
      const w = h(doc, "p", "page-banner", state.warn);
      w.setAttribute("role", "alert");
      body.append(w);
    }
    if (state.rows.length === 0) {
      body.append(h(doc, "p", "empty muted", state.page === 1 ? "审计日志里还没有记录。" : "这一页没有记录。"));
      return;
    }
    const table = h(doc, "table", "data-table");
    const headRow = h(doc, "tr");
    for (const t of ["序号", "时间", "操作者", "动作", "哈希", ""]) headRow.append(h(doc, "th", "", t));
    const thead = h(doc, "thead");
    thead.append(headRow);
    const tbody = h(doc, "tbody");
    for (const r of state.rows) {
      const open = expanded.has(r.seq);
      const tr = h(doc, "tr", "audit-row");
      tr.setAttribute("data-seq", r.seq);
      const hash = h(doc, "td", "mono", r.hashShort);
      if (r.hashHex) hash.setAttribute("title", r.hashHex);
      const toggle = btn(doc, open ? "收起" : "详情", "toggle");
      toggle.setAttribute("data-seq", r.seq);
      toggle.setAttribute("aria-expanded", open ? "true" : "false");
      toggle.addEventListener("click", () => {
        if (expanded.has(r.seq)) expanded.delete(r.seq);
        else expanded.add(r.seq);
        draw();
      });
      const act = h(doc, "td");
      act.append(toggle);
      tr.append(h(doc, "td", "mono", r.seq), h(doc, "td", "", r.time), h(doc, "td", "", r.actor), h(doc, "td", "", r.action), hash, act);
      tbody.append(tr);
      if (open) {
        const detail = h(doc, "tr", "audit-detail");
        detail.setAttribute("data-seq", r.seq);
        const td = h(doc, "td");
        td.setAttribute("colspan", "6");
        const pre = h(doc, "pre", "payload", r.payload);
        if (!r.payloadIsJson && !r.payloadEmpty) td.append(h(doc, "p", "muted", "负载不是合法 JSON，按原文展示："));
        td.append(pre);
        if (r.hashHex) td.append(h(doc, "p", "muted mono", `哈希 ${r.hashHex}`));
        detail.append(td);
        tbody.append(detail);
      }
    }
    table.append(thead, tbody);
    const wrap = h(doc, "div", "table-scroll");
    wrap.append(table);
    body.append(wrap);
  }

  async function fetchPage() {
    const page = wantedPage;
    inFlightPage = page;
    const plan = planPage(page, state.top);
    if (!plan) throw new Error("无法确定要加载的页（缺少第 1 页的锚点）");
    const res = await ctx.call("ListAudit", plan.req, { signal: ctx.signal });
    const { rows, continuous } = mapRecords(res);
    const warnings = [];
    if (!continuous) warnings.push("本页审计记录的序号不连续");
    let hasOlder;
    let top = state.top;
    if (page === 1) {
      top = rows.length > 0 ? rows[0].seqBig : null;
      hasOlder = top !== null && planPage(2, top) !== null; // 与“较旧”实际要请求的窗口同一口径
      if (rows.length > PAGE_SIZE) warnings.push("内核返回的记录多于请求的条数");
    } else {
      hasOlder = plan.lo > 0n;
      const expected = Number(plan.hi - plan.lo);
      if (rows.length !== expected) warnings.push(`本页应有 ${expected} 条记录，实际收到 ${rows.length} 条`);
    }
    return {
      page,
      top,
      rows,
      hasOlder,
      warn: warnings.length > 0 ? `${warnings.join("；")}。审计链可能不完整，请点击“校验哈希链”确认。` : "",
    };
  }

  const refresher = createRefresher({
    signal: ctx.signal,
    fetchData: fetchPage,
    apply(data) {
      Object.assign(state, data); // 不动 wantedPage：途中若有新的翻页意图，留给刷新器的补刷去加载
      draw();
    },
    onRefreshOk() {
      banner.setAttribute("hidden", "");
      banner.textContent = "";
    },
    onRefreshError(e) {
      // 翻页失败：停留在原来的页；但途中用户又指定了别的页时保留新意图（补刷会去加载它）
      if (wantedPage === inFlightPage) wantedPage = state.page;
      banner.textContent = `加载失败：${errText(e)}（以下为上次成功加载的数据）`;
      banner.removeAttribute("hidden");
    },
  });

  function go(page) {
    wantedPage = page;
    return refresher.request();
  }

  newer.addEventListener("click", () => go(state.page - 1));
  older.addEventListener("click", () => go(state.page + 1));
  latest.addEventListener("click", () => go(1));
  reload.addEventListener("click", () => go(state.page));

  verifyBtn.addEventListener("click", async () => {
    if (verify && verify.pending) return;
    verify = { pending: true };
    drawVerify();
    try {
      const res = await ctx.call("VerifyAudit", {}, { signal: ctx.signal });
      if (dead()) return;
      verify = { result: mapVerify(res), at: formatTimeNs(nowNs()) };
    } catch (e) {
      if (dead()) return;
      verify = { error: errText(e) };
    }
    drawVerify();
  });

  // 实时刷新：插件与急停操作都会写审计，收到这些事件、或全量重同步时刷新第 1 页；
  // 用户正在翻看旧页时不动它（不打断阅读，页码也不会因新记录错位），点“回到最新”再刷新。
  ctx.onLive?.((ev) => {
    if (ev.kind !== "pluginStateChanged" && ev.kind !== "haltChanged" && ev.kind !== "resync") return;
    if (state.page === 1 && wantedPage === 1) refresher.request();
  });

  await refresher.initial();
}

export default { id: "audit", title: "审计", render };
