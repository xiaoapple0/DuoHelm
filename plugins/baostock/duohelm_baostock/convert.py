"""代码、日期、价格、时间的转换和返回内容校验。全是纯函数，不碰网络。

任何一行不合要求都整体失败（ConvertError），不跳过坏行。K 线先校验列名、代码、日期与顺序，再过滤停牌日。
"""

from __future__ import annotations

import re
from collections.abc import Iterator
from dataclasses import dataclass
from datetime import date, datetime, timedelta, timezone
from decimal import ROUND_HALF_UP, Decimal

from duohelm.marketdata.history.v1 import history_pb2

DAILY_FIELDS = ["date", "code", "open", "high", "low", "close", "volume", "tradestatus"]
FIVE_MINUTE_FIELDS = ["date", "time", "code", "open", "high", "low", "close", "volume"]
FACTOR_FIELDS = ["code", "dividOperateDate", "foreAdjustFactor", "backAdjustFactor", "adjustFactor"]
CALENDAR_FIELDS = ["calendar_date", "is_trading_day"]
CONSTITUENT_FIELDS = ["updateDate", "code", "code_name"]
CSI300_SIZE = 300

# 上海时间固定 +08:00。不用 zoneinfo：Windows 可能没有时区库。
_SHANGHAI = timezone(timedelta(hours=8))
_BAR_LENGTH = timedelta(minutes=5)
_INT64_MAX = 2**63 - 1

# 只做粗筛，避免把 000001.SH 这类指数当成股票；完整号段表只在内核的 ParseSymbol 维护。
_SYMBOL = re.compile(r"[56][0-9]{5}\.SH|(?:0[0-9]{5}|30[0-9]{4}|159[0-9]{3})\.SZ")
_STOCK_SOURCE_CODE = re.compile(r"sh\.6[0-9]{5}|sz\.(?:0[0-9]{5}|30[0-9]{4})")
_DECIMAL = re.compile(r"[0-9]+(?:\.[0-9]+)?")
_INTEGER = re.compile(r"[0-9]+")


def _session_slots(start_hour: int, start_minute: int) -> Iterator[str]:
    moment = datetime(2000, 1, 1, start_hour, start_minute)
    for _ in range(24):
        moment += _BAR_LENGTH
        yield moment.strftime("%H%M")


# 来源用结束时刻标记 5 分钟线：上午 09:35 至 11:30，下午 13:05 至 15:00，共 48 个。
_END_TIMES = frozenset([*_session_slots(9, 30), *_session_slots(13, 0)])


class ConvertError(ValueError):
    """来源返回的内容无法解析或校验不过。"""


def parse_date(text: str) -> date:
    """只收恰好 YYYY-MM-DD 的写法；date.fromisoformat 还接受别的写法，要再转回去比对。"""
    parsed = date.fromisoformat(text)
    if parsed.isoformat() != text:
        raise ValueError(f"日期必须是 YYYY-MM-DD：{text!r}")
    return parsed


def source_code(symbol: str) -> str:
    """600000.SH → sh.600000。"""
    if _SYMBOL.fullmatch(symbol) is None:
        raise ValueError(f"证券代码必须是沪深股票或 ETF 的 600000.SH 格式：{symbol!r}")
    digits, exchange = symbol.split(".")
    return f"{exchange.lower()}.{digits}"


def is_etf(symbol: str) -> bool:
    return symbol.startswith("5") or symbol.startswith("159")


def _check_columns(fields: list[str], rows: list[list[str]], expected: list[str]) -> Iterator[dict[str, str]]:
    if fields != expected:
        raise ConvertError(f"返回的列名是 {fields}，期望 {expected}")
    for row in rows:
        if len(row) != len(expected) or not all(isinstance(v, str) for v in row):  # pyright: ignore[reportUnnecessaryIsInstance]
            raise ConvertError(f"数据行与列名对不上：{row!r}")
        yield dict(zip(expected, row, strict=True))


