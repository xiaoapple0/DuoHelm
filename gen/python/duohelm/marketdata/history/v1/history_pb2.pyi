from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from collections.abc import Iterable as _Iterable, Mapping as _Mapping
from typing import ClassVar as _ClassVar, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class BarInterval(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    BAR_INTERVAL_UNSPECIFIED: _ClassVar[BarInterval]
    BAR_INTERVAL_FIVE_MINUTES: _ClassVar[BarInterval]
    BAR_INTERVAL_DAY: _ClassVar[BarInterval]

class Index(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    INDEX_UNSPECIFIED: _ClassVar[Index]
    INDEX_CSI300: _ClassVar[Index]
BAR_INTERVAL_UNSPECIFIED: BarInterval
BAR_INTERVAL_FIVE_MINUTES: BarInterval
BAR_INTERVAL_DAY: BarInterval
INDEX_UNSPECIFIED: Index
INDEX_CSI300: Index

class ListBarsRequest(_message.Message):
    __slots__ = ("symbol", "interval", "start_date", "end_date", "max_upstream_requests")
    SYMBOL_FIELD_NUMBER: _ClassVar[int]
    INTERVAL_FIELD_NUMBER: _ClassVar[int]
    START_DATE_FIELD_NUMBER: _ClassVar[int]
    END_DATE_FIELD_NUMBER: _ClassVar[int]
    MAX_UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    symbol: str
    interval: BarInterval
    start_date: str
    end_date: str
    max_upstream_requests: int
    def __init__(self, symbol: _Optional[str] = ..., interval: _Optional[_Union[BarInterval, str]] = ..., start_date: _Optional[str] = ..., end_date: _Optional[str] = ..., max_upstream_requests: _Optional[int] = ...) -> None: ...

class ListBarsResponse(_message.Message):
    __slots__ = ("bars", "upstream_requests")
    BARS_FIELD_NUMBER: _ClassVar[int]
    UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    bars: _containers.RepeatedCompositeFieldContainer[Bar]
    upstream_requests: int
    def __init__(self, bars: _Optional[_Iterable[_Union[Bar, _Mapping]]] = ..., upstream_requests: _Optional[int] = ...) -> None: ...

class Bar(_message.Message):
    __slots__ = ("trade_date", "start_time_ns", "open_price_e4", "high_price_e4", "low_price_e4", "close_price_e4", "volume")
    TRADE_DATE_FIELD_NUMBER: _ClassVar[int]
    START_TIME_NS_FIELD_NUMBER: _ClassVar[int]
    OPEN_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    HIGH_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    LOW_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    CLOSE_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    VOLUME_FIELD_NUMBER: _ClassVar[int]
    trade_date: str
    start_time_ns: int
    open_price_e4: int
    high_price_e4: int
    low_price_e4: int
    close_price_e4: int
    volume: int
    def __init__(self, trade_date: _Optional[str] = ..., start_time_ns: _Optional[int] = ..., open_price_e4: _Optional[int] = ..., high_price_e4: _Optional[int] = ..., low_price_e4: _Optional[int] = ..., close_price_e4: _Optional[int] = ..., volume: _Optional[int] = ...) -> None: ...

class ListAdjustFactorsRequest(_message.Message):
    __slots__ = ("symbol", "start_date", "end_date", "max_upstream_requests")
    SYMBOL_FIELD_NUMBER: _ClassVar[int]
    START_DATE_FIELD_NUMBER: _ClassVar[int]
    END_DATE_FIELD_NUMBER: _ClassVar[int]
    MAX_UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    symbol: str
    start_date: str
    end_date: str
    max_upstream_requests: int
    def __init__(self, symbol: _Optional[str] = ..., start_date: _Optional[str] = ..., end_date: _Optional[str] = ..., max_upstream_requests: _Optional[int] = ...) -> None: ...

class ListAdjustFactorsResponse(_message.Message):
    __slots__ = ("factors", "upstream_requests")
    FACTORS_FIELD_NUMBER: _ClassVar[int]
    UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    factors: _containers.RepeatedCompositeFieldContainer[AdjustFactor]
    upstream_requests: int
    def __init__(self, factors: _Optional[_Iterable[_Union[AdjustFactor, _Mapping]]] = ..., upstream_requests: _Optional[int] = ...) -> None: ...

class AdjustFactor(_message.Message):
    __slots__ = ("ex_date", "back_factor_e8")
    EX_DATE_FIELD_NUMBER: _ClassVar[int]
    BACK_FACTOR_E8_FIELD_NUMBER: _ClassVar[int]
    ex_date: str
    back_factor_e8: int
    def __init__(self, ex_date: _Optional[str] = ..., back_factor_e8: _Optional[int] = ...) -> None: ...

class ListCalendarDaysRequest(_message.Message):
    __slots__ = ("start_date", "end_date", "max_upstream_requests")
    START_DATE_FIELD_NUMBER: _ClassVar[int]
    END_DATE_FIELD_NUMBER: _ClassVar[int]
    MAX_UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    start_date: str
    end_date: str
    max_upstream_requests: int
    def __init__(self, start_date: _Optional[str] = ..., end_date: _Optional[str] = ..., max_upstream_requests: _Optional[int] = ...) -> None: ...

class ListCalendarDaysResponse(_message.Message):
    __slots__ = ("days", "upstream_requests")
    DAYS_FIELD_NUMBER: _ClassVar[int]
    UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    days: _containers.RepeatedCompositeFieldContainer[CalendarDay]
    upstream_requests: int
    def __init__(self, days: _Optional[_Iterable[_Union[CalendarDay, _Mapping]]] = ..., upstream_requests: _Optional[int] = ...) -> None: ...

class CalendarDay(_message.Message):
    __slots__ = ("date", "is_trading_day")
    DATE_FIELD_NUMBER: _ClassVar[int]
    IS_TRADING_DAY_FIELD_NUMBER: _ClassVar[int]
    date: str
    is_trading_day: bool
    def __init__(self, date: _Optional[str] = ..., is_trading_day: _Optional[bool] = ...) -> None: ...

class ListIndexConstituentsRequest(_message.Message):
    __slots__ = ("index", "max_upstream_requests")
    INDEX_FIELD_NUMBER: _ClassVar[int]
    MAX_UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    index: Index
    max_upstream_requests: int
    def __init__(self, index: _Optional[_Union[Index, str]] = ..., max_upstream_requests: _Optional[int] = ...) -> None: ...

class ListIndexConstituentsResponse(_message.Message):
    __slots__ = ("symbols", "update_date", "upstream_requests")
    SYMBOLS_FIELD_NUMBER: _ClassVar[int]
    UPDATE_DATE_FIELD_NUMBER: _ClassVar[int]
    UPSTREAM_REQUESTS_FIELD_NUMBER: _ClassVar[int]
    symbols: _containers.RepeatedScalarFieldContainer[str]
    update_date: str
    upstream_requests: int
    def __init__(self, symbols: _Optional[_Iterable[str]] = ..., update_date: _Optional[str] = ..., upstream_requests: _Optional[int] = ...) -> None: ...
