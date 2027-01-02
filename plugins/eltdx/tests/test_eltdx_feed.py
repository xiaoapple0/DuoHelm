"""订阅流：分配、顺序、暂存、不丢快照、重连与退避、状态序列、积压、坏快照。时钟与退避等待都由测试注入。"""

from __future__ import annotations

import threading
import time
from collections.abc import Callable, Iterator, Sequence
from dataclasses import dataclass
from datetime import datetime
from typing import Any

import grpc
import pytest
from duohelm.marketdata.realtime.v1 import realtime_pb2
from eltdx_fake import SHANGHAI, FakeSource, FakeTransport, Quote, quote

from duohelm_eltdx.feed import Feed, Timing

A, B = "600000.SH", "600001.SH"
SERVERS = tuple(f"server-{i}:7709" for i in range(8))
NOW_NS = int(datetime(2030, 1, 2, 10, 0, tzinfo=SHANGHAI).timestamp()) * 1_000_000_000
CONNECTING = realtime_pb2.CONNECTION_STATE_CONNECTING
CONNECTED = realtime_pb2.CONNECTION_STATE_CONNECTED
INTERRUPTED = realtime_pb2.CONNECTION_STATE_INTERRUPTED

# ("状态", {连接号: Connection}) 或 ("快照", 代码, 最新价)
Event = tuple[Any, ...]


class Clock:
    def __init__(self) -> None:
        self.now = 1000.0

    def __call__(self) -> float:
        return self.now


@dataclass
class Rig:
    source: FakeSource
    clock: Clock
    delays: list[float]
    feed: Feed
    events: list[Event]

    def start(self, *symbols: str) -> None:
        self.feed.update(list(symbols))

    def pump(self, done: Callable[[], bool], timeout: float = 10) -> None:
        """取消息直到条件成立。"""
        deadline = time.monotonic() + timeout
        while True:
            message = self.feed.next(0.01)
            if message is not None:
                self._record(message)
                continue
            if done():
                return
            assert time.monotonic() < deadline, f"条件没有成立，已收到 {self.events[-12:]}"

    def drain(self, quiet: float = 0.1) -> None:
        """取到连续 quiet 秒没有消息为止。"""
        while (message := self.feed.next(quiet)) is not None:
            self._record(message)

    def _record(self, message: realtime_pb2.SubscribeResponse) -> None:
        if message.WhichOneof("payload") == "status":
            self.events.append(("状态", {c.id: c for c in message.status.connections}))
        else:
            assert 0 < len(message.snapshots.snapshots) <= 200
            self.events.extend(("快照", s.symbol, s.last_price_e4) for s in message.snapshots.snapshots)

    def prices(self, symbol: str = A) -> list[int]:
        return [event[2] for event in self.events if event[0] == "快照" and event[1] == symbol]

    def statuses(self) -> list[dict[int, Any]]:
        return [event[1] for event in self.events if event[0] == "状态"]

    def live(self) -> set[str]:
        statuses = self.statuses()
        return {s for c in statuses[-1].values() for s in c.live_symbols} if statuses else set()

    def states(self, number: int = 1) -> list[tuple[int, str]]:
        """状态变化序列（只有名单变化的不算）。"""
        result: list[tuple[int, str]] = []
        for status in self.statuses():
            conn = status[number]
            if not result or result[-1][0] != conn.state:
                result.append((conn.state, conn.detail))
        return result

    def link(self, index: int = 0) -> FakeTransport:
        self.pump(lambda: len(self.source.transports) > index and bool(self.source.transports[index].refreshes))
        return self.source.transports[index]


@pytest.fixture
def make_rig() -> Iterator[Callable[..., Rig]]:
    rigs: list[Rig] = []

    def make(**timing: Any) -> Rig:
        source, clock = FakeSource(), Clock()
        delays: list[float] = []

        def wait(cancel: threading.Event, seconds: float) -> None:
            delays.append(seconds)

        values: dict[str, Any] = {"poll_interval": 0.01, "connect_timeout": 5, "subscribe_timeout": 5}
        values.update({"probe_timeout": 5} | timing)
        feed = Feed(
            source.load(),
            timing=Timing(**values),
            servers=SERVERS,
            clock=clock,
            now_ns=lambda: NOW_NS,
            wait=wait,
        )
        rig = Rig(source, clock, delays, feed, [])
        rigs.append(rig)
        return rig

    yield make
    for rig in rigs:
        rig.feed.stop()
        assert rig.feed.closed.wait(10), "连接线程没有退出"
        assert all(transport.closed.is_set() for transport in rig.source.transports)


