"""代码、价格、成交量、五档、时间的转换与校验（纯函数）。快照和 1 分钟 K 线分开写。

数量单位和时间标记来自阅读 eltdx 源码，还没有用真实行情核对（见 docs/subsystems/marketdata.md 的 T1–T6），
所以两个 RPC 默认关闭。
"""

from __future__ import annotations

import math
import re
from collections.abc import Sequence
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal

from duohelm.marketdata.realtime.v1 import realtime_pb2

from duohelm_eltdx.library import Level, Quote, SourceBar

# Asia/Shanghai 固定 +08:00，不用 zoneinfo。
SHANGHAI = timezone(timedelta(hours=8))

# 与内核 ParseSymbol 一致的粗筛（完整号段表只在内核维护）：沪市 5、6 开头，深市 0、30、159 开头。
_SYMBOL = re.compile(r"[56][0-9]{5}\.SH|(?:0[0-9]{5}|30[0-9]{4}|159[0-9]{3})\.SZ")

_E4 = Decimal("0.0001")
# 浮点价格与最近的 0.0001 元倍数之间允许的误差（元）。库的价格是整数千分价除以 1000，远小于它。
PRICE_TOLERANCE = Decimal("0.000001")

# 快照（推送接口）的数量单位：来源是“手”。T1 未核对。
SNAPSHOT_STOCK_SHARES_PER_UNIT = 100
SNAPSHOT_ETF_SHARES_PER_UNIT = 100
# 1 分钟 K 线（查询接口）的数量单位：来源的原始值是股（份）。与快照单独定义、单独核对。T1 未核对。
BAR_STOCK_SHARES_PER_UNIT = 1
BAR_ETF_SHARES_PER_UNIT = 1

# 来源时刻不带日期：按收到日期补上后比收到时刻晚这么多，就是之前交易日的数据。
STALE_AHEAD = timedelta(minutes=5)
_INT64_MAX = 2**63 - 1
_MAX_DEPTH = 5


class ConvertError(ValueError):
    """来源的内容无法解析或校验不过。"""


def check_symbol(symbol: str) -> str:
    if _SYMBOL.fullmatch(symbol) is None:
        raise ValueError(f"证券代码必须是沪深股票或 ETF 的 600000.SH 格式：{symbol!r}")
    return symbol


def symbol_of(exchange: str, code: str) -> str | None:
    """来源的市场与代码 → `600000.SH`；不是插件支持的代码时返回 None。"""
    symbol = f"{code}.{exchange.upper()}"
    return symbol if _SYMBOL.fullmatch(symbol) else None


def is_etf(symbol: str) -> bool:
    return symbol.startswith("5") or symbol.startswith("159")


def parse_date(text: str) -> date:
    """只收恰好 YYYY-MM-DD 的写法；date.fromisoformat 还接受别的写法，要再转回去比对。"""
    parsed = date.fromisoformat(text)
    if parsed.isoformat() != text:
        raise ValueError(f"日期必须是 YYYY-MM-DD：{text!r}")
    return parsed


