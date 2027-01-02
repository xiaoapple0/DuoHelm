"""核对开关和 RealtimeService 的两个 RPC：校验参数、流的取代、查询连接与换服务器、并发上限、错误映射。

两个接口默认关闭：数量单位等来源行为还没有用真实行情核对（#221）。只有环境变量 ELTDX_ALLOW_UNVERIFIED 恰好是 `1`
时才打开，它只给自动化测试和 #221 的核对用。
"""

from __future__ import annotations

import logging
import os
import queue
import threading
import time
from collections.abc import Callable, Iterator, Sequence
from dataclasses import dataclass
from datetime import date
from typing import NoReturn

import grpc
from duohelm.marketdata.realtime.v1 import realtime_pb2, realtime_pb2_grpc

from duohelm_eltdx import convert
from duohelm_eltdx.feed import MAX_SYMBOLS, Cancelled, Feed, Timing, bounded, close_link
from duohelm_eltdx.library import (
    INSTALL_COMMAND,
    SERVERS,
    LibraryError,
    Link,
    LinkError,
    LinkFactory,
    SourceBar,
    load_library,
)
from duohelm_sdk import LIFECYCLE_CONTRACT, PluginInfo

logger = logging.getLogger("duohelm_eltdx")

REALTIME_CONTRACT = "duohelm.marketdata.realtime.v1"
PLUGIN_INFO = PluginInfo(
    plugin_id="cn.duohelm.marketdata.eltdx",
    plugin_version="0.1.0",
    contract_versions={LIFECYCLE_CONTRACT: "1.0.0", REALTIME_CONTRACT: "1.0.0"},
)

# 名字故意不带 DUOHELM_ 前缀：测试沙箱会清掉那一类变量。
ENV_ALLOW_UNVERIFIED = "ELTDX_ALLOW_UNVERIFIED"
DISABLED_MESSAGE = f"eltdx 行情接口默认关闭：尚未用真实行情核对，见 #221（仅供核对与测试：{ENV_ALLOW_UNVERIFIED}=1）"

# 同时存在的 Subscribe 处理函数上限（含正在退出的）。加上查询最多占 8 个工作线程，Health 始终有空闲线程。
MAX_STREAMS = 4


@dataclass(frozen=True)
class QueryTiming:
    """查询连接的时限与上限。测试里换成很短的值。"""

    connect_timeout: float = 30.0
    query_timeout: float = 30.0
    idle_close: float = 600.0
    max_admitted: int = 4  # 1 个执行、3 个等待
    page_size: int = 800  # 来源单页上限
    max_pages: int = 80


