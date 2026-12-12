// WatchEvents 的订阅与重连状态机（与 DOM、fetch 解耦，依赖都由调用方注入，便于离线测试）。
//
// 重连：断线后按指数退避（1 秒起、上限 30 秒）重连；收到首条事件后退避归零。每次重连先 GetStatus 取当前 epoch：
//   - epoch 未变：带 {epoch, afterSeq: 最近收到的 seq} 续推，序号必须连续，不连续计为“缺口”；
//   - epoch 变了（内核实例换过）：不带 afterSeq 重新订阅，计为“新实例”而非缺口，seq 重新开始是预期行为。
// 延迟统计只算实时事件（replay=false）：续推补发的积压事件时间戳本来就是旧的，计入会让每次中断都显得“缓冲”。

const MAX_LATENCY_SAMPLES = 200000;
const MAX_OUTAGES = 200;

export function percentile(sorted, p) {
  if (sorted.length === 0) return null;
  const rank = Math.ceil((p / 100) * sorted.length) - 1;
  return sorted[Math.min(sorted.length - 1, Math.max(0, rank))];
}

export class Watcher {
  constructor({ getStatus, openStream, now = () => Date.now(), sleep, minBackoff = 1000, maxBackoff = 30000, onChange = () => {} }) {
    this.getStatus = getStatus;
    this.openStream = openStream;
    this.now = now;
    this.sleep = sleep;
    this.minBackoff = minBackoff;
    this.maxBackoff = maxBackoff;
    this.onChange = onChange;
    this.state = "idle";
    this.epoch = null;
    this.lastSeq = null;
    this.reconnects = 0;
    this.gaps = 0;
    this.missing = 0;
    this.newInstances = 0;
    this.events = 0;
    this.replayed = 0;
    this.orderViolations = 0;
    this.backoffs = []; // 每次重连前实际等待的时长（探针据此核对指数退避）
    this.outages = []; // {kind: "same"|"new", ms}：从最后一条事件到重连后第一条事件的时间
    this.latencies = [];
    this.lastError = "";
    this.lastRecv = null;
    this.prevLive = null; // 上一条实时事件 {seq, recv}
    this.epochChanged = false;
    this.outageOpen = false; // 上一次断线之后还没有收到事件
  }

  // 记录一次观察到的 epoch；与已知的不同就计为新实例并丢掉旧实例的序号进度。
  observeEpoch(e) {
    if (this.epoch !== null && e !== this.epoch) {
      this.newInstances++;
      this.lastSeq = null;
      this.prevLive = null;
      this.epochChanged = true;
    }
    this.epoch = e;
  }

  onEvent(ev) {
    const recv = this.now();
    this.observeEpoch(ev.epoch);
    if (this.lastSeq !== null && ev.seq !== this.lastSeq + 1) {
      this.gaps++;
      if (ev.seq > this.lastSeq + 1) this.missing += ev.seq - this.lastSeq - 1;
    }
    if (this.lastRecv !== null && this.outageOpen) {
      this.outages.push({ kind: this.epochChanged ? "new" : "same", ms: recv - this.lastRecv });
      if (this.outages.length > MAX_OUTAGES) this.outages.shift();
    }
    this.outageOpen = false;
    this.epochChanged = false;
    this.lastSeq = ev.seq;
    this.lastRecv = recv;
    this.events++;
    if (ev.replay) {
      this.replayed++;
      this.prevLive = null;
    } else {
      const ts = Number(BigInt(ev.tsNs)) / 1e6; // tsNs 是十进制字符串（protobuf JSON 的 int64），毫秒精度足够
      this.latencies.push(recv - ts);
      if (this.latencies.length > MAX_LATENCY_SAMPLES) this.latencies.splice(0, this.latencies.length / 2);
      // 第 n 条必须在第 n+1 条发出之前到达：否则就是被攒着、到下一条产生时才一起放出来。
      if (this.prevLive && this.prevLive.seq === ev.seq - 1 && this.prevLive.recv >= ts) this.orderViolations++;
      this.prevLive = { seq: ev.seq, recv };
    }
    this.onChange(this);
  }

  async run(signal) {
    let backoff = this.minBackoff;
    while (!signal.aborted) {
      let gotEvent = false;
      try {
        this.state = "connecting";
        this.onChange(this);
        const st = await this.getStatus(signal);
        this.observeEpoch(st.epoch);
        const req = this.lastSeq === null ? {} : { epoch: this.epoch, afterSeq: this.lastSeq };
        for await (const ev of this.openStream(req, signal)) {
          this.state = "streaming";
          if (!gotEvent) {
            gotEvent = true;
            backoff = this.minBackoff; // 连上并收到事件：退避归零，否则长跑里几次中断之后会一直卡在 30 秒
          }
          this.onEvent(ev);
        }
        this.lastError = "流正常结束（结束帧），按断线处理";
      } catch (e) {
        if (signal.aborted) break;
        this.lastError = e && e.message ? e.message : String(e);
      }
      if (signal.aborted) break;
      if (this.lastRecv !== null) this.outageOpen = true;
      this.state = "retrying";
      this.reconnects++;
      this.backoffs.push(backoff);
      if (this.backoffs.length > MAX_OUTAGES) this.backoffs.shift();
      this.onChange(this);
      await this.sleep(backoff, signal);
      backoff = Math.min(this.maxBackoff, backoff * 2);
    }
    this.state = "stopped";
    this.onChange(this);
  }

  snapshot() {
    const sorted = [...this.latencies].sort((a, b) => a - b);
    const newOutages = this.outages.filter((o) => o.kind === "new").map((o) => o.ms);
    return {
      state: this.state,
      epoch: this.epoch,
      lastSeq: this.lastSeq,
      reconnects: this.reconnects,
      gaps: this.gaps,
      missing: this.missing,
      newInstances: this.newInstances,
      events: this.events,
      replayed: this.replayed,
      liveEvents: sorted.length,
      orderViolations: this.orderViolations,
      latencyP50Ms: percentile(sorted, 50),
      latencyP95Ms: percentile(sorted, 95),
      latencyMaxMs: sorted.length ? sorted[sorted.length - 1] : null,
      outages: this.outages.slice(-20),
      sameOutages: this.outages.filter((o) => o.kind === "same").length,
      newOutages: newOutages.length,
      maxNewOutageMs: newOutages.length ? Math.max(...newOutages) : null,
      backoffs: this.backoffs.slice(-12),
      lastError: this.lastError,
      sinceLastEventMs: this.lastRecv === null ? null : this.now() - this.lastRecv,
    };
  }
}