def codes(count: int, prefix: str = "60") -> list[str]:
    return [f"{prefix}{i:04d}.SH" for i in range(count)]


def priced(symbol: str, price_e4: int) -> Quote:
    return quote(symbol, last=price_e4 / 10_000)


def test_symbols_are_spread_over_four_connections_in_order(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    members, watched = codes(300), codes(100, "68")
    rig.start(*members, *watched)
    first = rig.feed.next(1)
    assert first is not None
    assigned = [list(c.assigned_symbols) for c in first.status.connections]
    assert assigned == [members[:100], members[100:200], members[200:], watched]
    rig.pump(lambda: rig.live() == set(members + watched))
    assert sorted(len(t.subscribed) for t in rig.source.transports) == [100, 100, 100, 100]
    assert sorted(rig.source.connect_hosts) == [SERVERS[0], SERVERS[2], SERVERS[4], SERVERS[6]]


def test_the_first_status_does_not_wait_for_the_source(make_rig: Callable[..., Rig]) -> None:
    rig, release = make_rig(), threading.Event()

    def blocked(transport: FakeTransport) -> None:
        release.wait(5)

    rig.source.on_connect = blocked
    rig.start(A)
    first = rig.feed.next(1)
    assert first is not None
    (conn,) = first.status.connections
    assert (conn.state, list(conn.assigned_symbols), list(conn.live_symbols)) == (CONNECTING, [A], [])
    release.set()
    rig.pump(lambda: rig.live() == {A})


def test_connected_may_have_only_some_symbols_live(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    rig.source.answer = lambda transport, wanted: [quote(A)]
    rig.start(A, B)
    rig.pump(lambda: bool(rig.prices()))
    assert rig.live() == {A}
    assert rig.statuses()[-1][1].state == CONNECTED
    # 没有逐只答复的代码以第一份行情为准：先发含它的状态，再发这份快照。
    rig.link().push(priced(B, 123_000))
    rig.pump(lambda: bool(rig.prices(B)))
    live_at = next(i for i, e in enumerate(rig.events) if e[0] == "状态" and B in e[1][1].live_symbols)
    assert rig.events.index(("快照", B, 123_000)) > live_at


def test_live_status_precedes_snapshots_and_snapshots_precede_removal(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    rig.start(A, B)
    link = rig.link()
    rig.pump(lambda: bool(rig.prices()))
    assert A in rig.events[[e[0] for e in rig.events].index("快照") - 1][1][1].live_symbols
    rig.drain()
    rig.events.clear()
    link.push(priced(A, 111_000))
    deadline = time.monotonic() + 5
    while not link.pushes.empty() or not rig.feed._queue:  # pyright: ignore[reportPrivateUsage]
        assert time.monotonic() < deadline
        time.sleep(0.005)
    rig.start(B)  # A 的快照已在队列里，移除它的状态排在后面
    rig.drain()
    assert [e[:2] for e in rig.events[:1]] == [("快照", A)] and rig.events[1][0] == "状态"
    assert list(rig.events[1][1][1].assigned_symbols) == [B]
    # 退订后迟到的推送不发。
    link.push(priced(A, 112_000), priced(B, 113_000))
    rig.pump(lambda: bool(rig.prices(B)))
    assert rig.prices(A) == [111_000]


def test_changing_the_list_keeps_retained_symbols_untouched(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    first = codes(101)
    rig.start(*first)
    rig.pump(lambda: rig.live() == set(first))
    rig.events.clear()
    kept, added = first[1:101], "688000.SH"
    rig.start(*kept, added)
    rig.pump(lambda: rig.live() == {*kept, added})
    for status in rig.statuses():
        assert set(first[1:100]) <= set(status[1].live_symbols)
        assert first[100] in status[2].live_symbols
    assert added in rig.statuses()[-1][1].assigned_symbols  # 编号最小的有空位的连接
    assert len(rig.source.transports) == 2
    for transport in rig.source.transports:
        transport.push(priced(transport.subscribed[0], 123_000))
    rig.pump(lambda: all(rig.prices(t.subscribed[0])[-1:] == [123_000] for t in rig.source.transports))

    rig.start()
    rig.pump(lambda: rig.statuses()[-1] == {})
    assert rig.feed.failure is None and not rig.feed.ended.is_set()
    for transport in rig.source.transports:
        assert transport.closed.wait(5)


def test_pushes_before_the_reply_are_held_and_sent_in_order(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    asked, release = threading.Event(), threading.Event()
    drained, apply = threading.Event(), threading.Event()

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        asked.set()
        release.wait(5)
        original = transport.poll_push

        def poll(timeout: float | None = 0.0, *, parse: bool = False) -> object:
            frame = original(timeout, parse=parse)
            if frame is None and not drained.is_set():
                drained.set()  # 排队的推送刚取完、答复还没处理：停在这里
                apply.wait(5)
            return frame

        transport.poll_push = poll
        return [priced(A, 104_000)]

    rig.source.answer = answer
    rig.start(A)
    assert asked.wait(5)
    link = rig.source.transports[0]
    for price in (101_000, 102_000, 103_000):
        link.push(priced(A, price))
    release.set()
    assert drained.wait(5)
    rig.drain()
    assert rig.prices() == [] and rig.live() == set()  # 三份推送都已收到，答复处理前一份都不发
    apply.set()
    rig.pump(lambda: len(rig.prices()) == 4)
    link.push(priced(A, 105_000))
    rig.pump(lambda: len(rig.prices()) == 5)
    assert rig.prices() == [101_000, 102_000, 103_000, 104_000, 105_000]
    live_at = next(i for i, e in enumerate(rig.events) if e[0] == "状态" and A in e[1][1].live_symbols)
    assert all(e[0] != "快照" for e in rig.events[:live_at])


def test_held_snapshots_are_dropped_when_the_connection_breaks(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    calls: list[int] = []

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        calls.append(1)
        if len(calls) == 1:
            transport.push(priced(A, 101_000))
            transport.push(priced(A, 102_000))
            # 取到第二帧时连接断开：第一帧已在暂存里。
            original = transport.poll_push
            taken: list[object] = []

            def poll(timeout: float | None = 0.0, *, parse: bool = False) -> object:
                frame = original(timeout, parse=parse)
                if frame is not None:
                    taken.append(frame)
                    if len(taken) == 2:
                        transport.drop()
                return frame

            transport.poll_push = poll
        return [priced(A, 103_000 if len(calls) == 1 else 110_000)]

    rig.source.answer = answer
    rig.start(A)
    rig.pump(lambda: bool(rig.prices()))
    assert rig.prices() == [110_000]
    assert len(rig.source.transports) == 2


def test_held_snapshots_are_dropped_when_the_symbol_is_unsubscribed(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    calls: list[int] = []

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        calls.append(1)
        if len(calls) == 1:
            transport.push(priced(B, 101_000))
            original = transport.poll_push

            def poll(timeout: float | None = 0.0, *, parse: bool = False) -> object:
                frame = original(timeout, parse=parse)
                if frame is None and len(calls) == 1:
                    calls.append(1)
                    rig.start(A)  # B 的行情还在暂存里时退订它
                return frame

            transport.poll_push = poll
            return [priced(A, 100_000)]
        return [priced(symbol, 120_000) for symbol in wanted]

    rig.source.answer = answer
    rig.start(A, B)
    rig.pump(lambda: A in rig.live() and len(calls) >= 2)
    rig.start(A, B)
    rig.pump(lambda: bool(rig.prices(B)))
    assert rig.prices(B) == [120_000]


@pytest.mark.parametrize("consume_first", [True, False], ids=["只有暂存", "队列与暂存合计"])
def test_held_snapshots_count_towards_the_backlog_limit(make_rig: Callable[..., Rig], consume_first: bool) -> None:
    rig = make_rig(queue_limit=10)
    asked, release = threading.Event(), threading.Event()
    seen: list[object] = []

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        asked.set()
        release.wait(5)
        original = transport.poll_push

        def poll(timeout: float | None = 0.0, *, parse: bool = False) -> object:
            frame = original(timeout, parse=parse)
            if frame is None and not seen:
                # 排队的推送刚取完、答复还没处理：这时只有暂存在增长。
                seen.append(rig.feed.failure)
                transport.drop()
            return frame

        transport.poll_push = poll
        return []

    rig.source.answer = answer
    rig.start(A)
    assert asked.wait(5)
    if consume_first:
        rig.drain()
    # 队列为空时需要 11 份暂存才超限；队列里已有两份状态时 9 份就超限。
    for i in range(11 if consume_first else 9):
        rig.source.transports[0].push(priced(A, 100_000 + i))
    release.set()
    assert rig.feed.ended.wait(5)
    assert rig.feed.failure is not None and rig.feed.failure[0] == grpc.StatusCode.DATA_LOSS
    deadline = time.monotonic() + 5
    while not seen:
        assert time.monotonic() < deadline
        time.sleep(0.005)
    assert seen[0] is not None, "超限应在暂存时发现，不能等到入队"
    assert rig.feed.next(0.05) is None
    assert rig.feed.closed.wait(5)


def test_every_snapshot_of_one_minute_is_sent_in_order(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    rig.start(A)
    link = rig.link()
    rig.pump(lambda: bool(rig.prices()))
    rig.events.clear()
    expected = [100_000 + i for i in range(500)] + [100_499]  # 相同内容也照发
    for price in expected:
        link.push(priced(A, price))
    rig.pump(lambda: len(rig.prices()) >= len(expected))
    rig.drain()
    assert rig.prices() == expected


def test_reconnect_uses_the_next_server_and_ignores_the_old_connection(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    symbols = codes(101)
    rig.start(*symbols)
    rig.pump(lambda: rig.live() == set(symbols))
    broken = next(t for t in rig.source.transports if len(t.subscribed) == 100)
    rig.events.clear()
    broken.drop()
    rig.pump(lambda: len(rig.source.transports) == 3 and rig.live() == set(symbols))
    broken.push(priced(symbols[0], 999_000))
    rig.drain()
    assert 999_000 not in rig.prices(symbols[0])
    # 很快重连成功也先发一份移除代码的状态。
    removed = rig.statuses()[0]
    assert (removed[1].state, list(removed[1].live_symbols)) == (CONNECTING, [])
    assert all(list(status[2].live_symbols) == [symbols[100]] for status in rig.statuses())
    assert rig.source.connect_hosts[-1] == SERVERS[(SERVERS.index(broken.host) + 1) % len(SERVERS)]


def test_interrupted_after_three_failed_connects_until_one_succeeds(make_rig: Callable[..., Rig]) -> None:
    rig, succeed, release = make_rig(), threading.Event(), threading.Event()
    attempts: list[str] = []

    def refuse(transport: FakeTransport) -> None:
        attempts.append(transport.host)
        if len(attempts) >= 6:
            release.wait(5)
        if not succeed.is_set():
            raise OSError("refused")

    rig.source.on_connect = refuse
    rig.source.answer = lambda transport, wanted: []
    rig.start(A)
    rig.pump(lambda: len(attempts) == 6)
    assert [state for state, _ in rig.states()] == [CONNECTING, INTERRUPTED]
    assert all(not status[1].live_symbols for status in rig.statuses())
    assert rig.delays == [1, 2, 4, 8, 16]
    assert attempts == [SERVERS[i] for i in range(6)]
    succeed.set()
    release.set()
    rig.pump(lambda: rig.states()[-1][0] == CONNECTED)
    assert list(rig.statuses()[-1][1].live_symbols) == []
    assert "连续失败 5 次" in rig.statuses()[-1][1].detail


@pytest.mark.parametrize("mode", ["connect_then_drop", "first_quote_then_drop", "subscribe_unanswered"])
def test_connections_that_never_become_stable_end_up_interrupted(make_rig: Callable[..., Rig], mode: str) -> None:
    rig = make_rig(subscribe_timeout=0.05 if mode == "subscribe_unanswered" else 5)
    freeze = threading.Event()

    def connect(transport: FakeTransport) -> None:
        if len(rig.source.transports) > 7:
            freeze.wait(5)
            return
        if mode == "first_quote_then_drop":
            original = transport.poll_push

            def poll(timeout: float | None = 0.0, *, parse: bool = False) -> object:
                if timeout:
                    transport.drop()  # 首份行情已经发出后的第一次轮询
                return original(timeout, parse=parse)

            transport.poll_push = poll

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        if mode == "connect_then_drop":
            transport.drop()
        if mode == "subscribe_unanswered":
            freeze.wait(5)
        return [quote(symbol) for symbol in wanted]

    rig.source.on_connect, rig.source.answer = connect, answer
    rig.start(A)
    rig.pump(lambda: len(rig.source.transports) == 8)
    freeze.set()
    states = rig.states()
    expected = [CONNECTING, CONNECTED, CONNECTING, CONNECTED, CONNECTING, CONNECTED, INTERRUPTED, CONNECTED]
    assert [state for state, _ in states[:10]] == [*expected, INTERRUPTED, CONNECTED]
    connected = [detail for state, detail in states if state == CONNECTED]
    assert "连续失败" not in connected[0]
    for failures in range(1, 5):
        assert f"此前已连续失败 {failures} 次" in connected[failures]
    assert rig.delays[:7] == [1, 2, 4, 8, 16, 30, 30]
    assert bool(rig.prices()) == (mode == "first_quote_then_drop")


def test_failure_count_resets_only_after_a_stable_period(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    refused: list[int] = []

    def connect(transport: FakeTransport) -> None:
        if len(refused) < 2:
            refused.append(1)
            raise OSError("refused")

    rig.source.on_connect = connect
    rig.source.answer = lambda transport, wanted: []  # 午休、开盘前：探活有答复，没有推送
    rig.start(A)
    link = rig.link(2)
    assert rig.delays == [1, 2]

    rig.clock.now += 59  # 还没满 60 秒就断线：继续累加
    rig.pump(lambda: len(link.refreshes) >= 2)
    link.drop()
    second = rig.link(3)
    assert rig.delays == [1, 2, 4]
    assert rig.states()[-2][0] == INTERRUPTED

    rig.clock.now += 61
    rig.pump(lambda: len(second.refreshes) >= 2)
    rig.drain()
    assert second.state == "READY" and len(rig.source.transports) == 4
    second.drop()
    rig.link(4)
    assert rig.delays == [1, 2, 4, 1]
    assert rig.states()[-2][0] == CONNECTING


def test_an_unanswered_probe_is_a_disconnect(make_rig: Callable[..., Rig]) -> None:
    rig, release = make_rig(probe_timeout=0.05), threading.Event()
    calls: list[int] = []

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        calls.append(1)
        if len(calls) == 2:
            release.wait(5)
        return []

    rig.source.answer = answer
    rig.start(A)
    rig.link()
    rig.clock.now += 8  # 到了续期时间
    rig.pump(lambda: len(rig.source.transports) == 2)
    release.set()
    assert rig.delays == [1]


def test_a_bad_snapshot_only_takes_that_symbol_offline_until_the_next_good_one(
    make_rig: Callable[..., Rig],
) -> None:
    rig = make_rig()
    rig.start(A, B)
    link = rig.link()
    rig.pump(lambda: rig.live() == {A, B})
    rig.drain()
    rig.events.clear()
    link.push(priced(A, 101_000))
    link.push(quote(A, last=10.00005))
    link.push(priced(B, 102_000))
    link.push(priced(A, 103_000))
    rig.pump(lambda: 103_000 in rig.prices())
    brief = [
        ("状态", A in event[1][1].live_symbols, B in event[1][1].live_symbols) if event[0] == "状态" else event
        for event in rig.events
    ]
    assert brief == [
        ("快照", A, 101_000),
        ("状态", False, True),
        ("快照", B, 102_000),
        ("状态", True, True),
        ("快照", A, 103_000),
    ]
    assert len(rig.source.transports) == 1


def test_a_bad_snapshot_before_live_drops_only_itself(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        transport.push(priced(A, 101_000))
        return [quote(A, last=10.00005), quote(B, last=10.00005)]

    rig.source.answer = answer
    rig.start(A, B)
    link = rig.link()
    rig.pump(lambda: bool(rig.prices()))
    rig.drain()
    assert rig.prices() == [101_000]
    assert rig.live() == {A}  # B 只有坏数据，不算第一份行情
    link.push(priced(B, 104_000))
    rig.pump(lambda: bool(rig.prices(B)))
    assert rig.live() == {A, B}


def test_an_unreadable_push_reconnects(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    rig.start(A)
    link = rig.link()
    rig.pump(lambda: rig.live() == {A})
    link.push_broken()
    rig.pump(lambda: len(rig.source.transports) == 2 and rig.live() == {A})
    assert CONNECTING in [status[1].state for status in rig.statuses()[-3:]]


def test_a_quote_from_an_earlier_day_makes_the_symbol_live_without_a_snapshot(
    make_rig: Callable[..., Rig],
) -> None:
    rig = make_rig()
    rig.source.answer = lambda transport, wanted: [quote(A, clock=150000)]  # 收到时刻是 10:00
    rig.start(A)
    rig.pump(lambda: rig.live() == {A})
    rig.drain()
    assert rig.prices() == []


def test_only_ambiguous_fund_codes_need_the_security_list(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    symbols: Sequence[str] = ("600000.SH", "510300.SH", "159915.SZ")
    rig.start(*symbols)
    rig.pump(lambda: rig.live() == set(symbols))
    assert rig.source.security_requests == []
    rig.start(*symbols, "551000.SH")
    rig.pump(lambda: "551000.SH" in rig.live())
    rig.start(*symbols, "551000.SH", "551001.SH")
    rig.pump(lambda: "551001.SH" in rig.live())
    assert rig.source.security_requests == ["sh"]


def test_replacing_symbols_on_a_full_connection_does_not_break_it(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()
    first = codes(100)
    rig.start(*first)
    rig.pump(lambda: rig.live() == set(first))
    link = rig.link()
    rig.drain()
    rig.events.clear()
    # 没有退订命令：被换掉的代码仍可能出现在之后的帧里，而且不在第一条。
    once, twice = [*first[1:], "688000.SH"], [*first[2:], "688000.SH", "000001.SZ"]
    original = rig.source.answer

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        if first[0] not in wanted:  # 换名单的请求期间已经排队的帧
            transport.push(priced(first[2], 121_000), priced(first[0], 454_000))
        return original(transport, wanted)

    rig.source.answer = answer
    rig.start(*once)
    rig.pump(lambda: rig.live() == set(once))
    rig.start(*twice)  # 再换一次：更早退订的代码也要认得
    rig.pump(lambda: rig.live() == set(twice))
    link.push(
        priced(first[2], 123_000), priced(first[0], 456_000), priced(first[1], 457_000), priced(first[3], 124_000)
    )
    rig.pump(lambda: 124_000 in rig.prices(first[3]))
    rig.drain()
    assert rig.prices(first[2])[-1] == 123_000 and 121_000 in rig.prices(first[2])
    assert {454_000, 456_000}.isdisjoint(rig.prices(first[0])) and 457_000 not in rig.prices(first[1])
    assert len(rig.source.transports) == 1 and rig.delays == []
    for status in rig.statuses():
        assert set(first[2:]) <= set(status[1].live_symbols)


@pytest.mark.parametrize("empty_frame", [False, True], ids=["直接排队", "中间夹空帧"])
def test_pushes_are_ordered_around_the_reply(make_rig: Callable[..., Rig], empty_frame: bool) -> None:
    """取队列时既有早于答复的推送，也有答复到达之后才来的：按更新时间归并，不把答复固定放最后。"""
    rig = make_rig()

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        transport.push(quote(A, last=10.1, clock=95_957, hand=100))
        if empty_frame:
            transport.push()
        transport.push(quote(A, last=10.2, clock=95_958, hand=200))
        transport.push(quote(A, last=10.4, clock=100_000, hand=400))  # 比答复新
        transport.push(quote(A, last=10.5, clock=100_001, hand=500))
        return [quote(A, last=10.3, clock=95_959, hand=300)]

    rig.source.answer = answer
    rig.start(A)
    rig.pump(lambda: len(rig.prices()) == 5)
    assert rig.prices() == [101_000, 102_000, 103_000, 104_000, 105_000]


def test_a_push_in_the_same_second_as_the_reply_is_ordered_by_volume(make_rig: Callable[..., Rig]) -> None:
    rig = make_rig()

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        transport.push(quote(A, last=10.2, clock=100_000, hand=200))
        return [quote(A, last=10.1, clock=100_000, hand=100)]

    rig.source.answer = answer
    rig.start(A)
    rig.pump(lambda: len(rig.prices()) == 2)
    assert rig.prices() == [101_000, 102_000]


@pytest.mark.parametrize(
    ("reply", "push", "cursor"),
    [(100_000, 95_959, 100_000), (100_000, 100_003, 100_003), (150_000, 93_000, 93_000)],
    ids=["排队的旧推送不让游标后退", "更新的推送让游标前进", "跨交易日后重新从小值开始"],
)
def test_the_renewal_cursor(make_rig: Callable[..., Rig], reply: int, push: int, cursor: int) -> None:
    rig = make_rig()

    def answer(transport: FakeTransport, wanted: list[str]) -> list[Quote]:
        if len(transport.refreshes) > 1:
            return []
        transport.push(quote(A, clock=push))
        return [quote(A, clock=reply)]

    rig.source.answer = answer
    rig.start(A)
    link = rig.link()
    rig.pump(lambda: rig.live() == {A})
    rig.drain()
    rig.clock.now += 8  # 到了续期时间
    rig.pump(lambda: len(link.refreshes) >= 2)
    assert link.refreshes[1][1] == {"sh600000": cursor}


def test_stale_quotes_are_reported_once_per_connection(
    make_rig: Callable[..., Rig], caplog: pytest.LogCaptureFixture
) -> None:
    rig = make_rig()
    rig.source.answer = lambda transport, wanted: [quote(symbol, clock=150_000) for symbol in wanted]  # 现在是 10:00
    rig.start(A, B)
    link = rig.link()
    rig.pump(lambda: rig.live() == {A, B})
    link.push(quote(A, clock=150_000), quote(B, clock=150_000))
    link.push(quote(A, last=10.1, clock=100_000))
    rig.pump(lambda: bool(rig.prices()))
    warnings = [r.getMessage() for r in caplog.records if "之前交易日" in r.getMessage()]
    assert len(warnings) == 1
    assert "对时" in warnings[0] and "5 分钟" in warnings[0]


def _blocked_close(rig: Rig, release: threading.Event) -> None:
    def connect(transport: FakeTransport) -> None:
        if len(rig.source.transports) == 1:
            close = transport.close

            def blocked() -> None:
                release.wait(10)
                close()

            transport.close = blocked

    rig.source.on_connect = connect


@pytest.mark.parametrize("middle", [[A], []], ids=["中间的流有代码", "中间的流是空名单"])
def test_a_stream_waits_for_every_older_connection_to_close(make_rig: Callable[..., Rig], middle: list[str]) -> None:
    rig, release = make_rig(), threading.Event()
    _blocked_close(rig, release)
    rig.start(A)
    rig.link()
    newer: list[Feed] = []
    older = rig.feed
    try:
        # 连续两次取代：第三条流不能因为第二条流没建过连接就不等第一条。
        older.stop()
        for symbols in (middle, [A]):
            feed = Feed(rig.source.load(), timing=rig.feed.timing, servers=SERVERS, previous=older.closed)
            feed.update(symbols)
            if symbols is middle:
                feed.stop()
            newer.append(feed)
            older = feed
        time.sleep(0.3)
        assert len(rig.source.transports) == 1 and not newer[0].closed.is_set()
        release.set()
        assert newer[0].closed.wait(5)
        deadline = time.monotonic() + 5
        while len(rig.source.transports) < 2:
            assert time.monotonic() < deadline
            time.sleep(0.005)
    finally:
        release.set()
        for feed in newer:
            feed.stop()
            assert feed.closed.wait(10)


def test_resubscribing_waits_for_the_retired_connection_to_close(make_rig: Callable[..., Rig]) -> None:
    rig, release = make_rig(), threading.Event()
    _blocked_close(rig, release)
    rig.start(A)
    rig.link()
    try:
        rig.start()
        rig.start(A)
        rig.start()  # 还没建连就又退订：下一个仍要等最早那个
        rig.start(A)
        time.sleep(0.3)
        assert len(rig.source.transports) == 1
        release.set()
        rig.pump(lambda: rig.live() == {A} and len(rig.source.transports) == 2)
    finally:
        release.set()
