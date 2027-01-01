from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from collections.abc import Iterable as _Iterable, Mapping as _Mapping
from typing import ClassVar as _ClassVar, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class ConnectionState(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    CONNECTION_STATE_UNSPECIFIED: _ClassVar[ConnectionState]
    CONNECTION_STATE_CONNECTING: _ClassVar[ConnectionState]
    CONNECTION_STATE_CONNECTED: _ClassVar[ConnectionState]
    CONNECTION_STATE_INTERRUPTED: _ClassVar[ConnectionState]
CONNECTION_STATE_UNSPECIFIED: ConnectionState
CONNECTION_STATE_CONNECTING: ConnectionState
CONNECTION_STATE_CONNECTED: ConnectionState
CONNECTION_STATE_INTERRUPTED: ConnectionState

class SubscribeRequest(_message.Message):
    __slots__ = ("symbols",)
    SYMBOLS_FIELD_NUMBER: _ClassVar[int]
    symbols: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, symbols: _Optional[_Iterable[str]] = ...) -> None: ...

class SubscribeResponse(_message.Message):
    __slots__ = ("snapshots", "status")
    SNAPSHOTS_FIELD_NUMBER: _ClassVar[int]
    STATUS_FIELD_NUMBER: _ClassVar[int]
    snapshots: SnapshotBatch
    status: SourceStatus
    def __init__(self, snapshots: _Optional[_Union[SnapshotBatch, _Mapping]] = ..., status: _Optional[_Union[SourceStatus, _Mapping]] = ...) -> None: ...

class SnapshotBatch(_message.Message):
    __slots__ = ("snapshots",)
    SNAPSHOTS_FIELD_NUMBER: _ClassVar[int]
    snapshots: _containers.RepeatedCompositeFieldContainer[Snapshot]
    def __init__(self, snapshots: _Optional[_Iterable[_Union[Snapshot, _Mapping]]] = ...) -> None: ...

class Snapshot(_message.Message):
    __slots__ = ("symbol", "received_at_ns", "source_time_ns", "last_price_e4", "open_price_e4", "prev_close_e4", "volume", "bids", "asks")
    SYMBOL_FIELD_NUMBER: _ClassVar[int]
    RECEIVED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    SOURCE_TIME_NS_FIELD_NUMBER: _ClassVar[int]
    LAST_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    OPEN_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    PREV_CLOSE_E4_FIELD_NUMBER: _ClassVar[int]
    VOLUME_FIELD_NUMBER: _ClassVar[int]
    BIDS_FIELD_NUMBER: _ClassVar[int]
    ASKS_FIELD_NUMBER: _ClassVar[int]
    symbol: str
    received_at_ns: int
    source_time_ns: int
    last_price_e4: int
    open_price_e4: int
    prev_close_e4: int
    volume: int
    bids: _containers.RepeatedCompositeFieldContainer[Level]
    asks: _containers.RepeatedCompositeFieldContainer[Level]
    def __init__(self, symbol: _Optional[str] = ..., received_at_ns: _Optional[int] = ..., source_time_ns: _Optional[int] = ..., last_price_e4: _Optional[int] = ..., open_price_e4: _Optional[int] = ..., prev_close_e4: _Optional[int] = ..., volume: _Optional[int] = ..., bids: _Optional[_Iterable[_Union[Level, _Mapping]]] = ..., asks: _Optional[_Iterable[_Union[Level, _Mapping]]] = ...) -> None: ...

class Level(_message.Message):
    __slots__ = ("price_e4", "volume")
    PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    VOLUME_FIELD_NUMBER: _ClassVar[int]
    price_e4: int
    volume: int
    def __init__(self, price_e4: _Optional[int] = ..., volume: _Optional[int] = ...) -> None: ...

class SourceStatus(_message.Message):
    __slots__ = ("connections",)
    CONNECTIONS_FIELD_NUMBER: _ClassVar[int]
    connections: _containers.RepeatedCompositeFieldContainer[Connection]
    def __init__(self, connections: _Optional[_Iterable[_Union[Connection, _Mapping]]] = ...) -> None: ...

class Connection(_message.Message):
    __slots__ = ("id", "state", "state_changed_at_ns", "detail", "assigned_symbols", "live_symbols")
    ID_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    STATE_CHANGED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    DETAIL_FIELD_NUMBER: _ClassVar[int]
    ASSIGNED_SYMBOLS_FIELD_NUMBER: _ClassVar[int]
    LIVE_SYMBOLS_FIELD_NUMBER: _ClassVar[int]
    id: int
    state: ConnectionState
    state_changed_at_ns: int
    detail: str
    assigned_symbols: _containers.RepeatedScalarFieldContainer[str]
    live_symbols: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, id: _Optional[int] = ..., state: _Optional[_Union[ConnectionState, str]] = ..., state_changed_at_ns: _Optional[int] = ..., detail: _Optional[str] = ..., assigned_symbols: _Optional[_Iterable[str]] = ..., live_symbols: _Optional[_Iterable[str]] = ...) -> None: ...

class GetIntradayBarsRequest(_message.Message):
    __slots__ = ("symbol", "trade_date")
    SYMBOL_FIELD_NUMBER: _ClassVar[int]
    TRADE_DATE_FIELD_NUMBER: _ClassVar[int]
    symbol: str
    trade_date: str
    def __init__(self, symbol: _Optional[str] = ..., trade_date: _Optional[str] = ...) -> None: ...

class GetIntradayBarsResponse(_message.Message):
    __slots__ = ("as_of_ns", "bars")
    AS_OF_NS_FIELD_NUMBER: _ClassVar[int]
    BARS_FIELD_NUMBER: _ClassVar[int]
    as_of_ns: int
    bars: _containers.RepeatedCompositeFieldContainer[Bar]
    def __init__(self, as_of_ns: _Optional[int] = ..., bars: _Optional[_Iterable[_Union[Bar, _Mapping]]] = ...) -> None: ...

class Bar(_message.Message):
    __slots__ = ("start_time_ns", "open_price_e4", "high_price_e4", "low_price_e4", "close_price_e4", "volume")
    START_TIME_NS_FIELD_NUMBER: _ClassVar[int]
    OPEN_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    HIGH_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    LOW_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    CLOSE_PRICE_E4_FIELD_NUMBER: _ClassVar[int]
    VOLUME_FIELD_NUMBER: _ClassVar[int]
    start_time_ns: int
    open_price_e4: int
    high_price_e4: int
    low_price_e4: int
    close_price_e4: int
    volume: int
    def __init__(self, start_time_ns: _Optional[int] = ..., open_price_e4: _Optional[int] = ..., high_price_e4: _Optional[int] = ..., low_price_e4: _Optional[int] = ..., close_price_e4: _Optional[int] = ..., volume: _Optional[int] = ...) -> None: ...
