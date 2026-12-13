// 任务页（只读）：调度任务列表，点击任务展开最近运行记录（ListTaskRuns，最新在前）。
//
// 纯函数（mapTask / mapTasks / mapRun / mapRuns）负责线格式 → 展示数据，render 负责 DOM 与实时刷新。
// 本页没有任何写操作：不提供触发、启停或删除任务的入口。

import { createRefresher, errText, formatDurationNs, h, int64, itemObject, listField, str } from "./common.js";
import { formatTimeNs } from "../lib/ui.js";

/** 单次最多取多少条运行记录（服务端有效范围 1–500，默认 50）。 */
export const RUN_LIMIT = 50;

/** 运行状态 → 中文标签；服务端新增的状态原样展示。 */
const RUN_STATUS = {
  running: "运行中",
  succeeded: "成功",
  failed: "失败",
  skipped: "已跳过",
  missed: "已错过",
};

export function runStatusLabel(status) {
  const s = str(status);
  if (!s) return "未知";
  return Object.hasOwn(RUN_STATUS, s) ? RUN_STATUS[s] : s;
}

/** TaskInfo → 展示数据。enabled 缺省为 false（proto3 零值被省略）；没有 next_run_ns 表示没有可预期的下一次触发。 */
export function mapTask(info) {
  const t = itemObject(info, "任务列表");
  const enabled = t.enabled === true;
  const next = int64(t.nextRunNs);
  let nextRun;
  if (next !== null && next > 0n) nextRun = formatTimeNs(t.nextRunNs);
  else nextRun = enabled ? "—" : "未启用";
  return {
    id: str(t.id),
    handler: str(t.handler) || "—",
    enabled,
    triggerSummary: str(t.triggerSummary) || "—",
    nextRun,
  };
}

export function mapTasks(res) {
  return listField(res, "tasks", "任务列表").map(mapTask);
}

/** TaskRun → 展示数据。仍在运行时没有结束时刻；skipped / missed 没有开始时刻。 */
export function mapRun(run) {
  const r = itemObject(run, "运行记录");
  const status = str(r.status);
  return {
    runId: str(r.runId),
    status,
    statusLabel: runStatusLabel(status),
    scheduledFor: formatTimeNs(r.scheduledForNs),
    startedAt: formatTimeNs(r.startedAtNs),
    finishedAt: status === "running" && !r.finishedAtNs ? "进行中" : formatTimeNs(r.finishedAtNs),
    duration: formatDurationNs(r.startedAtNs, r.finishedAtNs),
    reason: str(r.reason),
    scheduledSort: int64(r.scheduledForNs),
  };
}

/** ListTaskRunsResponse → 展示数据数组，按计划时刻倒序（最新在前；服务端已排序，这里兜底；计划时刻非法的排最后）。 */
export function mapRuns(res) {
  const rows = listField(res, "runs", "运行记录").map(mapRun);
  return rows
    .map((row, i) => ({ row, i }))
    .sort((a, b) => {
      const x = a.row.scheduledSort;
      const y = b.row.scheduledSort;
      if (x === null && y === null) return a.i - b.i;
      if (x === null) return 1;
      if (y === null) return -1;
      if (x === y) return a.i - b.i;
      return x > y ? -1 : 1;
    })
    .map((e) => e.row);
}

// ---------- 渲染 ----------

function cell(doc, tag, text, cls) {
  return h(doc, tag, cls, text);
}

function buildRuns(doc, entry) {
  const box = h(doc, "div", "runs");
  if (entry.status === "loading") {
    box.append(h(doc, "p", "muted", "正在加载运行记录…"));
    return box;
  }
  if (entry.status === "error") {
    const p = h(doc, "p", "card-error", `加载运行记录失败：${entry.error}`);
    p.setAttribute("role", "alert");
    box.append(p);
    return box;
  }
  if (entry.stale) {
    const warn = h(doc, "p", "page-banner", `刷新失败：${entry.stale}（以下为上次成功加载的记录）`);
    warn.setAttribute("role", "alert");
    box.append(warn);
  }
  if (entry.runs.length === 0) {
    box.append(h(doc, "p", "empty muted", "还没有运行记录。"));
    return box;
  }
  const table = h(doc, "table", "data-table");
  const head = h(doc, "tr");
  for (const t of ["状态", "计划时刻", "开始", "结束", "耗时", "原因"]) head.append(cell(doc, "th", t));
  const thead = h(doc, "thead");
  thead.append(head);
  const tbody = h(doc, "tbody");
  for (const r of entry.runs) {
    const tr = h(doc, "tr", "run-row");
    tr.setAttribute("data-status", r.status);
    const st = h(doc, "td");
    const badge = h(doc, "span", "badge", r.statusLabel);
    badge.setAttribute("data-run-status", r.status || "unknown");
    st.append(badge);
    tr.append(st, cell(doc, "td", r.scheduledFor), cell(doc, "td", r.startedAt), cell(doc, "td", r.finishedAt), cell(doc, "td", r.duration), cell(doc, "td", r.reason || "—", "cell-wrap"));
    tbody.append(tr);
  }
  table.append(thead, tbody);
  const wrap = h(doc, "div", "table-scroll");
  wrap.append(table);
  box.append(wrap);
  return box;
}

