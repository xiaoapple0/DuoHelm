"""四个 RPC、串行与排队、错误与空结果、清单一致、库检查，以及真实子进程启停。"""

from __future__ import annotations

import os
import subprocess
import sys
import time
import tomllib
from collections.abc import Iterator
from pathlib import Path
from typing import Any

import grpc
import pytest
from baostock_fake import CLOSE, HANG, PER_PAGE, FakeBaostock, Server, error, serving
from duohelm.marketdata.history.v1 import history_pb2, history_pb2_grpc
from duohelm.plugin.v1 import lifecycle_pb2, lifecycle_pb2_grpc

from duohelm_baostock import convert, service
from duohelm_baostock.library import LibraryError, check_manifest, load_library, main
from duohelm_baostock.service import PLUGIN_INFO, register
from duohelm_baostock.session import MAX_ADMITTED, Session
from duohelm_sdk import PluginEnv, PluginRuntime
from duohelm_sdk.env import ENV_ENDPOINT, ENV_READY_FILE, ENV_SESSION_TOKEN, ENV_TRANSPORT

TOKEN = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"  # bytes(range(32)) 的 Base64URL
AUTH = (("authorization", "Bearer " + TOKEN),)
PLUGIN_ROOT = Path(__file__).resolve().parents[1]
SYMBOL, CODE = "600000.SH", "sh.600000"
DAYS = [f"2030-01-{day:02d}" for day in range(2, 7)]

DAILY_ROWS = [[day, CODE, "10", "11", "9", "10.5", "100", "1"] for day in DAYS]
MINUTE_ROWS = [
    [DAYS[0], DAYS[0].replace("-", "") + end + "00000", CODE, "10", "11", "9", "10.5", "100"]
    for end in ("0935", "0940", "0945", "0950")
]
FACTOR_ROWS = [[CODE, day, "0.5", "1.25", "1.25"] for day in DAYS[:2]]
CALENDAR_ROWS = [[day, "1"] for day in DAYS]
CSI300_ROWS = [["2030-01-05", f"sh.6{i:05d}", "名称"] for i in range(300)]

DAILY_QUERY = "query_history_k_data_plus_d"
MINUTE_QUERY = "query_history_k_data_plus_5"


@pytest.fixture
def server() -> Iterator[Server]:
    with serving() as running:
        running.tables = {
            DAILY_QUERY: (convert.DAILY_FIELDS, DAILY_ROWS),
            MINUTE_QUERY: (convert.FIVE_MINUTE_FIELDS, MINUTE_ROWS),
            "query_adjust_factor": (convert.FACTOR_FIELDS, FACTOR_ROWS),
            "query_trade_dates": (convert.CALENDAR_FIELDS, CALENDAR_ROWS),
            "query_hs300_stocks": (convert.CONSTITUENT_FIELDS, CSI300_ROWS),
        }
        yield running


@pytest.fixture
def session(server: Server) -> Iterator[Session]:
    current = Session(FakeBaostock(server).load, connect_timeout=10, response_timeout=10, poll_interval=0.02)
    yield current
    current.close()


@pytest.fixture
def channel(session: Session, tmp_path: Path) -> Iterator[grpc.Channel]:
    env = PluginEnv(transport="tcp", endpoint="127.0.0.1:0", ready_file=str(tmp_path / "ready"), token=TOKEN)
    runtime = PluginRuntime(PLUGIN_INFO, [register(session)], env, default_grace_seconds=1.0)
    runtime.start()
    with grpc.insecure_channel(runtime.endpoint) as ch:
        yield ch
    runtime.request_shutdown(0)
    runtime.stop()


@pytest.fixture
def history(channel: grpc.Channel) -> Any:
    return history_pb2_grpc.HistoryServiceStub(channel)


def bars_request(**changes: Any) -> history_pb2.ListBarsRequest:
    values: dict[str, Any] = {
        "symbol": SYMBOL,
        "interval": history_pb2.BAR_INTERVAL_DAY,
        "start_date": DAYS[0],
        "end_date": DAYS[-1],
        "max_upstream_requests": 20,
    }
    return history_pb2.ListBarsRequest(**(values | changes))


def factors_request(**changes: Any) -> history_pb2.ListAdjustFactorsRequest:
    values: dict[str, Any] = {
        "symbol": SYMBOL,
        "start_date": DAYS[0],
        "end_date": DAYS[-1],
        "max_upstream_requests": 20,
    }
    return history_pb2.ListAdjustFactorsRequest(**(values | changes))


