"""代码、日期、价格、时间转换与内容校验。数据人工编造。"""

from __future__ import annotations

from collections.abc import Callable
from datetime import UTC, date, datetime, timedelta
from typing import Any

import pytest

from duohelm_baostock import convert
from duohelm_baostock.convert import ConvertError

CODE = "sh.600000"
START, END = date(2030, 1, 2), date(2030, 1, 10)


def daily(day: str = "2030-01-02", **changes: str) -> list[str]:
    row = {
        "date": day,
        "code": CODE,
        "open": "10.0000000000",
        "high": "10.5",
        "low": "9.9",
        "close": "10.2",
        "volume": "12300",
        "tradestatus": "1",
    } | changes
    return [row[name] for name in convert.DAILY_FIELDS]


def suspended(day: str, **changes: str) -> list[str]:
    halted = {"open": "", "high": "0", "low": "", "close": "0", "volume": "", "tradestatus": "0"}
    return daily(day, **(halted | changes))


def minute(day: str = "2030-01-02", end: str = "0935", **changes: str) -> list[str]:
    row = {
        "date": day,
        "time": day.replace("-", "") + end + "00000",
        "code": CODE,
        "open": "10",
        "high": "10.1",
        "low": "9.9",
        "close": "10",
        "volume": "100",
    } | changes
    return [row[name] for name in convert.FIVE_MINUTE_FIELDS]


def idle(day: str, end: str, **changes: str) -> list[str]:
    return minute(day, end, **({"open": "0", "high": "0", "low": "0", "close": "0", "volume": "0"} | changes))


def days(*rows: list[str]) -> list[Any]:
    return convert.daily_bars(convert.DAILY_FIELDS, list(rows), CODE, START, END)


def minutes(*rows: list[str]) -> list[Any]:
    return convert.five_minute_bars(convert.FIVE_MINUTE_FIELDS, list(rows), CODE, START, END)


@pytest.mark.parametrize(
    ("symbol", "code"),
    [
        ("600000.SH", "sh.600000"),
        ("510300.SH", "sh.510300"),
        ("000001.SZ", "sz.000001"),
        ("300750.SZ", "sz.300750"),
        ("159915.SZ", "sz.159915"),
    ],
)
def test_source_code(symbol: str, code: str) -> None:
    assert convert.source_code(symbol) == code


@pytest.mark.parametrize(
    "symbol",
    [
        "000001.SH",
        "399001.SZ",
        "200001.SZ",
        "900901.SH",
        "430047.BJ",
        "160706.SZ",
        "sh.600000",
        "600000.sh",
        "600000",
        "60000.SH",
        "6000000.SH",
        " 600000.SH",
        "600000.SH\n",
        "６00000.SH",
        "",
    ],
)
def test_source_code_rejects_indexes_and_other_spellings(symbol: str) -> None:
    with pytest.raises(ValueError):
        convert.source_code(symbol)


def test_etf_ranges() -> None:
    symbols = ("510300.SH", "159915.SZ", "600000.SH", "000001.SZ")
    assert [convert.is_etf(s) for s in symbols] == [True, True, False, False]


def test_parse_date() -> None:
    assert convert.parse_date("2030-02-28") == date(2030, 2, 28)
    for text in ("20300228", "2030-2-28", "2030-02-30", "2030-W05-1", "2030-02-28 ", ""):
        with pytest.raises(ValueError):
            convert.parse_date(text)


@pytest.mark.parametrize(
    ("text", "value"), [("10", 100000), ("9.1000000000", 91000), ("0.0001", 1), ("1234.5678", 12345678)]
)
def test_price(text: str, value: int) -> None:
    assert convert.price_e4(text) == value


@pytest.mark.parametrize(
    "text", ["", "10.00005", "-1", "+1", "1e3", " 1", "1_000", "NaN", "Infinity", ".5", "1.", "１", "9" * 19]
)
def test_price_rejects(text: str) -> None:
    with pytest.raises(ConvertError):
        convert.price_e4(text)


def test_volume() -> None:
    assert convert.volume_shares("0") == 0
    assert convert.volume_shares("123456789012") == 123456789012
    for text in ("", "-1", "1.0", "1,000", "9" * 20, str(2**63)):
        with pytest.raises(ConvertError):
            convert.volume_shares(text)


def test_factor() -> None:
    assert convert.factor_e8("1.000000") == 100_000_000
    assert convert.factor_e8("12.3456789049") == 1_234_567_890
    assert convert.factor_e8("0.000000005") == 1  # 四舍五入
    for text in ("0", "0.000000004", "-1", "", "abc"):
        with pytest.raises(ConvertError):
            convert.factor_e8(text)


