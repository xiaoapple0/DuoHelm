from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from collections.abc import Iterable as _Iterable, Mapping as _Mapping
from typing import ClassVar as _ClassVar, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class RemoteRole(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    REMOTE_ROLE_UNSPECIFIED: _ClassVar[RemoteRole]
    REMOTE_ROLE_READONLY: _ClassVar[RemoteRole]
    REMOTE_ROLE_OPS: _ClassVar[RemoteRole]
    REMOTE_ROLE_ADMIN: _ClassVar[RemoteRole]

class RemoteTlsMode(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    REMOTE_TLS_MODE_UNSPECIFIED: _ClassVar[RemoteTlsMode]
    REMOTE_TLS_MODE_AUTO_CA: _ClassVar[RemoteTlsMode]
    REMOTE_TLS_MODE_FILES: _ClassVar[RemoteTlsMode]
REMOTE_ROLE_UNSPECIFIED: RemoteRole
REMOTE_ROLE_READONLY: RemoteRole
REMOTE_ROLE_OPS: RemoteRole
REMOTE_ROLE_ADMIN: RemoteRole
REMOTE_TLS_MODE_UNSPECIFIED: RemoteTlsMode
REMOTE_TLS_MODE_AUTO_CA: RemoteTlsMode
REMOTE_TLS_MODE_FILES: RemoteTlsMode

class RemoteStatus(_message.Message):
    __slots__ = ("enabled", "running", "listen_addr", "actual_addr", "tls_mode", "tls_cert_path", "tls_key_path", "allowed_hosts", "non_loopback", "last_error", "updated_at_ns", "device_count", "warnings", "ca_cert_pem")
    ENABLED_FIELD_NUMBER: _ClassVar[int]
    RUNNING_FIELD_NUMBER: _ClassVar[int]
    LISTEN_ADDR_FIELD_NUMBER: _ClassVar[int]
    ACTUAL_ADDR_FIELD_NUMBER: _ClassVar[int]
    TLS_MODE_FIELD_NUMBER: _ClassVar[int]
    TLS_CERT_PATH_FIELD_NUMBER: _ClassVar[int]
    TLS_KEY_PATH_FIELD_NUMBER: _ClassVar[int]
    ALLOWED_HOSTS_FIELD_NUMBER: _ClassVar[int]
    NON_LOOPBACK_FIELD_NUMBER: _ClassVar[int]
    LAST_ERROR_FIELD_NUMBER: _ClassVar[int]
    UPDATED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    DEVICE_COUNT_FIELD_NUMBER: _ClassVar[int]
    WARNINGS_FIELD_NUMBER: _ClassVar[int]
    CA_CERT_PEM_FIELD_NUMBER: _ClassVar[int]
    enabled: bool
    running: bool
    listen_addr: str
    actual_addr: str
    tls_mode: RemoteTlsMode
    tls_cert_path: str
    tls_key_path: str
    allowed_hosts: _containers.RepeatedScalarFieldContainer[str]
    non_loopback: bool
    last_error: str
    updated_at_ns: int
    device_count: int
    warnings: _containers.RepeatedScalarFieldContainer[str]
    ca_cert_pem: str
    def __init__(self, enabled: _Optional[bool] = ..., running: _Optional[bool] = ..., listen_addr: _Optional[str] = ..., actual_addr: _Optional[str] = ..., tls_mode: _Optional[_Union[RemoteTlsMode, str]] = ..., tls_cert_path: _Optional[str] = ..., tls_key_path: _Optional[str] = ..., allowed_hosts: _Optional[_Iterable[str]] = ..., non_loopback: _Optional[bool] = ..., last_error: _Optional[str] = ..., updated_at_ns: _Optional[int] = ..., device_count: _Optional[int] = ..., warnings: _Optional[_Iterable[str]] = ..., ca_cert_pem: _Optional[str] = ...) -> None: ...

class EnableRequest(_message.Message):
    __slots__ = ("listen_addr", "tls_cert_path", "tls_key_path", "allowed_hosts")
    LISTEN_ADDR_FIELD_NUMBER: _ClassVar[int]
    TLS_CERT_PATH_FIELD_NUMBER: _ClassVar[int]
    TLS_KEY_PATH_FIELD_NUMBER: _ClassVar[int]
    ALLOWED_HOSTS_FIELD_NUMBER: _ClassVar[int]
    listen_addr: str
    tls_cert_path: str
    tls_key_path: str
    allowed_hosts: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, listen_addr: _Optional[str] = ..., tls_cert_path: _Optional[str] = ..., tls_key_path: _Optional[str] = ..., allowed_hosts: _Optional[_Iterable[str]] = ...) -> None: ...

class EnableResponse(_message.Message):
    __slots__ = ("status", "warnings")
    STATUS_FIELD_NUMBER: _ClassVar[int]
    WARNINGS_FIELD_NUMBER: _ClassVar[int]
    status: RemoteStatus
    warnings: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, status: _Optional[_Union[RemoteStatus, _Mapping]] = ..., warnings: _Optional[_Iterable[str]] = ...) -> None: ...

class DisableRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class DisableResponse(_message.Message):
    __slots__ = ("status",)
    STATUS_FIELD_NUMBER: _ClassVar[int]
    status: RemoteStatus
    def __init__(self, status: _Optional[_Union[RemoteStatus, _Mapping]] = ...) -> None: ...

class GetRemoteStatusRequest(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class GetRemoteStatusResponse(_message.Message):
    __slots__ = ("status",)
    STATUS_FIELD_NUMBER: _ClassVar[int]
    status: RemoteStatus
    def __init__(self, status: _Optional[_Union[RemoteStatus, _Mapping]] = ...) -> None: ...

class CreatePairingRequest(_message.Message):
    __slots__ = ("name", "role", "ttl_seconds")
    NAME_FIELD_NUMBER: _ClassVar[int]
    ROLE_FIELD_NUMBER: _ClassVar[int]
    TTL_SECONDS_FIELD_NUMBER: _ClassVar[int]
    name: str
    role: RemoteRole
    ttl_seconds: int
    def __init__(self, name: _Optional[str] = ..., role: _Optional[_Union[RemoteRole, str]] = ..., ttl_seconds: _Optional[int] = ...) -> None: ...

class CreatePairingResponse(_message.Message):
    __slots__ = ("pair_url", "expires_at_ns", "name", "role", "warnings")
    PAIR_URL_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_AT_NS_FIELD_NUMBER: _ClassVar[int]
    NAME_FIELD_NUMBER: _ClassVar[int]
    ROLE_FIELD_NUMBER: _ClassVar[int]
    WARNINGS_FIELD_NUMBER: _ClassVar[int]
    pair_url: str
    expires_at_ns: int
    name: str
    role: RemoteRole
    warnings: _containers.RepeatedScalarFieldContainer[str]
    def __init__(self, pair_url: _Optional[str] = ..., expires_at_ns: _Optional[int] = ..., name: _Optional[str] = ..., role: _Optional[_Union[RemoteRole, str]] = ..., warnings: _Optional[_Iterable[str]] = ...) -> None: ...

class RemoteDevice(_message.Message):
    __slots__ = ("device_id", "name", "role", "created_at_ns", "last_seen_ns", "revoked_at_ns")
    DEVICE_ID_FIELD_NUMBER: _ClassVar[int]
    NAME_FIELD_NUMBER: _ClassVar[int]
    ROLE_FIELD_NUMBER: _ClassVar[int]
    CREATED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    LAST_SEEN_NS_FIELD_NUMBER: _ClassVar[int]
    REVOKED_AT_NS_FIELD_NUMBER: _ClassVar[int]
    device_id: str
    name: str
    role: RemoteRole
    created_at_ns: int
    last_seen_ns: int
    revoked_at_ns: int
    def __init__(self, device_id: _Optional[str] = ..., name: _Optional[str] = ..., role: _Optional[_Union[RemoteRole, str]] = ..., created_at_ns: _Optional[int] = ..., last_seen_ns: _Optional[int] = ..., revoked_at_ns: _Optional[int] = ...) -> None: ...

class ListDevicesRequest(_message.Message):
    __slots__ = ("include_revoked",)
    INCLUDE_REVOKED_FIELD_NUMBER: _ClassVar[int]
    include_revoked: bool
    def __init__(self, include_revoked: _Optional[bool] = ...) -> None: ...

class ListDevicesResponse(_message.Message):
    __slots__ = ("devices",)
    DEVICES_FIELD_NUMBER: _ClassVar[int]
    devices: _containers.RepeatedCompositeFieldContainer[RemoteDevice]
    def __init__(self, devices: _Optional[_Iterable[_Union[RemoteDevice, _Mapping]]] = ...) -> None: ...

class RevokeDeviceRequest(_message.Message):
    __slots__ = ("device_id",)
    DEVICE_ID_FIELD_NUMBER: _ClassVar[int]
    device_id: str
    def __init__(self, device_id: _Optional[str] = ...) -> None: ...

class RevokeDeviceResponse(_message.Message):
    __slots__ = ("device", "newly_revoked")
    DEVICE_FIELD_NUMBER: _ClassVar[int]
    NEWLY_REVOKED_FIELD_NUMBER: _ClassVar[int]
    device: RemoteDevice
    newly_revoked: bool
    def __init__(self, device: _Optional[_Union[RemoteDevice, _Mapping]] = ..., newly_revoked: _Optional[bool] = ...) -> None: ...

class CreateConfirmCodeRequest(_message.Message):
    __slots__ = ("ttl_seconds",)
    TTL_SECONDS_FIELD_NUMBER: _ClassVar[int]
    ttl_seconds: int
    def __init__(self, ttl_seconds: _Optional[int] = ...) -> None: ...

class CreateConfirmCodeResponse(_message.Message):
    __slots__ = ("code", "expires_at_ns")
    CODE_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_AT_NS_FIELD_NUMBER: _ClassVar[int]
    code: str
    expires_at_ns: int
    def __init__(self, code: _Optional[str] = ..., expires_at_ns: _Optional[int] = ...) -> None: ...
