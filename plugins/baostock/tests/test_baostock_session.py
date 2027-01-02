"""会话层：请求计数与上限、重新登录、断开、超时、取消、翻页失败。全部连本机回环的假服务端。"""

from __future__ import annotations

import socket
import threading
from collections.abc import Callable, Iterator

import pytest
from baostock_fake import (
    CLOSE,
    END,
    GARBLED,
    HALF,
    HANG,
    NO_LOGIN,
    PER_PAGE,
    UNDECODABLE,
    FakeBaostock,
    Reply,
    Server,
    encode,
    error,
    serving,
)

from duohelm_baostock import session as session_module
from duohelm_baostock.library import Api, Library, Result
from duohelm_baostock.session import Kind, Session, SessionError, Table

# 7 行、每页 3 行：一次完整查询是 3 个请求。
ROWS = [[f"2030-01-{day:02d}", "1"] for day in range(1, 8)]
NETWORK_ERROR = "10002001"
# 超时用例的响应时限：要远大于慢 runner 上一次本机往返，否则超时会落在前一个请求（登录）上。
SHORT_TIMEOUT = 1.0


def trade_dates(api: Api) -> Result | None:
    return api.query_trade_dates("2030-01-01", "2030-01-31")


def never() -> bool:
    return False


@pytest.fixture
def server() -> Iterator[Server]:
    with serving() as running:
        running.tables["query_trade_dates"] = (["calendar_date", "is_trading_day"], ROWS)
        yield running


@pytest.fixture
def fake(server: Server) -> FakeBaostock:
    return FakeBaostock(server)


@pytest.fixture
def session(fake: FakeBaostock) -> Iterator[Session]:
    current = Session(fake.load, connect_timeout=10, response_timeout=10, poll_interval=0.02)
    yield current
    current.close()


def fetch(session: Session, max_requests: int = 20, cancelled: Callable[[], bool] = never) -> Table:
    return session.fetch(trade_dates, max_requests, cancelled)


def fails(session: Session, kind: Kind, max_requests: int = 20) -> SessionError:
    with pytest.raises(SessionError) as info:
        fetch(session, max_requests)
    assert info.value.kind == kind, info.value.message
    return info.value


def test_reads_every_page_and_counts_login_and_paging(session: Session, server: Server) -> None:
    table = fetch(session)
    assert table.rows == ROWS
    assert table.fields == ["calendar_date", "is_trading_day"]
    assert table.upstream_requests == len(server.requests) == 4
    # 登录状态跨调用保留。
    assert fetch(session).upstream_requests == 3
    assert server.methods().count("login") == 1
    assert server.connections == 1


def test_full_last_page_costs_one_more_empty_page(session: Session, server: Server) -> None:
    server.tables["query_trade_dates"] = (["calendar_date", "is_trading_day"], ROWS[: 2 * PER_PAGE])
    table = fetch(session)
    assert table.rows == ROWS[: 2 * PER_PAGE]
    assert table.upstream_requests == len(server.requests) == 4


@pytest.mark.parametrize("cap", [1, 2, 3], ids=["首页前", "第二页前", "第三页前"])
def test_cap_stops_before_sending_the_next_request(session: Session, server: Server, cap: int) -> None:
    failure = fails(session, Kind.RESOURCE_EXHAUSTED, cap)
    assert failure.upstream_requests == len(server.requests) == cap
    # 次数用完时连接是干净的，下一次调用沿用会话。
    assert fetch(session).upstream_requests == 3
    assert server.methods().count("login") == 1


def test_cap_stops_before_relogin(session: Session, server: Server) -> None:
    fetch(session)
    server.script = [error(NO_LOGIN)]
    before = len(server.requests)
    failure = fails(session, Kind.RESOURCE_EXHAUSTED, 1)
    assert failure.upstream_requests == len(server.requests) - before == 1


@pytest.mark.parametrize("lost", [error(NO_LOGIN), CLOSE], ids=["会话失效", "连接断开"])
@pytest.mark.parametrize("page", [1, 2], ids=["首页", "第二页"])
def test_lost_session_logs_in_once_and_restarts_from_the_first_page(
    session: Session, server: Server, lost: Reply, page: int
) -> None:
    fetch(session)
    before = len(server.requests)
    server.script = [None] * (page - 1) + [lost]
    table = fetch(session)
    assert table.rows == ROWS  # 已读的页丢弃，不重复
    assert table.upstream_requests == len(server.requests) - before == page + 4
    assert server.methods()[before + page :] == ["login"] + ["query_trade_dates"] * 3


def test_idle_connection_closed_by_the_source(session: Session, server: Server) -> None:
    fetch(session)
    server.drop_connections()
    before = len(server.requests)
    table = fetch(session)
    assert table.rows == ROWS
    # 发进已断开连接的那一次服务端收不到，照样计数：只会多算。
    assert table.upstream_requests >= len(server.requests) - before


@pytest.mark.parametrize(
    ("second", "kind"), [(CLOSE, Kind.UNAVAILABLE), (error(NO_LOGIN), Kind.INTERNAL)], ids=["断开", "未登录"]
)
def test_failing_again_after_relogin_returns_the_error(
    session: Session, server: Server, second: Reply, kind: Kind
) -> None:
    fetch(session)
    before = len(server.requests)
    server.script = [error(NO_LOGIN), None, second]
    failure = fails(session, kind)
    assert failure.upstream_requests == len(server.requests) - before == 3
    assert server.script == []


def test_a_fresh_login_is_not_retried(session: Session, server: Server) -> None:
    server.script = [None, CLOSE]
    failure = fails(session, Kind.UNAVAILABLE)
    assert failure.upstream_requests == len(server.requests) == 2