def _row_date(text: str, start: date | None = None, end: date | None = None) -> date:
    try:
        parsed = parse_date(text)
    except ValueError as exc:
        raise ConvertError(f"来源返回的日期不合法：{text!r}") from exc
    if (start is not None and parsed < start) or (end is not None and parsed > end):
        raise ConvertError(f"来源返回了请求范围之外的日期 {text}")
    return parsed


def _check_code(actual: str, code: str) -> None:
    if actual != code:
        raise ConvertError(f"来源返回的代码是 {actual!r}，请求的是 {code!r}")


def _scaled(text: str, digits: int, what: str) -> Decimal:
    """十进制文本乘以 10^digits。只认普通写法：Decimal 本身还接受空白、下划线、NaN 等。"""
    if _DECIMAL.fullmatch(text) is None or len(text) > 40:
        raise ConvertError(f"{what}不是合法的数字：{text!r}")
    return Decimal(text).scaleb(digits)


def _int64(value: int, what: str) -> int:
    if value > _INT64_MAX:
        raise ConvertError(f"{what}超出范围：{value}")
    return value


def price_e4(text: str) -> int:
    scaled = _scaled(text, 4, "价格")
    if scaled != scaled.to_integral_value():
        raise ConvertError(f"价格不能精确到 0.0001 元：{text!r}")
    return _int64(int(scaled), "价格")


def volume_shares(text: str) -> int:
    if _INTEGER.fullmatch(text) is None or len(text) > 19:
        raise ConvertError(f"成交量不是非负整数：{text!r}")
    return _int64(int(text), "成交量")


def factor_e8(text: str) -> int:
    value = _int64(int(_scaled(text, 8, "复权因子").to_integral_value(ROUND_HALF_UP)), "复权因子")
    if value <= 0:
        raise ConvertError(f"复权因子必须大于 0：{text!r}")
    return value


def _bar(row: dict[str, str], trade_date: str, start_time_ns: int | None) -> history_pb2.Bar:
    # 价格关系与内核 Bar.Validate() 一致。
    open_, high, low, close = (price_e4(row[name]) for name in ("open", "high", "low", "close"))
    if not (0 < low <= open_ <= high and low <= close <= high):
        raise ConvertError(f"{trade_date} 的价格关系不成立：开 {open_} 高 {high} 低 {low} 收 {close}")
    return history_pb2.Bar(
        trade_date=trade_date,
        start_time_ns=start_time_ns,
        open_price_e4=open_,
        high_price_e4=high,
        low_price_e4=low,
        close_price_e4=close,
        volume=volume_shares(row["volume"]),
    )


def daily_bars(fields: list[str], rows: list[list[str]], code: str, start: date, end: date) -> list[history_pb2.Bar]:
    bars: list[history_pb2.Bar] = []
    previous: date | None = None
    for row in _check_columns(fields, rows, DAILY_FIELDS):
        _check_code(row["code"], code)
        day = _row_date(row["date"], start, end)
        if previous is not None and day <= previous:
            raise ConvertError(f"日线的日期重复或乱序：{row['date']}")
        previous = day
        if row["tradestatus"] == "0":  # 停牌：价格可能留空或填 0，不校验
            continue
        if row["tradestatus"] != "1":
            raise ConvertError(f"tradestatus 不是 0 或 1：{row['tradestatus']!r}")
        bars.append(_bar(row, row["date"], None))
    return bars


@dataclass(frozen=True)
class _Slot:
    row: dict[str, str]
    start_time_ns: int


def _slot(row: dict[str, str], day: date) -> _Slot:
    """来源的 time 形如 YYYYMMDDHHMMSSsss，标记结束时刻。"""
    text = row["time"]
    if len(text) != 17 or text[:8] != day.strftime("%Y%m%d") or text[8:12] not in _END_TIMES or text[12:] != "00000":
        raise ConvertError(f"{row['date']} 的 5 分钟线时刻不在交易时段内：{text!r}")
    end = datetime(day.year, day.month, day.day, int(text[8:10]), int(text[10:12]), tzinfo=_SHANGHAI)
    start = int((end - _BAR_LENGTH).timestamp())
    return _Slot(row, start * 1_000_000_000)


