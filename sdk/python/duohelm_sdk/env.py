"""内核注入给插件进程的四个 DUOHELM_* 环境变量的读取与严格校验。

校验口径与内核侧 kernel/internal/pluginipc 逐条对齐（fail closed）：未知传输、非 127.0.0.1 的 TCP 端点、
非绝对或过长的 UDS 路径、格式不符的会话 Token 一律拒绝启动，而不是退化成某个默认值。
错误信息从不包含会话 Token。
"""

from __future__ import annotations

import base64
import binascii
import os
import re
from collections.abc import Mapping
from dataclasses import dataclass, field
from typing import Literal

ENV_TRANSPORT = "DUOHELM_PLUGIN_TRANSPORT"
ENV_ENDPOINT = "DUOHELM_PLUGIN_ENDPOINT"
ENV_READY_FILE = "DUOHELM_READY_FILE"
ENV_SESSION_TOKEN = "DUOHELM_SESSION_TOKEN"

Transport = Literal["uds", "tcp"]

# 与内核 pluginipc.MaxUDSPathLen 一致：sun_path 在 macOS 上限 104 字节、Linux 108 字节，预留余量。
MAX_UDS_PATH_BYTES = 96
# 32 字节随机数的 Base64URL 无填充编码长度。
_TOKEN_LENGTH = 43
_TOKEN_ALPHABET = re.compile(r"[A-Za-z0-9_-]+")
_LOOPBACK_HOST = "127.0.0.1"
_PORT_TEXT = re.compile(r"(0|[1-9][0-9]{0,4})")


class PluginEnvError(ValueError):
    """插件启动环境变量缺失或不合法。消息不含会话 Token。"""


@dataclass(frozen=True)
class PluginEnv:
    """插件启动所需的、已通过校验的环境。"""

    transport: Transport
    # 内核分配的监听端点：UDS 为 socket 路径，TCP 为 127.0.0.1:<端口>（内核总是传 127.0.0.1:0）。
    endpoint: str
    ready_file: str
    # repr=False：dataclass 的默认 repr 不会把会话 Token 带进日志与异常信息。
    token: str = field(repr=False)

    @classmethod
    def from_environ(cls, environ: Mapping[str, str] | None = None) -> PluginEnv:
        """从 environ（默认 os.environ）读取并校验；任何问题抛出 [PluginEnvError]。"""
        env = os.environ if environ is None else environ
        transport = _require(env, ENV_TRANSPORT)
        if transport not in ("uds", "tcp"):
            raise PluginEnvError(f"{ENV_TRANSPORT} 只能是 'uds' 或 'tcp'，实际是 {transport!r}")
        endpoint = _require(env, ENV_ENDPOINT)
        if transport == "tcp":
            _check_loopback_tcp(endpoint)
        else:
            _check_uds_path(endpoint)
        ready_file = _require(env, ENV_READY_FILE)
        if "\x00" in ready_file or not os.path.isabs(ready_file):
            raise PluginEnvError(f"{ENV_READY_FILE} 必须是不含 NUL 的绝对路径")
        token = _require(env, ENV_SESSION_TOKEN)
        _check_token(token)
        return cls(transport=transport, endpoint=endpoint, ready_file=ready_file, token=token)


def _require(env: Mapping[str, str], name: str) -> str:
    value = env.get(name, "")
    if value == "":
        raise PluginEnvError(f"缺少环境变量 {name}")
    return value


def _check_loopback_tcp(endpoint: str) -> None:
    host, sep, port = endpoint.rpartition(":")
    if sep == "" or host != _LOOPBACK_HOST or _PORT_TEXT.fullmatch(port) is None or int(port) > 65535:
        raise PluginEnvError(f"{ENV_ENDPOINT} 在 tcp 传输下必须严格是 127.0.0.1:<0..65535>，实际是 {endpoint!r}")


def _check_uds_path(endpoint: str) -> None:
    if "\x00" in endpoint or not os.path.isabs(endpoint):
        raise PluginEnvError(f"{ENV_ENDPOINT} 在 uds 传输下必须是不含 NUL 的绝对路径，实际是 {endpoint!r}")
    if len(endpoint.encode("utf-8")) > MAX_UDS_PATH_BYTES:
        raise PluginEnvError(f"{ENV_ENDPOINT} 的 UDS 路径超过 {MAX_UDS_PATH_BYTES} 字节的安全上限")


def _check_token(token: str) -> None:
    """Token 必须恰好是 32 字节的 Base64URL 无填充编码（与内核 ParseToken 同口径）；不回显其内容。"""
    ok = len(token) == _TOKEN_LENGTH and _TOKEN_ALPHABET.fullmatch(token) is not None
    if ok:
        try:
            raw = base64.urlsafe_b64decode(token + "=")
            # 严格解码：末位多余的位必须为 0，重新编码必须得到原文（拒绝非规范编码）。
            ok = len(raw) == 32 and base64.urlsafe_b64encode(raw).decode("ascii").rstrip("=") == token
        except (binascii.Error, ValueError):
            ok = False
    if not ok:
        raise PluginEnvError(f"{ENV_SESSION_TOKEN} 必须是 32 字节的 Base64URL 无填充编码")