def shanghai_date(ns: int) -> date:
    return datetime.fromtimestamp(ns // 1_000_000_000, SHANGHAI).date()


def _int64(value: int) -> int:
    if not 0 <= value <= _INT64_MAX:
        raise ConvertError(f"数值超出范围：{value}")
    return value


def price_e4(value: object) -> int:
    """元 → 0.0001 元的整数。整数和字符串精确换算；浮点数只容许极小的表示误差。"""
    if isinstance(value, bool) or not isinstance(value, int | float | str):
        raise ConvertError(f"价格类型不对：{value!r}")
    if isinstance(value, float) and not math.isfinite(value):
        raise ConvertError(f"价格不是有限数：{value!r}")
    try:
        exact = Decimal(str(value))
        nearest = exact.quantize(_E4)
    except ArithmeticError as exc:
        raise ConvertError(f"价格无法解析：{value!r}") from exc
    tolerance = PRICE_TOLERANCE if isinstance(value, float) else Decimal(0)
    if abs(exact - nearest) > tolerance:
        raise ConvertError(f"价格不能表示为 0.0001 元的整数倍：{value!r}")
    return _int64(int(nearest / _E4))


def whole_number(value: object) -> int:
    """非负整数数量。浮点数只接受整数值，不悄悄取整。"""
    if isinstance(value, float) and value.is_integer():
        value = int(value)
    if isinstance(value, bool) or not isinstance(value, int) or value < 0:
        raise ConvertError(f"数量必须是非负整数：{value!r}")
    return _int64(value)


# -- 快照 ---------------------------------------------------------------------------------------------


def source_time(raw: object, received_at_ns: int) -> tuple[int | None, bool]:
    """HHMMSS 原始值 → (来源时刻纳秒, 是否之前交易日)。原始值不是合法时刻时不给来源时刻。"""
    if isinstance(raw, bool) or not isinstance(raw, int) or raw <= 0:
        return None, False
    hour, minute, second = raw // 10_000, raw // 100 % 100, raw % 100
    if hour > 23 or minute > 59 or second > 59:
        return None, False
    day = shanghai_date(received_at_ns)
    moment = datetime(day.year, day.month, day.day, hour, minute, second, tzinfo=SHANGHAI)
    ns = int(moment.timestamp()) * 1_000_000_000
    if ns - received_at_ns > int(STALE_AHEAD.total_seconds()) * 1_000_000_000:
        return None, True
    return ns, False


def _side(levels: Sequence[Level], unit: int, descending: bool) -> list[realtime_pb2.Level]:
    result: list[realtime_pb2.Level] = []
    for level in levels:
        price = price_e4(level.price)
        if price == 0:
            continue
        if result and (price >= result[-1].price_e4 if descending else price <= result[-1].price_e4):
            raise ConvertError("档位价格顺序不对")
        result.append(realtime_pb2.Level(price_e4=price, volume=_int64(whole_number(level.volume) * unit)))
    if len(result) > _MAX_DEPTH:
        raise ConvertError(f"超过 {_MAX_DEPTH} 档")
    return result


def snapshot(record: Quote, symbol: str, received_at_ns: int) -> realtime_pb2.Snapshot | None:
    """一条推送记录 → Snapshot；已知属于之前交易日时返回 None；内容校验不过抛 ConvertError。"""
    time_ns, stale = source_time(record.update_time_raw, received_at_ns)
    if stale:
        return None
    unit = SNAPSHOT_ETF_SHARES_PER_UNIT if is_etf(symbol) else SNAPSHOT_STOCK_SHARES_PER_UNIT
    volume = _int64(whole_number(record.total_hand) * unit)
    result = realtime_pb2.Snapshot(
        symbol=symbol,
        received_at_ns=received_at_ns,
        volume=volume,
        bids=_side(record.buy_levels, unit, descending=True),
        asks=_side(record.sell_levels, unit, descending=False),
    )
    if time_ns is not None:
        result.source_time_ns = time_ns
    previous = price_e4(record.last_close_price)
    if previous:
        result.prev_close_e4 = previous
    # 当天没有成交时不给最新价和开盘价：来源这时给的是昨收或集合竞价的虚拟价。
    if volume:
        last, opening = price_e4(record.last_price), price_e4(record.open_price)
        if not last or not opening:
            raise ConvertError("有成交量但缺最新价或开盘价")
        result.last_price_e4 = last
        result.open_price_e4 = opening
    return result


# -- 1 分钟 K 线 --------------------------------------------------------------------------------------

_MORNING = (9 * 60 + 30, 11 * 60 + 30)
_AFTERNOON = (13 * 60, 15 * 60)
_AFTER_HOURS = 15 * 60 + 5


def bar_start(bar: SourceBar) -> datetime:
    """来源用结束时刻标记分钟 K 线（T3 未核对），这里返回开始时刻。"""
    moment = bar.time
    if moment.tzinfo is None or moment.second or moment.microsecond:
        raise ConvertError(f"K 线时间不是带时区的整分钟：{moment!r}")
    return moment.astimezone(SHANGHAI) - timedelta(minutes=1)


def _milli_price(value: object) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or value <= 0:
        raise ConvertError(f"K 线价格必须是正整数的千分价：{value!r}")
    return _int64(value * 10)


def minute_bars(source: Sequence[SourceBar], symbol: str, day: date) -> list[realtime_pb2.Bar] | None:
    """来源按时间升序的 K 线 → 所要求日期的 Bar；来源里没有这一天时返回 None。

    开始时刻在 15:05 及以后的是盘后固定价格交易，去掉；其余只接受 240 个位置，任何一根不合格整次报错。
    """
    unit = BAR_ETF_SHARES_PER_UNIT if is_etf(symbol) else BAR_STOCK_SHARES_PER_UNIT
    dated = [(start, bar) for bar in source if (start := bar_start(bar)).date() == day]
    if not dated:
        return None
    result: list[realtime_pb2.Bar] = []
    for start, bar in dated:
        minute = start.hour * 60 + start.minute
        if minute >= _AFTER_HOURS:
            continue
        if not (_MORNING[0] <= minute < _MORNING[1] or _AFTERNOON[0] <= minute < _AFTERNOON[1]):
            raise ConvertError(f"K 线时间不在交易时段：{start:%H:%M}")
        time_ns = int(start.timestamp()) * 1_000_000_000
        if result and time_ns <= result[-1].start_time_ns:
            raise ConvertError("K 线时间没有严格递增")
        opening, high = _milli_price(bar.open_price_milli), _milli_price(bar.high_price_milli)
        low, close = _milli_price(bar.low_price_milli), _milli_price(bar.close_price_milli)
        if not (low <= opening <= high and low <= close <= high):
            raise ConvertError("K 线的开高低收关系不对")
        result.append(
            realtime_pb2.Bar(
                start_time_ns=time_ns,
                open_price_e4=opening,
                high_price_e4=high,
                low_price_e4=low,
                close_price_e4=close,
                volume=_int64(whole_number(bar.volume_wire_value) * unit),
            )
        )
    return result