def test_daily_bars() -> None:
    first, second = days(daily(), daily("2030-01-03"))
    assert (first.trade_date, second.trade_date) == ("2030-01-02", "2030-01-03")
    assert not first.HasField("start_time_ns")
    prices = (first.open_price_e4, first.high_price_e4, first.low_price_e4, first.close_price_e4, first.volume)
    assert prices == (100000, 105000, 99000, 102000, 12300)


def test_daily_suspended_days_are_filtered() -> None:
    bars = days(daily(), suspended("2030-01-03"), daily("2030-01-04"))
    assert [b.trade_date for b in bars] == ["2030-01-02", "2030-01-04"]
    assert days(suspended("2030-01-03"), suspended("2030-01-04")) == []


@pytest.mark.parametrize(
    "rows",
    [
        [daily(code="sz.000001")],
        [suspended("2030-01-03", code="sz.000001")],
        [daily("2030-01-01")],
        [suspended("2030-01-11")],
        [suspended("2030-1-3")],
        [daily(), daily()],
        [daily("2030-01-03"), daily("2030-01-02")],
        [daily("2030-01-03"), suspended("2030-01-03")],
        [daily(tradestatus="")],
        [daily(tradestatus="2")],
        [daily(low="0")],
        [daily(low="10.1")],
        [daily(high="10.1")],
        [daily(close="")],
        [daily(volume="")],
        [daily(volume="-1")],
        [daily()[:-1]],
    ],
    ids=[
        "代码",
        "停牌行代码",
        "早于范围",
        "停牌行晚于范围",
        "停牌行日期写法",
        "重复",
        "乱序",
        "停牌行重复",
        "状态为空",
        "状态未知",
        "价格为零",
        "低于最低价",
        "高于最高价",
        "收盘为空",
        "量为空",
        "量为负",
        "缺列",
    ],
)
def test_daily_rejects(rows: list[list[str]]) -> None:
    with pytest.raises(ConvertError):
        days(*rows)


def test_five_minute_bars_are_labelled_by_start_time() -> None:
    bars = minutes(minute(end="0935"), minute(end="1130"), minute(end="1305"), minute(end="1500"))
    starts = [datetime.fromtimestamp(b.start_time_ns / 1e9, tz=UTC) for b in bars]
    # +08:00 的 09:30、11:25、13:00、14:55。
    assert [(s + timedelta(hours=8)).strftime("%H:%M") for s in starts] == ["09:30", "11:25", "13:00", "14:55"]
    assert bars[0].start_time_ns == int(datetime(2030, 1, 2, 1, 30, tzinfo=UTC).timestamp()) * 10**9
    assert {b.trade_date for b in bars} == {"2030-01-02"}


def test_a_full_day_has_48_slots() -> None:
    morning = [f"{(575 + 5 * i) // 60:02d}{(575 + 5 * i) % 60:02d}" for i in range(24)]
    afternoon = [f"{(785 + 5 * i) // 60:02d}{(785 + 5 * i) % 60:02d}" for i in range(24)]
    assert (morning[0], morning[-1], afternoon[0], afternoon[-1]) == ("0935", "1130", "1305", "1500")
    assert len(minutes(*[minute(end=t) for t in morning + afternoon])) == 48


def test_five_minute_suspended_day_is_filtered() -> None:
    bars = minutes(
        minute("2030-01-02"),
        idle("2030-01-03", "0935"),
        idle("2030-01-03", "0940"),
        minute("2030-01-04"),
    )
    assert [b.trade_date for b in bars] == ["2030-01-02", "2030-01-04"]
    assert minutes(idle("2030-01-03", "0935"), idle("2030-01-03", "0940")) == []
    # 有成交的日子里某一根量为 0 照常返回。
    assert [b.volume for b in minutes(minute(end="0935"), minute(end="0940", volume="0"))] == [100, 0]


@pytest.mark.parametrize(
    "rows",
    [
        [minute(code="sz.000001")],
        [idle("2030-01-03", "0935", code="sz.000001")],
        [minute("2030-01-11")],
        [idle("2030-01-01", "0935")],
        [idle("2030-01-03", "0935", date="2030/01/03")],
        [minute(end="0930")],
        [minute(end="0933")],
        [minute(end="1135")],
        [minute(end="1300")],
        [minute(end="1505")],
        [idle("2030-01-03", "2500")],
        [minute(time="20300103093500000")],
        [minute(time="20300102093501000")],
        [minute(time="202301020935")],
        [minute(), minute()],
        [minute(end="0940"), minute(end="0935")],
        [minute("2030-01-03"), minute("2030-01-02")],
        [idle("2030-01-03", "0935"), idle("2030-01-03", "0935")],
        [minute(), idle("2030-01-02", "0940")],
        [minute(), minute(end="0940", volume="")],
        [idle("2030-01-03", "0935", volume="")],
        [minute(open="x")],
    ],
    ids=[
        "代码",
        "停牌行代码",
        "晚于范围",
        "停牌行早于范围",
        "停牌行日期写法",
        "开盘前",
        "非整点位",
        "午休",
        "下午开盘时刻",
        "盘后",
        "停牌行时刻",
        "时刻与日期不符",
        "带秒",
        "时刻长度",
        "重复",
        "乱序",
        "跨日乱序",
        "停牌行重复",
        "成交日里价格为零",
        "成交日里量为空",
        "整天量为空不算停牌",
        "坏数字",
    ],
)
def test_five_minute_rejects(rows: list[list[str]]) -> None:
    with pytest.raises(ConvertError):
        minutes(*rows)


