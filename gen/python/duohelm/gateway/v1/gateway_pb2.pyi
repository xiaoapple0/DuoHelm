from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from collections.abc import Iterable as _Iterable, Mapping as _Mapping
from typing import ClassVar as _ClassVar, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class HostedPluginState(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    HOSTED_PLUGIN_STATE_UNSPECIFIED: _ClassVar[HostedPluginState]
    HOSTED_PLUGIN_STATE_STARTING: _ClassVar[HostedPluginState]
    HOSTED_PLUGIN_STATE_ACTIVE: _ClassVar[HostedPluginState]
    HOSTED_PLUGIN_STATE_FAILED: _ClassVar[HostedPluginState]
    HOSTED_PLUGIN_STATE_STOPPED: _ClassVar[HostedPluginState]
HOSTED_PLUGIN_STATE_UNSPECIFIED: HostedPluginState
HOSTED_PLUGIN_STATE_STARTING: HostedPluginState
HOSTED_PLUGIN_STATE_ACTIVE: HostedPluginState
HOSTED_PLUGIN_STATE_FAILED: HostedPluginState
HOSTED_PLUGIN_STATE_STOPPED: HostedPluginState

class SafetyState(_message.Message):
    __slots__ = ("isolated", "execution_disabled", "halted")
    ISOLATED_FIELD_NUMBER: _ClassVar[int]
    EXECUTION_DISABLED_FIELD_NUMBER: _ClassVar[int]
    HALTED_FIELD_NUMBER: _ClassVar[int]
    isolated: bool
    execution_disabled: bool
    halted: bool
    def __init__(self, isolated: _Optional[bool] = ..., execution_disabled: _Optional[bool] = ..., halted: _Optional[bool] = ...) -> None: ...

class GuardConfig(_message.Message):
    __slots__ = ("allowed_methods", "max_calls_per_minute")
    ALLOWED_METHODS_FIELD_NUMBER: _ClassVar[int]
    MAX_CALLS_PER_MINUTE_FIELD_NUMBER: _ClassVar[int]
    allowed_methods: _containers.RepeatedScalarFieldContainer[str]
    max_calls_per_minute: int
    def __init__(self, allowed_methods: _Optional[_Iterable[str]] = ..., max_calls_per_minute: _Optional[int] = ...) -> None: ...

class RejectionCounters(_message.Message):
    __slots__ = ("isolated", "halted", "execution_disabled", "not_allowed", "rate_limited")
    ISOLATED_FIELD_NUMBER: _ClassVar[int]
    HALTED_FIELD_NUMBER: _ClassVar[int]
    EXECUTION_DISABLED_FIELD_NUMBER: _ClassVar[int]
    NOT_ALLOWED_FIELD_NUMBER: _ClassVar[int]
    RATE_LIMITED_FIELD_NUMBER: _ClassVar[int]
    isolated: int
    halted: int
    execution_disabled: int
    not_allowed: int
    rate_limited: int
    def __init__(self, isolated: _Optional[int] = ..., halted: _Optional[int] = ..., execution_disabled: _Optional[int] = ..., not_allowed: _Optional[int] = ..., rate_limited: _Optional[int] = ...) -> None: ...

class HostedPlugin(_message.Message):
    __slots__ = ("name", "plugin_id", "plugin_version", "state")
    NAME_FIELD_NUMBER: _ClassVar[int]
    PLUGIN_ID_FIELD_NUMBER: _ClassVar[int]
    PLUGIN_VERSION_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    name: str
    plugin_id: str
    plugin_version: str
    state: HostedPluginState
    def __init__(self, name: _Optional[str] = ..., plugin_id: _Optional[str] = ..., plugin_version: _Optional[str] = ..., state: _Optional[_Union[HostedPluginState, str]] = ...) -> None: ...

class PairRequest(_message.Message):
    __slots__ = ("pairing_code", "kernel_id")
    PAIRING_CODE_FIELD_NUMBER: _ClassVar[int]
    KERNEL_ID_FIELD_NUMBER: _ClassVar[int]
    pairing_code: str
    kernel_id: str
    def __init__(self, pairing_code: _Optional[str] = ..., kernel_id: _Optional[str] = ...) -> None: ...

class PairResponse(_message.Message):
    __slots__ = ("gateway_id", "server_cert_fingerprint", "ca_cert_pem")
    GATEWAY_ID_FIELD_NUMBER: _ClassVar[int]
    SERVER_CERT_FINGERPRINT_FIELD_NUMBER: _ClassVar[int]
    CA_CERT_PEM_FIELD_NUMBER: _ClassVar[int]
    gateway_id: str
    server_cert_fingerprint: str
    ca_cert_pem: str
    def __init__(self, gateway_id: _Optional[str] = ..., server_cert_fingerprint: _Optional[str] = ..., ca_cert_pem: _Optional[str] = ...) -> None: ...

class HeartbeatPing(_message.Message):
    __slots__ = ("seq", "sent_at_ns")
    SEQ_FIELD_NUMBER: _ClassVar[int]
    SENT_AT_NS_FIELD_NUMBER: _ClassVar[int]
    seq: int
    sent_at_ns: int
    def __init__(self, seq: _Optional[int] = ..., sent_at_ns: _Optional[int] = ...) -> None: ...

class HeartbeatPong(_message.Message):
    __slots__ = ("seq", "ping_sent_at_ns", "sent_at_ns", "state")
    SEQ_FIELD_NUMBER: _ClassVar[int]
    PING_SENT_AT_NS_FIELD_NUMBER: _ClassVar[int]
    SENT_AT_NS_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    seq: int
    ping_sent_at_ns: int
    sent_at_ns: int
    state: SafetyState
    def __init__(self, seq: _Optional[int] = ..., ping_sent_at_ns: _Optional[int] = ..., sent_at_ns: _Optional[int] = ..., state: _Optional[_Union[SafetyState, _Mapping]] = ...) -> None: ...

class SyncSafetyStateRequest(_message.Message):
    __slots__ = ("halted", "reconcile_nonce")
    HALTED_FIELD_NUMBER: _ClassVar[int]
    RECONCILE_NONCE_FIELD_NUMBER: _ClassVar[int]
    halted: bool
    reconcile_nonce: str
    def __init__(self, halted: _Optional[bool] = ..., reconcile_nonce: _Optional[str] = ...) -> None: ...

class SyncSafetyStateResponse(_message.Message):
    __slots__ = ("reconcile_nonce", "state", "rejections", "plugins")
    RECONCILE_NONCE_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    REJECTIONS_FIELD_NUMBER: _ClassVar[int]
    PLUGINS_FIELD_NUMBER: _ClassVar[int]
    reconcile_nonce: str
    state: SafetyState
    rejections: RejectionCounters
    plugins: _containers.RepeatedCompositeFieldContainer[HostedPlugin]
    def __init__(self, reconcile_nonce: _Optional[str] = ..., state: _Optional[_Union[SafetyState, _Mapping]] = ..., rejections: _Optional[_Union[RejectionCounters, _Mapping]] = ..., plugins: _Optional[_Iterable[_Union[HostedPlugin, _Mapping]]] = ...) -> None: ...

class GetGatewayStatusRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class GetGatewayStatusResponse(_message.Message):
    __slots__ = ("gateway_id", "version", "state", "guard", "plugins")
    GATEWAY_ID_FIELD_NUMBER: _ClassVar[int]
    VERSION_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    GUARD_FIELD_NUMBER: _ClassVar[int]
    PLUGINS_FIELD_NUMBER: _ClassVar[int]
    gateway_id: str
    version: str
    state: SafetyState
    guard: GuardConfig
    plugins: _containers.RepeatedCompositeFieldContainer[HostedPlugin]
    def __init__(self, gateway_id: _Optional[str] = ..., version: _Optional[str] = ..., state: _Optional[_Union[SafetyState, _Mapping]] = ..., guard: _Optional[_Union[GuardConfig, _Mapping]] = ..., plugins: _Optional[_Iterable[_Union[HostedPlugin, _Mapping]]] = ...) -> None: ...

class CreatePairingCodeRequest(_message.Message):
    __slots__ = ("ttl_seconds",)
    TTL_SECONDS_FIELD_NUMBER: _ClassVar[int]
    ttl_seconds: int
    def __init__(self, ttl_seconds: _Optional[int] = ...) -> None: ...

class CreatePairingCodeResponse(_message.Message):
    __slots__ = ("pairing_code", "server_cert_fingerprint", "expires_at_ns", "gateway_id")
    PAIRING_CODE_FIELD_NUMBER: _ClassVar[int]
    SERVER_CERT_FINGERPRINT_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_AT_NS_FIELD_NUMBER: _ClassVar[int]
    GATEWAY_ID_FIELD_NUMBER: _ClassVar[int]
    pairing_code: str
    server_cert_fingerprint: str
    expires_at_ns: int
    gateway_id: str
    def __init__(self, pairing_code: _Optional[str] = ..., server_cert_fingerprint: _Optional[str] = ..., expires_at_ns: _Optional[int] = ..., gateway_id: _Optional[str] = ...) -> None: ...

class UnpairRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class UnpairResponse(_message.Message):
    __slots__ = ("was_paired",)
    WAS_PAIRED_FIELD_NUMBER: _ClassVar[int]
    was_paired: bool
    def __init__(self, was_paired: _Optional[bool] = ...) -> None: ...

class GetLocalStatusRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class GetLocalStatusResponse(_message.Message):
    __slots__ = ("gateway_id", "version", "listen_addr", "server_cert_fingerprint", "server_cert_not_after_ns", "paired", "paired_kernel_fingerprint", "paired_kernel_id", "paired_at_ns", "pairing_code_pending", "state", "guard", "rejections", "plugins", "last_heartbeat_at_ns")
    GATEWAY_ID_FIELD_NUMBER: _ClassVar[int]
    VERSION_FIELD_NUMBER: _ClassVar[int]
    LISTEN_ADDR_FIELD_NUMBER: _ClassVar[int]
    SERVER_CERT_FINGERPRINT_FIELD_NUMBER: _ClassVar[int]
    SERVER_CERT_NOT_AFTER_NS_FIELD_NUMBER: _ClassVar[int]
    PAIRED_FIELD_NUMBER: _ClassVar[int]
    PAIRED_KERNEL_FINGERPRINT_FIELD_NUMBER: _ClassVar[int]
    PAIRED_KERNEL_ID_FIELD_NUMBER: _ClassVar[int]
    PAIRED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    PAIRING_CODE_PENDING_FIELD_NUMBER: _ClassVar[int]
    STATE_FIELD_NUMBER: _ClassVar[int]
    GUARD_FIELD_NUMBER: _ClassVar[int]
    REJECTIONS_FIELD_NUMBER: _ClassVar[int]
    PLUGINS_FIELD_NUMBER: _ClassVar[int]
    LAST_HEARTBEAT_AT_NS_FIELD_NUMBER: _ClassVar[int]
    gateway_id: str
    version: str
    listen_addr: str
    server_cert_fingerprint: str
    server_cert_not_after_ns: int
    paired: bool
    paired_kernel_fingerprint: str
    paired_kernel_id: str
    paired_at_ns: int
    pairing_code_pending: bool
    state: SafetyState
    guard: GuardConfig
    rejections: RejectionCounters
    plugins: _containers.RepeatedCompositeFieldContainer[HostedPlugin]
    last_heartbeat_at_ns: int
    def __init__(self, gateway_id: _Optional[str] = ..., version: _Optional[str] = ..., listen_addr: _Optional[str] = ..., server_cert_fingerprint: _Optional[str] = ..., server_cert_not_after_ns: _Optional[int] = ..., paired: _Optional[bool] = ..., paired_kernel_fingerprint: _Optional[str] = ..., paired_kernel_id: _Optional[str] = ..., paired_at_ns: _Optional[int] = ..., pairing_code_pending: _Optional[bool] = ..., state: _Optional[_Union[SafetyState, _Mapping]] = ..., guard: _Optional[_Union[GuardConfig, _Mapping]] = ..., rejections: _Optional[_Union[RejectionCounters, _Mapping]] = ..., plugins: _Optional[_Iterable[_Union[HostedPlugin, _Mapping]]] = ..., last_heartbeat_at_ns: _Optional[int] = ...) -> None: ...

class GetGuardRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class GetGuardResponse(_message.Message):
    __slots__ = ("guard",)
    GUARD_FIELD_NUMBER: _ClassVar[int]
    guard: GuardConfig
    def __init__(self, guard: _Optional[_Union[GuardConfig, _Mapping]] = ...) -> None: ...

class MethodAllowlist(_message.Message):
    __slots__ = ("methods",)
    METHODS_FIELD_NUMBER: _ClassVar[int]
    methods: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, methods: _Optional[_Iterable[str]] = ...) -> None: ...

