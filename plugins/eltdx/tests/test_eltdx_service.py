"""核对开关、两个 RPC、流取代、查询换服务器与空结果、线程释放、清单一致、库检查和真实子进程启停。"""

from __future__ import annotations

import os
import queue
import subprocess
import sys
import threading
import time
import tomllib
from collections.abc import Callable, Iterator
from dataclasses import dataclass, replace
from datetime import datetime
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import grpc
import pytest
from duohelm.marketdata.realtime.v1 import realtime_pb2, realtime_pb2_grpc
from duohelm.plugin.v1 import lifecycle_pb2, lifecycle_pb2_grpc
from eltdx_fake import (
    ENV_HANG,
    ENV_MARKER,
    SHANGHAI,
    Bar,
    FakeSource,
    FakeTransport,
    bar,
    quote,
    write_package,
)

from duohelm_eltdx.feed import Timing
from duohelm_eltdx.library import SERVERS, LibraryError, check_manifest, load_library, main
from duohelm_eltdx.service import PLUGIN_INFO, QueryTiming, RealtimeService, register
from duohelm_sdk import PluginEnv, PluginRuntime
from duohelm_sdk.env import ENV_ENDPOINT, ENV_READY_FILE, ENV_SESSION_TOKEN, ENV_TRANSPORT

TOKEN = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"  # bytes(range(32)) 的 Base64URL
AUTH = (("authorization", "Bearer " + TOKEN),)
PLUGIN_ROOT = Path(__file__).resolve().parents[1]
TESTS = Path(__file__).resolve().parent
SWITCH = "ELTDX_ALLOW_UNVERIFIED"
A, B = "600000.SH", "600001.SH"
TODAY, EARLIER = "2030-01-02", "2030-01-01"
NOW_NS = int(datetime(2030, 1, 2, 10, 0, tzinfo=SHANGHAI).timestamp()) * 1_000_000_000
HOSTS = tuple(f"server-{i}:7709" for i in range(4))
CONNECTED = realtime_pb2.CONNECTION_STATE_CONNECTED


class Nanos:
    """每次取时刻都前进 1 纳秒，让 as_of_ns 能区分先后。"""

    def __init__(self) -> None:
        self.value = NOW_NS

    def __call__(self) -> int:
        self.value += 1
        return self.value


@dataclass
class Plugin:
    source: FakeSource
    service: RealtimeService
    channel: grpc.Channel
    runtime: PluginRuntime
    loads: list[int]

    @property
    def stub(self) -> Any:
        return realtime_pb2_grpc.RealtimeServiceStub(self.channel)

    def subscribe(self, *symbols: str) -> Stream:
        return Stream(self.stub, *symbols)

    def bars(self, symbol: str = A, day: str = TODAY, timeout: float = 15) -> Any:
        request = realtime_pb2.GetIntradayBarsRequest(symbol=symbol, trade_date=day)
        return self.stub.GetIntradayBars(request, metadata=AUTH, timeout=timeout)

    def start_bars(self, symbol: str = A, day: str = TODAY) -> Any:
        request = realtime_pb2.GetIntradayBarsRequest(symbol=symbol, trade_date=day)
        return self.stub.GetIntradayBars.future(request, metadata=AUTH, timeout=30)

    def bars_code(self, symbol: str = A, day: str = TODAY) -> grpc.StatusCode:
        with pytest.raises(grpc.RpcError) as info:
            self.bars(symbol, day)
        return code_of(info.value)

    def bar_hosts(self) -> list[str]:
        return [host for host, _, _, _ in self.source.bar_requests]

    def healthy(self) -> bool:
        life: Any = lifecycle_pb2_grpc.PluginLifecycleStub(self.channel)
        return life.Health(lifecycle_pb2.HealthRequest(), metadata=AUTH, timeout=5).ready

    def free_streams(self) -> int:
        return self.service._streams._value  # pyright: ignore[reportPrivateUsage, reportAttributeAccessIssue, reportUnknownMemberType, reportUnknownVariableType]

    def admitted(self) -> int:
        return self.service._query._admitted  # pyright: ignore[reportPrivateUsage]