@pytest.mark.parametrize("reply", [CLOSE, HANG, HALF], ids=["对端关闭", "响应超时", "只收到一半"])
@pytest.mark.parametrize("request_number", [1, 2], ids=["登录", "查询"])
def test_transport_failures_are_unavailable_and_do_not_hang(
    session: Session, server: Server, reply: Reply, request_number: int
) -> None:
    session.response_timeout = SHORT_TIMEOUT
    server.script = [None] * (request_number - 1) + [reply]
    failure = fails(session, Kind.UNAVAILABLE)
    assert failure.upstream_requests == len(server.requests) == request_number
    session.response_timeout = 10
    assert fetch(session).rows == ROWS  # 坏连接已丢弃，下一次重新登录


def test_half_a_response_then_close(session: Session, server: Server) -> None:
    server.script = [None, Reply(HALF.data, close=True)]
    assert fails(session, Kind.UNAVAILABLE).upstream_requests == 2


def test_timeout_on_an_existing_session_is_not_retried(session: Session, server: Server) -> None:
    fetch(session)
    before = len(server.requests)
    session.response_timeout = SHORT_TIMEOUT
    server.script = [None, HANG]
    failure = fails(session, Kind.UNAVAILABLE)
    assert failure.upstream_requests == len(server.requests) - before == 2


def test_late_response_does_not_leak_into_the_next_call(session: Session, server: Server) -> None:
    stale = encode(fields=["calendar_date", "is_trading_day"], rows=[["1999-01-01", "0"]])
    session.response_timeout = SHORT_TIMEOUT
    server.script = [None, Reply(stale, delay=SHORT_TIMEOUT * 2)]
    fails(session, Kind.UNAVAILABLE)
    session.response_timeout = 10
    assert fetch(session).rows == ROWS


def test_connection_refused(fake: FakeBaostock) -> None:
    with socket.create_server(("127.0.0.1", 0)) as unused:
        port = unused.getsockname()[1]
    fake.modules["baostock.common.contants"].BAOSTOCK_SERVER_PORT = port
    session = Session(fake.load, connect_timeout=10, poll_interval=0.02)
    failure = fails(session, Kind.UNAVAILABLE)
    assert failure.upstream_requests == 0
    assert getattr(fake.context, "default_socket", None) is None


@pytest.mark.parametrize("cancel", [False, True], ids=["超时", "取消"])
def test_pending_connect_times_out_or_is_cancelled(
    session: Session, server: Server, monkeypatch: pytest.MonkeyPatch, cancel: bool
) -> None:
    pending: list[float] = []

    def never_ready(
        readable: list[socket.socket], writable: list[socket.socket], failed: list[socket.socket], timeout: float
    ) -> tuple[list[socket.socket], list[socket.socket], list[socket.socket]]:
        pending.append(timeout)
        return [], [], []

    monkeypatch.setattr(session_module.select, "select", never_ready)
    session.connect_timeout = 10 if cancel else 0.1
    with pytest.raises(SessionError) as info:
        fetch(session, cancelled=lambda: cancel and len(pending) > 2)
    assert info.value.kind == (Kind.CANCELLED if cancel else Kind.UNAVAILABLE)
    assert info.value.upstream_requests == len(server.requests) == 0
    assert max(pending) <= 0.02


def test_cancel_while_waiting_for_a_response(session: Session, server: Server) -> None:
    server.script = [HANG]
    cancelled = threading.Event()
    watcher = threading.Thread(target=lambda: (server.wait_requests(1), cancelled.set()))
    watcher.start()
    with pytest.raises(SessionError) as info:
        fetch(session, cancelled=cancelled.is_set)
    watcher.join(10)
    assert (info.value.kind, info.value.upstream_requests) == (Kind.CANCELLED, 1)
    assert fetch(session).rows == ROWS


@pytest.mark.parametrize(
    ("reply", "kind"),
    [
        (error(NETWORK_ERROR), Kind.UNAVAILABLE),
        (error("10004011"), Kind.INVALID_ARGUMENT),
        (error("10001011"), Kind.INTERNAL),
        (UNDECODABLE, Kind.INTERNAL),
        (GARBLED, Kind.INTERNAL),
    ],
    ids=["网络类错误码", "来源不支持该代码", "不认识的错误码", "无法解码", "无法解析"],
)
@pytest.mark.parametrize("page", [1, 2], ids=["首页", "第二页"])
def test_a_failed_page_fails_the_whole_query(
    session: Session, server: Server, reply: Reply, kind: Kind, page: int
) -> None:
    server.script = [None] * page + [reply]
    failure = fails(session, kind)
    assert failure.upstream_requests == len(server.requests) == page + 1


def test_the_guard_reason_wins_when_the_library_raises(session: Session, server: Server, fake: FakeBaostock) -> None:
    fake.handler_raises = True
    server.script = [None, CLOSE]
    assert fails(session, Kind.UNAVAILABLE).upstream_requests == 2


def test_rejected_login_is_not_kept(session: Session, server: Server) -> None:
    server.script = [error("10001011")]
    assert fails(session, Kind.INTERNAL).upstream_requests == 1
    assert fetch(session).upstream_requests == 4


def test_close_only_disconnects(session: Session, server: Server) -> None:
    fetch(session)
    sent = len(server.requests)
    session.close()
    assert len(server.requests) == sent


def test_library_that_cannot_load(server: Server) -> None:
    def broken() -> Library:
        raise ImportError("没装")

    failure = fails(Session(broken), Kind.INTERNAL)
    assert failure.upstream_requests == 0
    assert server.requests == []


def test_responses_end_with_the_delimiter_the_guard_expects() -> None:
    assert session_module._END == END  # pyright: ignore[reportPrivateUsage]
