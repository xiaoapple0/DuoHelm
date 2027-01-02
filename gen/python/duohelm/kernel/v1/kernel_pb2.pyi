from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from collections.abc import Iterable as _Iterable, Mapping as _Mapping
from typing import ClassVar as _ClassVar, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class PluginState(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    PLUGIN_STATE_UNSPECIFIED: _ClassVar[PluginState]
    PLUGIN_STATE_OFF: _ClassVar[PluginState]
    PLUGIN_STATE_STARTING: _ClassVar[PluginState]
    PLUGIN_STATE_ACTIVE: _ClassVar[PluginState]
    PLUGIN_STATE_PAUSED: _ClassVar[PluginState]
    PLUGIN_STATE_FAILED: _ClassVar[PluginState]
    PLUGIN_STATE_INCOMPATIBLE: _ClassVar[PluginState]

class GatewayState(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    GATEWAY_STATE_UNSPECIFIED: _ClassVar[GatewayState]
    GATEWAY_STATE_LOCKED: _ClassVar[GatewayState]
    GATEWAY_STATE_OFFLINE: _ClassVar[GatewayState]
    GATEWAY_STATE_RECONCILING: _ClassVar[GatewayState]
    GATEWAY_STATE_ONLINE: _ClassVar[GatewayState]
PLUGIN_STATE_UNSPECIFIED: PluginState
PLUGIN_STATE_OFF: PluginState
PLUGIN_STATE_STARTING: PluginState
PLUGIN_STATE_ACTIVE: PluginState
PLUGIN_STATE_PAUSED: PluginState
PLUGIN_STATE_FAILED: PluginState
PLUGIN_STATE_INCOMPATIBLE: PluginState
GATEWAY_STATE_UNSPECIFIED: GatewayState
GATEWAY_STATE_LOCKED: GatewayState
GATEWAY_STATE_OFFLINE: GatewayState
GATEWAY_STATE_RECONCILING: GatewayState
GATEWAY_STATE_ONLINE: GatewayState

class HaltState(_message.Message):
    __slots__ = ("halted", "since_ns", "reason", "by_client")
    HALTED_FIELD_NUMBER: _ClassVar[int]
    SINCE_NS_FIELD_NUMBER: _ClassVar[int]
    REASON_FIELD_NUMBER: _ClassVar[int]
    BY_CLIENT_FIELD_NUMBER: _ClassVar[int]
    halted: bool
    since_ns: int
    reason: str
    by_client: str
    def __init__(self, halted: _Optional[bool] = ..., since_ns: _Optional[int] = ..., reason: _Optional[str] = ..., by_client: _Optional[str] = ...) -> None: ...

class PluginCounts(_message.Message):
    __slots__ = ("off", "starting", "active", "paused", "failed", "incompatible")
    OFF_FIELD_NUMBER: _ClassVar[int]
    STARTING_FIELD_NUMBER: _ClassVar[int]
    ACTIVE_FIELD_NUMBER: _ClassVar[int]
    PAUSED_FIELD_NUMBER: _ClassVar[int]
    FAILED_FIELD_NUMBER: _ClassVar[int]
    INCOMPATIBLE_FIELD_NUMBER: _ClassVar[int]
    off: int
    starting: int
    active: int
    paused: int
    failed: int
    incompatible: int
    def __init__(self, off: _Optional[int] = ..., starting: _Optional[int] = ..., active: _Optional[int] = ..., paused: _Optional[int] = ..., failed: _Optional[int] = ..., incompatible: _Optional[int] = ...) -> None: ...

class PluginInfo(_message.Message):
    __slots__ = ("name", "plugin_id", "state", "reason", "auto_paused", "consecutive_failures", "launches", "in_backoff", "disabled")
    NAME_FIELD_NUMBER: _ClassVar[int]
    PLUGIN_ID_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    REASON_FIELD_NUMBER: _ClassVar[int]
    AUTO_PAUSED_FIELD_NUMBER: _ClassVar[int]
    CONSECUTIVE_FAILURES_FIELD_NUMBER: _ClassVar[int]
    LAUNCHES_FIELD_NUMBER: _ClassVar[int]
    IN_BACKOFF_FIELD_NUMBER: _ClassVar[int]
    DISABLED_FIELD_NUMBER: _ClassVar[int]
    name: str
    plugin_id: str
    state: PluginState
    reason: str
    auto_paused: bool
    consecutive_failures: int
    launches: int
    in_backoff: bool
    disabled: bool
    def __init__(self, name: _Optional[str] = ..., plugin_id: _Optional[str] = ..., state: _Optional[_Union[PluginState, str]] = ..., reason: _Optional[str] = ..., auto_paused: _Optional[bool] = ..., consecutive_failures: _Optional[int] = ..., launches: _Optional[int] = ..., in_backoff: _Optional[bool] = ..., disabled: _Optional[bool] = ...) -> None: ...

class GetStatusRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class GetStatusResponse(_message.Message):
    __slots__ = ("kernel_version", "api_version", "started_at_ns", "halt", "plugins", "task_count")
    KERNEL_VERSION_FIELD_NUMBER: _ClassVar[int]
    API_VERSION_FIELD_NUMBER: _ClassVar[int]
    STARTED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    HALT_FIELD_NUMBER: _ClassVar[int]
    PLUGINS_FIELD_NUMBER: _ClassVar[int]
    TASK_COUNT_FIELD_NUMBER: _ClassVar[int]
    kernel_version: str
    api_version: int
    started_at_ns: int
    halt: HaltState
    plugins: PluginCounts
    task_count: int
    def __init__(self, kernel_version: _Optional[str] = ..., api_version: _Optional[int] = ..., started_at_ns: _Optional[int] = ..., halt: _Optional[_Union[HaltState, _Mapping]] = ..., plugins: _Optional[_Union[PluginCounts, _Mapping]] = ..., task_count: _Optional[int] = ...) -> None: ...

class ListPluginsRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class ListPluginsResponse(_message.Message):
    __slots__ = ("plugins",)
    PLUGINS_FIELD_NUMBER: _ClassVar[int]
    plugins: _containers.RepeatedCompositeFieldContainer[PluginInfo]
    def __init__(self, plugins: _Optional[_Iterable[_Union[PluginInfo, _Mapping]]] = ...) -> None: ...

class StartPluginRequest(_message.Message):
    __slots__ = ("name",)
    NAME_FIELD_NUMBER: _ClassVar[int]
    name: str
    def __init__(self, name: _Optional[str] = ...) -> None: ...

class StartPluginResponse(_message.Message):
    __slots__ = ("plugin",)
    PLUGIN_FIELD_NUMBER: _ClassVar[int]
    plugin: PluginInfo
    def __init__(self, plugin: _Optional[_Union[PluginInfo, _Mapping]] = ...) -> None: ...

class StopPluginRequest(_message.Message):
    __slots__ = ("name",)
    NAME_FIELD_NUMBER: _ClassVar[int]
    name: str
    def __init__(self, name: _Optional[str] = ...) -> None: ...

class StopPluginResponse(_message.Message):
    __slots__ = ("plugin",)
    PLUGIN_FIELD_NUMBER: _ClassVar[int]
    plugin: PluginInfo
    def __init__(self, plugin: _Optional[_Union[PluginInfo, _Mapping]] = ...) -> None: ...

class PausePluginRequest(_message.Message):
    __slots__ = ("name",)
    NAME_FIELD_NUMBER: _ClassVar[int]
    name: str
    def __init__(self, name: _Optional[str] = ...) -> None: ...

class PausePluginResponse(_message.Message):
    __slots__ = ("plugin",)
    PLUGIN_FIELD_NUMBER: _ClassVar[int]
    plugin: PluginInfo
    def __init__(self, plugin: _Optional[_Union[PluginInfo, _Mapping]] = ...) -> None: ...

class TaskInfo(_message.Message):
    __slots__ = ("id", "handler", "enabled", "trigger_summary", "next_run_ns")
    ID_FIELD_NUMBER: _ClassVar[int]
    HANDLER_FIELD_NUMBER: _ClassVar[int]
    ENABLED_FIELD_NUMBER: _ClassVar[int]
    TRIGGER_SUMMARY_FIELD_NUMBER: _ClassVar[int]
    NEXT_RUN_NS_FIELD_NUMBER: _ClassVar[int]
    id: str
    handler: str
    enabled: bool
    trigger_summary: str
    next_run_ns: int
    def __init__(self, id: _Optional[str] = ..., handler: _Optional[str] = ..., enabled: _Optional[bool] = ..., trigger_summary: _Optional[str] = ..., next_run_ns: _Optional[int] = ...) -> None: ...

class ListTasksRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class ListTasksResponse(_message.Message):
    __slots__ = ("tasks",)
    TASKS_FIELD_NUMBER: _ClassVar[int]
    tasks: _containers.RepeatedCompositeFieldContainer[TaskInfo]
    def __init__(self, tasks: _Optional[_Iterable[_Union[TaskInfo, _Mapping]]] = ...) -> None: ...

class TaskRun(_message.Message):
    __slots__ = ("run_id", "scheduled_for_ns", "started_at_ns", "finished_at_ns", "status", "reason")
    RUN_ID_FIELD_NUMBER: _ClassVar[int]
    SCHEDULED_FOR_NS_FIELD_NUMBER: _ClassVar[int]
    STARTED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    FINISHED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    STATUS_FIELD_NUMBER: _ClassVar[int]
    REASON_FIELD_NUMBER: _ClassVar[int]
    run_id: str
    scheduled_for_ns: int
    started_at_ns: int
    finished_at_ns: int
    status: str
    reason: str
    def __init__(self, run_id: _Optional[str] = ..., scheduled_for_ns: _Optional[int] = ..., started_at_ns: _Optional[int] = ..., finished_at_ns: _Optional[int] = ..., status: _Optional[str] = ..., reason: _Optional[str] = ...) -> None: ...

class ListTaskRunsRequest(_message.Message):
    __slots__ = ("task_id", "limit")
    TASK_ID_FIELD_NUMBER: _ClassVar[int]
    LIMIT_FIELD_NUMBER: _ClassVar[int]
    task_id: str
    limit: int
    def __init__(self, task_id: _Optional[str] = ..., limit: _Optional[int] = ...) -> None: ...

class ListTaskRunsResponse(_message.Message):
    __slots__ = ("runs",)
    RUNS_FIELD_NUMBER: _ClassVar[int]
    runs: _containers.RepeatedCompositeFieldContainer[TaskRun]
    def __init__(self, runs: _Optional[_Iterable[_Union[TaskRun, _Mapping]]] = ...) -> None: ...

class AuditRecord(_message.Message):
    __slots__ = ("seq", "ts_ns", "actor", "action", "payload_json", "hash_hex")
    SEQ_FIELD_NUMBER: _ClassVar[int]
    TS_NS_FIELD_NUMBER: _ClassVar[int]
    ACTOR_FIELD_NUMBER: _ClassVar[int]
    ACTION_FIELD_NUMBER: _ClassVar[int]
    PAYLOAD_JSON_FIELD_NUMBER: _ClassVar[int]
    HASH_HEX_FIELD_NUMBER: _ClassVar[int]
    seq: int
    ts_ns: int
    actor: str
    action: str
    payload_json: str
    hash_hex: str
    def __init__(self, seq: _Optional[int] = ..., ts_ns: _Optional[int] = ..., actor: _Optional[str] = ..., action: _Optional[str] = ..., payload_json: _Optional[str] = ..., hash_hex: _Optional[str] = ...) -> None: ...

class ListAuditRequest(_message.Message):
    __slots__ = ("after_seq", "limit", "descending")
    AFTER_SEQ_FIELD_NUMBER: _ClassVar[int]
    LIMIT_FIELD_NUMBER: _ClassVar[int]
    DESCENDING_FIELD_NUMBER: _ClassVar[int]
    after_seq: int
    limit: int
    descending: bool
    def __init__(self, after_seq: _Optional[int] = ..., limit: _Optional[int] = ..., descending: _Optional[bool] = ...) -> None: ...

class ListAuditResponse(_message.Message):
    __slots__ = ("records",)
    RECORDS_FIELD_NUMBER: _ClassVar[int]
    records: _containers.RepeatedCompositeFieldContainer[AuditRecord]
    def __init__(self, records: _Optional[_Iterable[_Union[AuditRecord, _Mapping]]] = ...) -> None: ...

class VerifyAuditRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class VerifyAuditResponse(_message.Message):
    __slots__ = ("valid", "record_count", "tail_seq", "tail_hash_hex", "failed_seq", "reason")
    VALID_FIELD_NUMBER: _ClassVar[int]
    RECORD_COUNT_FIELD_NUMBER: _ClassVar[int]
    TAIL_SEQ_FIELD_NUMBER: _ClassVar[int]
    TAIL_HASH_HEX_FIELD_NUMBER: _ClassVar[int]
    FAILED_SEQ_FIELD_NUMBER: _ClassVar[int]
    REASON_FIELD_NUMBER: _ClassVar[int]
    valid: bool
    record_count: int
    tail_seq: int
    tail_hash_hex: str
    failed_seq: int
    reason: str
    def __init__(self, valid: _Optional[bool] = ..., record_count: _Optional[int] = ..., tail_seq: _Optional[int] = ..., tail_hash_hex: _Optional[str] = ..., failed_seq: _Optional[int] = ..., reason: _Optional[str] = ...) -> None: ...

class GetHaltRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class GetHaltResponse(_message.Message):
    __slots__ = ("halt",)
    HALT_FIELD_NUMBER: _ClassVar[int]
    halt: HaltState
    def __init__(self, halt: _Optional[_Union[HaltState, _Mapping]] = ...) -> None: ...

class HaltRequest(_message.Message):
    __slots__ = ("reason",)
    REASON_FIELD_NUMBER: _ClassVar[int]
    reason: str
    def __init__(self, reason: _Optional[str] = ...) -> None: ...

class HaltResponse(_message.Message):
    __slots__ = ("halt",)
    HALT_FIELD_NUMBER: _ClassVar[int]
    halt: HaltState
    def __init__(self, halt: _Optional[_Union[HaltState, _Mapping]] = ...) -> None: ...

class ResumeRequest(_message.Message):
    __slots__ = ("reason",)
    REASON_FIELD_NUMBER: _ClassVar[int]
    reason: str
    def __init__(self, reason: _Optional[str] = ...) -> None: ...

class ResumeResponse(_message.Message):
    __slots__ = ("halt",)
    HALT_FIELD_NUMBER: _ClassVar[int]
    halt: HaltState
    def __init__(self, halt: _Optional[_Union[HaltState, _Mapping]] = ...) -> None: ...

class GatewayInfo(_message.Message):
    __slots__ = ("gateway_id", "name", "addr", "server_fingerprint", "state", "enabled", "paired_at_ns")
    GATEWAY_ID_FIELD_NUMBER: _ClassVar[int]
    NAME_FIELD_NUMBER: _ClassVar[int]
    ADDR_FIELD_NUMBER: _ClassVar[int]
    SERVER_FINGERPRINT_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    ENABLED_FIELD_NUMBER: _ClassVar[int]
    PAIRED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    gateway_id: str
    name: str
    addr: str
    server_fingerprint: str
    state: GatewayState
    enabled: bool
    paired_at_ns: int
    def __init__(self, gateway_id: _Optional[str] = ..., name: _Optional[str] = ..., addr: _Optional[str] = ..., server_fingerprint: _Optional[str] = ..., state: _Optional[_Union[GatewayState, str]] = ..., enabled: _Optional[bool] = ..., paired_at_ns: _Optional[int] = ...) -> None: ...

class ListGatewaysRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class ListGatewaysResponse(_message.Message):
    __slots__ = ("gateways",)
    GATEWAYS_FIELD_NUMBER: _ClassVar[int]
    gateways: _containers.RepeatedCompositeFieldContainer[GatewayInfo]
    def __init__(self, gateways: _Optional[_Iterable[_Union[GatewayInfo, _Mapping]]] = ...) -> None: ...

class PairGatewayRequest(_message.Message):
    __slots__ = ("name", "addr", "pairing_code", "server_fingerprint")
    NAME_FIELD_NUMBER: _ClassVar[int]
    ADDR_FIELD_NUMBER: _ClassVar[int]
    PAIRING_CODE_FIELD_NUMBER: _ClassVar[int]
    SERVER_FINGERPRINT_FIELD_NUMBER: _ClassVar[int]
    name: str
    addr: str
    pairing_code: str
    server_fingerprint: str
    def __init__(self, name: _Optional[str] = ..., addr: _Optional[str] = ..., pairing_code: _Optional[str] = ..., server_fingerprint: _Optional[str] = ...) -> None: ...

class PairGatewayResponse(_message.Message):
    __slots__ = ("gateway", "warnings")
    GATEWAY_FIELD_NUMBER: _ClassVar[int]
    WARNINGS_FIELD_NUMBER: _ClassVar[int]
    gateway: GatewayInfo
    warnings: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, gateway: _Optional[_Union[GatewayInfo, _Mapping]] = ..., warnings: _Optional[_Iterable[str]] = ...) -> None: ...

class UnpairGatewayRequest(_message.Message):
    __slots__ = ("gateway_id",)
    GATEWAY_ID_FIELD_NUMBER: _ClassVar[int]
    gateway_id: str
    def __init__(self, gateway_id: _Optional[str] = ...) -> None: ...

class UnpairGatewayResponse(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class ShutdownRequest(_message.Message):
    __slots__ = ("reason", "update_to_version", "artifact_sha256")
    REASON_FIELD_NUMBER: _ClassVar[int]
    UPDATE_TO_VERSION_FIELD_NUMBER: _ClassVar[int]
    ARTIFACT_SHA256_FIELD_NUMBER: _ClassVar[int]
    reason: str
    update_to_version: str
    artifact_sha256: str
    def __init__(self, reason: _Optional[str] = ..., update_to_version: _Optional[str] = ..., artifact_sha256: _Optional[str] = ...) -> None: ...

class ShutdownResponse(_message.Message):
    __slots__ = ("already_in_progress",)
    ALREADY_IN_PROGRESS_FIELD_NUMBER: _ClassVar[int]
    already_in_progress: bool
    def __init__(self, already_in_progress: _Optional[bool] = ...) -> None: ...

class PluginStateChanged(_message.Message):
    __slots__ = ("name", "plugin_id", "to", "reason")
    NAME_FIELD_NUMBER: _ClassVar[int]
    PLUGIN_ID_FIELD_NUMBER: _ClassVar[int]
    FROM_FIELD_NUMBER: _ClassVar[int]
    TO_FIELD_NUMBER: _ClassVar[int]
    REASON_FIELD_NUMBER: _ClassVar[int]
    name: str
    plugin_id: str
    to: PluginState
    reason: str
    def __init__(self, name: _Optional[str] = ..., plugin_id: _Optional[str] = ..., to: _Optional[_Union[PluginState, str]] = ..., reason: _Optional[str] = ..., **kwargs) -> None: ...

class TaskRunEvent(_message.Message):
    __slots__ = ("task_id", "run_id", "status", "reason", "scheduled_for_ns")
    TASK_ID_FIELD_NUMBER: _ClassVar[int]
    RUN_ID_FIELD_NUMBER: _ClassVar[int]
    STATUS_FIELD_NUMBER: _ClassVar[int]
    REASON_FIELD_NUMBER: _ClassVar[int]
    SCHEDULED_FOR_NS_FIELD_NUMBER: _ClassVar[int]
    task_id: str
    run_id: str
    status: str
    reason: str
    scheduled_for_ns: int
    def __init__(self, task_id: _Optional[str] = ..., run_id: _Optional[str] = ..., status: _Optional[str] = ..., reason: _Optional[str] = ..., scheduled_for_ns: _Optional[int] = ...) -> None: ...

class HaltChanged(_message.Message):
    __slots__ = ("halt",)
    HALT_FIELD_NUMBER: _ClassVar[int]
    halt: HaltState
    def __init__(self, halt: _Optional[_Union[HaltState, _Mapping]] = ...) -> None: ...

class GatewayStateChanged(_message.Message):
    __slots__ = ("gateway_id", "to", "reason")
    GATEWAY_ID_FIELD_NUMBER: _ClassVar[int]
    FROM_FIELD_NUMBER: _ClassVar[int]
    TO_FIELD_NUMBER: _ClassVar[int]
    REASON_FIELD_NUMBER: _ClassVar[int]
    gateway_id: str
    to: GatewayState
    reason: str
    def __init__(self, gateway_id: _Optional[str] = ..., to: _Optional[_Union[GatewayState, str]] = ..., reason: _Optional[str] = ..., **kwargs) -> None: ...

class EventsDropped(_message.Message):
    __slots__ = ("dropped",)
    DROPPED_FIELD_NUMBER: _ClassVar[int]
    dropped: int
    def __init__(self, dropped: _Optional[int] = ...) -> None: ...

class Heartbeat(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class Event(_message.Message):
    __slots__ = ("seq", "ts_ns", "topic", "plugin_state_changed", "task_run", "halt_changed", "events_dropped", "heartbeat", "gateway_state_changed")
    SEQ_FIELD_NUMBER: _ClassVar[int]
    TS_NS_FIELD_NUMBER: _ClassVar[int]
    TOPIC_FIELD_NUMBER: _ClassVar[int]
    PLUGIN_STATE_CHANGED_FIELD_NUMBER: _ClassVar[int]
    TASK_RUN_FIELD_NUMBER: _ClassVar[int]
    HALT_CHANGED_FIELD_NUMBER: _ClassVar[int]
    EVENTS_DROPPED_FIELD_NUMBER: _ClassVar[int]
    HEARTBEAT_FIELD_NUMBER: _ClassVar[int]
    GATEWAY_STATE_CHANGED_FIELD_NUMBER: _ClassVar[int]
    seq: int
    ts_ns: int
    topic: str
    plugin_state_changed: PluginStateChanged
    task_run: TaskRunEvent
    halt_changed: HaltChanged
    events_dropped: EventsDropped
    heartbeat: Heartbeat
    gateway_state_changed: GatewayStateChanged
    def __init__(self, seq: _Optional[int] = ..., ts_ns: _Optional[int] = ..., topic: _Optional[str] = ..., plugin_state_changed: _Optional[_Union[PluginStateChanged, _Mapping]] = ..., task_run: _Optional[_Union[TaskRunEvent, _Mapping]] = ..., halt_changed: _Optional[_Union[HaltChanged, _Mapping]] = ..., events_dropped: _Optional[_Union[EventsDropped, _Mapping]] = ..., heartbeat: _Optional[_Union[Heartbeat, _Mapping]] = ..., gateway_state_changed: _Optional[_Union[GatewayStateChanged, _Mapping]] = ...) -> None: ...

class WatchEventsRequest(_message.Message):
    __slots__ = ("topic_prefixes",)
    TOPIC_PREFIXES_FIELD_NUMBER: _ClassVar[int]
    topic_prefixes: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, topic_prefixes: _Optional[_Iterable[str]] = ...) -> None: ...

class WatchEventsResponse(_message.Message):
    __slots__ = ("event",)
    EVENT_FIELD_NUMBER: _ClassVar[int]
    event: Event
    def __init__(self, event: _Optional[_Union[Event, _Mapping]] = ...) -> None: ...

class ListWatchlistRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class ListWatchlistResponse(_message.Message):
    __slots__ = ("symbols", "limit")
    SYMBOLS_FIELD_NUMBER: _ClassVar[int]
    LIMIT_FIELD_NUMBER: _ClassVar[int]
    symbols: _containers.RepeatedScalarFieldContainer[str]
    limit: int
    def __init__(self, symbols: _Optional[_Iterable[str]] = ..., limit: _Optional[int] = ...) -> None: ...

class UpdateWatchlistRequest(_message.Message):
    __slots__ = ("add", "remove")
    ADD_FIELD_NUMBER: _ClassVar[int]
    REMOVE_FIELD_NUMBER: _ClassVar[int]
    add: _containers.RepeatedScalarFieldContainer[str]
    remove: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, add: _Optional[_Iterable[str]] = ..., remove: _Optional[_Iterable[str]] = ...) -> None: ...

class UpdateWatchlistResponse(_message.Message):
    __slots__ = ("symbols", "limit", "added", "removed")
    SYMBOLS_FIELD_NUMBER: _ClassVar[int]
    LIMIT_FIELD_NUMBER: _ClassVar[int]
    ADDED_FIELD_NUMBER: _ClassVar[int]
    REMOVED_FIELD_NUMBER: _ClassVar[int]
    symbols: _containers.RepeatedScalarFieldContainer[str]
    limit: int
    added: _containers.RepeatedScalarFieldContainer[str]
    removed: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, symbols: _Optional[_Iterable[str]] = ..., limit: _Optional[int] = ..., added: _Optional[_Iterable[str]] = ..., removed: _Optional[_Iterable[str]] = ...) -> None: ...
