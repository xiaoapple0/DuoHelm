"""一条订阅流的全部状态：代码分配、连接与换服务器重连、暂存、生效判断、发送队列。

每条流只有一把锁：状态和快照进同一个先进先出队列，改生效名单与入队在同一次持锁内完成。持锁时只改内存，
不调用 eltdx，不做发送。每个连接由自己的守护线程驱动；可能长时间阻塞的库调用再放进守护线程（[bounded]），
停止或超时时不等它返回。
"""

from __future__ import annotations

import functools
import logging
import threading
import time
from collections import deque
from collections.abc import Callable, Sequence
from dataclasses import dataclass, field
from typing import TypeVar

import grpc
from duohelm.marketdata.realtime.v1 import realtime_pb2

from duohelm_eltdx import convert
from duohelm_eltdx.library import SERVERS, Link, LinkError, LinkFactory, Quote

logger = logging.getLogger("duohelm_eltdx")

MAX_CONNECTIONS = 4
SYMBOLS_PER_CONNECTION = 100
MAX_SYMBOLS = MAX_CONNECTIONS * SYMBOLS_PER_CONNECTION
MAX_BATCH = 200
# 一次请求返回后最多先取这么多帧已排队的推送（等于库的队列帧数），防止推送不断时取不完。
_DRAIN_FRAMES = 8192
_LOG_EVERY_SECONDS = 60.0
_CLOSE_WAIT = 5.0

_T = TypeVar("_T")


class Cancelled(Exception):
    """等待库调用期间被取消。"""


@dataclass(frozen=True)
class Timing:
    """时限与次数（秒）。测试里换成很短的值。"""

    connect_timeout: float = 30.0
    subscribe_timeout: float = 60.0
    probe_timeout: float = 30.0
    renew_interval: float = 7.0
    stable_after: float = 60.0
    interrupted_after: int = 3
    backoff: tuple[float, ...] = (1.0, 2.0, 4.0, 8.0, 16.0, 30.0)
    poll_interval: float = 0.2
    queue_limit: int = 20_000
    old_close_wait: float = 10.0
    send_release: float = 10.0


def bounded(
    fn: Callable[[], _T], timeout: float, cancelled: Callable[[], bool], late: Callable[[], None] | None = None
) -> _T:
    """在守护线程里执行阻塞调用，只等事件：取消抛 [Cancelled]，超时抛 LinkError，都不等调用结束。

    迟到的结果丢弃；late 用来在迟到时收尾（例如关闭迟到建好的连接）。
    """
    done = threading.Event()
    lock = threading.Lock()
    results: list[_T] = []
    errors: list[BaseException] = []
    abandoned = False

    def run() -> None:
        try:
            results.append(fn())
        except BaseException as exc:
            errors.append(exc)
        with lock:
            done.set()
            if abandoned and late is not None:
                late()

    threading.Thread(target=run, name="eltdx-call", daemon=True).start()
    deadline = time.monotonic() + timeout
    while not done.wait(0.02):
        stop = cancelled()
        if stop or time.monotonic() >= deadline:
            with lock:
                if done.is_set():
                    break
                abandoned = True
            if stop:
                raise Cancelled()
            raise LinkError(f"库调用超过 {timeout:g} 秒没有返回")
    if errors:
        raise errors[0]
    return results[0]


def close_link(link: Link, *, wait: bool = True) -> None:
    """关闭连接；库的关闭卡住时最多等几秒，wait=False 时完全不等。"""

    def run() -> None:
        try:
            link.close()
        except Exception as exc:  # noqa: BLE001 - 关闭失败没有可做的补救
            logger.warning("关闭连接失败：%s", exc)

    thread = threading.Thread(target=run, name="eltdx-close", daemon=True)
    thread.start()
    if wait:
        thread.join(_CLOSE_WAIT)


def _order_key(record: Quote) -> tuple[int, int]:
    return record.update_time_raw, record.total_hand


