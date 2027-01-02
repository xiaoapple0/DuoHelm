"""HistoryService 的四个方法：校验参数、调用会话、把失败映射成 gRPC 状态。

成功响应里的 upstream_requests 是实际发出的次数。契约没有定义失败时的回报方式（调用方按请求上限计算），
所以失败时只把次数写进日志。
"""

from __future__ import annotations

import logging
from collections.abc import Callable
from typing import NoReturn, TypeVar

import grpc
from duohelm.marketdata.history.v1 import history_pb2, history_pb2_grpc

from duohelm_baostock import convert
from duohelm_baostock.session import Kind, Query, Session, SessionError, Table
from duohelm_sdk import LIFECYCLE_CONTRACT, PluginInfo

logger = logging.getLogger("duohelm_baostock")

HISTORY_CONTRACT = "duohelm.marketdata.history.v1"
PLUGIN_INFO = PluginInfo(
    plugin_id="cn.duohelm.marketdata.baostock",
    plugin_version="0.1.0",
    contract_versions={LIFECYCLE_CONTRACT: "1.0.0", HISTORY_CONTRACT: "1.0.0"},
)

# K 线一次最多查 366 天（含两端）。
MAX_BAR_DAYS = 366
DAILY, FIVE_MINUTES, FACTORS = "日线", "5 分钟线", "复权因子"
# 用真实服务核对过的 ETF 查询才开放；其余返回 INVALID_ARGUMENT，不能返回成功的空结果
# （“来源没有这类数据”会被当成“没有除权”）。ETF 的复权因子取得到，但有的基数不是契约要求的
# “首个事件之前为 1”（159919 首值 0.43858），所以不开放。
ETF_SUPPORTED: frozenset[str] = frozenset({DAILY, FIVE_MINUTES})

_STATUS = {
    Kind.INVALID_ARGUMENT: grpc.StatusCode.INVALID_ARGUMENT,
    Kind.UNAVAILABLE: grpc.StatusCode.UNAVAILABLE,
    Kind.RESOURCE_EXHAUSTED: grpc.StatusCode.RESOURCE_EXHAUSTED,
    Kind.INTERNAL: grpc.StatusCode.INTERNAL,
    Kind.CANCELLED: grpc.StatusCode.CANCELLED,
}

_T = TypeVar("_T")


def _abort(context: grpc.ServicerContext, code: grpc.StatusCode, message: str) -> NoReturn:
    context.abort(code, message)
    raise AssertionError("abort 不返回")


def _check(context: grpc.ServicerContext, build: Callable[[], _T]) -> _T:
    """访问来源之前的参数校验。"""
    try:
        return build()
    except ValueError as exc:
        _abort(context, grpc.StatusCode.INVALID_ARGUMENT, str(exc))


def _source_code(symbol: str, operation: str) -> str:
    code = convert.source_code(symbol)
    if convert.is_etf(symbol):
        if operation not in ETF_SUPPORTED:
            raise ValueError(f"本插件不提供 ETF 的{operation}（来源数据未核实或不符合契约）：{symbol}")
    elif operation == FACTORS and symbol.endswith(".SZ"):
        # 股票的“首个事件之前为 1”只在沪市核对过；深市股票没有结论，不开放。
        raise ValueError(f"本插件不提供深市股票的{operation}（基数未核对）：{symbol}")
    return code


def _date_range(start_text: str, end_text: str) -> tuple[str, str]:
    start, end = convert.parse_date(start_text), convert.parse_date(end_text)
    if start > end:
        raise ValueError(f"开始日期 {start} 晚于结束日期 {end}")
    return start_text, end_text