def calendar_request(max_requests: int = 20) -> history_pb2.ListCalendarDaysRequest:
    return history_pb2.ListCalendarDaysRequest(
        start_date=DAYS[0], end_date=DAYS[-1], max_upstream_requests=max_requests
    )


def csi300_request() -> history_pb2.ListIndexConstituentsRequest:
    return history_pb2.ListIndexConstituentsRequest(index=history_pb2.INDEX_CSI300, max_upstream_requests=200)


def call(method: Any, request: Any, timeout: float = 15) -> Any:
    return method(request, metadata=AUTH, timeout=timeout)


def start(method: Any, request: Any) -> Any:
    return method.future(request, metadata=AUTH, timeout=30)


def code_of(method: Any, request: Any) -> grpc.StatusCode:
    with pytest.raises(grpc.RpcError) as info:
        call(method, request)
    assert isinstance(info.value, grpc.Call)
    return info.value.code()


def four_methods(history: Any) -> list[tuple[Any, Any]]:
    return [
        (history.ListBars, bars_request()),
        (history.ListAdjustFactors, factors_request()),
        (history.ListCalendarDays, calendar_request()),
        (history.ListIndexConstituents, csi300_request()),
    ]


# -- 四个方法 -----------------------------------------------------------------------------------------


def test_daily_bars_report_the_requests_actually_sent(history: Any, server: Server) -> None:
    response = call(history.ListBars, bars_request())
    assert [b.trade_date for b in response.bars] == DAYS
    assert response.bars[0].close_price_e4 == 105000
    assert response.upstream_requests == len(server.requests) == 3  # 登录 + 两页
    assert server.requests[1]["args"] == [CODE, ",".join(convert.DAILY_FIELDS), DAYS[0], DAYS[-1], "3"]


def test_five_minute_bars(history: Any, server: Server) -> None:
    response = call(history.ListBars, bars_request(interval=history_pb2.BAR_INTERVAL_FIVE_MINUTES))
    assert len(response.bars) == 4 and all(b.HasField("start_time_ns") for b in response.bars)
    assert response.upstream_requests == len(server.requests) == 3
    assert server.requests[1]["method"] == MINUTE_QUERY


def test_adjust_factors_calendar_and_constituents(history: Any, server: Server) -> None:
    factors = call(history.ListAdjustFactors, factors_request())
    assert [(f.ex_date, f.back_factor_e8) for f in factors.factors] == [(d, 125_000_000) for d in DAYS[:2]]
    assert factors.upstream_requests == len(server.requests) == 2

    before = len(server.requests)
    calendar = call(history.ListCalendarDays, calendar_request())
    assert [d.date for d in calendar.days] == DAYS and all(d.is_trading_day for d in calendar.days)
    assert calendar.upstream_requests == len(server.requests) - before == 2

    before = len(server.requests)
    members = call(history.ListIndexConstituents, csi300_request())
    assert (len(members.symbols), members.symbols[0], members.update_date) == (300, "600000.SH", "2030-01-05")
    assert members.upstream_requests == len(server.requests) - before == 300 // PER_PAGE + 1


def test_cap_returns_resource_exhausted_without_partial_data(history: Any, server: Server) -> None:
    assert code_of(history.ListBars, bars_request(max_upstream_requests=2)) == grpc.StatusCode.RESOURCE_EXHAUSTED
    assert len(server.requests) == 2


@pytest.mark.parametrize(
    "request_message",
    [
        bars_request(max_upstream_requests=0),
        bars_request(max_upstream_requests=-1),
        bars_request(symbol="000001.SH"),
        bars_request(interval=history_pb2.BAR_INTERVAL_UNSPECIFIED),
        bars_request(start_date="20300102"),
        bars_request(start_date=DAYS[-1], end_date=DAYS[0]),
        bars_request(start_date="2030-01-01", end_date="2031-01-02"),
    ],
    ids=["上限为零", "上限为负", "指数", "周期", "日期写法", "起止颠倒", "超过366天"],
)
def test_bad_bar_arguments_never_reach_the_source(
    history: Any, server: Server, request_message: history_pb2.ListBarsRequest
) -> None:
    assert code_of(history.ListBars, request_message) == grpc.StatusCode.INVALID_ARGUMENT
    assert server.requests == []


def test_other_bad_arguments(history: Any, server: Server) -> None:
    for method, request in (
        (history.ListAdjustFactors, factors_request(symbol="399001.SZ")),
        (history.ListAdjustFactors, factors_request(start_date="")),
        (history.ListAdjustFactors, factors_request(max_upstream_requests=0)),
        (history.ListCalendarDays, calendar_request(0)),
        (history.ListIndexConstituents, history_pb2.ListIndexConstituentsRequest(max_upstream_requests=5)),
    ):
        assert code_of(method, request) == grpc.StatusCode.INVALID_ARGUMENT
    assert server.requests == []