def _interleave(frame: Sequence[Quote], waiting: dict[str, deque[Quote]]) -> list[Quote]:
    """把还没投递的答复记录插到这一帧里同一代码比它新的推送之前；用掉的从 waiting 里取走。

    推送帧没有接收时间，只能按更新时间（秒）和累计成交量区分先后；两者都相同时认为推送在前。
    整帧取完后 waiting 里剩下的比所有推送都新（或那只代码没有推送），最后投递。
    """
    merged: list[Quote] = []
    for record in frame:
        earlier = waiting.get(record.exchange + record.code)
        while earlier and _order_key(record) > _order_key(earlier[0]):
            merged.append(earlier.popleft())
        merged.append(record)
    return merged


def _wait(event: threading.Event, seconds: float) -> None:
    event.wait(seconds)


@dataclass
class _Symbol:
    fresh: bool = True  # 需要在当前连接上发订阅请求
    pending: bool = False  # 订阅请求已发出、还没答复：收到的行情先暂存
    replied: bool = False  # 暂存期间收到过合格行情
    live: bool = False


@dataclass
class _Connection:
    number: int
    server: int  # 下次连接用 servers[server % len]
    state_changed_at_ns: int
    state: realtime_pb2.ConnectionState = realtime_pb2.CONNECTION_STATE_CONNECTING
    detail: str = ""
    failures: int = 0
    symbols: dict[str, _Symbol] = field(default_factory=dict[str, _Symbol])
    staged: list[realtime_pb2.Snapshot] = field(default_factory=list[realtime_pb2.Snapshot])
    # 连接退役（代码全部退订）或流结束时置位。
    cancel: threading.Event = field(default_factory=threading.Event)
    # 建连前要等它们置位：旧流和同编号的退役连接都关闭了。
    after: tuple[threading.Event, ...] = ()
    # 这个连接的线程退出（连接已关闭）时置位。
    done: threading.Event = field(default_factory=threading.Event)