def five_minute_bars(
    fields: list[str], rows: list[list[str]], code: str, start: date, end: date
) -> list[history_pb2.Bar]:
    days: dict[str, list[_Slot]] = {}
    previous: tuple[date, int] | None = None
    for row in _check_columns(fields, rows, FIVE_MINUTE_FIELDS):
        _check_code(row["code"], code)
        day = _row_date(row["date"], start, end)
        slot = _slot(row, day)
        if previous is not None and (day, slot.start_time_ns) <= previous:
            raise ConvertError(f"5 分钟线重复或乱序：{row['time']}")
        previous = (day, slot.start_time_ns)
        days.setdefault(row["date"], []).append(slot)
    bars: list[history_pb2.Bar] = []
    for trade_date, slots in days.items():
        # 全天没有成交按停牌处理，这一天不返回。
        if all(s.row["volume"] == "0" for s in slots):
            continue
        bars.extend(_bar(s.row, trade_date, s.start_time_ns) for s in slots)
    return bars


def adjust_factors(
    fields: list[str], rows: list[list[str]], code: str, start: date, end: date
) -> list[history_pb2.AdjustFactor]:
    factors: list[history_pb2.AdjustFactor] = []
    previous: date | None = None
    for row in _check_columns(fields, rows, FACTOR_FIELDS):
        _check_code(row["code"], code)
        day = _row_date(row["dividOperateDate"], start, end)
        if previous is not None and day <= previous:
            raise ConvertError(f"除权除息日重复或乱序：{row['dividOperateDate']}")
        previous = day
        factors.append(
            history_pb2.AdjustFactor(ex_date=row["dividOperateDate"], back_factor_e8=factor_e8(row["backAdjustFactor"]))
        )
    return factors


def calendar_days(fields: list[str], rows: list[list[str]], start: date, end: date) -> list[history_pb2.CalendarDay]:
    days: list[history_pb2.CalendarDay] = []
    previous: date | None = None
    for row in _check_columns(fields, rows, CALENDAR_FIELDS):
        day = _row_date(row["calendar_date"], start, end)
        if previous is not None and day <= previous:
            raise ConvertError(f"交易日历重复或乱序：{row['calendar_date']}")
        previous = day
        if row["is_trading_day"] not in ("0", "1"):
            raise ConvertError(f"is_trading_day 不是 0 或 1：{row['is_trading_day']!r}")
        days.append(history_pb2.CalendarDay(date=row["calendar_date"], is_trading_day=row["is_trading_day"] == "1"))
    return days


def constituents(fields: list[str], rows: list[list[str]]) -> tuple[list[str], str]:
    """返回（内核格式的代码，名单更新日期）。不返回不完整的名单。"""
    symbols: list[str] = []
    update_dates: set[str] = set()
    for row in _check_columns(fields, rows, CONSTITUENT_FIELDS):
        code = row["code"]
        if _STOCK_SOURCE_CODE.fullmatch(code) is None:
            raise ConvertError(f"成分股不是沪深股票：{code!r}")
        exchange, digits = code.split(".")
        symbols.append(f"{digits}.{exchange.upper()}")
        update_dates.add(row["updateDate"])
    unique = len(set(symbols))
    if len(symbols) != CSI300_SIZE or unique != CSI300_SIZE:
        raise ConvertError(f"沪深 300 名单应是 {CSI300_SIZE} 只且不重复，实际 {len(symbols)} 行、{unique} 只")
    if len(update_dates) != 1:
        raise ConvertError(f"成分股的更新日期不一致：{sorted(update_dates)[:3]}")
    update_date = update_dates.pop()
    _row_date(update_date)
    return symbols, update_date