def code_of(error: grpc.RpcError) -> grpc.StatusCode:
    assert isinstance(error, grpc.Call)
    return error.code()


def eventually(done: Callable[[], bool], what: str = "条件") -> None:
    deadline = time.monotonic() + 10
    while not done():
        assert time.monotonic() < deadline, f"{what}没有成立"
        time.sleep(0.005)


class Stream:
    """一条订阅流：发请求，收消息。"""

    def __init__(self, stub: Any, *symbols: str) -> None:
        self.requests: queue.Queue[realtime_pb2.SubscribeRequest | None] = queue.Queue()
        self.send(*symbols)
        self.call = stub.Subscribe(iter(self.requests.get, None), metadata=AUTH, timeout=60)

    def send(self, *symbols: str) -> None:
        self.requests.put(realtime_pb2.SubscribeRequest(symbols=symbols))

    def half_close(self) -> None:
        self.requests.put(None)

    def read(self) -> Any:
        return next(self.call)

    def until(self, predicate: Callable[[Any], bool]) -> Any:
        while True:
            message = self.read()
            if predicate(message):
                return message

    def until_live(self, *symbols: str) -> None:
        wanted = set(symbols)
        self.until(
            lambda m: (
                m.WhichOneof("payload") == "status"
                and wanted == {s for c in m.status.connections for s in c.live_symbols}
            )
        )

    def end_code(self) -> grpc.StatusCode:
        with pytest.raises(grpc.RpcError) as info:
            while True:
                self.read()
        return code_of(info.value)


def has_snapshot(symbol: str) -> Callable[[Any], bool]:
    return lambda m: m.WhichOneof("payload") == "snapshots" and any(s.symbol == symbol for s in m.snapshots.snapshots)


@pytest.fixture
def make_plugin(tmp_path: Path) -> Iterator[Callable[..., Plugin]]:
    plugins: list[Plugin] = []

    def make(*, timing: dict[str, Any] | None = None, query: dict[str, Any] | None = None, **options: Any) -> Plugin:
        source, loads = FakeSource(), list[int]()

        def load() -> Any:
            loads.append(1)
            return source.load()

        service = RealtimeService(
            options.get("load", load),
            timing=replace(Timing(poll_interval=0.01), **(timing or {})),
            query_timing=QueryTiming(**(query or {})),
            servers=HOSTS,
            now_ns=Nanos(),
        )
        ready = str(tmp_path / f"ready-{len(plugins)}")
        env = PluginEnv(transport="tcp", endpoint="127.0.0.1:0", ready_file=ready, token=TOKEN)
        runtime = PluginRuntime(PLUGIN_INFO, [register(service)], env, default_grace_seconds=1.0)
        runtime.start()
        plugin = Plugin(source, service, grpc.insecure_channel(runtime.endpoint), runtime, loads)
        plugins.append(plugin)
        return plugin

    yield make
    for plugin in plugins:
        plugin.channel.close()
        plugin.runtime.request_shutdown(0)
        plugin.runtime.stop()
        plugin.service.close()