class Feed:
    """一条订阅流。update / next / fail / stop 可从任意线程调用。"""

    def __init__(
        self,
        factory: LinkFactory,
        *,
        timing: Timing | None = None,
        servers: Sequence[str] = SERVERS,
        previous: threading.Event | None = None,
        clock: Callable[[], float] = time.monotonic,
        now_ns: Callable[[], int] = time.time_ns,
        wait: Callable[[threading.Event, float], None] = _wait,
    ) -> None:
        self._factory = factory
        self.timing = timing if timing is not None else Timing()
        self._servers = tuple(servers)
        self._previous = previous
        self._clock = clock
        self._now_ns = now_ns
        self._wait = wait
        self._lock = threading.Lock()
        self._ready = threading.Condition(self._lock)
        self._queue: deque[realtime_pb2.SourceStatus | realtime_pb2.Snapshot] = deque()
        self._connections: dict[int, _Connection] = {}
        self._retired: dict[int, threading.Event] = {}  # 连接编号 → 最近一个退役连接的 done
        self._last_status: bytes | None = None
        self._workers = 0
        self._logged: dict[str, float] = {}
        self.failure: tuple[grpc.StatusCode, str] | None = None
        # 流决定结束（失败或停止）。
        self.ended = threading.Event()
        # 流已结束、全部连接线程都退出且更早的流也已关闭：新流等它，避免新旧连接同时占着来源。
        self.closed = threading.Event()

    # -- 对外 --------------------------------------------------------------------------------------

    def update(self, symbols: Sequence[str]) -> None:
        """整份替换订阅列表。调用方已经校验过格式、重复与数量。"""
        started: list[_Connection] = []
        with self._lock:
            if self.ended.is_set():
                return
            wanted = set(symbols)
            held: set[str] = set()
            for conn in self._connections.values():
                for symbol in list(conn.symbols):
                    if symbol in wanted:
                        held.add(symbol)
                    else:
                        del conn.symbols[symbol]
                conn.staged = [s for s in conn.staged if s.symbol in conn.symbols]
            for symbol in symbols:
                if symbol in held:
                    continue
                for number in range(1, MAX_CONNECTIONS + 1):
                    conn = self._connections.get(number)
                    if conn is None:
                        # 起始服务器错开。
                        conn = _Connection(
                            number=number,
                            server=(number - 1) * 2,
                            state_changed_at_ns=self._now_ns(),
                            after=tuple(e for e in (self._previous, self._retired.get(number)) if e is not None),
                        )
                        self._connections[number] = conn
                        started.append(conn)
                    if len(conn.symbols) < SYMBOLS_PER_CONNECTION:
                        conn.symbols[symbol] = _Symbol()
                        break
            for number, conn in list(self._connections.items()):
                if not conn.symbols:
                    conn.cancel.set()
                    self._retired[number] = conn.done
                    del self._connections[number]
            self._push_status_locked()
            self._workers += len(started)
        for conn in started:
            threading.Thread(target=self._run, args=(conn,), name=f"eltdx-conn-{conn.number}", daemon=True).start()

    def next(self, timeout: float) -> realtime_pb2.SubscribeResponse | None:
        """取下一条要发的消息；没有时等到超时返回 None。"""
        with self._ready:
            if not self._queue and not self.ended.is_set():
                self._ready.wait(timeout)
            if not self._queue:
                return None
            item = self._queue.popleft()
            if isinstance(item, realtime_pb2.SourceStatus):
                return realtime_pb2.SubscribeResponse(status=item)
            batch = [item]
            while self._queue and len(batch) < MAX_BATCH:
                following = self._queue[0]
                if not isinstance(following, realtime_pb2.Snapshot):
                    break
                batch.append(following)
                self._queue.popleft()
            return realtime_pb2.SubscribeResponse(snapshots=realtime_pb2.SnapshotBatch(snapshots=batch))

    def fail(self, code: grpc.StatusCode, message: str) -> None:
        """以给定状态结束流。"""
        with self._lock:
            self._fail_locked(code, message)

    def stop(self) -> None:
        with self._lock:
            self._stop_locked()

    # -- 持锁 --------------------------------------------------------------------------------------

    def _fail_locked(self, code: grpc.StatusCode, message: str) -> None:
        if self.ended.is_set():
            return
        logger.warning("订阅流结束 code=%s %s", code.name, message)
        self.failure = (code, message)
        self._stop_locked()

    def _stop_locked(self) -> None:
        self.ended.set()
        self._queue.clear()
        for conn in self._connections.values():
            conn.staged.clear()
            conn.cancel.set()
        self._ready.notify_all()
        if self._workers == 0:
            self._close_locked()

    def _close_locked(self) -> None:
        """本流没有连接线程了。更早的流还没关闭时等它（有时限），新流才不会跳过它。"""
        previous = self._previous
        if previous is None or previous.is_set():
            self.closed.set()
            return

        def follow() -> None:
            previous.wait(self.timing.old_close_wait)
            self.closed.set()

        threading.Thread(target=follow, name="eltdx-closing", daemon=True).start()

    def _put_locked(self, item: realtime_pb2.SourceStatus | realtime_pb2.Snapshot) -> None:
        self._queue.append(item)
        self._check_backlog_locked()
        self._ready.notify_all()

    def _check_backlog_locked(self) -> None:
        backlog = len(self._queue) + sum(len(conn.staged) for conn in self._connections.values())
        if backlog > self.timing.queue_limit:
            self._fail_locked(grpc.StatusCode.DATA_LOSS, f"等待发送的消息超过 {self.timing.queue_limit} 项")

    def _push_status_locked(self) -> None:
        if self.ended.is_set():
            return
        status = realtime_pb2.SourceStatus(
            connections=[
                realtime_pb2.Connection(
                    id=conn.number,
                    state=conn.state,
                    state_changed_at_ns=conn.state_changed_at_ns,
                    detail=conn.detail,
                    assigned_symbols=list(conn.symbols),
                    live_symbols=[symbol for symbol, state in conn.symbols.items() if state.live],
                )
                for _, conn in sorted(self._connections.items())
            ]
        )
        encoded = status.SerializeToString(deterministic=True)
        if encoded != self._last_status:  # 与上一份完全相同时不是变化
            self._last_status = encoded
            self._put_locked(status)

    def _set_state_locked(self, conn: _Connection, state: realtime_pb2.ConnectionState, detail: str) -> None:
        if conn.state != state:
            conn.state = state
            conn.state_changed_at_ns = self._now_ns()
        conn.detail = detail
        self._push_status_locked()

    def _gone(self, conn: _Connection) -> bool:
        return conn.cancel.is_set()

    # -- 连接线程 ----------------------------------------------------------------------------------

    def _run(self, conn: _Connection) -> None:
        try:
            # 已经取消也要等：done 和 closed 置位代表更早的连接同样关完了。
            deadline = time.monotonic() + self.timing.old_close_wait
            for event in conn.after:
                event.wait(max(0.0, deadline - time.monotonic()))
            while not self._gone(conn):
                reason = self._connect_and_serve(conn)
                if self._gone(conn):
                    break
                delay = self._failed(conn, reason)
                self._wait(conn.cancel, delay)
        finally:
            conn.done.set()
            with self._lock:
                self._workers -= 1
                if self._workers == 0 and self.ended.is_set():
                    self._close_locked()

    def _connect_and_serve(self, conn: _Connection) -> str:
        """建一个连接并用到它出错或不再需要为止；返回出错原因。"""
        server = self._servers[conn.server % len(self._servers)]
        link: Link | None = None
        try:
            link = self._factory(server, self.timing.subscribe_timeout)
            current = link
            bounded(link.connect, self.timing.connect_timeout, conn.cancel.is_set, lambda: close_link(current))
            self._serve(conn, link, server)
            return ""
        except Cancelled:
            return ""
        except Exception as exc:  # noqa: BLE001 - 任何意外都按这个连接失败处理
            if not isinstance(exc, LinkError):
                logger.exception("连接 %d 出现意外错误", conn.number)
            return f"{server}：{exc}"[:200]
        finally:
            if link is not None:
                close_link(link)

    def _failed(self, conn: _Connection, reason: str) -> float:
        """记一次失败、清空生效与暂存、换下一个服务器；返回重连前要等的秒数。"""
        with self._lock:
            conn.failures += 1
            conn.server += 1
            conn.staged.clear()
            for state in conn.symbols.values():
                state.fresh, state.pending, state.replied, state.live = True, False, False, False
            interrupted = conn.failures >= self.timing.interrupted_after
            self._set_state_locked(
                conn,
                realtime_pb2.CONNECTION_STATE_INTERRUPTED if interrupted else realtime_pb2.CONNECTION_STATE_CONNECTING,
                f"已连续失败 {conn.failures} 次，最近一次：{reason}",
            )
            failures = conn.failures
        logger.warning("连接 %d 第 %d 次连续失败：%s", conn.number, failures, reason)
        return self.timing.backoff[min(failures, len(self.timing.backoff)) - 1]

    def _serve(self, conn: _Connection, link: Link, server: str) -> None:
        timing = self.timing
        with self._lock:
            if self._gone(conn):
                return
            detail = f"{server}" + (f"，此前已连续失败 {conn.failures} 次" if conn.failures else "")
            self._set_state_locked(conn, realtime_pb2.CONNECTION_STATE_CONNECTED, detail)
        sent: list[str] = []
        next_renew = 0.0
        stable_since: float | None = None  # 当前代码都已订阅并答复的时刻
        heard = False  # stable_since 之后收到过服务器数据
        while not self._gone(conn):
            with self._lock:
                desired = list(conn.symbols)
                fresh = [symbol for symbol, state in conn.symbols.items() if state.fresh]
                for symbol in fresh:
                    conn.symbols[symbol].fresh = False
                    conn.symbols[symbol].pending = True
            if not desired:
                return
            if fresh or desired != sent or self._clock() >= next_renew:
                records = bounded(
                    functools.partial(link.refresh, desired, fresh),
                    timing.subscribe_timeout if fresh else timing.probe_timeout,
                    conn.cancel.is_set,
                )
                self._check_alive(link)
                # 取走已排队的推送，和答复按新旧归并：有的早于答复，有的是答复之后才到的。待答复的代码仍在暂存。
                waiting: dict[str, deque[Quote]] = {}
                for record in records:
                    waiting.setdefault(record.exchange + record.code, deque()).append(record)
                try:
                    for _ in range(_DRAIN_FRAMES):
                        pushed = link.poll(0)
                        if pushed is None:
                            break
                        self._check_alive(link)
                        self._deliver(conn, _interleave(pushed, waiting))
                finally:  # 取到一半连接出错，收到的答复照常投递
                    self._deliver(conn, [record for rest in waiting.values() for record in rest])
                self._answered(conn, fresh)
                sent = desired
                next_renew = self._clock() + timing.renew_interval
                if fresh:
                    stable_since, heard = self._clock(), False
                else:
                    heard = True
            pushed = link.poll(timing.poll_interval)
            self._check_alive(link)
            if pushed:
                self._deliver(conn, pushed)
                heard = True
            if conn.failures and heard and stable_since is not None:
                if self._clock() - stable_since >= timing.stable_after:
                    with self._lock:
                        conn.failures = 0

    def _check_alive(self, link: Link) -> None:
        if not link.alive():
            raise LinkError("连接已断开")

    def _deliver(self, conn: _Connection, records: Sequence[Quote]) -> None:
        """当前连接上收到的行情：换算后暂存、入队或让代码生效。"""
        received = self._now_ns()
        for record in records:
            symbol = convert.symbol_of(record.exchange, record.code)
            with self._lock:
                state = None if symbol is None or self._gone(conn) else conn.symbols.get(symbol)
            # 没订阅、已退订，或重新订阅了但请求还没发出（那是退订前的迟到数据）。
            if symbol is None or state is None or state.fresh:
                continue
            error: Exception | None = None
            snapshot = None
            try:
                snapshot = convert.snapshot(record, symbol, received)
            except Exception as exc:  # noqa: BLE001 - 内容解析与校验的任何失败只影响这一只代码
                error = exc
            with self._lock:
                if self._gone(conn) or conn.symbols.get(symbol) is not state:
                    continue
                if error is not None:
                    self._log_locked(symbol, "%s 的快照内容有问题，丢弃（每分钟最多记一次）：%s", symbol, error)
                    # 已生效的代码失效；未生效的只丢这一份，不算第一份行情。
                    if state.live:
                        state.live = False
                        self._push_status_locked()
                    continue
                if snapshot is None:
                    # 开盘前大量代码同时如此，按连接限频。
                    self._log_locked(
                        f"stale:{conn.number}",
                        "连接 %d 丢弃了 %s 等代码的快照：来源时刻比本机时刻晚 %d 分钟以上，按之前交易日的数据处理"
                        "（每分钟最多记一次）；交易时段出现时请检查系统对时",
                        conn.number,
                        symbol,
                        convert.STALE_AHEAD.total_seconds() // 60,
                    )
                if state.pending:
                    state.replied = True
                    if snapshot is not None:
                        conn.staged.append(snapshot)
                        self._check_backlog_locked()
                    continue
                if not state.live:
                    state.live = True
                    self._push_status_locked()
                if snapshot is not None and not self.ended.is_set():
                    self._put_locked(snapshot)

    def _answered(self, conn: _Connection, fresh: Sequence[str]) -> None:
        """订阅请求已答复：收到过行情的代码生效，同一次持锁内先入状态、再按收到顺序入暂存的快照。"""
        with self._lock:
            if self._gone(conn):
                return
            live: set[str] = set()
            for symbol in fresh:
                state = conn.symbols.get(symbol)
                if state is None or not state.pending:
                    continue
                state.pending = False
                if state.replied:
                    state.live = True
                    live.add(symbol)
            staged, conn.staged = conn.staged, []
            if live:
                self._push_status_locked()
            for snapshot in staged:
                if self.ended.is_set():
                    return
                if snapshot.symbol in live:
                    self._put_locked(snapshot)

    def _log_locked(self, key: str, message: str, *args: object) -> None:
        """同一个 key 的告警每分钟最多记一次。"""
        now = time.monotonic()
        if now - self._logged.get(key, -_LOG_EVERY_SECONDS) >= _LOG_EVERY_SECONDS:
            self._logged[key] = now
            logger.warning(message, *args)
