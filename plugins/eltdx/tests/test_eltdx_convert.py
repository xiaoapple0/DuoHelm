"""快照与 1 分钟 K 线的换算和校验。期望值直接写成数字，不用插件里的单位常数计算。"""

from __future__ import annotations

from dataclasses import replace
from datetime import date, datetime

import pytest
from eltdx_fake import SHANGHAI, Level, bar, quote

from duohelm_eltdx import convert

DAY = date(2030, 1, 2)


def ns(text: str) -> int:
    return int(datetime.fromisoformat(text).replace(tzinfo=SHANGHAI).timestamp()) * 1_000_000_000


RECEIVED = ns("2030-01-02T10:00:00")


@pytest.mark.parametrize("symbol", ["600000.SH", "510300.SH", "000001.SZ", "300750.SZ", "159915.SZ"])
def test_supported_symbols(symbol: str) -> None:
    assert convert.check_symbol(symbol) == symbol
    digits, exchange = symbol.split(".")
    assert convert.symbol_of(exchange.lower(), digits) == symbol


@pytest.mark.parametrize(
    "symbol",
    ["600000", "600000.sh", "sh600000", "399001.SZ", "430047.BJ", "160000.SZ", "600000.SH\n", "６０００００.SH", ""],
)
def test_unsupported_symbols(symbol: str) -> None:
    with pytest.raises(ValueError):
        convert.check_symbol(symbol)


def test_stock_snapshot_is_converted() -> None:
    result = convert.snapshot(quote("600000.SH", hand=123, clock=95959), "600000.SH", RECEIVED)
    assert result is not None
    assert (result.symbol, result.received_at_ns) == ("600000.SH", RECEIVED)
    assert result.source_time_ns == ns("2030-01-02T09:59:59")
    assert (result.last_price_e4, result.open_price_e4, result.prev_close_e4) == (105_000, 101_000, 100_000)
    assert result.volume == 12_300
    assert [(level.price_e4, level.volume) for level in result.bids] == [(104_900, 300), (104_800, 400)]
    assert [(level.price_e4, level.volume) for level in result.asks] == [(105_100, 500), (105_200, 600)]


def test_etf_keeps_three_decimals() -> None:
    record = quote("159915.SZ", last=2.345, previous=2.301, opening=2.311, hand=7, bids=((2.344, 1),), asks=())
    result = convert.snapshot(record, "159915.SZ", RECEIVED)
    assert result is not None
    assert (result.last_price_e4, result.prev_close_e4, result.open_price_e4) == (23_450, 23_010, 23_110)
    assert (result.volume, result.bids[0].price_e4, result.bids[0].volume) == (700, 23_440, 100)


def test_no_trades_yet_leaves_last_and_open_unset() -> None:
    result = convert.snapshot(quote("600000.SH", hand=0, previous=0.0), "600000.SH", RECEIVED)
    assert result is not None
    assert result.volume == 0
    for name in ("last_price_e4", "open_price_e4", "prev_close_e4", "source_time_ns"):
        assert not result.HasField(name), name


def test_levels_without_a_price_are_dropped() -> None:
    record = quote("600000.SH", bids=((10.4, 1), (0.0, 9), (10.3, 2)), asks=((0.0, 0),))
    result = convert.snapshot(record, "600000.SH", RECEIVED)
    assert result is not None
    assert [level.price_e4 for level in result.bids] == [104_000, 103_000]
    assert list(result.asks) == []


def test_float_noise_is_tolerated_but_a_real_fraction_is_not() -> None:
    assert convert.price_e4(0.1 + 0.2) == 3_000
    assert convert.price_e4("11.005") == 110_050
    assert convert.price_e4(11) == 110_000
    for value in (10.00005, "10.00001", float("nan"), float("inf"), -1.0, True, None, 1e30):
        with pytest.raises(convert.ConvertError):
            convert.price_e4(value)


@pytest.mark.parametrize(
    "changes",
    [
        {"last_price": 0.0},
        {"open_price": 0.0},
        {"last_price": 10.00005},
        {"total_hand": -1},
        {"total_hand": 1.5},
        {"buy_levels": [Level(10.0, 1), Level(10.0, 1)]},
        {"buy_levels": [Level(10.0, 1), Level(10.1, 1)]},
        {"sell_levels": [Level(10.5, 1), Level(10.4, 1)]},
        {"sell_levels": [Level(10.5, -1)]},
        {"sell_levels": [Level(11.0 + i, 1) for i in range(6)]},
    ],
    ids=[
        "缺最新价",
        "缺开盘价",
        "价格精度",
        "负成交量",
        "非整数成交量",
        "买价重复",
        "买价递增",
        "卖价递减",
        "负挂单",
        "六档",
    ],
)
def test_bad_snapshots_are_rejected(changes: dict[str, object]) -> None:
    record = replace(quote("600000.SH"), **changes)  # pyright: ignore[reportArgumentType]
    with pytest.raises(convert.ConvertError):
        convert.snapshot(record, "600000.SH", RECEIVED)


