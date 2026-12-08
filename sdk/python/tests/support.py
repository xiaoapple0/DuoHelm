"""SDK 测试共用的辅助：内联 Echo 服务、带 Token 的客户端通道、合法的 PluginEnv。"""

from __future__ import annotations

import base64
from collections.abc import Iterator
from pathlib import Path

import grpc
from duohelm.echo.v1 import echo_pb2
from duohelm.plugin.v1 import lifecycle_pb2

from duohelm_sdk.env import PluginEnv
from duohelm_sdk.lifecycle import LIFECYCLE_CONTRACT, PluginInfo

TOKEN = base64.urlsafe_b64encode(bytes(range(32))).decode("ascii").rstrip("=")
WRONG_TOKEN = base64.urlsafe_b64encode(bytes(range(1, 33))).decode("ascii").rstrip("=")

INFO = PluginInfo(
    plugin_id="cn.duohelm.test.sdk",
    plugin_version="1.2.3",
    contract_versions={LIFECYCLE_CONTRACT: "1.0.0", "duohelm.echo.v1": "1.0.0"},
    capabilities=("echo",),
)


def _echo(request: echo_pb2.EchoRequest, context: grpc.ServicerContext) -> echo_pb2.EchoResponse:
    return echo_pb2.EchoResponse(message=request.message, pid=1)


def _echo_stream(
    requests: Iterator[echo_pb2.EchoStreamRequest], context: grpc.ServicerContext
) -> Iterator[echo_pb2.EchoStreamResponse]:
    for request in requests:
        yield echo_pb2.EchoStreamResponse(message=request.message, pid=1)


def register_echo(server: grpc.Server) -> None:
    """用通用 handler 注册最小 Echo 服务（只服务于鉴权与运行时测试，不依赖未标注类型的生成存根）。"""
    handler = grpc.method_handlers_generic_handler(
        "duohelm.echo.v1.EchoService",
        {
            "Echo": grpc.unary_unary_rpc_method_handler(
                _echo,
                request_deserializer=echo_pb2.EchoRequest.FromString,
                response_serializer=echo_pb2.EchoResponse.SerializeToString,
            ),
            "EchoStream": grpc.stream_stream_rpc_method_handler(
                _echo_stream,
                request_deserializer=echo_pb2.EchoStreamRequest.FromString,
                response_serializer=echo_pb2.EchoStreamResponse.SerializeToString,
            ),
        },
    )
    server.add_generic_rpc_handlers((handler,))


def tcp_env(work: Path, token: str = TOKEN) -> PluginEnv:
    return PluginEnv(transport="tcp", endpoint="127.0.0.1:0", ready_file=str(work / "ready"), token=token)


def bearer(token: str) -> tuple[tuple[str, str], ...]:
    return (("authorization", "Bearer " + token),)


class LifecycleClient:
    """带 Token 的 PluginLifecycle 客户端（按方法路径直连，避免引用未标注类型的生成存根）。"""

    def __init__(self, channel: grpc.Channel, token: str | None = TOKEN) -> None:
        self._metadata = bearer(token) if token is not None else None
        prefix = "/duohelm.plugin.v1.PluginLifecycle/"
        self._handshake = channel.unary_unary(
            prefix + "Handshake",
            request_serializer=lifecycle_pb2.HandshakeRequest.SerializeToString,
            response_deserializer=lifecycle_pb2.HandshakeResponse.FromString,
        )
        self._health = channel.unary_unary(
            prefix + "Health",
            request_serializer=lifecycle_pb2.HealthRequest.SerializeToString,
            response_deserializer=lifecycle_pb2.HealthResponse.FromString,
        )
        self._shutdown = channel.unary_unary(
            prefix + "Shutdown",
            request_serializer=lifecycle_pb2.ShutdownRequest.SerializeToString,
            response_deserializer=lifecycle_pb2.ShutdownResponse.FromString,
        )

    def handshake(self, contract_version: str = LIFECYCLE_CONTRACT) -> lifecycle_pb2.HandshakeResponse:
        request = lifecycle_pb2.HandshakeRequest(contract_version=contract_version, kernel_version="0.0.1")
        return self._handshake(request, metadata=self._metadata, timeout=5)

    def health(self) -> lifecycle_pb2.HealthResponse:
        return self._health(lifecycle_pb2.HealthRequest(), metadata=self._metadata, timeout=5)

    def shutdown(self, grace_period_ms: int = 0) -> lifecycle_pb2.ShutdownResponse:
        request = lifecycle_pb2.ShutdownRequest(grace_period_ms=grace_period_ms)
        return self._shutdown(request, metadata=self._metadata, timeout=5)