export async function render(container, ctx) {
  const doc = container.ownerDocument;
  let tasks = [];
  const expanded = new Set(); // 展开的任务 id
  /** @type {Map<string, {status: "loading" | "ok" | "error", runs: any[], error: string, stale: string}>} */
  const runs = new Map();
  const runSeq = new Map(); // 任务 id → 最近一次发起的加载序号：较早发起、较晚返回的响应不得覆盖较新的

  const title = h(doc, "h1", "page-title", "任务");
  const toolbar = h(doc, "div", "page-toolbar");
  const summary = h(doc, "span", "muted page-summary", "");
  const reload = h(doc, "button", "btn", "刷新");
  reload.type = "button";
  reload.setAttribute("data-action", "reload");
  toolbar.append(summary, reload);
  const banner = h(doc, "div", "page-banner", "");
  banner.setAttribute("role", "alert");
  banner.setAttribute("hidden", "");
  const list = h(doc, "div", "task-list");
  container.append(title, toolbar, banner, list);

  const dead = () => Boolean(ctx.signal && ctx.signal.aborted);

  function draw() {
    if (dead()) return;
    list.replaceChildren();
    summary.textContent = `共 ${tasks.length} 个任务`;
    if (tasks.length === 0) {
      list.append(h(doc, "p", "empty muted", "调度器里没有注册任何任务。"));
      return;
    }
    for (const t of tasks) {
      const open = expanded.has(t.id);
      const item = h(doc, "section", "task-item");
      item.setAttribute("data-task", t.id);
      const header = h(doc, "button", "task-head");
      header.type = "button";
      header.setAttribute("data-action", "toggle");
      header.setAttribute("data-task", t.id);
      header.setAttribute("aria-expanded", open ? "true" : "false");
      header.append(
        h(doc, "span", "task-id mono", t.id || "（无 ID）"),
        h(doc, "span", "tag", t.enabled ? "已启用" : "未启用"),
        h(doc, "span", "task-meta", `处理器 ${t.handler}`),
        h(doc, "span", "task-meta", `触发 ${t.triggerSummary}`),
        h(doc, "span", "task-meta", `下次 ${t.nextRun}`),
      );
      header.addEventListener("click", () => toggle(t.id));
      item.append(header);
      if (open) item.append(buildRuns(doc, runs.get(t.id) ?? { status: "loading", runs: [], error: "", stale: "" }));
      list.append(item);
    }
  }

  async function loadRuns(id) {
    const seq = (runSeq.get(id) ?? 0) + 1;
    runSeq.set(id, seq);
    const prev = runs.get(id);
    if (!prev || prev.status !== "ok") runs.set(id, { status: "loading", runs: [], error: "", stale: "" });
    draw();
    try {
      const res = await ctx.call("ListTaskRuns", { taskId: id, limit: RUN_LIMIT }, { signal: ctx.signal });
      if (dead() || runSeq.get(id) !== seq) return;
      runs.set(id, { status: "ok", runs: mapRuns(res), error: "", stale: "" });
    } catch (e) {
      if (dead() || runSeq.get(id) !== seq) return;
      if (prev && prev.status === "ok") runs.set(id, { ...prev, stale: errText(e) });
      else runs.set(id, { status: "error", runs: [], error: errText(e), stale: "" });
    }
    draw();
  }

  function toggle(id) {
    if (expanded.has(id)) {
      expanded.delete(id);
      draw();
      return;
    }
    expanded.add(id);
    return loadRuns(id);
  }

  const refresher = createRefresher({
    signal: ctx.signal,
    fetchData: async () => mapTasks(await ctx.call("ListTasks", {}, { signal: ctx.signal })),
    apply(next) {
      tasks = next;
      // 任务已不存在：收起并丢弃它的缓存，避免残留旧记录
      const ids = new Set(next.map((t) => t.id));
      for (const id of [...expanded]) if (!ids.has(id)) expanded.delete(id);
      for (const id of [...runs.keys()]) {
        if (ids.has(id)) continue;
        runs.delete(id);
        runSeq.delete(id);
      }
      draw();
    },
    onRefreshOk() {
      banner.setAttribute("hidden", "");
      banner.textContent = "";
    },
    onRefreshError(e) {
      banner.textContent = `刷新失败：${errText(e)}（以下为上次成功加载的数据）`;
      banner.removeAttribute("hidden");
    },
  });

  reload.addEventListener("click", async () => {
    await refresher.request();
    await Promise.all([...expanded].map(loadRuns));
  });

  // 实时刷新：任务运行事件刷新列表（下次触发时刻会变）与对应任务已展开的运行记录；
  // 全量重同步时刷新列表与全部已展开任务的记录。
  ctx.onLive?.((ev) => {
    if (ev.kind === "taskRun") {
      refresher.request();
      const id = str(ev.event && ev.event.taskRun && ev.event.taskRun.taskId);
      if (id && expanded.has(id)) loadRuns(id);
    } else if (ev.kind === "resync") {
      refresher.request();
      for (const id of expanded) loadRuns(id);
    }
  });

  await refresher.initial();
}

export default { id: "tasks", title: "任务", render };