def test_366_days_and_unlimited_factor_span_are_accepted(history: Any) -> None:
    assert call(history.ListBars, bars_request(start_date="2030-01-01", end_date="2031-01-01")).bars
    assert call(history.ListAdjustFactors, factors_request(start_date="1990-01-01")).factors


@pytest.mark.parametrize("symbol", ["510300.SH", "159915.SZ"])
def test_etf_bars_are_open_and_factors_are_refused(history: Any, server: Server, symbol: str) -> None:
    assert code_of(history.ListAdjustFactors, factors_request(symbol=symbol)) == grpc.StatusCode.INVALID_ARGUMENT
    assert server.requests == []
    code = convert.source_code(symbol)
    server.tables[DAILY_QUERY] = (convert.DAILY_FIELDS, [[DAYS[0], code, "4", "4", "4", "4", "1", "1"]])
    server.tables[MINUTE_QUERY] = (convert.FIVE_MINUTE_FIELDS, [[*row[:2], code, *row[3:]] for row in MINUTE_ROWS])
    assert call(history.ListBars, bars_request(symbol=symbol)).bars
    five = bars_request(symbol=symbol, interval=history_pb2.BAR_INTERVAL_FIVE_MINUTES)
    assert call(history.ListBars, five).bars


@pytest.mark.parametrize("symbol", ["000001.SZ", "300059.SZ"])
def test_shenzhen_stock_factors_are_refused_without_touching_the_source(
    history: Any, server: Server, symbol: str
) -> None:
    assert code_of(history.ListAdjustFactors, factors_request(symbol=symbol)) == grpc.StatusCode.INVALID_ARGUMENT
    assert server.requests == []
    # 只关复权因子，日线照常开放。
    code = convert.source_code(symbol)
    server.tables[DAILY_QUERY] = (convert.DAILY_FIELDS, [[DAYS[0], code, "4", "4", "4", "4", "1", "1"]])
    assert call(history.ListBars, bars_request(symbol=symbol)).bars