@pytest.fixture
def enabled(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv(SWITCH, "1")


# -- 开关 ---------------------------------------------------------------------------------------------


@pytest.mark.parametrize("value", [None, "", "0", "true", "2", " 1", "1 "])
def test_both_rpcs_are_closed_unless_the_switch_is_exactly_one(
    make_plugin: Callable[..., Plugin], monkeypatch: pytest.MonkeyPatch, value: str | None
) -> None:
    if value is None:
        monkeypatch.delenv(SWITCH, raising=False)
    else:
        monkeypatch.setenv(SWITCH, value)
    plugin = make_plugin()
    # 参数不合法也是同一个错误：判断在最前面。
    for symbols, symbol, day in (((A,), A, TODAY), (("bad", "bad"), "bad", "not-a-date")):
        with pytest.raises(grpc.RpcError) as subscribe:
            plugin.subscribe(*symbols).read()
        with pytest.raises(grpc.RpcError) as bars:
            plugin.bars(symbol, day)
        for error in (subscribe.value, bars.value):
            assert isinstance(error, grpc.Call)
            assert error.code() == grpc.StatusCode.INTERNAL
            details = error.details()
            assert details is not None and "尚未用真实行情核对" in details and "#221" in details
    assert plugin.loads == [] and plugin.source.transports == []
    assert plugin.healthy()


def test_opening_the_switch_warns_once(
    make_plugin: Callable[..., Plugin], enabled: None, caplog: pytest.LogCaptureFixture
) -> None:
    plugin = make_plugin()
    plugin.bars()
    plugin.bars()
    assert len([r for r in caplog.records if "未经真实行情核对" in r.getMessage()]) == 1


# -- Subscribe ----------------------------------------------------------------------------------------


def test_subscribe_reports_status_then_snapshots(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin()
    stream = plugin.subscribe(A)
    first = stream.read()
    assert first.WhichOneof("payload") == "status"
    assert list(first.status.connections[0].assigned_symbols) == [A]
    stream.until_live(A)
    (snapshot,) = stream.until(has_snapshot(A)).snapshots.snapshots
    assert (snapshot.last_price_e4, snapshot.volume) == (105_000, 10_000)
    stream.half_close()  # 只关闭发送方向，订阅保持
    plugin.source.transports[0].push(quote(A, last=11.0))
    assert stream.until(has_snapshot(A)).snapshots.snapshots[0].last_price_e4 == 110_000
    stream.call.cancel()
    assert plugin.source.transports[0].closed.wait(10)
    eventually(lambda: plugin.free_streams() == 4, "处理函数退出")


@pytest.mark.parametrize(
    ("symbols", "expected"),
    [
        (("600000",), grpc.StatusCode.INVALID_ARGUMENT),
        ((A, A), grpc.StatusCode.INVALID_ARGUMENT),
        (tuple(f"60{i:04d}.SH" for i in range(401)), grpc.StatusCode.RESOURCE_EXHAUSTED),
    ],
    ids=["格式", "重复", "超过400只"],
)
def test_bad_lists_end_only_their_own_stream(
    make_plugin: Callable[..., Plugin], enabled: None, symbols: tuple[str, ...], expected: grpc.StatusCode
) -> None:
    plugin = make_plugin()
    old = plugin.subscribe(A)
    old.until_live(A)
    # 新流的首条请求不合法：旧流不受影响。
    assert plugin.subscribe(*symbols).end_code() == expected
    plugin.source.transports[0].push(quote(A, last=12.0))
    assert old.until(lambda m: has_snapshot(A)(m) and m.snapshots.snapshots[-1].last_price_e4 == 120_000)
    # 已经存在的流收到不合法的更新时整条结束。
    old.send(*symbols)
    assert old.end_code() == expected
    assert plugin.source.transports[0].closed.wait(10)


def test_a_new_stream_replaces_the_old_one_and_starts_from_nothing(
    make_plugin: Callable[..., Plugin], enabled: None
) -> None:
    plugin = make_plugin()
    old = plugin.subscribe(A)
    old.until_live(A)
    new = plugin.subscribe(A, B)
    first = new.read()
    assert list(first.status.connections[0].live_symbols) == []
    assert old.end_code() == grpc.StatusCode.ABORTED
    new.until_live(A, B)
    assert len(plugin.source.transports) == 2 and plugin.source.transports[0].closed.is_set()


def test_at_most_four_subscribe_handlers(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin()
    # 还没发请求的流也占着处理函数。
    waiting = [plugin.stub.Subscribe(iter(queue.Queue[Any]().get, None), metadata=AUTH, timeout=30) for _ in range(4)]
    eventually(lambda: plugin.free_streams() == 0, "四个处理函数")
    assert plugin.subscribe(A).end_code() == grpc.StatusCode.UNAVAILABLE
    assert plugin.healthy()
    for call in waiting:
        call.cancel()
    eventually(lambda: plugin.free_streams() == 4, "处理函数退出")


def test_backlog_overflow_is_data_loss_and_resubscribing_works(
    make_plugin: Callable[..., Plugin], enabled: None
) -> None:
    plugin = make_plugin(timing={"queue_limit": 50})

    # 订阅请求还没答复时推送进暂存区，发送方取不走，超限与收发快慢无关。
    def flood(transport: FakeTransport, wanted: list[str]) -> list[Any]:
        if len(plugin.source.transports) == 1:
            for _ in range(100):
                transport.push(quote(A))
        return [quote(symbol) for symbol in wanted]

    plugin.source.answer = flood
    stream = plugin.subscribe(A)
    assert stream.end_code() == grpc.StatusCode.DATA_LOSS
    assert plugin.source.transports[0].closed.wait(10)
    plugin.subscribe(A).until_live(A)


def test_a_caller_that_stops_reading_does_not_keep_a_worker(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin(timing={"send_release": 0.2, "queue_limit": 1_000_000})
    # 单独的通道并关掉窗口自动扩张：流控窗口固定为 64 KiB，各平台一致。
    channel = grpc.insecure_channel(plugin.runtime.endpoint, options=[("grpc.http2.bdp_probe", 0)])
    old = Stream(realtime_pb2_grpc.RealtimeServiceStub(channel), A)
    old.until_live(A)
    link = plugin.source.transports[0]
    for _ in range(100):  # 约 1.5 MB，远超过窗口，处理函数卡在发送上
        link.push(*[quote(A) for _ in range(200)])
    feed = plugin.service._current  # pyright: ignore[reportPrivateUsage]
    assert feed is not None
    sizes: list[int] = []

    def stuck() -> bool:
        sizes.append(len(feed._queue))  # pyright: ignore[reportPrivateUsage]
        return link.pushes.empty() and len(sizes) > 40 and sizes[-1] > 0 and len(set(sizes[-40:])) == 1

    eventually(stuck, "发送阻塞")
    assert plugin.free_streams() == 3
    new = plugin.subscribe(B)
    new.until_live(B)
    # 旧流一直没有读：时限过后 RPC 被取消，只剩新流占着处理函数。
    eventually(lambda: plugin.free_streams() == 3, "旧处理函数释放")
    assert old.end_code() == grpc.StatusCode.CANCELLED
    channel.close()


# -- GetIntradayBars ----------------------------------------------------------------------------------


def fixed_bars(*items: Bar) -> Callable[[FakeTransport, int, int], list[Bar]]:
    """来源只有这些 K 线：start 从最新一根往前数，页内按时间升序。"""

    def page(transport: FakeTransport, start: int, count: int) -> list[Bar]:
        end = len(items) - start
        return list(items[max(0, end - count) : end]) if end > 0 else []

    return page


def test_bars_are_converted(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin()
    plugin.source.bars = fixed_bars(bar(TODAY, "09:31", price=10_500, volume=12_345.0))
    response = plugin.bars()
    (only,) = response.bars
    assert (only.close_price_e4, only.volume) == (105_100, 12_345)
    assert only.start_time_ns == NOW_NS - 30 * 60 * 1_000_000_000
    assert NOW_NS < response.as_of_ns <= NOW_NS + 10
    assert plugin.source.bar_requests[0][1:] == ("sh600000", 0, 800)


@pytest.mark.parametrize(
    ("source", "day", "expected"),
    [
        ([], TODAY, "empty"),
        ([], EARLIER, grpc.StatusCode.NOT_FOUND),
        ([bar(EARLIER, "15:00")], TODAY, grpc.StatusCode.NOT_FOUND),
        (None, TODAY, grpc.StatusCode.UNAVAILABLE),
        ([bar(EARLIER, "15:00"), bar(TODAY, "09:31")], TODAY, "one"),
        ([bar(EARLIER, "15:00"), bar(TODAY, "09:31")], EARLIER, "one"),
        ([bar(TODAY, "12:00")], TODAY, grpc.StatusCode.INTERNAL),
    ],
    ids=[
        "当天明确没有",
        "更早日期没有",
        "只有别的日期",
        "说不清的空",
        "混有两天取当天",
        "混有两天取前一天",
        "内容不合格",
    ],
)
def test_empty_and_missing_bars(
    make_plugin: Callable[..., Plugin], enabled: None, source: list[Bar] | None, day: str, expected: object
) -> None:
    plugin = make_plugin()
    plugin.source.bars = (lambda t, s, c: None) if source is None else fixed_bars(*source)
    if isinstance(expected, grpc.StatusCode):
        assert plugin.bars_code(day=day) == expected
    else:
        response = plugin.bars(day=day)
        assert response.as_of_ns > NOW_NS
        assert len(response.bars) == (0 if expected == "empty" else 1)
        for item in response.bars:
            assert datetime.fromtimestamp(item.start_time_ns / 1e9, SHANGHAI).date().isoformat() == day
    # 只有“说不清”算服务器失败：之后换到下一个服务器。
    plugin.source.bars = fixed_bars()
    plugin.bars()
    moved = expected == grpc.StatusCode.UNAVAILABLE
    assert plugin.bar_hosts()[-1] == HOSTS[2 if moved else 1]


def test_paging_collects_the_whole_day(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin(query={"page_size": 2})
    plugin.source.bars = fixed_bars(
        bar(EARLIER, "09:31"), bar(EARLIER, "09:32"), bar(EARLIER, "09:33"), bar(TODAY, "09:31"), bar(TODAY, "09:32")
    )
    assert len(plugin.bars(day=EARLIER).bars) == 3
    # 最早那一页之后还要再问一次，拿到空页才知道来源给完了。
    assert [start for _, _, start, _ in plugin.source.bar_requests] == [0, 2, 4, 5]
    assert len(plugin.bars().bars) == 2


def test_too_many_pages_is_internal(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin(query={"page_size": 1, "max_pages": 2})
    plugin.source.bars = fixed_bars(*[bar(EARLIER, f"09:{minute}") for minute in (31, 32, 33)])
    assert plugin.bars_code(day=EARLIER) == grpc.StatusCode.INTERNAL


@pytest.mark.parametrize(
    ("symbol", "day"),
    [("600000", TODAY), (A, "20300102"), (A, "2030-1-2"), (A, "2030-01-03")],
    ids=["代码", "日期写法", "日期缺零", "晚于当天"],
)
def test_bad_query_arguments_never_reach_the_source(
    make_plugin: Callable[..., Plugin], enabled: None, symbol: str, day: str
) -> None:
    plugin = make_plugin()
    assert plugin.bars_code(symbol, day) == grpc.StatusCode.INVALID_ARGUMENT
    assert plugin.source.transports == [] and plugin.loads == []


@pytest.mark.parametrize("failure", ["connect", "query"])
def test_a_dead_first_server_is_skipped_on_the_next_call(
    make_plugin: Callable[..., Plugin], enabled: None, failure: str
) -> None:
    plugin = make_plugin()
    dead = {HOSTS[1]}  # 查询连接从清单第二个开始

    def connect(transport: FakeTransport) -> None:
        if failure == "connect" and transport.host in dead:
            raise OSError("refused")

    def bars(transport: FakeTransport, start: int, count: int) -> list[Bar]:
        if failure == "query" and transport.host in dead:
            raise OSError("broken")
        return []

    plugin.source.on_connect, plugin.source.bars = connect, bars
    assert plugin.bars_code() == grpc.StatusCode.UNAVAILABLE
    plugin.bars()
    plugin.bars()
    assert plugin.source.connect_hosts == [HOSTS[1], HOSTS[2]]
    # 走到清单末尾后回到开头。
    dead.update({HOSTS[2], HOSTS[3]})
    plugin.source.transports[-1].drop()
    assert plugin.bars_code() == grpc.StatusCode.UNAVAILABLE
    plugin.bars()
    assert plugin.source.connect_hosts[2:] == [HOSTS[3], HOSTS[0]]


def test_a_stale_reused_connection_is_retried_once_on_the_next_server(
    make_plugin: Callable[..., Plugin], enabled: None
) -> None:
    plugin = make_plugin()
    first = plugin.bars()

    def bars(transport: FakeTransport, start: int, count: int) -> list[Bar]:
        if transport.host == HOSTS[1]:
            plugin.source.bars = fixed_bars()
            raise OSError("reset")
        return []

    plugin.source.bars = bars
    second = plugin.bars()
    assert plugin.source.connect_hosts == [HOSTS[1], HOSTS[2]]
    # 第二次调用取了三回时刻：当天日期、第一次尝试、重试时重新取的 as_of。
    assert second.as_of_ns - first.as_of_ns == 3


def test_an_idle_disconnect_is_only_handled_by_the_next_call(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin()
    plugin.bars()
    plugin.source.transports[0].drop()
    time.sleep(0.1)
    assert len(plugin.source.transports) == 1  # 不在后台重连
    plugin.bars()
    assert plugin.source.connect_hosts == [HOSTS[1], HOSTS[2]]


def test_the_idle_connection_is_closed_and_the_server_kept(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin(query={"idle_close": 0.1})
    plugin.bars()
    assert plugin.source.transports[0].closed.wait(5)
    plugin.bars()
    assert plugin.source.connect_hosts == [HOSTS[1], HOSTS[1]]


@pytest.mark.parametrize("stage", ["connect", "query"])
def test_a_slow_server_times_out_and_is_skipped(make_plugin: Callable[..., Plugin], enabled: None, stage: str) -> None:
    plugin = make_plugin(query={"connect_timeout": 0.5, "query_timeout": 0.5})
    release = threading.Event()

    def hang() -> None:
        if plugin.source.connect_hosts[-1] == HOSTS[1]:
            release.wait(10)

    def bars(transport: FakeTransport, start: int, count: int) -> list[Bar]:
        hang()
        return []

    if stage == "connect":
        plugin.source.on_connect = lambda transport: hang()
    else:
        plugin.source.bars = bars
    try:
        assert plugin.bars_code() == grpc.StatusCode.UNAVAILABLE
        plugin.bars()
        assert plugin.source.connect_hosts == [HOSTS[1], HOSTS[2]]
    finally:
        release.set()


def test_queries_queue_up_to_four_and_cancelling_returns_at_once(
    make_plugin: Callable[..., Plugin], enabled: None
) -> None:
    plugin = make_plugin()
    asked, release = threading.Event(), threading.Event()

    def bars(transport: FakeTransport, start: int, count: int) -> list[Bar]:
        asked.set()
        release.wait(10)
        return []

    plugin.source.bars = bars
    try:
        running = plugin.start_bars()
        assert asked.wait(5)
        queued = [plugin.start_bars() for _ in range(3)]
        eventually(lambda: plugin.admitted() == 4, "排队")
        assert plugin.bars_code() == grpc.StatusCode.UNAVAILABLE
        queued[0].cancel()
        eventually(lambda: plugin.admitted() == 3, "排队中取消")
        running.cancel()  # 查询还卡在库里：处理函数立即返回，这个连接不再复用
        eventually(lambda: plugin.source.transports[0].closed.is_set(), "连接关闭")
        release.set()
        for future in queued[1:]:
            assert list(future.result().bars) == []
        # 取消的两个请求：排队的没有发出；位置不变。
        assert plugin.bar_hosts() == [HOSTS[1]] * 3
        assert plugin.admitted() == 0
    finally:
        release.set()


def test_cancelling_does_not_wait_for_a_stuck_close(make_plugin: Callable[..., Plugin], enabled: None) -> None:
    plugin = make_plugin()
    asked, release, closing = threading.Event(), threading.Event(), threading.Event()

    def connect(transport: FakeTransport) -> None:
        def stuck() -> None:
            closing.set()
            release.wait(10)

        transport.close = stuck

    def bars(transport: FakeTransport, start: int, count: int) -> list[Bar]:
        asked.set()
        release.wait(10)
        return []

    plugin.source.on_connect, plugin.source.bars = connect, bars
    try:
        running = plugin.start_bars()
        assert asked.wait(5)
        started = time.monotonic()
        running.cancel()
        assert closing.wait(5)
        eventually(lambda: plugin.admitted() == 0, "处理函数返回")
        assert time.monotonic() - started < 2
    finally:
        release.set()


# -- 清单、库与子进程 ---------------------------------------------------------------------------------


def test_manifest_matches_the_plugin() -> None:
    manifest = tomllib.loads((PLUGIN_ROOT / "duohelm.toml").read_text(encoding="utf-8"))
    assert manifest["plugin"]["id"] == PLUGIN_INFO.plugin_id
    assert manifest["plugin"]["version"] == PLUGIN_INFO.plugin_version
    assert manifest["plugin"]["contracts"] == [f"{name} ^1.0" for name in PLUGIN_INFO.contract_versions]
    assert manifest["permissions"]["network"] == [f"tcp://{server}" for server in SERVERS]
    assert 6 <= len(set(SERVERS)) <= 10
    check_manifest()


def test_library_check(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    assert main(FakeSource().import_module) == 0
    changed = tmp_path / "duohelm.toml"
    changed.write_text('[permissions]\nnetwork = ["tcp://127.0.0.1:1"]\n', encoding="utf-8")
    assert main(FakeSource().import_module, changed) == 1
    source = FakeSource()
    del source.modules["eltdx.protocol.commands"].command_code
    assert main(source.import_module) == 1
    assert "command_code" in capsys.readouterr().err
    # 超过 100 个代码时插件靠记录标记挑代码：库换了记录布局，检查要能发现。
    source = FakeSource()

    def parse_nothing(command: int, data: bytes, payload: dict[str, Any]) -> object:
        return []

    source.modules["eltdx.transport.native"].native_module = lambda: SimpleNamespace(
        parse_command_response=parse_nothing
    )
    assert main(source.import_module) == 1
    assert "解析入口" in capsys.readouterr().err
    assert main(lambda name: (_ for _ in ()).throw(ImportError(name))) == 1
    assert capsys.readouterr().err.count("uv sync --frozen --directory plugins/eltdx") == 1


@pytest.mark.parametrize("missing", ["sdk_bars", "poll_push", "diagnostics"])
def test_a_missing_part_is_reported(missing: str) -> None:
    source = FakeSource()
    setattr(source.transport_class, missing, None)
    with pytest.raises(LibraryError, match=missing):
        load_library(source.import_module)


@pytest.mark.parametrize("error", [ImportError("No module named 'eltdx'"), OSError("DLL load failed")])
def test_both_rpcs_name_the_install_command_when_eltdx_cannot_be_imported(
    make_plugin: Callable[..., Plugin], enabled: None, error: Exception
) -> None:
    def missing(name: str) -> Any:
        raise error

    plugin = make_plugin(load=lambda: load_library(missing))
    for action in (lambda: plugin.subscribe(A).read(), plugin.bars):
        with pytest.raises(grpc.RpcError) as info:
            action()
        assert isinstance(info.value, grpc.Call)
        assert info.value.code() == grpc.StatusCode.INTERNAL
        assert (info.value.details() or "").count("uv sync --frozen --directory plugins/eltdx") == 1
    assert plugin.healthy()


class Process:
    """真实子进程：`python -m duohelm_eltdx`，可带写到临时目录的假 eltdx 包。"""

    def __init__(self, work: Path, *, fake: bool, **extra: str) -> None:
        self.marker = work / "marker"
        path = [str(PLUGIN_ROOT)]
        if fake:
            write_package(work / "package")
            path += [str(work / "package"), str(TESTS)]
        env = {k: v for k, v in os.environ.items() if not k.startswith("ELTDX_")}
        env.update(
            {
                "PYTHONPATH": os.pathsep.join(path),
                "PYTHONDONTWRITEBYTECODE": "1",
                ENV_MARKER: str(self.marker),
                ENV_TRANSPORT: "tcp",
                ENV_ENDPOINT: "127.0.0.1:0",
                ENV_READY_FILE: str(work / "ready"),
                ENV_SESSION_TOKEN: TOKEN,
            }
            | extra
        )
        self.proc = subprocess.Popen(
            [sys.executable, "-m", "duohelm_eltdx"],
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        ready = work / "ready"
        deadline = time.monotonic() + 30
        while not ready.exists():
            assert self.proc.poll() is None and time.monotonic() < deadline, "插件没有就绪"
            time.sleep(0.02)
        self.channel = grpc.insecure_channel(ready.read_text(encoding="utf-8").strip())
        self.stub: Any = realtime_pb2_grpc.RealtimeServiceStub(self.channel)
        self.life: Any = lifecycle_pb2_grpc.PluginLifecycleStub(self.channel)

    def marks(self) -> list[str]:
        return self.marker.read_text(encoding="utf-8").split() if self.marker.exists() else []

    def shake(self) -> None:
        request = lifecycle_pb2.HandshakeRequest(contract_version="duohelm.plugin.v1", kernel_version="0.0.1")
        assert self.life.Handshake(request, metadata=AUTH, timeout=10).plugin_id == PLUGIN_INFO.plugin_id
        assert self.life.Health(lifecycle_pb2.HealthRequest(), metadata=AUTH, timeout=10).ready

    def errors(self) -> list[tuple[grpc.StatusCode, str]]:
        """两个 RPC 各调一次，返回错误码与说明。"""
        result: list[tuple[grpc.StatusCode, str]] = []
        request = realtime_pb2.GetIntradayBarsRequest(symbol=A, trade_date="2020-01-02")
        for action in (
            lambda: next(Stream(self.stub, A).call),
            lambda: self.stub.GetIntradayBars(request, metadata=AUTH, timeout=15),
        ):
            with pytest.raises(grpc.RpcError) as info:
                action()
            assert isinstance(info.value, grpc.Call)
            result.append((info.value.code(), info.value.details() or ""))
        return result

    def shutdown(self) -> None:
        self.life.Shutdown(lifecycle_pb2.ShutdownRequest(grace_period_ms=1000), metadata=AUTH, timeout=10)
        assert self.proc.wait(timeout=10) == 0

    def close(self) -> None:
        self.channel.close()
        if self.proc.poll() is None:
            self.proc.kill()
        self.proc.wait(timeout=10)


@pytest.fixture
def spawn(tmp_path: Path) -> Iterator[Callable[..., Process]]:
    processes: list[Process] = []

    def make(*, fake: bool = True, **extra: str) -> Process:
        work = tmp_path / f"process-{len(processes)}"
        work.mkdir()
        processes.append(Process(work, fake=fake, **extra))
        return processes[-1]

    yield make
    for process in processes:
        process.close()


def test_a_real_process_does_not_import_eltdx_while_closed(spawn: Callable[..., Process]) -> None:
    closed = spawn()
    closed.shake()
    for code, details in closed.errors():
        assert code == grpc.StatusCode.INTERNAL and "#221" in details
    assert closed.marks() == []
    # 对照：同一个假包在开关打开时确实被导入、确实建连。
    opened = spawn(**{SWITCH: "1"})
    next(Stream(opened.stub, A).call)
    eventually(lambda: {"import", "connect"} <= set(opened.marks()), "导入与建连标记")
    closed.shutdown()
    opened.shutdown()


def test_a_real_process_without_eltdx_serves_health_and_names_the_install_command(
    spawn: Callable[..., Process],
) -> None:
    process = spawn(fake=False, **{SWITCH: "1"})
    process.shake()
    for code, details in process.errors():
        assert code == grpc.StatusCode.INTERNAL and "uv sync --frozen --directory plugins/eltdx" in details
    process.shake()
    process.shutdown()


@pytest.mark.parametrize("busy", ["stream", "query"])
def test_a_real_process_shuts_down_in_time(spawn: Callable[..., Process], busy: str) -> None:
    process = spawn(**{SWITCH: "1", ENV_HANG: "bars"})
    if busy == "stream":
        stream = Stream(process.stub, A)
        stream.until_live(A)
    else:
        request = realtime_pb2.GetIntradayBarsRequest(symbol=A, trade_date="2020-01-02")
        pending = process.stub.GetIntradayBars.future(request, metadata=AUTH, timeout=60)  # 引用不能丢，否则 RPC 被取消
        eventually(lambda: "bars" in process.marks(), "查询进行中")
        assert not pending.done()
    process.shutdown()