class SetGuardRequest(_message.Message):
    __slots__ = ("max_calls_per_minute", "allowed_methods")
    MAX_CALLS_PER_MINUTE_FIELD_NUMBER: _ClassVar[int]
    ALLOWED_METHODS_FIELD_NUMBER: _ClassVar[int]
    max_calls_per_minute: int
    allowed_methods: MethodAllowlist
    def __init__(self, max_calls_per_minute: _Optional[int] = ..., allowed_methods: _Optional[_Union[MethodAllowlist, _Mapping]] = ...) -> None: ...

class SetGuardResponse(_message.Message):
    __slots__ = ("guard",)
    GUARD_FIELD_NUMBER: _ClassVar[int]
    guard: GuardConfig
    def __init__(self, guard: _Optional[_Union[GuardConfig, _Mapping]] = ...) -> None: ...

class SetExecutionDisabledRequest(_message.Message):
    __slots__ = ("disabled",)
    DISABLED_FIELD_NUMBER: _ClassVar[int]
    disabled: bool
    def __init__(self, disabled: _Optional[bool] = ...) -> None: ...

class SetExecutionDisabledResponse(_message.Message):
    __slots__ = ("execution_disabled",)
    EXECUTION_DISABLED_FIELD_NUMBER: _ClassVar[int]
    execution_disabled: bool
    def __init__(self, execution_disabled: _Optional[bool] = ...) -> None: ...