def test_a_clock_more_than_five_minutes_ahead_belongs_to_an_earlier_day() -> None:
    kept = convert.snapshot(quote("600000.SH", clock=100500), "600000.SH", RECEIVED)
    assert kept is not None and kept.source_time_ns == ns("2030-01-02T10:05:00")
    assert convert.snapshot(quote("600000.SH", clock=100501), "600000.SH", RECEIVED) is None
    assert convert.snapshot(quote("600000.SH", clock=150000), "600000.SH", ns("2030-01-03T09:10:00")) is None


@pytest.mark.parametrize("clock", [0, -1, 246000, 106000, 100060, 1_000_000])
def test_an_invalid_clock_gives_no_source_time(clock: int) -> None:
    result = convert.snapshot(quote("600000.SH", clock=clock), "600000.SH", RECEIVED)
    assert result is not None and not result.HasField("source_time_ns")


def test_stock_bar_volume_is_already_shares() -> None:
    result = convert.minute_bars([bar("2030-01-02", "09:31", price=10_500, volume=12_345.0)], "600000.SH", DAY)
    assert result is not None
    (only,) = result
    assert only.start_time_ns == ns("2030-01-02T09:30:00")
    assert (only.open_price_e4, only.high_price_e4, only.low_price_e4, only.close_price_e4) == (
        105_000,
        105_300,
        104_800,
        105_100,
    )
    assert only.volume == 12_345


def test_etf_bar_keeps_three_decimals_and_shares() -> None:
    result = convert.minute_bars([bar("2030-01-02", "09:31", price=2_345, volume=700)], "510300.SH", DAY)
    assert result is not None
    assert (result[0].open_price_e4, result[0].high_price_e4, result[0].low_price_e4) == (23_450, 23_750, 23_250)
    assert result[0].volume == 700


@pytest.mark.parametrize(
    "changes",
    [
        {"volume_wire_value": -1.0},
        {"volume_wire_value": 100.5},
        {"volume_wire_value": float("nan")},
        {"open_price_milli": 10_000.5},
        {"low_price_milli": 0},
        {"high_price_milli": 9_000},
        {"close_price_milli": 20_000},
    ],
    ids=["负数量", "非整数数量", "非数", "价格不是整数", "零价", "最高低于开盘", "收盘高于最高"],
)
def test_one_bad_bar_fails_the_whole_result(changes: dict[str, object]) -> None:
    good = bar("2030-01-02", "09:31")
    broken = replace(bar("2030-01-02", "09:32"), **changes)  # pyright: ignore[reportArgumentType]
    with pytest.raises(convert.ConvertError):
        convert.minute_bars([good, broken], "600000.SH", DAY)


def test_end_labels_become_start_times_around_the_session_edges() -> None:
    ends = ["09:31", "11:30", "13:01", "15:00", "15:06", "15:30"]  # 后两根是盘后固定价格交易
    result = convert.minute_bars([bar("2030-01-02", end) for end in ends], "600000.SH", DAY)
    assert result is not None
    assert [item.start_time_ns for item in result] == [
        ns(f"2030-01-02T{start}:00") for start in ("09:30", "11:29", "13:00", "14:59")
    ]


@pytest.mark.parametrize(
    "ends",
    [["09:30"], ["11:31"], ["13:00"], ["15:01"], ["15:05"], ["09:32", "09:31"], ["09:31", "09:31"]],
    ids=["开盘前", "午休", "下午第一根之前", "收盘后一分钟", "15点04分开始", "乱序", "重复"],
)
def test_illegal_positions_and_order_are_rejected(ends: list[str]) -> None:
    with pytest.raises(convert.ConvertError):
        convert.minute_bars([bar("2030-01-02", end) for end in ends], "600000.SH", DAY)


def test_a_time_without_zone_or_with_seconds_is_rejected() -> None:
    good = bar("2030-01-02", "09:31")
    for moment in (good.time.replace(tzinfo=None), good.time.replace(second=1)):
        with pytest.raises(convert.ConvertError):
            convert.minute_bars([replace(good, time=moment)], "600000.SH", DAY)


def test_only_the_requested_date_is_returned() -> None:
    source = [bar("2030-01-01", "14:00"), bar("2030-01-02", "09:31")]
    result = convert.minute_bars(source, "600000.SH", DAY)
    assert result is not None and [item.start_time_ns for item in result] == [ns("2030-01-02T09:30:00")]
    assert convert.minute_bars(source[:1], "600000.SH", DAY) is None