# 每类数据各一个“只给列名、没有行”的调用。
COLUMN_CHECKS: list[Callable[[list[str]], object]] = [
    lambda fields: convert.daily_bars(fields, [], CODE, START, END),
    lambda fields: convert.five_minute_bars(fields, [], CODE, START, END),
    lambda fields: convert.adjust_factors(fields, [], CODE, START, END),
    lambda fields: convert.calendar_days(fields, [], START, END),
    lambda fields: convert.constituents(fields, []),
]


@pytest.mark.parametrize("convert_rows", COLUMN_CHECKS, ids=["日线", "5分钟线", "复权因子", "日历", "成分股"])
def test_columns_must_match(convert_rows: Callable[[list[str]], object]) -> None:
    with pytest.raises(ConvertError, match="列名"):
        convert_rows(["code", "date"])


def factor(day: str, value: str = "1.5", code: str = CODE) -> list[str]:
    return [code, day, "0.5", value, value]


def factors(*rows: list[str]) -> list[Any]:
    return convert.adjust_factors(convert.FACTOR_FIELDS, list(rows), CODE, START, END)


def test_adjust_factors_use_the_back_adjust_column() -> None:
    result = factors(factor("2030-01-03", "1.234567"), factor("2030-01-06", "2"))
    assert [(f.ex_date, f.back_factor_e8) for f in result] == [
        ("2030-01-03", 123_456_700),
        ("2030-01-06", 200_000_000),
    ]


@pytest.mark.parametrize(
    "rows",
    [
        [factor("2030-01-03", code="sz.000001")],
        [factor("2030-01-11")],
        [factor("2030-01-03"), factor("2030-01-03")],
        [factor("2030-01-06"), factor("2030-01-03")],
        [factor("2030-01-03", "0")],
    ],
    ids=["代码", "范围外", "重复", "乱序", "因子为零"],
)
def test_adjust_factors_reject(rows: list[list[str]]) -> None:
    with pytest.raises(ConvertError):
        factors(*rows)


def calendar(*rows: list[str]) -> list[Any]:
    return convert.calendar_days(convert.CALENDAR_FIELDS, list(rows), START, END)


def test_calendar_does_not_fill_gaps() -> None:
    result = calendar(["2030-01-02", "1"], ["2030-01-05", "0"])
    assert [(d.date, d.is_trading_day) for d in result] == [("2030-01-02", True), ("2030-01-05", False)]


@pytest.mark.parametrize(
    "rows",
    [
        [["2030-01-02", ""]],
        [["2030-01-02", "2"]],
        [["2030-01-11", "1"]],
        [["2030-01-02", "1"], ["2030-01-02", "1"]],
        [["2030-01-03", "1"], ["2030-01-02", "1"]],
        [["bad", "1"]],
    ],
    ids=["空", "未知值", "范围外", "重复", "乱序", "坏日期"],
)
def test_calendar_rejects(rows: list[list[str]]) -> None:
    with pytest.raises(ConvertError):
        calendar(*rows)


def csi300(count: int = 300) -> list[list[str]]:
    return [["2030-01-05", f"sh.6{i:05d}" if i % 2 else f"sz.{i:06d}", "名称"] for i in range(count)]


def changed(index: int, column: int, value: str) -> list[list[str]]:
    rows = csi300()
    rows[index][column] = value
    return rows


def test_constituents() -> None:
    symbols, update_date = convert.constituents(convert.CONSTITUENT_FIELDS, csi300())
    assert (len(symbols), symbols[:2], update_date) == (300, ["000000.SZ", "600001.SH"], "2030-01-05")


@pytest.mark.parametrize(
    "rows",
    [
        [],
        csi300(299),
        csi300(301),
        changed(2, 1, "sz.000000"),
        changed(1, 1, "sh.000001"),
        changed(1, 1, "sh.510300"),
        changed(1, 1, "sz.399001"),
        changed(1, 1, "600001.SH"),
        changed(7, 0, "2030-01-06"),
        [["bad", code, name] for _, code, name in csi300()],
    ],
    ids=["空", "299只", "301只", "重复", "指数", "ETF", "深市指数", "代码写法", "日期不一致", "日期不合法"],
)
def test_constituents_reject(rows: list[list[str]]) -> None:
    with pytest.raises(ConvertError):
        convert.constituents(convert.CONSTITUENT_FIELDS, rows)