class QueryError(Exception):
    def __init__(self, code: grpc.StatusCode, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message


class QueryClient:
    """单独的查询连接：首次查询时建立，空闲后关闭；查询串行，失败后换下一个服务器。不在后台重连。"""

    def __init__(self, timing: QueryTiming, servers: Sequence[str], now_ns: Callable[[], int]) -> None:
        self._timing = timing
        self._servers = tuple(servers)
        self._now_ns = now_ns
        self._serial = threading.Lock()
        self._admission = threading.Lock()
        self._admitted = 0
        # 以下由持有 _serial 的一方读写。位置与 4 个订阅连接（0、2、4、6）错开。
        self._server = 1
        self._link: Link | None = None
        self._idle_timer: threading.Timer | None = None

    def fetch(
        self, factory: LinkFactory, symbol: str, day: date, cancelled: Callable[[], bool]
    ) -> tuple[list[SourceBar], int]:
        """返回来源的 K 线（时间升序，可能含别的日期）与发出查询前的时刻。"""
        with self._admission:
            if self._admitted >= self._timing.max_admitted:
                raise QueryError(grpc.StatusCode.UNAVAILABLE, "查询排队已满")
            self._admitted += 1
        try:
            while not self._serial.acquire(timeout=0.02):
                if cancelled():
                    raise Cancelled()
            try:
                if cancelled():
                    raise Cancelled()
                self._disarm_idle()
                return self._fetch_locked(factory, symbol, day, cancelled)
            finally:
                self._arm_idle()
                self._serial.release()
        finally:
            with self._admission:
                self._admitted -= 1

    def close(self) -> None:
        with self._serial:
            self._disarm_idle()
            self._drop(advance=False)

    def _fetch_locked(
        self, factory: LinkFactory, symbol: str, day: date, cancelled: Callable[[], bool]
    ) -> tuple[list[SourceBar], int]:
        if self._link is not None and not self._link.alive():  # 空闲时断开了
            self._drop(advance=True)
        # 沿用的旧连接失败后，在下一个服务器上再试一次。
        attempts = 2 if self._link is not None else 1
        reason = ""
        for _ in range(attempts):
            try:
                link = self._link if self._link is not None else self._connect(factory, cancelled)
                as_of = self._now_ns()
                return self._pages(link, symbol, day, cancelled), as_of
            except Cancelled:
                # 查询可能还在守护线程里执行，这个连接不再复用；处理函数要立即返回，不等关闭。
                self._drop(advance=False, wait=False)
                raise
            except LinkError as exc:
                reason = f"{self._servers[self._server % len(self._servers)]}：{exc}"[:200]
                logger.warning("查询连接失败，换下一个服务器：%s", reason)
                self._drop(advance=True)
        raise QueryError(grpc.StatusCode.UNAVAILABLE, reason)

    def _connect(self, factory: LinkFactory, cancelled: Callable[[], bool]) -> Link:
        server = self._servers[self._server % len(self._servers)]
        link = factory(server, self._timing.query_timeout)
        self._link = link
        bounded(link.connect, self._timing.connect_timeout, cancelled, lambda: close_link(link))
        return link

    def _pages(self, link: Link, symbol: str, day: date, cancelled: Callable[[], bool]) -> list[SourceBar]:
        collected: list[SourceBar] = []
        start = 0
        for _ in range(self._timing.max_pages):
            page = bounded(
                lambda offset=start: link.bars(symbol, offset, self._timing.page_size),
                self._timing.query_timeout,
                cancelled,
            )
            if not page:
                return collected
            start += len(page)
            # 盘中翻页时新的一根会让偏移后移一位，丢掉与较新页重叠的部分。
            collected = [bar for bar in page if not collected or bar.time < collected[0].time] + collected
            if convert.bar_start(page[0]).date() < day:
                return collected
        raise QueryError(grpc.StatusCode.INTERNAL, "分页超过上限，取不全所要求日期的 K 线")

    def _drop(self, *, advance: bool, wait: bool = True) -> None:
        link, self._link = self._link, None
        if advance:
            self._server += 1
        if link is not None:
            close_link(link, wait=wait)

    def _disarm_idle(self) -> None:
        if self._idle_timer is not None:
            self._idle_timer.cancel()
            self._idle_timer = None

    def _arm_idle(self) -> None:
        if self._link is None:
            return
        timer = threading.Timer(self._timing.idle_close, lambda: self._expire(timer))
        timer.daemon = True
        self._idle_timer = timer
        timer.start()

    def _expire(self, timer: threading.Timer) -> None:
        if not self._serial.acquire(blocking=False):
            return
        try:
            if self._idle_timer is timer:
                self._idle_timer = None
                self._drop(advance=False)  # 主动关闭，位置不变
        finally:
            self._serial.release()


def _abort(context: grpc.ServicerContext, code: grpc.StatusCode, message: str) -> NoReturn:
    context.abort(code, message)
    raise AssertionError("abort 不返回")


def _check_symbols(symbols: Sequence[str]) -> tuple[grpc.StatusCode, str] | None:
    seen: set[str] = set()
    for symbol in symbols:
        try:
            convert.check_symbol(symbol)
        except ValueError as exc:
            return grpc.StatusCode.INVALID_ARGUMENT, str(exc)
        if symbol in seen:
            return grpc.StatusCode.INVALID_ARGUMENT, f"证券代码重复：{symbol}"
        seen.add(symbol)
    if len(symbols) > MAX_SYMBOLS:
        return grpc.StatusCode.RESOURCE_EXHAUSTED, f"最多订阅 {MAX_SYMBOLS} 只，收到 {len(symbols)} 只"
    return None


class RealtimeService(realtime_pb2_grpc.RealtimeServiceServicer):
    def __init__(
        self,
        load: Callable[[], LinkFactory] = load_library,
        *,
        timing: Timing | None = None,
        query_timing: QueryTiming | None = None,
        servers: Sequence[str] = SERVERS,
        now_ns: Callable[[], int] = time.time_ns,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._load = load
        self._timing = timing if timing is not None else Timing()
        self._servers = tuple(servers)
        self._now_ns = now_ns
        self._clock = clock
        self._query = QueryClient(query_timing if query_timing is not None else QueryTiming(), servers, now_ns)
        self._load_lock = threading.Lock()
        self._factory: LinkFactory | None = None
        self._stream_lock = threading.Lock()
        self._current: Feed | None = None
        self._streams = threading.Semaphore(MAX_STREAMS)
        self._warned = False

    def close(self) -> None:
        with self._stream_lock:
            if self._current is not None:
                self._current.stop()
        self._query.close()

    def _require_enabled(self, context: grpc.ServicerContext) -> None:
        """两个 RPC 入口最先执行；每次读当前环境，不缓存。"""
        if os.environ.get(ENV_ALLOW_UNVERIFIED) != "1":
            _abort(context, grpc.StatusCode.INTERNAL, DISABLED_MESSAGE)
        if not self._warned:
            self._warned = True
            logger.warning("%s=1：eltdx 的数据未经真实行情核对（#221），不要用于正式数据目录", ENV_ALLOW_UNVERIFIED)

    def _links(self, context: grpc.ServicerContext) -> LinkFactory:
        with self._load_lock:
            if self._factory is None:
                try:
                    self._factory = self._load()
                except LibraryError as exc:
                    _abort(context, grpc.StatusCode.INTERNAL, f"{exc}（安装：{INSTALL_COMMAND}）")
            return self._factory

    # -- Subscribe ---------------------------------------------------------------------------------

    def Subscribe(  # noqa: N802 - gRPC 生成的方法名
        self, request_iterator: Iterator[realtime_pb2.SubscribeRequest], context: grpc.ServicerContext
    ) -> Iterator[realtime_pb2.SubscribeResponse]:
        self._require_enabled(context)
        if not self._streams.acquire(blocking=False):
            _abort(context, grpc.StatusCode.UNAVAILABLE, "同时存在的订阅流过多")
        done = threading.Event()  # 处理函数退出
        accepted = threading.Event()  # 第一条请求已处理完
        feeds: list[Feed] = []
        try:
            first: queue.Queue[realtime_pb2.SubscribeRequest | None] = queue.Queue()
            threading.Thread(
                target=self._read, args=(request_iterator, first, accepted, feeds), name="eltdx-read", daemon=True
            ).start()
            while True:
                try:
                    request = first.get(timeout=0.1)
                    break
                except queue.Empty:
                    if not context.is_active():
                        return
            if request is None:
                return
            symbols = list(request.symbols)
            error = _check_symbols(symbols)
            if error is not None:  # 校验通过才取代旧流
                _abort(context, *error)
            feed = self._takeover(self._links(context))
            feeds.append(feed)
            threading.Thread(target=self._release, args=(feed, done, context), daemon=True).start()
            if not context.add_callback(feed.stop):
                return
            feed.update(symbols)
            accepted.set()
            while context.is_active():
                if feed.failure is not None:
                    _abort(context, *feed.failure)
                message = feed.next(0.1)
                if message is not None:
                    yield message
        finally:
            done.set()
            accepted.set()
            for feed in feeds:
                feed.stop()
            self._streams.release()

    def _takeover(self, factory: LinkFactory) -> Feed:
        # 加锁顺序固定为先服务级、后流级。
        with self._stream_lock:
            old = self._current
            feed = Feed(
                factory,
                timing=self._timing,
                servers=self._servers,
                previous=None if old is None else old.closed,
                clock=self._clock,
                now_ns=self._now_ns,
            )
            self._current = feed
            if old is not None:
                old.fail(grpc.StatusCode.ABORTED, "被新的订阅流取代")
        return feed

    def _read(
        self,
        requests: Iterator[realtime_pb2.SubscribeRequest],
        first: queue.Queue[realtime_pb2.SubscribeRequest | None],
        accepted: threading.Event,
        feeds: list[Feed],
    ) -> None:
        """读请求单独一个线程，与发送互不阻塞。调用方只关闭发送方向时，订阅保持不变。"""
        try:
            first.put(next(requests, None))
            accepted.wait()
            if not feeds:
                return
            for request in requests:
                symbols = list(request.symbols)
                error = _check_symbols(symbols)
                if error is not None:
                    feeds[0].fail(*error)
                    return
                feeds[0].update(symbols)
        except Exception as exc:  # noqa: BLE001 - RPC 取消或断开时请求迭代器抛错
            logger.debug("读取订阅请求结束：%s", exc)
            first.put(None)

    def _release(self, feed: Feed, done: threading.Event, context: grpc.ServicerContext) -> None:
        """调用方一直不读时处理函数会卡在发送上：流结束后过了时限仍未退出就取消这个 RPC，释放工作线程。"""
        feed.ended.wait()
        if not done.wait(self._timing.send_release):
            context.cancel()

    # -- GetIntradayBars ---------------------------------------------------------------------------

    def GetIntradayBars(  # noqa: N802
        self, request: realtime_pb2.GetIntradayBarsRequest, context: grpc.ServicerContext
    ) -> realtime_pb2.GetIntradayBarsResponse:
        self._require_enabled(context)
        today = convert.shanghai_date(self._now_ns())
        try:
            symbol = convert.check_symbol(request.symbol)
            day = convert.parse_date(request.trade_date)
            if day > today:
                raise ValueError(f"日期晚于上海当天：{day}")
        except ValueError as exc:
            _abort(context, grpc.StatusCode.INVALID_ARGUMENT, str(exc))
        factory = self._links(context)
        try:
            source, as_of = self._query.fetch(factory, symbol, day, lambda: not context.is_active())
            # 来源明确答复没有数据时 source 为空；只给出别的日期时 minute_bars 返回 None。
            bars = convert.minute_bars(source, symbol, day) if source else ([] if day == today else None)
        except Cancelled:
            _abort(context, grpc.StatusCode.CANCELLED, "调用已取消")
        except QueryError as exc:
            _abort(context, exc.code, exc.message)
        except Exception as exc:  # noqa: BLE001 - 内容无法解析或校验不过，整次报错
            logger.warning("K 线内容校验不过 symbol=%s date=%s %s", symbol, day, exc)
            _abort(context, grpc.StatusCode.INTERNAL, f"来源返回的内容校验不过：{exc}"[:300])
        if bars is None:
            _abort(context, grpc.StatusCode.NOT_FOUND, f"来源没有 {symbol} 在 {day} 的 1 分钟 K 线")
        return realtime_pb2.GetIntradayBarsResponse(as_of_ns=as_of, bars=bars)


def register(service: RealtimeService) -> Callable[[grpc.Server], None]:
    def add(server: grpc.Server) -> None:
        realtime_pb2_grpc.add_RealtimeServiceServicer_to_server(service, server)  # pyright: ignore[reportUnknownMemberType]

    return add