@pytest.mark.parametrize("symbol", ["510300.SH", "159915.SZ"])
def test_unverified_etf_queries_are_refused_without_touching_the_source(
    history: Any, server: Server, symbol: str, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(service, "ETF_SUPPORTED", frozenset[str]())
    for method, request in (
        (history.ListBars, bars_request(symbol=symbol)),
        (history.ListBars, bars_request(symbol=symbol, interval=history_pb2.BAR_INTERVAL_FIVE_MINUTES)),
        (history.ListAdjustFactors, factors_request(symbol=symbol)),
    ):
        assert code_of(method, request) == grpc.StatusCode.INVALID_ARGUMENT
    assert server.requests == []


def test_etf_queries_are_opened_one_by_one(history: Any, server: Server, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(service, "ETF_SUPPORTED", frozenset({service.DAILY}))
    server.tables[DAILY_QUERY] = (convert.DAILY_FIELDS, [[DAYS[0], "sh.510300", "4", "4", "4", "4", "1", "1"]])
    assert call(history.ListBars, bars_request(symbol="510300.SH")).bars
    five = bars_request(symbol="510300.SH", interval=history_pb2.BAR_INTERVAL_FIVE_MINUTES)
    assert code_of(history.ListBars, five) == grpc.StatusCode.INVALID_ARGUMENT


# -- 空结果与错误 -------------------------------------------------------------------------------------


def test_successful_empty_results(history: Any, server: Server) -> None:
    for name, (fields, _) in list(server.tables.items()):
        server.tables[name] = (fields, [])
    assert list(call(history.ListBars, bars_request()).bars) == []
    assert list(call(history.ListAdjustFactors, factors_request()).factors) == []
    assert list(call(history.ListCalendarDays, calendar_request()).days) == []
    # 沪深 300 名单不允许为空。
    assert code_of(history.ListIndexConstituents, csi300_request()) == grpc.StatusCode.INTERNAL


@pytest.mark.parametrize(
    ("interval", "query", "rows"),
    [
        (history_pb2.BAR_INTERVAL_DAY, DAILY_QUERY, [[day, CODE, "", "", "", "", "", "0"] for day in DAYS]),
        (
            history_pb2.BAR_INTERVAL_FIVE_MINUTES,
            MINUTE_QUERY,
            [[*row[:3], "0", "0", "0", "0", "0"] for row in MINUTE_ROWS],
        ),
    ],
    ids=["日线", "5分钟线"],
)
def test_a_fully_suspended_range_is_an_empty_success(
    history: Any, server: Server, interval: Any, query: str, rows: list[list[str]]
) -> None:
    server.tables[query] = (server.tables[query][0], rows)
    response = call(history.ListBars, bars_request(interval=interval))
    assert list(response.bars) == []
    assert response.upstream_requests == len(server.requests) == 3


@pytest.mark.parametrize("method", range(4), ids=["K线", "复权因子", "日历", "成分股"])
def test_source_errors_never_look_like_empty_results(history: Any, server: Server, method: int) -> None:
    target, request = four_methods(history)[method]
    server.script = [None, error("10002001")]
    assert code_of(target, request) == grpc.StatusCode.UNAVAILABLE
    server.script = [error("10001011")]
    assert code_of(target, request) == grpc.StatusCode.INTERNAL
    server.script = [CLOSE]
    assert code_of(target, request) == grpc.StatusCode.UNAVAILABLE


def test_bad_content_is_internal(history: Any, server: Server) -> None:
    # 停牌行的代码不对：是 INTERNAL，不是空结果。
    server.tables[DAILY_QUERY] = (convert.DAILY_FIELDS, [[DAYS[0], "sz.000001", "", "", "", "", "", "0"]])
    assert code_of(history.ListBars, bars_request()) == grpc.StatusCode.INTERNAL


def test_failures_log_the_request_count(history: Any, server: Server, caplog: pytest.LogCaptureFixture) -> None:
    assert code_of(history.ListBars, bars_request(max_upstream_requests=2)) == grpc.StatusCode.RESOURCE_EXHAUSTED
    server.tables[DAILY_QUERY] = (["x"], [])
    assert code_of(history.ListBars, bars_request()) == grpc.StatusCode.INTERNAL
    logged = [r.getMessage() for r in caplog.records if r.name == "duohelm_baostock"]
    assert "code=RESOURCE_EXHAUSTED upstream_requests=2" in logged[0]
    assert "code=INTERNAL upstream_requests=1" in logged[1]


# -- 串行与排队 ---------------------------------------------------------------------------------------


def test_concurrent_calls_never_overlap_at_the_source(history: Any, server: Server) -> None:
    server.reply_delay = 0.03
    futures = [start(history.ListCalendarDays, calendar_request()) for _ in range(MAX_ADMITTED)]
    assert [len(f.result().days) for f in futures] == [len(DAYS)] * MAX_ADMITTED
    assert server.max_outstanding == 1


def _wait_for_free_slots(session: Session, expected: int) -> None:
    slots: Any = session._slots  # pyright: ignore[reportPrivateUsage]
    deadline = time.monotonic() + 10
    while slots._value != expected:
        assert time.monotonic() < deadline, f"空位应为 {expected}，实际 {slots._value}"
        time.sleep(0.01)


def test_queue_limit_health_and_cancel_while_queued(
    channel: grpc.Channel, history: Any, server: Server, session: Session
) -> None:
    server.script = [HANG]
    running = start(history.ListCalendarDays, calendar_request())
    server.wait_requests(1)
    queued = [start(history.ListCalendarDays, calendar_request()) for _ in range(MAX_ADMITTED - 1)]
    _wait_for_free_slots(session, 0)

    assert code_of(history.ListCalendarDays, calendar_request()) == grpc.StatusCode.UNAVAILABLE
    lifecycle: Any = lifecycle_pb2_grpc.PluginLifecycleStub(channel)
    assert lifecycle.Health(lifecycle_pb2.HealthRequest(), metadata=AUTH, timeout=5).ready
    for future in queued:
        future.cancel()
    _wait_for_free_slots(session, MAX_ADMITTED - 1)
    assert len(server.requests) == 1
    # 取消卡住的调用后，下一个调用照常执行。
    running.cancel()
    assert call(history.ListCalendarDays, calendar_request()).days
    assert server.methods() == ["login", "login", "query_trade_dates", "query_trade_dates"]


# -- 清单、库检查、真实子进程 -------------------------------------------------------------------------


def test_plugin_info_matches_the_manifest() -> None:
    manifest = tomllib.loads((PLUGIN_ROOT / "duohelm.toml").read_text(encoding="utf-8"))["plugin"]
    assert PLUGIN_INFO.plugin_id == manifest["id"]
    assert PLUGIN_INFO.plugin_version == manifest["version"]
    assert manifest["entrypoint"] == "duohelm_baostock"
    declared = dict(entry.split(" ^") for entry in manifest["contracts"])
    assert {name: f"{version}.0" for name, version in declared.items()} == dict(PLUGIN_INFO.contract_versions)


def test_library_check(server: Server, tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    fake = FakeBaostock(server)
    manifest = tmp_path / "duohelm.toml"
    manifest.write_text(f'[permissions]\nnetwork = ["tcp://127.0.0.1:{server.port}"]\n', encoding="utf-8")
    assert main(fake.load, manifest) == 0
    assert main(fake.load, PLUGIN_ROOT / "duohelm.toml") == 1  # 地址与清单不一致
    assert "permissions.network" in capsys.readouterr().err
    with pytest.raises(LibraryError):
        check_manifest(fake.load(), PLUGIN_ROOT / "duohelm.toml")


@pytest.mark.parametrize(
    ("module", "name"),
    [
        ("baostock", "query_trade_dates"),
        ("baostock.util.socketutil", "SocketUtil"),
        ("baostock.util.socketutil", "send_msg"),
        ("baostock.common.contants", "BAOSTOCK_PER_PAGE_COUNT"),
        ("baostock.common.contants", "BSERR_NO_LOGIN"),
        ("baostock.data.resultset", "ResultData"),
    ],
)
def test_library_check_fails_when_something_is_missing(server: Server, module: str, name: str) -> None:
    fake = FakeBaostock(server)
    delattr(fake.modules[module], name)
    with pytest.raises(LibraryError, match=name):
        load_library(fake.modules.__getitem__)


def test_library_check_prints_under_a_non_utf8_console() -> None:
    # 用子进程强制 cp1252（Windows CI 接管道时的默认编码）；假库缺属性，走打印中文的失败分支。
    env = dict(os.environ)
    env.update({"PYTHONIOENCODING": "cp1252", "PYTHONDONTWRITEBYTECODE": "1", "PYTHONPATH": str(PLUGIN_ROOT)})
    script = "import sys; from duohelm_baostock.library import main; sys.exit(main(lambda: __import__('missing_lib')))"
    proc = subprocess.run([sys.executable, "-c", script], env=env, capture_output=True, timeout=60, check=False)
    assert proc.returncode == 1
    assert "baostock 检查失败" in proc.stderr.decode("utf-8")


def test_library_check_fails_on_a_changed_signature(server: Server) -> None:
    fake = FakeBaostock(server)

    def shorter(start_date: str) -> None:
        return None

    fake.modules["baostock"].query_trade_dates = shorter
    with pytest.raises(LibraryError, match="query_trade_dates"):
        fake.load()


def test_subprocess_starts_and_stops_without_importing_baostock(tmp_path: Path) -> None:
    marker = tmp_path / "imported"
    stub = tmp_path / "stub" / "baostock"
    stub.mkdir(parents=True)
    (stub / "__init__.py").write_text(f"open({str(marker)!r}, 'w').close()\n", encoding="utf-8")
    env = dict(os.environ)
    env["PYTHONPATH"] = os.pathsep.join([str(stub.parent), str(PLUGIN_ROOT)])
    env["PYTHONDONTWRITEBYTECODE"] = "1"
    # 反向确认替身确实会被导入、会写标记。
    subprocess.run([sys.executable, "-c", "import baostock"], env=env, check=True, timeout=60)
    assert marker.exists()
    marker.unlink()

    ready = tmp_path / "ready"
    env.update(
        {ENV_TRANSPORT: "tcp", ENV_ENDPOINT: "127.0.0.1:0", ENV_READY_FILE: str(ready), ENV_SESSION_TOKEN: TOKEN}
    )
    proc = subprocess.Popen(
        [sys.executable, "-m", "duohelm_baostock"],
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    try:
        deadline = time.monotonic() + 30
        while not ready.exists():
            assert proc.poll() is None, "插件在就绪前退出"
            assert time.monotonic() < deadline, "插件未在 30 秒内就绪"
            time.sleep(0.05)
        with grpc.insecure_channel(ready.read_text(encoding="utf-8")) as ch:
            lifecycle: Any = lifecycle_pb2_grpc.PluginLifecycleStub(ch)
            hello = lifecycle.Handshake(
                lifecycle_pb2.HandshakeRequest(contract_version="duohelm.plugin.v1"), metadata=AUTH, timeout=5
            )
            assert hello.plugin_id == PLUGIN_INFO.plugin_id
            assert lifecycle.Health(lifecycle_pb2.HealthRequest(), metadata=AUTH, timeout=5).ready
            lifecycle.Shutdown(lifecycle_pb2.ShutdownRequest(grace_period_ms=2000), metadata=AUTH, timeout=5)
        assert proc.wait(timeout=15) == 0
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(10)
    assert not marker.exists(), "启动、握手、Health 与退出期间不应导入 baostock"