class HistoryService(history_pb2_grpc.HistoryServiceServicer):
    def __init__(self, session: Session) -> None:
        self._session = session

    def _run(
        self,
        context: grpc.ServicerContext,
        method: str,
        max_requests: int,
        query: Query,
        build: Callable[[Table], _T],
    ) -> tuple[_T, int]:
        if max_requests <= 0:
            _abort(context, grpc.StatusCode.INVALID_ARGUMENT, "max_upstream_requests 必须大于 0")
        try:
            table = self._session.fetch(query, max_requests, lambda: not context.is_active())
        except SessionError as exc:
            self._log_failure(method, _STATUS[exc.kind], exc.upstream_requests, exc.message)
            _abort(context, _STATUS[exc.kind], exc.message)
        try:
            return build(table), table.upstream_requests
        except Exception as exc:  # 校验不过或解析出错都是 INTERNAL，绝不返回部分结果
            message = f"来源返回的内容校验不过：{exc}"[:300]
            self._log_failure(method, grpc.StatusCode.INTERNAL, table.upstream_requests, message)
            _abort(context, grpc.StatusCode.INTERNAL, message)

    def _log_failure(self, method: str, code: grpc.StatusCode, used: int, message: str) -> None:
        logger.warning("查询失败 method=%s code=%s upstream_requests=%d %s", method, code.name, used, message)

    def ListBars(  # noqa: N802 - gRPC 生成的方法名
        self, request: history_pb2.ListBarsRequest, context: grpc.ServicerContext
    ) -> history_pb2.ListBarsResponse:
        if request.interval == history_pb2.BAR_INTERVAL_DAY:
            operation, fields, frequency, parse = DAILY, convert.DAILY_FIELDS, "d", convert.daily_bars
        elif request.interval == history_pb2.BAR_INTERVAL_FIVE_MINUTES:
            operation, fields, frequency = FIVE_MINUTES, convert.FIVE_MINUTE_FIELDS, "5"
            parse = convert.five_minute_bars
        else:
            _abort(context, grpc.StatusCode.INVALID_ARGUMENT, "interval 只支持日线和 5 分钟线")

        def arguments() -> tuple[str, str, str]:
            code = _source_code(request.symbol, operation)
            start, end = _date_range(request.start_date, request.end_date)
            if (convert.parse_date(end) - convert.parse_date(start)).days >= MAX_BAR_DAYS:
                raise ValueError(f"K 线一次最多查 {MAX_BAR_DAYS} 天")
            return code, start, end

        code, start, end = _check(context, arguments)
        bars, used = self._run(
            context,
            "ListBars",
            request.max_upstream_requests,
            # adjustflag="3" 是不复权。
            lambda api: api.query_history_k_data_plus(code, ",".join(fields), start, end, frequency, "3"),
            lambda t: parse(t.fields, t.rows, code, convert.parse_date(start), convert.parse_date(end)),
        )
        return history_pb2.ListBarsResponse(bars=bars, upstream_requests=used)

    def ListAdjustFactors(  # noqa: N802
        self, request: history_pb2.ListAdjustFactorsRequest, context: grpc.ServicerContext
    ) -> history_pb2.ListAdjustFactorsResponse:
        code, (start, end) = _check(
            context,
            lambda: (_source_code(request.symbol, FACTORS), _date_range(request.start_date, request.end_date)),
        )
        factors, used = self._run(
            context,
            "ListAdjustFactors",
            request.max_upstream_requests,
            lambda api: api.query_adjust_factor(code, start, end),
            lambda t: convert.adjust_factors(
                t.fields, t.rows, code, convert.parse_date(start), convert.parse_date(end)
            ),
        )
        return history_pb2.ListAdjustFactorsResponse(factors=factors, upstream_requests=used)

    def ListCalendarDays(  # noqa: N802
        self, request: history_pb2.ListCalendarDaysRequest, context: grpc.ServicerContext
    ) -> history_pb2.ListCalendarDaysResponse:
        start, end = _check(context, lambda: _date_range(request.start_date, request.end_date))
        days, used = self._run(
            context,
            "ListCalendarDays",
            request.max_upstream_requests,
            lambda api: api.query_trade_dates(start, end),
            lambda t: convert.calendar_days(t.fields, t.rows, convert.parse_date(start), convert.parse_date(end)),
        )
        return history_pb2.ListCalendarDaysResponse(days=days, upstream_requests=used)

    def ListIndexConstituents(  # noqa: N802
        self, request: history_pb2.ListIndexConstituentsRequest, context: grpc.ServicerContext
    ) -> history_pb2.ListIndexConstituentsResponse:
        if request.index != history_pb2.INDEX_CSI300:
            _abort(context, grpc.StatusCode.INVALID_ARGUMENT, "index 只支持沪深 300")
        (symbols, update_date), used = self._run(
            context,
            "ListIndexConstituents",
            request.max_upstream_requests,
            lambda api: api.query_hs300_stocks(),
            lambda t: convert.constituents(t.fields, t.rows),
        )
        return history_pb2.ListIndexConstituentsResponse(
            symbols=symbols, update_date=update_date, upstream_requests=used
        )


def register(session: Session) -> Callable[[grpc.Server], None]:
    def add(server: grpc.Server) -> None:
        history_pb2_grpc.add_HistoryServiceServicer_to_server(HistoryService(session), server)  # pyright: ignore[reportUnknownMemberType]

    return add
