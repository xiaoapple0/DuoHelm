// 最小 Connect JSON 客户端（零依赖、零构建）：一元调用 + 服务端流。
// 前端只请求同源的 /api/...，由外壳的 Go 侧反向代理到内核并注入 Token；这里不接触任何凭证。
const SERVICE = "duohelm.kernel.v1.KernelService";
const MAX_FRAME = 1 << 20;
const FLAG_DATA = 0x00;
const FLAG_END = 0x02;

export class ConnectError extends Error {
  constructor(code, message) {
    super(`${code}: ${message}`);
    this.name = "ConnectError";
    this.code = code;
  }
}

// 把一条消息封成 Connect 分帧：1 字节标志 + 4 字节大端长度 + JSON 负载。服务端流的请求消息也要分帧。
export function encodeEnvelope(obj, flag = FLAG_DATA) {
  const payload = new TextEncoder().encode(JSON.stringify(obj));
  const out = new Uint8Array(5 + payload.length);
  out[0] = flag;
  new DataView(out.buffer).setUint32(1, payload.length, false);
  out.set(payload, 5);
  return out;
}

// FrameParser 增量解析分帧：一帧可能被拆成多个网络块，一个网络块也可能含多帧。
// 压缩标志、未知标志、超长帧一律抛错（不猜测、不跳过）。
export class FrameParser {
  constructor() {
    this.buf = new Uint8Array(0);
  }

  // 还有未凑成整帧的残留字节（流在帧中间被截断时据此判错）。
  get pending() {
    return this.buf.length;
  }

  push(chunk) {
    const merged = new Uint8Array(this.buf.length + chunk.length);
    merged.set(this.buf, 0);
    merged.set(chunk, this.buf.length);
    this.buf = merged;
    const frames = [];
    for (;;) {
      if (this.buf.length < 5) break;
      const flag = this.buf[0];
      if (flag !== FLAG_DATA && flag !== FLAG_END) throw new ConnectError("internal", `不支持的帧标志 0x${flag.toString(16)}`);
      const len = new DataView(this.buf.buffer, this.buf.byteOffset, 5).getUint32(1, false);
      if (len > MAX_FRAME) throw new ConnectError("resource_exhausted", `帧长度 ${len} 超过上限`);
      if (this.buf.length < 5 + len) break;
      frames.push({ flag, payload: this.buf.slice(5, 5 + len) });
      this.buf = this.buf.slice(5 + len);
    }
    return frames;
  }
}

const decoder = new TextDecoder("utf-8", { fatal: true });

async function errorFromResponse(res) {
  let code = "unknown";
  let message = `HTTP ${res.status}`;
  try {
    const body = await res.json();
    if (body && typeof body.code === "string") code = body.code;
    if (body && typeof body.message === "string") message = body.message;
  } catch {
    // 非 JSON 的错误响应：保留 HTTP 状态
  }
  return new ConnectError(code, message);
}

// 一元调用。onResponse（可选）收到原始 Response 的头，供探针检查页面能看到哪些响应头。
export async function unary(method, request, { signal, base = "/api", onResponse } = {}) {
  const res = await fetch(`${base}/${SERVICE}/${method}`, {
    method: "POST",
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
    body: JSON.stringify(request),
    signal,
    cache: "no-store",
  });
  if (onResponse) onResponse(res);
  if (!res.ok) throw await errorFromResponse(res);
  return res.json();
}

// 服务端流：异步生成器，逐条产出数据消息。以结束帧 {} 正常结束；结束帧带 error 时抛 ConnectError；
// 没有结束帧就断了（网络中断、代理失败）抛 ConnectError("unavailable")——调用方据此重连。
export async function* serverStream(method, request, { signal, base = "/api" } = {}) {
  const res = await fetch(`${base}/${SERVICE}/${method}`, {
    method: "POST",
    headers: { "Content-Type": "application/connect+json", "Connect-Protocol-Version": "1" },
    body: encodeEnvelope(request),
    signal,
    cache: "no-store",
  });
  if (!res.ok) throw await errorFromResponse(res);
  if (!(res.headers.get("Content-Type") || "").startsWith("application/connect+json")) {
    throw new ConnectError("internal", `流式响应的 Content-Type 不对: ${res.headers.get("Content-Type")}`);
  }
  yield* parseStream(res.body.getReader());
}

// 从 ReadableStream 的 reader 解析分帧流（单独导出，便于不依赖 fetch 测试）。
export async function* parseStream(reader) {
  const parser = new FrameParser();
  let ended = false;
  try {
    for (;;) {
      let chunk;
      try {
        chunk = await reader.read();
      } catch (e) {
        throw new ConnectError("unavailable", `流中断: ${e && e.message ? e.message : e}`);
      }
      if (chunk.done) break;
      for (const f of parser.push(chunk.value)) {
        const msg = JSON.parse(decoder.decode(f.payload));
        if (f.flag === FLAG_DATA) {
          if (ended) throw new ConnectError("internal", "结束帧之后还有数据帧");
          yield msg;
          continue;
        }
        ended = true;
        if (msg && msg.error) throw new ConnectError(msg.error.code || "unknown", msg.error.message || "");
      }
    }
  } finally {
    reader.cancel().catch(() => {});
  }
  if (!ended || parser.pending > 0) throw new ConnectError("unavailable", "流在结束帧之前中断");
}
